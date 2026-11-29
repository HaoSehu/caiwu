package billing

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// payMemRepo 是 PaymentRepository 的内存实现。
type payMemRepo struct {
	mu        sync.Mutex
	items     map[uint64]*Payment
	nextID    uint64
	inserts   int
	insertErr error
	listErr   error
	getErr    error
}

func newPayMemRepo(items ...*Payment) *payMemRepo {
	m := &payMemRepo{items: map[uint64]*Payment{}}
	for _, p := range items {
		c := *p
		m.items[p.ID] = &c
		if p.ID > m.nextID {
			m.nextID = p.ID
		}
	}
	return m
}

func (m *payMemRepo) Insert(_ context.Context, p *Payment) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.insertErr != nil {
		return 0, m.insertErr
	}
	m.nextID++
	c := *p
	c.ID = m.nextID
	m.items[c.ID] = &c
	m.inserts++
	return c.ID, nil
}

func (m *payMemRepo) GetByID(_ context.Context, id uint64) (*Payment, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	p, ok := m.items[id]
	if !ok {
		return nil, nil
	}
	c := *p
	return &c, nil
}

func (m *payMemRepo) ListByInvoice(_ context.Context, invoiceID uint64) ([]Payment, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Payment
	for id := uint64(1); id <= m.nextID; id++ {
		if p, ok := m.items[id]; ok && p.InvoiceID == invoiceID {
			out = append(out, *p)
		}
	}
	if out == nil {
		return []Payment{}, nil
	}
	return out, nil
}

func (m *payMemRepo) SumSucceededForInvoice(_ context.Context, invoiceID uint64) (int64, error) {
	var sum int64
	for _, p := range m.items {
		if p.InvoiceID == invoiceID && p.Status == PaymentSucceeded {
			sum += p.AmountCents
		}
	}
	return sum, nil
}

func (m *payMemRepo) CancelPending(_ context.Context, id uint64) (int64, error) {
	for i := range m.items {
		if m.items[i].ID == id && m.items[i].Status == PaymentPending {
			m.items[i].Status = PaymentCancelled
			return 1, nil
		}
	}
	return 0, nil
}

func (m *payMemRepo) GetByOutTradeNoForUpdate(_ context.Context, outTradeNo string) (*Payment, error) {
	for _, p := range m.items {
		if p.PaymentNo == outTradeNo {
			c := *p
			return &c, nil
		}
	}
	return nil, nil
}

func (m *payMemRepo) MarkSucceeded(_ context.Context, id uint64, tradeNo string, paidAt time.Time) error {
	p, ok := m.items[id]
	if !ok {
		return errors.New("payMemRepo: 支付单不存在")
	}
	if p.Status != PaymentPending {
		return errors.New("payMemRepo: 支付单不是 pending")
	}
	p.Status = PaymentSucceeded
	p.GatewayTradeNo = tradeNo
	p.PaidAt = &paidAt
	return nil
}

// payMemLocks 是 LockManager 的串行化实现，并记录调用次数。
type payMemLocks struct {
	mu      sync.Mutex
	held    map[uint64]bool
	calls   int
	nesting int
	maxSeen int
}

func newPayMemLocks() *payMemLocks { return &payMemLocks{held: map[uint64]bool{}} }

func (l *payMemLocks) WithInvoiceLock(ctx context.Context, invoiceID uint64, fn func(context.Context) error) error {
	l.mu.Lock()
	l.calls++
	l.held[invoiceID] = true
	l.nesting++
	if l.nesting > l.maxSeen {
		l.maxSeen = l.nesting
	}
	l.mu.Unlock()

	defer func() {
		l.mu.Lock()
		delete(l.held, invoiceID)
		l.nesting--
		l.mu.Unlock()
	}()
	// 真实实现应把带锁标记的 ctx 传下去；这里直接透传调用方的 ctx。
	return fn(ctx)
}

// payMemAuditor 记录审计调用。
type payMemAuditor struct {
	mu      sync.Mutex
	actions []string
	err     error
}

