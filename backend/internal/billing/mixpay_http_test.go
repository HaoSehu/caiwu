package billing

// 混合支付 HTTP 适配层单测（mixpay_http.go）。
//
// 用 httptest + 内存替身精确断言状态码、业务码与副作用（是否动过余额/网关），
// 不需要数据库。复用同包的 memInvoices / newMPFixture 系列替身：
// 另造一套会让「回补语义」出现两个版本。
//
// 覆盖的核心风险（每一条都对应一种真实事故形态）：
//   - 缺幂等键被放行 → 重复扣款；
//   - 非混合请求被静默当成别的支付方式 → 用户以为付了全款；
//   - 别人的账单返回与「状态不对」不同的响应 → 可枚举他人账单；
//   - 网关失败没回补 → 钱扣了单没建；
//   - 网关失败且回补失败没落滞留记录 → 预扣余额永久滞留、无人跟踪；
//   - 服务返回 0 支付单号却被当成成功 → 回调无法对账。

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
)

// mixHTTPValidKey 是合法的幂等键（长度 18，落在 16..128 且字符集合法）。
const mixHTTPValidKey = "mix-key-0000000001"

// mixHTTPServe 在只挂混合支付路由的 router 上执行一次请求。
//
// 不复用 httpServe：那个会挂上完整的 client+admin 路由（含余额支付），
// 本文件要证明的是「这条路径独立成立」，混入其他路由会让失败定位变模糊。
func mixHTTPServe(h *MixPayHandler, method, path, body string, c *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), httpClaimsKey{}, c))
	}
	r := chi.NewRouter()
	h.MountClientPayments(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// mixHTTPFixture 是一次混合支付 HTTP 测试所需的服务图。
type mixHTTPFixture struct {
	h  *MixPayHandler
	mp *mpFixture
}

// newMixHTTPFixture 构造「真实 MixPaymentService + 可编程替身」的 HTTP 测试图。
//
// 用真实服务而不是 MixPayer 桩：本层最容易漏的恰恰是**错误码透传**
// （余额不足要 409 且保留 FIN_*、网关失败要 500），用桩会把服务层的映射也一起假掉。
func newMixHTTPFixture(t *testing.T, inv *Invoice) *mixHTTPFixture {
	t.Helper()
	mp := newMPFixture(t, inv)

	orderSvc, err := NewOrderService(newMemOrders())
	if err != nil {
		t.Fatalf("NewOrderService: %v", err)
	}
	invoiceSvc, err := NewInvoiceService(mp.repo)
	if err != nil {
		t.Fatalf("NewInvoiceService: %v", err)
	}
	paySvc, err := NewInvoicePaymentService(mp.repo, mp.balance, &fakeUpdater{},
		mp.locks, mp.auditor, mp.tx)
	if err != nil {
		t.Fatalf("NewInvoicePaymentService: %v", err)
	}
	refunder := &stubRefunder{}
	wf, err := NewRefundWorkflow(&stubWfRepo{affected: 1}, refunder)
	if err != nil {
		t.Fatalf("NewRefundWorkflow: %v", err)
	}
	base, err := NewHandler(Deps{
		Orders: orderSvc, Invoices: invoiceSvc, Payments: paySvc, Refunds: wf,
		ClaimsFrom: func(ctx context.Context) (*authz.Claims, bool) {
			c, ok := ctx.Value(httpClaimsKey{}).(*authz.Claims)
			return c, ok
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	h, err := NewMixPayHandler(base, mp.svc)
	if err != nil {
		t.Fatalf("NewMixPayHandler: %v", err)
	}
	return &mixHTTPFixture{h: h, mp: mp}
}

// mixBody 构造一个合法的混合支付请求体（余额 3000，网关 alipay）。
func mixBody() string {
	return `{"channel":"alipay","mix":{"balance_cents":3000,"gateway":"alipay"}}`
}

// mixHeaders 返回带合法幂等键的请求头。
func mixHeaders() map[string]string {
	return map[string]string{IdempotencyHeader: mixHTTPValidKey}
}

// mixWantProblem 断言 RFC 9457 错误响应并返回载荷。
func mixWantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code errs.Code) errs.Problem {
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

// ── 构造器 fail-closed ──────────────────────────────────────────────────

func TestMixPayHTTPNewHandlerFailClosed(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	if _, err := NewMixPayHandler(nil, f.mp.svc); err == nil {
		t.Fatal("缺基础 Handler 时必须拒绝构造（无法解析 claims→操作人）")
	}
	if _, err := NewMixPayHandler(f.h.base, nil); err == nil {
		t.Fatal("缺 MixPayer 时必须拒绝构造（混合支付无法执行）")
	}
}

// ── 鉴权 ────────────────────────────────────────────────────────────────

func TestMixPayHTTPMissingClaimsIs401(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
		mixBody(), nil, mixHeaders())
	mixWantProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	if f.mp.balance.deductCalls != 0 {
		t.Fatal("未认证请求不得扣余额")
	}
}

func TestMixPayHTTPBadSubjectIs403(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	for _, sub := range []string{"", "0", "abc"} {
		rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
			mixBody(), httpClientClaims(sub), mixHeaders())
		mixWantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
	}
	if f.mp.balance.deductCalls != 0 {
		t.Fatal("主体非法时不得扣余额（绝不回退到 0 = 系统发起）")
	}
}

// TestMixPayHTTPIgnoresQueryUserID 身份只来自 claims：query 里的 user_id 不得生效。
func TestMixPayHTTPIgnoresQueryUserID(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	rec := mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/1/payments?user_id=999", mixBody(), httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.mp.balance.lastUser != mpUserID {
		t.Fatalf("扣款用户必须取自 claims(%d)，实际 %d", mpUserID, f.mp.balance.lastUser)
	}
}

// ── 成功路径 ────────────────────────────────────────────────────────────

func TestMixPayHTTPSuccess(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
		mixBody(), httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	// 创建成功必须给可回查的 Location（API-DESIGN §1.1）。
	if loc := rec.Header().Get("Location"); loc != "/api/v1/client/billing/invoices/1/payments/9001" {
		t.Fatalf("Location 不符: %q", loc)
	}

	var env struct {
		Code int           `json:"code"`
		Data mixPaymentDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("成功信封 code 应为 0，实际 %d", env.Code)
	}
	d := env.Data
	if d.ID != "9001" || d.InvoiceID != "1" || d.Channel != "alipay" {
		t.Fatalf("响应字段不符: %+v", d)
	}
	// 网关部分是 10000-3000=7000；余额部分是已预扣的 3000。两者都必须整数分。
	if d.AmountCents != 7000 || d.BalanceCents != 3000 {
		t.Fatalf("金额拆分有误: %+v", d)
	}
	if d.Status != PaymentPending {
		t.Fatalf("受理后状态应为 pending，实际 %q", d.Status)
	}
	if d.GatewayPayload["pay_url"] != "https://pay.example/x" {
		t.Fatalf("gateway_payload 应带收银台地址: %+v", d.GatewayPayload)
	}
	// 金额必须是 JSON 数字而非字符串（红线）。
	if !strings.Contains(rec.Body.String(), `"amount_cents":7000`) ||
		strings.Contains(rec.Body.String(), `"amount_cents":"`) {
		t.Fatalf("金额必须保持整数分数字，body=%s", rec.Body.String())
	}

	// 副作用：余额扣了 3000、网关建了单、滞留记录为空、审计留痕。
	if f.mp.balance.deductCalls != 1 || f.mp.balance.lastAmount != 3000 {
		t.Fatalf("余额预扣不符: calls=%d amount=%d", f.mp.balance.deductCalls, f.mp.balance.lastAmount)
	}
	if f.mp.gateway.calls != 1 || f.mp.gateway.gotKey != mixHTTPValidKey {
		t.Fatalf("网关调用/幂等键不符: calls=%d key=%q", f.mp.gateway.calls, f.mp.gateway.gotKey)
	}
	if f.mp.pending.insertCalls != 0 {
		t.Fatal("成功路径不应写滞留记录")
	}
	if f.mp.auditor.action != "billing.mix_payment.pay" {
		t.Fatalf("审计动作 = %q", f.mp.auditor.action)
	}
}

// TestMixPayHTTPChannelBalanceAllowed channel=balance 表示「以余额为主」，
// 网关部分由 mix.gateway 唯一确定，不构成歧义。
func TestMixPayHTTPChannelBalanceAllowed(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	body := `{"channel":"balance","mix":{"balance_cents":3000,"gateway":"wechat"}}`
	rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
		body, httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.mp.gateway.gotPayment.Channel != ChannelWechat {
		t.Fatalf("网关通道应取 mix.gateway，实际 %q", f.mp.gateway.gotPayment.Channel)
	}
}

// TestMixPayHTTPAmountCentsEquivalent amount_cents 与 mix.balance_cents 语义相同，
// 只给 amount_cents 也必须能受理。
func TestMixPayHTTPAmountCentsEquivalent(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	body := `{"channel":"alipay","amount_cents":3000,"mix":{"gateway":"alipay"}}`
	rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
		body, httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.mp.balance.lastAmount != 3000 {
		t.Fatalf("余额部分应取 amount_cents=3000，实际 %d", f.mp.balance.lastAmount)
	}
}

func TestMixPayHTTPCurrencyDefaultsToCNY(t *testing.T) {
	inv := mpInvoice()
	inv.Currency = ""
	f := newMixHTTPFixture(t, inv)
	rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
		mixBody(), httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.mp.gateway.gotPayment.Currency != CurrencyCNY {
		t.Fatalf("空币种应兜底 CNY，实际 %q", f.mp.gateway.gotPayment.Currency)
	}
}

// ── 校验错误（422）──────────────────────────────────────────────────────

func TestMixPayHTTPMissingIdempotencyKeyIs422(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	p := mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/1/payments", mixBody(), httpClientClaims("508"), nil),
		http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid)
	if len(p.Errors) == 0 || p.Errors[0].Field != IdempotencyHeader {
		t.Fatalf("422 必须带字段级错误，实际 %+v", p.Errors)
	}
	if f.mp.balance.deductCalls != 0 || f.mp.gateway.calls != 0 {
		t.Fatal("缺幂等键不得扣余额或建网关单（否则重复提交就是重复扣款）")
	}
}

