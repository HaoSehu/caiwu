package billing

// 客户端取消 / 支付查询用例单测（cancel.go / payment_query.go）。
//
// 用同包既有内存替身（memInvoices / memOrders / fakeAuditor / mpTx）：
// 另造一套会让「事务与幂等语义」出现两个版本。
//
// 覆盖的核心风险（每条对应一种真实事故形态）：
//   - 已收款账单被取消 → 留下悬空收款；
//   - 别人的账单被取消而不是 404 → 可枚举他人账单 / 越权；
//   - 存在 pending 网关单时取消 → 混付预扣的余额永久滞留；
//   - 取消账单却留下 pending 订单 → 「账单已取消、订单仍待支付」；
//   - 支付查询不校验账单归属 → 用别人的账单号读到他人支付单；
//   - 支付单不属于路径里的账单 → 跨账单串读。

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// cancelWriter 是可编程的账单取消写入替身。
type cancelWriter struct {
	affected   int64
	err        error
	calls      int
	gotID      uint64
	orderCalls int
}

func (w *cancelWriter) CancelUnpaidInvoice(_ context.Context, id uint64, _ time.Time) (int64, error) {
	w.calls++
	w.gotID = id
	if w.err != nil {
		return 0, w.err
	}
	return w.affected, nil
}

func (w *cancelWriter) CancelPendingOrderOfInvoice(_ context.Context, _ uint64, _ time.Time) (int64, error) {
	w.orderCalls++
	return 0, nil
}

// pendingLister 是可编程的待支付单计数替身。
type pendingLister struct {
	invoiceCount int64
	orderCount   int64
	err          error
	calls        int
}

func (l *pendingLister) CountPendingForInvoice(_ context.Context, _ uint64) (int64, error) {
	l.calls++
	return l.invoiceCount, l.err
}

func (l *pendingLister) CountPendingForOrder(_ context.Context, _ uint64) (int64, error) {
	l.calls++
	return l.orderCount, l.err
}

// freshInvoices 是 InvoiceFreshReader 的内存实现（行锁语义用「读内存」近似）。
type freshInvoices struct{ *memInvoices }

func (f *freshInvoices) GetForUpdate(ctx context.Context, id uint64) (*Invoice, error) {
	return f.Get(ctx, id)
}

// cancelOrderStore 是 OrderForUpdater 的替身。
type cancelOrderStore struct {
	*memOrders
	err error
}

func (s *cancelOrderStore) GetForUpdate(ctx context.Context, id uint64) (*Order, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.Get(ctx, id)
}

// orderCancelWriter 是可编程的订单取消写入替身。
type orderCancelWriter struct {
	affected   int64
	err        error
	calls      int
	invoiceCxl int
}

func (w *orderCancelWriter) CancelPendingOrder(_ context.Context, _ uint64, _ time.Time) (int64, error) {
	w.calls++
	if w.err != nil {
		return 0, w.err
	}
	return w.affected, nil
}

func (w *orderCancelWriter) CancelUnpaidInvoicesOfOrder(_ context.Context, _ uint64, _ time.Time) (int64, error) {
	w.invoiceCxl++
	return 0, nil
}

// ── 账单取消 ────────────────────────────────────────────────────────────

// newCancelService 构造一个「账单 1 属于用户 508」的取消服务。
func newCancelService(t *testing.T, inv *Invoice) (*InvoiceCancelService, *cancelWriter, *pendingLister, *fakeAuditor) {
	t.Helper()
	repo := newMemInvoices()
	if inv != nil {
		repo.items[inv.ID] = inv
	}
	w := &cancelWriter{affected: 1}
	p := &pendingLister{}
	a := &fakeAuditor{}
	svc, err := NewInvoiceCancelService(&freshInvoices{repo}, w, p, &mpTx{commit: true}, a)
	if err != nil {
		t.Fatalf("NewInvoiceCancelService: %v", err)
	}
	return svc, w, p, a
}

func cancelInvoiceFixture() *Invoice {
	return &Invoice{
		ID: 1, InvoiceNo: "IV-CANCEL", UserID: 508,
		Type: "new", Status: InvoiceUnpaid, Currency: "CNY",
		AmountCents: 10000, PayableCents: 10000,
		RequiresRefundState: RefundStateNone,
		CreatedAt:           time.Now(), UpdatedAt: time.Now(),
	}
}