func (a *payMemAuditor) Record(_ context.Context, action, _ string, _ uint64, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	a.actions = append(a.actions, action)
	return nil
}

// payFakeGateway 是 PaymentGatewayQuerier 的测试替身。
type payFakeGateway struct {
	precreateCalls int
	queryCalls     int
	precreateErr   error
	queryErr       error
	result         *PaymentQueryResult
}

func (g *payFakeGateway) Precreate(_ context.Context, p *Payment) (string, error) {
	g.precreateCalls++
	if g.precreateErr != nil {
		return "", g.precreateErr
	}
	return "https://pay.example/" + string(p.Channel), nil
}

func (g *payFakeGateway) Query(_ context.Context, _ *Payment) (*PaymentQueryResult, error) {
	g.queryCalls++
	if g.queryErr != nil {
		return nil, g.queryErr
	}
	if g.result == nil {
		return &PaymentQueryResult{Status: PaymentPending}, nil
	}
	return g.result, nil
}

func newPaySvc(t *testing.T,
	payments PaymentRepository, invoices InvoiceRepository,
	locks LockManager, auditor Auditor, gateway PaymentGatewayQuerier,
) *PaymentService {
	t.Helper()
	s, err := NewPaymentService(payments, invoices, locks, auditor, gateway)
	if err != nil {
		t.Fatalf("NewPaymentService: %v", err)
	}
	return s
}

func newDefaultPaySvc(t *testing.T, inv *Invoice) (*PaymentService, *payMemRepo, *payMemLocks, *payFakeGateway) {
	t.Helper()
	payments := newPayMemRepo()
	locks := newPayMemLocks()
	gw := &payFakeGateway{}
	s := newPaySvc(t, payments, newMemInvoices(inv), locks, &payMemAuditor{}, gw)
	return s, payments, locks, gw
}

func testPayInput(invoiceID uint64) CreatePaymentInput {
	return CreatePaymentInput{
		InvoiceID:      invoiceID,
		UserID:         testUserID,
		Channel:        ChannelAlipay,
		IdempotencyKey: "idem-1",
	}
}

// ── 构造 ──

// TestNewPaymentServiceRejectsNilDeps 每个依赖都必须 fail-closed。
func TestNewPaymentServiceRejectsNilDeps(t *testing.T) {
	payments := newPayMemRepo()
	invoices := newMemInvoices(testInvoice(1))
	locks := newPayMemLocks()
	auditor := &payMemAuditor{}
	gw := &payFakeGateway{}

	cases := map[string]func() (*PaymentService, error){
		"payments": func() (*PaymentService, error) { return NewPaymentService(nil, invoices, locks, auditor, gw) },
		"invoices": func() (*PaymentService, error) { return NewPaymentService(payments, nil, locks, auditor, gw) },
		"locks":    func() (*PaymentService, error) { return NewPaymentService(payments, invoices, nil, auditor, gw) },
		"auditor":  func() (*PaymentService, error) { return NewPaymentService(payments, invoices, locks, nil, gw) },
		"gateway":  func() (*PaymentService, error) { return NewPaymentService(payments, invoices, locks, auditor, nil) },
	}
	for name, fn := range cases {
		if _, err := fn(); err == nil {
			t.Errorf("%s 为 nil 时必须报错", name)
		}
	}
}

// ── 创建：拒绝路径 ──

