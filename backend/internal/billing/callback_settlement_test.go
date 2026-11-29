package billing

// 回调入账的负向/正向不变量：
//   - 正常：支付单 pending + 账单 unpaid + 金额一致 → 双推进，afterPaid 触发一次；
//   - 重复：支付单已 succeeded → 幂等成功，不重复 MarkPaid；
//   - 金额不一致 → 拒绝，支付单与账单都不动；
//   - 已退款账单 → 拒绝；
//   - 通道不一致 → 拒绝。

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

type settlePayRepo struct {
	p         *Payment
	markCalls int
	markErr   error
}

func (r *settlePayRepo) GetByOutTradeNoForUpdate(_ context.Context, outTradeNo string) (*Payment, error) {
	if r.p == nil || r.p.PaymentNo != outTradeNo {
		return nil, nil
	}
	c := *r.p
	return &c, nil
}

func (r *settlePayRepo) MarkSucceeded(_ context.Context, _ uint64, tradeNo string, paidAt time.Time) error {
	if r.markErr != nil {
		return r.markErr
	}
	if r.p.Status != PaymentPending {
		return errors.New("settlePayRepo: 支付单不是 pending")
	}
	r.markCalls++
	r.p.Status = PaymentSucceeded
	r.p.GatewayTradeNo = tradeNo
	r.p.PaidAt = &paidAt
	return nil
}

type settleInvoiceRepo struct {
	inv       *Invoice
	markCalls int
	markErr   error
}

func (r *settleInvoiceRepo) GetForUpdate(_ context.Context, _ uint64) (*Invoice, error) {
	c := *r.inv
	return &c, nil
}

func (r *settleInvoiceRepo) MarkPaid(_ context.Context, _ uint64, paidCents int64, paidAt time.Time) error {
	if r.markErr != nil {
		return r.markErr
	}
	r.markCalls++
	r.inv.PaidCents = paidCents
	r.inv.Status = InvoicePaid
	r.inv.PaidAt = &paidAt
	return nil
}

type settleTx struct {
	calls int
}

func (t *settleTx) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	t.calls++
	return fn(ctx)
}

type settleAfterPaid struct {
	calls     int
	invoiceID uint64
}

func (s *settleAfterPaid) hook(_ context.Context, invoiceID uint64) {
	s.calls++
	s.invoiceID = invoiceID
}

func newSettlementFixture(t *testing.T) (*CallbackSettlementService, *settlePayRepo, *settleInvoiceRepo, *settleAfterPaid) {
	t.Helper()
	payments := &settlePayRepo{p: &Payment{
		ID: 11, PaymentNo: "PAY-11", InvoiceID: 7, UserID: 508,
		Channel: ChannelAlipay, Status: PaymentPending, AmountCents: 10000, Currency: "CNY",
	}}
	invoices := &settleInvoiceRepo{inv: &Invoice{
		ID: 7, InvoiceNo: "IV-7", UserID: 508, Status: InvoiceUnpaid,
		AmountCents: 10000, PayableCents: 10000, PaidCents: 0,
	}}
	svc, err := NewCallbackSettlementService(payments, invoices, invoices, &settleTx{}, okAuditor{})
	if err != nil {
		t.Fatalf("NewCallbackSettlementService: %v", err)
	}
	after := &settleAfterPaid{}
	if err := svc.SetAfterPaid(after.hook); err != nil {
		t.Fatalf("SetAfterPaid: %v", err)
	}
	return svc, payments, invoices, after
}

func settleInput(amount int64) *CallbackSettlementInput {
	return &CallbackSettlementInput{
		Channel:        ChannelAlipay,
		OutTradeNo:     "PAY-11",
		GatewayTradeNo: "ALI-1",
		AmountCents:    amount,
		PaidAt:         time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
	}
}

func TestCallbackSettlementSucceeds(t *testing.T) {
	svc, payments, invoices, after := newSettlementFixture(t)

	invoiceID, err := svc.Settle(context.Background(), settleInput(10000))
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if invoiceID != 7 {
		t.Fatalf("invoiceID = %d，期望 7", invoiceID)
	}
	if payments.markCalls != 1 || payments.p.Status != PaymentSucceeded {
		t.Fatalf("支付单应推进为 succeeded（calls=%d status=%s）", payments.markCalls, payments.p.Status)
	}
	if invoices.markCalls != 1 || invoices.inv.Status != InvoicePaid {
		t.Fatalf("账单应推进为 paid（calls=%d status=%s）", invoices.markCalls, invoices.inv.Status)
	}
	if after.calls != 1 || after.invoiceID != 7 {
		t.Fatalf("afterPaid 应触发一次（calls=%d id=%d）", after.calls, after.invoiceID)
	}
}

