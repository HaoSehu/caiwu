package billing

// 充值创建（`clientCreateRecharge`）的单测。
//
// # 这一层的风险形态
//
// 与只读端点不同，创建路径的每个 bug 都直接对应资金后果：
//
//   - 预下单失败却留下账单 → 「待支付」统计长期虚高，且运营会去追一笔不存在的充值；
//   - 幂等没接 → 同键重试建出两张可支付单，用户可能付两次；
//   - 金额上下界漏校验 → 0 元单或 100 万元单被送到网关；
//   - 渠道不校验是否启用 → 用户从旧页面选到已关闭的渠道，点了就失败；
//   - 拿到 0 支付单号仍返回 201 → 客户端无法对账，回调到达时无人认领。
//
// 这些都不需要数据库：用内存替身即可精确断言「写了几次、写了什么、返回什么」。
// **重点断言副作用次数**，而不只是状态码——「501 了但账单已建」正是要防的。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// memRechargeInvoiceWriter 记录充值账单的写入与作废。
type memRechargeInvoiceWriter struct {
	inserted  []Invoice
	insertErr error
	nextID    uint64

	cancelledIDs []uint64
	cancelRows   int64
	cancelErr    error
}

func (m *memRechargeInvoiceWriter) InsertUnpaidRecharge(_ context.Context, inv *Invoice) (uint64, error) {
	if m.insertErr != nil {
		return 0, m.insertErr
	}
	m.nextID++
	id := m.nextID
	inv.ID = id
	// 存**写库后**的快照（含 ID）：测试要比对「作废的账单 ID」与「插入的账单 ID」
	// 是同一张，存写库前的值会让两者永远对不上。
	snapshot := *inv
	m.inserted = append(m.inserted, snapshot)
	return id, nil
}

func (m *memRechargeInvoiceWriter) CancelUnpaidRecharge(_ context.Context, invoiceID uint64, _ time.Time) (int64, error) {
	m.cancelledIDs = append(m.cancelledIDs, invoiceID)
	if m.cancelErr != nil {
		return 0, m.cancelErr
	}
	if m.cancelRows != 0 {
		return m.cancelRows, nil
	}
	return 1, nil
}

// memPlacer 是 `MixGateway` 的替身。
type memPlacer struct {
	paymentID uint64
	payURL    string
	err       error
	// zeroID 模拟「实现违约」：err=nil 但 paymentID=0
	zeroID bool

	calls   int
	lastPay *Payment
	lastKey string
}

func (m *memPlacer) CreatePendingPayment(_ context.Context, p *Payment, key string) (uint64, string, error) {
	m.calls++
	m.lastPay = p
	m.lastKey = key
	if m.err != nil {
		return 0, "", m.err
	}
	if m.zeroID {
		return 0, "", nil
	}
	// 模拟适配器：落库后回填 ID
	p.ID = m.paymentID
	return m.paymentID, m.payURL, nil
}

// memRechargePaymentReader 按 ID 返回支付单（模拟「适配器生成 payment_no」）。
type memRechargePaymentReader struct {
	items map[uint64]*Payment
	err   error
}

func (m *memRechargePaymentReader) GetByID(_ context.Context, id uint64) (*Payment, error) {
	if m.err != nil {
		return nil, m.err
	}
	p, ok := m.items[id]
	if !ok {
		return nil, nil // 契约：不存在返回 (nil, nil)
	}
	cp := *p
	return &cp, nil
}

// memRechargeIdempotency 是充值幂等替身。
type memRechargeIdempotency struct {
	// replay 非 nil 时表示命中重放
	replay   *RechargeReplay
	beginErr error

	succeedCalls int
	failCalls    int
	lastPayload  []byte
	lastKey      string
}

func (m *memRechargeIdempotency) Begin(_ context.Context, key string, payload []byte, _ uint64) (uint64, *RechargeReplay, error) {
	m.lastKey, m.lastPayload = key, payload
	if m.beginErr != nil {
		return 0, nil, m.beginErr
	}
	if m.replay != nil {
		return 0, m.replay, nil
	}
	return 7, nil, nil
}