func TestMixPayHTTPInvalidIdempotencyKeyIs422(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	for _, key := range []string{
		"short",
		strings.Repeat("a", idempotencyKeyMaxLen+1),
		"invalid key with spaces 123",
	} {
		rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
			mixBody(), httpClientClaims("508"), map[string]string{IdempotencyHeader: key})
		mixWantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid)
	}
	if f.mp.balance.deductCalls != 0 {
		t.Fatal("非法幂等键不得扣款")
	}
}

func TestMixPayHTTPBadPathIDIs422(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	for _, id := range []string{"0", "abc", "-1"} {
		rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/"+id+"/payments",
			mixBody(), httpClientClaims("508"), mixHeaders())
		mixWantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	}
}

// TestMixPayHTTPBodyValidation 请求体形状错误一律 422，且绝不触达资金。
func TestMixPayHTTPBodyValidation(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{"非法 JSON", `{"mix":`, "body"},
		{"未知字段", `{"channel":"alipay","mix":{"balance_cents":3000,"gateway":"alipay"},"foo":1}`, "body"},
		{"缺 channel", `{"mix":{"balance_cents":3000,"gateway":"alipay"}}`, "channel"},
		{"缺 mix（纯余额走了错端点）", `{"channel":"balance","amount_cents":10000}`, "mix"},
		{"缺 mix.gateway", `{"channel":"alipay","mix":{"balance_cents":3000}}`, "mix.gateway"},
		{"网关不在 spec 清单", `{"channel":"alipay","mix":{"balance_cents":3000,"gateway":"bitcoin"}}`, "mix.gateway"},
		{"channel 与 gateway 不一致",
			`{"channel":"alipay","mix":{"balance_cents":3000,"gateway":"wechat"}}`, "channel"},
		{"余额部分为 0", `{"channel":"alipay","mix":{"balance_cents":0,"gateway":"alipay"}}`, "mix.balance_cents"},
		{"余额部分为负", `{"channel":"alipay","mix":{"balance_cents":-1,"gateway":"alipay"}}`, "mix.balance_cents"},
		{"两个余额字段不一致",
			`{"channel":"alipay","amount_cents":5000,"mix":{"balance_cents":3000,"gateway":"alipay"}}`, "mix.balance_cents"},
		{"带了不支持的 return_url",
			`{"channel":"alipay","mix":{"balance_cents":3000,"gateway":"alipay"},"return_url":"https://x/y"}`, "return_url"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newMixHTTPFixture(t, mpInvoice())
			p := mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
				"/client/billing/invoices/1/payments", c.body, httpClientClaims("508"), mixHeaders()),
				http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
			if len(p.Errors) == 0 || p.Errors[0].Field != c.field {
				t.Fatalf("字段级错误应指向 %q，实际 %+v", c.field, p.Errors)
			}
			if f.mp.balance.deductCalls != 0 || f.mp.gateway.calls != 0 {
				t.Fatalf("校验失败不得动钱：deduct=%d gateway=%d",
					f.mp.balance.deductCalls, f.mp.gateway.calls)
			}
		})
	}
}

