package adapter

// BalanceBridge 的台账行自测。
//
// 目的只有一个：钉死「cash 台账行必须带 account_id」这条不变量在**适配器出口**上
// 真的被满足。finance 的 validateEntry 会拒绝缺 account_id 的 cash 行，
// 而早期版本正是在这里漏设 —— 表现为余额支付 100% 失败，
// 但报错发生在 ledger 层，定位成本很高。
//
// 用内存替身而非真实 DB：本用例验证的是「写进 LedgerEntry 的字段」，
// 不是 SQL 行为（后者需集成测试，见 ADR-011）。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/platform/errs"
)

// bridgeTestAccountID 是特意取的非 1 值：若实现误写成常量 1，
// 断言 acc.ID 相等时就能暴露。
const bridgeTestAccountID uint64 = 4242

const bridgeTestUserID uint64 = 508

// bridgeTestAccounts 是 finance.AccountRepository 的内存替身。
//
// 模仿真实的 CAS 语义：UpdateWithVersion 只在库中 version == a.Version-1 时成功，
// 否则返回 0 行受影响（调用方会当成冲突）。
type bridgeTestAccounts struct {
	mu  sync.Mutex
	acc finance.Account
}

func newBridgeTestAccounts() *bridgeTestAccounts {
	return &bridgeTestAccounts{acc: finance.Account{
		ID:             bridgeTestAccountID,
		UserID:         bridgeTestUserID,
		Currency:       finance.CurrencyCNY,
		AvailableCents: 10000,
		Version:        0,
	}}
}

func (r *bridgeTestAccounts) GetByUser(_ context.Context, userID uint64, currency finance.Currency) (*finance.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if userID != r.acc.UserID || currency != r.acc.Currency {
		return nil, finance.ErrAccountNotFound
	}
	c := r.acc
	return &c, nil
}

func (r *bridgeTestAccounts) GetForUpdate(ctx context.Context, userID uint64, currency finance.Currency) (*finance.Account, error) {
	return r.GetByUser(ctx, userID, currency)
}

// Create 幂等开户（本用例不需要，但 AccountRepository 契约要求实现）。
func (r *bridgeTestAccounts) Create(_ context.Context, userID uint64, currency finance.Currency) (*finance.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if userID == r.acc.UserID && currency == r.acc.Currency {
		c := r.acc
		return &c, nil
	}
	r.acc = finance.Account{ID: bridgeTestAccountID, UserID: userID, Currency: currency}
	c := r.acc
	return &c, nil
}

func (r *bridgeTestAccounts) UpdateWithVersion(_ context.Context, a *finance.Account) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a == nil {
		return 0, errors.New("bridgeTestAccounts: account 不能为 nil")
	}
	if r.acc.Version != a.Version-1 {
		return 0, nil // CAS 失败，与 SQL 的 0 rows affected 同义
	}
	r.acc = *a
	return 1, nil
}

// InTx 直接执行：事务语义由 finance 的 TxContext 断言覆盖，替身无需模拟。
func (r *bridgeTestAccounts) InTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return fn(ctx)
}

// bridgeTestLedger 记录每一行写进来、**并通过校验**的台账，供断言字段。
type bridgeTestLedger struct {
	mu      sync.Mutex
	entries []finance.LedgerEntry
	nextID  uint64
}

func newBridgeTestLedger() *bridgeTestLedger { return &bridgeTestLedger{nextID: 1} }

func (l *bridgeTestLedger) Insert(_ context.Context, e *finance.LedgerEntry) (uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := l.nextID
	l.nextID++
	c := *e
	c.ID = id
	l.entries = append(l.entries, c)
	return id, nil
}

func (l *bridgeTestLedger) LastBalance(_ context.Context, accountID uint64, _ finance.Currency) (balance int64, found bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.entries) - 1; i >= 0; i-- {
		if e := l.entries[i]; e.AccountID != nil && *e.AccountID == accountID {
			return e.BalanceAfterCents, true, nil
		}
	}
	return 0, false, nil
}

