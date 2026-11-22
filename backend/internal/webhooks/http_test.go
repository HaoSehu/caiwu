package webhooks

// http_test.go —— 实名回调的传输层断言。
//
// # 覆盖矩阵（硬规则要求的四类）
//
//	成功 200：验签通过 → 空体、无信封
//	401：验签失败（且不回显原因）
//	501：验签器未装配 / 桩实现
//	422：报文超限
//	429：限流（且**先于**验签）
//	无鉴权：端点不读 claims（匿名可调用）
//
// # 本文件钉死的两条不变量
//
//  1. **限流先于验签**：超限时 `Verify` 一次都不能被调用（伪造流量不该付出
//     一次公钥运算）。
//  2. **未装配 ≠ 验签失败**：前者 501（能力没做），后者 401（你签名错了）。
//     混用会把运维指向一个注定查不出的方向。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// stubVerifier 是可注入结果的验签替身。
type stubVerifier struct {
	mu      sync.Mutex
	calls   int
	err     error
	gotBody []byte
	gotRC   *RequestContext
	onCall  func()
}

func (s *stubVerifier) Verify(_ context.Context, rc *RequestContext, body []byte) error {
	s.mu.Lock()
	s.calls++
	s.gotBody = append([]byte(nil), body...)
	s.gotRC = rc
	err := s.err
	onCall := s.onCall
	s.mu.Unlock()
	if onCall != nil {
		onCall()
	}
	return err
}

func (s *stubVerifier) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// ── 夹具 ────────────────────────────────────────────────────────────────

type whFixture struct {
	verifier *stubVerifier
	router   chi.Router
}

// newWHFixture 装配一个带替身验签器的 handler。
//
// limiter 传 nil 会让 handler 用兜底限流器；需要精确控制限额的用例
// 传一个自定义 Limiter 并经 opts 设置 Limit。
func newWHFixture(t *testing.T, verifier SignatureVerifier, limiter ratelimit.AllowChecker) *whFixture {
	t.Helper()
	return newWHFixtureWith(t, HandlerDeps{Limiter: limiter}, verifier)
}

// newWHFixtureWith 用完整 deps 装配（需要覆盖 Limit 的用例用）。
func newWHFixtureWith(t *testing.T, deps HandlerDeps, verifier SignatureVerifier) *whFixture {
	t.Helper()
	f := &whFixture{}
	if sv, ok := verifier.(*stubVerifier); ok {
		f.verifier = sv
	}
	if verifier != nil {
		deps.Verifier = verifier
	}
	h, err := NewHandler(deps)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountPublic(r)
	f.router = r
	return f
}

// call 发送一个回调请求（可选 body 与 RemoteAddr）。
func (f *whFixture) call(body string, remoteAddr string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, verificationCallbackPath, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if remoteAddr != "" {
		r.RemoteAddr = remoteAddr
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

func whProblem(t *testing.T, w *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := w.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type=%q，必须 application/problem+json（body=%s）", ct, w.Body.String())
	}
	var p errs.Problem
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatalf("problem 体不是合法 JSON：%v", err)
	}
	return p
}

// ── 成功 ────────────────────────────────────────────────────────────────

// TestCallbackVerified200 验签通过 → 200 空体，且收到原始字节与请求上下文。
func TestCallbackVerified200(t *testing.T) {
	sv := &stubVerifier{}
	f := newWHFixture(t, sv, nil)
	body := `{"certify_id":"cid-1","status":2}`
	w := f.call(body, "203.0.113.7:44321")

	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Fatalf("200 必须空体（契约未声明 content），实际 %q", w.Body.String())
	}
	if sv.callCount() != 1 {
		t.Fatalf("验签应被调用 1 次，实际 %d", sv.callCount())
	}
	// 原始字节必须逐字一致：任何重编码都会让合法签名变成非法。
	if string(sv.gotBody) != body {
		t.Fatalf("验签收到的报文被改写：%s", sv.gotBody)
	}
	if sv.gotRC == nil || sv.gotRC.Method != http.MethodPost {
		t.Fatalf("验签上下文有误：%+v", sv.gotRC)
	}
	if sv.gotRC.Path != verificationCallbackPath {
		t.Fatalf("path = %q", sv.gotRC.Path)
	}
}

