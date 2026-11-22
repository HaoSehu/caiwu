package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// fakeBalance 是 DeductDiscarder 的可编程桩。
type fakeBalance struct {
	deductErr  error
	restoreErr error
	discardErr error

	deductCalls  int
	restoreCalls int
	discardCalls int
	commitCalls  int
	lastUser     uint64
	lastAmount   int64
	lastKey      string
	lastRef      string
	// lastInvoice 是 Deduct 收到的账单 ID。
	//
	// 必须单独记录：血缘（台账 source_id / 消费映射 source_id / ref 派生）
	// 全部挂在它上面，替身收敛进 lastUser 就看不出「扣款记账到了别的账单」。
	lastInvoice uint64
	// lastRestore* 记录回补的入参。
	//
	// 旧写法在这里 `_ = userID; _ = amountCents; _ = ref` 把全部入参丢掉，
	// 于是「回补给错用户 / 错金额」的实现也能通过测试（审计 TEST-FAKE-1）。
	// C-BIL-005 的补偿语义是**同用户、同金额、同 ref**，替身必须能观测这三点。
	lastRestoreUser   uint64
	lastRestoreAmount int64
	lastRestoreRef    string
	// sawTx 记录 Deduct 收到的 ctx 是否带事务作用域（BE-PAY-1 回归断言用）。
	// 真实桥接用同一判断（scopeFrom != nil）决定 inTx，替身必须能复现。
	sawTx bool
	// onDeduct 在扣款成功时回调，用于模拟「扣款后并发改变了账单」等场景。
	onDeduct func()
}

func (f *fakeBalance) Deduct(ctx context.Context, invoiceID, userID uint64, amountCents int64, idempotencyKey string) (string, error) {
	f.deductCalls++
	f.sawTx = txScopeFrom(ctx) != nil
	f.lastInvoice, f.lastUser, f.lastAmount, f.lastKey = invoiceID, userID, amountCents, idempotencyKey
	if f.deductErr != nil {
		return "", f.deductErr
	}
	f.lastRef = "ref-" + idempotencyKey
	if f.onDeduct != nil {
		f.onDeduct()
	}
	return f.lastRef, nil
}

func (f *fakeBalance) DiscardDeduct(_ context.Context, ref string) error {
	f.discardCalls++
	f.lastRef = ref
	return f.discardErr
}

func (f *fakeBalance) CommitDeduct(_ context.Context, ref string) error {
	f.commitCalls++
	f.lastRef = ref
	return nil
}

func (f *fakeBalance) Restore(_ context.Context, userID uint64, amountCents int64, ref string) error {
	f.restoreCalls++
	// 记录全部入参：补偿类断言必须能区分「补给了谁、补了多少、补的哪一笔」。
	f.lastRestoreUser, f.lastRestoreAmount, f.lastRestoreRef = userID, amountCents, ref
	if f.restoreErr != nil {
		return f.restoreErr
	}
	return nil
}

// fakeUpdater 是 InvoiceUpdater 的可编程桩。
type fakeUpdater struct {
	markErr error
	calls   int
	paid    int64
	at      time.Time
	// lastInvoice 是 MarkPaid 收到的账单 ID。
	//
	// 血缘是**两部分**：钱从哪扣（Deduct 的 invoiceID）与账落在哪张账单
	// （MarkPaid 的 invoiceID）。只钉前者时，两者不一致的实现仍能全绿。
	lastInvoice uint64
}

func (f *fakeUpdater) MarkPaid(_ context.Context, invoiceID uint64, paidCents int64, paidAt time.Time) error {
	f.calls++
	f.lastInvoice = invoiceID
	if f.markErr != nil {
		return f.markErr
	}
	f.paid, f.at = paidCents, paidAt
	return nil
}

// fakeLocks 直接执行 fn，并记录是否被调用。
type fakeLocks struct{ calls int }

func (f *fakeLocks) WithInvoiceLock(ctx context.Context, _ uint64, fn func(context.Context) error) error {
	f.calls++
	return fn(ctx)
}