func TestInvoiceCancelSuccess(t *testing.T) {
	svc, w, p, a := newCancelService(t, cancelInvoiceFixture())
	inv, err := svc.Cancel(context.Background(), 1, 508)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if inv.Status != InvoiceCancelled || inv.CancelledAt == nil {
		t.Fatalf("账单应已取消，实际 status=%q cancelled_at=%v", inv.Status, inv.CancelledAt)
	}
	if w.calls != 1 || w.gotID != 1 {
		t.Fatalf("必须调用一次 CancelUnpaidInvoice(1)，实际 calls=%d id=%d", w.calls, w.gotID)
	}
	if p.calls != 1 {
		t.Fatalf("取消前必须查 pending 支付单，实际 calls=%d", p.calls)
	}
	if a.calls != 1 {
		t.Fatalf("取消必须写审计，实际 calls=%d", a.calls)
	}
}

// TestInvoiceCancelForeignIsNotFound 越权与不存在返回同一个哨兵（handler 统一 404）。
func TestInvoiceCancelForeignIsNotFound(t *testing.T) {
	svc, w, _, a := newCancelService(t, cancelInvoiceFixture())
	_, err := svc.Cancel(context.Background(), 1, 999)
	if !errors.Is(err, ErrInvoiceNotFound) {
		t.Fatalf("他人账单应返回 ErrInvoiceNotFound，实际 %v", err)
	}
	if w.calls != 0 {
		t.Fatal("越权不得写入任何状态")
	}
	if a.calls != 0 {
		t.Fatal("越权不得写审计（那会泄露账单确实存在）")
	}
}

func TestInvoiceCancelPaidIsConflict(t *testing.T) {
	inv := cancelInvoiceFixture()
	inv.Status = InvoicePaid
	svc, w, _, _ := newCancelService(t, inv)
	_, err := svc.Cancel(context.Background(), 1, 508)
	if !isCode(err, errs.CodeBILInvoiceStatusInvalid) {
		t.Fatalf("已支付账单应 409 BIL_INVOICE_STATUS_INVALID，实际 %v", err)
	}
	if w.calls != 0 {
		t.Fatal("已支付账单不得被取消")
	}
}

// TestInvoiceCancelPaidCentsIsConflict 状态仍是 unpaid 但已有收款：必须拒绝。
func TestInvoiceCancelPaidCentsIsConflict(t *testing.T) {
	inv := cancelInvoiceFixture()
	inv.PaidCents = 100
	svc, w, _, _ := newCancelService(t, inv)
	_, err := svc.Cancel(context.Background(), 1, 508)
	if !isCode(err, errs.CodeBILInvoiceStatusInvalid) {
		t.Fatalf("有收款的账单应 409，实际 %v", err)
	}
	if w.calls != 0 {
		t.Fatal("有收款的账单不得被取消")
	}
}

// TestInvoiceCancelPendingPaymentIsConflict 有 pending 网关单时拒绝（避免预扣余额失去凭证）。
func TestInvoiceCancelPendingPaymentIsConflict(t *testing.T) {
	svc, w, p, _ := newCancelService(t, cancelInvoiceFixture())
	p.invoiceCount = 1
	_, err := svc.Cancel(context.Background(), 1, 508)
	if !isCode(err, errs.CodeBILInvoiceStatusInvalid) {
		t.Fatalf("有待支付单应 409，实际 %v", err)
	}
	if w.calls != 0 {
		t.Fatal("有 pending 支付单时不得取消账单")
	}
}

// TestInvoiceCancelIdempotent 已取消的账单重复取消返回成功（不 409）。
func TestInvoiceCancelIdempotent(t *testing.T) {
	inv := cancelInvoiceFixture()
	inv.Status = InvoiceCancelled
	svc, w, _, a := newCancelService(t, inv)
	got, err := svc.Cancel(context.Background(), 1, 508)
	if err != nil {
		t.Fatalf("重复取消应成功，实际 %v", err)
	}
	if got.Status != InvoiceCancelled {
		t.Fatalf("状态应为 cancelled，实际 %q", got.Status)
	}
	if w.calls != 0 {
		t.Fatal("已取消账单不应对数据库再写一次")
	}
	// 幂等路径不写审计：没有发生新的状态变更。
	if a.calls != 0 {
		t.Fatalf("幂等重试不应重复写审计，实际 %d", a.calls)
	}
}

// TestInvoiceCancelCASMissIsConflict 锁内重读仍是 unpaid 但 CAS 0 行 → 409。
func TestInvoiceCancelCASMissIsConflict(t *testing.T) {
	svc, w, _, _ := newCancelService(t, cancelInvoiceFixture())
	w.affected = 0
	_, err := svc.Cancel(context.Background(), 1, 508)
	if !isCode(err, errs.CodeFINConcurrentModified) {
		t.Fatalf("CAS 未命中应 409 FIN_CONCURRENT_MODIFIED，实际 %v", err)
	}
}