// TestCallbackIsAnonymous 端点不读 claims：没有 Authorization 也走验签。
func TestCallbackIsAnonymous(t *testing.T) {
	sv := &stubVerifier{}
	f := newWHFixture(t, sv, nil)
	w := f.call(`{}`, "203.0.113.7:1")
	if w.Code != http.StatusOK {
		t.Fatalf("匿名调用应走验签并 200，实际 %d", w.Code)
	}
	if sv.callCount() != 1 {
		t.Fatal("匿名请求必须进入验签（不得要求 JWT）")
	}
}

// ── 401 ─────────────────────────────────────────────────────────────────

// TestCallbackSignatureInvalid401 验签失败 → 401，且不回显验签器原始错误。
func TestCallbackSignatureInvalid401(t *testing.T) {
	boom := errors.New("hmac mismatch: expected abc got def for body secret-payload")
	sv := &stubVerifier{err: boom}
	f := newWHFixture(t, sv, nil)
	w := f.call(`{"x":1}`, "203.0.113.7:1")

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d：%s", w.Code, w.Body.String())
	}
	p := whProblem(t, w)
	if p.Code != errs.CodeIDNSignatureInvalid {
		t.Fatalf("错误码应为 IDN_SIGNATURE_INVALID，实际 %s", p.Code)
	}
	// 验签器的原始错误可能含报文片段或签名值，绝不能进响应。
	if strings.Contains(w.Body.String(), "secret-payload") {
		t.Fatalf("401 响应不得回显验签器原始错误：%s", w.Body.String())
	}
}

// ── 501 ─────────────────────────────────────────────────────────────────

// TestCallbackNotWired501 未注入验签器 → 501（不是 401、不是 200）。
func TestCallbackNotWired501(t *testing.T) {
	f := newWHFixture(t, nil, nil)
	w := f.call(`{}`, "203.0.113.7:1")
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("未装配应 501，实际 %d：%s", w.Code, w.Body.String())
	}
	p := whProblem(t, w)
	if p.Code != errs.CodePLTNotImplemented {
		t.Fatalf("错误码应为 PLT_NOT_IMPLEMENTED，实际 %s", p.Code)
	}
	for _, want := range []string{"SignatureVerifier", "解除条件"} {
		if !strings.Contains(p.Detail, want) {
			t.Fatalf("detail 必须写明缺什么与解除条件，缺 %q：%s", want, p.Detail)
		}
	}
}

// TestCallbackUnconfiguredStub501 注入显式拒绝桩 → 501（与真实验签失败区分）。
//
// 这是「桩必须能被识别」的可执行断言：若桩的错误被当成普通验签失败，
// 服务商会持续收到 401 并去查自己的密钥——一个注定查不出的方向。
func TestCallbackUnconfiguredStub501(t *testing.T) {
	f := newWHFixture(t, UnconfiguredVerifier{Reason: "缺公钥"}, nil)
	w := f.call(`{}`, "203.0.113.7:1")
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("桩实现应 501，实际 %d：%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "PLT_NOT_IMPLEMENTED") {
		t.Fatalf("错误码应为 PLT_NOT_IMPLEMENTED：%s", w.Body.String())
	}
}

// TestUnconfiguredVerifierAlwaysRejects 桩**永远**返回错误（不得退化成放行）。
func TestUnconfiguredVerifierAlwaysRejects(t *testing.T) {
	var v SignatureVerifier = UnconfiguredVerifier{}
	for _, body := range []string{"", "{}", `{"certify_id":"x"}`} {
		err := v.Verify(context.Background(), &RequestContext{}, []byte(body))
		if !errors.Is(err, ErrVerifierNotConfigured) {
			t.Fatalf("桩必须返回 ErrVerifierNotConfigured，实际 %v", err)
		}
	}
}

// ── 422 ─────────────────────────────────────────────────────────────────

// TestCallbackBodyTooLarge422 超过大小上限 → 422（请求本身的问题）。
func TestCallbackBodyTooLarge422(t *testing.T) {
	sv := &stubVerifier{}
	f := newWHFixture(t, sv, nil)
	body := strings.Repeat("a", MaxCallbackBodyBytes+1024)
	w := f.call(body, "203.0.113.7:1")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超限应 422，实际 %d：%s", w.Code, w.Body.String())
	}
	if sv.callCount() != 0 {
		t.Fatal("报文读不进来就不得验签")
	}
}

// ── 429 ─────────────────────────────────────────────────────────────────

