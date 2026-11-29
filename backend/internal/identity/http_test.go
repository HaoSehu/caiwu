package identity

// http_test.go —— identity 域 HTTP 适配层的传输层断言。
//
// 只测**本层**的行为：鉴权缺失/越权、参数校验、成功响应形状、以及
// 「登录失败必须同形」这条防枚举红线。口令规则、状态机、吊销语义已由
// 服务层测试覆盖（user_test.go / admin_test.go / password_test.go），
// 这里不重复。
//
// 所有用例都用 httptest + 内存替身驱动，不触数据库、不签发真实 JWT。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// stubIssuer 返回固定令牌，并记录签发参数。
type stubIssuer struct {
	sub     string
	prof    string
	scopes  []string
	calls   int
	err     error
	emptyOK bool // 返回 nil 结果（模拟签发器缺陷）
}

func (s *stubIssuer) Issue(subject, principal string, scopes []string) (*authz.IssuedToken, error) {
	s.calls++
	s.sub, s.prof, s.scopes = subject, principal, scopes
	if s.err != nil {
		return nil, s.err
	}
	if s.emptyOK {
		return nil, nil
	}
	return &authz.IssuedToken{
		Value: "token-for-" + subject,
		Claims: &authz.Claims{
			Subject: subject, Type: principal, ID: "jti-" + subject,
			Issuer: "caiwu",
			// 15 分钟有效期
			IssuedAt:  1_760_000_000,
			ExpiresAt: 1_760_000_900,
		},
	}, nil
}

// stubRevoker 记录登出吊销。
type stubRevoker struct {
	revoked *authz.Claims
	err     error
	// subjectPrincipal / subject 记录 RevokeAllForSubject 的入参，
	// 用于断言「登出会写主体水位」（红队「严重-1」）。
	subjectPrincipal string
	subject          string
}

func (s *stubRevoker) Revoke(_ context.Context, c *authz.Claims) error {
	s.revoked = c
	return s.err
}

// RevokeAllForSubject 记录主体水位写入（登出时会调用，见 TokenRevoker）。
func (s *stubRevoker) RevokeAllForSubject(_ context.Context, principal, subject string) error {
	s.subjectPrincipal = principal
	s.subject = subject
	return s.err
}

// stubDirectory 是 UserDirectory 的内存实现。
type stubDirectory struct {
	rows  []UserSummary
	total int64
	err   error
	got   UserListQuery
}

func (s *stubDirectory) ListUsers(_ context.Context, q UserListQuery) ([]UserSummary, int64, error) {
	s.got = q
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.rows, s.total, nil
}

// stubUserServices 是 UserServiceLister 的替身。
type stubUserServices struct {
	rows  []UserServiceSummary
	total int64
	err   error
	got   UserServiceQuery
	user  uint64
}

func (s *stubUserServices) ListUserServices(_ context.Context, userID uint64, q UserServiceQuery) ([]UserServiceSummary, int64, error) {
	s.user, s.got = userID, q
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.rows, s.total, nil
}

// stubVerificationDirectory 是 VerificationDirectory 的替身。
type stubVerificationDirectory struct {
	rows  []VerificationSummary
	total int64
	err   error
	got   VerificationListQuery
	// calls 记录被调用次数：用于断言「校验失败/越权时根本没查库」。
	calls int
}

func (s *stubVerificationDirectory) ListVerifications(_ context.Context, q VerificationListQuery) ([]VerificationSummary, int64, error) {
	s.calls++
	s.got = q
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.rows, s.total, nil
}

// stubUserDetails 是 AdminUserDetailReader 的替身。
type stubUserDetails struct {
	detail *AdminUserDetail
	err    error
	gotID  uint64
}

func (s *stubUserDetails) GetAdminUserDetail(_ context.Context, userID uint64) (*AdminUserDetail, error) {
	s.gotID = userID
	if s.err != nil {
		return nil, s.err
	}
	if s.detail == nil {
		return &AdminUserDetail{}, nil
	}
	return s.detail, nil
}

// stubProfiles 是 ProfileUpdater 的替身：回显 patch 后的资料。
type stubProfiles struct {
	err   error
	patch ProfilePatch
	user  *UserProfile
}

func (s *stubProfiles) UpdateProfile(_ context.Context, userID uint64, patch ProfilePatch) (*UserProfile, error) {
	s.patch = patch
	if s.err != nil {
		return nil, s.err
	}
	if s.user != nil {
		return s.user, nil
	}
	return &UserProfile{
		ID: userID, Account: "u@example.com", CustomerType: CustomerPersonal,
		Status: UserActive, VerificationStatus: VerificationNone, CreatedAt: nowTime(),
	}, nil
}

// ── 装配 ────────────────────────────────────────────────────────────────

// httpFixture 是 HTTP 测试的完整依赖。
type httpFixture struct {
	users         *memUsers
	admins        *memAdmins
	sessions      *memRevoker
	directory     *stubDirectory
	profiles      *stubProfiles
	services      *stubUserServices
	verifDir      *stubVerificationDirectory
	userDetail    *stubUserDetails
	verifSvc      *VerificationService
	apiKeys       *memAPIKeys
	issuer        *stubIssuer
	revoker       *stubRevoker
	refreshTokens RefreshTokenCodec
	handler       *Handler
	// claims 是「当前请求已通过鉴权」的替身；nil 表示匿名。
	claims *authz.Claims
}

// httpVerifRepo 把 memUsers 适配成 VerificationRepository（供审核 handler 测试）。
//
// 用真实 CAS 语义（当前状态不等则 0 行），这样「只有 pending 可操作」在
// HTTP 层也得到验证，而不是被一个恒成功的替身掩盖。
type httpVerifRepo struct{ users *memUsers }

func (r *httpVerifRepo) Get(ctx context.Context, id uint64) (*User, error) {
	return r.users.Get(ctx, id)
}

func (r *httpVerifRepo) TransitionVerification(_ context.Context, userID uint64,
	from, to VerificationStatus, message string) (int64, error) {
	u, ok := r.users.users[userID]
	if !ok || u.IsDeleted() || u.VerificationStatus != from {
		return 0, nil
	}
	u.VerificationStatus = to
	u.VerificationMessage = message
	return 1, nil
}