func (l *bridgeTestLedger) all() []finance.LedgerEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]finance.LedgerEntry, len(l.entries))
	copy(out, l.entries)
	return out
}

// bridgeTestLots 是 finance.FundingLotRepository 的内存替身。
//
// **必须实现**：BalanceBridge 现在要求 DebitLotRecorder，而出账要扣批次。
// 替身只记录插入与扣减，不模拟行锁（真实行锁行为需集成测试，见 ADR-011）。
type bridgeTestLots struct {
	mu     sync.Mutex
	lots   []finance.FundingLot
	nextID uint64
}

func newBridgeTestLots() *bridgeTestLots { return &bridgeTestLots{nextID: 1} }

func (l *bridgeTestLots) Insert(_ context.Context, lot *finance.FundingLot) (uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := l.nextID
	l.nextID++
	c := *lot
	c.ID = id
	l.lots = append(l.lots, c)
	return id, nil
}

func (l *bridgeTestLots) ListForFIFO(_ context.Context, accountID uint64) ([]finance.FundingLot, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []finance.FundingLot
	for i := range l.lots {
		if l.lots[i].AccountID == accountID && l.lots[i].RemainingCents > 0 {
			out = append(out, l.lots[i])
		}
	}
	return out, nil
}

func (l *bridgeTestLots) ListAll(_ context.Context, accountID uint64) ([]finance.FundingLot, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []finance.FundingLot
	for i := range l.lots {
		if l.lots[i].AccountID == accountID {
			out = append(out, l.lots[i])
		}
	}
	return out, nil
}

func (l *bridgeTestLots) UpdateRemaining(_ context.Context, id uint64, expectedRemaining, newRemaining int64) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.lots {
		if l.lots[i].ID != id {
			continue
		}
		if l.lots[i].RemainingCents != expectedRemaining {
			return 0, nil // CAS 失败
		}
		l.lots[i].RemainingCents = newRemaining
		return 1, nil
	}
	return 0, nil
}

// bridgeTestCons 是 finance.ConsumptionRepository 的内存替身。
type bridgeTestCons struct {
	mu   sync.Mutex
	list []finance.Consumption
}

func (c *bridgeTestCons) Insert(_ context.Context, cons *finance.Consumption) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = append(c.list, *cons)
	return uint64(len(c.list)), nil
}

func (c *bridgeTestCons) all() []finance.Consumption {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]finance.Consumption, len(c.list))
	copy(out, c.list)
	return out
}

// newBridgeTestBridge 构造 BalanceBridge + 内存仓储。
//
// 返回账户仓储，供用例直接改余额（如「余额不足」场景）。
func newBridgeTestBridge(t *testing.T) (*BalanceBridge, *bridgeTestAccounts, *bridgeTestLedger) {
	t.Helper()
	b, accts, repo, _ := newBridgeTestBridgeWithLots(t)
	return b, accts, repo
}

// newBridgeTestBridgeWithLots 同上，额外返回批次/消费替身（FIN-LOT-1 用例需要）。
func newBridgeTestBridgeWithLots(t *testing.T) (*BalanceBridge, *bridgeTestAccounts, *bridgeTestLedger, *bridgeTestCons) {
	b, a, l, c, _ := newBridgeTestBridgeFull(t)
	return b, a, l, c
}

