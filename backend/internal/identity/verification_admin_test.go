package identity

// verification_admin_test.go —— 管理端实名记录（/admin/verifications）的四类测试：
//
//	成功路径  列表分页与脱敏、详情形状、解绑推进状态 + 审计
//	401       匿名 / 缺失 claims
//	403       client 令牌 / 主体非法
//	404       会员不存在 / 已软删 / 路径参数非法（422 与 404 分开断言）
//	500       目录、会话、仓储故障
//	409       未认证不可解绑 / CAS 0 行（并发）
//	422       原因过短、过长、空体、未知字段
//
// 全部用内存替身驱动，不触数据库、不签发真实 JWT。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// memVerificationUnbind 是 VerificationAdminRepository 的内存替身。
//
// 刻意实现**真实 CAS 语义**（当前状态不等则 0 行），并清空渠道会话 ID 与
// 认证时间——这两条副作用必须被断言，而不是被一个宽松的替身掩盖。
type memVerificationUnbind struct {
	users   *memUsers
	err     error
	rows    int64
	rowsSet bool

	calls   int
	gotUser uint64
	gotFrom VerificationStatus
	gotMsg  string
	gotAt   time.Time
}

func (m *memVerificationUnbind) UnbindVerification(_ context.Context, userID uint64,
	from VerificationStatus, message string, at time.Time) (int64, error) {
	m.calls++
	m.gotUser, m.gotFrom, m.gotMsg, m.gotAt = userID, from, message, at
	if m.err != nil {
		return 0, m.err
	}
	if m.rowsSet {
		return m.rows, nil
	}
	u, ok := m.users.users[userID]
	if !ok || u.IsDeleted() || u.VerificationStatus != from {
		return 0, nil
	}
	u.VerificationStatus = VerificationNone
	u.VerificationMessage = message
	u.VerifiedAt = nil
	return 1, nil
}

// ── 装配 ────────────────────────────────────────────────────────────────

// verificationAdminFixture 是三个管理端端点的完整依赖。
type verificationAdminFixture struct {
	*httpFixture
	svc      *VerificationAdminService
	unbind   *memVerificationUnbind
	auditor  *stubAuditor
	sessions *memVerificationSessions
	handler  *VerificationAdminHandler
	router   *chi.Mux
}

func newVerificationAdminFixture(t *testing.T) *verificationAdminFixture {
	t.Helper()
	base := newHTTPFixture(t, "###00000000000000000000000000000000")
	// 默认会员是「已认证」，姓名与公司都填上，便于断言详情形状。
	base.users.users[508].VerificationStatus = VerificationVerified
	base.users.users[508].RealName = "王某某"
	base.users.users[508].Company = "示例科技"
	base.users.users[508].PhoneMasked = ptr("138****5678")
	verifiedAt := nowTime()
	base.users.users[508].VerifiedAt = &verifiedAt

	sessions := newMemVerificationSessions(VerificationSession{
		ID: 900, UserID: 508, CustomerType: CustomerPersonal,
		RealNameMasked: "王*某", IDNumberMasked: "1101**********1234",
		Status: SessionApproved, ProviderRef: ptr("certify-abc"),
		CreatedAt: nowTime(), UpdatedAt: nowTime(),
	})
	unbind := &memVerificationUnbind{users: base.users}
	svc, err := NewVerificationAdminService(base.users, sessions, unbind)
	if err != nil {
		t.Fatalf("NewVerificationAdminService: %v", err)
	}
	svc.now = nowTime

	f := &verificationAdminFixture{
		httpFixture: base,
		svc:         svc,
		unbind:      unbind,
		auditor:     &stubAuditor{},
		sessions:    sessions,
		router:      chi.NewRouter(),
	}
	h, err := NewVerificationAdminHandler(VerificationAdminHandlerDeps{
		Service:   svc,
		Directory: base.verifDir,
		Auditor:   f.auditor,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewVerificationAdminHandler: %v", err)
	}
	f.handler = h
	h.MountAdmin(f.router)
	return f
}

// do 发一个请求并返回响应（走真实 chi 树）。
func (f *verificationAdminFixture) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

// ── 构造器 ──────────────────────────────────────────────────────────────

// TestVerificationAdminHandlerFailClosed 任一依赖为 nil 都必须拒绝构造。
func TestVerificationAdminHandlerFailClosed(t *testing.T) {
	f := newVerificationAdminFixture(t)
	base := func() VerificationAdminHandlerDeps {
		return VerificationAdminHandlerDeps{
			Service:   f.svc,
			Directory: f.verifDir,
			Auditor:   f.auditor,
			ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
				return nil, false
			},
		}
	}
	cases := map[string]func(*VerificationAdminHandlerDeps){
		"Service":    func(d *VerificationAdminHandlerDeps) { d.Service = nil },
		"Directory":  func(d *VerificationAdminHandlerDeps) { d.Directory = nil },
		"Auditor":    func(d *VerificationAdminHandlerDeps) { d.Auditor = nil },
		"ClaimsFrom": func(d *VerificationAdminHandlerDeps) { d.ClaimsFrom = nil },
	}
	for name, mutate := range cases {
		deps := base()
		mutate(&deps)
		if _, err := NewVerificationAdminHandler(deps); err == nil {
			t.Fatalf("%s 为 nil 时必须拒绝构造", name)
		}
	}
}