// TestMixPayHTTPNonRealGatewayIs409 覆盖两类失败口径。
//
//   - spec 枚举内但本域**未实现**的通道（stripe / alipay_f2f）→ 409：
//     配置/部署问题，改参数没用。
//   - `yipay` 曾经也在这份清单里，但 2026-11-29 的勘察确认它是生产唯一实际
//     网关（旧库无微信支付插件，微信走易支付的 wxpay 通道），已移入
//     `IsRealGateway()` 白名单。它的拒绝路径改由「客户端未装配」覆盖
//     （`TestMixPayHTTPMixWithoutServiceIs409`），而不是通道合法性。
func TestMixPayHTTPNonRealGatewayIs409(t *testing.T) {
	for _, gw := range []string{"stripe", "alipay_f2f"} {
		t.Run(gw, func(t *testing.T) {
			f := newMixHTTPFixture(t, mpInvoice())
			body := `{"channel":"` + gw + `","mix":{"balance_cents":3000,"gateway":"` + gw + `"}}`
			mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
				"/client/billing/invoices/1/payments", body, httpClientClaims("508"), mixHeaders()),
				http.StatusConflict, errs.CodeBILPaymentGatewayDisabled)
			if f.mp.balance.deductCalls != 0 || f.mp.gateway.calls != 0 {
				t.Fatal("通道被拒时不得碰余额或网关")
			}
		})
	}
}