// TestInvoiceCancelAuditFailureSurfaces 已取消但审计失败必须上抛（不得静默成功）。
func TestInvoiceCancelAuditFailureSurfaces(t *testing.T) {
	svc, _, _, a := newCancelService(t, cancelInvoiceFixture())
	a.err = errors.New("audit down")
	_, err := svc.Cancel(context.Background(), 1, 508)
	if err == nil {
		t.Fatal("审计失败必须上抛")
	}
}

func TestNewInvoiceCancelServiceRejectsNil(t *testing.T) {
	repo := newMemInvoices()
	fresh := &freshInvoices{repo}
	w := &cancelWriter{}
	p := &pendingLister{}
	tx := &mpTx{commit: true}
	a := &fakeAuditor{}
	cases := map[string]func() error{
		"fresh":   func() error { _, e := NewInvoiceCancelService(nil, w, p, tx, a); return e },
		"writer":  func() error { _, e := NewInvoiceCancelService(fresh, nil, p, tx, a); return e },
		"pending": func() error { _, e := NewInvoiceCancelService(fresh, w, nil, tx, a); return e },
		"tx":      func() error { _, e := NewInvoiceCancelService(fresh, w, p, nil, a); return e },
		"auditor": func() error { _, e := NewInvoiceCancelService(fresh, w, p, tx, nil); return e },
	}
	for name, fn := range cases {
		if err := fn(); err == nil {
			t.Fatalf("%s 为 nil 时必须拒绝构造", name)
		}
	}
}

// TestInvoiceCancelNilSnapshotIsNotFound 行锁读返回 (nil, nil) 时不得 panic。
//
// 接口契约允许 nil 快照（实现缺陷或记录消失）；直接解引用会把一个
// 实现缺陷渲染成 500，且日志里只剩 panic 栈、看不出是「账单不存在」。
func TestInvoiceCancelNilSnapshotIsNotFound(t *testing.T) {
	w := &cancelWriter{affected: 1}
	p := &pendingLister{}
	a := &fakeAuditor{}
	svc, err := NewInvoiceCancelService(nilFresh{}, w, p, &mpTx{commit: true}, a)
	if err != nil {
		t.Fatalf("NewInvoiceCancelService: %v", err)
	}
	_, cerr := svc.Cancel(context.Background(), 1, 508)
	if !errors.Is(cerr, ErrInvoiceNotFound) {
		t.Fatalf("nil 快照应映射为 ErrInvoiceNotFound，实际 %v", cerr)
	}
	if w.calls != 0 {
		t.Fatal("nil 快照不得进入写入路径")
	}
}

// nilFresh 是返回 (nil, nil) 的 InvoiceFreshReader。
type nilFresh struct{}

func (nilFresh) GetForUpdate(context.Context, uint64) (*Invoice, error) { return nil, nil }

// ── 订单取消 ────────────────────────────────────────────────────────────
func newOrderCancelService(t *testing.T, o *Order) (*OrderCancelService, *orderCancelWriter, *pendingLister, *fakeAuditor) {
	t.Helper()
	repo := newMemOrders()
	if o != nil {
		repo.items[o.ID] = o
	}
	w := &orderCancelWriter{affected: 1}
	p := &pendingLister{}
	a := &fakeAuditor{}
	svc, err := NewOrderCancelService(&cancelOrderStore{memOrders: repo}, w, p, &mpTx{commit: true}, a)
	if err != nil {
		t.Fatalf("NewOrderCancelService: %v", err)
	}
	return svc, w, p, a
}

func pendingOrderFixture() *Order {
	return &Order{
		ID: 7, OrderNo: "OD-CANCEL", UserID: 508,
		Type: "new", Status: OrderPending, Currency: "CNY",
		AmountCents: 10000, CreatedAt: time.Now(),
	}
}

func TestOrderCancelSuccess(t *testing.T) {
	svc, w, p, a := newOrderCancelService(t, pendingOrderFixture())
	o, err := svc.Cancel(context.Background(), 7, 508)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if o.Status != OrderCancelled || o.CancelledAt == nil {
		t.Fatalf("订单应已取消，实际 status=%q cancelled_at=%v", o.Status, o.CancelledAt)
	}
	if w.calls != 1 || w.invoiceCxl != 1 {
		t.Fatalf("必须取消订单并级联账单，实际 order=%d invoice=%d", w.calls, w.invoiceCxl)
	}
	if p.calls != 1 {
		t.Fatalf("取消前必须查 pending 支付单，实际 %d", p.calls)
	}
	if a.calls != 1 {
		t.Fatalf("取消必须写审计，实际 %d", a.calls)
	}
}

