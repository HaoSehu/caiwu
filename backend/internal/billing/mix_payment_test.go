package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 测试替身 ──
//
// 全部带 mp 前缀：同包内已有 invoice_payment_test / refund_test 的替身，
// 重名会直接编译失败。

// mpInvoices 是 InvoiceRepository 的可编程内存实现。
type mpInvoices struct {
	items  map[uint64]*Invoice
	getErr error
}

func newMPInvoices(items ...*Invoice) *mpInvoices {
	m := &mpInvoices{items: map[uint64]*Invoice{}}
	for _, i := range items {
		c := *i
		m.items[i.ID] = &c
	}
	return m
}

func (m *mpInvoices) Get(_ context.Context, id uint64) (*Invoice, error) {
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

// GetForUpdate 让 `mpInvoices` 同时满足 `InvoiceLockedReader`。
//
// 内存仓储的读天然串行，行锁语义由真实适配器的 `SELECT ... FOR UPDATE` 承担
// （`cmd/adapter/billing.go`）。这里显式转发到 `Get`，**不**返回 (nil, nil)：
// 混付路径会直接解引用返回值。
func (m *mpInvoices) GetForUpdate(ctx context.Context, id uint64) (*Invoice, error) {
	return m.Get(ctx, id)
}

func (m *mpInvoices) ListByUser(context.Context, uint64, string, bool, int32, int32) ([]Invoice, error) {
	return nil, errors.New("未使用")
}

func (m *mpInvoices) CountByUser(context.Context, uint64) (int64, error) {
	return 0, errors.New("未使用")
}

func (m *mpInvoices) ListByOrder(context.Context, uint64) ([]Invoice, error) {
	return nil, errors.New("未使用")
}

func (m *mpInvoices) ListRequiringRefund(context.Context, int32) ([]Invoice, error) {
	return nil, errors.New("未使用")
}

// mpBalance 是 BalanceOperator 的可编程桩，记录每次调用参数。
type mpBalance struct {
	deductErr  error
	restoreErr error
	// refOverride 非空时覆盖返回的流水号（用于模拟依赖方违约返回空 ref）。
	refOverride string

	deductCalls  int
	restoreCalls int
	lastUser     uint64
	lastAmount   int64
	lastKey      string
	lastRef      string
	// lastInvoice 是 Deduct 收到的账单 ID（血缘回归断言用）。
	lastInvoice uint64
	// deductSawTx / restoreSawTx 记录收到的 ctx 是否带事务作用域。
	// 真实 BalanceBridge 用同一判断决定 inTx，无事务时 ApplyDeltaWithLock 直接 500。
	deductSawTx  bool
	restoreSawTx bool
}

func (b *mpBalance) Deduct(ctx context.Context, invoiceID, userID uint64, amountCents int64, key string) (string, error) {
	b.deductCalls++
	b.deductSawTx = txScopeFrom(ctx) != nil
	b.lastInvoice, b.lastUser, b.lastAmount, b.lastKey = invoiceID, userID, amountCents, key
	if b.deductErr != nil {
		return "", b.deductErr
	}
	b.lastRef = "ref-" + key
	if b.refOverride != "" {
		b.lastRef = b.refOverride
	}
	return b.lastRef, nil
}

func (b *mpBalance) Restore(ctx context.Context, userID uint64, amountCents int64, ref string) error {
	b.restoreCalls++
	b.restoreSawTx = txScopeFrom(ctx) != nil
	b.lastUser, b.lastAmount, b.lastRef = userID, amountCents, ref
	return b.restoreErr
}

// mpGateway 是 MixGateway 的可编程桩。
type mpGateway struct {
	err        error
	paymentID  uint64
	payURL     string
	calls      int
	gotPayment *Payment
	gotKey     string
}

func (g *mpGateway) CreatePendingPayment(_ context.Context, p *Payment, key string) (id uint64, payURL string, err error) {
	g.calls++
	g.gotPayment, g.gotKey = p, key
	if g.err != nil {
		return 0, "", g.err
	}
	return g.paymentID, g.payURL, nil
}

// mpPending 是 PendingRestoreRepository 的内存实现。
type mpPending struct {
	insertErr   error
	listErr     error
	markErr     error
	recordErr   error
	items       []*PendingRestore
	pending     []PendingRestore
	listLimit   int32
	marked      []uint64
	recorded    map[uint64]string
	insertCalls int
}

func newMPPending(items ...PendingRestore) *mpPending {
	m := &mpPending{recorded: map[uint64]string{}}
	for i := uint64(0); i < uint64(len(items)); i++ {
		c := items[i]
		if c.ID == 0 {
			c.ID = i + 1
		}
		m.pending = append(m.pending, c)
	}
	return m
}

func (m *mpPending) Insert(_ context.Context, p *PendingRestore) error {
	m.insertCalls++
	if m.insertErr != nil {
		return m.insertErr
	}
	c := *p
	c.ID = uint64(len(m.items)) + 1 // 测试内计数，不会溢出
	m.items = append(m.items, &c)
	return nil
}

func (m *mpPending) ListPending(_ context.Context, limit int32) ([]PendingRestore, error) {
	m.listLimit = limit
	if m.listErr != nil {
		return nil, m.listErr
	}
	if int(limit) < len(m.pending) {
		return append([]PendingRestore(nil), m.pending[:limit]...), nil
	}
	return append([]PendingRestore(nil), m.pending...), nil
}

func (m *mpPending) MarkReplayed(_ context.Context, id uint64, _ time.Time) error {
	if m.markErr != nil {
		return m.markErr
	}
	m.marked = append(m.marked, id)
	return nil
}

func (m *mpPending) RecordError(_ context.Context, id uint64, lastError string) error {
	if m.recordErr != nil {
		return m.recordErr
	}
	m.recorded[id] = lastError
	return nil
}

// mpLocks 直通执行 fn。
type mpLocks struct {
	err   error
	calls int
}

func (l *mpLocks) WithInvoiceLock(ctx context.Context, _ uint64, fn func(context.Context) error) error {
	l.calls++
	if l.err != nil {
		return l.err
	}
	return fn(ctx)
}

// mpAuditor 记录审计调用。
type mpAuditor struct {
	err    error
	calls  int
	action string
}

func (a *mpAuditor) Record(_ context.Context, action, _ string, _ uint64, _ string) error {
	a.calls++
	a.action = action
	return a.err
}

// ── 固件 ──

const mpUserID uint64 = 508

// mpInvoice 返回一张未付账单（应付 10000 分）。
func mpInvoice() *Invoice {
	return &Invoice{
		ID: 1, InvoiceNo: "INV-MIX", UserID: mpUserID,
		Type: "new", Status: InvoiceUnpaid, Currency: "CNY",
		AmountCents: 10000, PayableCents: 10000,
		RequiresRefundState: RefundStateNone,
		CreatedAt:           time.Now(),
	}
}

type mpFixture struct {
	svc     *MixPaymentService
	repo    *mpInvoices
	balance *mpBalance
	gateway *mpGateway
	pending *mpPending
	locks   *mpLocks
	auditor *mpAuditor
	tx      *mpTx
}

// mpTx 模拟 BillingTxRunner：给回调挂上事务标记。
//
// 事务标记用真实的测试键（testTxScopeKey，见 invoice_payment_test.go），
// 这样 Deduct/Restore 替身与真实桥接用同一判断观察「是否在事务内」。
type mpTx struct {
	calls  int
	commit bool
}

func (t *mpTx) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	t.calls++
	err := fn(context.WithValue(ctx, testTxScopeKey{}, struct{}{}))
	if err != nil {
		return err
	}
	if !t.commit {
		return errors.New("mpTx: 事务已回滚")
	}
	return nil
}