func (m *memRechargeIdempotency) Succeed(context.Context, uint64, *RechargeReplay) error {
	m.succeedCalls++
	return nil
}

func (m *memRechargeIdempotency) Fail(context.Context, uint64, error) error {
	m.failCalls++
	return nil
}

// rechargeCreateFixture 组装一整套可用的替身。
type rechargeCreateFixture struct {
	invoices *memRechargeInvoiceWriter
	placer   *memPlacer
	payments *memRechargePaymentReader
	guard    *memRechargeIdempotency
	svc      *RechargeCreateService
}

func newRechargeCreateFixture(t *testing.T) *rechargeCreateFixture {
	t.Helper()
	f := &rechargeCreateFixture{
		invoices: &memRechargeInvoiceWriter{},
		placer:   &memPlacer{paymentID: 42, payURL: "https://pay.example.com/x"},
		payments: &memRechargePaymentReader{items: map[uint64]*Payment{
			42: {
				ID: 42, PaymentNo: "PY-REAL-42", InvoiceID: 1,
				Channel: ChannelAlipay, Status: PaymentPending,
				AmountCents: 10000, Currency: CurrencyCNY,
			},
		}},
		guard: &memRechargeIdempotency{},
	}
	svc, err := NewRechargeCreateService(f.invoices, f.placer, f.payments, f.guard)
	if err != nil {
		t.Fatalf("NewRechargeCreateService: %v", err)
	}
	f.svc = svc
	return f
}

// validRechargeRequest 返回一个合法请求。
func validRechargeRequest() *RechargeCreateRequest {
	return &RechargeCreateRequest{
		UserID: 508, AmountCents: 10000, Channel: "alipay",
		IdempotencyKey: "recharge-key-0123456789",
	}
}

// ── 服务层 ──────────────────────────────────────────────────────────────

// TestRechargeCreateHappyPath 成功路径必须：建 1 张未付充值账单 → 调 1 次 placer → 回真实 payment_no。
func TestRechargeCreateHappyPath(t *testing.T) {
	f := newRechargeCreateFixture(t)
	res, err := f.svc.Create(context.Background(), validRechargeRequest())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(f.invoices.inserted) != 1 {
		t.Fatalf("应只建 1 张账单，实际 %d", len(f.invoices.inserted))
	}
	inv := f.invoices.inserted[0]
	if inv.Type != InvoiceTypeRecharge {
		t.Fatalf("账单类型 = %q，期望 %q", inv.Type, InvoiceTypeRecharge)
	}
	if inv.Status != InvoiceUnpaid {
		t.Fatalf("账单初始状态 = %q，期望 unpaid", inv.Status)
	}
	if inv.AmountCents != 10000 || inv.PayableCents != 10000 {
		t.Fatalf("金额 = %d/%d，期望 10000/10000", inv.AmountCents, inv.PayableCents)
	}
	if inv.RequiresRefundState != RefundStateNone {
		t.Fatalf("requires_refund_state = %q，期望 none（否则 DB CHECK 会拒）", inv.RequiresRefundState)
	}
	if f.placer.calls != 1 {
		t.Fatalf("placer 调用次数 = %d，期望 1", f.placer.calls)
	}
	if f.placer.lastPay == nil || f.placer.lastPay.InvoiceID != inv.ID {
		t.Fatalf("placer 收到的 Payment.InvoiceID = %v，期望 %d",
			f.placer.lastPay, inv.ID)
	}
	if f.placer.lastKey != "recharge-key-0123456789" {
		t.Fatalf("幂等键未透传给网关: %q", f.placer.lastKey)
	}
	if len(f.invoices.cancelledIDs) != 0 {
		t.Fatalf("成功路径不应作废账单，实际作废 %v", f.invoices.cancelledIDs)
	}
	// payment_no 必须来自读回，而不是凭空生成
	if res.PaymentNo != "PY-REAL-42" {
		t.Fatalf("payment_no = %q，期望读回的 PY-REAL-42", res.PaymentNo)
	}
	if res.PayURL != "https://pay.example.com/x" {
		t.Fatalf("pay_url = %q", res.PayURL)
	}
	if f.guard.succeedCalls != 1 {
		t.Fatalf("幂等 Succeed 调用次数 = %d，期望 1", f.guard.succeedCalls)
	}
	if f.guard.failCalls != 0 {
		t.Fatalf("成功路径不应调用 Fail，实际 %d 次", f.guard.failCalls)
	}
}