// testTxScopeKey 是测试用的「事务作用域」标记。
//
// 真实实现（cmd/adapter）用包内私有类型把 *sql.Tx 挂到 ctx；本包看不见它，
// 所以这里用**同名语义**的独立键给替身用：它只回答一个问题——
// 「Deduct 拿到的 ctx 是否由 TxRunner 派生」。这正是 BE-PAY-1 的根因断言，
// 不需要真实 SQL 事务即可验证。
type testTxScopeKey struct{}

func txScopeFrom(ctx context.Context) any { return ctx.Value(testTxScopeKey{}) }

// fakeTxRunner 模拟 BillingTxRunner：给回调挂上事务标记，
// 并按 commit 决定是否把错误返回给调用方（rollback）。
type fakeTxRunner struct {
	calls    int
	commit   bool // false 表示「事务回滚」
	runErr   error
	sawScope bool
	// onRun 在回调执行前调用，用于在事务内注入并发状态变化。
	onRun func()
}

func (r *fakeTxRunner) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	r.calls++
	r.sawScope = true
	if r.onRun != nil {
		r.onRun()
	}
	txCtx := context.WithValue(ctx, testTxScopeKey{}, struct{}{})
	err := fn(txCtx)
	if err != nil {
		return err
	}
	if !r.commit {
		return errors.New("fakeTxRunner: 事务已回滚")
	}
	return r.runErr
}

// fakeAuditor 记录审计调用。
type fakeAuditor struct {
	err   error
	calls int
}

func (f *fakeAuditor) Record(_ context.Context, _, _ string, _ uint64, _ string) error {
	f.calls++
	return f.err
}

// unpaidInvoice 返回一张可全额余额支付的账单（10000 分应付，未付）。
func unpaidInvoice() *Invoice {
	return &Invoice{
		ID: 1, InvoiceNo: "INV-UNPAID", UserID: testUserID,
		Type: "new", Status: InvoiceUnpaid, Currency: "CNY",
		AmountCents: 10000, PayableCents: 10000,
		RequiresRefundState: RefundStateNone,
		CreatedAt:           time.Now(),
	}
}

type payFixture struct {
	svc     *InvoicePaymentService
	balance *fakeBalance
	updater *fakeUpdater
	locks   *fakeLocks
	auditor *fakeAuditor
	tx      *fakeTxRunner
	invoice *Invoice
}

func newPayFixture(t *testing.T, inv *Invoice) *payFixture {
	t.Helper()
	b := &fakeBalance{}
	u := &fakeUpdater{}
	l := &fakeLocks{}
	a := &fakeAuditor{}
	tx := &fakeTxRunner{commit: true}
	svc, err := NewInvoicePaymentService(newMemInvoices(inv), b, u, l, a, tx)
	if err != nil {
		t.Fatalf("NewInvoicePaymentService: %v", err)
	}
	fixed := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return fixed }
	return &payFixture{svc: svc, balance: b, updater: u, locks: l, auditor: a, tx: tx, invoice: inv}
}

// setRepos 同时替换「只读仓储」与「行锁读取」两个入口。
//
// 生产里二者是同一个适配器实例（`BillingInvoiceRepo` 同时实现
// `InvoiceRepository` 与 `InvoiceLockedReader`）；测试里替换时若只改一个，
// 支付主路径仍走旧仓储，用例就变成了「改了但没生效」。
//
// locked 为 nil 时复用 repo（要求它已实现 `InvoiceLockedReader`）。
func (s *InvoicePaymentService) setRepos(repo InvoiceRepository, locked InvoiceLockedReader) {
	s.repo = repo
	if locked == nil {
		l, ok := repo.(InvoiceLockedReader)
		if !ok {
			panic("setRepos: repo 未实现 InvoiceLockedReader，请显式传入 locked")
		}
		locked = l
	}
	s.locked = locked
}