func TestOrderCancelForeignIsNotFound(t *testing.T) {
	svc, w, _, _ := newOrderCancelService(t, pendingOrderFixture())
	_, err := svc.Cancel(context.Background(), 7, 999)
	if !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("他人订单应返回 ErrOrderNotFound，实际 %v", err)
	}
	if w.calls != 0 {
		t.Fatal("越权不得写入")
	}
}

func TestOrderCancelPaidIsConflict(t *testing.T) {
	o := pendingOrderFixture()
	o.Status = OrderPaid
	svc, w, _, _ := newOrderCancelService(t, o)
	_, err := svc.Cancel(context.Background(), 7, 508)
	if !isCode(err, errs.CodeBILOrderStatusInvalid) {
		t.Fatalf("已支付订单应 409，实际 %v", err)
	}
	if w.calls != 0 {
		t.Fatal("已支付订单不得被取消")
	}
}

// TestOrderCancelPendingPaymentIsConflict 订单下任一账单有 pending 支付单 → 拒绝。
func TestOrderCancelPendingPaymentIsConflict(t *testing.T) {
	svc, w, p, _ := newOrderCancelService(t, pendingOrderFixture())
	p.orderCount = 2
	_, err := svc.Cancel(context.Background(), 7, 508)
	if !isCode(err, errs.CodeBILOrderStatusInvalid) {
		t.Fatalf("有待支付单应 409，实际 %v", err)
	}
	if w.calls != 0 {
		t.Fatal("有 pending 支付单时不得取消订单")
	}
}

func TestOrderCancelIdempotent(t *testing.T) {
	o := pendingOrderFixture()
	o.Status = OrderCancelled
	svc, w, _, _ := newOrderCancelService(t, o)
	got, err := svc.Cancel(context.Background(), 7, 508)
	if err != nil {
		t.Fatalf("重复取消应成功，实际 %v", err)
	}
	if got.Status != OrderCancelled {
		t.Fatalf("状态应为 cancelled，实际 %q", got.Status)
	}
	if w.calls != 0 {
		t.Fatal("已取消订单不应对数据库再写一次")
	}
}

func TestOrderCancelCASMissIsConflict(t *testing.T) {
	svc, w, _, _ := newOrderCancelService(t, pendingOrderFixture())
	w.affected = 0
	_, err := svc.Cancel(context.Background(), 7, 508)
	if !isCode(err, errs.CodeFINConcurrentModified) {
		t.Fatalf("CAS 未命中应 409，实际 %v", err)
	}
}

func TestNewOrderCancelServiceRejectsNil(t *testing.T) {
	repo := newMemOrders()
	store := &cancelOrderStore{memOrders: repo}
	w := &orderCancelWriter{}
	p := &pendingLister{}
	tx := &mpTx{commit: true}
	a := &fakeAuditor{}
	cases := map[string]func() error{
		"orders":  func() error { _, e := NewOrderCancelService(nil, w, p, tx, a); return e },
		"writer":  func() error { _, e := NewOrderCancelService(store, nil, p, tx, a); return e },
		"pending": func() error { _, e := NewOrderCancelService(store, w, nil, tx, a); return e },
		"tx":      func() error { _, e := NewOrderCancelService(store, w, p, nil, a); return e },
		"auditor": func() error { _, e := NewOrderCancelService(store, w, p, tx, nil); return e },
	}
	for name, fn := range cases {
		if err := fn(); err == nil {
			t.Fatalf("%s 为 nil 时必须拒绝构造", name)
		}
	}
}

// TestOrderCancelNilSnapshotIsNotFound 订单侧的 (nil, nil) 同样不得 panic。
func TestOrderCancelNilSnapshotIsNotFound(t *testing.T) {
	w := &orderCancelWriter{affected: 1}
	p := &pendingLister{}
	a := &fakeAuditor{}
	svc, err := NewOrderCancelService(nilOrderStore{}, w, p, &mpTx{commit: true}, a)
	if err != nil {
		t.Fatalf("NewOrderCancelService: %v", err)
	}
	_, cerr := svc.Cancel(context.Background(), 7, 508)
	if !errors.Is(cerr, ErrOrderNotFound) {
		t.Fatalf("nil 快照应映射为 ErrOrderNotFound，实际 %v", cerr)
	}
	if w.calls != 0 || w.invoiceCxl != 0 {
		t.Fatal("nil 快照不得进入写入路径")
	}
}

// nilOrderStore 是返回 (nil, nil) 的 OrderForUpdater。
type nilOrderStore struct{}