func newMPFixture(t *testing.T, inv *Invoice) *mpFixture {
	t.Helper()
	f := &mpFixture{
		repo:    newMPInvoices(),
		balance: &mpBalance{},
		gateway: &mpGateway{paymentID: 9001, payURL: "https://pay.example/x"},
		pending: newMPPending(),
		locks:   &mpLocks{},
		auditor: &mpAuditor{},
		tx:      &mpTx{commit: true},
	}
	if inv != nil {
		f.repo.items[inv.ID] = inv
	}
	svc, err := NewMixPaymentService(f.repo, f.balance, f.gateway, f.pending, f.locks, f.auditor, f.tx)
	if err != nil {
		t.Fatalf("NewMixPaymentService: %v", err)
	}
	f.svc = svc
	return f
}

func validMixReq() *MixPayRequest {
	return &MixPayRequest{
		InvoiceID:      1,
		UserID:         mpUserID,
		BalanceCents:   3000,
		Gateway:        ChannelAlipay,
		IdempotencyKey: "mix-ik-0001",
	}
}

// assertCode 断言错误链里带指定业务码。
func assertCode(t *testing.T, err error, want errs.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误码 %s，实际无错误", want)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("期望业务错误 %s，实际非业务错误: %v", want, err)
	}
	if e.Code != want {
		t.Fatalf("错误码 = %s，期望 %s（%v）", e.Code, want, err)
	}
}

// ── 构造与参数拒绝路径 ──

// plainMixedInvoices 是**只实现 InvoiceRepository** 的包装：用于验证
// 「仓储缺行锁读取能力时构造必须失败」。
//
// 嵌入**接口**：方法集由静态类型决定，`GetForUpdate` 不被提升，
// 因此类型断言必然失败。（嵌入 `*mpInvoices` 会把它一并提升，断言恒真。）
type plainMixedInvoices struct{ InvoiceRepository }

func TestNewMixPaymentServiceRejectsNil(t *testing.T) {
	repo := newMPInvoices()
	bal := &mpBalance{}
	gw := &mpGateway{}
	pend := newMPPending()
	lk := &mpLocks{}
	au := &mpAuditor{}
	txn := &mpTx{commit: true}

	cases := map[string]func() (*MixPaymentService, error){
		"invoices": func() (*MixPaymentService, error) { return NewMixPaymentService(nil, bal, gw, pend, lk, au, txn) },
		// 仓储不实现 InvoiceLockedReader = 混付退化成无行锁的普通读；
		// 网关单在事务外创建，CAS 兜不住，并发时会重复扣款。
		"locked": func() (*MixPaymentService, error) {
			return NewMixPaymentService(plainMixedInvoices{repo}, bal, gw, pend, lk, au, txn)
		},
		"balance": func() (*MixPaymentService, error) { return NewMixPaymentService(repo, nil, gw, pend, lk, au, txn) },
		"gateway": func() (*MixPaymentService, error) { return NewMixPaymentService(repo, bal, nil, pend, lk, au, txn) },
		"pending": func() (*MixPaymentService, error) { return NewMixPaymentService(repo, bal, gw, nil, lk, au, txn) },
		"locks":   func() (*MixPaymentService, error) { return NewMixPaymentService(repo, bal, gw, pend, nil, au, txn) },
		"auditor": func() (*MixPaymentService, error) { return NewMixPaymentService(repo, bal, gw, pend, lk, nil, txn) },
		// 没有事务，余额预扣的 ApplyDeltaWithLock 必然失败：必须装配期拒绝。
		"txRunner": func() (*MixPaymentService, error) { return NewMixPaymentService(repo, bal, gw, pend, lk, au, nil) },
	}
	for name, ctor := range cases {
		if _, err := ctor(); err == nil {
			t.Errorf("%s 为 nil 时必须拒绝构造（fail-closed）", name)
		}
	}
}