// newHTTPFixture 装配一个带单用户/单管理员的 Handler（默认注入刷新令牌签发器）。
func newHTTPFixture(t *testing.T, hash string) *httpFixture {
	t.Helper()
	return newHTTPFixtureWithRefresh(t, hash, &stubRefreshCodec{})
}

// newHTTPFixtureWithRefresh 允许指定刷新令牌签发器；传 nil 模拟未接线部署。
func newHTTPFixtureWithRefresh(t *testing.T, hash string, refreshTokens RefreshTokenCodec) *httpFixture {
	t.Helper()
	user := testUser(508, "user@example.com", hash, UserActive)
	admin := testAdmin(1, "admin", hash, AdminEnabled)

	f := &httpFixture{
		users:         newMemUsers(user),
		admins:        newMemAdmins(admin),
		sessions:      &memRevoker{},
		refreshTokens: refreshTokens,
		directory: &stubDirectory{total: 1, rows: []UserSummary{{
			ID: 508, Account: "user@example.com", DisplayName: "老王",
			CustomerType: CustomerPersonal, Status: UserActive,
			VerificationStatus: VerificationVerified, TotalSalesCents: 12345,
			CreatedAt: nowTime(), PhoneMasked: ptr("138****5678"),
		}}},
		profiles:   &stubProfiles{},
		services:   &stubUserServices{},
		verifDir:   &stubVerificationDirectory{},
		userDetail: &stubUserDetails{},
		issuer:     &stubIssuer{},
		revoker:    &stubRevoker{},
	}
	f.admins.roles[1] = testRole(1, "ops", "user.manage")
	f.admins.bindings[1] = []uint64{1}

	var err error
	f.verifSvc, err = NewVerificationService(&httpVerifRepo{users: f.users})
	if err != nil {
		t.Fatalf("NewVerificationService: %v", err)
	}
	f.handler, err = NewHandler(HandlerDeps{
		Users:                 newUserSvc(t, f.users, f.sessions),
		Admins:                newAdminSvc(t, f.admins, f.sessions),
		Directory:             f.directory,
		Profiles:              f.profiles,
		UserServices:          f.services,
		VerificationDirectory: f.verifDir,
		UserDetails:           f.userDetail,
		Verifications:         f.verifSvc,
		APIKeys:               f.apiKeys,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
		Issuer:        f.issuer,
		Revoker:       f.revoker,
		RefreshTokens: f.refreshTokens,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return f
}

// asClient 让后续请求以指定会员身份通过鉴权。
func (f *httpFixture) asClient(subject string) {
	f.claims = &authz.Claims{Subject: subject, Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}
}

// asAdmin 让后续请求以管理员身份通过鉴权。
//
// subject 固定为 "1"：本文件的 admin 端点都没有「按操作者 ID 分叉」的逻辑，
// 传不同值不会走到新分支，参数化只会制造「以为测了两种情况」的错觉。
func (f *httpFixture) asAdmin() {
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
}

// do 发送一个请求并返回响应。
func (f *httpFixture) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.RemoteAddr = "203.0.113.7:51234"
	r.Header.Set("User-Agent", "Mozilla/5.0 (test)")
	w := httptest.NewRecorder()
	f.handler.Routes().ServeHTTP(w, r)
	return w
}

// decodeBody 解析 JSON 响应体。
func decodeBody(t *testing.T, w *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
		t.Fatalf("响应不是合法 JSON：%v（body=%s）", err, w.Body.String())
	}
}

// decodeData 解析成功响应并**剥掉外层信封**，把 `data` 解到 dst（ADR-0001）。
func decodeData(t *testing.T, w *httptest.ResponseRecorder, dst any) {
	t.Helper()
	var env struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON：%v（body=%s）", err, w.Body.String())
	}
	if len(env.Data) == 0 {
		t.Fatalf("响应缺少 data：%s", w.Body.String())
	}
	if err := json.Unmarshal(env.Data, dst); err != nil {
		t.Fatalf("解析 data 失败：%v（body=%s）", err, w.Body.String())
	}
}

// problemCode 从 problem+json 响应里取业务错误码。
func problemCode(t *testing.T, w *httptest.ResponseRecorder) errs.Code {
	t.Helper()
	if ct := w.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("错误响应 Content-Type=%q，必须是 application/problem+json", ct)
	}
	var p errs.Problem
	decodeBody(t, w, &p)
	return p.Code
}

// ptr 是字符串取址的小工具。
func ptr(s string) *string { return &s }

// ── 装配与路由 ──────────────────────────────────────────────────────────

// TestNewHandlerFailClosed 七个依赖缺任一都必须拒绝构造。
func TestNewHandlerFailClosed(t *testing.T) {
	base := func() HandlerDeps {
		f := newHTTPFixture(t, testHash(t, "passw0rd-x"))
		return HandlerDeps{
			Users: f.users0(t), Admins: f.admins0(t), Directory: f.directory,
			Profiles:     f.profiles,
			UserServices: f.services, VerificationDirectory: f.verifDir,
			UserDetails: f.userDetail, Verifications: f.verifSvc,
			ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
				return nil, false
			},
			Issuer: f.issuer, Revoker: f.revoker,
		}
	}
	cases := map[string]func(*HandlerDeps){
		"Users":                 func(d *HandlerDeps) { d.Users = nil },
		"Admins":                func(d *HandlerDeps) { d.Admins = nil },
		"Directory":             func(d *HandlerDeps) { d.Directory = nil },
		"Profiles":              func(d *HandlerDeps) { d.Profiles = nil },
		"UserServices":          func(d *HandlerDeps) { d.UserServices = nil },
		"VerificationDirectory": func(d *HandlerDeps) { d.VerificationDirectory = nil },
		"UserDetails":           func(d *HandlerDeps) { d.UserDetails = nil },
		"Verifications":         func(d *HandlerDeps) { d.Verifications = nil },
		"ClaimsFrom":            func(d *HandlerDeps) { d.ClaimsFrom = nil },
		"Issuer":                func(d *HandlerDeps) { d.Issuer = nil },
		"Revoker":               func(d *HandlerDeps) { d.Revoker = nil },
	}
	for name, mutate := range cases {
		deps := base()
		mutate(&deps)
		if _, err := NewHandler(deps); err == nil {
			t.Fatalf("%s 为 nil 时必须拒绝构造", name)
		}
	}
}