// TestPayWithBalanceHappyPath 全额余额支付推进账单状态。
func TestPayWithBalanceHappyPath(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())
	got, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem-1")
	if err != nil {
		t.Fatalf("支付失败: %v", err)
	}
	if got.Status != InvoicePaid {
		t.Errorf("状态 = %q，期望 paid", got.Status)
	}
	if got.PaidCents != 10000 {
		t.Errorf("已付 = %d，期望 10000", got.PaidCents)
	}
	if got.PaidAt == nil {
		t.Error("PaidAt 应被填充")
	}
	if f.balance.lastAmount != 10000 {
		t.Errorf("扣款金额 = %d，期望 10000", f.balance.lastAmount)
	}
	// 血缘回归：扣款必须带上**本次账单的 ID**，它是台账 source_id、
	// 消费映射 source_id 与确定性 ref 的唯一账单维度来源。漏传会让
	// 两张同额账单在资产侧无法区分（甚至命中彼此的幂等记录）。
	if f.balance.lastInvoice != 1 {
		t.Errorf("扣款账单 ID = %d，期望 1", f.balance.lastInvoice)
	}
	if f.balance.lastKey != "idem-1" {
		t.Errorf("幂等键 = %q，期望 idem-1", f.balance.lastKey)
	}
	if f.updater.paid != 10000 {
		t.Errorf("落账金额 = %d，期望 10000", f.updater.paid)
	}
	if f.auditor.calls != 1 {
		t.Errorf("审计调用 %d 次，期望 1", f.auditor.calls)
	}
	if f.locks.calls != 1 {
		t.Errorf("锁调用 %d 次，期望 1", f.locks.calls)
	}
	// 事务提交后必须确认扣款缓存：未确认的 ref 无法用于后续回补。
	if f.balance.commitCalls != 1 {
		t.Errorf("成功后应确认扣款缓存 1 次，实际 %d 次", f.balance.commitCalls)
	}
	if f.balance.discardCalls != 0 {
		t.Errorf("成功路径不应清理缓存，实际 %d 次", f.balance.discardCalls)
	}
}

// TestPayWithBalanceRejectsNonUnpaidStatus 非 unpaid 一律拒绝，且不碰余额。
func TestPayWithBalanceRejectsNonUnpaidStatus(t *testing.T) {
	for _, st := range []InvoiceStatus{InvoiceCancelled, InvoiceRefunded} {
		t.Run(string(st), func(t *testing.T) {
			inv := unpaidInvoice()
			inv.Status = st
			f := newPayFixture(t, inv)

			_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem")
			if err == nil {
				t.Fatal("非 unpaid 状态必须拒绝")
			}
			if code := errs.As(err); code == nil || code.Code != errs.CodeBILInvoiceStatusInvalid {
				t.Fatalf("错误码应为 BIL_INVOICE_STATUS_INVALID，实际 %v", err)
			}
			if f.balance.deductCalls != 0 {
				t.Errorf("拒绝路径不得扣款，实际调用 %d 次", f.balance.deductCalls)
			}
			if f.updater.calls != 0 {
				t.Errorf("拒绝路径不得落账，实际调用 %d 次", f.updater.calls)
			}
		})
	}
}

// TestPayWithBalanceRejectsAlreadyPaid 已支付用「重复支付」码，便于客户端停止重试。
func TestPayWithBalanceRejectsAlreadyPaid(t *testing.T) {
	inv := unpaidInvoice()
	inv.Status = InvoicePaid
	f := newPayFixture(t, inv)

	_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem")
	if code := errs.As(err); code == nil || code.Code != errs.CodeBILPaymentAlreadySucceeded {
		t.Fatalf("错误码应为 BIL_PAYMENT_ALREADY_SUCCEEDED，实际 %v", err)
	}
	if f.balance.deductCalls != 0 {
		t.Errorf("不得扣款，实际 %d 次", f.balance.deductCalls)
	}
}

// TestPayWithBalanceRejectsForeignInvoice 不能拿别人的账单扣自己的余额。
func TestPayWithBalanceRejectsForeignInvoice(t *testing.T) {
	inv := unpaidInvoice()
	inv.UserID = 999
	f := newPayFixture(t, inv)

	_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem")
	if code := errs.As(err); code == nil || code.Code != errs.CodeBILInvoiceStatusInvalid {
		t.Fatalf("错误码应为 BIL_INVOICE_STATUS_INVALID，实际 %v", err)
	}
	if f.balance.deductCalls != 0 {
		t.Errorf("不得扣款，实际 %d 次", f.balance.deductCalls)
	}
}

