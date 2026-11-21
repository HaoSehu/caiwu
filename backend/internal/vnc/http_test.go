package vnc

// http_test.go —— 兑换端点的传输层断言。
//
// # 覆盖矩阵（硬规则要求的四类）
//
//	成功 200：返回 VncConnection + Cache-Control: no-store
//	401：无 claims
//	403：admin 令牌 / 非数字 subject / subject=0
//	404：不存在、别人的票券、形状非法
//	410：曾签发（墓碑）但票券已用/过期
//	500：存储故障、载荷损坏
//
// 全部用例用 httptest + 内存替身驱动，不触 Redis、不签发真实 JWT。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ────────────────────────────────────────────────────────────────

type httpFixture struct {
	store  *memStore
	svc    *RedeemService
	claims *authz.Claims
	router chi.Router
}

func newHTTPFixture(t *testing.T) *httpFixture {
	t.Helper()
	f := &httpFixture{store: newMemStore()}
	f.svc = newTestService(t, f.store)

	h, err := NewHandler(HandlerDeps{
		Redeem: f.svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountClient(r)
	f.router = r
	return f
}

func (f *httpFixture) asClient(sub string) {
	f.claims = &authz.Claims{Subject: sub, Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}
}

func (f *httpFixture) asAdmin() {
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
}

func (f *httpFixture) get(ticket string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/client/vnc_tickets/"+ticket, http.NoBody)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

func decodeData[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type=%q", ct)
	}
	var env struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    T      `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON：%v（body=%s）", err, w.Body.String())
	}
	if env.Code != 0 || env.Message != "ok" {
		t.Fatalf("信封应为 code=0/message=ok，实际 %d/%q", env.Code, env.Message)
	}
	return env.Data
}

func decodeProblem(t *testing.T, w *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := w.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("错误响应 Content-Type=%q，必须 application/problem+json（body=%s）", ct, w.Body.String())
	}
	var p errs.Problem
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatalf("problem 体不是合法 JSON：%v", err)
	}
	return p
}

// ── 成功 ────────────────────────────────────────────────────────────────

// TestHTTPRedeemOK 200 + VncConnection + no-store。
func TestHTTPRedeemOK(t *testing.T) {
	f := newHTTPFixture(t)
	f.asClient("508")
	store := f.store
	store.seedTicket(t, testTicket, samplePayload(), true)

	w := f.get(testTicket)
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control=%q，必须 no-store（会话令牌是一次性凭据）", got)
	}
	dto := decodeData[struct {
		RelayURL  string `json:"relay_url"`
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}](t, w)
	if dto.RelayURL != testRelayURL {
		t.Fatalf("relay_url=%q", dto.RelayURL)
	}
	if len(dto.Token) != sessionBytes*2 {
		t.Fatalf("token 长度=%d", len(dto.Token))
	}
	if _, err := time.Parse(time.RFC3339, dto.ExpiresAt); err != nil {
		t.Fatalf("expires_at 不是 RFC3339：%q", dto.ExpiresAt)
	}
	// 响应不得回显票券原文（它已失效，但回显仍是无谓的凭据复制）。
	if w.Body.String() == "" || contains(w.Body.String(), testTicket) {
		t.Fatalf("响应不得包含票券原文：%s", w.Body.String())
	}
}

// ── 401 / 403 ───────────────────────────────────────────────────────────

// TestHTTPRedeemUnauthenticated401 无 claims → 401。
func TestHTTPRedeemUnauthenticated401(t *testing.T) {
	f := newHTTPFixture(t)
	w := f.get(testTicket)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d：%s", w.Code, w.Body.String())
	}
	if p := decodeProblem(t, w); p.Code != errs.CodeIDNUnauthenticated {
		t.Fatalf("错误码应为 IDN_UNAUTHENTICATED，实际 %s", p.Code)
	}
}

// TestHTTPRedeemAdminToken403 管理端令牌不得兑换会员票券。
func TestHTTPRedeemAdminToken403(t *testing.T) {
	f := newHTTPFixture(t)
	f.asAdmin()
	f.store.seedTicket(t, testTicket, samplePayload(), true)
	w := f.get(testTicket)
	if w.Code != http.StatusForbidden {
		t.Fatalf("应 403，实际 %d：%s", w.Code, w.Body.String())
	}
}

// TestHTTPRedeemBadSubject403 subject 非数字或为 0 → 403（不得回退成 0 后继续）。
func TestHTTPRedeemBadSubject403(t *testing.T) {
	for _, sub := range []string{"abc", "0", "-1", ""} {
		f := newHTTPFixture(t)
		f.asClient(sub)
		w := f.get(testTicket)
		if w.Code != http.StatusForbidden {
			t.Fatalf("subject=%q 应 403，实际 %d：%s", sub, w.Code, w.Body.String())
		}
	}
}

// ── 404 / 410 ───────────────────────────────────────────────────────────

// TestHTTPRedeemNotFound404 未知票券 → 404。
func TestHTTPRedeemNotFound404(t *testing.T) {
	f := newHTTPFixture(t)
	f.asClient("1")
	w := f.get(testTicket)
	if w.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", w.Code, w.Body.String())
	}
	if p := decodeProblem(t, w); p.Code != errs.CodePLTNotFound {
		t.Fatalf("错误码应为 PLT_NOT_FOUND，实际 %s", p.Code)
	}
}

// TestHTTPRedeemOtherUser404 别人的票券必须与「不存在」同形（404，不是 403）。
func TestHTTPRedeemOtherUser404(t *testing.T) {
	f := newHTTPFixture(t)
	f.asClient("999")
	f.store.seedTicket(t, testTicket, samplePayload(), true)
	w := f.get(testTicket)
	if w.Code != http.StatusNotFound {
		t.Fatalf("越权必须 404（与不存在同形），实际 %d：%s", w.Code, w.Body.String())
	}
	if p := decodeProblem(t, w); p.Code != errs.CodePLTNotFound {
		t.Fatalf("错误码应为 PLT_NOT_FOUND，实际 %s", p.Code)
	}
}

// TestHTTPRedeemMalformedTicket404 形状非法同样 404（不泄露形状校验的存在）。
func TestHTTPRedeemMalformedTicket404(t *testing.T) {
	f := newHTTPFixture(t)
	f.asClient("1")
	for _, raw := range []string{"short", "XYZ", "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"} {
		w := f.get(raw)
		if w.Code != http.StatusNotFound {
			t.Fatalf("形状 %q 应 404，实际 %d", raw, w.Code)
		}
	}
}

// TestHTTPRedeemGone410 已用/过期（墓碑在）→ 410，且响应体是 problem+json。
func TestHTTPRedeemGone410(t *testing.T) {
	f := newHTTPFixture(t)
	f.asClient("508")
	f.store.seedTicket(t, testTicket, samplePayload(), true)
	// 先兑换一次把票券消费掉（墓碑仍在）。
	if w := f.get(testTicket); w.Code != http.StatusOK {
		t.Fatalf("首次兑换应 200，实际 %d：%s", w.Code, w.Body.String())
	}
	w := f.get(testTicket)
	if w.Code != http.StatusGone {
		t.Fatalf("第二次兑换应 410，实际 %d：%s", w.Code, w.Body.String())
	}
	p := decodeProblem(t, w)
	if p.Status != http.StatusGone {
		t.Fatalf("problem.status=%d，应为 410", p.Status)
	}
	if p.Code != localCodeTicketGone {
		t.Fatalf("problem.code=%s", p.Code)
	}
	if p.Detail == "" {
		t.Fatal("410 必须给出可操作说明（请重新获取）")
	}
}

// ── 500 ─────────────────────────────────────────────────────────────────

// TestHTTPRedeemStoreFailure500 存储故障 → 500，且不泄露内部细节。
func TestHTTPRedeemStoreFailure500(t *testing.T) {
	f := newHTTPFixture(t)
	f.asClient("1")
	f.store.takeErr = errors.New("redis: connection refused secret-dsn")
	w := f.get(testTicket)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d：%s", w.Code, w.Body.String())
	}
	if contains(w.Body.String(), "secret-dsn") {
		t.Fatalf("500 响应不得泄露内部错误：%s", w.Body.String())
	}
}

// TestHTTPRedeemCorruptPayload500 载荷损坏 → 500（不是 404：那是我方缺陷）。
func TestHTTPRedeemCorruptPayload500(t *testing.T) {
	f := newHTTPFixture(t)
	f.asClient("1")
	f.store.mu.Lock()
	f.store.tickets[TicketKey(testTicket)] = []byte("broken")
	f.store.mu.Unlock()

	w := f.get(testTicket)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("载荷损坏应 500，实际 %d：%s", w.Code, w.Body.String())
	}
}

// ── 构造与路由 ──────────────────────────────────────────────────────────

// TestNewHandlerFailClosed 构造期拒绝缺失依赖。
func TestNewHandlerFailClosed(t *testing.T) {
	svc := newTestService(t, newMemStore())
	claims := func(context.Context) (*authz.Claims, bool) { return nil, false }
	cases := map[string]HandlerDeps{
		"nil redeem": {ClaimsFrom: claims},
		"nil claims": {Redeem: svc},
	}
	for name, deps := range cases {
		if _, err := NewHandler(deps); err == nil {
			t.Fatalf("%s 必须被拒绝", name)
		}
	}
}

// TestHTTPRouteMounted 路由必须由 MountClient 注册到契约路径。
func TestHTTPRouteMounted(t *testing.T) {
	f := newHTTPFixture(t)
	var got []string
	if err := chi.Walk(f.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		got = append(got, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	want := "GET /client/vnc_tickets/{ticket}"
	for _, g := range got {
		if g == want {
			return
		}
	}
	t.Fatalf("缺少路由 %q，实际 %v", want, got)
}

// contains 是 strings.Contains 的小包装（避免为一处比较再引一个 import）。
func contains(s, sub string) bool {
	if sub == "" {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