// mixLockSpy 记录行锁读与普通读的调用次数。
//
// 只有区分两者才能证明「走的是行锁」：混付的网关单在事务之外创建，
// 一旦退化成普通读，并发请求会各自通过预检 → 各扣一次余额 + 各建一张可支付单。
type mixLockSpy struct {
	*mpInvoices
	lockedCalls int
	plainCalls  int
}

func (r *mixLockSpy) Get(ctx context.Context, id uint64) (*Invoice, error) {
	r.plainCalls++
	return r.mpInvoices.Get(ctx, id)
}

func (r *mixLockSpy) GetForUpdate(ctx context.Context, id uint64) (*Invoice, error) {
	r.lockedCalls++
	return r.mpInvoices.Get(ctx, id)
}

// TestMixPayReadsInvoiceForUpdate **行锁铁律回归**（混付侧）。
func TestMixPayReadsInvoiceForUpdate(t *testing.T) {
	inv := mpInvoice()
	spy := &mixLockSpy{mpInvoices: newMPInvoices(inv)}
	f := newMPFixture(t, nil)
	f.repo = spy.mpInvoices // 仅供断言用；下面用 spy 重建服务
	svc, err := NewMixPaymentService(spy, f.balance, f.gateway, f.pending, f.locks, f.auditor, f.tx)
	if err != nil {
		t.Fatalf("NewMixPaymentService: %v", err)
	}

	if _, err := svc.Pay(context.Background(), validMixReq()); err != nil {
		t.Fatalf("Pay: %v", err)
	}
	if spy.lockedCalls != 1 {
		t.Fatalf("混付必须在事务内以行锁读账单一次，实际 locked=%d", spy.lockedCalls)
	}
	if spy.plainCalls != 0 {
		t.Fatalf("混付主路径不得用普通读（无行锁），实际 plain=%d 次", spy.plainCalls)
	}
}

func TestMixPayRejectsNilRequest(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	if _, err := f.svc.Pay(context.Background(), nil); err == nil {
		t.Fatal("nil 请求必须报错")
	}
}

func TestMixPayRejectsBadIdentifiers(t *testing.T) {
	f := newMPFixture(t, mpInvoice())

	req := validMixReq()
	req.InvoiceID = 0
	assertCode(t, mustPayErr(t, f, req), errs.CodeBILInvoiceStatusInvalid)

	req = validMixReq()
	req.UserID = 0
	assertCode(t, mustPayErr(t, f, req), errs.CodeBILInvoiceStatusInvalid)
}

func TestMixPayRejectsMissingIdempotencyKey(t *testing.T) {
	f := newMPFixture(t, mpInvoice())

	req := validMixReq()
	req.IdempotencyKey = "   "
	assertCode(t, mustPayErr(t, f, req), errs.CodePLTIdempotencyKeyInvalid)

	req = validMixReq()
	req.IdempotencyKey = strings.Repeat("k", 129)
	assertCode(t, mustPayErr(t, f, req), errs.CodePLTIdempotencyKeyInvalid)
}

func TestMixPayRejectsNonRealGateway(t *testing.T) {
	// balance/free/manual 不是真实第三方资金流入（C-BIL-003），不能作为网关部分。
	for _, ch := range []PaymentChannel{ChannelBalance, ChannelFree, ChannelManual, ""} {
		f := newMPFixture(t, mpInvoice())
		req := validMixReq()
		req.Gateway = ch
		assertCode(t, mustPayErr(t, f, req), errs.CodeBILPaymentGatewayDisabled)
		if f.balance.deductCalls != 0 || f.gateway.calls != 0 {
			t.Errorf("通道 %q 被拒时不得碰余额或网关", ch)
		}
	}
}

func TestMixPayRejectsBalanceAmountOutOfRange(t *testing.T) {
	cases := map[string]int64{
		"零":     0,
		"负数":    -1,
		"等于尚欠":  10000,
		"大于尚欠":  10001,
		"超过安全线": maxMixAmountCents + 1,
	}
	for name, amount := range cases {
		f := newMPFixture(t, mpInvoice())
		req := validMixReq()
		req.BalanceCents = amount
		assertCode(t, mustPayErr(t, f, req), errs.CodeBILPaymentAmountOutOfRange)
		if f.balance.deductCalls != 0 {
			t.Errorf("%s：金额非法时不得扣余额", name)
		}
	}
}