// TestCreatePaymentRejectsNonRealGateway **C-BIL-003**：余额/免费/手工不得进 payments。
//
// 这是最关键的拒绝路径：一旦放行，`payments` 表就不再是「真实第三方资金流入」的证据。
func TestCreatePaymentRejectsNonRealGateway(t *testing.T) {
	for _, ch := range []PaymentChannel{ChannelBalance, ChannelFree, ChannelManual, "", "PAYPAL"} {
		inv := testInvoice(1)
		inv.Status = InvoiceUnpaid
		s, payments, locks, gw := newDefaultPaySvc(t, inv)

		in := testPayInput(1)
		in.Channel = ch

		_, err := s.CreatePayment(context.Background(), &in)
		if err == nil {
			t.Fatalf("通道 %q 应被拒绝", ch)
		}
		if e := errs.As(err); e == nil || e.Code != errs.CodeBILPaymentGatewayDisabled {
			t.Errorf("通道 %q 应返回 BIL_PAYMENT_GATEWAY_DISABLED，实际 %v", ch, err)
		}
		if payments.inserts != 0 {
			t.Errorf("通道 %q 被拒时不得写库，实际插入 %d 次", ch, payments.inserts)
		}
		if gw.precreateCalls != 0 {
			t.Errorf("通道 %q 被拒时不得调用网关", ch)
		}
		if locks.calls != 0 {
			t.Errorf("通道 %q 的入参错误应在加锁前返回，实际加锁 %d 次", ch, locks.calls)
		}
	}
}

// TestCreatePaymentRejectsZeroIDs 账单/用户 ID 为 0 必须拒绝。
func TestCreatePaymentRejectsZeroIDs(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	s, payments, _, _ := newDefaultPaySvc(t, inv)

	in := testPayInput(0)
	if _, err := s.CreatePayment(context.Background(), &in); err == nil {
		t.Error("invoiceID=0 应报错")
	}

	in = testPayInput(1)
	in.UserID = 0
	if _, err := s.CreatePayment(context.Background(), &in); err == nil {
		t.Error("userID=0 应报错")
	}
	if payments.inserts != 0 {
		t.Error("入参非法时不得写库")
	}
}

// TestCreatePaymentRejectsNegativeAmount 负数金额必须拒绝（禁 float，int64 分）。
func TestCreatePaymentRejectsNegativeAmount(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	s, _, _, _ := newDefaultPaySvc(t, inv)

	in := testPayInput(1)
	in.AmountCents = -1
	if _, err := s.CreatePayment(context.Background(), &in); err == nil {
		t.Fatal("负数金额应报错")
	}
}

// TestCreatePaymentRejectsUnpaidOwnershipMismatch 账单归属不符必须拒绝。
//
// handler 可能只校验了「已登录」，服务层必须自己兜住越权支付。
func TestCreatePaymentRejectsUnpaidOwnershipMismatch(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	s, _, _, _ := newDefaultPaySvc(t, inv)

	in := testPayInput(1)
	in.UserID = 999
	if _, err := s.CreatePayment(context.Background(), &in); err == nil {
		t.Fatal("他人账单应被拒绝")
	}
}

// TestCreatePaymentRejectsPaidInvoice 已支付账单不可再发起支付。
func TestCreatePaymentRejectsPaidInvoice(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoicePaid
	inv.PaidCents = inv.PayableCents
	s, payments, _, _ := newDefaultPaySvc(t, inv)

	_, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }())
	if err == nil {
		t.Fatal("已支付账单应被拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeBILPaymentAlreadySucceeded {
		t.Errorf("应返回 BIL_PAYMENT_ALREADY_SUCCEEDED，实际 %v", err)
	}
	if payments.inserts != 0 {
		t.Error("已支付账单不得写支付单")
	}
}

// TestCreatePaymentRejectsCancelledInvoice 取消/退款账单不可支付。
func TestCreatePaymentRejectsCancelledInvoice(t *testing.T) {
	for _, st := range []InvoiceStatus{InvoiceCancelled, InvoiceRefunded} {
		inv := testInvoice(1)
		inv.Status = st
		s, _, _, _ := newDefaultPaySvc(t, inv)
		if _, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }()); err == nil {
			t.Errorf("状态 %q 应被拒绝", st)
		}
	}
}

// TestCreatePaymentRejectsMissingInvoice 账单不存在必须报错，而不是当作可支付。
func TestCreatePaymentRejectsMissingInvoice(t *testing.T) {
	s, _, _, _ := newDefaultPaySvc(t, testInvoice(1))
	if _, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(77); return &v }()); err == nil {
		t.Fatal("账单不存在应报错")
	}
}