// users0/admins0 抽出构造，避免 base() 里重复写装配细节。
func (f *httpFixture) users0(t *testing.T) *UserService {
	t.Helper()
	return newUserSvc(t, f.users, f.sessions)
}

func (f *httpFixture) admins0(t *testing.T) *AdminService {
	t.Helper()
	return newAdminSvc(t, f.admins, f.sessions)
}

// TestRoutesAreMounted 路由表必须完整（缺一条就是某个端点在线上 404）。
func TestRoutesAreMounted(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	var got []string
	if err := chi.Walk(f.handler.Routes(), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		got = append(got, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	want := []string{
		"POST /client/auth/login",
		"POST /admin/auth/login",
		"POST /client/auth/logout",
		"GET /client/auth/me",
		"PATCH /client/auth/me",
		"POST /client/auth/me/password",
		"PUT /client/auth/me/password",
		"GET /admin/identity/users",
		"GET /admin/identity/users/{id}",
		"POST /admin/identity/users/{id}/disable",
		"POST /admin/identity/users/{id}/enable",
		"GET /admin/identity/users/{id}/services",
		"GET /admin/identity/verifications",
		"POST /admin/identity/verifications/{id}/approve",
		"POST /admin/identity/verifications/{id}/reject",
	}
	for _, w := range want {
		if !containsString(got, w) {
			t.Fatalf("缺少路由 %q，实际 %v", w, got)
		}
	}
}

// containsString 报告切片是否含指定元素。
func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// ── 鉴权缺失 → 401 ──────────────────────────────────────────────────────

// TestUnauthenticatedRequests 受保护端点在没有 claims 时一律 401。
//
// 这是装配层漏套中间件的最后一道防线：handler 必须自己 fail-closed，
// 而不是把「没有 claims」当成匿名用户继续往下走。
func TestUnauthenticatedRequests(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	cases := []struct{ method, path, body string }{
		{http.MethodPost, "/client/auth/logout", ""},
		{http.MethodGet, "/client/auth/me", ""},
		{http.MethodPatch, "/client/auth/me", `{"display_name":"x"}`},
		{http.MethodPost, "/client/auth/me/password", `{"current_password":"a","new_password":"bbbbbbbb"}`},
		{http.MethodGet, "/admin/identity/users", ""},
		{http.MethodGet, "/admin/identity/users/508", ""},
		{http.MethodGet, "/admin/identity/users/508/services", ""},
		{http.MethodGet, "/admin/identity/verifications", ""},
		{http.MethodPost, "/admin/identity/verifications/508/approve", ""},
		{http.MethodPost, "/admin/identity/verifications/508/reject", `{"message":"x"}`},
		{http.MethodPost, "/admin/identity/users/508/disable", ""},
		{http.MethodPost, "/admin/identity/users/508/enable", ""},
	}
	for _, tc := range cases {
		w := f.do(t, tc.method, tc.path, tc.body)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s：期望 401，得到 %d（body=%s）", tc.method, tc.path, w.Code, w.Body.String())
		}
		if code := problemCode(t, w); code != errs.CodeIDNUnauthenticated {
			t.Fatalf("%s %s：期望 IDN_UNAUTHENTICATED，得到 %s", tc.method, tc.path, code)
		}
	}
}

// TestCrossPrincipalTokenRejected admin 令牌不得访问 client 端点，反之亦然。
//
// 403 而不是 401：调用方已完成认证，只是无权访问该端资源。
func TestCrossPrincipalTokenRejected(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")

	f.asAdmin()
	if w := f.do(t, http.MethodGet, "/client/auth/me", ""); w.Code != http.StatusForbidden {
		t.Fatalf("admin 令牌访问 client 端点必须 403，得到 %d", w.Code)
	}

	f.asClient("508")
	if w := f.do(t, http.MethodGet, "/admin/identity/users", ""); w.Code != http.StatusForbidden {
		t.Fatalf("client 令牌访问 admin 端点必须 403，得到 %d", w.Code)
	}
	if code := problemCode(t, f.do(t, http.MethodGet, "/admin/identity/users", "")); code != errs.CodeIDNForbidden {
		t.Fatalf("期望 IDN_FORBIDDEN，得到 %s", code)
	}
}

// TestNonNumericSubjectRejected 主体不是正整数时不得回退到 0。
func TestNonNumericSubjectRejected(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	for _, sub := range []string{"", "abc", "0", "-1"} {
		f.asClient(sub)
		w := f.do(t, http.MethodGet, "/client/auth/me", "")
		if w.Code != http.StatusForbidden {
			t.Fatalf("主体 %q：期望 403，得到 %d", sub, w.Code)
		}
	}
}

// ── 参数校验 → 422 ──────────────────────────────────────────────────────

// TestInvalidParams Return 422 的各类入参。
//
// 按 actor 分组：admin 令牌访问 client 端点会先被 403 拦下（那是另一条断言），
// 混在一起会让「参数校验」被鉴权掩盖。
func TestInvalidParams(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")

	adminCases := []httpCase{
		{"列表 page 非数字", http.MethodGet, "/admin/identity/users?page=abc", ""},
		{"列表 page_size 越界", http.MethodGet, "/admin/identity/users?page_size=101", ""},
		{"列表 status 非法", http.MethodGet, "/admin/identity/users?status=frozen", ""},
		{"列表 customer_type 非法", http.MethodGet, "/admin/identity/users?customer_type=vip", ""},
		{"列表 q 超长", http.MethodGet, "/admin/identity/users?q=" + strings.Repeat("a", 101), ""},
		{"详情 id 非数字", http.MethodGet, "/admin/identity/users/abc", ""},
		{"详情 id 为 0", http.MethodGet, "/admin/identity/users/0", ""},
		{"禁用 id 非数字", http.MethodPost, "/admin/identity/users/x/disable", ""},
	}
	clientCases := []httpCase{
		{"改资料空 body", http.MethodPatch, "/client/auth/me", `{}`},
		{"改资料 display_name 超长", http.MethodPatch, "/client/auth/me",
			`{"display_name":"` + strings.Repeat("字", 65) + `"}`},
		{"改资料 company 超长", http.MethodPatch, "/client/auth/me",
			`{"company":"` + strings.Repeat("字", 101) + `"}`},
		{"改资料未知字段", http.MethodPatch, "/client/auth/me", `{"is_admin":true}`},
		{"改密缺当前口令", http.MethodPost, "/client/auth/me/password", `{"new_password":"abcdefgh"}`},
		{"改密缺新口令", http.MethodPost, "/client/auth/me/password", `{"current_password":"x"}`},
	}
	publicCases := []httpCase{
		{"登录缺账号", http.MethodPost, "/client/auth/login", `{"password":"x"}`},
		{"登录账号超长", http.MethodPost, "/client/auth/login",
			`{"account":"` + strings.Repeat("a", 192) + `","password":"x"}`},
		{"管理员登录缺账号", http.MethodPost, "/admin/auth/login", `{"password":"x"}`},
	}

	groups := []struct {
		actor string
		cases []httpCase
	}{
		{"admin", adminCases},
		{"client", clientCases},
		{"public", publicCases},
	}
	for _, g := range groups {
		switch g.actor {
		case "admin":
			f.asAdmin()
		case "client":
			f.asClient("508")
		default:
			f.claims = nil
		}
		for _, tc := range g.cases {
			w := f.do(t, tc.method, tc.path, tc.body)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s（%s）：期望 422，得到 %d（body=%s）",
					tc.name, g.actor, w.Code, w.Body.String())
			}
			if code := problemCode(t, w); code != errs.CodePLTValidationFailed {
				t.Fatalf("%s（%s）：期望 PLT_VALIDATION_FAILED，得到 %s", tc.name, g.actor, code)
			}
		}
	}
}