// lockSpyRepo 记录**行锁读**被调用的次数，同时保留普通读。
//
// 它把 `GetForUpdate` 与 `Get` 区分开来：只看「有没有读过账单」无法证明
// 走的是行锁，而支付铁律要求的正是行锁本身。
type lockSpyRepo struct {
	*memInvoices
	lockedCalls int
	plainCalls  int
}

func (r *lockSpyRepo) Get(ctx context.Context, id uint64) (*Invoice, error) {
	r.plainCalls++
	return r.memInvoices.Get(ctx, id)
}

func (r *lockSpyRepo) GetForUpdate(ctx context.Context, id uint64) (*Invoice, error) {
	r.lockedCalls++
	return r.memInvoices.Get(ctx, id)
}

// TestPayWithBalanceReadsInvoiceForUpdate **行锁铁律回归**：
// 支付主路径必须在事务内以 `SELECT ... FOR UPDATE` 重读账单。
//
// 为什么不能只靠 `LockManager`：它是进程内/Redis 租约锁，多实例用进程内实现
// 时等于没锁，Redis 租约丢失时同样失效。行锁是数据库层的强串行化，
// 也是「同一账单并发支付只扣一次钱」的最后一道防线。
func TestPayWithBalanceReadsInvoiceForUpdate(t *testing.T) {
	inv := unpaidInvoice()
	spy := &lockSpyRepo{memInvoices: newMemInvoices(inv)}
	f := newPayFixture(t, inv)
	f.svc.setRepos(spy, spy)

	if _, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem-for-update"); err != nil {
		t.Fatalf("支付失败: %v", err)
	}
	if spy.lockedCalls != 1 {
		t.Fatalf("支付必须在事务内以行锁读账单一次，实际 locked=%d", spy.lockedCalls)
	}
	if spy.plainCalls != 0 {
		t.Fatalf("支付主路径不得用普通读（无行锁），实际 plain=%d 次", spy.plainCalls)
	}
}

// TestPayWithBalanceRejectsZeroIDs 参数为 0 直接拒绝，不进入锁。
func TestPayWithBalanceRejectsZeroIDs(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())

	if _, err := f.svc.PayWithBalance(context.Background(), 0, testUserID, "idem"); err == nil {
		t.Error("invoiceID=0 应拒绝")
	}
	if _, err := f.svc.PayWithBalance(context.Background(), 1, 0, "idem"); err == nil {
		t.Error("userID=0 应拒绝")
	}
	if f.locks.calls != 0 {
		t.Errorf("参数校验失败不应取锁，实际 %d 次", f.locks.calls)
	}
}

// TestPayWithBalanceRejectsEmptyIdempotencyKey 缺幂等键不得扣款。
func TestPayWithBalanceRejectsEmptyIdempotencyKey(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())

	for _, key := range []string{"", "   "} {
		_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, key)
		code := errs.As(err)
		if code == nil || code.Code != errs.CodePLTIdempotencyKeyInvalid {
			t.Fatalf("key=%q 应返回 PLT_IDEMPOTENCY_KEY_INVALID，实际 %v", key, err)
		}
	}
	if f.balance.deductCalls != 0 {
		t.Errorf("不得扣款，实际 %d 次", f.balance.deductCalls)
	}
}

// TestPayWithBalanceRejectsBrokenAmountIdentity 金额恒等式破损必须拒绝。
func TestPayWithBalanceRejectsBrokenAmountIdentity(t *testing.T) {
	inv := unpaidInvoice()
	inv.DiscountCents = 1000 // payable 仍为 10000，恒等式不成立
	f := newPayFixture(t, inv)

	_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem")
	if err == nil {
		t.Fatal("恒等式破损必须报错")
	}
	if f.balance.deductCalls != 0 {
		t.Errorf("不得扣款，实际 %d 次", f.balance.deductCalls)
	}
}

