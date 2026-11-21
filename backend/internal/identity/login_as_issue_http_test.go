package identity

// login_as_issue_http_test.go —— 代登录**签发端**（adminCreateLoginAs）的传输层断言。
//
// 每个端点覆盖五类路径（与 service_ops_test.go 同一验收口径）：
//
//	201（成功 + Location + 响应形状）
//	401（无 claims —— 匿名请求）
//	403（claims 类型不对 / 会员被禁用）
//	404（目标会员不存在）
//	500（依赖故障 —— 兑换码存储写失败、控制台地址未配置）
//
// 另加：422（路径参数非法）、429（按管理员限流）、审计落库、
// 以及「签发 → 兑换」两半拼起来的端到端用例——单独测任一半都证明不了
// 协议是闭环的。
//
// 全部用 httptest + 内存替身驱动，不触数据库、不签发真实 JWT。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// asAdmin 让后续请求以管理员 1 身份通过鉴权。
//
// 固定为 1 而不是参数化：本文件的端点都不按操作者 ID 分叉，传不同值不会
// 走到新分支，参数化只会制造「以为测了两种情况」的错觉。
func (f *mfaHTTPFixture) asAdmin() {
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
}

// asClient 让后续请求以会员身份通过鉴权（用于 403 路径）。
func (f *mfaHTTPFixture) asClient() {
	f.claims = &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}
}

// TestAdminCreateLoginAs 成功：201 + Location + 码/到期/控制台地址/会员摘要。
func TestAdminCreateLoginAs(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "test-agent")
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，得到 %d（%s）", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc != "/api/v1/admin/auth/login_as/exchange" {
		t.Fatalf("Location = %q，应指向兑换端点", loc)
	}
	var body adminLoginAsIssueResponse
	decodeData(t, w, &body)
	if body.ExchangeCode == "" || body.LoginCode != body.ExchangeCode {
		t.Fatalf("exchange_code 与兼容字段 login_code 必须同值且非空：%+v", body)
	}
	if body.ExpiresAt == "" || body.ExpiresIn != int(loginAsCodeTTL.Seconds()) {
		t.Fatalf("expires_at / expires_in 不符：%+v", body)
	}
	if !strings.HasSuffix(body.TargetURL, "/client/login-as") {
		t.Fatalf("target_url 必须是客户端代登录页：%q", body.TargetURL)
	}
	if body.User.ID != "508" || body.User.Account != "user@example.com" {
		t.Fatalf("user 摘要不符：%+v", body.User)
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("Content-Type = %q", w.Header().Get("Content-Type"))
	}
	// 兑换码只在响应里出现一次：缓存头必须阻止中间层留存。
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("承载一次性凭证的响应必须 no-store：Cache-Control=%q", cc)
	}
}

// TestAdminCreateLoginAsThenExchange 签发 → 兑换闭环（同一 UA）。
func TestAdminCreateLoginAsThenExchange(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "test-agent")
	if w.Code != http.StatusCreated {
		t.Fatalf("签发失败：%d（%s）", w.Code, w.Body.String())
	}
	var issued adminLoginAsIssueResponse
	decodeData(t, w, &issued)

	w = f.do(t, http.MethodPost, "/admin/auth/login_as/exchange",
		`{"exchange_code":"`+issued.ExchangeCode+`"}`, "test-agent")
	if w.Code != http.StatusOK {
		t.Fatalf("兑换失败：%d（%s）", w.Code, w.Body.String())
	}
	var exchanged loginAsExchangeResponse
	decodeData(t, w, &exchanged)
	if exchanged.AccessToken == "" || exchanged.User.ID != "508" {
		t.Fatalf("兑换结果不符：%+v", exchanged)
	}
}

