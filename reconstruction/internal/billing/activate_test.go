package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeProvisioner 是可编程的跨域开通实现。
type fakeProvisioner struct {
	serviceID uint64
	err       error
	calls     int
}

func (p *fakeProvisioner) Provision(_ context.Context, _, _, _ uint64) (uint64, error) {
	p.calls++
	return p.serviceID, p.err
}

func paidInvoice() *Invoice {
	pid := uint64(42)
	return &Invoice{
		ID: 1, InvoiceNo: "INV-PAID", UserID: testUserID,
		ProductID: &pid, Type: "new", Status: InvoicePaid,
		Currency: CurrencyCNY, AmountCents: 10000, PayableCents: 10000,
		PaidCents: 10000, RequiresRefundState: RefundStateNone,
	}
}

func newActivateSvc(t *testing.T, prov Provisioner) (*ActivateService, *memFulfillment) {
	t.Helper()
	return newActivateSvcWith(t, prov, paidInvoice())
}

// newActivateSvcWith 用指定账单构造（用于测不同的初始状态）。
func newActivateSvcWith(t *testing.T, prov Provisioner, inv *Invoice) (*ActivateService, *memFulfillment) {
	t.Helper()
	repo := newMemFulfillment(inv)
	f, err := NewFulfillmentService(repo)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewActivateService(prov, f, newMemOrders(), &memFresh{repo: repo}, &simpleTx{})
	if err != nil {
		t.Fatal(err)
	}
	return s, repo
}

// memFresh 从 fulfillment 仓储读「当前」账单状态。
type memFresh struct{ repo *memFulfillment }

func (m *memFresh) GetForUpdate(_ context.Context, id uint64) (*Invoice, error) {
	inv, ok := m.repo.items[id]
	if !ok {
		return nil, ErrInvoiceNotFound
	}
	c := *inv
	return &c, nil
}