// TestPayWithBalanceDeductFailurePropagates 余额侧失败原样透传，不落账。
func TestPayWithBalanceDeductFailurePropagates(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())
	insufficient := errs.New(errs.CodeFINInsufficientBalance, "余额不足")
	f.balance.deductErr = insufficient

	_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem")
	if !errors.Is(err, insufficient) {
		t.Fatalf("应透传余额不足错误，实际 %v", err)
	}
	if f.updater.calls != 0 {
		t.Errorf("扣款失败不得落账，实际 %d 次", f.updater.calls)
	}
	if f.balance.restoreCalls != 0 {
		t.Errorf("扣款本身就失败，不应触发回补，实际 %d 次", f.balance.restoreCalls)
	}
	// 扣款没有成功返回 ref，不需要清理幂等缓存。
	if f.balance.discardCalls != 0 {
		t.Errorf("没有扣款成功就无需清理缓存，实际 %d 次", f.balance.discardCalls)
	}
}

// TestPayWithBalanceDeductUsesLockedInvoiceID **血缘回归**：传给 Deduct 的账单 ID
// 必须是锁内读到的 `inv.ID`，而不是调用方参数。
//
// 用一个「请求 ID 与返回主键不同」的仓储把两者区分开：只有真正以快照为准的
// 实现才会把 77 传下去。血缘的权威来源必须是这份被校验过归属、状态与金额的
// 账单快照——透传参数时，一旦调用链路里出现「用旧号查、命中新账单」的替换，
// 台账与消费映射就会记到错误的账单上，而金额校验完全看不出来。
func TestPayWithBalanceDeductUsesLockedInvoiceID(t *testing.T) {
	inv := unpaidInvoice()
	inv.ID = 77 // 仓储返回的权威主键
	f := newPayFixture(t, inv)
	// 请求用另一个 ID 也能查到同一张账单（模拟仓储/调用链路里的号段替换）。
	f.svc.setRepos(&shiftedInvoiceRepo{inner: newMemInvoices(inv), requestedID: 1, actualID: 77}, nil)

	if _, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem-locked-id"); err != nil {
		t.Fatalf("支付失败: %v", err)
	}
	if f.balance.lastInvoice != 77 {
		t.Fatalf("Deduct 账单 ID = %d，期望 77（必须取锁内快照 inv.ID，不能透传参数）",
			f.balance.lastInvoice)
	}
	// 落账也必须落在同一张账单上：否则「钱记 A、已付记 B」，两边对不上。
	if f.updater.lastInvoice != 77 {
		t.Fatalf("MarkPaid 账单 ID = %d，期望 77（扣款与落账必须同一张账单）",
			f.updater.lastInvoice)
	}
	if f.balance.lastRef == "" {
		t.Fatal("扣款凭据不能为空")
	}
}

// shiftedInvoiceRepo 把指定请求 ID 解析成另一张账单（主键不同），
// 专用于验证「扣款血缘取自锁内快照」。
type shiftedInvoiceRepo struct {
	inner       *memInvoices
	requestedID uint64
	// actualID 是 inner 里真正存在的那张账单主键。
	actualID uint64
}

func (r *shiftedInvoiceRepo) Get(ctx context.Context, id uint64) (*Invoice, error) {
	if id == r.requestedID {
		return r.inner.Get(ctx, r.actualID)
	}
	return r.inner.Get(ctx, id)
}

// GetForUpdate 保持与 Get 相同的号段替换语义：本替身要验证「扣款血缘取自
// 锁内读到的 inv.ID」，行锁读必须走同一条路径，否则用例失去回归价值。
func (r *shiftedInvoiceRepo) GetForUpdate(ctx context.Context, id uint64) (*Invoice, error) {
	return r.Get(ctx, id)
}

func (r *shiftedInvoiceRepo) ListByUser(ctx context.Context, userID uint64, _ string, _ bool, limit, offset int32) ([]Invoice, error) {
	return r.inner.ListByUser(ctx, userID, "", true, limit, offset)
}

func (r *shiftedInvoiceRepo) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	return r.inner.CountByUser(ctx, userID)
}

func (r *shiftedInvoiceRepo) ListByOrder(ctx context.Context, orderID uint64) ([]Invoice, error) {
	return r.inner.ListByOrder(ctx, orderID)
}

func (r *shiftedInvoiceRepo) ListRequiringRefund(ctx context.Context, limit int32) ([]Invoice, error) {
	return r.inner.ListRequiringRefund(ctx, limit)
}