// httpCase 统一用例表的形状：
// name 是断言失败时的可读标签，body 为空串表示无请求体。
type httpCase struct{ name, method, path, body string }

// TestInvalidParamsCarryField 422 必须带字段级定位（前端要靠它高亮输入框）。
func TestInvalidParamsCarryField(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	w := f.do(t, http.MethodGet, "/admin/identity/users?status=frozen", "")
	var p errs.Problem
	decodeBody(t, w, &p)
	if len(p.Errors) != 1 || p.Errors[0].Field != "status" {
		t.Fatalf("应带 status 字段级错误，得到 %+v", p.Errors)
	}
}

// ── 登录 ────────────────────────────────────────────────────────────────

// TestClientLoginSuccess 登录成功返回 Bearer 令牌，且以 client 端签发。
func TestClientLoginSuccess(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)

	w := f.do(t, http.MethodPost, "/client/auth/login",
		`{"account":"user@example.com","password":"passw0rd-x"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var body tokenPairDTO
	decodeData(t, w, &body)
	if body.AccessToken != "token-for-508" || body.TokenType != "Bearer" || body.ExpiresIn != 900 {
		t.Fatalf("令牌响应形状错误：%+v", body)
	}
	if body.RefreshToken == "" {
		t.Fatalf("已注入刷新签发器时口令登录必须返回 refresh_token：%+v", body)
	}
	if f.issuer.prof != authz.TypClient || f.issuer.sub != "508" {
		t.Fatalf("必须以 client 端签发 subject=508，得到 %q/%q", f.issuer.prof, f.issuer.sub)
	}
}

// TestClientLoginWithoutRefreshCodecOmitsToken：未接线部署不得伪造 refresh_token。
func TestClientLoginWithoutRefreshCodecOmitsToken(t *testing.T) {
	f := newHTTPFixtureWithRefresh(t, testHash(t, "passw0rd-x"), nil)

	w := f.do(t, http.MethodPost, "/client/auth/login",
		`{"account":"user@example.com","password":"passw0rd-x"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var body tokenPairDTO
	decodeData(t, w, &body)
	if body.RefreshToken != "" {
		t.Fatalf("未注入刷新签发器时不得伪造 refresh_token：%+v", body)
	}
}

// TestClientLoginFailureIsUniform 防枚举红线：
// 「账号不存在」与「口令错误」必须返回**逐字节相同**的响应。
func TestClientLoginFailureIsUniform(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)

	wrongPass := f.do(t, http.MethodPost, "/client/auth/login",
		`{"account":"user@example.com","password":"wrong-password"}`)
	noSuchUser := f.do(t, http.MethodPost, "/client/auth/login",
		`{"account":"ghost@example.com","password":"wrong-password"}`)

	if wrongPass.Code != http.StatusUnauthorized || noSuchUser.Code != http.StatusUnauthorized {
		t.Fatalf("两种失败都必须是 401，得到 %d / %d", wrongPass.Code, noSuchUser.Code)
	}
	// problem 里的 instance 相同（同一路径），request_id 为空（测试未注入），
	// 因此整个 body 必须完全一致。任何差异都等于给出账号枚举信号。
	if wrongPass.Body.String() != noSuchUser.Body.String() {
		t.Fatalf("登录失败响应必须同形：\n  口令错 = %s\n  无账号 = %s",
			wrongPass.Body.String(), noSuchUser.Body.String())
	}
	if code := problemCode(t, wrongPass); code != errs.CodeIDNUnauthenticated {
		t.Fatalf("期望 IDN_UNAUTHENTICATED，得到 %s", code)
	}
	if f.issuer.calls != 0 {
		t.Fatal("登录失败不得签发令牌")
	}
}