func (nilOrderStore) GetForUpdate(context.Context, uint64) (*Order, error) { return nil, nil }

// ── 支付查询 ────────────────────────────────────────────────────────────

// payQueryReader 是 InvoicePaymentReader 的替身。
type payQueryReader struct {
	invoices   map[uint64]*Invoice
	payments   map[uint64]*Payment
	invoiceErr error
	paymentErr error
}

func (r *payQueryReader) GetInvoiceForRead(_ context.Context, id uint64) (*Invoice, error) {
	if r.invoiceErr != nil {
		return nil, r.invoiceErr
	}
	inv, ok := r.invoices[id]
	if !ok {
		return nil, ErrInvoiceNotFound
	}
	return inv, nil
}

func (r *payQueryReader) GetPaymentForRead(_ context.Context, id uint64) (*Payment, error) {
	if r.paymentErr != nil {
		return nil, r.paymentErr
	}
	p, ok := r.payments[id]
	if !ok {
		return nil, ErrPaymentNotFound
	}
	return p, nil
}

func newPayQueryService() (*InvoicePaymentQueryService, *payQueryReader) {
	r := &payQueryReader{
		invoices: map[uint64]*Invoice{1: cancelInvoiceFixture()},
		payments: map[uint64]*Payment{
			11: {ID: 11, PaymentNo: "PY-11", InvoiceID: 1, UserID: 508, Channel: ChannelAlipay,
				Status: PaymentPending, AmountCents: 10000, Currency: "CNY", CreatedAt: time.Now()},
			12: {ID: 12, PaymentNo: "PY-12", InvoiceID: 99, UserID: 508, Channel: ChannelAlipay,
				Status: PaymentPending, AmountCents: 10000, Currency: "CNY", CreatedAt: time.Now()},
		},
	}
	svc, err := NewInvoicePaymentQueryService(r)
	if err != nil {
		panic(err)
	}
	return svc, r
}

func TestPaymentQuerySuccess(t *testing.T) {
	svc, _ := newPayQueryService()
	p, err := svc.Get(context.Background(), 1, 11, 508)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if p.PaymentNo != "PY-11" {
		t.Fatalf("应返回 payment_no，实际 %q", p.PaymentNo)
	}
}

// TestPaymentQueryForeignInvoiceIsNotFound 别人的账单 → 与不存在同一个哨兵。
func TestPaymentQueryForeignInvoiceIsNotFound(t *testing.T) {
	svc, _ := newPayQueryService()
	_, err := svc.Get(context.Background(), 1, 11, 999)
	if !errors.Is(err, ErrPaymentNotFound) {
		t.Fatalf("他人账单应返回 ErrPaymentNotFound，实际 %v", err)
	}
}

// TestPaymentQueryCrossInvoiceIsNotFound 支付单存在但挂在别的账单上 → 同一哨兵。
func TestPaymentQueryCrossInvoiceIsNotFound(t *testing.T) {
	svc, _ := newPayQueryService()
	_, err := svc.Get(context.Background(), 1, 12, 508)
	if !errors.Is(err, ErrPaymentNotFound) {
		t.Fatalf("跨账单读取应返回 ErrPaymentNotFound，实际 %v", err)
	}
}

func TestPaymentQueryMissingInvoiceIsNotFound(t *testing.T) {
	svc, _ := newPayQueryService()
	_, err := svc.Get(context.Background(), 404, 11, 508)
	if !errors.Is(err, ErrPaymentNotFound) {
		t.Fatalf("账单不存在应返回 ErrPaymentNotFound，实际 %v", err)
	}
}

func TestPaymentQueryRejectsZeroIDs(t *testing.T) {
	svc, _ := newPayQueryService()
	if _, err := svc.Get(context.Background(), 0, 11, 508); err == nil {
		t.Fatal("账单 ID 为 0 必须拒绝")
	}
	if _, err := svc.Get(context.Background(), 1, 0, 508); err == nil {
		t.Fatal("支付 ID 为 0 必须拒绝")
	}
	if _, err := svc.Get(context.Background(), 1, 11, 0); err == nil {
		t.Fatal("用户 ID 为 0 必须拒绝")
	}
}

func TestNewInvoicePaymentQueryServiceRejectsNil(t *testing.T) {
	if _, err := NewInvoicePaymentQueryService(nil); err == nil {
		t.Fatal("nil 仓储必须拒绝")
	}
}

// isCode 报告 err 是否携带指定业务码。
func isCode(err error, code errs.Code) bool {
	var e *errs.Error
	if errors.As(err, &e) {
		return e.Code == code
	}
	return false
}
