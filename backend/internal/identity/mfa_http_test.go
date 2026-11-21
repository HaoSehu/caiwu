package identity

// mfa_http_test.go —— MFA 与代登录兑换的传输层断言。
//
// 只测本层：路由是否挂载、入参校验、响应形状、第二字段名的兼容、
// 以及「第二步失败必须同形 401」（防挑战状态探测）。
//
// 全部用 httptest + 内存替身驱动。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// mfaHTTPFixture 是一套 MFA HTTP 测试装置。
type mfaHTTPFixture struct {
	base       *Handler
	mfa        *MFAService
	loginAs    *LoginAsService
	store      *memMFAState
	setupStore *memMFASetup
	cipher     *mfaTestCipher
	auditor    *memMFAAuditor
	// loginAsAuditor 是代登录审计（签发与兑换共用同一实例）。
	loginAsAuditor *memLoginAsAuditor
	codes          *memLoginAsCodes
	users          *memUsers
	console        *stubConsoleURL
	mfaStub        *stubAdminMFA
	challenges     *memChallenges
	handler        *MFAHandler
	claims         *authz.Claims
}

// memLoginAsCodes 是 LoginAsCodeStore 的内存实现。
type memLoginAsCodes struct {
	data    map[string]*LoginAsCodePayload
	putErr  error
	takeErr error
}

func newMemLoginAsCodes() *memLoginAsCodes {
	return &memLoginAsCodes{data: map[string]*LoginAsCodePayload{}}
}

func (m *memLoginAsCodes) PutCode(_ context.Context, digest string, p *LoginAsCodePayload) error {
	if m.putErr != nil {
		return m.putErr
	}
	cp := *p
	m.data[digest] = &cp
	return nil
}

func (m *memLoginAsCodes) TakeCode(_ context.Context, digest string) (*LoginAsCodePayload, error) {
	if m.takeErr != nil {
		return nil, m.takeErr
	}
	p, ok := m.data[digest]
	if !ok {
		return nil, nil
	}
	delete(m.data, digest)
	return p, nil
}

// memLoginAsAuditor 记录代登录审计。
type memLoginAsAuditor struct {
	events []LoginAsAuditEvent
	err    error
}

func (a *memLoginAsAuditor) RecordLoginAs(_ context.Context, ev *LoginAsAuditEvent) error {
	if a.err != nil {
		return a.err
	}
	a.events = append(a.events, *ev)
	return nil
}

// stubConsoleURL 是 ConsoleURLProvider 的替身。
type stubConsoleURL struct{ base string }

func (s *stubConsoleURL) ClientConsoleURL() string { return s.base }