// TestCreatePaymentRejectsOverpay 支付金额超过尚欠必须拒绝。
func TestCreatePaymentRejectsOverpay(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	inv.PayableCents = 10000
	s, _, _, _ := newDefaultPaySvc(t, inv)

	in := testPayInput(1)
	in.AmountCents = 10001
	_, err := s.CreatePayment(context.Background(), &in)
	if err == nil {
		t.Fatal("超过尚欠金额应被拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeBILPaymentAmountOutOfRange {
		t.Errorf("应返回 BIL_PAYMENT_AMOUNT_OUT_OF_RANGE，实际 %v", err)
	}
}

// TestCreatePaymentRejectsBrokenAmountIdentity 金额恒等式破损必须报错。
//
// payable != amount - discount - member 时宁可失败，也不能算出错误的尚欠金额。
func TestCreatePaymentRejectsBrokenAmountIdentity(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	inv.DiscountCents = 1000
	inv.PayableCents = 10000 // 正确应为 9000
	s, _, _, _ := newDefaultPaySvc(t, inv)

	if _, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }()); err == nil {
		t.Fatal("金额恒等式破损时必须报错")
	}
}

// ── 创建：成功与锁 ──

// TestCreatePaymentHoldsInvoiceLock **C-BIL-008**：创建流程必须在账单锁内完成。
func TestCreatePaymentHoldsInvoiceLock(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	s, payments, locks, gw := newDefaultPaySvc(t, inv)

	p, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }())
	if err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}
	if locks.calls != 1 {
		t.Errorf("必须持有账单锁 1 次，实际 %d", locks.calls)
	}
	if payments.inserts != 1 {
		t.Errorf("应插入 1 张支付单，实际 %d", payments.inserts)
	}
	if gw.precreateCalls != 1 {
		t.Errorf("应调用网关 1 次，实际 %d", gw.precreateCalls)
	}
	if p.Status != PaymentPending {
		t.Errorf("新单状态应为 pending，实际 %q", p.Status)
	}
	if p.AmountCents != 10000 {
		t.Errorf("未指定金额时应按尚欠全额 10000，实际 %d", p.AmountCents)
	}
	if p.PayURL == "" {
		t.Error("应带回收银台地址")
	}
	if p.GatewayKey != string(ChannelAlipay) {
		t.Errorf("gateway_key 应默认取通道，实际 %q", p.GatewayKey)
	}
}

// TestCreatePaymentPartialAmount 指定金额时按指定值创建。
func TestCreatePaymentPartialAmount(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	s, _, _, _ := newDefaultPaySvc(t, inv)

	in := testPayInput(1)
	in.AmountCents = 3000
	p, err := s.CreatePayment(context.Background(), &in)
	if err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}
	if p.AmountCents != 3000 {
		t.Errorf("金额应为 3000，实际 %d", p.AmountCents)
	}
}

// TestCreatePaymentCurrencyFallback 币种回退：账单币种优先。
func TestCreatePaymentCurrencyFallback(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	inv.Currency = "USD"
	s, _, _, _ := newDefaultPaySvc(t, inv)

	p, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }())
	if err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}
	if p.Currency != "USD" {
		t.Errorf("应继承账单币种 USD，实际 %q", p.Currency)
	}
}

// TestCreatePaymentNoOutstanding 尚欠为 0（已付清但状态未推进）必须拒绝。
func TestCreatePaymentNoOutstanding(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	inv.PaidCents = inv.PayableCents
	s, _, _, _ := newDefaultPaySvc(t, inv)

	_, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }())
	if err == nil {
		t.Fatal("无待付金额应被拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeBILPaymentAlreadySucceeded {
		t.Errorf("应返回 BIL_PAYMENT_ALREADY_SUCCEEDED，实际 %v", err)
	}
}

// TestCreatePaymentInsertsViaValidateForInsert 新单必须过一个能通过 C-BIL-003 校验的构造。
//
// 反向断言：写进仓库的通道一定 IsRealGateway()。
func TestCreatePaymentInsertsViaValidateForInsert(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	payments := newPayMemRepo()
	s := newPaySvc(t, payments, newMemInvoices(inv), newPayMemLocks(), &payMemAuditor{}, &payFakeGateway{})

	if _, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }()); err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}
	for _, p := range payments.items {
		if !p.Channel.IsRealGateway() {
			t.Errorf("写入 payments 的通道 %q 不是真实网关", p.Channel)
		}
		if p.AmountCents <= 0 {
			t.Errorf("写入 payments 的金额必须 > 0，实际 %d", p.AmountCents)
		}
	}
}