// TestClientLoginDisabledIsForbidden 禁用账号口令正确 → 403（服务层已判）。
func TestClientLoginDisabledIsForbidden(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)
	f.users.users[508].Status = UserDisabled

	w := f.do(t, http.MethodPost, "/client/auth/login",
		`{"account":"user@example.com","password":"passw0rd-x"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("禁用账号必须是 403，得到 %d", w.Code)
	}
	if code := problemCode(t, w); code != errs.CodeIDNAccountDisabled {
		t.Fatalf("期望 IDN_ACCOUNT_DISABLED，得到 %s", code)
	}
}

// TestHTTPAdminLoginSuccess 管理员登录返回角色与权限码并写审计。
// 名字带 HTTP 前缀：admin_test.go 已有服务层的 TestAdminLoginSuccess。
func TestHTTPAdminLoginSuccess(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)

	w := f.do(t, http.MethodPost, "/admin/auth/login",
		`{"username":"admin","password":"passw0rd-x"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var body adminLoginResponse
	decodeData(t, w, &body)
	if body.MFARequired {
		t.Fatal("本批次未接入 MFA，mfa_required 必须为 false")
	}
	if body.AccessToken != "token-for-1" || body.Admin.ID != "1" || body.Admin.Username != "admin" {
		t.Fatalf("管理员登录响应错误：%+v", body)
	}
	if len(body.Scopes) != 1 || body.Scopes[0] != "user.manage" {
		t.Fatalf("应返回权限码并集，得到 %v", body.Scopes)
	}
	if len(body.Roles) != 1 || body.Roles[0] != "ops" {
		t.Fatalf("应返回角色标识，得到 %v", body.Roles)
	}
	if f.issuer.prof != authz.TypAdmin || f.issuer.sub != "1" {
		t.Fatalf("必须以 admin 端签发，得到 %q/%q", f.issuer.prof, f.issuer.sub)
	}
	if len(f.admins.logs) != 1 || f.admins.logs[0].Status != LoginSuccess {
		t.Fatalf("成功登录必须写一条审计，得到 %+v", f.admins.logs)
	}
}

// TestAdminLoginFailureIsUniform 未知账号与口令错同样必须同形。
func TestAdminLoginFailureIsUniform(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)

	wrongPass := f.do(t, http.MethodPost, "/admin/auth/login", `{"username":"admin","password":"nope-1234"}`)
	noSuchUser := f.do(t, http.MethodPost, "/admin/auth/login", `{"username":"ghost","password":"nope-1234"}`)

	if wrongPass.Code != http.StatusUnauthorized || noSuchUser.Code != http.StatusUnauthorized {
		t.Fatalf("两种失败都必须是 401，得到 %d / %d", wrongPass.Code, noSuchUser.Code)
	}
	if wrongPass.Body.String() != noSuchUser.Body.String() {
		t.Fatalf("管理员登录失败响应必须同形：\n  %s\n  %s",
			wrongPass.Body.String(), noSuchUser.Body.String())
	}
}