// TestCallbackRateLimited429BeforeVerify **核心顺序断言**：超限时验签一次都不被调用。
func TestCallbackRateLimited429BeforeVerify(t *testing.T) {
	sv := &stubVerifier{}
	// 时钟固定 + Burst=1：第一次放行、第二次必被拒（不会因真实时间流逝补满）。
	limiter := ratelimit.NewMemoryChecker(ratelimit.NewLimiter(func() time.Time { return fixedNow }))
	f := newWHFixtureWith(t, HandlerDeps{
		Limiter: limiter,
		Limit:   ratelimit.Limit{Burst: 1, Interval: time.Hour},
	}, sv)

	if w := f.call(`{}`, "198.51.100.9:1000"); w.Code != http.StatusOK {
		t.Fatalf("首次应 200，实际 %d：%s", w.Code, w.Body.String())
	}
	before := sv.callCount()

	w := f.call(`{}`, "198.51.100.9:1000")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超限应 429，实际 %d：%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got == "" {
		t.Fatal("429 必须带 Retry-After")
	}
	if p := whProblem(t, w); p.Code != errs.CodePLTRateLimited {
		t.Fatalf("错误码应为 PLT_RATE_LIMITED，实际 %s", p.Code)
	}
	if sv.callCount() != before {
		t.Fatal("超限请求不得进入验签（限流必须先于验签）")
	}
}

// TestCallbackRateLimitPerIP 限额按 IP 分桶：不同 IP 互不影响。
//
// 若按全局计数，一个攻击者就能耗光所有人的配额，真实服务商的回调全部 429。
func TestCallbackRateLimitPerIP(t *testing.T) {
	sv := &stubVerifier{}
	limiter := ratelimit.NewMemoryChecker(ratelimit.NewLimiter(func() time.Time { return fixedNow }))
	f := newWHFixtureWith(t, HandlerDeps{
		Limiter: limiter,
		Limit:   ratelimit.Limit{Burst: 1, Interval: time.Hour},
	}, sv)

	if w := f.call(`{}`, "198.51.100.10:1"); w.Code != http.StatusOK {
		t.Fatalf("IP-A 首次应 200，实际 %d", w.Code)
	}
	if w := f.call(`{}`, "198.51.100.10:2"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("IP-A 第二次应 429，实际 %d", w.Code)
	}
	// 另一个 IP 仍有自己的配额。
	if w := f.call(`{}`, "198.51.100.11:1"); w.Code != http.StatusOK {
		t.Fatalf("IP-B 首次应 200（配额必须按 IP 分桶），实际 %d：%s", w.Code, w.Body.String())
	}
}

// TestCallbackNilLimiterStillLimits 未注入限流器时仍使用兜底限流器（不得无限流）。
func TestCallbackNilLimiterStillLimits(t *testing.T) {
	sv := &stubVerifier{}
	f := newWHFixture(t, sv, nil)
	// 兜底限额 Burst=30：连续 40 次同 IP，必然出现 429。
	sawLimit := false
	for i := 0; i < 40; i++ {
		if w := f.call(`{}`, "198.51.100.20:1"); w.Code == http.StatusTooManyRequests {
			sawLimit = true
			break
		}
	}
	if !sawLimit {
		t.Fatal("未注入限流器时仍必须有兜底限流（公开入口不得无限流）")
	}
}

// ── 路由 ────────────────────────────────────────────────────────────────

// TestCallbackRouteMounted 路由必须注册到契约路径上。
func TestCallbackRouteMounted(t *testing.T) {
	f := newWHFixture(t, &stubVerifier{}, nil)
	var got []string
	if err := chi.Walk(f.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		got = append(got, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	want := "POST " + verificationCallbackPath
	for _, g := range got {
		if g == want {
			return
		}
	}
	t.Fatalf("缺少路由 %q，实际 %v", want, got)
}

// TestNewHandlerAllowsNilVerifier 构造**不**因验签器缺失而失败（端点仍要能挂载并 501）。
func TestNewHandlerAllowsNilVerifier(t *testing.T) {
	if _, err := NewHandler(HandlerDeps{}); err != nil {
		t.Fatalf("验签器缺失不应导致构造失败（否则整个 API 起不来）：%v", err)
	}
}

// ── 辅助 ────────────────────────────────────────────────────────────────

// fixedNow 是限流测试的固定时刻（避免真实时钟在断言间补满令牌）。
var fixedNow = time.Date(2026, 11, 22, 5, 0, 0, 0, time.UTC)