// ── 复用（C-BIL-010） ──

// TestCreatePaymentReusesSameChannelPending 同账单同通道同金额的 pending 单应复用。
func TestCreatePaymentReusesSameChannelPending(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid

	existing := &Payment{
		ID: 1, InvoiceID: 1, UserID: testUserID, Channel: ChannelAlipay,
		Status: PaymentPending, AmountCents: 10000, Currency: "CNY",
	}
	payments := newPayMemRepo(existing)
	gw := &payFakeGateway{}
	s := newPaySvc(t, payments, newMemInvoices(inv), newPayMemLocks(), &payMemAuditor{}, gw)

	p, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }())
	if err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}
	if p.ID != existing.ID {
		t.Errorf("应复用 ID=%d 的待支付单，实际拿到 %d", existing.ID, p.ID)
	}
	if payments.inserts != 0 {
		t.Errorf("复用时不得新建，实际插入 %d 次", payments.inserts)
	}
	if gw.precreateCalls != 1 {
		t.Errorf("复用时应重新取收银台地址 1 次，实际 %d", gw.precreateCalls)
	}
	if p.PayURL == "" {
		t.Error("复用的单应带回收银台地址")
	}
}

// TestCreatePaymentDoesNotReuseDifferentChannel **C-BIL-010**：
// 同网关不同通道的 pending 单不可互相复用——用户会在 A 通道付 B 通道的单。
func TestCreatePaymentDoesNotReuseDifferentChannel(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	payments := newPayMemRepo(&Payment{
		ID: 1, InvoiceID: 1, UserID: testUserID, Channel: ChannelWechat,
		Status: PaymentPending, AmountCents: 10000,
	})
	s := newPaySvc(t, payments, newMemInvoices(inv), newPayMemLocks(), &payMemAuditor{}, &payFakeGateway{})

	p, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }())
	if err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}
	if p.ID == 1 {
		t.Fatal("不同通道的待支付单被错误复用（C-BIL-010 失效）")
	}
	if p.Channel != ChannelAlipay {
		t.Errorf("新单通道应为 alipay，实际 %q", p.Channel)
	}
	if payments.inserts != 1 {
		t.Errorf("不同通道应新建支付单，实际插入 %d 次", payments.inserts)
	}
}

// TestCreatePaymentDoesNotReuseDifferentAmount 金额不同的 pending 单不可复用。
func TestCreatePaymentDoesNotReuseDifferentAmount(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	payments := newPayMemRepo(&Payment{
		ID: 1, InvoiceID: 1, UserID: testUserID, Channel: ChannelAlipay,
		Status: PaymentPending, AmountCents: 3000,
	})
	s := newPaySvc(t, payments, newMemInvoices(inv), newPayMemLocks(), &payMemAuditor{}, &payFakeGateway{})

	p, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }()) // 默认全额 10000
	if err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}
	if p.ID == 1 {
		t.Fatal("金额不同的待支付单被错误复用")
	}
	if p.AmountCents != 10000 {
		t.Errorf("新单金额应为 10000，实际 %d", p.AmountCents)
	}
}

// TestCreatePaymentDoesNotReuseSucceeded 已成功的单不可复用。
func TestCreatePaymentDoesNotReuseSucceeded(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	payments := newPayMemRepo(&Payment{
		ID: 1, InvoiceID: 1, UserID: testUserID, Channel: ChannelAlipay,
		Status: PaymentSucceeded, AmountCents: 10000,
	})
	s := newPaySvc(t, payments, newMemInvoices(inv), newPayMemLocks(), &payMemAuditor{}, &payFakeGateway{})

	p, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }())
	if err != nil {
		t.Fatalf("CreatePayment: %v", err)
	}
	if p.ID == 1 || p.Status != PaymentPending {
		t.Fatalf("已成功的单不得复用，实际 ID=%d 状态=%q", p.ID, p.Status)
	}
}