// TestAdminLoginDisabledIsForbidden 口令正确 + 已禁用 → 403。
func TestAdminLoginDisabledIsForbidden(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)
	f.admins.admins[1].Status = AdminDisabled

	w := f.do(t, http.MethodPost, "/admin/auth/login", `{"username":"admin","password":"passw0rd-x"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("已禁用管理员必须是 403，得到 %d", w.Code)
	}
}

// TestAdminGetMe 当前位置的管理员资料与登录响应同形（admin/roles/scopes）。
func TestAdminGetMe(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/auth/me", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var body adminMeResponse
	decodeData(t, w, &body)
	if body.Admin.ID != "1" || body.Admin.Username != "admin" || body.Admin.DisplayName != "nick" {
		t.Fatalf("身份字段错误：%+v", body.Admin)
	}
	if len(body.Roles) != 1 || body.Roles[0] != "ops" {
		t.Fatalf("应返回角色标识，得到 %v", body.Roles)
	}
	if len(body.Scopes) != 1 || body.Scopes[0] != "user.manage" {
		t.Fatalf("应返回权限码并集，得到 %v", body.Scopes)
	}
}

// TestAdminGetMeRecomputesScopes 角色改完后 /me 必须立刻反映，不能沿用旧值。
func TestAdminGetMeRecomputesScopes(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	// 运行期给角色加一个权限码：资料查询应回源重算而不是读缓存。
	f.admins.roles[1].Permissions = append(f.admins.roles[1].Permissions, "invoice.manage")

	w := f.do(t, http.MethodGet, "/admin/auth/me", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var body adminMeResponse
	decodeData(t, w, &body)
	if len(body.Scopes) != 2 || body.Scopes[1] != "invoice.manage" {
		t.Fatalf("权限码应回源重算，得到 %v", body.Scopes)
	}
}

// TestAdminGetMeDisabledIsForbidden 已禁用的管理员不能再取资料（403 而非 404）。
func TestAdminGetMeDisabledIsForbidden(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	f.admins.admins[1].Status = AdminDisabled

	w := f.do(t, http.MethodGet, "/admin/auth/me", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("禁用管理员必须 403，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodeIDNForbidden {
		t.Fatalf("期望 IDN_FORBIDDEN，得到 %s", code)
	}
}

// TestAdminGetMeUnknownAdminIsForbidden ID 指向已不存在的行同样是 403。
func TestAdminGetMeUnknownAdminIsForbidden(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	delete(f.admins.admins, 1)

	w := f.do(t, http.MethodGet, "/admin/auth/me", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("不存在的管理员必须 403，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestAdminLogout 登出同时吊销当前 jti 并写主体水位。
func TestAdminLogout(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/auth/logout", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.revoker.revoked == nil || f.revoker.revoked.ID != "jti-a" {
		t.Fatalf("必须按 jti 吊销当前令牌，得到 %+v", f.revoker.revoked)
	}
	if f.revoker.subjectPrincipal != authz.TypAdmin || f.revoker.subject != "1" {
		t.Fatalf("必须写 admin 主体水位，得到 %q/%q",
			f.revoker.subjectPrincipal, f.revoker.subject)
	}
}

// TestAdminLogoutRevokeFailureIs500 吊销失败必须是 500（不能假装已登出）。
func TestAdminLogoutRevokeFailureIs500(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	f.revoker.err = errors.New("redis down")

	w := f.do(t, http.MethodPost, "/admin/auth/logout", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("吊销失败必须 500，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestLoginIssuerFailureIs500 签发器故障是 500，且不得下发空令牌。
func TestLoginIssuerFailureIs500(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)

	f.issuer.err = errors.New("hmac key missing")
	w := f.do(t, http.MethodPost, "/client/auth/login",
		`{"account":"user@example.com","password":"passw0rd-x"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("签发失败必须是 500，得到 %d", w.Code)
	}

	f.issuer.err = nil
	f.issuer.emptyOK = true
	w = f.do(t, http.MethodPost, "/client/auth/login",
		`{"account":"user@example.com","password":"passw0rd-x"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("空令牌必须是 500，得到 %d", w.Code)
	}
}

// ── 会员端 ──────────────────────────────────────────────────────────────

// TestClientGetMe 当前用户只回脱敏字段。
func TestClientGetMe(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.users.users[508].PhoneMasked = ptr("138****5678")
	f.users.users[508].Email = ptr("secret@example.com")
	f.asClient("508")

	w := f.do(t, http.MethodGet, "/client/auth/me", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var body map[string]any
	decodeData(t, w, &body)
	if body["id"] != "508" || body["account"] != "user@example.com" {
		t.Fatalf("响应错误：%v", body)
	}
	if body["phone_masked"] != "138****5678" {
		t.Fatalf("应返回脱敏手机号，得到 %v", body["phone_masked"])
	}
	if _, ok := body["password_hash"]; ok {
		t.Fatal("响应绝不能含 password_hash")
	}
	if _, ok := body["password_algo"]; ok {
		t.Fatal("响应绝不能含 password_algo")
	}
	if _, ok := body["id_card_encrypted"]; ok {
		t.Fatal("响应绝不能含证件号密文")
	}
}

// TestClientGetMeNotFound 账号被删后 Profile 报 404（而不是 200 空资料）。
func TestClientGetMeNotFound(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asClient("999") // 不存在的 ID

	w := f.do(t, http.MethodGet, "/client/auth/me", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestClientUpdateMe 改资料把 patch 原样交给实现，并回显更新后的资料。
func TestClientUpdateMe(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asClient("508")

	w := f.do(t, http.MethodPatch, "/client/auth/me",
		`{"display_name":" 老王 ","company":"某某公司"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.profiles.patch.DisplayName == nil || *f.profiles.patch.DisplayName != "老王" {
		t.Fatalf("display_name 应去掉首尾空白后传入，得到 %v", f.profiles.patch.DisplayName)
	}
	if f.profiles.patch.Company == nil || *f.profiles.patch.Company != "某某公司" {
		t.Fatalf("company 未透传：%v", f.profiles.patch.Company)
	}
	if f.profiles.patch.Timezone != nil {
		t.Fatal("未提供的字段必须保持 nil（表示不修改）")
	}
}

// TestClientUpdateMeRejectsUnknownField 未知字段必须 422，而不是静默忽略。
func TestClientUpdateMeRejectsUnknownField(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asClient("508")

	w := f.do(t, http.MethodPatch, "/client/auth/me", `{"status":"active"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段必须 422，得到 %d", w.Code)
	}
	if f.profiles.patch.DisplayName != nil || f.profiles.patch.Company != nil {
		t.Fatal("被拒绝的请求不得调用实现")
	}
}

// TestClientLogout 登出只吊销当前 claims。
func TestClientLogout(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asClient("508")

	w := f.do(t, http.MethodPost, "/client/auth/logout", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.revoker.revoked == nil || f.revoker.revoked.Subject != "508" {
		t.Fatalf("应吊销当前令牌，得到 %+v", f.revoker.revoked)
	}
	if len(f.sessions.calls) != 0 {
		t.Fatalf("单设备登出不得吊销全部会话，实际 %v", f.sessions.calls)
	}
}

// TestClientLogoutFailureIs500 吊销失败必须报错（不能假装已登出）。
func TestClientLogoutFailureIs500(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asClient("508")
	f.revoker.err = errors.New("redis down")

	w := f.do(t, http.MethodPost, "/client/auth/logout", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("吊销失败必须 500，得到 %d", w.Code)
	}
}

// TestClientChangePasswordRevokesAll 改密成功 204，且服务层吊销全部会话。
func TestClientChangePasswordRevokesAll(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)
	f.asClient("508")

	w := f.do(t, http.MethodPost, "/client/auth/me/password",
		`{"current_password":"passw0rd-x","new_password":"brand-new-pass"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if len(f.sessions.calls) != 1 || f.sessions.calls[0] != "client/508" {
		t.Fatalf("改密必须吊销 client/508 的全部会话，实际 %v", f.sessions.calls)
	}
	if !strings.HasPrefix(f.users.users[508].PasswordHash, "$2y$") {
		t.Fatal("新口令必须落为 $2y$ 哈希")
	}
}

// TestClientChangePasswordWrongCurrent 当前口令错误是 422（平台无 409 码）。
func TestClientChangePasswordWrongCurrent(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)
	f.asClient("508")

	w := f.do(t, http.MethodPost, "/client/auth/me/password",
		`{"current_password":"wrong-one","new_password":"brand-new-pass"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if len(f.sessions.calls) != 0 {
		t.Fatal("口令未改成功时不得吊销会话")
	}
}

// TestClientChangePasswordPutAlsoWorks 契约写 PUT、执行卡写 POST，两者都必须可用。
func TestClientChangePasswordPutAlsoWorks(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	f := newHTTPFixture(t, hash)
	f.asClient("508")

	w := f.do(t, http.MethodPut, "/client/auth/me/password",
		`{"current_password":"passw0rd-x","new_password":"brand-new-pass"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("PUT 也必须可用，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// ── 管理端 ──────────────────────────────────────────────────────────────

// TestAdminListUsers 列表返回分页信封，过滤条件被透传。
func TestAdminListUsers(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodGet,
		"/admin/identity/users?status=active&customer_type=personal&q=%E7%8E%8B&page=1&page_size=20", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var body httpxPage
	decodeData(t, w, &body)
	if len(body.List) != 1 || body.List[0].ID != "508" {
		t.Fatalf("列表项错误：%+v", body.List)
	}
	if body.Total != 1 || body.TotalPages != 1 {
		t.Fatalf("分页元数据错误：%+v", body)
	}
	if body.Page != 1 || body.PageSize != 20 {
		t.Fatalf("分页参数错误：%+v", body)
	}
	if f.directory.got.Status == nil || *f.directory.got.Status != UserActive {
		t.Fatalf("status 未透传：%+v", f.directory.got.Status)
	}
	if f.directory.got.CustomerType == nil || *f.directory.got.CustomerType != CustomerPersonal {
		t.Fatalf("customer_type 未透传：%+v", f.directory.got.CustomerType)
	}
	if f.directory.got.Keyword != "王" {
		t.Fatalf("q 未透传：%q", f.directory.got.Keyword)
	}
	if f.directory.got.Limit != 20 || f.directory.got.Offset != 0 {
		t.Fatalf("分页换算错误：limit=%d offset=%d", f.directory.got.Limit, f.directory.got.Offset)
	}
}

// httpxPage 是 adminUserDTO 列表的**data 部分**（decodeData 已剥掉外层信封）。
type httpxPage struct {
	List       []adminUserDTO `json:"list"`
	Page       int            `json:"page"`
	PageSize   int            `json:"page_size"`
	Total      int            `json:"total"`
	TotalPages int            `json:"total_pages"`
}

// httpxPageRequest 构造分页请求（测试用）。
func httpxPageRequest(page int) httpx.PageRequest {
	return httpx.PageRequest{Page: page, PageSize: 20}
}

// TestAdminListUsersDefaults 未给过滤条件时全部为「不过滤」，默认每页 20。
func TestAdminListUsersDefaults(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/identity/users", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d", w.Code)
	}
	if f.directory.got.Status != nil || f.directory.got.CustomerType != nil {
		t.Fatalf("缺省必须不过滤：%+v", f.directory.got)
	}
	if f.directory.got.Limit != adminUsersDefaultPageSize || f.directory.got.Offset != 0 {
		t.Fatalf("默认分页错误：limit=%d offset=%d", f.directory.got.Limit, f.directory.got.Offset)
	}
	if f.directory.got.Keyword != "" {
		t.Fatalf("缺省 q 必须为空，得到 %q", f.directory.got.Keyword)
	}
}

// TestAdminListUsersOffset 第二页的 offset 是 `(page-1)*page_size`。
func TestAdminListUsersOffset(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/identity/users?page=3&page_size=15", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d", w.Code)
	}
	if f.directory.got.Offset != 30 {
		t.Fatalf("offset 应为 30，得到 %d", f.directory.got.Offset)
	}
}

// TestAdminListUsersDirectoryError 仓储故障是 500（不是空列表）。
func TestAdminListUsersDirectoryError(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	f.directory.err = errors.New("db down")

	w := f.do(t, http.MethodGet, "/admin/identity/users", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障必须 500，得到 %d", w.Code)
	}
	if code := problemCode(t, w); code != errs.CodePLTInternal {
		t.Fatalf("期望 PLT_INTERNAL，得到 %s", code)
	}
}

// TestAdminGetUser 详情返回运营字段，仍不含凭据与完整 PII。
func TestAdminGetUser(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.users.users[508].PhoneMasked = ptr("138****5678")
	f.users.users[508].Phone = ptr("13800005678")
	f.users.users[508].TotalSalesCents = 9900
	f.users.users[508].Company = "某某公司"
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/identity/users/508", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var body map[string]any
	decodeData(t, w, &body)
	if body["id"] != "508" || body["company"] != "某某公司" {
		t.Fatalf("详情字段错误：%v", body)
	}
	if body["total_sales_cents"] != float64(9900) {
		t.Fatalf("金额必须是整数分，得到 %v", body["total_sales_cents"])
	}
	if _, ok := body["password_hash"]; ok {
		t.Fatal("详情绝不能含 password_hash")
	}
	if _, ok := body["phone"]; ok {
		t.Fatal("详情绝不能含完整手机号")
	}
	if _, ok := body["id_card_encrypted"]; ok {
		t.Fatal("详情绝不能含证件号密文")
	}
}

// TestAdminGetUserNotFound 不存在的会员是 404。
func TestAdminGetUserNotFound(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/identity/users/777", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d", w.Code)
	}
	if code := problemCode(t, w); code != errs.CodePLTNotFound {
		t.Fatalf("期望 PLT_NOT_FOUND，得到 %s", code)
	}
}

// TestAdminDisableUser 禁用落库并吊销该用户全部会话。
func TestAdminDisableUser(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/disable", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.users.users[508].Status != UserDisabled {
		t.Fatal("状态必须已落库为禁用")
	}
	if len(f.sessions.calls) != 1 || f.sessions.calls[0] != "client/508" {
		t.Fatalf("禁用必须吊销 client/508 的全部会话，实际 %v", f.sessions.calls)
	}
}