func mustPayErr(t *testing.T, f *mpFixture, req *MixPayRequest) error {
	t.Helper()
	res, err := f.svc.Pay(context.Background(), req)
	if res != nil {
		t.Fatalf("请求应被拒，却返回了结果: %+v", res)
	}
	return err
}

// ── 账单状态与归属拒绝路径 ──

func TestMixPayRejectsForeignInvoice(t *testing.T) {
	inv := mpInvoice()
	inv.UserID = 999
	f := newMPFixture(t, inv)
	assertCode(t, mustPayErr(t, f, validMixReq()), errs.CodeBILInvoiceStatusInvalid)
	if f.balance.deductCalls != 0 {
		t.Fatal("他人账单不得扣当前用户余额")
	}
}

func TestMixPayRejectsPaidInvoice(t *testing.T) {
	inv := mpInvoice()
	inv.Status = InvoicePaid
	f := newMPFixture(t, inv)
	assertCode(t, mustPayErr(t, f, validMixReq()), errs.CodeBILPaymentAlreadySucceeded)
}

func TestMixPayRejectsOtherStatus(t *testing.T) {
	for _, st := range []InvoiceStatus{InvoiceCancelled, InvoiceRefunded, "bogus"} {
		inv := mpInvoice()
		inv.Status = st
		f := newMPFixture(t, inv)
		assertCode(t, mustPayErr(t, f, validMixReq()), errs.CodeBILInvoiceStatusInvalid)
	}
}

func TestMixPayRejectsBrokenAmountIdentity(t *testing.T) {
	inv := mpInvoice()
	inv.DiscountCents = 1000
	inv.MemberDiscountCents = 500
	inv.PayableCents = 9000 // 正确应为 8500
	f := newMPFixture(t, inv)
	if err := mustPayErr(t, f, validMixReq()); err == nil {
		t.Fatal("金额恒等式破损必须报错")
	}
	if f.balance.deductCalls != 0 {
		t.Fatal("金额恒等式破损时不得扣余额")
	}
}

func TestMixPayMissingInvoice(t *testing.T) {
	f := newMPFixture(t, nil)
	if err := mustPayErr(t, f, validMixReq()); !errors.Is(err, ErrInvoiceNotFound) {
		t.Fatalf("应为 ErrInvoiceNotFound，实际 %v", err)
	}
}

func TestMixPayLockErrorPropagates(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	boom := errors.New("锁超时")
	f.locks.err = boom
	if err := mustPayErr(t, f, validMixReq()); !errors.Is(err, boom) {
		t.Fatalf("锁错误必须透传，实际 %v", err)
	}
	if f.balance.deductCalls != 0 || f.gateway.calls != 0 {
		t.Fatal("拿不到账单锁时不得动钱")
	}
}

// ── 成功路径 ──

func TestMixPaySuccess(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	res, err := f.svc.Pay(context.Background(), validMixReq())
	if err != nil {
		t.Fatalf("Pay: %v", err)
	}
	if res.GatewayCents != 7000 {
		t.Errorf("网关部分 = %d，期望 7000（10000-3000）", res.GatewayCents)
	}
	if res.BalanceCents != 3000 || res.PaymentID != 9001 || res.PayURL != "https://pay.example/x" {
		t.Errorf("结果字段不符: %+v", res)
	}
	if f.balance.lastUser != mpUserID || f.balance.lastAmount != 3000 {
		t.Errorf("余额扣减参数不符: user=%d amount=%d", f.balance.lastUser, f.balance.lastAmount)
	}
	// 余额侧幂等键必须带账单维度前缀，避免与其它支付路径的 key 混用。
	if want := mixDeductKey(1, "mix-ik-0001"); f.balance.lastKey != want {
		t.Errorf("扣款幂等键 = %q，期望 %q", f.balance.lastKey, want)
	}
	// 血缘回归：预扣必须声明账单 ID（台账/消费映射 source_id 与 ref 派生的来源）。
	if f.balance.lastInvoice != 1 {
		t.Errorf("扣款账单 ID = %d，期望 1", f.balance.lastInvoice)
	}
	// 网关侧必须原样收到调用方幂等键。
	if f.gateway.gotKey != "mix-ik-0001" {
		t.Errorf("网关幂等键 = %q", f.gateway.gotKey)
	}
	gp := f.gateway.gotPayment
	if gp == nil {
		t.Fatal("网关未收到支付记录")
	}
	if gp.AmountCents != 7000 || gp.Channel != ChannelAlipay || gp.Status != PaymentPending ||
		gp.InvoiceID != 1 || gp.UserID != mpUserID || gp.Currency != "CNY" {
		t.Errorf("网关支付记录不符: %+v", gp)
	}
	if f.pending.insertCalls != 0 {
		t.Error("成功路径不应写滞留记录")
	}
	if f.auditor.action != "billing.mix_payment.pay" {
		t.Errorf("审计动作 = %q", f.auditor.action)
	}
}