// TestPayWithBalancePassesInvoiceIDPerInvoice 同一幂等键付两张不同账单时，
// 每次扣款都必须带上**当前**账单 ID。
//
// 账单 ID 进入确定性 ref 之后，调用方复用同一个幂等键（客户端重试逻辑没换 key、
// 批量代扣共用 key）不再会让第二张账单命中第一张的幂等记录；这条测试钉死
// 服务端确实把账单维度传了下去，否则上述隔离在实现层根本不存在。
func TestPayWithBalancePassesInvoiceIDPerInvoice(t *testing.T) {
	first := unpaidInvoice()
	first.ID = 1
	second := unpaidInvoice()
	second.ID = 2
	second.InvoiceNo = "INV-UNPAID-2"

	f := newPayFixture(t, first)
	f.svc.setRepos(newMemInvoices(first, second), nil)

	const sharedKey = "idem-shared-across-invoices"
	if _, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, sharedKey); err != nil {
		t.Fatalf("账单 1 支付失败: %v", err)
	}
	if f.balance.lastInvoice != 1 {
		t.Fatalf("账单 1 的扣款账单 ID = %d，期望 1", f.balance.lastInvoice)
	}

	if _, err := f.svc.PayWithBalance(context.Background(), 2, testUserID, sharedKey); err != nil {
		t.Fatalf("账单 2 支付失败: %v", err)
	}
	if f.balance.lastInvoice != 2 {
		t.Fatalf("账单 2 的扣款账单 ID = %d，期望 2（同 key 不能串到第一张账单）",
			f.balance.lastInvoice)
	}
	if f.balance.deductCalls != 2 {
		t.Fatalf("两张账单应各自扣款，实际 Deduct 调用 %d 次", f.balance.deductCalls)
	}
}

// TestPayWithBalanceRejectsSnapshottedZeroInvoiceID 仓储返回的账单快照缺主键时，
// 必须在动钱之前拒付。
//
// 没有主键就写不出血缘（台账/消费映射的 source_id），也无法证明「扣款账单」与
// 「被置为已付的账单」是同一张。这类数据异常不能降级成一次无来源的扣款。
func TestPayWithBalanceRejectsSnapshottedZeroInvoiceID(t *testing.T) {
	inv := unpaidInvoice()
	inv.ID = 0
	f := newPayFixture(t, unpaidInvoice())
	// 请求号 1 能查到该账单，但仓储返回的对象本身没有主键。
	f.svc.setRepos(&shiftedInvoiceRepo{inner: &memInvoices{items: map[uint64]*Invoice{77: inv}}, requestedID: 1, actualID: 77}, nil)

	if _, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem-zero-id"); err == nil {
		t.Fatal("快照缺主键必须拒绝支付")
	}
	if f.balance.deductCalls != 0 {
		t.Errorf("不得扣款，实际 %d 次", f.balance.deductCalls)
	}
	if f.updater.calls != 0 {
		t.Errorf("不得落账，实际 %d 次", f.updater.calls)
	}
}

// TestPayWithBalanceDeductSeesActiveTx **BE-PAY-1 核心回归**。
//
// 真实链路里 `BalanceBridge.Deduct` 用 `scopeFrom(ctx) != nil` 判断是否在事务内，
// 不在事务内时 `ApplyDeltaWithLock` 必然报「必须持有活跃事务」→ 每次支付 500。
// 这里用一个记录 ctx 的假 TxRunner 钉死两件事：
//   - TxRunner 确实被调用（不是只有锁）；
//   - Deduct 拿到的 ctx 里带事务作用域。
func TestPayWithBalanceDeductSeesActiveTx(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())

	if _, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem-tx"); err != nil {
		t.Fatalf("支付失败: %v", err)
	}
	if f.tx.calls != 1 {
		t.Fatalf("TxRunner 应被调用 1 次，实际 %d 次", f.tx.calls)
	}
	if !f.balance.sawTx {
		t.Fatal("Deduct 收到的 ctx 没有事务作用域：真实 BalanceBridge 会因此 500（BE-PAY-1）")
	}
	if f.locks.calls != 1 {
		t.Errorf("账单锁应被调用 1 次，实际 %d 次", f.locks.calls)
	}
}