// TestPickReusablePendingPrefersPayURL 多张候选时优先选已有 PayURL 的。
func TestPickReusablePendingPrefersPayURL(t *testing.T) {
	list := []Payment{
		{ID: 1, Channel: ChannelAlipay, Status: PaymentPending, AmountCents: 100},
		{ID: 2, Channel: ChannelAlipay, Status: PaymentPending, AmountCents: 100, PayURL: "https://x"},
		{ID: 3, Channel: ChannelWechat, Status: PaymentPending, AmountCents: 100, PayURL: "https://y"},
	}
	got := pickReusablePending(list, ChannelAlipay, 100)
	if got == nil || got.ID != 2 {
		t.Fatalf("应选 ID=2（同通道且已有 PayURL），实际 %+v", got)
	}
}

// TestPickReusablePendingNone 无可复用项时返回 nil。
func TestPickReusablePendingNone(t *testing.T) {
	if got := pickReusablePending(nil, ChannelAlipay, 100); got != nil {
		t.Fatalf("空列表应返回 nil，实际 %+v", got)
	}
}

// ── 网关/仓储错误传播 ──

// TestCreatePaymentPropagatesPrecreateError 网关失败必须上抛（支付单留作 pending 供重试）。
func TestCreatePaymentPropagatesPrecreateError(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	gw := &payFakeGateway{precreateErr: errors.New("gateway down")}
	s := newPaySvc(t, newPayMemRepo(), newMemInvoices(inv), newPayMemLocks(), &payMemAuditor{}, gw)

	if _, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }()); err == nil {
		t.Fatal("网关失败应上抛")
	}
}

// TestCreatePaymentPropagatesInsertError 写库失败必须上抛。
func TestCreatePaymentPropagatesInsertError(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	payments := newPayMemRepo()
	payments.insertErr = errors.New("db down")
	s := newPaySvc(t, payments, newMemInvoices(inv), newPayMemLocks(), &payMemAuditor{}, &payFakeGateway{})

	if _, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }()); err == nil {
		t.Fatal("写库失败应上抛")
	}
}

// TestCreatePaymentFailsClosedOnAuditError 审计失败必须失败（资金路径不留无痕操作）。
func TestCreatePaymentFailsClosedOnAuditError(t *testing.T) {
	inv := testInvoice(1)
	inv.Status = InvoiceUnpaid
	auditor := &payMemAuditor{err: errors.New("audit down")}
	s := newPaySvc(t, newPayMemRepo(), newMemInvoices(inv), newPayMemLocks(), auditor, &payFakeGateway{})

	if _, err := s.CreatePayment(context.Background(), func() *CreatePaymentInput { v := testPayInput(1); return &v }()); err == nil {
		t.Fatal("审计失败应按失败处理")
	}
}

// ── QueryStatus（C-BIL-015） ──

// TestQueryStatusRejectsZeroID ID 为 0 必须拒绝。
func TestQueryStatusRejectsZeroID(t *testing.T) {
	s, _, _, gw := newDefaultPaySvc(t, testInvoice(1))
	if _, err := s.QueryStatus(context.Background(), 0); err == nil {
		t.Fatal("ID 为 0 应报错")
	}
	if gw.queryCalls != 0 {
		t.Error("非法入参不得调用网关")
	}
}

// TestQueryStatusNotFound 不存在必须报错而非返回 nil。
func TestQueryStatusNotFound(t *testing.T) {
	s, _, _, _ := newDefaultPaySvc(t, testInvoice(1))
	if _, err := s.QueryStatus(context.Background(), 404); err == nil {
		t.Fatal("不存在的支付记录应报错")
	}
}