// TestNewVerificationAdminServiceFailClosed 服务层同样 fail-closed。
func TestNewVerificationAdminServiceFailClosed(t *testing.T) {
	f := newVerificationAdminFixture(t)
	if _, err := NewVerificationAdminService(nil, f.sessions, f.unbind); err == nil {
		t.Error("nil users 必须拒绝")
	}
	if _, err := NewVerificationAdminService(f.users, nil, f.unbind); err == nil {
		t.Error("nil sessions 必须拒绝")
	}
	if _, err := NewVerificationAdminService(f.users, f.sessions, nil); err == nil {
		t.Error("nil repo 必须拒绝")
	}
}

// ── 成功路径 ────────────────────────────────────────────────────────────

// TestAdminListVerificationsAdminPath 列表映射分页、白名单与脱敏字段。
func TestAdminListVerificationsAdminPath(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	verified := nowTime()
	f.verifDir.rows = []VerificationSummary{{
		UserID: 601, DisplayName: "老王", RealName: "王某某",
		PhoneMasked: ptr("138****5678"), VerificationStatus: VerificationVerified,
		VerifiedAt: &verified, CreatedAt: verified,
	}}
	f.verifDir.total = 1

	w := f.do(t, http.MethodGet, "/admin/verifications?page=2&page_size=10&status=approved", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.verifDir.got.Status == nil || *f.verifDir.got.Status != VerificationVerified {
		t.Fatalf("status 未翻译为 verified：%+v", f.verifDir.got)
	}
	if f.verifDir.got.Limit != 10 || f.verifDir.got.Offset != 10 {
		t.Fatalf("分页未透传：%+v", f.verifDir.got)
	}

	var page struct {
		List  []verificationAdminListDTO `json:"list"`
		Total int                        `json:"total"`
	}
	decodeData(t, w, &page)
	if len(page.List) != 1 || page.Total != 1 {
		t.Fatalf("列表形状错误：%+v", page)
	}
	row := page.List[0]
	if row.ID != "601" || row.VerificationStatus != "approved" {
		t.Fatalf("行映射错误：%+v", row)
	}
	// `_label` 与机器枚举**有意不同值**：前者是旧契约给运营看的中文文案
	// （旧库 User::verificationStatusLabel → 「已认证」）。两者若相等，
	// `_label` 就是冗余字段，且「与旧后端行为一致」这条要求被静默破坏。
	if row.VerificationStatusLabel != "已认证" {
		t.Fatalf("verification_status_label 必须是中文文案「已认证」，得到 %q", row.VerificationStatusLabel)
	}
	// 列表与详情同一脱敏口径（首尾各留 1 字），不得出现「列表更宽松」的倒挂。
	if row.RealName != "王*某" {
		t.Fatalf("列表姓名必须脱敏（王某某 → 王*某），得到 %q", row.RealName)
	}
	if row.IDCardMasked != nil {
		t.Fatalf("列表证件号必须恒为 null，得到 %v", *row.IDCardMasked)
	}
	if row.PhoneMasked == nil || *row.PhoneMasked != "138****5678" {
		t.Fatalf("手机号必须是脱敏列：%+v", row.PhoneMasked)
	}
}

// TestAdminListVerificationsEmptyPage 空结果是 200 + 空数组（不是 null）。
func TestAdminListVerificationsEmptyPage(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}

	w := f.do(t, http.MethodGet, "/admin/verifications", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"list":[]`) {
		t.Fatalf("空列表应序列化为 []：%s", w.Body.String())
	}
}

// TestAdminGetVerification 详情：姓名二次脱敏、证件号只给掩码、渠道 ID 可读。
func TestAdminGetVerification(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}

	w := f.do(t, http.MethodGet, "/admin/verifications/508", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var dto verificationAdminDetailDTO
	decodeData(t, w, &dto)
	if dto.ID != "508" || dto.VerificationStatus != "approved" {
		t.Fatalf("详情映射错误：%+v", dto)
	}
	if dto.VerificationStatusLabel != "已认证" {
		t.Fatalf("verification_status_label 必须是中文文案「已认证」，得到 %q", dto.VerificationStatusLabel)
	}
	if dto.RealName != "王*某" {
		t.Fatalf("详情姓名必须脱敏（王某某 → 王*某），得到 %q", dto.RealName)
	}
	if dto.IDCard != nil {
		t.Fatalf("明文证件号必须恒为 null，得到 %v", *dto.IDCard)
	}
	if dto.IDCardMasked == nil || *dto.IDCardMasked != "1101**********1234" {
		t.Fatalf("证件掩码应取自最近会话：%+v", dto.IDCardMasked)
	}
	if dto.VerificationCertifyID == nil || *dto.VerificationCertifyID != "certify-abc" {
		t.Fatalf("渠道会话 ID 应可读：%+v", dto.VerificationCertifyID)
	}
	if dto.LatestSessionID == nil || *dto.LatestSessionID != "900" {
		t.Fatalf("最近会话 ID 错误：%+v", dto.LatestSessionID)
	}
	if dto.CompanyName == nil || *dto.CompanyName != "示例科技" {
		t.Fatalf("公司名错误：%+v", dto.CompanyName)
	}
}

// TestAdminGetVerificationNoSession 从未发起过会话：掩码为 null，不是错误。
func TestAdminGetVerificationNoSession(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.sessions.rows = nil

	w := f.do(t, http.MethodGet, "/admin/verifications/508", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var dto verificationAdminDetailDTO
	decodeData(t, w, &dto)
	if dto.IDCardMasked != nil || dto.LatestSessionID != nil {
		t.Fatalf("无会话时掩码与会话 ID 都应为 null：%+v", dto)
	}
}

// TestAdminUnbindVerification 解绑推进状态、清空认证时间、写审计、回 204。
func TestAdminUnbindVerification(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	reason := "身份信息与本人不符，需重新认证"

	w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings",
		`{"reason":"`+reason+`"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Fatalf("204 不得有响应体：%s", w.Body.String())
	}
	u := f.users.users[508]
	if u.VerificationStatus != VerificationNone {
		t.Fatalf("解绑后状态应为未认证，得到 %d", u.VerificationStatus)
	}
	if u.VerificationMessage != reason {
		t.Fatalf("解绑原因未写入 verification_message：%q", u.VerificationMessage)
	}
	if u.VerifiedAt != nil {
		t.Fatalf("解绑后必须清空 verified_at，得到 %v", u.VerifiedAt)
	}
	if f.unbind.gotFrom != VerificationVerified {
		t.Fatalf("CAS 条件必须是 verified，得到 %v", f.unbind.gotFrom)
	}
	if f.unbind.gotAt.IsZero() {
		t.Fatal("解绑时间不能为零值")
	}

	if len(f.auditor.events) != 1 {
		t.Fatalf("必须写 1 条审计，实际 %d", len(f.auditor.events))
	}
	ev := f.auditor.events[0]
	if ev.Action != actionVerificationUnbind || ev.TargetID != 508 || ev.ActorID != 1 {
		t.Fatalf("审计字段错误：%+v", ev)
	}
	if strings.Contains(ev.Detail, "王某某") {
		t.Fatalf("审计说明不得含明文姓名：%q", ev.Detail)
	}
	if !strings.Contains(ev.Detail, "王*某") {
		t.Fatalf("审计说明应含脱敏姓名：%q", ev.Detail)
	}
	if !strings.Contains(ev.Detail, reason) {
		t.Fatalf("审计说明应含原因：%q", ev.Detail)
	}
}

// TestAdminUnbindVerificationAuditFailureDoesNotFailBusiness 审计写失败不推翻业务结论。
func TestAdminUnbindVerificationAuditFailureDoesNotFailBusiness(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.auditor.err = errors.New("audit table down")

	w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings",
		`{"reason":"身份信息与本人不符，需重新认证"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("审计旁路失败不应改变业务结论，期望 204，得到 %d（body=%s）",
			w.Code, w.Body.String())
	}
	if f.users.users[508].VerificationStatus != VerificationNone {
		t.Fatal("状态仍应已解绑")
	}
}

// ── 401 ─────────────────────────────────────────────────────────────────

// TestAdminVerificationsAnonymous 三个端点匿名都必须 401。
func TestAdminVerificationsAnonymous(t *testing.T) {
	f := newVerificationAdminFixture(t)
	cases := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/admin/verifications", ""},
		{http.MethodGet, "/admin/verifications/508", ""},
		{http.MethodPost, "/admin/verifications/508/unbindings", `{"reason":"身份信息与本人不符，需重新认证"}`},
	}
	for _, c := range cases {
		w := f.do(t, c.method, c.path, c.body)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 匿名期望 401，得到 %d", c.method, c.path, w.Code)
			continue
		}
		if code := problemCode(t, w); code != errs.CodeIDNUnauthenticated {
			t.Errorf("%s %s 错误码期望 IDN_UNAUTHENTICATED，得到 %s", c.method, c.path, code)
		}
	}
	// 匿名请求不得触达任何写路径。
	if f.unbind.calls != 0 {
		t.Fatalf("匿名请求不得调用解绑，实际 %d 次", f.unbind.calls)
	}
}

// ── 403 ─────────────────────────────────────────────────────────────────

// TestAdminVerificationsClientTokenRejected 会员令牌不得访问管理端（403）。
//
// 三个端点逐个断言，而不是只测列表：鉴权在各 handler 里各写一次
// （`adminID`），只测其中一个会让另外两个的漏检完全不可见。
func TestAdminVerificationsClientTokenRejected(t *testing.T) {
	cases := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/admin/verifications", ""},
		{http.MethodGet, "/admin/verifications/508", ""},
		{http.MethodPost, "/admin/verifications/508/unbindings", `{"reason":"身份信息与本人不符，需重新认证"}`},
	}
	for _, c := range cases {
		f := newVerificationAdminFixture(t)
		f.asClient("508")

		w := f.do(t, c.method, c.path, c.body)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s 会员令牌期望 403，得到 %d（body=%s）",
				c.method, c.path, w.Code, w.Body.String())
			continue
		}
		if code := problemCode(t, w); code != errs.CodeIDNForbidden {
			t.Errorf("%s %s 错误码期望 IDN_FORBIDDEN，得到 %s", c.method, c.path, code)
		}
		// 越权请求不得触达任何读取或写路径。
		if f.unbind.calls != 0 {
			t.Errorf("%s %s 会员令牌不得触达解绑写路径", c.method, c.path)
		}
		if f.verifDir.calls != 0 {
			t.Errorf("%s %s 会员令牌不得触达列表读取", c.method, c.path)
		}
	}
}

// TestAdminVerificationsBadSubject 主体非数字：403（不是 500、也不是 404）。
func TestAdminVerificationsBadSubject(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "not-a-number", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}

	w := f.do(t, http.MethodGet, "/admin/verifications", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// ── 404 / 422 路径参数 ──────────────────────────────────────────────────

// TestAdminGetVerificationNotFound 会员不存在与已软删都是 404。
func TestAdminGetVerificationNotFound(t *testing.T) {
	cases := map[string]func(*verificationAdminFixture){
		"会员不存在": func(*verificationAdminFixture) {},
		"会员已软删": func(f *verificationAdminFixture) {
			deleted := nowTime()
			f.users.users[508].DeletedAt = &deleted
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newVerificationAdminFixture(t)
			f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
			setup(f)
			path := "/admin/verifications/999"
			if name == "会员已软删" {
				path = "/admin/verifications/508"
			}
			w := f.do(t, http.MethodGet, path, "")
			if w.Code != http.StatusNotFound {
				t.Fatalf("期望 404，得到 %d（body=%s）", w.Code, w.Body.String())
			}
			if code := problemCode(t, w); code != errs.CodePLTNotFound {
				t.Fatalf("错误码期望 PLT_NOT_FOUND，得到 %s", code)
			}
		})
	}
}

// TestAdminVerificationBadUserIDPath 路径参数非正整数是 422（不是 404）。
//
// 区分这两者有意义：422 表示「请求写错了」，404 表示「资源不存在」。
// 都当 404 会让客户端把拼错的 URL 当成「用户已删除」。
//
// 详情与解绑两条路径都测：两者各自解析 `{user_id}`，只测其中一条会让
// 另一条的解析退化（例如误用 `{id}` 口径的 `pathID`）完全不可见。
func TestAdminVerificationBadUserIDPath(t *testing.T) {
	cases := []struct {
		method, prefix, suffix, body string
	}{
		{http.MethodGet, "/admin/verifications/", "", ""},
		{http.MethodPost, "/admin/verifications/", "/unbindings", `{"reason":"身份信息与本人不符，需重新认证"}`},
	}
	for _, c := range cases {
		f := newVerificationAdminFixture(t)
		f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
		for _, raw := range []string{"abc", "0", "-1"} {
			w := f.do(t, c.method, c.prefix+raw+c.suffix, c.body)
			if w.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s user_id=%q 期望 422，得到 %d（body=%s）",
					c.method, raw, w.Code, w.Body.String())
			}
		}
		// 路径参数非法时不得触达任何读写路径。
		if f.unbind.calls != 0 {
			t.Errorf("%s 路径参数非法时不得发写 SQL", c.method)
		}
		if f.verifDir.calls != 0 {
			t.Errorf("%s 路径参数非法时不得查列表", c.method)
		}
	}
}

// TestAdminListVerificationsOldPathBadStatus 未知 status 是 422，且不查库。
//
// 白名单在 `parseVerificationListQuery` 里：放行未知值会让 adapter 拿到
// 一个无法映射的状态（或静默返回空列表），前者 500、后者比 422 更难排查。
//
// 与 `TestAdminListVerificationsBadStatus`（新契约 `/admin/identity/verifications`）
// 分别覆盖：两条路径共用同一个解析函数，但各自都要经过自己的 handler 入口，
// 将来若有人给旧路径单独写一份解析，两条用例会立刻分叉。
func TestAdminListVerificationsOldPathBadStatus(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}

	w := f.do(t, http.MethodGet, "/admin/verifications?status=done", "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodePLTValidationFailed {
		t.Fatalf("错误码期望 PLT_VALIDATION_FAILED，得到 %s", code)
	}
	if f.verifDir.calls != 0 {
		t.Fatal("status 非法时不得查库")
	}
}

// TestAdminListVerificationsBadPaging 分页参数非法是 422（不是 500、也不是空页）。
func TestAdminListVerificationsBadPaging(t *testing.T) {
	for _, query := range []string{"page=0", "page=-1", "page=abc", "page_size=0", "page_size=101", "page_size=abc"} {
		t.Run(query, func(t *testing.T) {
			f := newVerificationAdminFixture(t)
			f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}

			w := f.do(t, http.MethodGet, "/admin/verifications?"+query, "")
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s 期望 422，得到 %d（body=%s）", query, w.Code, w.Body.String())
			}
			if f.verifDir.calls != 0 {
				t.Fatalf("%s 分页非法时不得查库", query)
			}
		})
	}
}

// ── 409 ─────────────────────────────────────────────────────────────────

// TestAdminUnbindNotVerified 未认证会员不可解绑（409，不是 404）。
func TestAdminUnbindNotVerified(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.users.users[508].VerificationStatus = VerificationPending

	w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings",
		`{"reason":"身份信息与本人不符，需重新认证"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("期望 409，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodeIDNConflict {
		t.Fatalf("错误码期望 IDN_CONFLICT，得到 %s", code)
	}
	if f.unbind.calls != 0 {
		t.Fatal("未认证时不得发写 SQL")
	}
	if len(f.auditor.events) != 0 {
		t.Fatal("失败的解绑不得留审计（审计记录的是已发生的事实）")
	}
}

// TestAdminUnbindCASConflict CAS 0 行（并发）是 409。
func TestAdminUnbindCASConflict(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.unbind.rowsSet = true
	f.unbind.rows = 0

	w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings",
		`{"reason":"身份信息与本人不符，需重新认证"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("期望 409，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if len(f.auditor.events) != 0 {
		t.Fatal("CAS 失败不得写「已解绑」审计")
	}
}

// ── 422 ─────────────────────────────────────────────────────────────────

// TestAdminUnbindReasonValidation 原因长度与空体校验。
func TestAdminUnbindReasonValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"原因为空", `{"reason":""}`},
		{"原因过短", `{"reason":"不合规"}`},
		{"原因超长", `{"reason":"` + strings.Repeat("x", maxVerificationUnbindReasonRunes+1) + `"}`},
		{"缺 reason 字段", `{}`},
		{"未知字段", `{"reason":"身份信息与本人不符，需重新认证","user_id":"508"}`},
		{"非法 JSON", `{"reason":`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newVerificationAdminFixture(t)
			f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
			w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings", c.body)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("期望 422，得到 %d（body=%s）", w.Code, w.Body.String())
			}
			if f.unbind.calls != 0 {
				t.Fatal("校验失败不得发写 SQL")
			}
		})
	}
}

// TestAdminUnbindReasonBoundaries 恰好 10 字与 500 字都必须通过（边界不能过紧）。
func TestAdminUnbindReasonBoundaries(t *testing.T) {
	minReason := strings.Repeat("甲", minVerificationUnbindReasonRunes)
	maxReason := strings.Repeat("乙", maxVerificationUnbindReasonRunes)
	for name, reason := range map[string]string{"下界 10 字": minReason, "上界 500 字": maxReason} {
		t.Run(name, func(t *testing.T) {
			f := newVerificationAdminFixture(t)
			f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
			w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings",
				`{"reason":"`+reason+`"}`)
			if w.Code != http.StatusNoContent {
				t.Fatalf("%s 应通过，得到 %d（body=%s）", name, w.Code, w.Body.String())
			}
		})
	}
}

// ── 500 ─────────────────────────────────────────────────────────────────

// TestAdminListVerificationsDirectoryError 目录故障是 500 且不泄露内部细节。
func TestAdminListVerificationsDirectoryError(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.verifDir.err = errors.New("db down: users table locked by secret query")

	w := f.do(t, http.MethodGet, "/admin/verifications", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
	if body := w.Body.String(); strings.Contains(body, "secret query") {
		t.Fatalf("500 响应不得泄露内部错误细节：%s", body)
	}
}

// TestAdminGetVerificationSessionError 会话查询故障必须冒泡成 500。
//
// 静默当成「没有会话」会让管理员以为该用户从未实名，从而做出错误处置。
func TestAdminGetVerificationSessionError(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.sessions.latestErr = errors.New("db down")

	w := f.do(t, http.MethodGet, "/admin/verifications/508", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestAdminGetVerificationUserError 读会员时的仓储故障是 500（不是 404）。
//
// `errors.Is(err, ErrUserNotFound)` 是 404 的唯一入口；其它错误若被误映射成
// 404，DB 故障就会伪装成「会员已被删除」，运营会按数据问题排查方向全错。
func TestAdminGetVerificationUserError(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.users.getErr = errors.New("db down")

	w := f.do(t, http.MethodGet, "/admin/verifications/508", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code == errs.CodePLTNotFound {
		t.Fatal("仓储故障不得伪装成 404")
	}
	// 会员读取失败时不该再查会话。
	if f.sessions.latestCalls != 0 {
		t.Fatalf("会员读取失败时不得再查会话，实际 %d 次", f.sessions.latestCalls)
	}
}

// TestAdminUnbindNotFound 解绑不存在 / 已软删的会员是 404（不是 409）。
//
// 与「未认证不可解绑」（409）必须分开：404 表示「这个人不存在」，
// 409 表示「这个人存在但状态不对」。混在一起会让运营对错误的 ID 反复重试。
func TestAdminUnbindNotFound(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}

	w := f.do(t, http.MethodPost, "/admin/verifications/999/unbindings",
		`{"reason":"身份信息与本人不符，需重新认证"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodePLTNotFound {
		t.Fatalf("错误码期望 PLT_NOT_FOUND，得到 %s", code)
	}
	if f.unbind.calls != 0 {
		t.Fatal("会员不存在时不得发写 SQL")
	}
}

// TestAdminUnbindRepoError 仓储故障是 500（不是 409）。
func TestAdminUnbindRepoError(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.unbind.err = errors.New("db down")

	w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings",
		`{"reason":"身份信息与本人不符，需重新认证"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestAdminUnbindUserLookupError 读会员时的仓储故障也是 500。
func TestAdminUnbindUserLookupError(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.users.getErr = errors.New("db down")

	w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings",
		`{"reason":"身份信息与本人不符，需重新认证"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// ── 列宽收敛（契约 500 字 vs VARCHAR(255)） ────────────────────────────

// TestAdminUnbindReasonLongIsTruncatedForStorage 契约允许到 500 字，而
// `identity_users.verification_message` 是 VARCHAR(255)。300 字的原因必须
// 截断后入库（而不是撞 MySQL 1406 变成 500），且**审计保留完整原因**。
func TestAdminUnbindReasonLongIsTruncatedForStorage(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	reason := strings.Repeat("详", 300)

	w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings",
		`{"reason":"`+reason+`"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	stored := f.users.users[508].VerificationMessage
	if n := utf8.RuneCountInString(stored); n > maxVerificationMessage {
		t.Fatalf("入库原因 %d 字，超过列宽 %d（真实库会 1406）", n, maxVerificationMessage)
	}
	if !strings.HasSuffix(stored, "…") {
		t.Fatalf("截断后应有省略标记，得到 %q", stored)
	}
	// 截断只发生在存储层：审计是 TEXT，必须留全。
	if len(f.auditor.events) != 1 || !strings.Contains(f.auditor.events[0].Detail, reason) {
		t.Fatalf("审计应保留完整原因")
	}
}

// TestAdminUnbindReasonAtColumnWidthNotTruncated 恰好 255 字不得被改（无省略标记）。
func TestAdminUnbindReasonAtColumnWidthNotTruncated(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	reason := strings.Repeat("字", maxVerificationMessage)

	w := f.do(t, http.MethodPost, "/admin/verifications/508/unbindings",
		`{"reason":"`+reason+`"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if got := f.users.users[508].VerificationMessage; got != reason {
		t.Fatalf("恰好列宽时不应截断：%d 字 → %d 字", utf8.RuneCountInString(reason),
			utf8.RuneCountInString(got))
	}
}

// ── 展示名脱敏（与旧库 AdminPrivacy::displayName 对齐） ─────────────────

// TestAdminVerificationDisplayNameMasked 展示名等于实名时，列表与详情都必须脱敏。
//
// 展示名是会员自填字段，大量用户直接填真实姓名；不脱敏等于「列表页比
// 实名详情页更宽松」，本文件声明的 PII 口径就形同虚设。
func TestAdminVerificationDisplayNameMasked(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.users.users[508].DisplayName = "王某某" // 与 real_name 相同
	f.verifDir.rows = []VerificationSummary{{
		UserID: 508, DisplayName: "王某某", RealName: "王某某",
		VerificationStatus: VerificationVerified, CreatedAt: nowTime(),
	}}
	f.verifDir.total = 1

	// 详情
	w := f.do(t, http.MethodGet, "/admin/verifications/508", "")
	var detail verificationAdminDetailDTO
	decodeData(t, w, &detail)
	if detail.DisplayName != "王*某" {
		t.Fatalf("详情展示名应脱敏为 王*某，得到 %q", detail.DisplayName)
	}

	// 列表
	w = f.do(t, http.MethodGet, "/admin/verifications", "")
	var page struct {
		List []verificationAdminListDTO `json:"list"`
	}
	decodeData(t, w, &page)
	if len(page.List) != 1 || page.List[0].DisplayName != "王*某" {
		t.Fatalf("列表展示名应脱敏为 王*某，得到 %+v", page.List)
	}
}

// TestAdminVerificationDisplayNameEmailAndPhone 展示名等于邮箱 / 手机号时的掩码口径。
func TestAdminVerificationDisplayNameEmailAndPhone(t *testing.T) {
	cases := map[string]struct {
		display string
		user    func(*User)
		want    string
	}{
		"等于邮箱": {
			display: "alice@example.com",
			user: func(u *User) {
				email := "alice@example.com"
				u.Email = &email
			},
			want: "a***@example.com",
		},
		"等于手机号": {
			display: "13812345678",
			user: func(u *User) {
				phone := "13812345678"
				u.Phone = &phone
			},
			want: "138****5678",
		},
		"与隐私字段都不同": {
			display: "老王",
			user:    func(*User) {},
			want:    "老王",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newVerificationAdminFixture(t)
			f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
			f.users.users[508].DisplayName = c.display
			c.user(f.users.users[508])

			w := f.do(t, http.MethodGet, "/admin/verifications/508", "")
			var dto verificationAdminDetailDTO
			decodeData(t, w, &dto)
			if dto.DisplayName != c.want {
				t.Fatalf("展示名 %q 期望 %q，得到 %q", c.display, c.want, dto.DisplayName)
			}
		})
	}
}

// TestAdminVerificationDisplayNameShapeMasked 列表投影拿不到邮箱/手机号原值，
// 形态识别必须兜住「展示名本身就是手机号 / 邮箱」这一类。
func TestAdminVerificationDisplayNameShapeMasked(t *testing.T) {
	f := newVerificationAdminFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	f.verifDir.rows = []VerificationSummary{
		{UserID: 701, DisplayName: "13900001111", RealName: "张三", CreatedAt: nowTime()},
		{UserID: 702, DisplayName: "bob@example.com", RealName: "李四", CreatedAt: nowTime()},
		{UserID: 703, DisplayName: "老王", RealName: "王五", CreatedAt: nowTime()},
	}
	f.verifDir.total = 3

	w := f.do(t, http.MethodGet, "/admin/verifications", "")
	var page struct {
		List []verificationAdminListDTO `json:"list"`
	}
	decodeData(t, w, &page)
	if len(page.List) != 3 {
		t.Fatalf("期望 3 行，得到 %d", len(page.List))
	}
	if got := page.List[0].DisplayName; got != "139****1111" {
		t.Fatalf("手机号形态展示名应脱敏，得到 %q", got)
	}
	if got := page.List[1].DisplayName; got != "b***@example.com" {
		t.Fatalf("邮箱形态展示名应脱敏，得到 %q", got)
	}
	if got := page.List[2].DisplayName; got != "老王" {
		t.Fatalf("普通昵称不应改动，得到 %q", got)
	}
}

// TestVerificationStatusDisplayLabel 中文标签与旧库 User::verificationStatusLabel 逐字一致。
//
// 这张表是「旧路径与旧后端行为一致」的唯一依据，必须逐状态钉死：
// 只要有人把 `_label` 改回返回机器枚举（或改文案），迁移期从旧系统切过来的
// 页面就会直接把英文枚举渲染给运营看。
func TestVerificationStatusDisplayLabel(t *testing.T) {
	cases := map[VerificationStatus]string{
		VerificationNone:      "未认证",
		VerificationPending:   "待认证",
		VerificationVerified:  "已认证",
		VerificationFailed:    "认证失败",
		VerificationStatus(9): "未知",
	}
	for status, want := range cases {
		if got := verificationStatusDisplayLabel(status); got != want {
			t.Errorf("verificationStatusDisplayLabel(%d)=%q，期望 %q", int8(status), got, want)
		}
	}
}

// ── 服务层零值守卫 ──────────────────────────────────────────────────────

// TestVerificationAdminServiceZeroValue 零值服务返回内部错误而不是 panic。
func TestVerificationAdminServiceZeroValue(t *testing.T) {
	var zero *VerificationAdminService
	if _, err := zero.Detail(context.Background(), 508); err == nil {
		t.Error("零值 Detail 必须返回错误")
	}
	if _, err := zero.Unbind(context.Background(), 508, "身份信息与本人不符，需重新认证"); err == nil {
		t.Error("零值 Unbind 必须返回错误")
	}
}

// TestVerificationAdminServiceZeroUserID 会员 ID 为 0 是 422。
func TestVerificationAdminServiceZeroUserID(t *testing.T) {
	f := newVerificationAdminFixture(t)
	if _, err := f.svc.Detail(context.Background(), 0); err == nil {
		t.Fatal("ID 0 必须拒绝")
	} else if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，得到 %v", err)
	}
}

// ── 掩码函数（详情复用，不重复实现） ────────────────────────────────────

// TestMaskRealNameForAdminDetail 钉死详情页的脱敏口径（与会员端同函数）。
func TestMaskRealNameForAdminDetail(t *testing.T) {
	cases := map[string]string{
		"":     "",
		"李":    "*",
		"张三":   "张*",
		"王某某":  "王*某",
		"欧阳修文": "欧**文",
	}
	for in, want := range cases {
		if got := MaskRealName(in); got != want {
			t.Errorf("MaskRealName(%q)=%q，期望 %q", in, got, want)
		}
	}
}