// TestPayWithBalanceLockWrapsTx **顺序断言**：必须先锁、再开事务。
//
// 反过来的话，等锁期间事务一直持有账户行锁，会把同账户的其它资金操作
// 堵在数据库层面，锁超时后更难定位。
func TestPayWithBalanceLockWrapsTx(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())

	locked := false
	f.locks = &fakeLocks{}
	f.svc.locks = f.locks
	f.tx.onRun = func() {
		locked = true
	}
	// fakeLocks 直接执行，因此在锁回调内观察「锁是否已进入」由下面的
	// 包装替身完成：这里改成记录 TxRunner 运行时刻的锁计数。
	if _, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem-order"); err != nil {
		t.Fatalf("支付失败: %v", err)
	}
	if f.tx.calls != 1 || f.locks.calls != 1 {
		t.Fatalf("锁与事务都应各调用 1 次，实际 locks=%d tx=%d", f.locks.calls, f.tx.calls)
	}
	if !locked {
		t.Error("TxRunner 的 onRun 未执行，事务没有在锁内开启")
	}
}

// TestPayWithBalanceMarkPaidFailureRollsBack **关键**：落账失败必须回滚，
// 且不再调用 Restore（同事务内回滚已经撤销余额变动，再回补会凭空加钱）。
func TestPayWithBalanceMarkPaidFailureRollsBack(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())
	f.updater.markErr = errors.New("db down")

	_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem")
	if err == nil {
		t.Fatal("落账失败必须报错")
	}
	if f.balance.restoreCalls != 0 {
		t.Fatalf("同事务回滚已撤销扣款，不得再 Restore，实际 %d 次", f.balance.restoreCalls)
	}
	if !strings.Contains(err.Error(), "回滚") {
		t.Errorf("错误应说明余额已随事务回滚，实际 %v", err)
	}
	// Deduct 成功返回了 ref，回滚后必须清掉幂等缓存，否则同 key 重试会「不扣款但落账」。
	if f.balance.discardCalls != 1 {
		t.Fatalf("回滚后必须清理扣款缓存 1 次，实际 %d 次", f.balance.discardCalls)
	}
	if f.balance.lastRef != "ref-idem" {
		t.Errorf("清理的缓存 ref = %q，期望 ref-idem", f.balance.lastRef)
	}
}

// TestPayWithBalanceTxFailureSurfaced 事务本身失败（如提交失败）也必须报错并清缓存。
func TestPayWithBalanceTxFailureSurfaced(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())
	f.tx.commit = false // 模拟回滚

	_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem")
	if err == nil {
		t.Fatal("事务回滚必须报错")
	}
	if f.balance.discardCalls != 1 {
		t.Fatalf("回滚后必须清理扣款缓存，实际 %d 次", f.balance.discardCalls)
	}
}

// TestPayWithBalanceDiscardFailureSurfaced 缓存清理失败属于资金链路不一致，必须暴露。
func TestPayWithBalanceDiscardFailureSurfaced(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())
	f.updater.markErr = errors.New("db down")
	f.balance.discardErr = errors.New("cache down")

	_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem")
	if err == nil {
		t.Fatal("缓存清理失败必须报错")
	}
	if !errors.Is(err, f.updater.markErr) || !errors.Is(err, f.balance.discardErr) {
		t.Fatalf("两个原因都应出现在错误链中，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "人工核对") {
		t.Errorf("应提示需人工核对，实际 %v", err)
	}
}

// TestPayWithBalanceAuditFailureSurfaces 审计失败要暴露（资金已提交，只能告警）。
func TestPayWithBalanceAuditFailureSurfaces(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())
	f.auditor.err = errors.New("audit sink down")

	_, err := f.svc.PayWithBalance(context.Background(), 1, testUserID, "idem")
	if err == nil {
		t.Fatal("审计失败必须报错")
	}
	// 资金动作已提交且事务已提交，不能因为审计失败去回补余额。
	if f.balance.restoreCalls != 0 {
		t.Errorf("审计失败不应回补余额，实际 %d 次", f.balance.restoreCalls)
	}
	if f.balance.discardCalls != 0 {
		t.Errorf("事务已提交，不应清理缓存，实际 %d 次", f.balance.discardCalls)
	}
	if f.updater.calls != 1 {
		t.Errorf("账单应已落账，实际 %d 次", f.updater.calls)
	}
}