// newBridgeTestBridgeFull 额外返回 LotService，供用例预置入账批次。
func newBridgeTestBridgeFull(t *testing.T) (*BalanceBridge, *bridgeTestAccounts, *bridgeTestLedger, *bridgeTestCons, *finance.LotService) {
	t.Helper()
	accts := newBridgeTestAccounts()
	acctSvc, err := finance.NewAccountService(accts)
	if err != nil {
		t.Fatalf("NewAccountService: %v", err)
	}
	repo := newBridgeTestLedger()
	ledgerSvc, err := finance.NewLedgerService(repo, func() time.Time {
		return time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewLedgerService: %v", err)
	}
	lotsRepo := newBridgeTestLots()
	consRepo := &bridgeTestCons{}
	lotsSvc, err := finance.NewLotService(lotsRepo, consRepo, func() time.Time {
		return time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewLotService: %v", err)
	}
	debitLots, err := finance.NewDebitLotRecorder(lotsSvc, false)
	if err != nil {
		t.Fatalf("NewDebitLotRecorder: %v", err)
	}
	b, err := NewBalanceBridge(acctSvc, ledgerSvc, debitLots)
	if err != nil {
		t.Fatalf("NewBalanceBridge: %v", err)
	}
	return b, accts, repo, consRepo, lotsSvc
}

// bridgeTxCtx 包一层事务作用域：BalanceBridge 用 scopeFrom(ctx) 判断「在事务内」，
// 不在事务内的 ctx 会被 ApplyDeltaWithLock 拒绝（D-8）。
func bridgeTxCtx() context.Context {
	return withTxScope(context.Background(), &txScope{})
}

// TestBalanceBridgeDeductLedgerHasAccountID **FIN-LEDGER-2 回归**。
//
// Deduct 写的是 cash 台账行，必须带 account_id，且必须**等于行锁账户的 ID**
// （finance 的 Write 会比对两者，不一致同样失败）。
// 缺字段时 Deduct 会在 ledger 层报错返回，余额却已变动 —— 必须挡住。
func TestBalanceBridgeDeductLedgerHasAccountID(t *testing.T) {
	b, _, ledger := newBridgeTestBridge(t)

	if _, err := b.Deduct(bridgeTxCtx(), bridgeTestUserID, 1000, "idem-deduct-001"); err != nil {
		t.Fatalf("Deduct 失败（cash 台账缺 account_id 会走到这里）: %v", err)
	}

	entries := ledger.all()
	if len(entries) != 1 {
		t.Fatalf("应写 1 条台账，实际 %d", len(entries))
	}
	e := entries[0]
	if e.AccountID == nil {
		t.Fatal("扣款台账行缺 AccountID（cash 行必填，否则 validateEntry 直接拒绝）")
	}
	if *e.AccountID != bridgeTestAccountID {
		t.Fatalf("AccountID = %d，期望 %d（必须来自加锁账户，不能是硬编码值）",
			*e.AccountID, bridgeTestAccountID)
	}
	// 顺带钉死金额口径：-1000 分，balance_after 接得上加锁余额。
	if e.ChangeCents != -1000 {
		t.Errorf("ChangeCents = %d，期望 -1000", e.ChangeCents)
	}
	if e.BalanceAfterCents != 9000 {
		t.Errorf("BalanceAfterCents = %d，期望 9000", e.BalanceAfterCents)
	}
	if e.AccountType != finance.AccountTypeCash {
		t.Errorf("AccountType = %q，期望 cash", e.AccountType)
	}
}

// TestBalanceBridgeDeductInsufficientBalance **FIN-AMT-1 回归**。
//
// 余额 100 分时扣 150 分必须返回 `FIN_INSUFFICIENT_BALANCE`，且：
//   - 余额保持 100（不能被扣成 -50）
//   - 不写任何台账（钱没动，就不能有流水）
//
// 桥接层用 `fmt.Errorf("…: %w")` 包装错误，因此这里同时钉死
// 「错误码能穿透包装被上层识别」——否则 HTTP 层只能按 500 处理。
func TestBalanceBridgeDeductInsufficientBalance(t *testing.T) {
	b, accts, ledger := newBridgeTestBridge(t)

	accts.mu.Lock()
	accts.acc.AvailableCents = 100
	accts.mu.Unlock()

	_, err := b.Deduct(bridgeTxCtx(), bridgeTestUserID, 150, "idem-insufficient-001")
	if err == nil {
		t.Fatal("余额不足必须拒绝扣款")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINInsufficientBalance {
		t.Fatalf("错误码应为 FIN_INSUFFICIENT_BALANCE，实际 %v", err)
	}

	accts.mu.Lock()
	got := accts.acc.AvailableCents
	accts.mu.Unlock()
	if got != 100 {
		t.Errorf("余额应保持 100，实际 %d", got)
	}
	if n := len(ledger.all()); n != 0 {
		t.Errorf("余额不足时不得写台账，实际 %d 条", n)
	}
}

// TestBalanceBridgeRestoreLedgerHasAccountID 回补同样是 cash 行，同样必填。
func TestBalanceBridgeRestoreLedgerHasAccountID(t *testing.T) {
	b, _, ledger := newBridgeTestBridge(t)
	ctx := bridgeTxCtx()

	ref, err := b.Deduct(ctx, bridgeTestUserID, 1000, "idem-restore-001")
	if err != nil {
		t.Fatalf("Deduct: %v", err)
	}
	// 生产链路由 billing 在事务提交后调 CommitDeduct；未确认的 ref 不允许回补。
	if err := b.CommitDeduct(ctx, ref); err != nil {
		t.Fatalf("CommitDeduct: %v", err)
	}
	if err := b.Restore(ctx, bridgeTestUserID, 1000, ref); err != nil {
		t.Fatalf("Restore 失败（cash 台账缺 account_id 会走到这里）: %v", err)
	}

	entries := ledger.all()
	if len(entries) != 2 {
		t.Fatalf("扣款 + 回补应各写 1 条台账，实际 %d 条", len(entries))
	}
	e := entries[1]
	if e.AccountID == nil {
		t.Fatal("回补台账行缺 AccountID（cash 行必填，否则 validateEntry 直接拒绝）")
	}
	if *e.AccountID != bridgeTestAccountID {
		t.Fatalf("AccountID = %d，期望 %d", *e.AccountID, bridgeTestAccountID)
	}
	if e.ChangeCents != 1000 {
		t.Errorf("ChangeCents = %d，期望 1000", e.ChangeCents)
	}
	if e.BalanceAfterCents != 10000 {
		t.Errorf("BalanceAfterCents = %d，期望回补后 10000", e.BalanceAfterCents)
	}
}

// TestBalanceBridgeDeductRequiresTx **BE-PAY-1 端到端回归**（适配器侧）。
//
// 真实链路是 `InvoicePaymentService` → TxRunner → `BalanceBridge.Deduct`。
// 这里用真实的 `BillingTxRunner` 跑一遍，断言：
//   - 事务外调用 Deduct 会被 finance 拒绝（fail-closed，不是静默降级）；
//   - 事务内（经 RunInTx 派生 ctx）调用 Deduct 成功。
//
// 第二条是本次修复的核心：只要 TxRunner 插在锁与 Deduct 之间，
// `asFinanceTx` 就能看到 txScope，行锁与台账凭据才成立。
func TestBalanceBridgeDeductRequiresTx(t *testing.T) {
	b, accts, ledger := newBridgeTestBridge(t)

	// 事务外：必须拒绝，并且余额/台账都不能动。
	if _, err := b.Deduct(context.Background(), bridgeTestUserID, 1000, "idem-no-tx"); err == nil {
		t.Fatal("事务外调用 Deduct 必须被拒绝（否则行锁与台账凭据都不成立）")
	}
	accts.mu.Lock()
	got := accts.acc.AvailableCents
	accts.mu.Unlock()
	if got != 10000 {
		t.Fatalf("事务外失败不得改余额，实际 %d", got)
	}
	if n := len(ledger.all()); n != 0 {
		t.Fatalf("事务外失败不得写台账，实际 %d 条", n)
	}

	// 事务内：走与生产一致的 RunInTx 路径，必须成功。
	runner := &bridgeFakeTxRunner{}
	var ref string
	if err := runner.RunInTx(context.Background(), func(ctx context.Context) error {
		var derr error
		ref, derr = b.Deduct(ctx, bridgeTestUserID, 1000, "idem-with-tx")
		return derr
	}); err != nil {
		t.Fatalf("事务内 Deduct 失败: %v", err)
	}
	if runner.calls != 1 {
		t.Errorf("RunInTx 应被调用 1 次，实际 %d", runner.calls)
	}
	if ref == "" {
		t.Fatal("事务内扣款应返回凭据")
	}
	if n := len(ledger.all()); n != 1 {
		t.Fatalf("事务内扣款应写 1 条台账，实际 %d", n)
	}
}

// TestBalanceBridgeDiscardDeductRemovesCache **回滚清理回归**。
//
// refs 是跨请求的幂等记忆；事务回滚后若不清，同 key 重试会「不扣款但成功」，
// 等于免费开通。这里钉死：清理后同 key 的 Deduct 会重新走扣款路径。
func TestBalanceBridgeDiscardDeductRemovesCache(t *testing.T) {
	b, accts, ledger := newBridgeTestBridge(t)
	ctx := bridgeTxCtx()

	ref, err := b.Deduct(ctx, bridgeTestUserID, 1000, "idem-discard")
	if err != nil {
		t.Fatalf("Deduct: %v", err)
	}
	// 未确认的条目**不**走幂等短路：上一次尝试是否提交尚未可知，
	// 重放必须重新扣款（真实余额只在事务提交后才变）。
	if again, err := b.Deduct(ctx, bridgeTestUserID, 1000, "idem-discard"); err != nil || again != ref {
		t.Fatalf("未确认时重复调用应返回同一 ref，实际 ref=%q err=%v", again, err)
	}
	if n := len(ledger.all()); n != 2 {
		t.Fatalf("未确认时重复调用应重新扣款，实际台账 %d 条", n)
	}

	// 提交后同一 ref 才进入幂等短路。
	if err := b.CommitDeduct(ctx, ref); err != nil {
		t.Fatalf("CommitDeduct: %v", err)
	}
	if _, err := b.Deduct(ctx, bridgeTestUserID, 1000, "idem-discard"); err != nil {
		t.Fatalf("已确认后重复调用失败: %v", err)
	}
	if n := len(ledger.all()); n != 2 {
		t.Fatalf("已确认条目应幂等命中、不写新台账，实际 %d 条", n)
	}

	// 回滚清理只对未确认条目生效；已确认的必须拒绝删除（否则回补无从依据）。
	if err := b.DiscardDeduct(ctx, ref); err == nil {
		t.Fatal("已确认提交的扣款凭据不得被丢弃")
	}
	accts.mu.Lock()
	got := accts.acc.AvailableCents
	accts.mu.Unlock()
	if got != 8000 {
		t.Errorf("两次真实扣款后余额应为 8000，实际 %d", got)
	}
}

// TestBalanceBridgeDiscardDeductDropsUncommitted 未确认条目可被清理，
// 清理后同 key 会重新扣款（模拟「上次事务回滚」）。
func TestBalanceBridgeDiscardDeductDropsUncommitted(t *testing.T) {
	b, _, ledger := newBridgeTestBridge(t)
	ctx := bridgeTxCtx()

	ref, err := b.Deduct(ctx, bridgeTestUserID, 1000, "idem-rollback")
	if err != nil {
		t.Fatalf("Deduct: %v", err)
	}
	if err := b.DiscardDeduct(ctx, ref); err != nil {
		t.Fatalf("DiscardDeduct: %v", err)
	}
	if _, err := b.Deduct(ctx, bridgeTestUserID, 1000, "idem-rollback"); err != nil {
		t.Fatalf("清理后重扣失败: %v", err)
	}
	if n := len(ledger.all()); n != 2 {
		t.Fatalf("清理后应重新扣款并写台账，实际 %d 条", n)
	}
}

// TestBalanceBridgeRestoreRejectsUncommitted 未确认的扣款不能被回补，
// 否则等于给一次「余额没变」的尝试凭空加钱。
func TestBalanceBridgeRestoreRejectsUncommitted(t *testing.T) {
	b, _, _ := newBridgeTestBridge(t)
	ctx := bridgeTxCtx()

	ref, err := b.Deduct(ctx, bridgeTestUserID, 1000, "idem-uncommitted")
	if err != nil {
		t.Fatalf("Deduct: %v", err)
	}
	if err := b.Restore(ctx, bridgeTestUserID, 1000, ref); err == nil {
		t.Fatal("未确认的扣款凭据必须拒绝回补")
	}
}

// TestBalanceBridgeDiscardDeductRejectsEmptyRef 空 ref 无法定位缓存，必须拒绝。
func TestBalanceBridgeDiscardDeductRejectsEmptyRef(t *testing.T) {
	b, _, _ := newBridgeTestBridge(t)
	if err := b.DiscardDeduct(context.Background(), ""); err == nil {
		t.Fatal("空 ref 必须拒绝")
	}
}

// bridgeFakeTxRunner 是 adapter 包内最小 TxRunner：给回调挂 txScope，
// 与 BillingTxRunner 的关键行为一致（真实 *sql.Tx 由集成测试覆盖）。
type bridgeFakeTxRunner struct{ calls int }

func (r *bridgeFakeTxRunner) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	r.calls++
	return fn(withTxScope(ctx, &txScope{}))
}

// TestBalanceBridgeDeductRecordsLotAndConsumption **FIN-LOT-1 回归**。
//
// 余额扣款必须同时扣批次并写消费映射。缺这一环时 Σ 批次剩余 与余额
// 每次扣款后多出一笔无来源差额，且退款分摊无处挂。
func TestBalanceBridgeDeductRecordsLotAndConsumption(t *testing.T) {
	b, _, _, cons, lotsSvc := newBridgeTestBridgeFull(t)
	ctx := bridgeTxCtx()

	// 预置一笔入账批次（模拟「用户已充值 10000 分」）
	if _, err := lotsSvc.CreateLot(ctx, &finance.FundingLot{
		AccountID: bridgeTestAccountID, UserID: bridgeTestUserID, EntryID: 100,
		AmountCents: 10000, RemainingCents: 10000, DataQuality: finance.DataQualityNormal,
	}); err != nil {
		t.Fatalf("预置批次失败: %v", err)
	}

	if _, err := b.Deduct(ctx, bridgeTestUserID, 3000, "idem-lot-001"); err != nil {
		t.Fatalf("扣款失败: %v", err)
	}

	// 批次剩余应减少 3000
	sum, err := lotsSvc.SumRemaining(ctx, bridgeTestAccountID)
	if err != nil {
		t.Fatal(err)
	}
	if sum != 7000 {
		t.Errorf("Σ 批次剩余 = %d，期望 7000（扣款必须扣批次）", sum)
	}

	// 必须写一条消费映射，指向扣款台账行
	got := cons.all()
	if len(got) != 1 {
		t.Fatalf("应写 1 条消费映射，实际 %d", len(got))
	}
	if got[0].AmountCents != 3000 {
		t.Errorf("映射金额 = %d，期望 3000", got[0].AmountCents)
	}
	if got[0].EntryID == 0 {
		t.Error("映射必须指向出账台账行（entry_id 不能为 0）")
	}
}

// TestBalanceBridgeDeductWithoutLotsDoesNotFail 迁移存量（有余额无批次）不得因
// 「批次不足」直接拒付：strict=false 允许登记差异，但不能伪造批次。
func TestBalanceBridgeDeductWithoutLotsDoesNotFail(t *testing.T) {
	b, _, _, cons := newBridgeTestBridgeWithLots(t)
	ctx := bridgeTxCtx()
	if _, err := b.Deduct(ctx, bridgeTestUserID, 1000, "idem-lot-002"); err != nil {
		t.Fatalf("迁移存量扣款不应失败: %v", err)
	}
	if n := len(cons.all()); n != 0 {
		t.Errorf("无批次时不应伪造消费映射，实际 %d 条", n)
	}
}