// TestRechargeCreateAmountBounds 金额上下界：1 元..50000 元（分）。
func TestRechargeCreateAmountBounds(t *testing.T) {
	cases := []struct {
		name    string
		amount  int64
		wantErr bool
	}{
		{"零", 0, true},
		{"负数", -100, true},
		{"低于下限", MinRechargeAmountCents - 1, true},
		{"恰好下限", MinRechargeAmountCents, false},
		{"恰好上限", MaxRechargeAmountCents, false},
		{"高于上限", MaxRechargeAmountCents + 1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRechargeCreateFixture(t)
			req := validRechargeRequest()
			req.AmountCents = c.amount
			_, err := f.svc.Create(context.Background(), req)
			if c.wantErr {
				if err == nil {
					t.Fatalf("金额 %d 应被拒绝", c.amount)
				}
				if biz := errs.As(err); biz == nil || biz.Code != errs.CodeBILPaymentAmountOutOfRange {
					t.Fatalf("错误码 = %v，期望 %q", biz, errs.CodeBILPaymentAmountOutOfRange)
				}
				if f.placer.calls != 0 {
					t.Fatalf("金额非法却调用了网关（%d 次）", f.placer.calls)
				}
				if len(f.invoices.inserted) != 0 {
					t.Fatalf("金额非法却建了账单（%d 张）", len(f.invoices.inserted))
				}
				return
			}
			if err != nil {
				t.Fatalf("金额 %d 应被接受，实际 %v", c.amount, err)
			}
		})
	}
}

// TestRechargeCreateYipayIsAccepted 钉死阶段 0 裁决：yipay 可发起充值。
//
// 与 `TestRechargeCreateRejectsUnsupportedChannel` 互斥。移出白名单会让
// 这条变红，从而必须显式确认口径变更。
func TestRechargeCreateYipayIsAccepted(t *testing.T) {
	f := newRechargeCreateFixture(t)
	req := validRechargeRequest()
	req.Channel = "yipay"
	if _, err := f.svc.Create(context.Background(), req); err != nil {
		t.Fatalf("yipay 充值应被受理，实际 %v", err)
	}
	if f.placer.calls != 1 {
		t.Fatalf("应调用网关 1 次，实际 %d", f.placer.calls)
	}
	if f.placer.lastPay == nil || f.placer.lastPay.Channel != ChannelYipay {
		t.Fatalf("网关收到的通道应为 yipay，实际 %+v", f.placer.lastPay)
	}
}

// TestRechargeCreateRejectsUnsupportedChannel 契约枚举内但本域未实现的通道 → 409。
//
// `yipay` 2026-11-29 起已移入 `IsRealGateway()`（生产唯一实际网关），
// 不再属于本清单；它的正路径由 `TestRechargeCreateYipayIsAccepted` 覆盖。
func TestRechargeCreateRejectsUnsupportedChannel(t *testing.T) {
	for _, ch := range []string{"stripe", "alipay_f2f"} {
		t.Run(ch, func(t *testing.T) {
			f := newRechargeCreateFixture(t)
			req := validRechargeRequest()
			req.Channel = ch
			_, err := f.svc.Create(context.Background(), req)
			if err == nil {
				t.Fatalf("通道 %s 应被拒绝", ch)
			}
			biz := errs.As(err)
			if biz == nil || biz.Code != errs.CodeBILPaymentGatewayDisabled {
				t.Fatalf("错误码 = %v，期望 %q", biz, errs.CodeBILPaymentGatewayDisabled)
			}
			if !errors.Is(err, ErrRechargeChannelDisabled) {
				t.Fatalf("错误链应携带 ErrRechargeChannelDisabled，实际 %v", err)
			}
			if f.placer.calls != 0 || len(f.invoices.inserted) != 0 {
				t.Fatal("渠道非法却产生了写入副作用")
			}
		})
	}
}

