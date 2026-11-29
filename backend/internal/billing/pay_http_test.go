package billing

// 统一支付入口单测（pay_http.go）。
//
// 覆盖的核心风险（每条对应一种真实事故形态）：
//   - balance 分支没走已上线的整单余额支付（而是自造一套扣款）→ 双份真相；
//   - balance + mix 同时出现被静默取其一 → 客户端与服务端对「付多少」理解不同；
//   - 纯网关被当成 422（参数错误）→ 客户端以为是自己的请求写错了；
//   - mix 响应缺 spec 必填的 payment_no；
//   - 越权支付他人账单不是 404。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// payBalanceStub 是 BalancePayer 的替身。
type payBalanceStub struct {
	inv     *Invoice
	err     error
	calls   int
	gotID   uint64
	gotUser uint64
	gotKey  string
}

func (b *payBalanceStub) PayWithBalance(_ context.Context, invoiceID, userID uint64, key string) (*Invoice, error) {
	b.calls++
	b.gotID, b.gotUser, b.gotKey = invoiceID, userID, key
	if b.err != nil {
		return nil, b.err
	}
	return b.inv, nil
}

// payMixStub 是 MixPayer 的替身。
type payMixStub struct {
	res   *MixPayResult
	err   error
	calls int
	got   *MixPayRequest
}

func (m *payMixStub) Pay(_ context.Context, req *MixPayRequest) (*MixPayResult, error) {
	m.calls++
	m.got = req
	if m.err != nil {
		return nil, m.err
	}
	return m.res, nil
}

// payRepo 是支付记录的只读替身（用于读回 payment_no）。
type payRepo struct {
	items map[uint64]*Payment
	err   error
}

func (r *payRepo) Insert(_ context.Context, _ *Payment) (uint64, error) { return 0, nil }
func (r *payRepo) GetByID(_ context.Context, id uint64) (*Payment, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.items[id], nil
}
func (r *payRepo) ListByInvoice(_ context.Context, _ uint64) ([]Payment, error) {
	return nil, nil
}
func (r *payRepo) SumSucceededForInvoice(_ context.Context, _ uint64) (int64, error) {
	return 0, nil
}

func (r *payRepo) CancelPending(_ context.Context, _ uint64) (int64, error) {
	return 1, nil
}

func (r *payRepo) GetByOutTradeNoForUpdate(_ context.Context, outTradeNo string) (*Payment, error) {
	if r.err != nil {
		return nil, r.err
	}
	for _, p := range r.items {
		if p.PaymentNo == outTradeNo {
			return p, nil
		}
	}
	return nil, nil
}

func (r *payRepo) MarkSucceeded(_ context.Context, id uint64, tradeNo string, paidAt time.Time) error {
	p, ok := r.items[id]
	if !ok || p.Status != PaymentPending {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "支付单不可推进")
	}
	p.Status = PaymentSucceeded
	p.GatewayTradeNo = tradeNo
	p.PaidAt = &paidAt
	return nil
}

// payHTTPFixture 是一次统一支付 HTTP 测试的服务图。
type payHTTPFixture struct {
	h       *PayHandler
	balance *payBalanceStub
	mix     *payMixStub
	repo    *payRepo
}

func newPayHTTPFixture(t *testing.T, invoices *memInvoices) *payHTTPFixture {
	t.Helper()
	f := &payHTTPFixture{
		balance: &payBalanceStub{inv: &Invoice{
			ID: 1, InvoiceNo: "IV-PAY", UserID: 508, Status: InvoicePaid,
			AmountCents: 10000, PayableCents: 10000, PaidCents: 10000,
			PaidAt: ptrTime(time.Now()), CreatedAt: time.Now(),
		}},
		mix: &payMixStub{res: &MixPayResult{
			InvoiceID: 1, BalanceCents: 3000, GatewayCents: 7000,
			Channel: ChannelAlipay, PaymentID: 9001, PayURL: "https://pay.example/x",
		}},
		repo: &payRepo{items: map[uint64]*Payment{
			9001: {ID: 9001, PaymentNo: "PY-9001", InvoiceID: 1, UserID: 508,
				Channel: ChannelAlipay, Status: PaymentPending, AmountCents: 7000,
				Currency: "CNY", CreatedAt: time.Now()},
		}},
	}

	base := payHTTPBase(t, invoices)
	h, err := NewPayHandler(PayDeps{Base: base, Balance: f.balance, Mix: f.mix, Payments: f.repo})
	if err != nil {
		t.Fatalf("NewPayHandler: %v", err)
	}
	f.h = h
	return f
}

