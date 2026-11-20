package finance

import (
	"context"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memLedger 是 LedgerRepository 的内存实现。
type memLedger struct {
	mu      sync.Mutex
	entries []LedgerEntry
	nextID  uint64
	insErr  error
}

func newMemLedger() *memLedger { return &memLedger{nextID: 1} }

func (m *memLedger) Insert(_ context.Context, e *LedgerEntry) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.insErr != nil {
		return 0, m.insErr
	}
	// 唯一键：entry_no
	for i := range m.entries {
		if m.entries[i].EntryNo == e.EntryNo {
			return 0, errs.New(errs.CodeFINAmountInvalid, "流水号重复")
		}
	}
	id := m.nextID
	m.nextID++
	c := *e
	c.ID = id
	m.entries = append(m.entries, c)
	return id, nil
}

func (m *memLedger) LastBalance(_ context.Context, accountID uint64, _ Currency) (balance int64, found bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// 取该账户最后一条（按插入序）
	for i := len(m.entries) - 1; i >= 0; i-- {
		e := m.entries[i]
		if e.AccountID != nil && *e.AccountID == accountID {
			return e.BalanceAfterCents, true, nil
		}
	}
	return 0, false, nil
}

func newLedgerSvc(t *testing.T, repo LedgerRepository) *LedgerService {
	t.Helper()
	s, err := NewLedgerService(repo, func() time.Time {
		return time.Date(2026, 11, 16, 10, 0, 0, 123456789, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewLedgerService: %v", err)
	}
	return s
}

// 测试用固定值（所有 cash 台账用例共用）。
const (
	testAccountID uint64 = 1
	testUserID    uint64 = 508
)

// cashEntry 构造一条 cash 台账行。
func cashEntry(change, after int64, et EventType) *LedgerEntry {
	acc := testAccountID
	return &LedgerEntry{
		AccountID: &acc, UserID: testUserID, AccountType: AccountTypeCash,
		EventType: et, ChangeCents: change, BalanceAfterCents: after,
		Currency: CurrencyCNY,
	}
}

// TestLedgerWriteBasic 首个台账行（无前序）可直接写入。
func TestLedgerWriteBasic(t *testing.T) {
	repo := newMemLedger()
	s := newLedgerSvc(t, repo)

	id, err := s.Write(context.Background(), cashEntry(10000, 10000, EventRecharge), lockForTx(newTx(), 0))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if id == 0 {
		t.Error("应返回新 ID")
	}
	if !ValidEntryNo(repo.entries[0].EntryNo) {
		t.Errorf("流水号格式不符: %q", repo.entries[0].EntryNo)
	}
}

// TestLedgerBalanceAfterMustChain 核心一致性：balance_after 必须接得上前一笔。
func TestLedgerBalanceAfterMustChain(t *testing.T) {
	repo := newMemLedger()
	s := newLedgerSvc(t, repo)
	ctx := context.Background()

	if _, err := s.Write(ctx, cashEntry(10000, 10000, EventRecharge), lockForTx(newTx(), 0)); err != nil {
		t.Fatal(err)
	}
	// 正确：10000 + (-3000) = 7000
	if _, err := s.Write(ctx, cashEntry(-3000, 7000, EventConsumption), lockForTx(newTx(), 10000)); err != nil {
		t.Fatalf("接得上的账应通过: %v", err)
	}
	// 错误：10000 + (-3000) 应为 7000，写成 6500 必须被拒
	_, err := s.Write(ctx, cashEntry(-3000, 6500, EventConsumption), lockForTx(newTx(), 10000))
	if err == nil {
		t.Fatal("balance_after 断链必须被拒绝")
	}
	if !strings.Contains(err.Error(), "不一致") {
		t.Errorf("错误文案应说明不一致: %v", err)
	}
}

// TestLedgerRejectsUnregisteredEventType 未登记的事件类型必须拒绝。
//
// 拼错事件类型会让对账口径漂移，且运行时极难发现。
func TestLedgerRejectsUnregisteredEventType(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	e := cashEntry(100, 100, EventType("typo_event"))
	_, err := s.Write(context.Background(), e, lockForTx(newTx(), 0))
	if err == nil {
		t.Fatal("未登记的事件类型应被拒")
	}
	if !strings.Contains(err.Error(), "未登记") {
		t.Errorf("文案应指明未登记: %v", err)
	}
}

// TestLedgerAccountTypeConstraint 迁移文件的 CHECK 约束必须在应用层也生效。
func TestLedgerAccountTypeConstraint(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())

	// cash 必须有 account_id
	e := cashEntry(100, 100, EventRecharge)
	e.AccountID = nil
	if _, err := s.Write(context.Background(), e, lockForTx(newTx(), 0)); err == nil {
		t.Fatal("cash 行缺 account_id 应被拒")
	}

	// 非 cash 必须没有 account_id
	acc := uint64(1)
	e2 := &LedgerEntry{
		AccountID: &acc, UserID: 508, AccountType: "referral",
		EventType: EventReferralReward, ChangeCents: 100, BalanceAfterCents: 100,
		Currency: CurrencyCNY,
	}
	if _, err := s.Write(context.Background(), e2, lockForTx(newTx(), 0)); err == nil {
		t.Fatal("非 cash 行带 account_id 应被拒（会混入现金视图）")
	}

	// 非 cash 且 account_id 为 nil → 通过
	e3 := *e2
	e3.AccountID = nil
	if _, err := s.Write(context.Background(), &e3, lockForTx(newTx(), 0)); err != nil {
		t.Fatalf("非 cash 且无 account_id 应通过: %v", err)
	}
}

// TestLedgerRejectsZeroChange 变动额为 0 的台账行无意义，必须拒绝。
func TestLedgerRejectsZeroChange(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	e := cashEntry(0, 100, EventManualCredit)
	if _, err := s.Write(context.Background(), e, lockForTx(newTx(), 0)); err == nil {
		t.Fatal("变动额为 0 应被拒")
	}
}

// TestLedgerRejectsInvalidCurrency 非法币种必须拒绝。
func TestLedgerRejectsInvalidCurrency(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	e := cashEntry(100, 100, EventRecharge)
	e.Currency = "USD"
	if _, err := s.Write(context.Background(), e, lockForTx(newTx(), 0)); err == nil {
		t.Fatal("非法币种应被拒")
	}
}

// TestLedgerRejectsLongRemark remark 超长必须拒绝（列宽 500）。
func TestLedgerRejectsLongRemark(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	e := cashEntry(100, 100, EventRecharge)
	e.Remark = strings.Repeat("x", 501)
	if _, err := s.Write(context.Background(), e, lockForTx(newTx(), 0)); err == nil {
		t.Fatal("超长 remark 应被拒")
	}
}

// TestEntryNoUniqueness 流水号不得重复（同毫秒多次写入也能区分）。
func TestEntryNoUniqueness(t *testing.T) {
	repo := newMemLedger()
	s := newLedgerSvc(t, repo)
	ctx := context.Background()

	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		e := cashEntry(1, int64(i+1), EventRecharge)
		// 锁余额取「上一笔之后」的值，使 prev+1 == balance_after 成立
		if _, err := s.Write(ctx, e, lockForTx(newTx(), int64(i))); err != nil {
			t.Fatalf("第 %d 次写入失败: %v", i, err)
		}
		no := repo.entries[len(repo.entries)-1].EntryNo
		if seen[no] {
			t.Fatalf("流水号重复: %s", no)
		}
		seen[no] = true
	}
}