// TestActivateSuccess 开通成功：清除 pending，返回 serviceID。
func TestActivateSuccess(t *testing.T) {
	prov := &fakeProvisioner{serviceID: 9001}
	s, repo := newActivateSvc(t, prov)

	res, err := s.Activate(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.ServiceID != 9001 {
		t.Errorf("serviceID = %d，期望 9001", res.ServiceID)
	}
	if res.FlaggedForRefund {
		t.Error("成功时不应打退款标")
	}
	if prov.calls != 1 {
		t.Errorf("应调用开通 1 次，实际 %d", prov.calls)
	}
	// pending 应被清除
	if inv, ok := repo.items[1]; ok && inv.FulfillmentPending {
		t.Error("成功后 fulfillment_pending 应为 false")
	}
}

// TestActivateFailureFlagsForRefund **开通失败必须打标**，且 pending 保持。
//
// 这是 BILLING-LIFECYCLE §2.1 的核心：不自动退款，转人工决定。
func TestActivateFailureFlagsForRefund(t *testing.T) {
	prov := &fakeProvisioner{err: errors.New("上游库存不足")}
	s, repo := newActivateSvc(t, prov)

	res, err := s.Activate(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !res.FlaggedForRefund {
		t.Fatal("开通失败应打退款标")
	}
	if !strings.Contains(res.Reason, "库存不足") {
		t.Errorf("原因应保留上游错误，实际 %q", res.Reason)
	}

	inv, ok := repo.items[1]
	if !ok {
		t.Fatal("账单应存在")
	}
	if inv.RequiresRefundState != RefundStateFlagged {
		t.Errorf("state = %q，期望 flagged", inv.RequiresRefundState)
	}
	// **pending 必须保持**：它表示「已付款但未完成」，正是需要跟进的状态
	if !inv.FulfillmentPending {
		t.Error("失败时 fulfillment_pending 应保持 true（需人工跟进）")
	}
}

// TestActivateRejectsUnpaid **未支付的账单不得履约**——否则等于白送。
func TestActivateRejectsUnpaid(t *testing.T) {
	prov := &fakeProvisioner{serviceID: 1}
	unpaid := paidInvoice()
	unpaid.Status = InvoiceUnpaid
	s, _ := newActivateSvcWith(t, prov, unpaid)

	if _, err := s.Activate(context.Background(), 1); err == nil {
		t.Fatal("未支付账单不应履约")
	}
	if prov.calls != 0 {
		t.Error("被拒时不应调用开通")
	}
}

// TestActivateRejectsNoProduct 无商品的账单不得履约。
func TestActivateRejectsNoProduct(t *testing.T) {
	prov := &fakeProvisioner{serviceID: 1}
	noProd := paidInvoice()
	noProd.ProductID = nil
	s, _ := newActivateSvcWith(t, prov, noProd)

	if _, err := s.Activate(context.Background(), 1); err == nil {
		t.Fatal("无商品不应履约")
	}
}

// TestActivateRejectsOtherStatuses 其它状态一律拒绝。
func TestActivateRejectsOtherStatuses(t *testing.T) {
	for _, st := range []InvoiceStatus{InvoiceCancelled, InvoiceRefunded} {
		prov := &fakeProvisioner{serviceID: 1}
		inv := paidInvoice()
		inv.Status = st
		s, _ := newActivateSvcWith(t, prov, inv)
		if _, err := s.Activate(context.Background(), 1); err == nil {
			t.Errorf("状态 %q 不应履约", st)
		}
	}
}

// TestActivateBothFailuresReported 开通失败且打标也失败时，两个错误都要暴露。
func TestActivateBothFailuresReported(t *testing.T) {
	prov := &fakeProvisioner{err: errors.New("开通挂了")}
	repo := &failingFlagRepo{memFulfillment: newMemFulfillment(paidInvoice())}
	f, err := NewFulfillmentService(repo)
	if err != nil {
		t.Fatal(err)
	}
	s, aerr0 := NewActivateService(prov, f, newMemOrders(), &memFresh{repo: repo.memFulfillment}, &simpleTx{})
	if aerr0 != nil {
		t.Fatal(aerr0)
	}

	_, aerr := s.Activate(context.Background(), 1)
	if aerr == nil {
		t.Fatal("开通失败 + 打标失败应返回错误")
	}
	// 两个原因都要能追溯
	if !strings.Contains(aerr.Error(), "开通") {
		t.Errorf("错误应包含开通失败原因: %v", aerr)
	}
	if !strings.Contains(aerr.Error(), "打标") {
		t.Errorf("错误应包含打标失败原因: %v", aerr)
	}
}

// failingFlagRepo 让 FlagForRefund 恒失败。
type failingFlagRepo struct{ *memFulfillment }

func (f *failingFlagRepo) FlagRequiresRefund(context.Context, uint64, string) error {
	return errors.New("打标写入失败")
}

// TestNewActivateServiceRejectsNil 依赖不得为 nil。
func TestNewActivateServiceRejectsNil(t *testing.T) {
	repo := newMemFulfillment()
	f, ferr := NewFulfillmentService(repo)
	if ferr != nil {
		t.Fatal(ferr)
	}
	prov := &fakeProvisioner{}
	orders := newMemOrders()

	fresh := &memFresh{repo: newMemFulfillment()}
	tx := &simpleTx{}
	if _, err := NewActivateService(nil, f, orders, fresh, tx); err == nil {
		t.Error("nil provisioner 应报错")
	}
	if _, err := NewActivateService(prov, nil, orders, fresh, tx); err == nil {
		t.Error("nil fulfillment 应报错")
	}
	if _, err := NewActivateService(prov, f, nil, fresh, tx); err == nil {
		t.Error("nil orders 应报错")
	}
	if _, err := NewActivateService(prov, f, orders, nil, tx); err == nil {
		t.Error("nil fresh 应报错（否则可能给已退款账单开通）")
	}
	if _, err := NewActivateService(prov, f, orders, fresh, nil); err == nil {
		t.Error("nil tx 应报错")
	}
}

// TestActivateRejectsRefundedInvoiceFreshlyRead **HIGH 回归**（审查第 2 轮）。
//
// 反例：调用方 1 分钟前读到 status=paid，之后运营退款把账单改成 refunded。
// 若 `Activate` 信调用方的快照，就会给**已退款**的账单开通服务
// ——用户拿回了钱，还白得一个服务。
//
// 修复：`Activate` 只收 invoiceID，内部 `GetForUpdate` 重读当前状态。
func TestActivateRejectsRefundedInvoiceFreshlyRead(t *testing.T) {
	prov := &fakeProvisioner{serviceID: 1}
	refunded := paidInvoice()
	refunded.Status = InvoiceRefunded
	s, _ := newActivateSvcWith(t, prov, refunded)

	if _, err := s.Activate(context.Background(), 1); err == nil {
		t.Fatal("已退款账单不得履约（否则用户拿回钱还白得服务）")
	}
	if prov.calls != 0 {
		t.Error("被拒时不应调用开通")
	}
}

// TestActivateRejectsFlaggedInvoice 已打标待退款的账单不应履约。
func TestActivateRejectsFlaggedInvoice(t *testing.T) {
	prov := &fakeProvisioner{serviceID: 1}
	flagged := paidInvoice()
	flagged.RequiresRefundState = RefundStateFlagged
	s, _ := newActivateSvcWith(t, prov, flagged)

	if _, err := s.Activate(context.Background(), 1); err == nil {
		t.Fatal("退款处理中的账单不应履约")
	}
}

// TestActivateRejectsInProgress 退款处理中的账单不得履约。
//
// `flagged`/`in_progress` 都意味着「运营正在处理这张账单」，
// 此时自动开通会与退款流程冲突（可能刚退完又开通）。
func TestActivateRejectsInProgress(t *testing.T) {
	prov := &fakeProvisioner{serviceID: 9001}
	inv := paidInvoice()
	inv.RequiresRefundState = RefundStateInProgress
	s, _ := newActivateSvcWith(t, prov, inv)

	if _, err := s.Activate(context.Background(), 1); err == nil {
		t.Fatal("退款处理中的账单不应履约")
	}
	if prov.calls != 0 {
		t.Error("被拒时不应调用开通")
	}
}

// TestActivateClearsHistoricalClearedState 历史已清除的标记不影响履约。
//
// 场景：账单曾被打标 → 运营核实后清除（state=cleared，flag 仍为 1）→ 现在履约。
// 这是正常路径，不应因 flag=1 而被拒。
func TestActivateClearsHistoricalClearedState(t *testing.T) {
	prov := &fakeProvisioner{serviceID: 9001}
	inv := paidInvoice()
	inv.RequiresRefund = true                    // 审计痕迹：曾被打标
	inv.RequiresRefundState = RefundStateCleared // 但已清除
	s, repo := newActivateSvcWith(t, prov, inv)

	if _, err := s.Activate(context.Background(), 1); err != nil {
		t.Fatalf("已清除的标记不应阻止履约: %v", err)
	}
	got := repo.items[1]
	if !got.RequiresRefund {
		t.Error("flag 是审计痕迹，履约不应抹掉它")
	}
	if got.RequiresRefundState != RefundStateCleared {
		t.Errorf("state 应保持 cleared，实际 %q", got.RequiresRefundState)
	}
}
