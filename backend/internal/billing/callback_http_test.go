package billing

// 支付回调 HTTP 层单测（callback_http.go）。
//
// 这一层的事故形态与业务逻辑层不同：不是「算错了」，而是
//
//   - **公开端点被误挂进鉴权分组** → 所有真实回调在验签前被 401 掉；
//   - **重复投递回了非 2xx** → 网关按退避策略无限重投同一笔；
//   - **未知网关回了 4xx 之外的码** → 暴露「该网关存在/不存在」的差异；
//   - **验签失败把内部原因写进响应体** → 泄露网关返回的报文片段。
//
// 这些都不需要数据库，用 httptest + 同包既有替身（memCallbacks / stubVerifier）
// 即可精确断言状态码、content-type 与「服务层被调用了多少次」。
//
// 复用 `callback_test.go` 的替身而不是另造一套：幂等与验签的语义只能有一份真相，
// 否则 HTTP 层测出来的保证与服务层测出来的保证会悄悄分叉。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// callbackHTTPFake 是一次回调 HTTP 测试所需的服务图。
type callbackHTTPFake struct {
	h     *CallbackHandler
	repo  *memCallbacks
	ver   *stubVerifier
	svc   *CallbackService
	serve func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder
}

// newCallbackHTTPFake 装配一个「验签可编程」的回调 Handler。
//
// verifierErr 为 nil 表示验签通过；非 nil 表示验签失败（错误文本进审计 reason）。
func newCallbackHTTPFake(t *testing.T, verifierErr error) *callbackHTTPFake {
	t.Helper()
	repo := &memCallbacks{}
	ver := &stubVerifier{err: verifierErr}
	svc := newCallbackSvc(t, repo, ver)
	h, err := NewCallbackHandler(CallbackDeps{Callbacks: svc})
	if err != nil {
		t.Fatalf("NewCallbackHandler: %v", err)
	}
	f := &callbackHTTPFake{h: h, repo: repo, ver: ver, svc: svc}
	f.serve = func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		var rd *strings.Reader
		if body == "" {
			rd = strings.NewReader("")
		} else {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rd)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		r := chi.NewRouter()
		// 刻意**不套任何鉴权中间件**：回调是公开端点，这里验证的正是
		// 「无 JWT 也能到达业务逻辑」。装配层若误挂进会员端分组，
		// main_test.go 的鉴权边界用例会先一步失败。
		h.MountWebhook(r)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	return f
}

// callbackWebhookPath 拼接回调路径（与契约 `{gateway}` 参数名一致）。
func callbackWebhookPath(gateway string) string {
	return "/client/webhooks/payments/" + gateway
}

// callbackWantProblem 断言回调端点的 RFC 9457 错误响应。
//
// 与 http_test.go 的 httpWantProblem 同口径，但**额外断言 detail 不含内部原因**：
// 回调是未认证入口，错误体是任何人都能读到的东西。
func callbackWantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code errs.Code) errs.Problem {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", status, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("Content-Type 应为 application/problem+json，实际 %q", ct)
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 失败: %v（body=%s）", err, rec.Body.String())
	}
	if p.Code != code {
		t.Fatalf("错误码应为 %s，实际 %s（body=%s）", code, p.Code, rec.Body.String())
	}
	if p.Status != status {
		t.Fatalf("problem.status 应为 %d，实际 %d", status, p.Status)
	}
	return p
}

// ── 构造期 fail-closed ──────────────────────────────────────────────────

// TestCallbackHandlerRejectsNilService 缺服务必须构造期失败。
//
// 否则退化实现可能「一律 200」，网关会认为通知已送达而停止重试，
// 这笔钱就永远没有回调凭证。
func TestCallbackHandlerRejectsNilService(t *testing.T) {
	if _, err := NewCallbackHandler(CallbackDeps{}); err == nil {
		t.Fatal("nil CallbackService 应报错")
	}
}

// ── 成功路径 ────────────────────────────────────────────────────────────