// newMFAHTTPFixture 构造装置：真实 MFA 服务 + 内存仓储/存储 + 真实 AdminService。
func newMFAHTTPFixture(t *testing.T) *mfaHTTPFixture {
	t.Helper()
	hash := testHash(t, "passw0rd-x")
	user := testUser(508, "user@example.com", hash, UserActive)
	admin := testAdmin(1, "admin", hash, AdminEnabled)
	admins := newMemAdmins(admin)
	admins.roles[1] = testRole(1, "ops", "user.manage")
	admins.bindings[1] = []uint64{1}
	users := newMemUsers(user)

	f := &mfaHTTPFixture{
		store:          newMemMFAState(),
		setupStore:     newMemMFASetup(),
		cipher:         &mfaTestCipher{},
		auditor:        &memMFAAuditor{},
		loginAsAuditor: &memLoginAsAuditor{},
		codes:          newMemLoginAsCodes(),
		users:          users,
		console:        &stubConsoleURL{base: "https://console.example.com"},
		mfaStub:        &stubAdminMFA{enabled: map[uint64]bool{}, codes: map[uint64]string{}},
		challenges:     newMemChallenges(),
	}
	f.store.rows[1] = &AdminMFAState{AdminID: 1}

	mfaSvc, err := NewMFAService(MFAServiceDeps{
		Repo: f.store, Accounts: admins, Cipher: f.cipher, Passwords: realVerifier(t),
		Setup: f.setupStore, Auditor: f.auditor, Clock: func() time.Time { return time.Now() },
		RecoveryCodeCost: 4,
	})
	if err != nil {
		t.Fatalf("NewMFAService: %v", err)
	}
	f.mfa = mfaSvc

	loginAs, err := NewLoginAsService(LoginAsServiceDeps{
		Codes: f.codes, Users: users, Console: f.console, Auditor: f.loginAsAuditor,
		Clock: func() time.Time { return time.Now() },
	})
	if err != nil {
		t.Fatalf("NewLoginAsService: %v", err)
	}
	f.loginAs = loginAs

	// base Handler：复用 http_test.go 的装配口径（依赖全部内存替身）。
	base, err := NewHandler(HandlerDeps{
		Users:                 newUserSvc(t, users, &memRevoker{}),
		Admins:                newAdminSvcWithMFA(t, admins, &memRevoker{}, f.mfaStub, f.challenges),
		Directory:             &stubDirectory{},
		Profiles:              &stubProfiles{},
		UserServices:          &stubUserServices{},
		VerificationDirectory: &stubVerificationDirectory{},
		UserDetails:           &stubUserDetails{},
		Verifications: func() *VerificationService {
			svc, verr := NewVerificationService(&httpVerifRepo{users: users})
			if verr != nil {
				t.Fatalf("NewVerificationService: %v", verr)
			}
			return svc
		}(),
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
		Issuer:  &stubIssuer{},
		Revoker: &stubRevoker{},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	f.base = base

	h, err := NewMFAHandler(MFAHandlerDeps{
		Base: base, MFA: mfaSvc, LoginAs: loginAs, LoginAsIssue: loginAs,
		Limiter: ratelimit.NewMemoryChecker(ratelimit.NewLimiter(func() time.Time { return time.Now() })),
	})
	if err != nil {
		t.Fatalf("NewMFAHandler: %v", err)
	}
	f.handler = h
	return f
}

// routes 把公开端与管理端路由挂到同一个子路由器上（测试用）。
func (f *mfaHTTPFixture) routes() chi.Router {
	r := chi.NewRouter()
	f.handler.MountPublic(r)
	f.handler.MountAdmin(r)
	f.handler.MountAdminLoginAs(r)
	return r
}

// do 发请求。
func (f *mfaHTTPFixture) do(t *testing.T, method, path, body string,
	ua string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.RemoteAddr = "203.0.113.7:51234"
	if ua != "" {
		r.Header.Set("User-Agent", ua)
	}
	w := httptest.NewRecorder()
	f.routes().ServeHTTP(w, r)
	return w
}

// TestMFAHandlerFailClosed Base 必填、两个能力至少一个。
func TestMFAHandlerFailClosed(t *testing.T) {
	if _, err := NewMFAHandler(MFAHandlerDeps{}); err == nil {
		t.Fatal("Base 为 nil 必须拒绝")
	}
	if _, err := NewMFAHandler(MFAHandlerDeps{Base: &Handler{}}); err == nil {
		t.Fatal("MFA 与 LoginAs 都为空必须拒绝")
	}
}

// TestMFASetupHTTP 绑定第一步：响应同时含两种形状的字段。
func TestMFASetupHTTP(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	w := f.do(t, http.MethodPost, "/admin/auth/mfa/setup", "", "test-agent")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（%s）", w.Code, w.Body.String())
	}
	var body mfaSetupResponse
	decodeData(t, w, &body)
	if body.Secret == "" {
		t.Fatal("必须返回 secret")
	}
	if body.OTPAuthURI != body.QRCodeURL || !strings.HasPrefix(body.OTPAuthURI, "otpauth://totp/") {
		t.Fatalf("qr_code_url 与 otpauth_uri 必须同值且为 otpauth URI：%+v", body)
	}
	if body.ExpiresIn != 600 || body.Issuer != "Caiwu" {
		t.Fatalf("issuer/expires_in 不符：%+v", body)
	}
	if body.RecoveryCodes == nil || len(body.RecoveryCodes) != 0 {
		t.Fatal("setup 阶段 recovery_codes 必须是空数组（不是 null）")
	}
}

// TestMFASetupHTTPRequiresAdmin 未登录 / 非 admin 端必须 401/403。
func TestMFASetupHTTPRequiresAdmin(t *testing.T) {
	f := newMFAHTTPFixture(t)
	if w := f.do(t, http.MethodPost, "/admin/auth/mfa/setup", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("缺 claims 必须 401，得到 %d", w.Code)
	}
	f.claims = &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}
	if w := f.do(t, http.MethodPost, "/admin/auth/mfa/setup", "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("client 端令牌必须 403，得到 %d", w.Code)
	}
}