// TestAdminCreateLoginAs401 匿名请求必须 401。
func TestAdminCreateLoginAs401(t *testing.T) {
	f := newMFAHTTPFixture(t)
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("缺 claims 必须 401，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateLoginAs403 客户端令牌打管理端必须 403。
func TestAdminCreateLoginAs403(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asClient()
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("client 端令牌必须 403，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateLoginAs404 目标会员不存在必须 404。
func TestAdminCreateLoginAs404(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/identity/users/999999/login_as", "", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("会员不存在必须 404，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateLoginAs422 路径 ID 非正整数必须 422。
func TestAdminCreateLoginAs422(t *testing.T) {
	for _, id := range []string{"0", "abc", "-1"} {
		f := newMFAHTTPFixture(t)
		f.asAdmin()
		w := f.do(t, http.MethodPost, "/admin/identity/users/"+id+"/login_as", "", "")
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("id=%q 应 422，得到 %d（%s）", id, w.Code, w.Body.String())
		}
	}
}

// TestAdminCreateLoginAsDisabledUser 目标会员被禁用必须 403（不得签发）。
func TestAdminCreateLoginAsDisabledUser(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asAdmin()
	u := f.users.users[508]
	u.Status = UserDisabled

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("禁用会员必须 403，得到 %d（%s）", w.Code, w.Body.String())
	}
	if got := problemCode(t, w); got != errs.CodeIDNAccountDisabled {
		t.Fatalf("应为 IDN_ACCOUNT_DISABLED，得到 %s", got)
	}
}

// TestAdminCreateLoginAsStoreFailure 兑换码写不进存储必须 500（不得返回空码）。
func TestAdminCreateLoginAsStoreFailure(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asAdmin()
	f.codes.putErr = errs.New(errs.CodePLTInternal, "redis down")

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("存储故障必须 500，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateLoginAsConsoleUnconfigured 控制台地址未配置必须 500，且不得签发。
func TestAdminCreateLoginAsConsoleUnconfigured(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asAdmin()
	f.console.base = ""

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("未配置控制台地址必须 500，得到 %d（%s）", w.Code, w.Body.String())
	}
	if len(f.codes.data) != 0 {
		t.Fatal("签发失败时不得留下兑换码")
	}
}

// TestAdminCreateLoginAsRateLimited 按管理员限流：超过 10 次必须 429 + Retry-After。
func TestAdminCreateLoginAsRateLimited(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asAdmin()
	for i := 0; i < loginAsIssueLimit.Burst; i++ {
		if w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", ""); w.Code != http.StatusCreated {
			t.Fatalf("第 %d 次应 201，得到 %d（%s）", i+1, w.Code, w.Body.String())
		}
	}
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超限必须 429，得到 %d（%s）", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("429 必须带 Retry-After")
	}
	if got := problemCode(t, w); got != errs.CodePLTRateLimited {
		t.Fatalf("应为 PLT_RATE_LIMITED，得到 %s", got)
	}
}

// TestAdminCreateLoginAsAudited 签发必须写审计（谁给谁发了码）。
func TestAdminCreateLoginAsAudited(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "")
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，得到 %d（%s）", w.Code, w.Body.String())
	}
	events := f.loginAsAuditorEvents()
	if len(events) != 1 {
		t.Fatalf("应写 1 条签发审计，得到 %d", len(events))
	}
	ev := events[0]
	if ev.Action != ActionAdminLoginAsIssue || ev.AdminID != 1 || ev.TargetUserID != 508 {
		t.Fatalf("审计内容不符：%+v", ev)
	}
}

// TestAdminCreateLoginAsEmptyUA 空 UA 不绑定设备摘要（兑换时任意 UA 可用）。
func TestAdminCreateLoginAsEmptyUA(t *testing.T) {
	f := newMFAHTTPFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/login_as", "", "")
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，得到 %d（%s）", w.Code, w.Body.String())
	}
	var issued adminLoginAsIssueResponse
	decodeData(t, w, &issued)
	w = f.do(t, http.MethodPost, "/admin/auth/login_as/exchange",
		`{"exchange_code":"`+issued.ExchangeCode+`"}`, "another-agent")
	if w.Code != http.StatusOK {
		t.Fatalf("空 UA 未绑定设备时任意 UA 应可兑换，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// loginAsAuditorEvents 读夹具里的代登录审计（签发与兑换共用同一实例）。
func (f *mfaHTTPFixture) loginAsAuditorEvents() []LoginAsAuditEvent {
	return f.loginAsAuditor.events
}

// TestLoginAsIssuerContract 编译期确认 LoginAsService 满足签发契约。
func TestLoginAsIssuerContract(t *testing.T) {
	var _ LoginAsIssuer = (*LoginAsService)(nil)
	var svc *LoginAsService
	if _, err := svc.Issue(context.Background(), 1, 508, "", ""); err == nil {
		t.Fatal("零值 LoginAsService 必须拒绝（fail-closed）")
	}
}

// TestMountAdminLoginAsGuarded 未装配签发能力时路由**不注册**（404 而非 500）。
//
// 与 `Mount*` 的既有裁决一致：缺依赖时端点消失比「挂上一个必然 500 的处理器」
// 更诚实——前者前端拿到 404 会去看装配，后者只会得到一个无法归因的服务端错误。
func TestMountAdminLoginAsGuarded(t *testing.T) {
	mux := chi.NewRouter()
	h := &MFAHandler{}
	h.MountAdminLoginAs(mux)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/identity/users/508/login_as", http.NoBody)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未装配时必须 404，得到 %d", rec.Code)
	}
}

// TestNewMFAHandlerAcceptsIssueOnly 只有签发端也必须能构造（兑换端可缺席）。
func TestNewMFAHandlerAcceptsIssueOnly(t *testing.T) {
	h, err := NewMFAHandler(MFAHandlerDeps{
		Base:         &Handler{},
		LoginAsIssue: &LoginAsService{},
	})
	if err != nil {
		t.Fatalf("只装配签发端应能构造：%v", err)
	}
	if h.loginAsIssue == nil {
		t.Fatal("签发端未保留")
	}
}

// TestNewMFAHandlerRejectsAllEmpty 三种能力全空必须拒绝构造。
func TestNewMFAHandlerRejectsAllEmpty(t *testing.T) {
	if _, err := NewMFAHandler(MFAHandlerDeps{Base: &Handler{}}); err == nil {
		t.Fatal("MFA / LoginAs / LoginAsIssue 全空必须拒绝")
	}
}