// TestQueryStatusPendingHitsGateway pending 单必须主动问网关。
func TestQueryStatusPendingHitsGateway(t *testing.T) {
	payments := newPayMemRepo(&Payment{
		ID: 5, InvoiceID: 1, UserID: testUserID, Channel: ChannelAlipay,
		Status: PaymentPending, AmountCents: 10000,
	})
	paidAt := time.Now()
	gw := &payFakeGateway{result: &PaymentQueryResult{TradeNo: "T-9", Status: PaymentSucceeded, PaidAt: &paidAt}}
	auditor := &payMemAuditor{}
	s := newPaySvc(t, payments, newMemInvoices(testInvoice(1)), newPayMemLocks(), auditor, gw)

	p, err := s.QueryStatus(context.Background(), 5)
	if err != nil {
		t.Fatalf("QueryStatus: %v", err)
	}
	if gw.queryCalls != 1 {
		t.Errorf("pending 单应查询网关 1 次，实际 %d", gw.queryCalls)
	}
	if p.Status != PaymentSucceeded {
		t.Errorf("合并视图状态应为 succeeded，实际 %q", p.Status)
	}
	if p.GatewayTradeNo != "T-9" {
		t.Errorf("应带回网关流水号 T-9，实际 %q", p.GatewayTradeNo)
	}
	if p.PaidAt == nil {
		t.Error("成功时应带回支付时间")
	}
	if len(auditor.actions) != 1 || auditor.actions[0] != "payment.query.discrepancy" {
		t.Errorf("与本地状态不一致时应写 discrepancy 审计，实际 %v", auditor.actions)
	}
}

// TestQueryStatusTerminalSkipsGateway 终态不再问网关（省配额、防状态回退）。
func TestQueryStatusTerminalSkipsGateway(t *testing.T) {
	for _, st := range []PaymentStatus{PaymentSucceeded, PaymentFailed, PaymentRefunded} {
		payments := newPayMemRepo(&Payment{
			ID: 5, InvoiceID: 1, UserID: testUserID, Channel: ChannelAlipay, Status: st,
		})
		gw := &payFakeGateway{}
		s := newPaySvc(t, payments, newMemInvoices(testInvoice(1)), newPayMemLocks(), &payMemAuditor{}, gw)

		p, err := s.QueryStatus(context.Background(), 5)
		if err != nil {
			t.Fatalf("%q: %v", st, err)
		}
		if gw.queryCalls != 0 {
			t.Errorf("终态 %q 不应查询网关，实际 %d 次", st, gw.queryCalls)
		}
		if p.Status != st {
			t.Errorf("状态应保持 %q，实际 %q", st, p.Status)
		}
	}
}

// TestQueryStatusGatewayErrorLeavesAudit 查询失败也要留审计痕迹。
func TestQueryStatusGatewayErrorLeavesAudit(t *testing.T) {
	payments := newPayMemRepo(&Payment{
		ID: 5, InvoiceID: 1, UserID: testUserID, Channel: ChannelAlipay, Status: PaymentPending,
	})
	gw := &payFakeGateway{queryErr: errors.New("timeout")}
	auditor := &payMemAuditor{}
	s := newPaySvc(t, payments, newMemInvoices(testInvoice(1)), newPayMemLocks(), auditor, gw)

	if _, err := s.QueryStatus(context.Background(), 5); err == nil {
		t.Fatal("网关查询失败应上抛")
	}
	if len(auditor.actions) != 1 || auditor.actions[0] != "payment.query.failed" {
		t.Errorf("失败必须写审计，实际 %v", auditor.actions)
	}
}

// TestQueryStatusUnknownGatewayStatusKeptLocal 网关返回未知状态时不改本地状态。
func TestQueryStatusUnknownGatewayStatusKeptLocal(t *testing.T) {
	payments := newPayMemRepo(&Payment{
		ID: 5, InvoiceID: 1, UserID: testUserID, Channel: ChannelAlipay, Status: PaymentPending,
	})
	gw := &payFakeGateway{result: &PaymentQueryResult{Status: PaymentStatus("weird")}}
	s := newPaySvc(t, payments, newMemInvoices(testInvoice(1)), newPayMemLocks(), &payMemAuditor{}, gw)

	p, err := s.QueryStatus(context.Background(), 5)
	if err != nil {
		t.Fatalf("QueryStatus: %v", err)
	}
	if p.Status != PaymentPending {
		t.Errorf("未知状态应保留本地 pending，实际 %q", p.Status)
	}
}