// TestMixPayDeductUsesLockedInvoiceID **血缘回归**：预扣的账单 ID 必须来自
// 锁内读到的账单快照（inv.ID），不是请求参数。
//
// 用一个「请求号 → 另一张账单」的仓储把两者区分开：实现若透传 req.InvoiceID，
// 台账与消费映射就会挂在调用方给的号上，而实际校验归属/金额的是另一张账单，
// 事后按账单追查资金来源时必然对不上。
func TestMixPayDeductUsesLockedInvoiceID(t *testing.T) {
	inv := mpInvoice()
	inv.ID = 55
	f := newMPFixture(t, inv)
	shifted := &mpShiftedInvoices{inner: newMPInvoices(inv), requestedID: 1, actualID: 55}
	svc, err := NewMixPaymentService(shifted, f.balance, f.gateway, f.pending, f.locks, f.auditor, f.tx)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Pay(context.Background(), validMixReq()); err != nil {
		t.Fatalf("Pay: %v", err)
	}
	if f.balance.lastInvoice != 55 {
		t.Fatalf("预扣账单 ID = %d，期望 55（必须取锁内快照 inv.ID）", f.balance.lastInvoice)
	}
}

// mpShiftedInvoices 把指定请求 ID 解析成另一张账单（主键不同）。
type mpShiftedInvoices struct {
	inner       *mpInvoices
	requestedID uint64
	actualID    uint64
}

func (m *mpShiftedInvoices) Get(ctx context.Context, id uint64) (*Invoice, error) {
	if id == m.requestedID {
		return m.inner.Get(ctx, m.actualID)
	}
	return m.inner.Get(ctx, id)
}

// GetForUpdate 保持与 Get 相同的「请求 ID 解析成另一张账单」语义：
// 本用例要验证的正是**扣款血缘取自锁内读到的 inv.ID**，行锁读必须走同一条路径，
// 否则替身行为与真实适配器分叉，用例就失去了回归价值。
func (m *mpShiftedInvoices) GetForUpdate(ctx context.Context, id uint64) (*Invoice, error) {
	return m.Get(ctx, id)
}

func (m *mpShiftedInvoices) ListByUser(ctx context.Context, userID uint64, _ string, _ bool, limit, offset int32) ([]Invoice, error) {
	return m.inner.ListByUser(ctx, userID, "", true, limit, offset)
}

func (m *mpShiftedInvoices) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	return m.inner.CountByUser(ctx, userID)
}

func (m *mpShiftedInvoices) ListByOrder(ctx context.Context, orderID uint64) ([]Invoice, error) {
	return m.inner.ListByOrder(ctx, orderID)
}

func (m *mpShiftedInvoices) ListRequiringRefund(ctx context.Context, limit int32) ([]Invoice, error) {
	return m.inner.ListRequiringRefund(ctx, limit)
}

// TestMixPayRejectsSnapshottedZeroInvoiceID 快照缺主键时不得预扣。
func TestMixPayRejectsSnapshottedZeroInvoiceID(t *testing.T) {
	inv := mpInvoice()
	inv.ID = 0
	f := newMPFixture(t, mpInvoice())
	// 请求号 1 能查到该账单，但仓储对象本身没有主键。
	f.repo.items[1] = inv

	if err := mustPayErr(t, f, validMixReq()); err == nil {
		t.Fatal("快照缺主键必须拒绝混合支付")
	}
	if f.balance.deductCalls != 0 || f.gateway.calls != 0 {
		t.Fatal("拒绝路径不得扣余额或建网关单")
	}
}

// TestMixPayDeductSeesActiveTx **FIN-TX-2 回归**：预扣必须在事务内。
//
// 真实 BalanceBridge 在无事务时会被 ApplyDeltaWithLock 拒绝（PLT_INTERNAL），
// 混合支付每次都在扣款前失败。断言 TxRunner 被调用且 Deduct 收到事务作用域。
func TestMixPayDeductSeesActiveTx(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	if _, err := f.svc.Pay(context.Background(), validMixReq()); err != nil {
		t.Fatalf("Pay: %v", err)
	}
	if f.tx.calls != 1 {
		t.Fatalf("TxRunner 应被调用 1 次，实际 %d", f.tx.calls)
	}
	if !f.balance.deductSawTx {
		t.Fatal("Deduct 收到的 ctx 无事务作用域：真实桥接会 500（FIN-TX-2）")
	}
	if f.locks.calls != 1 {
		t.Errorf("账单锁应被调用 1 次，实际 %d", f.locks.calls)
	}
}

// TestMixPayGatewayFailureRestoreUsesTx 回补同样要在事务内，否则补偿路径永远失败。
func TestMixPayGatewayFailureRestoreUsesTx(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	f.gateway.err = errors.New("网关超时")

	err := mustPayErr(t, f, validMixReq())
	if err == nil {
		t.Fatal("网关失败必须报错")
	}
	if f.balance.restoreCalls != 1 {
		t.Fatalf("应回补 1 次，实际 %d", f.balance.restoreCalls)
	}
	if !f.balance.restoreSawTx {
		t.Fatal("Restore 收到的 ctx 无事务作用域：真实桥接会 500，补偿路径失效")
	}
}

func TestMixPayCurrencyDefaultsToCNY(t *testing.T) {
	inv := mpInvoice()
	inv.Currency = ""
	f := newMPFixture(t, inv)
	if _, err := f.svc.Pay(context.Background(), validMixReq()); err != nil {
		t.Fatal(err)
	}
	if f.gateway.gotPayment.Currency != "CNY" {
		t.Errorf("空币种应兜底 CNY，实际 %q", f.gateway.gotPayment.Currency)
	}
}

// ── C-BIL-009：失败必须对称回补 ──