// TestMixPayHTTPYipayIsSupported 钉死阶段 0 的裁决：yipay 是真实通道。
//
// 这条用例与上面的 409 清单互斥。若有人把 yipay 移出 IsRealGateway，
// 这里会变红——这正是我们希望的：通道口径的改动必须被显式确认。
func TestMixPayHTTPYipayIsSupported(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	body := `{"channel":"yipay","mix":{"balance_cents":3000,"gateway":"yipay"}}`
	rec := mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/1/payments", body, httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("yipay 混付应被受理（201），实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ── 业务拒绝路径 ────────────────────────────────────────────────────────

// TestMixPayHTTPBalanceInsufficient 余额不足：透传下游错误码（409 FIN_*），
// 且不得创建网关单、不得写滞留记录（钱根本没扣）。
func TestMixPayHTTPBalanceInsufficient(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	f.mp.balance.deductErr = errs.New(errs.CodeFINInsufficientBalance, "可用余额 100 分，本次需要 3000 分")
	p := mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/1/payments", mixBody(), httpClientClaims("508"), mixHeaders()),
		http.StatusConflict, errs.CodeFINInsufficientBalance)
	if !strings.Contains(p.Detail, "可用余额") {
		t.Fatalf("detail 应保留下游原因，实际 %q", p.Detail)
	}
	if f.mp.gateway.calls != 0 {
		t.Fatal("余额不足不得创建网关单（不留半成品）")
	}
	if f.mp.balance.restoreCalls != 0 {
		t.Fatal("余额没扣成功，不应调用回补")
	}
	if f.mp.pending.insertCalls != 0 {
		t.Fatal("无预扣就不存在滞留回补")
	}
}