// TestMFAEnableHTTP 绑定第二步：返回一次性恢复码。
func TestMFAEnableHTTP(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	w := f.do(t, http.MethodPost, "/admin/auth/mfa/setup", "", "")
	var setup mfaSetupResponse
	decodeData(t, w, &setup)
	code, err := TOTPCode(setup.Secret, time.Now())
	if err != nil {
		t.Fatalf("TOTPCode: %v", err)
	}
	w = f.do(t, http.MethodPost, "/admin/auth/mfa/enable", `{"code":"`+code+`"}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（%s）", w.Code, w.Body.String())
	}
	var body mfaEnableResponse
	decodeData(t, w, &body)
	if len(body.RecoveryCodes) != mfaRecoveryCodeCount {
		t.Fatalf("应返回 %d 条恢复码，得到 %d", mfaRecoveryCodeCount, len(body.RecoveryCodes))
	}
}

// TestMFADisableHTTPRequiresPassword 缺 password 必须 422（契约未要求的字段也必须有）。
func TestMFADisableHTTPRequiresPassword(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	w := f.do(t, http.MethodPost, "/admin/auth/mfa/disable", `{"code":"123456"}`, "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺 password 必须 422，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestMFALoginHTTPWrongCodeIsUniform 第二步失败必须是固定 detail 的 401。
func TestMFALoginHTTPWrongCodeIsUniform(t *testing.T) {
	f := newMFAHTTPFixture(t)
	// 直接写一条挑战进去（等价于第一步已成功）。
	f.challenges.data["tok-1"] = &MFALoginChallenge{AdminID: 1}
	f.mfaStub.enabled[1] = true

	unknown := f.do(t, http.MethodPost, "/admin/auth/login/mfa",
		`{"challenge_token":"no-such","code":"123456"}`, "")
	wrong := f.do(t, http.MethodPost, "/admin/auth/login/mfa",
		`{"challenge_token":"tok-1","code":"000000"}`, "")
	if unknown.Code != http.StatusUnauthorized || wrong.Code != http.StatusUnauthorized {
		t.Fatalf("两者都必须 401，得到 %d / %d", unknown.Code, wrong.Code)
	}
	if unknown.Body.String() != wrong.Body.String() {
		t.Fatalf("响应必须同形：\n  %s\n  %s", unknown.Body.String(), wrong.Body.String())
	}
}

// TestMFALoginHTTPAcceptsMFATokenField 契约字段名 `mfa_token` 也必须可用。
func TestMFALoginHTTPAcceptsMFATokenField(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.challenges.data["tok-2"] = &MFALoginChallenge{AdminID: 1}
	f.mfaStub.enabled[1] = true
	f.mfaStub.codes[1] = "123456"
	w := f.do(t, http.MethodPost, "/admin/auth/login/mfa",
		`{"mfa_token":"tok-2","code":"123456"}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("mfa_token 字段必须可用，得到 %d（%s）", w.Code, w.Body.String())
	}
	var body adminLoginResponse
	decodeData(t, w, &body)
	if body.AccessToken == "" || body.MFARequired {
		t.Fatalf("成功响应必须有 access_token 且 mfa_required=false：%+v", body)
	}
}