func TestCallbackSettlementDuplicateIsIdempotent(t *testing.T) {
	svc, payments, invoices, after := newSettlementFixture(t)
	payments.p.Status = PaymentSucceeded
	payments.p.GatewayTradeNo = "ALI-1"
	invoices.inv.Status = InvoicePaid

	invoiceID, err := svc.Settle(context.Background(), settleInput(10000))
	if err != nil {
		t.Fatalf("重复回调应幂等成功: %v", err)
	}
	if invoiceID != 7 {
		t.Fatalf("invoiceID = %d", invoiceID)
	}
	if payments.markCalls != 0 || invoices.markCalls != 0 {
		t.Fatalf("重复回调不得重复推进（pay=%d inv=%d）", payments.markCalls, invoices.markCalls)
	}
	if after.calls != 1 {
		t.Fatalf("重复回调仍应触发履约（幂等）一次，实际 %d", after.calls)
	}
}

func TestCallbackSettlementRejectsAmountMismatch(t *testing.T) {
	svc, payments, invoices, _ := newSettlementFixture(t)

	if _, err := svc.Settle(context.Background(), settleInput(9900)); err == nil {
		t.Fatal("金额与支付单不一致必须拒绝")
	}
	if payments.markCalls != 0 || invoices.markCalls != 0 {
		t.Fatal("金额不一致时支付单与账单都不得推进")
	}
}

func TestCallbackSettlementRejectsRefundedInvoice(t *testing.T) {
	svc, payments, invoices, _ := newSettlementFixture(t)
	invoices.inv.Status = InvoiceRefunded

	if _, err := svc.Settle(context.Background(), settleInput(10000)); err == nil {
		t.Fatal("已退款账单不得入账")
	}
	if payments.markCalls != 0 {
		t.Fatal("账单状态非法时不得推进支付单")
	}
}

func TestCallbackSettlementRejectsChannelMismatch(t *testing.T) {
	svc, payments, _, _ := newSettlementFixture(t)
	in := settleInput(10000)
	in.Channel = ChannelWechat

	if _, err := svc.Settle(context.Background(), in); err == nil {
		t.Fatal("通道不一致必须拒绝")
	}
	if payments.markCalls != 0 {
		t.Fatal("通道不一致时不得推进支付单")
	}
}

func TestNewCallbackSettlementServiceFailsClosed(t *testing.T) {
	if _, err := NewCallbackSettlementService(nil, nil, nil, nil, nil); err == nil {
		t.Fatal("nil 依赖必须构造失败")
	}
}

// ── 混付入账（余额预扣 + 网关差额）─────────────────────────────────────

// fakePrepaid 是 `BalancePrepaidReader` 的替身。
type fakePrepaid struct {
	cents int64
	err   error
	calls int
}

func (f *fakePrepaid) PrepaidByInvoice(context.Context, uint64) (int64, error) {
	f.calls++
	return f.cents, f.err
}

// TestSettlementRejectsMixWhenNoPrepaidReader 未注入反查时，混付金额被拒
// （纯网关的严格相等口径）。
func TestSettlementRejectsMixWhenNoPrepaidReader(t *testing.T) {
	svc, _, _, _ := newSettlementFixture(t)
	// 账单 10000，回调只 7000（网关差额）→ 没有预扣信息时必然拒绝。
	_, err := svc.Settle(context.Background(), settleInput(7000))
	if err == nil {
		t.Fatal("未注入反查时，差额回调必须被拒")
	}
	if biz := errs.As(err); biz == nil || biz.Code != errs.CodeBILPaymentAmountOutOfRange {
		t.Fatalf("错误码应为 %s，实际 %v", errs.CodeBILPaymentAmountOutOfRange, err)
	}
}