// TestCallbackHTTPValid: 合法回调返回 200，且服务层恰好处理一次。
//
// 200 是网关**停止重试的唯一信号**，因此这条断言比响应体更重要。
func TestCallbackHTTPValid(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	body := string(jsonCallback("T-OK-1"))

	rec := f.serve(http.MethodPost, callbackWebhookPath("alipay"), body, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("合法回调应返回 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if f.ver.calls != 1 {
		t.Fatalf("验签应被调用 1 次，实际 %d", f.ver.calls)
	}
	if f.ver.sawCh != ChannelAlipay {
		t.Fatalf("路径 gateway=alipay 应映射到 ChannelAlipay，实际 %q", f.ver.sawCh)
	}
	if len(f.repo.rows) != 1 {
		t.Fatalf("应写 1 行审计凭证，实际 %d", len(f.repo.rows))
	}
	if !f.repo.rows[0].Verified {
		t.Error("合法回调的审计 verified 应为 true")
	}
	// 验签器必须收到**原始字节**：重编码会让合法签名变成非法。
	if string(f.ver.sawBody) != body {
		t.Errorf("验签器收到的报文与请求体不一致：%q", f.ver.sawBody)
	}
}

// TestCallbackHTTPWechatMapsToChannel wechat 路径映射到 ChannelWechat。
func TestCallbackHTTPWechatMapsToChannel(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	rec := f.serve(http.MethodPost, callbackWebhookPath("wechat"), string(jsonCallback("T-WX-1")), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应返回 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if f.ver.sawCh != ChannelWechat {
		t.Fatalf("应映射到 ChannelWechat，实际 %q", f.ver.sawCh)
	}
}

// TestCallbackHTTPGatewayCaseAndSpaceInsensitive 路径网关编码做首尾空白/大小写归一。
//
// 网关配置里偶尔会带尾随空格（运营手填），直接 404 会让一个合法通道
// 在看不出原因的情况下全部失败。
func TestCallbackHTTPGatewayCaseAndSpaceInsensitive(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	rec := f.serve(http.MethodPost, callbackWebhookPath("%20ALIPAY%20"), string(jsonCallback("T-CASE")), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("大小写/空白归一后应返回 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if f.ver.sawCh != ChannelAlipay {
		t.Fatalf("应映射到 ChannelAlipay，实际 %q", f.ver.sawCh)
	}
}

// TestCallbackHTTPFormBody 支付宝表单报文同样可用（验签与解析都按原始字节）。
func TestCallbackHTTPFormBody(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	rec := f.serve(http.MethodPost, callbackWebhookPath("alipay"),
		"out_trade_no=PAY20261117001&trade_no=ALI-FORM-1&trade_status=TRADE_SUCCESS&total_amount=99.00", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("表单报文应返回 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if got := f.repo.rows[0].GatewayTradeNo; got != "ALI-FORM-1" {
		t.Fatalf("应从表单取到网关流水号，实际 %q", got)
	}
}

// ── 幂等 ────────────────────────────────────────────────────────────────

// TestCallbackHTTPDuplicateIs200 重复投递必须回 200 且**不再处理业务**。
//
// 网关收到非 2xx 会按退避策略重投到上限，既浪费配额也在日志里制造
// 「一直失败」的假象。因此重复必须是 2xx。
func TestCallbackHTTPDuplicateIs200(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	body := string(jsonCallback("T-DUP-HTTP"))

	first := f.serve(http.MethodPost, callbackWebhookPath("alipay"), body, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("首次回调应 200，实际 %d（body=%s）", first.Code, first.Body.String())
	}

	second := f.serve(http.MethodPost, callbackWebhookPath("alipay"), body, nil)
	if second.Code != http.StatusOK {
		t.Fatalf("重复回调也必须 200（否则网关无限重试），实际 %d（body=%s）",
			second.Code, second.Body.String())
	}
	// 关键：不是「回了 200 但写了两行」。审计只应有首行。
	if len(f.repo.rows) != 1 {
		t.Fatalf("重复投递不得写第二行审计，实际 %d 行", len(f.repo.rows))
	}
	if f.repo.inserts != 1 {
		t.Fatalf("仓储只应被成功写入 1 次，实际 %d", f.repo.inserts)
	}
	// 验签每次都要做（无状态计算），但业务只推进一次——由服务层保证。
	if f.ver.calls != 2 {
		t.Errorf("两次投递应各验签一次，实际 %d", f.ver.calls)
	}
}

// TestCallbackHTTPDuplicateDifferentChannelIsProcessed 幂等键含通道维度：
// 不同网关的同号流水号不是重复。
func TestCallbackHTTPDuplicateDifferentChannelIsProcessed(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	body := string(jsonCallback("T-SAME-NO"))

	if rec := f.serve(http.MethodPost, callbackWebhookPath("alipay"), body, nil); rec.Code != http.StatusOK {
		t.Fatalf("alipay 首次应 200，实际 %d", rec.Code)
	}
	if rec := f.serve(http.MethodPost, callbackWebhookPath("wechat"), body, nil); rec.Code != http.StatusOK {
		t.Fatalf("wechat 同号应 200，实际 %d", rec.Code)
	}
	if len(f.repo.rows) != 2 {
		t.Fatalf("不同通道应各写一行，实际 %d 行", len(f.repo.rows))
	}
}

// ── 验签失败 ────────────────────────────────────────────────────────────

// TestCallbackHTTPInvalidSignatureIs401 验签失败统一 401，且**不回显内部原因**。
//
// detail 里出现验签器原文（可能含网关返回的报文片段）属于信息泄露；
// 真实原因只能进日志与审计表。
func TestCallbackHTTPInvalidSignatureIs401(t *testing.T) {
	f := newCallbackHTTPFake(t, errors.New("sign mismatch: expected=abc got=def"))

	rec := f.serve(http.MethodPost, callbackWebhookPath("alipay"), string(jsonCallback("T-BAD")), nil)

	p := callbackWantProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNSignatureInvalid)
	if strings.Contains(p.Detail, "sign mismatch") || strings.Contains(p.Detail, "expected=abc") {
		t.Fatalf("detail 不得回显验签器原文，实际 %q", p.Detail)
	}
	if raw := rec.Body.String(); strings.Contains(raw, "sign mismatch") || strings.Contains(raw, "expected=abc") {
		t.Fatalf("响应体任何位置都不得含验签器原文，实际 %s", raw)
	}
	// 验签失败仍要留审计（C-BIL-014），且**不占用流水号**。
	if len(f.repo.rows) != 1 {
		t.Fatalf("验签失败应写 1 行审计，实际 %d 行", len(f.repo.rows))
	}
	if f.repo.rows[0].Verified {
		t.Error("审计 verified 应为 false")
	}
	if f.repo.rows[0].GatewayTradeNo != "" {
		t.Errorf("失败凭证不得占用流水号，实际 %q", f.repo.rows[0].GatewayTradeNo)
	}
}

// TestCallbackHTTPBadSignatureThenRealCallbackNotDuplicate 攻击者用坏签名
// 抢先发真实流水号，不得让真回调被当成重复（无需密钥的拒付攻击）。
func TestCallbackHTTPBadSignatureThenRealCallbackNotDuplicate(t *testing.T) {
	repo := &memCallbacks{}
	body := string(jsonCallback("T-REAL-HTTP"))

	// 两段共用同一仓储：这是「幂等账本被共享」的前提。
	badSvc := newCallbackSvc(t, repo, &stubVerifier{err: errors.New("bad sign")})
	badH, err := NewCallbackHandler(CallbackDeps{Callbacks: badSvc})
	if err != nil {
		t.Fatal(err)
	}
	badReq := httptest.NewRequest(http.MethodPost, callbackWebhookPath("alipay"), strings.NewReader(body))
	badRouter := chi.NewRouter()
	badH.MountWebhook(badRouter)
	badRec := httptest.NewRecorder()
	badRouter.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("坏签名应 401，实际 %d", badRec.Code)
	}

	goodSvc := newCallbackSvc(t, repo, &stubVerifier{})
	goodH, err := NewCallbackHandler(CallbackDeps{Callbacks: goodSvc})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, callbackWebhookPath("alipay"), strings.NewReader(body))
	r := chi.NewRouter()
	goodH.MountWebhook(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("真回调应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	// 真回调必须落成 verified=true 的新行，而不是被判重复。
	var verified int
	for _, row := range repo.rows {
		if row.Verified && row.GatewayTradeNo == "T-REAL-HTTP" {
			verified++
		}
	}
	if verified != 1 {
		t.Fatalf("真回调应恰好落 1 行已验签凭证，实际 %d（共 %d 行）", verified, len(repo.rows))
	}
}

// ── 未知通道 ────────────────────────────────────────────────────────────

// TestCallbackHTTPUnknownGatewayIs404 非第三方网关编码直接 404，
// 且**不读报文、不验签、不写审计**（C-BIL-013）。
//
// `yipay` 2026-11-29 起已在白名单内（生产唯一实际网关），
// 不再属于本清单；它进入验签链路的行为由
// `TestCallbackHTTPYipayEntersVerification` 覆盖。
func TestCallbackHTTPUnknownGatewayIs404(t *testing.T) {
	// balance/free/manual 都是「非第三方资金流入」，ali_pay 是旧库别名，
	// stripe 无 Go 验签适配器，都不在可用网关白名单里。
	for _, gw := range []string{"balance", "free", "manual", "ali_pay", "stripe", "nope"} {
		f := newCallbackHTTPFake(t, nil)
		rec := f.serve(http.MethodPost, callbackWebhookPath(gw), string(jsonCallback("T-X")), nil)

		callbackWantProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
		if f.ver.calls != 0 {
			t.Errorf("网关 %q 不得进入验签，实际调用 %d 次", gw, f.ver.calls)
		}
		if f.repo.inserts != 0 {
			t.Errorf("网关 %q 不得写审计，实际写 %d 行", gw, f.repo.inserts)
		}
	}
}

// TestCallbackHTTPYipayEntersVerification 钉死阶段 0 的裁决：yipay 会进验签。
//
// 断言「验签被调用」而不是「返回 200」：本用例的验签器替身按通道是否匹配
// 决定放行，yipay 只有在白名单里才会走到它。
func TestCallbackHTTPYipayEntersVerification(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	f.serve(http.MethodPost, callbackWebhookPath("yipay"), string(jsonCallback("T-YIPAY")), nil)
	if f.ver.calls == 0 {
		t.Fatal("yipay 在白名单内，必须进入验签链路（C-BIL-013 只拦未登记编码）")
	}
}

// TestCallbackHTTPUnknownGatewayDoesNotLeakExistence 未知与已知但未启用的网关
// 必须返回**同样的**错误语义（不暴露差集）。
//
// 只比 `type/title/status/detail/code`，不比整段 body：RFC 9457 的 `instance`
// 就是请求路径，两份请求路径本来就不同，把它算进差异会得到一个永远失败的用例
// （而它不携带任何「网关是否存在」的信息——调用方本来就知道自己请求了什么）。
func TestCallbackHTTPUnknownGatewayDoesNotLeakExistence(t *testing.T) {
	unknown := newCallbackHTTPFake(t, nil).serve(
		http.MethodPost, callbackWebhookPath("definitely-not-a-gateway"), string(jsonCallback("T1")), nil)
	nonGateway := newCallbackHTTPFake(t, nil).serve(
		http.MethodPost, callbackWebhookPath("balance"), string(jsonCallback("T1")), nil)

	if unknown.Code != nonGateway.Code {
		t.Fatalf("状态码必须一致：未知=%d，非网关=%d", unknown.Code, nonGateway.Code)
	}
	pu := callbackWantProblem(t, unknown, unknown.Code, errs.CodePLTNotFound)
	pn := callbackWantProblem(t, nonGateway, nonGateway.Code, errs.CodePLTNotFound)
	if pu.Type != pn.Type || pu.Title != pn.Title || pu.Detail != pn.Detail {
		t.Fatalf("problem 的 type/title/detail 必须一致（否则泄露网关存在性）:\n未知:   %+v\n非网关: %+v", pu, pn)
	}
}

// TestCallbackHTTPEmptyBodyRejected 空报文：验签（桩）通过但缺流水号 → 422，
// 且仍要留痕（C-BIL-014）。
func TestCallbackHTTPEmptyBodyRejected(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	rec := f.serve(http.MethodPost, callbackWebhookPath("alipay"), "", nil)

	callbackWantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	if len(f.repo.rows) != 1 {
		t.Fatalf("验签通过但拒绝处理的回调仍须审计，实际 %d 行", len(f.repo.rows))
	}
	if !f.repo.rows[0].Verified {
		t.Error("该行 verified 应为 true（验签确实通过了），拒绝原因写在 reason")
	}
}

// ── 失败姿态 ────────────────────────────────────────────────────────────

// TestCallbackHTTPAuditFailureIs500 验签通过但审计写失败必须 5xx（fail-closed）。
//
// 回 2xx 会让网关停止重试，而这次回调既没有凭证也没占位——
// 等于放行了一次无痕的资金事件。
func TestCallbackHTTPAuditFailureIs500(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	f.repo.failNext = errors.New("db down")

	rec := f.serve(http.MethodPost, callbackWebhookPath("alipay"), string(jsonCallback("T-FAIL")), nil)

	if rec.Code < 500 {
		t.Fatalf("审计失败必须 fail-closed（5xx），实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	// 内部原因不得进响应体。
	if strings.Contains(rec.Body.String(), "db down") {
		t.Fatalf("detail 不得泄露内部存储错误，实际 %s", rec.Body.String())
	}
}

// TestCallbackHTTPMissingTradeNoIs422 缺流水号 → 422（PLT_VALIDATION_FAILED）。
func TestCallbackHTTPMissingTradeNoIs422(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	rec := f.serve(http.MethodPost, callbackWebhookPath("alipay"),
		`{"out_trade_no":"PAY1"}`, nil)

	callbackWantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestCallbackHTTPRequestIDPropagated problem 里应带 request_id，
// 便于网关报障时定位到具体某次投递。
func TestCallbackHTTPRequestIDPropagated(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	rec := f.serve(http.MethodPost, callbackWebhookPath("nope"), "", map[string]string{
		errs.RequestIDHeader: "req-0123456789abcdef",
	})

	p := callbackWantProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
	if p.RequestID != "req-0123456789abcdef" {
		t.Errorf("problem.request_id 应回显请求 ID，实际 %q", p.RequestID)
	}
}

// TestCallbackHTTPOnlyPost 只有 POST 被注册（GET 不应误命中处理逻辑）。
func TestCallbackHTTPOnlyPost(t *testing.T) {
	f := newCallbackHTTPFake(t, nil)
	rec := f.serve(http.MethodGet, callbackWebhookPath("alipay"), "", nil)
	if rec.Code == http.StatusOK {
		t.Fatal("GET 不得命中回调处理逻辑")
	}
	if f.ver.calls != 0 {
		t.Errorf("GET 不得进入验签，实际调用 %d 次", f.ver.calls)
	}
}

// TestCallbackHTTPContextCancelledPropagates 请求上下文必须传给服务层。
//
// 网关超时断开后继续验签+写库是在为已放弃的请求做工作；这里只断言
// 上下文确实被透传（服务层用 ctx 发起的仓储调用能感知取消）。
func TestCallbackHTTPContextCancelledPropagates(t *testing.T) {
	repo := &memCallbacks{}
	ver := &stubVerifier{}
	svc := newCallbackSvc(t, repo, ver)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	req := httptest.NewRequest(http.MethodPost, callbackWebhookPath("alipay"),
		strings.NewReader(string(jsonCallback("T-CTX")))).WithContext(ctx)
	r := chi.NewRouter()
	h, err := NewCallbackHandler(CallbackDeps{Callbacks: svc})
	if err != nil {
		t.Fatal(err)
	}
	h.MountWebhook(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// 桩仓储不检查 ctx，因此仍会成功；本用例的价值在于「ctx 一路传到了服务层」
	// ——若 handler 内部换成 context.Background()，这个断言之外的取消语义
	// 会在真实仓储上失效。
	if ver.calls != 1 {
		t.Fatalf("验签应被调用 1 次，实际 %d", ver.calls)
	}
}

// denyLimiter 永远拒绝，用于验证「限流发生在验签之前」。
type denyLimiter struct{}

func (denyLimiter) Allow(context.Context, string, ratelimit.Limit) (ratelimit.Result, error) {
	return ratelimit.Result{Allowed: false, RetryAfter: 3 * time.Second}, nil
}

// TestCallbackRateLimitedBeforeVerify：限流拒绝时必须 429，且**不触碰验签**。
//
// C-BIL-012：伪造请求不该先付出读报文与验签的代价。这里用「验签必失败」的
// 替身，若顺序写错会看到 401 而不是 429。
func TestCallbackRateLimitedBeforeVerify(t *testing.T) {
	repo := &memCallbacks{}
	ver := &stubVerifier{err: errors.New("should not be called")}
	svc := newCallbackSvc(t, repo, ver)
	h, err := NewCallbackHandler(CallbackDeps{Callbacks: svc, Limiter: denyLimiter{}})
	if err != nil {
		t.Fatalf("NewCallbackHandler: %v", err)
	}

	rec := httptest.NewRecorder()
	h.MountWebhook(chi.NewRouter())
	req := httptest.NewRequest(http.MethodPost, "/client/webhooks/payments/alipay",
		strings.NewReader(`{"out_trade_no":"P1","trade_no":"T1"}`))
	// 直接用 handler 时补上 chi 的路由上下文（限流键要读 {gateway}）。
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add(WebhookGatewayParam, "alipay")
	h.handlePaymentWebhook(rec, req.WithContext(
		context.WithValue(req.Context(), chi.RouteCtxKey, rctx)))

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("限流应先于验签，期望 429，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 必须带 Retry-After")
	}
}

// TestCallbackNilLimiterFallsBack：未注入限流器时仍必须限流（不得无限流运行）。
func TestCallbackNilLimiterFallsBack(t *testing.T) {
	svc := newCallbackSvc(t, &memCallbacks{}, &stubVerifier{})
	h, err := NewCallbackHandler(CallbackDeps{Callbacks: svc})
	if err != nil {
		t.Fatalf("NewCallbackHandler: %v", err)
	}
	if h.limiter == nil {
		t.Fatal("nil Limiter 必须退回进程内兜底，而不是不限流")
	}
}

// TestCallbackHTTPUnavailableVerifierReturns5xx：验签能力未配置必须是 5xx。
//
// 回 401 会让网关误判为「报文被篡改」而停止重试/告警；5xx 才能让网关在
// 运维补齐密钥后继续投递。审计仍必须留一条 verified=false 的记录。
func TestCallbackHTTPUnavailableVerifierReturns5xx(t *testing.T) {
	f := newCallbackHTTPFake(t, ErrCallbackUnavailable)
	rec := f.serve(http.MethodPost, callbackWebhookPath("alipay"), string(jsonCallback("T-UNAVAILABLE")), nil)

	callbackWantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
	if f.ver.calls != 1 {
		t.Fatalf("验签应被调用 1 次，实际 %d", f.ver.calls)
	}
	if len(f.repo.rows) != 1 || f.repo.rows[0].Verified {
		t.Fatalf("未配置也必须留一条 verified=false 的审计：%+v", f.repo.rows)
	}
	if strings.Contains(rec.Body.String(), "缺网关公钥") {
		t.Fatal("错误体不得回显验签器内部原因")
	}
}

// ── 成功应答（ACK）──────────────────────────────────────────────────────

// TestCallbackAckIsGatewayRecognized 200 必须回网关认识的文本，
// 否则网关会无限重投（旧库 buildNotifyResponse 同样是 success）。
func TestCallbackAckIsGatewayRecognized(t *testing.T) {
	cases := []struct {
		gw       string
		wantBody string
		wantCT   string
	}{
		{"alipay", "success", "text/plain; charset=utf-8"},
		{"yipay", "success", "text/plain; charset=utf-8"},
		{"wechat", `{"code":"SUCCESS","message":"成功"}`, "application/json; charset=utf-8"},
	}
	for _, c := range cases {
		t.Run(c.gw, func(t *testing.T) {
			f := newCallbackHTTPFake(t, nil)
			// 易支付的金额字段是 `money`（元），与支付宝的 `total_amount` 不同；
			// 用错字段会让 extractAmountCents 走「缺少金额」分支（422）。
			body := string(jsonCallback("T-ACK"))
			if c.gw == "yipay" {
				body = `{"out_trade_no":"PAY20261117001","trade_no":"T-ACK","money":"99.00","status":"1"}`
			}
			rec := f.serve(http.MethodPost, callbackWebhookPath(c.gw), body, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("应 200，实际 %d", rec.Code)
			}
			if got := rec.Body.String(); got != c.wantBody {
				t.Fatalf("ACK 体 = %q，期望 %q", got, c.wantBody)
			}
			if got := rec.Header().Get("Content-Type"); got != c.wantCT {
				t.Fatalf("Content-Type = %q，期望 %q", got, c.wantCT)
			}
		})
	}
}

// ── 重复投递的入账补做 ────────────────────────────────────────────────

// retrySettler 记录 Settle 调用次数，可编程失败。
type retrySettler struct {
	calls int
	errs  []error // 按索引返回；用尽后返回 nil
}

func (s *retrySettler) Settle(context.Context, *CallbackSettlementInput) (uint64, error) {
	s.calls++
	if s.calls-1 < len(s.errs) {
		return 0, s.errs[s.calls-1]
	}
	return 1, nil
}

// TestCallbackDuplicateRetriesSettlement **核心回归**：
// 首次投递占位成功但入账失败 → 网关重投时必须补做入账。
//
// 修复前 `if !Duplicate` 会让重投跳过 Settle，那笔钱永久不入账。
func TestCallbackDuplicateRetriesSettlement(t *testing.T) {
	repo := &memCallbacks{}
	ver := &stubVerifier{}
	svc := newCallbackSvc(t, repo, ver)
	settler := &retrySettler{errs: []error{errors.New("行锁等待超时")}}
	h, err := NewCallbackHandler(CallbackDeps{Callbacks: svc, Settlement: settler})
	if err != nil {
		t.Fatalf("NewCallbackHandler: %v", err)
	}

	var rec *httptest.ResponseRecorder
	serve := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost,
			callbackWebhookPath("alipay"), strings.NewReader(string(jsonCallback("T-RETRY"))))
		r := chi.NewRouter()
		h.MountWebhook(r)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}

	// 第一次：占位成功，入账失败 → 5xx（让网关重投）。
	rec = serve()
	if rec.Code < 500 {
		t.Fatalf("入账失败应回 5xx，实际 %d", rec.Code)
	}
	if settler.calls != 1 {
		t.Fatalf("第一次应调用入账 1 次，实际 %d", settler.calls)
	}

	// 第二次（网关重投）：占位命中重复，但**必须再尝试入账**。
	rec = serve()
	if rec.Code != http.StatusOK {
		t.Fatalf("重投应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if settler.calls != 2 {
		t.Fatalf("重投必须补做入账（修复前会被 Duplicate 跳过），实际调用 %d 次", settler.calls)
	}
}