// TestMixPayHTTPIdempotencyConflictIs409 幂等键复用冲突必须让客户端看到，
// 而不是当成可重试的瞬时错误。
func TestMixPayHTTPIdempotencyConflictIs409(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	f.mp.balance.deductErr = errs.New(errs.CodeFINIdempotencyConflict,
		"同一 Idempotency-Key 被用于不同请求内容")
	mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/1/payments", mixBody(), httpClientClaims("508"), mixHeaders()),
		http.StatusConflict, errs.CodeFINIdempotencyConflict)
}

// TestMixPayHTTPAckPendingIs409 ack_pending 是「资金已提交但终态未确认」，
// 必须原样透出（detail 说明需人工核销），不能归一成普通内部错误。
func TestMixPayHTTPAckPendingIs409(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	f.mp.balance.deductErr = errs.New(errs.CodeFINAckPending,
		"该操作的资金已提交但终态未确认，需人工核销后才能继续")
	p := mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/1/payments", mixBody(), httpClientClaims("508"), mixHeaders()),
		http.StatusConflict, errs.CodeFINAckPending)
	if !strings.Contains(p.Detail, "人工核销") {
		t.Fatalf("detail 必须说明需人工核销，实际 %q", p.Detail)
	}
}

// TestMixPayHTTPInvoiceNotFoundIs404 账单不存在 → 404。
func TestMixPayHTTPInvoiceNotFoundIs404(t *testing.T) {
	f := newMixHTTPFixture(t, nil) // 仓储为空
	mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/99/payments", mixBody(), httpClientClaims("508"), mixHeaders()),
		http.StatusNotFound, errs.CodePLTNotFound)
	if f.mp.balance.deductCalls != 0 {
		t.Fatal("账单不存在不得扣余额")
	}
}

// TestMixPayHTTPForeignInvoiceIs404 别人的账单返回与「不存在」完全相同的 404，
// 不泄露存在性（批次硬规则：cross-user → 404，不是 403）。
func TestMixPayHTTPForeignInvoiceIs404(t *testing.T) {
	inv := mpInvoice()
	inv.UserID = 999
	f := newMixHTTPFixture(t, inv)

	foreign := mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/1/payments", mixBody(), httpClientClaims("508"), mixHeaders()),
		http.StatusNotFound, errs.CodePLTNotFound)
	missing := mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/77/payments", mixBody(), httpClientClaims("508"), mixHeaders()),
		http.StatusNotFound, errs.CodePLTNotFound)
	if foreign.Detail != missing.Detail || foreign.Title != missing.Title {
		t.Fatalf("他人账单与不存在必须不可区分：foreign=%+v missing=%+v", foreign, missing)
	}
	if f.mp.balance.deductCalls != 0 || f.mp.gateway.calls != 0 {
		t.Fatal("他人账单不得扣当前用户余额，也不得建网关单")
	}
}

func TestMixPayHTTPPaidInvoiceIs409(t *testing.T) {
	inv := mpInvoice()
	inv.Status = InvoicePaid
	f := newMixHTTPFixture(t, inv)
	mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
		"/client/billing/invoices/1/payments", mixBody(), httpClientClaims("508"), mixHeaders()),
		http.StatusConflict, errs.CodeBILPaymentAlreadySucceeded)
}

// TestMixPayHTTPBalanceNotLessThanOutstanding 余额 >= 尚欠 → 422：
// 那是一次纯余额支付，不该产生金额为 0 的网关单。
func TestMixPayHTTPBalanceNotLessThanOutstanding(t *testing.T) {
	for _, amount := range []int64{10000, 10001} {
		f := newMixHTTPFixture(t, mpInvoice())
		body := `{"channel":"alipay","mix":{"balance_cents":` +
			itoa(amount) + `,"gateway":"alipay"}}`
		mixWantProblem(t, mixHTTPServe(f.h, http.MethodPost,
			"/client/billing/invoices/1/payments", body, httpClientClaims("508"), mixHeaders()),
			http.StatusUnprocessableEntity, errs.CodeBILPaymentAmountOutOfRange)
		if f.mp.balance.deductCalls != 0 {
			t.Fatalf("余额 %d 覆盖整单时不得预扣", amount)
		}
	}
}