// TestSettlementAcceptsMixWithPrepaid **核心修复**：余额预扣 3000 + 网关回调 7000
// == 尚欠 10000 → 入账成功，且 paid_cents 落到全额。
//
// 修复前这条路径永远失败：回调金额（差额）不可能等于尚欠全额。
func TestSettlementAcceptsMixWithPrepaid(t *testing.T) {
	svc, payments, invoices, _ := newSettlementFixture(t)
	// 混付口径：支付单金额记**网关部分**（差额 7000），账单尚欠 10000，
	// 余额预扣 3000。`payment.go` 的 AmountCents 语义正是「本次支付金额」，
	// 非全额。
	payments.p.AmountCents = 7000
	prepaid := &fakePrepaid{cents: 3000}
	if err := svc.WithPrepaidReader(prepaid); err != nil {
		t.Fatalf("WithPrepaidReader: %v", err)
	}
	if _, err := svc.Settle(context.Background(), settleInput(7000)); err != nil {
		t.Fatalf("混付（预扣 3000 + 网关 7000）应入账成功，实际 %v", err)
	}
	if invoices.inv.Status != InvoicePaid {
		t.Fatalf("账单应为 paid，实际 %q", invoices.inv.Status)
	}
	if invoices.inv.PaidCents != 10000 {
		t.Fatalf("paid_cents 应含余额部分 = 10000，实际 %d", invoices.inv.PaidCents)
	}
	if prepaid.calls != 1 {
		t.Fatalf("应反查一次余额预扣，实际 %d", prepaid.calls)
	}
}

// TestSettlementRejectsWrongGatewayAmountWithPrepaid 预扣已知时，网关金额
// 仍必须精确等于差额。
func TestSettlementRejectsWrongGatewayAmountWithPrepaid(t *testing.T) {
	svc, payments, _, _ := newSettlementFixture(t)
	payments.p.AmountCents = 7000
	if err := svc.WithPrepaidReader(&fakePrepaid{cents: 3000}); err != nil {
		t.Fatalf("WithPrepaidReader: %v", err)
	}
	// 应传 7000，传 6000 必须拒。
	if _, err := svc.Settle(context.Background(), settleInput(6000)); err == nil {
		t.Fatal("网关金额与差额不符必须拒绝")
	}
}

// TestSettlementRejectsPrepaidExceedingOutstanding 预扣超过尚欠 = 账本损坏。
func TestSettlementRejectsPrepaidExceedingOutstanding(t *testing.T) {
	svc, _, _, _ := newSettlementFixture(t)
	if err := svc.WithPrepaidReader(&fakePrepaid{cents: 20000}); err != nil {
		t.Fatalf("WithPrepaidReader: %v", err)
	}
	if _, err := svc.Settle(context.Background(), settleInput(1)); err == nil {
		t.Fatal("预扣超过尚欠必须报错，不得算出负数")
	}
}

// TestSettlementRejectsNegativePrepaid 负预扣（异常数据）必须报错。
func TestSettlementRejectsNegativePrepaid(t *testing.T) {
	svc, _, _, _ := newSettlementFixture(t)
	if err := svc.WithPrepaidReader(&fakePrepaid{cents: -1}); err != nil {
		t.Fatalf("WithPrepaidReader: %v", err)
	}
	if _, err := svc.Settle(context.Background(), settleInput(10001)); err == nil {
		t.Fatal("负预扣必须报错")
	}
}

// TestSettlementPrepaidReadFailureAborts 反查失败必须中止，不得当成 0。
func TestSettlementPrepaidReadFailureAborts(t *testing.T) {
	svc, _, _, _ := newSettlementFixture(t)
	if err := svc.WithPrepaidReader(&fakePrepaid{err: errors.New("db down")}); err != nil {
		t.Fatalf("WithPrepaidReader: %v", err)
	}
	if _, err := svc.Settle(context.Background(), settleInput(7000)); err == nil {
		t.Fatal("反查失败必须中止入账")
	}
}

// TestWithPrepaidReaderRejectsDuplicate 重复注入必须拒绝（两套口径）。
func TestWithPrepaidReaderRejectsDuplicate(t *testing.T) {
	svc, _, _, _ := newSettlementFixture(t)
	if err := svc.WithPrepaidReader(&fakePrepaid{}); err != nil {
		t.Fatalf("首次注入应成功: %v", err)
	}
	if err := svc.WithPrepaidReader(&fakePrepaid{}); err == nil {
		t.Fatal("重复注入必须拒绝")
	}
}