// TestAdminDisableUserRevokeFailureIs500 吊销失败必须如实报错（账号已禁用）。
func TestAdminDisableUserRevokeFailureIs500(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	f.sessions.err = errors.New("redis down")

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/disable", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("吊销失败必须 500，得到 %d", w.Code)
	}
}

// TestAdminEnableUser 启用不吊销会话。
func TestAdminEnableUser(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.users.users[508].Status = UserDisabled
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/enable", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.users.users[508].Status != UserActive {
		t.Fatal("状态必须已落库为启用")
	}
	if len(f.sessions.calls) != 0 {
		t.Fatalf("启用不得吊销会话，实际 %v", f.sessions.calls)
	}
}

// TestAdminDisableUnknownUserIs404 禁用一个不存在的会员是 404，不能报成功。
func TestAdminDisableUnknownUserIs404(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/identity/users/777/disable", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d", w.Code)
	}
}

// ── 映射单元 ────────────────────────────────────────────────────────────

// TestEnumLabelsAreStable 枚举标签是前后端契约，必须固定。
func TestEnumLabelsAreStable(t *testing.T) {
	if userStatusLabel(UserActive) != "active" || userStatusLabel(UserDisabled) != "disabled" {
		t.Fatal("会员状态标签漂移")
	}
	cases := map[VerificationStatus]string{
		VerificationNone:      "none",
		VerificationPending:   "pending",
		VerificationVerified:  "verified",
		VerificationFailed:    "failed",
		VerificationStatus(9): "unknown",
	}
	for in, want := range cases {
		if got := verificationLabel(in); got != want {
			t.Fatalf("%d → %q，期望 %q", int(in), got, want)
		}
	}
}

// TestOptHelpersNilAndEmpty nil 与空串都必须渲染为 null。
func TestOptHelpersNilAndEmpty(t *testing.T) {
	if optText(nil) != nil {
		t.Fatal("nil 必须渲染为 null")
	}
	if optText(ptr("   ")) != nil {
		t.Fatal("空白串必须渲染为 null")
	}
	if optIDString(nil) != nil || optTimeValue(nil) != nil {
		t.Fatal("nil ID/时间必须渲染为 null")
	}
	if got := optIDString(ptrUint(42)); got == nil || *got != "42" {
		t.Fatal("ID 必须渲染成字符串")
	}
}

// ptrUint 是 uint64 取址的小工具。
func ptrUint(v uint64) *uint64 { return &v }