// TestRechargeCreateRejectsUnknownChannel 契约枚举外的通道 → 422。
func TestRechargeCreateRejectsUnknownChannel(t *testing.T) {
	f := newRechargeCreateFixture(t)
	req := validRechargeRequest()
	req.Channel = "bitcoin"
	_, err := f.svc.Create(context.Background(), req)
	if err == nil {
		t.Fatal("枚举外通道应被拒绝")
	}
	if biz := errs.As(err); biz == nil || biz.Code != errs.CodePLTValidationFailed {
		t.Fatalf("错误码 = %v，期望 %q", biz, errs.CodePLTValidationFailed)
	}
}

// TestRechargeCreateGatewayFailureVoidsInvoice 预下单失败必须作废账单并上抛错误。
//
// 这是本端点最重要的一条：不能留下「有账单、没支付单」的孤儿记录。
func TestRechargeCreateGatewayFailureVoidsInvoice(t *testing.T) {
	f := newRechargeCreateFixture(t)
	f.placer.err = errors.New("网关超时")
	_, err := f.svc.Create(context.Background(), validRechargeRequest())
	if err == nil {
		t.Fatal("预下单失败应上抛错误")
	}
	if len(f.invoices.inserted) != 1 {
		t.Fatalf("应建过 1 张账单（随后作废），实际 %d", len(f.invoices.inserted))
	}
	if len(f.invoices.cancelledIDs) != 1 {
		t.Fatalf("预下单失败必须作废账单，实际作废 %v", f.invoices.cancelledIDs)
	}
	if f.invoices.cancelledIDs[0] != f.invoices.inserted[0].ID {
		t.Fatalf("作废的账单 ID = %d，期望 %d",
			f.invoices.cancelledIDs[0], f.invoices.inserted[0].ID)
	}
	if f.guard.failCalls != 1 {
		t.Fatalf("失败必须落幂等终态（Fail），实际 %d 次", f.guard.failCalls)
	}
	if f.guard.succeedCalls != 0 {
		t.Fatal("失败路径不应调用 Succeed")
	}
}

// TestRechargeCreateVoidFailureIsSurfaced 作废失败不得吞掉：两个错误都要保留。
func TestRechargeCreateVoidFailureIsSurfaced(t *testing.T) {
	f := newRechargeCreateFixture(t)
	f.placer.err = errors.New("网关超时")
	f.invoices.cancelErr = errors.New("db down")
	_, err := f.svc.Create(context.Background(), validRechargeRequest())
	if err == nil {
		t.Fatal("应上抛错误")
	}
	msg := err.Error()
	if !strings.Contains(msg, "网关超时") || !strings.Contains(msg, "db down") {
		t.Fatalf("错误必须同时保留网关失败与作废失败，实际 %q", msg)
	}
	if !strings.Contains(msg, "人工核对") {
		t.Fatalf("作废失败必须提示人工核对，实际 %q", msg)
	}
}

// TestRechargeCreateZeroPaymentIDIsFailure 网关返回 0 支付单号视为实现违约。
func TestRechargeCreateZeroPaymentIDIsFailure(t *testing.T) {
	f := newRechargeCreateFixture(t)
	f.placer.zeroID = true
	_, err := f.svc.Create(context.Background(), validRechargeRequest())
	if err == nil {
		t.Fatal("paymentID=0 应视为失败")
	}
	if len(f.invoices.cancelledIDs) != 1 {
		t.Fatalf("违约时必须作废账单，实际作废 %v", f.invoices.cancelledIDs)
	}
	if !strings.Contains(err.Error(), "支付单号") {
		t.Fatalf("错误应点明缺支付单号，实际 %q", err.Error())
	}
}