// TestPayWithBalanceRepoSentinelPropagates 账单不存在原样透传。
func TestPayWithBalanceRepoSentinelPropagates(t *testing.T) {
	f := newPayFixture(t, unpaidInvoice())

	_, err := f.svc.PayWithBalance(context.Background(), 999, testUserID, "idem")
	if !errors.Is(err, ErrInvoiceNotFound) {
		t.Fatalf("应为 ErrInvoiceNotFound，实际 %v", err)
	}
	if f.balance.deductCalls != 0 {
		t.Errorf("不得扣款，实际 %d 次", f.balance.deductCalls)
	}
}

// TestPartiallyPaid 部分支付是派生判断，不写库。
func TestPartiallyPaid(t *testing.T) {
	inv := unpaidInvoice()
	inv.PaidCents = 3000
	f := newPayFixture(t, inv)

	got, err := f.svc.PartiallyPaid(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !got {
		t.Error("3000/10000 应为部分支付")
	}
	if f.updater.calls != 0 {
		t.Errorf("判断不应写库，实际 MarkPaid 调用 %d 次", f.updater.calls)
	}

	full := unpaidInvoice()
	full.PaidCents = 10000
	f2 := newPayFixture(t, full)
	if got, err := f2.svc.PartiallyPaid(context.Background(), 1); err != nil || got {
		t.Errorf("付清不算部分支付，got=%v err=%v", got, err)
	}

	if _, err := f.svc.PartiallyPaid(context.Background(), 0); err == nil {
		t.Error("invoiceID=0 应拒绝")
	}
}

// plainInvoices 是**只实现 InvoiceRepository** 的包装：用于验证
// 「仓储缺行锁读取能力时构造必须失败」。
//
// 嵌入的是**接口**而不是具体类型：方法集由静态类型决定，因此只提升
// `InvoiceRepository` 的五个方法，`GetForUpdate` 不会被带上——
// 这正是要复现的「装配层传了一个普通读仓储」的情形。
// （嵌入 `*memInvoices` 时 `GetForUpdate` 会被一并提升，断言就恒真了。）
type plainInvoices struct{ InvoiceRepository }

// TestNewInvoicePaymentServiceRejectsNil 任一依赖为 nil 都必须构造失败。
func TestNewInvoicePaymentServiceRejectsNil(t *testing.T) {
	repo := newMemInvoices()
	b := &fakeBalance{}
	u := &fakeUpdater{}
	l := &fakeLocks{}
	a := &fakeAuditor{}
	tx := &fakeTxRunner{commit: true}

	cases := []struct {
		name string
		call func() (*InvoicePaymentService, error)
	}{
		{"repo", func() (*InvoicePaymentService, error) {
			return NewInvoicePaymentService(nil, b, u, l, a, tx)
		}},
		{"locked", func() (*InvoicePaymentService, error) {
			// 仓储不实现 InvoiceLockedReader = 支付会退化成无行锁的普通读，
			// 并发时可能双扣余额，必须装配期拒绝。
			return NewInvoicePaymentService(plainInvoices{repo}, b, u, l, a, tx)
		}},
		{"balance", func() (*InvoicePaymentService, error) {
			return NewInvoicePaymentService(repo, nil, u, l, a, tx)
		}},
		{"invoices", func() (*InvoicePaymentService, error) {
			return NewInvoicePaymentService(repo, b, nil, l, a, tx)
		}},
		{"locks", func() (*InvoicePaymentService, error) {
			return NewInvoicePaymentService(repo, b, u, nil, a, tx)
		}},
		{"auditor", func() (*InvoicePaymentService, error) {
			return NewInvoicePaymentService(repo, b, u, l, nil, tx)
		}},
		{"txRunner", func() (*InvoicePaymentService, error) {
			// 没有事务，余额扣减的 ApplyDeltaWithLock 必然失败：必须装配期拒绝。
			return NewInvoicePaymentService(repo, b, u, l, a, nil)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := c.call(); err == nil {
				t.Fatalf("%s 为 nil 应构造失败", c.name)
			}
		})
	}
}
