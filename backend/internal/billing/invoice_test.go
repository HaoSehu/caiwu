package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

// memInvoices 是 InvoiceRepository 的内存实现。
type memInvoices struct {
	items   map[uint64]*Invoice
	getErr  error
	listErr error
}

func newMemInvoices(items ...*Invoice) *memInvoices {
	m := &memInvoices{items: map[uint64]*Invoice{}}
	for _, i := range items {
		c := *i
		m.items[i.ID] = &c
	}
	return m
}

func (m *memInvoices) Get(_ context.Context, id uint64) (*Invoice, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	i, ok := m.items[id]
	if !ok {
		return nil, ErrInvoiceNotFound
	}
	c := *i
	return &c, nil
}

// GetForUpdate 让 `memInvoices` 同时满足 `InvoiceLockedReader`。
//
// 内存实现「读」本身就是行锁语义的近似：CAS 由 `MarkPaid` 的替身负责。
// **真实的并发保证必须在 SQL 层**（`SELECT ... FOR UPDATE`），见
// `cmd/adapter/billing.go` 的 `BillingInvoiceRepo.GetForUpdate`。
//
// 返回 `ErrInvoiceNotFound` 而非 `(nil, nil)`：支付路径会直接解引用返回值，
// 返回 nil 会把「账单不存在」变成 panic（500），掩盖真实的 404。
func (m *memInvoices) GetForUpdate(ctx context.Context, id uint64) (*Invoice, error) {
	return m.Get(ctx, id)
}

func (m *memInvoices) ListByUser(_ context.Context, userID uint64, _ string, _ bool, limit, offset int32) ([]Invoice, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	var all []Invoice
	for id := uint64(1); id <= 100; id++ {
		if i, ok := m.items[id]; ok && i.UserID == userID {
			all = append(all, *i)
		}
	}
	start := int(offset)
	if start >= len(all) {
		return []Invoice{}, nil
	}
	end := start + int(limit)
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], nil
}

func (m *memInvoices) CountByUser(_ context.Context, userID uint64) (int64, error) {
	var n int64
	for _, i := range m.items {
		if i.UserID == userID {
			n++
		}
	}
	return n, nil
}

func (m *memInvoices) ListByOrder(_ context.Context, orderID uint64) ([]Invoice, error) {
	var out []Invoice
	for id := uint64(1); id <= 100; id++ {
		if i, ok := m.items[id]; ok && i.OrderID != nil && *i.OrderID == orderID {
			out = append(out, *i)
		}
	}
	if out == nil {
		out = []Invoice{}
	}
	return out, nil
}

func (m *memInvoices) ListRequiringRefund(_ context.Context, limit int32) ([]Invoice, error) {
	var out []Invoice
	for _, i := range m.items {
		if i.RequiresRefundState == RefundStateFlagged {
			out = append(out, *i)
			if len(out) >= int(limit) {
				break
			}
		}
	}
	return out, nil
}

// testUserID 是测试固定用户。
const testUserID uint64 = 508

func testInvoice(id uint64) *Invoice {
	return &Invoice{
		ID: id, InvoiceNo: "INV" + string(rune('0'+id)), UserID: testUserID,
		Type: "new", Status: InvoicePaid, Currency: "CNY",
		AmountCents: 10000, PayableCents: 10000,
		RequiresRefundState: RefundStateNone,
		CreatedAt:           time.Now(),
	}
}

func newInvoiceSvc(t *testing.T, items ...*Invoice) *InvoiceService {
	t.Helper()
	s, err := NewInvoiceService(newMemInvoices(items...))
	if err != nil {
		t.Fatalf("NewInvoiceService: %v", err)
	}
	return s
}