// ── 网关失败与补偿 ──────────────────────────────────────────────────────

// TestMixPayHTTPGatewayFailureRestoresBalance 网关失败 → 500，且余额已回补
// （用 Deduct 返回的同一 ref、同一用户、同一金额），不留滞留记录。
func TestMixPayHTTPGatewayFailureRestoresBalance(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	f.mp.gateway.err = errors.New("网关超时")

	rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
		mixBody(), httpClientClaims("508"), mixHeaders())
	// 网关错误是上游故障，不是客户端参数问题 → 5xx（problem 的 detail 不透内部原因）。
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("网关失败应为 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.mp.balance.restoreCalls != 1 {
		t.Fatalf("必须回补余额，实际 %d 次", f.mp.balance.restoreCalls)
	}
	if f.mp.balance.lastAmount != 3000 || f.mp.balance.lastUser != mpUserID {
		t.Fatalf("回补必须同用户同金额：user=%d amount=%d",
			f.mp.balance.lastUser, f.mp.balance.lastAmount)
	}
	if want := "ref-" + mixDeductKey(1, mixHTTPValidKey); f.mp.balance.lastRef != want {
		t.Fatalf("回补 ref = %q，期望 %q（必须是那笔扣减的凭据）", f.mp.balance.lastRef, want)
	}
	if f.mp.pending.insertCalls != 0 {
		t.Fatal("回补成功不应写滞留记录")
	}
}

// TestMixPayHTTPGatewayFailureAndRestoreFailureRecordsPending
// 回补也失败 → 必须落滞留记录供人工/定时重放，并写对应审计。
// 这是「用户的预扣余额还有人跟踪」的唯一保证。
func TestMixPayHTTPGatewayFailureAndRestoreFailureRecordsPending(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	f.mp.gateway.err = errors.New("网关超时")
	f.mp.balance.restoreErr = errors.New("finance 不可用")

	rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
		mixBody(), httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.mp.pending.insertCalls != 1 {
		t.Fatalf("回补失败必须写滞留记录，实际 %d 次", f.mp.pending.insertCalls)
	}
	pr := f.mp.pending.items[0]
	if pr.InvoiceID != 1 || pr.UserID != mpUserID || pr.AmountCents != 3000 || pr.Ref == "" {
		t.Fatalf("滞留记录字段不符: %+v", pr)
	}
	if !strings.Contains(pr.LastError, "网关超时") ||
		!strings.Contains(pr.LastError, "finance 不可用") {
		t.Fatalf("滞留记录应保留两侧原因，实际 %q", pr.LastError)
	}
	if f.mp.auditor.action != "billing.mix_payment.restore_pending" {
		t.Fatalf("审计动作 = %q", f.mp.auditor.action)
	}
}

// TestMixPayHTTPPendingInsertFailureIs500 连滞留记录都写不进：
// 必须 500 且**不得**对外暴露金额/ref 等内部细节（detail 被 PLT_INTERNAL 清空）。
func TestMixPayHTTPPendingInsertFailureIs500(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	f.mp.gateway.err = errors.New("网关超时")
	f.mp.balance.restoreErr = errors.New("finance 不可用")
	f.mp.pending.insertErr = errors.New("DB 不可用")

	rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
		mixBody(), httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "ref-") || strings.Contains(rec.Body.String(), "需要人工") {
		t.Fatalf("内部错误 detail 不得外泄资金细节，body=%s", rec.Body.String())
	}
}