// TestMFALoginHTTPRateLimited 超过限额必须 429 + Retry-After。
func TestMFALoginHTTPRateLimited(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.mfaStub.enabled[1] = true
	var last int
	for i := 0; i < 20; i++ {
		w := f.do(t, http.MethodPost, "/admin/auth/login/mfa",
			`{"challenge_token":"nope","code":"123456"}`, "")
		last = w.Code
		if last == http.StatusTooManyRequests {
			if w.Header().Get("Retry-After") == "" {
				t.Fatal("429 必须带 Retry-After")
			}
			if got := problemCode(t, w); got != errs.CodePLTRateLimited {
				t.Fatalf("应为 PLT_RATE_LIMITED，得到 %s", got)
			}
			return
		}
	}
	t.Fatalf("20 次请求后应触发 429，最后状态码 %d", last)
}

// TestLoginAsExchangeHTTP 代登录兑换：成功返回 access_token 与兼容字段 token。
func TestLoginAsExchangeHTTP(t *testing.T) {
	f := newMFAHTTPFixture(t)
	issued, err := f.loginAs.Issue(context.Background(), 1, 508, "test-agent", "1.2.3.4")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	w := f.do(t, http.MethodPost, "/admin/auth/login_as/exchange",
		`{"exchange_code":"`+issued.LoginCode+`"}`, "test-agent")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（%s）", w.Code, w.Body.String())
	}
	var body loginAsExchangeResponse
	decodeData(t, w, &body)
	if body.AccessToken == "" || body.Token != body.AccessToken {
		t.Fatalf("access_token 与兼容字段 token 必须同值：%+v", body)
	}
	if body.TokenType != "Bearer" || body.ExpiresIn <= 0 {
		t.Fatalf("token_type/expires_in 不符：%+v", body)
	}
	if body.User.ID != "508" || body.User.Account != "user@example.com" {
		t.Fatalf("user 摘要不符：%+v", body.User)
	}
}

// TestLoginAsExchangeHTTPAcceptsCodeField 控制台发的 `code` 字段也必须可用。
func TestLoginAsExchangeHTTPAcceptsCodeField(t *testing.T) {
	f := newMFAHTTPFixture(t)
	issued, err := f.loginAs.Issue(context.Background(), 1, 508, "test-agent", "1.2.3.4")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	w := f.do(t, http.MethodPost, "/admin/auth/login_as/exchange",
		`{"code":"`+issued.LoginCode+`"}`, "test-agent")
	if w.Code != http.StatusOK {
		t.Fatalf("code 字段必须可用，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestLoginAsExchangeHTTPInvalidCode 不存在的兑换码 401（同形）。
func TestLoginAsExchangeHTTPInvalidCode(t *testing.T) {
	f := newMFAHTTPFixture(t)
	w := f.do(t, http.MethodPost, "/admin/auth/login_as/exchange",
		`{"exchange_code":"no-such-code"}`, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("无效兑换码必须 401，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestLoginAsExchangeHTTPWrongUA 环境不符 401（凭证已被消费）。
func TestLoginAsExchangeHTTPWrongUA(t *testing.T) {
	f := newMFAHTTPFixture(t)
	issued, err := f.loginAs.Issue(context.Background(), 1, 508, "original-agent", "1.2.3.4")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	w := f.do(t, http.MethodPost, "/admin/auth/login_as/exchange",
		`{"exchange_code":"`+issued.LoginCode+`"}`, "different-agent")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("UA 不符必须 401，得到 %d（%s）", w.Code, w.Body.String())
	}
	// 凭证已被取走：原 UA 重试也必须失败。
	w = f.do(t, http.MethodPost, "/admin/auth/login_as/exchange",
		`{"exchange_code":"`+issued.LoginCode+`"}`, "original-agent")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("已消费的兑换码必须失效，得到 %d", w.Code)
	}
}