// TestRechargeCreateMissingPaymentNoIsFailure 读回不到 payment_no 时不得伪造一个。
func TestRechargeCreateMissingPaymentNoIsFailure(t *testing.T) {
	f := newRechargeCreateFixture(t)
	// 删除读回记录 → GetByID 返回 (nil, nil)
	delete(f.payments.items, 42)
	_, err := f.svc.Create(context.Background(), validRechargeRequest())
	if err == nil {
		t.Fatal("读不回支付单应失败")
	}
	if biz := errs.As(err); biz == nil || biz.Code != errs.CodePLTInternal {
		t.Fatalf("错误码 = %v，期望 PLT_INTERNAL", biz)
	}
}

// TestRechargeCreateCrossInvoicePaymentIsRejected 读回的支付单挂在别的账单上 → 拒绝。
func TestRechargeCreateCrossInvoicePaymentIsRejected(t *testing.T) {
	f := newRechargeCreateFixture(t)
	f.payments.items[42].InvoiceID = 999 // 串单
	_, err := f.svc.Create(context.Background(), validRechargeRequest())
	if err == nil {
		t.Fatal("串单必须被拒绝")
	}
	if !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("错误应点明串单，实际 %q", err.Error())
	}
}

// TestRechargeCreateIdempotentReplay 同键重放：不再建单，直接返回首次结果。
func TestRechargeCreateIdempotentReplay(t *testing.T) {
	f := newRechargeCreateFixture(t)
	f.guard.replay = &RechargeReplay{InvoiceID: 1, PaymentID: 42}
	res, err := f.svc.Create(context.Background(), validRechargeRequest())
	if err != nil {
		t.Fatalf("重放应成功: %v", err)
	}
	if len(f.invoices.inserted) != 0 {
		t.Fatalf("重放不得再建账单，实际 %d 张", len(f.invoices.inserted))
	}
	if f.placer.calls != 0 {
		t.Fatalf("重放不得再调网关，实际 %d 次", f.placer.calls)
	}
	if res.PaymentNo != "PY-REAL-42" {
		t.Fatalf("重放应回首次 payment_no，实际 %q", res.PaymentNo)
	}
	// pay_url 不落幂等记录：重放回的是当前读回的（此替身没有，故为空）
	if res.PayURL != "" {
		t.Fatalf("重放不应回放旧的 pay_url，实际 %q", res.PayURL)
	}
}

// TestRechargeCreateIdempotencyFingerprint 摘要只含资金字段：改 return_url 不冲突，改金额冲突。
func TestRechargeCreateIdempotencyFingerprint(t *testing.T) {
	f := newRechargeCreateFixture(t)
	req := validRechargeRequest()
	if _, err := f.svc.Create(context.Background(), req); err != nil {
		t.Fatalf("Create: %v", err)
	}
	base := string(f.guard.lastPayload)

	// 改 return_url：不影响摘要（同一个 key 的合法重试）
	f2 := newRechargeCreateFixture(t)
	req2 := validRechargeRequest()
	req2.ReturnURL = "https://console.example.com/return"
	if _, err := f2.svc.Create(context.Background(), req2); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if string(f2.guard.lastPayload) != base {
		t.Fatalf("return_url 不应进入幂等摘要：\n%s\nvs\n%s", base, f2.guard.lastPayload)
	}

	// 改金额：摘要必须变（否则同键能改金额）
	f3 := newRechargeCreateFixture(t)
	req3 := validRechargeRequest()
	req3.AmountCents = 20000
	if _, err := f3.svc.Create(context.Background(), req3); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if string(f3.guard.lastPayload) == base {
		t.Fatal("金额必须进入幂等摘要")
	}
}