func TestMixPayDeductFailureLeavesNoHalfState(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	boom := errors.New("FIN_INSUFFICIENT_BALANCE")
	f.balance.deductErr = boom

	err := mustPayErr(t, f, validMixReq())
	if !errors.Is(err, boom) {
		t.Fatalf("余额不足错误必须透传（保留下游错误码），实际 %v", err)
	}
	if f.gateway.calls != 0 {
		t.Fatal("余额扣减失败时不得创建网关单（不留半成品）")
	}
	if f.balance.restoreCalls != 0 {
		t.Fatal("余额根本没扣成功，不应调用回补")
	}
	if f.pending.insertCalls != 0 {
		t.Fatal("无预扣就不存在滞留回补")
	}
}

func TestMixPayGatewayFailureRestoresBalance(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	boom := errors.New("网关超时")
	f.gateway.err = boom

	err := mustPayErr(t, f, validMixReq())
	if !errors.Is(err, boom) {
		t.Fatalf("原始错误必须保留，实际 %v", err)
	}
	if f.balance.restoreCalls != 1 {
		t.Fatalf("失败必须回补余额，实际回补 %d 次", f.balance.restoreCalls)
	}
	if f.balance.lastAmount != 3000 {
		t.Errorf("回补金额 = %d，期望 3000", f.balance.lastAmount)
	}
	// 回补必须回到**同一个用户**：补给别人等于把预扣的钱送出去，
	// 而账面「已回补」看起来完全正常（审计 TEST-FAKE-1 的 C-BIL-005 补偿语义）。
	if f.balance.lastUser != mpUserID {
		t.Errorf("回补用户 = %d，期望 %d（回补给错用户会静默丢钱）",
			f.balance.lastUser, mpUserID)
	}
	// 回补必须使用 Deduct 返回的同一个 ref，否则补到的不是那笔扣减。
	if want := "ref-" + mixDeductKey(1, "mix-ik-0001"); f.balance.lastRef != want {
		t.Errorf("回补 ref = %q，期望 %q", f.balance.lastRef, want)
	}
	if f.pending.insertCalls != 0 {
		t.Fatal("回补成功不应写滞留记录")
	}
}

func TestMixPayGatewayFailureAndRestoreFailureRecordsPending(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	f.gateway.err = errors.New("网关超时")
	f.balance.restoreErr = errors.New("finance 不可用")

	err := mustPayErr(t, f, validMixReq())
	if err == nil {
		t.Fatal("回补失败必须报错")
	}
	if f.pending.insertCalls != 1 {
		t.Fatalf("回补失败必须写滞留记录，实际 %d 次", f.pending.insertCalls)
	}
	pr := f.pending.items[0]
	if pr.InvoiceID != 1 || pr.UserID != mpUserID || pr.AmountCents != 3000 || pr.Ref == "" {
		t.Errorf("滞留记录字段不符: %+v", pr)
	}
	if !strings.Contains(pr.LastError, "网关超时") || !strings.Contains(pr.LastError, "finance 不可用") {
		t.Errorf("滞留记录应同时保留两侧原因，实际 %q", pr.LastError)
	}
	if f.auditor.action != "billing.mix_payment.restore_pending" {
		t.Errorf("审计动作 = %q", f.auditor.action)
	}
}

func TestMixPayPendingInsertFailureIsSurfaced(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	f.gateway.err = errors.New("网关超时")
	f.balance.restoreErr = errors.New("finance 不可用")
	f.pending.insertErr = errors.New("DB 不可用")

	err := mustPayErr(t, f, validMixReq())
	if !strings.Contains(err.Error(), "需立即人工核对") {
		t.Fatalf("滞留记录也写不进时必须明确要求人工核对，实际 %v", err)
	}
}

func TestMixPayGatewayWithoutPaymentIDIsFailure(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	f.gateway.paymentID = 0 // 实现违约：没有支付单号无法对账

	err := mustPayErr(t, f, validMixReq())
	if err == nil {
		t.Fatal("网关未返回单号必须按失败处理")
	}
	if f.balance.restoreCalls != 1 {
		t.Fatal("网关未返回单号应按失败处理并回补余额")
	}
}

func TestMixPayDeductReturnsEmptyRef(t *testing.T) {
	// Deduct 成功但返回空流水号 = 依赖方违约，无法自动回补 → 必须落滞留记录。
	// 用一个直接返回空 ref 的替身而非覆盖字段，避免歧义。
	f := newMPFixture(t, mpInvoice())
	empty := &emptyRefBalance{}
	svc, err := NewMixPaymentService(f.repo, empty, f.gateway, f.pending, f.locks, f.auditor, f.tx)
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc
	f.gateway.err = errors.New("网关超时")

	err = mustPayErr(t, f, validMixReq())
	if err == nil {
		t.Fatal("无 ref 时网关失败必须报错")
	}
	if empty.restoreCalls != 0 {
		t.Fatal("没有 ref 不应调用 Restore")
	}
	if f.pending.insertCalls != 1 {
		t.Fatal("无 ref 时必须落滞留记录供人工核对")
	}
	if !strings.Contains(f.pending.items[0].LastError, "未返回流水号") {
		t.Errorf("原因应说明依赖方违约，实际 %q", f.pending.items[0].LastError)
	}
}

// emptyRefBalance 模拟 Deduct 成功但返回空 ref 的违约实现。
type emptyRefBalance struct {
	restoreCalls int
}

func (b *emptyRefBalance) Deduct(context.Context, uint64, uint64, int64, string) (string, error) {
	return "", nil
}