// TestGetInvoice 按 ID 查账单。
func TestGetInvoice(t *testing.T) {
	s := newInvoiceSvc(t, testInvoice(1))
	i, err := s.Get(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if i.PayableCents != 10000 {
		t.Errorf("应付 = %d", i.PayableCents)
	}
}

// TestGetInvoiceNotFound 不存在返回哨兵。
func TestGetInvoiceNotFound(t *testing.T) {
	s := newInvoiceSvc(t)
	_, err := s.Get(context.Background(), 999)
	if !errors.Is(err, ErrInvoiceNotFound) {
		t.Fatalf("应为 ErrInvoiceNotFound，实际 %v", err)
	}
}

// TestListInvoicesPaging 分页。
func TestListInvoicesPaging(t *testing.T) {
	var items []*Invoice
	for i := uint64(1); i <= 3; i++ {
		items = append(items, testInvoice(i))
	}
	s := newInvoiceSvc(t, items...)

	page, err := s.ListByUser(context.Background(), 508, "", true, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Data) != 2 || page.Meta.Total != 3 {
		t.Fatalf("列表 %d 条 / 总数 %d", len(page.Data), page.Meta.Total)
	}
}

// TestListInvoicesByOrder 一个订单可有多张账单。
func TestListInvoicesByOrder(t *testing.T) {
	orderID := uint64(42)
	i1 := testInvoice(1)
	i1.OrderID = &orderID
	i2 := testInvoice(2)
	i2.OrderID = &orderID
	s := newInvoiceSvc(t, i1, i2)

	list, err := s.ListByOrder(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("应有 2 张账单，实际 %d", len(list))
	}
}

// TestListInvoicesByOrderRejectsZeroID 订单 ID 为 0 必须拒绝。
func TestListInvoicesByOrderRejectsZeroID(t *testing.T) {
	s := newInvoiceSvc(t)
	if _, err := s.ListByOrder(context.Background(), 0); err == nil {
		t.Fatal("订单 ID 为 0 应报错")
	}
}

// TestListRequiringRefundFiltersByState **关键**：必须按 state 筛，不按 flag。
//
// flag 是「曾被打标」的审计痕迹（置 1 不复位）——按 flag 筛会把已处理的也列出来。
func TestListRequiringRefundFiltersByState(t *testing.T) {
	flagged := testInvoice(1)
	flagged.RequiresRefund = true
	flagged.RequiresRefundState = RefundStateFlagged

	// 已清除：flag 仍为 true（审计痕迹），但 state 不是 flagged
	cleared := testInvoice(2)
	cleared.RequiresRefund = true
	cleared.RequiresRefundState = RefundStateCleared

	s := newInvoiceSvc(t, flagged, cleared)

	list, err := s.ListRequiringRefund(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("应只返回 1 条待处理，实际 %d（说明按 flag 筛了）", len(list))
	}
	if list[0].ID != 1 {
		t.Errorf("应返回 ID=1，实际 %d", list[0].ID)
	}
}

// TestListRequiringRefundEmptyReturnsEmptySlice 空结果返回空切片。
func TestListRequiringRefundEmptyReturnsEmptySlice(t *testing.T) {
	s := newInvoiceSvc(t)
	list, err := s.ListRequiringRefund(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if list == nil {
		t.Fatal("应返回空切片而非 nil")
	}
}

// TestPartiallyPaidIsDerived 部分支付是派生状态，不落库。
func TestPartiallyPaidIsDerived(t *testing.T) {
	cases := []struct {
		paid, payable int64
		want          bool
	}{
		{0, 10000, false},
		{5000, 10000, true},
		{10000, 10000, false},
		{12000, 10000, false}, // 超额不算「部分支付」
	}
	for _, c := range cases {
		i := &Invoice{PaidCents: c.paid, PayableCents: c.payable}
		if got := i.PartiallyPaid(); got != c.want {
			t.Errorf("paid=%d payable=%d → %v，期望 %v", c.paid, c.payable, got, c.want)
		}
	}
}

// TestOutstandingCents 尚欠金额。
func TestOutstandingCents(t *testing.T) {
	i := &Invoice{AmountCents: 10000, PayableCents: 10000, PaidCents: 3000}
	got, err := i.OutstandingCents()
	if err != nil {
		t.Fatal(err)
	}
	if got != 7000 {
		t.Errorf("尚欠 = %d，期望 7000", got)
	}

	// 已付清
	i.PaidCents = 10000
	got, err = i.OutstandingCents()
	if err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Errorf("已付清应返回 0，实际 %d", got)
	}
}

// TestOutstandingCentsDetectsBrokenIdentity **金额恒等式破损必须报错**。
//
// payable = amount - discount - member_discount。若不等，说明数据有问题，
// 不能静默算出一个「尚欠金额」。
func TestOutstandingCentsDetectsBrokenIdentity(t *testing.T) {
	i := &Invoice{
		AmountCents: 10000, DiscountCents: 1000, MemberDiscountCents: 500,
		PayableCents: 9000, // 正确应为 8500
		PaidCents:    0,
	}
	if _, err := i.OutstandingCents(); err == nil {
		t.Fatal("金额恒等式不成立时必须报错")
	}
}

// TestRequiresRefundStateBlocksRenewal 只有 flagged 阻断续费。
func TestRequiresRefundStateBlocksRenewal(t *testing.T) {
	cases := map[RequiresRefundState]bool{
		RefundStateNone:       false,
		RefundStateFlagged:    true,
		RefundStateInProgress: false, // 人已在处理，不应重复阻断
		RefundStateResolved:   false,
		RefundStateOffset:     false,
		RefundStateCleared:    false,
	}
	for st, want := range cases {
		if got := st.BlocksRenewal(); got != want {
			t.Errorf("%q.BlocksRenewal() = %v，期望 %v", st, got, want)
		}
	}
}

// TestInvoiceStatusValid 状态校验（partially_paid 不是合法落库状态）。
func TestInvoiceStatusValid(t *testing.T) {
	for _, s := range []InvoiceStatus{InvoiceUnpaid, InvoicePaid, InvoiceCancelled, InvoiceRefunded} {
		if !s.Valid() {
			t.Errorf("%q 应合法", s)
		}
	}
	// 派生状态不允许作为落库状态
	for _, s := range []InvoiceStatus{"partially_paid", "", "PAID"} {
		if s.Valid() {
			t.Errorf("%q 不应合法（partially_paid 是派生状态）", s)
		}
	}
}

// TestNewInvoiceServiceRejectsNil nil 仓储必须报错。
func TestNewInvoiceServiceRejectsNil(t *testing.T) {
	if _, err := NewInvoiceService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}