// ── GetByInvoice ──

// TestGetByInvoiceRejectsZeroID ID 为 0 必须拒绝。
func TestGetByInvoiceRejectsZeroID(t *testing.T) {
	s, _, _, _ := newDefaultPaySvc(t, testInvoice(1))
	if _, err := s.GetByInvoice(context.Background(), 0); err == nil {
		t.Fatal("账单 ID 为 0 应报错")
	}
}

// TestGetByInvoiceMissingInvoice 账单不存在应报错（空列表会掩盖 ID 错误）。
func TestGetByInvoiceMissingInvoice(t *testing.T) {
	s, _, _, _ := newDefaultPaySvc(t, testInvoice(1))
	if _, err := s.GetByInvoice(context.Background(), 99); err == nil {
		t.Fatal("账单不存在应报错")
	}
}

// TestGetByInvoiceEmptyReturnsEmptySlice 空结果返回空切片而非 nil。
func TestGetByInvoiceEmptyReturnsEmptySlice(t *testing.T) {
	s, _, _, _ := newDefaultPaySvc(t, testInvoice(1))
	list, err := s.GetByInvoice(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetByInvoice: %v", err)
	}
	if list == nil {
		t.Fatal("应返回空切片而非 nil")
	}
	if len(list) != 0 {
		t.Errorf("应为空，实际 %d", len(list))
	}
}

// TestGetByInvoiceListsAll 返回该账单全部支付记录（重试/混合支付会有多笔）。
func TestGetByInvoiceListsAll(t *testing.T) {
	payments := newPayMemRepo(
		&Payment{ID: 1, InvoiceID: 1, Channel: ChannelAlipay, Status: PaymentFailed, AmountCents: 100},
		&Payment{ID: 2, InvoiceID: 1, Channel: ChannelAlipay, Status: PaymentPending, AmountCents: 100},
		&Payment{ID: 3, InvoiceID: 2, Channel: ChannelAlipay, Status: PaymentPending, AmountCents: 100},
	)
	s := newPaySvc(t, payments, newMemInvoices(testInvoice(1)), newPayMemLocks(), &payMemAuditor{}, &payFakeGateway{})

	list, err := s.GetByInvoice(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetByInvoice: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("账单 1 应有 2 条支付记录，实际 %d", len(list))
	}
}

// TestPaymentCurrencyAndGatewayKey 归一函数。
func TestPaymentCurrencyAndGatewayKey(t *testing.T) {
	if got := paymentCurrency("USD", "CNY"); got != "USD" {
		t.Errorf("入参优先，实际 %q", got)
	}
	if got := paymentCurrency("", "CNY"); got != "CNY" {
		t.Errorf("应回退账单币种，实际 %q", got)
	}
	if got := paymentCurrency("", ""); got != "CNY" {
		t.Errorf("最终应回退 CNY，实际 %q", got)
	}
	if got := gatewayKeyFor("alipay_f2f", ChannelAlipay); got != "alipay_f2f" {
		t.Errorf("入参优先，实际 %q", got)
	}
	if got := gatewayKeyFor("", ChannelWechat); got != "wechat" {
		t.Errorf("应默认取通道，实际 %q", got)
	}
}

// TestPaymentChannelsNotRealGateway 守护 C-BIL-003 的通道白名单。
func TestPaymentChannelsNotRealGateway(t *testing.T) {
	for _, ch := range []PaymentChannel{ChannelBalance, ChannelFree, ChannelManual, ""} {
		if ch.IsRealGateway() {
			t.Errorf("通道 %q 不得被视为真实网关", ch)
		}
	}
	for _, ch := range []PaymentChannel{ChannelAlipay, ChannelWechat} {
		if !ch.IsRealGateway() {
			t.Errorf("通道 %q 应被视为真实网关", ch)
		}
	}
}