func (b *emptyRefBalance) Restore(context.Context, uint64, int64, string) error {
	b.restoreCalls++
	return nil
}

func TestMixPayAuditorFailureIsSurfaced(t *testing.T) {
	f := newMPFixture(t, mpInvoice())
	f.auditor.err = errors.New("审计库只读")
	_, err := f.svc.Pay(context.Background(), validMixReq())
	if err == nil || !strings.Contains(err.Error(), "审计写入失败") {
		t.Fatalf("资金动作已发生后审计失败必须报错，实际 %v", err)
	}
	// 资金动作不因审计失败而回滚：网关单已创建。
	if f.gateway.calls != 1 {
		t.Errorf("网关调用 %d 次，期望 1", f.gateway.calls)
	}
}

// ── C-BIL-009b：滞留回补可枚举 + 可重放 ──

func TestListPendingReturnsEmptySlice(t *testing.T) {
	f := newMPFixture(t, nil)
	list, err := f.svc.ListPending(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if list == nil {
		t.Fatal("空结果必须返回空切片而非 nil（前端按 [] 序列化）")
	}
	if len(list) != 0 {
		t.Errorf("应为空，实际 %d 条", len(list))
	}
	if f.pending.listLimit != defaultPendingRestoreLimit {
		t.Errorf("limit 未归一化为默认值: %d", f.pending.listLimit)
	}
}

func TestListPendingClampsLimit(t *testing.T) {
	f := newMPFixture(t, nil)
	if _, err := f.svc.ListPending(context.Background(), 10000); err != nil {
		t.Fatal(err)
	}
	if f.pending.listLimit != MaxPageSize {
		t.Errorf("limit = %d，期望上限 %d", f.pending.listLimit, MaxPageSize)
	}
	if _, err := f.svc.ListPending(context.Background(), -5); err != nil {
		t.Fatal(err)
	}
	if f.pending.listLimit != defaultPendingRestoreLimit {
		t.Errorf("负 limit 应归一化为默认值，实际 %d", f.pending.listLimit)
	}
}

func TestListPendingErrorWrapped(t *testing.T) {
	f := newMPFixture(t, nil)
	boom := errors.New("DB 挂")
	f.pending.listErr = boom
	if _, err := f.svc.ListPending(context.Background(), 10); !errors.Is(err, boom) {
		t.Fatalf("应包装并保留原因，实际 %v", err)
	}
}

func TestReplayPendingSuccess(t *testing.T) {
	f := newMPFixture(t, nil)
	f.pending = newMPPending(
		PendingRestore{ID: 7, InvoiceID: 1, UserID: mpUserID, AmountCents: 3000, Ref: "ref-a"},
	)
	// 重建服务以使用新的 pending 替身。
	svc, err := NewMixPaymentService(f.repo, f.balance, f.gateway, f.pending, f.locks, f.auditor, f.tx)
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc

	res, err := svc.ReplayPending(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Attempted != 1 || res.Replayed != 1 || res.Failed != 0 {
		t.Fatalf("摘要不符: %+v", res)
	}
	if f.balance.restoreCalls != 1 || f.balance.lastAmount != 3000 || f.balance.lastRef != "ref-a" {
		t.Errorf("重放必须按原 ref 回补: calls=%d amount=%d ref=%q",
			f.balance.restoreCalls, f.balance.lastAmount, f.balance.lastRef)
	}
	if len(f.pending.marked) != 1 || f.pending.marked[0] != 7 {
		t.Errorf("必须闭环标记原始记录，实际 %v", f.pending.marked)
	}
	if f.auditor.action != "billing.mix_payment.replay_restore" {
		t.Errorf("审计动作 = %q", f.auditor.action)
	}
}

func TestReplayPendingContinuesAfterFailure(t *testing.T) {
	// 单条失败绝不能中止整批（旧系统 E-14：一条坏记录会堵住后面所有滞留资金）。
	f := newMPFixture(t, nil)
	f.pending = newMPPending(
		PendingRestore{ID: 1, InvoiceID: 1, UserID: mpUserID, AmountCents: 3000, Ref: "ref-a"},
		PendingRestore{ID: 2, InvoiceID: 2, UserID: mpUserID, AmountCents: 4000, Ref: "ref-b"},
	)
	f.balance.restoreErr = errors.New("finance 不可用")
	svc, err := NewMixPaymentService(f.repo, f.balance, f.gateway, f.pending, f.locks, f.auditor, f.tx)
	if err != nil {
		t.Fatal(err)
	}

	res, err := svc.ReplayPending(context.Background(), 10)
	if err != nil {
		t.Fatalf("批次错误不应因单条失败而返回: %v", err)
	}
	if res.Attempted != 2 || res.Failed != 2 || res.Replayed != 0 {
		t.Fatalf("摘要不符: %+v", res)
	}
	if f.balance.restoreCalls != 2 {
		t.Errorf("必须继续处理后续记录，实际回补 %d 次", f.balance.restoreCalls)
	}
	if len(f.pending.recorded) != 2 {
		t.Errorf("每条失败都必须回写原因，实际 %v", f.pending.recorded)
	}
}

func TestReplayPendingRejectsInvalidRecordWithoutTouchingBalance(t *testing.T) {
	cases := map[string]PendingRestore{
		"userID 为 0": {ID: 1, InvoiceID: 1, UserID: 0, AmountCents: 100, Ref: "ref-a"},
		"金额为 0":      {ID: 1, InvoiceID: 1, UserID: mpUserID, AmountCents: 0, Ref: "ref-a"},
		"金额为负":       {ID: 1, InvoiceID: 1, UserID: mpUserID, AmountCents: -1, Ref: "ref-a"},
		"ref 为空":     {ID: 1, InvoiceID: 1, UserID: mpUserID, AmountCents: 100},
	}
	for name, item := range cases {
		f := newMPFixture(t, nil)
		f.pending = newMPPending(item)
		svc, err := NewMixPaymentService(f.repo, f.balance, f.gateway, f.pending, f.locks, f.auditor, f.tx)
		if err != nil {
			t.Fatal(err)
		}
		res, err := svc.ReplayPending(context.Background(), 10)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Failed != 1 {
			t.Errorf("%s: 应计为失败，实际 %+v", name, res)
		}
		if f.balance.restoreCalls != 0 {
			t.Errorf("%s: 非法记录不得调用 Restore（会补错钱）", name)
		}
		if _, ok := f.pending.recorded[1]; !ok {
			t.Errorf("%s: 必须回写非法原因", name)
		}
	}
}

func TestReplayPendingMarkFailureIsCountedAndRecorded(t *testing.T) {
	f := newMPFixture(t, nil)
	f.pending = newMPPending(
		PendingRestore{ID: 3, InvoiceID: 1, UserID: mpUserID, AmountCents: 3000, Ref: "ref-a"},
	)
	f.pending.markErr = errors.New("DB 只读")
	svc, err := NewMixPaymentService(f.repo, f.balance, f.gateway, f.pending, f.locks, f.auditor, f.tx)
	if err != nil {
		t.Fatal(err)
	}

	res, err := svc.ReplayPending(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Replayed != 0 || res.Failed != 1 {
		t.Fatalf("标记闭环失败必须如实计为失败（下次会重放），实际 %+v", res)
	}
	if !strings.Contains(f.pending.recorded[3], "标记闭环失败") {
		t.Errorf("必须回写标记失败原因，实际 %q", f.pending.recorded[3])
	}
}

func TestReplayPendingRecordErrorFailureBecomesWarning(t *testing.T) {
	f := newMPFixture(t, nil)
	f.pending = newMPPending(
		PendingRestore{ID: 4, InvoiceID: 1, UserID: mpUserID, AmountCents: 3000, Ref: "ref-a"},
	)
	f.balance.restoreErr = errors.New("finance 不可用")
	f.pending.recordErr = errors.New("DB 只读")
	svc, err := NewMixPaymentService(f.repo, f.balance, f.gateway, f.pending, f.locks, f.auditor, f.tx)
	if err != nil {
		t.Fatal(err)
	}

	res, err := svc.ReplayPending(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("错误回写失败必须进 Warnings 供告警")
	}
	if res.Failed != 1 {
		t.Errorf("仍应计为失败，实际 %+v", res)
	}
}

func TestReplayPendingAuditorFailureIsWarning(t *testing.T) {
	f := newMPFixture(t, nil)
	f.pending = newMPPending(
		PendingRestore{ID: 5, InvoiceID: 1, UserID: mpUserID, AmountCents: 3000, Ref: "ref-a"},
	)
	f.auditor.err = errors.New("审计库只读")
	svc, err := NewMixPaymentService(f.repo, f.balance, f.gateway, f.pending, f.locks, f.auditor, f.tx)
	if err != nil {
		t.Fatal(err)
	}

	res, err := svc.ReplayPending(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	// 钱已回补，不能因为审计失败把它算成「未回补」——否则会重复重放。
	if res.Replayed != 1 {
		t.Errorf("回补成功应计为 Replayed，实际 %+v", res)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("审计失败必须进 Warnings，实际 %v", res.Warnings)
	}
}

func TestReplayPendingListError(t *testing.T) {
	f := newMPFixture(t, nil)
	boom := errors.New("DB 挂")
	f.pending.listErr = boom
	if _, err := f.svc.ReplayPending(context.Background(), 10); !errors.Is(err, boom) {
		t.Fatalf("列表读不出来必须返回错误（应告警），实际 %v", err)
	}
}

func TestReplayPendingNormalizesLimit(t *testing.T) {
	f := newMPFixture(t, nil)
	if _, err := f.svc.ReplayPending(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if f.pending.listLimit != defaultPendingRestoreLimit {
		t.Errorf("limit = %d，期望默认 %d", f.pending.listLimit, defaultPendingRestoreLimit)
	}
	if _, err := f.svc.ReplayPending(context.Background(), 9999); err != nil {
		t.Fatal(err)
	}
	if f.pending.listLimit != MaxPageSize {
		t.Errorf("limit = %d，期望上限 %d", f.pending.listLimit, MaxPageSize)
	}
}

func TestMixDeductKeyIsScopedByInvoice(t *testing.T) {
	// 同一幂等键落到不同账单必须是不同扣款键，否则 finance 会把两次业务动作
	// 判成同一次重放，第二张账单的余额就扣不下来了。
	if mixDeductKey(1, "k") == mixDeductKey(2, "k") {
		t.Fatal("扣款幂等键必须带账单维度")
	}
	if want := mixDeductKey(1, "k"); want != "mix:balance:1:k" {
		t.Fatalf("扣款幂等键格式不符: %q", want)
	}
}