// TestRechargeCreateNilPlacerIsGatewayUnavailable placer 为 nil 必须在写任何东西之前 501。
func TestRechargeCreateNilPlacerIsGatewayUnavailable(t *testing.T) {
	f := newRechargeCreateFixture(t)
	svc, err := NewRechargeCreateService(f.invoices, nil, f.payments, f.guard)
	if err != nil {
		t.Fatalf("NewRechargeCreateService(nil placer) 应允许构造: %v", err)
	}
	_, cerr := svc.Create(context.Background(), validRechargeRequest())
	if cerr == nil {
		t.Fatal("placer 为 nil 应失败")
	}
	if !errors.Is(cerr, ErrRechargeGatewayUnavailable) {
		t.Fatalf("错误应携带 ErrRechargeGatewayUnavailable，实际 %v", cerr)
	}
	if len(f.invoices.inserted) != 0 {
		t.Fatalf("能力缺失时不得建账单，实际 %d 张", len(f.invoices.inserted))
	}
	if f.guard.lastKey != "" {
		t.Fatal("能力缺失时不应占用幂等键")
	}
}

// TestRechargeCreateConstructorFailClosed 缺关键依赖必须构造失败。
func TestRechargeCreateConstructorFailClosed(t *testing.T) {
	f := newRechargeCreateFixture(t)
	cases := []struct {
		name     string
		invoices RechargeInvoiceWriter
		payments RechargePaymentReader
		guard    RechargeIdempotency
	}{
		{"缺账单写入", nil, f.payments, f.guard},
		{"缺支付读回", f.invoices, nil, f.guard},
		{"缺幂等", f.invoices, f.payments, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewRechargeCreateService(c.invoices, f.placer, c.payments, c.guard); err == nil {
				t.Fatal("缺关键依赖应构造失败（fail-closed）")
			}
		})
	}
}

// ── HTTP 层 ─────────────────────────────────────────────────────────────

// rechargeHTTPFixture 组装带创建服务的 handler。
type rechargeHTTPFixture struct {
	h       *RechargeHandler
	invoice *memRechargeInvoiceWriter
	placer  *memPlacer
	guard   *memRechargeIdempotency
	reader  *memChannelReader
}

func newRechargeHTTPFixture(t *testing.T, enabled ...string) *rechargeHTTPFixture {
	t.Helper()
	f := &rechargeHTTPFixture{
		invoice: &memRechargeInvoiceWriter{},
		placer:  &memPlacer{paymentID: 42, payURL: "https://pay.example.com/x"},
		guard:   &memRechargeIdempotency{},
	}
	chans := make([]RechargeChannel, 0, len(enabled))
	for _, c := range enabled {
		chans = append(chans, RechargeChannel{Code: c, Name: c, Enabled: true})
	}
	f.reader = &memChannelReader{items: chans}
	payments := &memRechargePaymentReader{items: map[uint64]*Payment{
		42: {ID: 42, PaymentNo: "PY-REAL-42", InvoiceID: 1,
			Channel: ChannelAlipay, Status: PaymentPending,
			AmountCents: 10000, Currency: CurrencyCNY},
	}}
	svc, err := NewRechargeCreateService(f.invoice, f.placer, payments, f.guard)
	if err != nil {
		t.Fatalf("NewRechargeCreateService: %v", err)
	}
	chSvc, err := NewRechargeChannelService(f.reader)
	if err != nil {
		t.Fatalf("NewRechargeChannelService: %v", err)
	}
	h, err := NewRechargeHandler(RechargeDeps{
		Base:     newBillingFake(t).h,
		Channels: chSvc,
		Create:   svc,
		Placer:   f.placer,
	})
	if err != nil {
		t.Fatalf("NewRechargeHandler: %v", err)
	}
	f.h = h
	return f
}