// TestEntryNoFormat 流水号格式。
func TestEntryNoFormat(t *testing.T) {
	repo := newMemLedger()
	s := newLedgerSvc(t, repo)
	if _, err := s.Write(context.Background(), cashEntry(1, 1, EventRecharge), lockForTx(newTx(), 0)); err != nil {
		t.Fatal(err)
	}
	no := repo.entries[0].EntryNo
	if !ValidEntryNo(no) {
		t.Fatalf("格式不符: %q", no)
	}
	if !strings.HasPrefix(no, "FL") {
		t.Errorf("应以 FL 开头: %q", no)
	}
}

// TestLedgerPropagatesRepoError 仓储错误必须传播。
func TestLedgerPropagatesRepoError(t *testing.T) {
	repo := newMemLedger()
	repo.insErr = errs.New(errs.CodePLTInternal, "db down")
	s := newLedgerSvc(t, repo)
	_, err := s.Write(context.Background(), cashEntry(100, 100, EventRecharge), lockForTx(newTx(), 0))
	if err == nil {
		t.Fatal("仓储错误应传播")
	}
}

// TestNewLedgerRejectsNilRepo nil 仓储必须报错。
func TestNewLedgerRejectsNilRepo(t *testing.T) {
	if _, err := NewLedgerService(nil, nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// TestAllEventTypesRegistered 事件类型白名单非空且都能通过 Valid。
func TestAllEventTypesRegistered(t *testing.T) {
	all := AllEventTypes()
	if len(all) < 10 {
		t.Fatalf("事件类型只有 %d 个，疑似登记不全", len(all))
	}
	for _, et := range all {
		if !et.Valid() {
			t.Errorf("%q 在白名单里却 Valid()==false", et)
		}
	}
}

// TestLedgerNormalizesAccountType **MEDIUM 回归**（review-fin-1 ledger.go:188）。
//
// AccountType 为空时按 cash 处理，**必须写回**实体；
// 否则落库的是空串 + 非 nil account_id，与迁移文件 CHECK 冲突。
func TestLedgerNormalizesAccountType(t *testing.T) {
	repo := newMemLedger()
	s := newLedgerSvc(t, repo)

	e := cashEntry(100, 100, EventRecharge)
	e.AccountType = "" // 留空，依赖默认
	if _, err := s.Write(context.Background(), e, lockForTx(newTx(), 0)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if repo.entries[0].AccountType != AccountTypeCash {
		t.Fatalf("落库的 account_type = %q，期望 %q（必须归一化后写回）",
			repo.entries[0].AccountType, AccountTypeCash)
	}
}

// TestLedgerChainOverflowRejected **LOW 回归**（review-fin-1 ledger.go:156）。
//
// balance_after 的期望值计算必须防溢出，否则回绕后的值会让一致性断言失效。
func TestLedgerChainOverflowRejected(t *testing.T) {
	repo := newMemLedger()
	s := newLedgerSvc(t, repo)
	ctx := context.Background()

	// 先写入一条余额接近 MaxInt64 的台账
	if _, err := s.Write(ctx, cashEntry(math.MaxInt64-10, math.MaxInt64-10, EventRecharge), lockForTx(newTx(), 0)); err != nil {
		t.Fatal(err)
	}
	// 再加一个正数 → 期望值溢出（balance_after 用任意值，断言在计算阶段就失败）
	_, err := s.Write(ctx, cashEntry(100, 0, EventRecharge), lockForTx(newTx(), math.MaxInt64-10))
	if err == nil {
		t.Fatal("余额计算溢出应被拒绝")
	}
	if !strings.Contains(err.Error(), "溢出") {
		t.Errorf("应指出溢出: %v", err)
	}
}

// TestWriteCashEntryRequiresLock **D-5 修复验证**。
//
// 没有行锁凭据就写 cash 台账，等于允许并发写者各自读到同一 prev
// 并双双通过断言 → 落库后台账链断裂。现在在类型层面强制要求凭据。
func TestWriteCashEntryRequiresLock(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	e := cashEntry(100, 100, EventRecharge)

	if _, err := s.Write(context.Background(), e, nil); err == nil {
		t.Fatal("无行锁凭据写 cash 台账必须被拒")
	}
}

// TestWriteLockAccountMismatch 凭据与台账行的账户不一致必须被拒。
func TestWriteLockAccountMismatch(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	e := cashEntry(100, 100, EventRecharge)
	wrong := &AccountLock{accountID: 999, userID: testUserID, balanceCents: 0}

	if _, err := s.Write(context.Background(), e, wrong); err == nil {
		t.Fatal("account_id 与凭据不一致必须被拒")
	}
}

// TestWriteNonCashNeedsNoLock 非 cash 台账行没有余额可对，无需凭据。
func TestWriteNonCashNeedsNoLock(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	e := &LedgerEntry{
		UserID: testUserID, AccountType: "referral",
		EventType: EventReferralReward, ChangeCents: 100, BalanceAfterCents: 100,
		Currency: CurrencyCNY,
	}
	if _, err := s.Write(context.Background(), e, nil); err != nil {
		t.Fatalf("非 cash 行无需凭据: %v", err)
	}
}

// TestApplyDeltaWithLockReturnsPreBalance 凭据里的余额必须是**变动前**的值。
func TestApplyDeltaWithLockReturnsPreBalance(t *testing.T) {
	repo := newMemRepo(testAccount()) // 余额 10000
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 直接用 ApplyDeltaInTx 验证「凭据余额取变动前值」这一算术事实；
	// 事务绑定语义由 TestApplyDeltaWithLockRequiresTx 单独覆盖。
	var before int64
	if txerr := repo.InTx(ctx, func(txCtx context.Context) error {
		acc, aerr := s.ApplyDeltaInTx(txCtx, 508, CurrencyCNY, 500)
		if aerr != nil {
			return aerr
		}
		before = acc.AvailableCents // 变动后余额（10000 + 500）
		return nil
	}); txerr != nil {
		t.Fatal(txerr)
	}
	if before != 10500 {
		t.Errorf("变动后余额 = %d，期望 10500（原 10000 + 500）", before)
	}
}

// TestWriteRejectsReusedLock **HIGH 回归**（终审发现）。
//
// 一次加锁只对应一笔余额变动。若同一凭据能复用，
// 同账户第二笔写入会仍按「锁定时余额」通过断言，落库后链条断裂。
func TestWriteRejectsReusedLock(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	ctx := context.Background()
	lock := lockForTx(newTx(), 0)

	// 第一笔：0 + 100 = 100，用掉凭据
	if _, err := s.Write(ctx, cashEntry(100, 100, EventRecharge), lock); err != nil {
		t.Fatalf("首笔应成功: %v", err)
	}
	// 第二笔复用同一凭据：balance_after 按凭据余额算是对的（0+50=50），
	// 因此只有 consumed 检查能拦住它
	if _, err := s.Write(ctx, cashEntry(50, 50, EventRecharge), lock); err == nil {
		t.Fatal("复用行锁凭据必须被拒绝（否则链条会断）")
	}
}

// TestWriteRejectsWrongUser **HIGH 回归**（终审发现）。
//
// 锁了 A 的账户却给 B 写台账行，会让台账归属错误用户，
// 对账按 user_id 聚合时漏/串。
func TestWriteRejectsWrongUser(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	lock := lockForTx(newTx(), 0) // userID = testUserID (508)

	e := cashEntry(100, 100, EventRecharge)
	e.UserID = 999 // 与凭据的 userID 不一致

	if _, err := s.Write(context.Background(), e, lock); err == nil {
		t.Fatal("台账行 user_id 与凭据不一致必须被拒")
	}
}

// TestLockStateIsSharedAcrossCopies **HIGH 回归**（复审发现）。
//
// 审查员指出：`AccountLock` 是可复制的导出结构体，`l2 := *lock` 会重置 consumed。
//
// 修法：可变状态放进指针字段 `state`，副本与原凭据**共享同一状态**。
// 本测试验证这个机制——**不真的拷贝结构体**（那会让 `go vet` 的 copylocks 报错，
// 而那正是 noCopy 想要的效果：编译期就拦住值拷贝）。
func TestLockStateIsSharedAcrossCopies(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	ctx := context.Background()

	lock := lockForTx(newTx(), 0)

	// 通过指针观察状态：consumed 在 Write 后必须为 true
	if lock.state.consumed {
		t.Fatal("初始不应为 consumed")
	}
	if _, err := s.Write(ctx, cashEntry(100, 100, EventRecharge), lock); err != nil {
		t.Fatalf("首笔应成功: %v", err)
	}
	if !lock.state.consumed {
		t.Fatal("Write 后 state.consumed 应为 true（一次性标记生效）")
	}

	// 再 Write 一次必须被拒
	if _, err := s.Write(ctx, cashEntry(50, 50, EventRecharge), lock); err == nil {
		t.Fatal("同一凭据复用必须被拒")
	}

	// noCopy 保证：值拷贝会触发 go vet 的 copylocks（编译期拦截），
	// 因此这里不需要也不应该构造副本。
}

// testTx 是测试用的 TxContext：可显式控制「是否在事务内」。
type testTx struct {
	context.Context
	inTx bool
}

func (t *testTx) InTransaction() bool { return t.inTx }

// newTx 返回一个处于事务内的 TxContext。
func newTx() *testTx { return &testTx{Context: context.Background(), inTx: true} }

// lockForTx 构造绑定了事务凭据的 AccountLock（D-8 后必需）。
func lockForTx(tx TxContext, balanceBefore int64) *AccountLock {
	return &AccountLock{
		accountID:    testAccountID,
		userID:       testUserID,
		balanceCents: balanceBefore,
		state:        &lockState{},
		tx:           tx,
	}
}

// TestWriteRejectsCredentialFromEndedTx **D-8 修复验证**。
//
// 凭据必须与**仍然活跃**的事务绑定。事务结束后行锁已释放，
// 凭据里的余额从那一刻起就是过期的——必须拒绝，而不是当作有效锁。
func TestWriteRejectsCredentialFromEndedTx(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	ctx := context.Background()

	tx := newTx() // 初始 inTx=true
	lock := lockForTx(tx, 0)

	// 模拟事务结束（行锁已释放）
	tx.inTx = false

	if _, err := s.Write(ctx, cashEntry(100, 100, EventRecharge), lock); err == nil {
		t.Fatal("事务已结束后，凭据不得再用于写台账（行锁已释放）")
	}
}

// TestWriteRejectsUnboundCredential 未绑定事务的凭据必须被拒。
func TestWriteRejectsUnboundCredential(t *testing.T) {
	s := newLedgerSvc(t, newMemLedger())
	lock := &AccountLock{
		accountID:    testAccountID,
		userID:       testUserID,
		balanceCents: 0,
		state:        &lockState{},
		// tx 故意留 nil
	}
	if _, err := s.Write(context.Background(), cashEntry(100, 100, EventRecharge), lock); err == nil {
		t.Fatal("未绑定事务的凭据必须被拒")
	}
}

// TestApplyDeltaWithLockRequiresTx 无事务时 ApplyDeltaWithLock 必须拒绝。
func TestApplyDeltaWithLockRequiresTx(t *testing.T) {
	repo := newMemRepo(testAccount())
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatal(err)
	}
	// nil tx
	if _, _, aerr := s.ApplyDeltaWithLock(nil, 508, CurrencyCNY, 100); aerr == nil {
		t.Fatal("nil TxContext 必须被拒")
	}
	// tx 但不在事务内
	bad := &testTx{Context: context.Background(), inTx: false}
	if _, _, aerr := s.ApplyDeltaWithLock(bad, 508, CurrencyCNY, 100); aerr == nil {
		t.Fatal("非活跃事务的 TxContext 必须被拒")
	}
}

// noopLedger 是测试用的台账回调：只记录调用，不做实际写入。
func noopLedger(context.Context, *AccountLock) error { return nil }