// TestClientIPStripsPort RemoteAddr 带端口时必须只取 IP。
func TestClientIPStripsPort(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = "203.0.113.7:51234"
	if got := clientIP(r); got != "203.0.113.7" {
		t.Fatalf("应去掉端口，得到 %q", got)
	}
	r.RemoteAddr = "not-an-addr"
	if got := clientIP(r); got != "not-an-addr" {
		t.Fatalf("无法解析时应原样返回，得到 %q", got)
	}
}

// TestLoginEnvTruncatesUserAgent 超长 UA 必须在传输层截断。
//
// 否则 LoginEnv.Validate 会以 422 拒绝登录——表现为「某些浏览器就是登不上」。
func TestLoginEnvTruncatesUserAgent(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = "203.0.113.7:1"
	r.Header.Set("User-Agent", strings.Repeat("u", 500))

	env := loginEnvFrom(r)
	if len([]rune(env.Browser)) != maxUserAgentRunes {
		t.Fatalf("UA 必须截断到 %d 个字符，得到 %d", maxUserAgentRunes, len([]rune(env.Browser)))
	}
	if err := env.Validate(); err != nil {
		t.Fatalf("截断后的 LoginEnv 必须合法：%v", err)
	}
}

// TestSafeTotalAndClampPage 越界整数被收敛，不得溢出。
func TestSafeTotalAndClampPage(t *testing.T) {
	if safeTotal(-1) != 0 || safeTotal(5) != 5 {
		t.Fatal("total 收敛错误")
	}
	if safeTotal(1<<40) != int(1<<31-1) {
		t.Fatal("超大 total 应收敛到 MaxInt32")
	}
	p := clampPage(httpxPageRequest(maxPageParam + 100))
	if p.Page != maxPageParam {
		t.Fatalf("page 应被钳到 %d，得到 %d", maxPageParam, p.Page)
	}
}

// TestWriteLoginFailureOnlyRewritesUnauthenticated 只重写 401，其余错误原样。
func TestWriteLoginFailureOnlyRewritesUnauthenticated(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	r := httptest.NewRequest(http.MethodPost, "/client/auth/login", http.NoBody)

	w := httptest.NewRecorder()
	f.handler.writeLoginFailure(w, r, errs.New(errs.CodeIDNUnauthenticated, "存储值损坏"))
	var p errs.Problem
	decodeBody(t, w, &p)
	if p.Code != errs.CodeIDNUnauthenticated || p.Detail != detailLoginRejected {
		t.Fatalf("401 必须重写成固定 detail，得到 %+v", p)
	}

	w = httptest.NewRecorder()
	f.handler.writeLoginFailure(w, r, errs.New(errs.CodeIDNAccountDisabled, ""))
	if w.Code != http.StatusForbidden {
		t.Fatalf("禁用账号不得被重写成 401，得到 %d", w.Code)
	}
}

// TestWriteErrorMapsSentinels 域哨兵映射为 404，其余为 500。
func TestWriteErrorMapsSentinels(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	r := httptest.NewRequest(http.MethodGet, "/admin/identity/users/1", http.NoBody)

	for _, sentinel := range []error{ErrUserNotFound, ErrAdminNotFound, ErrRoleNotFound, ErrMemberLevelNotFound} {
		w := httptest.NewRecorder()
		f.handler.writeError(w, r, sentinel)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%v 应映射为 404，得到 %d", sentinel, w.Code)
		}
	}

	w := httptest.NewRecorder()
	f.handler.writeError(w, r, errors.New("boom"))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("未知错误应为 500，得到 %d", w.Code)
	}
}

// TestClientLogoutRevokesRefreshTokens 登出必须同时写主体水位（红队「严重-1」）。
//
// # 为什么只按 jti 吊销不够
//
// 刷新令牌靠**自己的 jti 与主体水位**校验。只吊销 access token 的 jti 时，
// 两者都没变，于是一把被偷的 refresh token 在用户「退出登录」后仍能续期到
// 它的自然到期日（7 天）——登出形同虚设。
//
// 本用例断言两件事：
//  1. 按 jti 吊销了当前 access token；
//  2. **写入了主体水位**（`RevokeAllForSubject` 被调用且参数正确）。
func TestClientLogoutRevokesRefreshTokens(t *testing.T) {
	f := newHTTPFixture(t, "$2y$10$validhash")
	f.asClient("508")

	// 用非空 claims（带 jti）才能走通登出。
	f.claims.ID = "jti-to-revoke"
	if w := f.do(t, http.MethodPost, "/client/auth/logout", ""); w.Code != http.StatusNoContent {
		t.Fatalf("登出应 204，实际 %d：%s", w.Code, w.Body.String())
	}

	// 1. 按 jti 吊销
	if f.revoker.revoked == nil {
		t.Fatal("未按 jti 吊销当前 access token")
	}
	if f.revoker.revoked.ID != "jti-to-revoke" {
		t.Fatalf("吊销了错误的 jti: %q", f.revoker.revoked.ID)
	}

	// 2. 写主体水位——这是覆盖刷新令牌的唯一手段
	if f.revoker.subjectPrincipal != authz.TypClient {
		t.Fatalf("水位主体类型错误: %q", f.revoker.subjectPrincipal)
	}
	if f.revoker.subject != "508" {
		t.Fatalf("水位 subject 错误: %q（应为当前用户）", f.revoker.subject)
	}
}

// TestClientLoginRateLimited 登录端点必须限流：连续失败超过 burst 返 429。
//
// 防撞库/暴力破解（IDENT-RATELIMIT-01）。限流 key 含端点名 + 客户端 IP。
func TestClientLoginRateLimited(t *testing.T) {
	f := newHTTPFixture(t, "")
	// 直接注入进程内限流器（AuthAttempt: burst=5）。
	f.handler.limiter = ratelimit.NewMemoryChecker(nil)

	// 用错误口令连续打 6 次（首次可能 401，后续超限应 429）。
	var got429 bool
	for i := 0; i < 8; i++ {
		rec := f.do(t, http.MethodPost, "/client/auth/login", `{"account":"nobody","password":"wrongpass1"}`)
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			if rec.Header().Get("Retry-After") == "" {
				t.Error("429 应带 Retry-After")
			}
			break
		}
	}
	if !got429 {
		t.Fatal("连续登录失败应触发 429")
	}
}