// TestRechargeHTTPCreateCreated 201 + Location + 契约字段。
func TestRechargeHTTPCreateCreated(t *testing.T) {
	f := newRechargeHTTPFixture(t, "alipay", "wechat")
	rec := rechargeServeBody(f.h, http.MethodPost, "/client/recharges",
		`{"amount_cents":10000,"channel":"alipay"}`,
		map[string]string{IdempotencyHeader: "recharge-key-0123456789"},
		rechargeClientClaims("508"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("状态码 = %d，期望 201（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/client/recharges/PY-REAL-42" {
		t.Fatalf("Location = %q", loc)
	}
	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("body 不是 JSON: %v（%s）", err, rec.Body.String())
	}
	for _, key := range []string{"payment_no", "amount_cents", "channel", "status", "created_at"} {
		if _, ok := env.Data[key]; !ok {
			t.Fatalf("响应缺契约必填字段 %q: %s", key, rec.Body.String())
		}
	}
	if env.Data["status"] != string(RechargePending) {
		t.Fatalf("status = %v，期望 pending", env.Data["status"])
	}
	payload, ok := env.Data["gateway_payload"].(map[string]any)
	if !ok {
		t.Fatalf("gateway_payload 必须是对象: %s", rec.Body.String())
	}
	if payload["pay_url"] != "https://pay.example.com/x" {
		t.Fatalf("gateway_payload.pay_url = %v", payload["pay_url"])
	}
}

// TestRechargeHTTPCreateRequiresIdempotencyKey 缺幂等键 → 422，且不触达服务。
func TestRechargeHTTPCreateRequiresIdempotencyKey(t *testing.T) {
	f := newRechargeHTTPFixture(t, "alipay")
	rec := rechargeServeBody(f.h, http.MethodPost, "/client/recharges",
		`{"amount_cents":10000,"channel":"alipay"}`, nil,
		rechargeClientClaims("508"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("状态码 = %d，期望 422（body=%s）", rec.Code, rec.Body.String())
	}
	if len(f.invoice.inserted) != 0 || f.placer.calls != 0 {
		t.Fatal("缺幂等键却产生了写入副作用")
	}
}

// TestRechargeHTTPCreateRequiresClaims 缺 claims → 401/403，不进入写入。
func TestRechargeHTTPCreateRequiresClaims(t *testing.T) {
	f := newRechargeHTTPFixture(t, "alipay")
	rec := rechargeServeBody(f.h, http.MethodPost, "/client/recharges",
		`{"amount_cents":10000,"channel":"alipay"}`,
		map[string]string{IdempotencyHeader: "recharge-key-0123456789"}, nil)
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("状态码 = %d，期望 401/403（body=%s）", rec.Code, rec.Body.String())
	}
	if len(f.invoice.inserted) != 0 {
		t.Fatal("缺 claims 却建了账单")
	}
}

// TestRechargeHTTPCreateRejectsDisabledChannel 渠道未启用 → 409，且**不建账单**。
//
// 关键点：渠道校验必须在服务调用之前，否则会先建一张账单再发现渠道不可用。
func TestRechargeHTTPCreateRejectsDisabledChannel(t *testing.T) {
	f := newRechargeHTTPFixture(t, "wechat") // 只开微信
	rec := rechargeServeBody(f.h, http.MethodPost, "/client/recharges",
		`{"amount_cents":10000,"channel":"alipay"}`,
		map[string]string{IdempotencyHeader: "recharge-key-0123456789"},
		rechargeClientClaims("508"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d，期望 409（body=%s）", rec.Code, rec.Body.String())
	}
	var p map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("body 不是 JSON: %v", err)
	}
	if code, _ := p["code"].(string); code != string(errs.CodeBILPaymentGatewayDisabled) {
		t.Fatalf("业务码 = %q，期望 %q", code, errs.CodeBILPaymentGatewayDisabled)
	}
	if len(f.invoice.inserted) != 0 {
		t.Fatalf("渠道未启用却建了账单（%d 张）", len(f.invoice.inserted))
	}
	if f.placer.calls != 0 {
		t.Fatal("渠道未启用却调用了网关")
	}
}

// TestRechargeHTTPCreateChannelListErrorIs500 读渠道清单失败 → 500（不伪装成 4xx）。
func TestRechargeHTTPCreateChannelListErrorIs500(t *testing.T) {
	f := newRechargeHTTPFixture(t, "alipay")
	f.reader.err = errors.New("db down")
	rec := rechargeServeBody(f.h, http.MethodPost, "/client/recharges",
		`{"amount_cents":10000,"channel":"alipay"}`,
		map[string]string{IdempotencyHeader: "recharge-key-0123456789"},
		rechargeClientClaims("508"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
	if len(f.invoice.inserted) != 0 {
		t.Fatal("渠道清单读失败却建了账单")
	}
}

// TestRechargeHTTPCreateRejectsUnknownField 未知字段必须 422（DisallowUnknownFields）。
func TestRechargeHTTPCreateRejectsUnknownField(t *testing.T) {
	f := newRechargeHTTPFixture(t, "alipay")
	rec := rechargeServeBody(f.h, http.MethodPost, "/client/recharges",
		`{"amount_cents":10000,"channel":"alipay","amount":100}`,
		map[string]string{IdempotencyHeader: "recharge-key-0123456789"},
		rechargeClientClaims("508"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("状态码 = %d，期望 422（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestRechargeHTTPCreateMinimumAmount 恰好 1 元可通过（边界值回归）。
func TestRechargeHTTPCreateMinimumAmount(t *testing.T) {
	f := newRechargeHTTPFixture(t, "alipay")
	rec := rechargeServeBody(f.h, http.MethodPost, "/client/recharges",
		`{"amount_cents":100,"channel":"alipay"}`,
		map[string]string{IdempotencyHeader: "recharge-key-0123456789"},
		rechargeClientClaims("508"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("1 元应可通过，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestRechargeHTTPGateMismatchIsAssemblyError Create 与 Placer 不一致必须在构造期拒绝。
func TestRechargeHTTPGateMismatchIsAssemblyError(t *testing.T) {
	f := newRechargeHTTPFixture(t, "alipay")
	_, err := NewRechargeHandler(RechargeDeps{
		Base:   newBillingFake(t).h,
		Create: f.h.create,
		Placer: nil, // 与服务内持有的非 nil placer 矛盾
	})
	if err == nil {
		t.Fatal("Create 非 nil 但 Placer 为 nil 应在构造期被拒绝")
	}
}

// TestRechargeHTTPMissingServiceIs501 Create 为 nil（装配漏了）也必须 501 且点明缺什么。
func TestRechargeHTTPMissingServiceIs501(t *testing.T) {
	h, err := NewRechargeHandler(RechargeDeps{
		Base:   newBillingFake(t).h,
		Placer: &memPlacer{paymentID: 42},
	})
	if err != nil {
		t.Fatalf("NewRechargeHandler: %v", err)
	}
	rec := rechargeServeBody(h, http.MethodPost, "/client/recharges",
		`{"amount_cents":10000,"channel":"alipay"}`,
		map[string]string{IdempotencyHeader: "recharge-key-0123456789"},
		rechargeClientClaims("508"))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("状态码 = %d，期望 501（body=%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "RechargeCreateService") {
		t.Fatalf("detail 应点明缺 RechargeCreateService，实际 %s", rec.Body.String())
	}
}

// TestRechargeChannelEnabledChannelsFiltersUnsupported EnabledChannels 必须滤掉本域不支持的通道。
//
// 渠道列表可以展示「装了但本域不支持」的插件（配置事实），但**发起充值**必须
// 与之一致：否则用户从列表里选到一个 created 就失败的渠道。
func TestRechargeChannelEnabledChannelsFiltersUnsupported(t *testing.T) {
	reader := &memChannelReader{items: []RechargeChannel{
		{Code: "alipay", Name: "支付宝", Enabled: true},
		{Code: "wechat", Name: "微信", Enabled: true},
		{Code: "stripe", Name: "Stripe", Enabled: true},  // 契约枚举内但不支持
		{Code: "alipay_f2f", Name: "当面付", Enabled: true}, // 同上
		{Code: "bogus", Name: "未登记", Enabled: true},      // 枚举外
	}}
	svc, err := NewRechargeChannelService(reader)
	if err != nil {
		t.Fatalf("NewRechargeChannelService: %v", err)
	}
	got, err := svc.EnabledChannels(context.Background())
	if err != nil {
		t.Fatalf("EnabledChannels: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应只剩 2 个受支持渠道，实际 %d：%+v", len(got), got)
	}
	codes := map[string]bool{}
	for _, ch := range got {
		codes[ch.Code] = true
	}
	if !codes["alipay"] || !codes["wechat"] {
		t.Fatalf("应保留 alipay/wechat，实际 %+v", codes)
	}
}