// TestMixPayHTTPGatewayWithoutPaymentIDIs500 网关违约（返回 0 支付单号）
// 必须按失败处理并回补，且 API 不得返回一个「成功但查不到」的结果。
func TestMixPayHTTPGatewayWithoutPaymentIDIs500(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	f.mp.gateway.paymentID = 0

	rec := mixHTTPServe(f.h, http.MethodPost, "/client/billing/invoices/1/payments",
		mixBody(), httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("网关未返回单号应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"data"`) {
		t.Fatalf("失败响应不得带成功信封，body=%s", rec.Body.String())
	}
	if f.mp.balance.restoreCalls != 1 {
		t.Fatal("网关未返回单号应按失败处理并回补余额")
	}
}

// TestMixPayHTTPServiceReturnsZeroPaymentID 服务层若返回 0 支付单号（实现违约），
// HTTP 层必须兜住：不能 201 一个无法回查的 Location。
func TestMixPayHTTPServiceReturnsZeroPaymentID(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	h, err := NewMixPayHandler(f.h.base, zeroPaymentIDPayer{})
	if err != nil {
		t.Fatal(err)
	}
	rec := mixHTTPServe(h, http.MethodPost, "/client/billing/invoices/1/payments",
		mixBody(), httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("支付单号为 0 应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// zeroPaymentIDPayer 是返回次等结果的 MixPayer 替身（模拟实现违约）。
type zeroPaymentIDPayer struct{}

func (zeroPaymentIDPayer) Pay(context.Context, *MixPayRequest) (*MixPayResult, error) {
	return &MixPayResult{InvoiceID: 1, BalanceCents: 3000, GatewayCents: 7000,
		Channel: ChannelAlipay, PaymentID: 0}, nil
}

// TestMixPayHTTPServiceReturnsNilResult 服务层返回 (nil, nil) 同样是违约。
func TestMixPayHTTPServiceReturnsNilResult(t *testing.T) {
	f := newMixHTTPFixture(t, mpInvoice())
	h, err := NewMixPayHandler(f.h.base, nilResultPayer{})
	if err != nil {
		t.Fatal(err)
	}
	rec := mixHTTPServe(h, http.MethodPost, "/client/billing/invoices/1/payments",
		mixBody(), httpClientClaims("508"), mixHeaders())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("空结果应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// nilResultPayer 返回 (nil, nil)。
type nilResultPayer struct{}

func (nilResultPayer) Pay(context.Context, *MixPayRequest) (*MixPayResult, error) {
	return nil, nil
}

// ── 纯函数 ──────────────────────────────────────────────────────────────

func TestMixPaymentLocation(t *testing.T) {
	if got := mixPaymentLocation(12, 34); got != "/api/v1/client/billing/invoices/12/payments/34" {
		t.Fatalf("Location = %q", got)
	}
}

func TestIsSpecGatewayCode(t *testing.T) {
	for _, c := range specGatewayCodes {
		if !isSpecGatewayCode(c) {
			t.Errorf("%q 应被识别为 spec 网关", c)
		}
	}
	// balance/manual/free 不是 spec 的网关枚举（spec §PaymentGatewayCode）。
	for _, c := range []string{"balance", "manual", "free", "", "Alipay", "ALIPAY"} {
		if isSpecGatewayCode(c) {
			t.Errorf("%q 不应被识别为 spec 网关", c)
		}
	}
}

func TestNewMixPaymentDTO(t *testing.T) {
	dto := newMixPaymentDTO(&MixPayResult{
		InvoiceID: 7, BalanceCents: 100, GatewayCents: 900,
		Channel: ChannelWechat, PaymentID: 42, PayURL: "https://pay/x",
	})
	if dto.ID != "42" || dto.InvoiceID != "7" || dto.Channel != "wechat" {
		t.Fatalf("基础字段不符: %+v", dto)
	}
	if dto.AmountCents != 900 || dto.BalanceCents != 100 {
		t.Fatalf("金额拆分不符: %+v", dto)
	}
	if dto.GatewayPayload["gateway"] != "wechat" || dto.GatewayPayload["pay_url"] != "https://pay/x" {
		t.Fatalf("gateway_payload 不符: %+v", dto.GatewayPayload)
	}

	// 无 pay_url 时不得写入空串（否则客户端会把它当成可跳转地址）。
	noURL := newMixPaymentDTO(&MixPayResult{InvoiceID: 7, Channel: ChannelAlipay, PaymentID: 1})
	if _, ok := noURL.GatewayPayload["pay_url"]; ok {
		t.Fatalf("空 pay_url 不应出现在 payload 中: %+v", noURL.GatewayPayload)
	}
}

// itoa 是测试内的十进制整数渲染（避免为一条断言引入 strconv 的重复写法）。
func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