// payHTTPBase 构造只用于 claims 解析与归属预检的 `*Handler`。
func payHTTPBase(t *testing.T, invoices *memInvoices) *Handler {
	t.Helper()
	orderSvc, err := NewOrderService(newMemOrders())
	if err != nil {
		t.Fatalf("NewOrderService: %v", err)
	}
	invoiceSvc, err := NewInvoiceService(invoices)
	if err != nil {
		t.Fatalf("NewInvoiceService: %v", err)
	}
	paySvc, err := NewInvoicePaymentService(invoices, &fakeBalance{}, &fakeUpdater{},
		&fakeLocks{}, &fakeAuditor{}, &mpTx{commit: true})
	if err != nil {
		t.Fatalf("NewInvoicePaymentService: %v", err)
	}
	wf, err := NewRefundWorkflow(&stubWfRepo{affected: 1}, &stubRefunder{})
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
	return base
}

// payServe 在只挂统一支付路由的 router 上执行一次请求。
func payServe(h *PayHandler, body string, c *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/client/billing/invoices/1/payments",
		strings.NewReader(body))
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
	h.MountClientPayment(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func payHeaders() map[string]string {
	return map[string]string{IdempotencyHeader: "pay-key-0000000001"}
}

// payInvoices 返回一张属于用户 508 的未付账单。
func payInvoices() *memInvoices {
	return newMemInvoices(cancelInvoiceFixture())
}

// ── balance 分支 ────────────────────────────────────────────────────────

// TestPayHTTPBalanceReusesInvoicePaymentService balance 必须委托已上线的整单余额支付。
func TestPayHTTPBalanceReusesInvoicePaymentService(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	rec := payServe(f.h, `{"channel":"balance"}`, httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.balance.calls != 1 {
		t.Fatalf("必须调用 PayWithBalance 一次，实际 %d", f.balance.calls)
	}
	if f.balance.gotID != 1 || f.balance.gotUser != 508 {
		t.Fatalf("参数应为 (1, 508)，实际 (%d, %d)", f.balance.gotID, f.balance.gotUser)
	}
	if f.mix.calls != 0 {
		t.Fatal("balance 分支不得触碰混合支付")
	}

	data := httpDecodeData[map[string]any](t, rec)
	for _, field := range []string{"id", "payment_no", "channel", "amount_cents", "status", "created_at"} {
		if _, ok := data[field]; !ok {
			t.Fatalf("缺少 spec 必填字段 %q（body=%s）", field, rec.Body.String())
		}
	}
	if data["channel"] != string(ChannelBalance) {
		t.Fatalf("channel 应为 balance，实际 %v", data["channel"])
	}
	if data["status"] != string(PaymentSucceeded) {
		t.Fatalf("整单余额支付成功应返回 succeeded，实际 %v", data["status"])
	}
}

// TestPayHTTPBalanceRejectsMix 同时给 balance 与 mix 必须 422（不得静默取其一）。
func TestPayHTTPBalanceRejectsMix(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	rec := payServe(f.h, `{"channel":"balance","mix":{"balance_cents":3000,"gateway":"alipay"}}`,
		httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.balance.calls != 0 || f.mix.calls != 0 {
		t.Fatal("校验失败不得动钱")
	}
}

// TestPayHTTPBalanceRejectsAmountCents 余额支付按整单扣款，不接受指定金额。
func TestPayHTTPBalanceRejectsAmountCents(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	rec := payServe(f.h, `{"channel":"balance","amount_cents":100}`, httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var p errs.Problem
	if jer := json.Unmarshal(rec.Body.Bytes(), &p); jer != nil {
		t.Fatalf("解析 problem: %v", jer)
	}
	if len(p.Errors) == 0 || p.Errors[0].Field != "amount_cents" {
		t.Fatalf("字段级错误应指向 amount_cents，实际 %+v", p.Errors)
	}
}

// TestPayHTTPBalanceInsufficientIs409 余额不足：透传下游错误码。
func TestPayHTTPBalanceInsufficientIs409(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	f.balance.err = errs.New(errs.CodeFINInsufficientBalance, "可用余额不足")
	rec := payServe(f.h, `{"channel":"balance"}`, httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusConflict {
		t.Fatalf("应 409，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ── mix 分支 ────────────────────────────────────────────────────────────

// TestPayHTTPMixReturnsPaymentNo mix 响应必须带 spec 必填的 payment_no（真实读回）。
func TestPayHTTPMixReturnsPaymentNo(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	rec := payServe(f.h, `{"channel":"alipay","mix":{"balance_cents":3000,"gateway":"alipay"}}`,
		httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if loc != "/api/v1/client/billing/invoices/1/payments/9001" {
		t.Fatalf("Location 应指向支付单，实际 %q", loc)
	}
	data := httpDecodeData[map[string]any](t, rec)
	if data["payment_no"] != "PY-9001" {
		t.Fatalf("payment_no 应为 PY-9001，实际 %v", data["payment_no"])
	}
	if data["balance_cents"] != float64(3000) || data["amount_cents"] != float64(7000) {
		t.Fatalf("金额拆分错误: %v", data)
	}
}

// TestPayHTTPMixFallsBackToPlaceholderWhenLookupFails 读回失败不影响受理，用可辨识占位号。
func TestPayHTTPMixFallsBackToPlaceholderWhenLookupFails(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	f.repo.err = errNotReadable{}
	rec := payServe(f.h, `{"channel":"alipay","mix":{"balance_cents":3000,"gateway":"alipay"}}`,
		httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("读回失败不应让请求失败，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	data := httpDecodeData[map[string]any](t, rec)
	if data["payment_no"] != "PENDING-9001" {
		t.Fatalf("应使用可辨识占位号，实际 %v", data["payment_no"])
	}
}

// TestPayHTTPMixWithoutServiceIs409 未接混合支付时 mix 分支 409。
func TestPayHTTPMixWithoutServiceIs409(t *testing.T) {
	invoices := payInvoices()
	base := payHTTPBase(t, invoices)
	h, err := NewPayHandler(PayDeps{Base: base})
	if err != nil {
		t.Fatalf("NewPayHandler: %v", err)
	}
	rec := payServe(h, `{"channel":"alipay","mix":{"balance_cents":3000,"gateway":"alipay"}}`,
		httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusConflict {
		t.Fatalf("应 409，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ── 纯网关 / 未知通道 ───────────────────────────────────────────────────

// TestPayHTTPPureGatewayIs409 纯网关是配置缺口（409），不是参数错误（422）。
func TestPayHTTPPureGatewayIs409(t *testing.T) {
	for _, gw := range []string{"alipay", "wechat", "yipay", "stripe", "alipay_f2f"} {
		t.Run(gw, func(t *testing.T) {
			f := newPayHTTPFixture(t, payInvoices())
			rec := payServe(f.h, `{"channel":"`+gw+`"}`, httpClientClaims("508"), payHeaders())
			if rec.Code != http.StatusConflict {
				t.Fatalf("应 409，实际 %d（%s）", rec.Code, rec.Body.String())
			}
			var p errs.Problem
			if jer := json.Unmarshal(rec.Body.Bytes(), &p); jer != nil {
				t.Fatalf("解析 problem: %v", jer)
			}
			if p.Code != errs.CodeBILPaymentGatewayDisabled {
				t.Fatalf("业务码应为 %s，实际 %s", errs.CodeBILPaymentGatewayDisabled, p.Code)
			}
			if f.balance.calls != 0 || f.mix.calls != 0 {
				t.Fatal("被拒时不得动钱")
			}
		})
	}
}

// TestPayHTTPUnknownChannelIs422 不在 spec 枚举内的通道 → 422。
func TestPayHTTPUnknownChannelIs422(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	rec := payServe(f.h, `{"channel":"bitcoin"}`, httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var p errs.Problem
	if jer := json.Unmarshal(rec.Body.Bytes(), &p); jer != nil {
		t.Fatalf("解析 problem: %v", jer)
	}
	if len(p.Errors) == 0 || p.Errors[0].Field != "channel" {
		t.Fatalf("字段级错误应指向 channel，实际 %+v", p.Errors)
	}
}

// ── 校验与归属 ──────────────────────────────────────────────────────────

// TestPayHTTPMissingIdempotencyKeyIs422 缺幂等键必须拒绝。
func TestPayHTTPMissingIdempotencyKeyIs422(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	rec := payServe(f.h, `{"channel":"balance"}`, httpClientClaims("508"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.balance.calls != 0 {
		t.Fatal("缺幂等键不得进入支付")
	}
}

// TestPayHTTPForeignInvoiceIs404 他人账单统一 404。
func TestPayHTTPForeignInvoiceIs404(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	rec := payServe(f.h, `{"channel":"balance"}`, httpClientClaims("999"), payHeaders())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.balance.calls != 0 {
		t.Fatal("越权不得进入支付")
	}
}

// TestPayHTTPMissingChannelIs422 缺 channel → 422 且字段级错误指向 channel。
func TestPayHTTPMissingChannelIs422(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	rec := payServe(f.h, `{}`, httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var p errs.Problem
	if jer := json.Unmarshal(rec.Body.Bytes(), &p); jer != nil {
		t.Fatalf("解析 problem: %v", jer)
	}
	if len(p.Errors) == 0 || p.Errors[0].Field != "channel" {
		t.Fatalf("字段级错误应指向 channel，实际 %+v", p.Errors)
	}
}

func TestNewPayHandlerRequiresBase(t *testing.T) {
	if _, err := NewPayHandler(PayDeps{}); err == nil {
		t.Fatal("Base 为 nil 必须拒绝")
	}
}

// TestPayHTTPNoClaimsIs401 无 claims → 401，且不得触碰任何支付分支。
//
// 支付端点若把匿名请求解析成 userID=0，服务层会把它当成「系统发起」，
// 等于任何人都能对任意账单发起扣款/预扣。
func TestPayHTTPNoClaimsIs401(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	rec := payServe(f.h, `{"channel":"balance"}`, nil, payHeaders())
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.balance.calls != 0 || f.mix.calls != 0 {
		t.Fatal("无 claims 不得进入任何支付分支")
	}
}

// ── 小工具 ──────────────────────────────────────────────────────────────

// errNotReadable 是读取支付记录失败的哨兵。
type errNotReadable struct{}

func (errNotReadable) Error() string { return "store unavailable" }

// ptrTime 返回时间指针。
func ptrTime(t time.Time) *time.Time { return &t }

// payGatewayStub 是 `GatewayPayer` 的替身。
type payGatewayStub struct {
	payment *Payment
	err     error
	got     *CreatePaymentInput
}

func (g *payGatewayStub) CreatePayment(_ context.Context, in *CreatePaymentInput) (*Payment, error) {
	g.got = in
	if g.err != nil {
		return nil, g.err
	}
	return g.payment, nil
}

func (g *payGatewayStub) QueryStatus(context.Context, uint64) (*Payment, error) {
	return g.payment, nil
}

// TestPayHTTPPureGatewayCreatesPayment 注入 Gateway 后纯网关应 201 + pay_url。
//
// 这是阶段 2 的正路径验收：此前该分支无条件 409（缺 PaymentGatewayQuerier
// 生产实现），现在必须能真的建单并返回收银台地址。
func TestPayHTTPPureGatewayCreatesPayment(t *testing.T) {
	invoices := payInvoices()
	base := payHTTPBase(t, invoices)
	gw := &payGatewayStub{payment: &Payment{
		ID: 9100, PaymentNo: "PY-GW", InvoiceID: 1, UserID: 508,
		Channel: ChannelYipay, Status: PaymentPending, AmountCents: 10000,
		Currency: "CNY", PayURL: "https://pay.example/qr",
	}}
	repo := &payRepo{items: map[uint64]*Payment{9100: gw.payment}}
	h, err := NewPayHandler(PayDeps{Base: base, Gateway: gw, Payments: repo})
	if err != nil {
		t.Fatalf("NewPayHandler: %v", err)
	}

	rec := payServe(h, `{"channel":"yipay"}`, httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("纯网关应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	data := httpDecodeData[map[string]any](t, rec)
	if data["payment_no"] != "PY-GW" {
		t.Fatalf("payment_no = %v", data["payment_no"])
	}
	if data["channel"] != "yipay" {
		t.Fatalf("channel = %v", data["channel"])
	}
	if data["amount_cents"] != float64(10000) {
		t.Fatalf("amount_cents = %v", data["amount_cents"])
	}
	payload, ok := data["gateway_payload"].(map[string]any)
	if !ok || payload["pay_url"] != "https://pay.example/qr" {
		t.Fatalf("gateway_payload 应带 pay_url: %v", data["gateway_payload"])
	}
	if gw.got == nil || gw.got.InvoiceID != 1 || gw.got.Channel != ChannelYipay {
		t.Fatalf("服务收到的入参不对: %+v", gw.got)
	}
}

// TestPayHTTPPureGatewayRejectsMixFields 纯网关不得夹带余额部分。
func TestPayHTTPPureGatewayRejectsMixFields(t *testing.T) {
	invoices := payInvoices()
	base := payHTTPBase(t, invoices)
	gw := &payGatewayStub{payment: &Payment{ID: 1}}
	h, err := NewPayHandler(PayDeps{Base: base, Gateway: gw})
	if err != nil {
		t.Fatalf("NewPayHandler: %v", err)
	}
	rec := payServe(h, `{"channel":"yipay","amount_cents":3000}`, httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("带 amount_cents 的纯网关应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if gw.got != nil {
		t.Fatal("校验失败不得调用网关")
	}
}

// TestPayHTTPUnsupportedGatewayChannelIs409IsRealGateway 未实现的通道即使
// 注入了 Gateway 也必须 409（不能靠「有网关客户端」把 stripe 也放行）。
func TestPayHTTPUnsupportedGatewayChannelIs409IsRealGateway(t *testing.T) {
	invoices := payInvoices()
	base := payHTTPBase(t, invoices)
	gw := &payGatewayStub{payment: &Payment{ID: 1}}
	h, err := NewPayHandler(PayDeps{Base: base, Gateway: gw})
	if err != nil {
		t.Fatalf("NewPayHandler: %v", err)
	}
	rec := payServe(h, `{"channel":"stripe"}`, httpClientClaims("508"), payHeaders())
	if rec.Code != http.StatusConflict {
		t.Fatalf("stripe 应 409，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if gw.got != nil {
		t.Fatal("未实现的通道不得调用网关")
	}
}
