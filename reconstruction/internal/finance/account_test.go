package finance

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// memRepo 是 AccountRepository 的内存实现。
//
// **刻意模拟真实的并发语义**：
//   - `txHeld` 模拟「同一时刻只有一个事务持有行锁」
//   - CAS 用 version 比对，与 SQL 的 `WHERE version = ?` 同语义
//
// 注意（ENGINEERING §4.2）：内存替身**不能**替代对真实 MySQL 行锁行为的验证。
// 真实 DB 集成测试需 testcontainers，本机无 Docker 已登记（ADR-011）。
type memRepo struct {
	mu     sync.Mutex
	accts  map[uint64]*Account
	txMu   sync.Mutex // 模拟行锁：同一账户的写入串行化
	getErr error
	casErr error
	// updates 记录成功的更新次数（用于断言重试次数）
	updates int
}

func newMemRepo(accts ...*Account) *memRepo {
	m := &memRepo{accts: map[uint64]*Account{}}
	for _, a := range accts {
		c := *a
		m.accts[a.UserID] = &c
	}
	return m
}

func (m *memRepo) GetByUser(_ context.Context, userID uint64, currency Currency) (*Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return nil, m.getErr
	}
	a, ok := m.accts[userID]
	if !ok {
		return nil, ErrAccountNotFound
	}
	if a.Currency != currency {
		return nil, ErrAccountNotFound
	}
	c := *a
	return &c, nil
}

func (m *memRepo) GetForUpdate(ctx context.Context, userID uint64, currency Currency) (*Account, error) {
	// 行锁由 InTx 的串行化隐含（见 InTx）
	return m.GetByUser(ctx, userID, currency)
}

// Create 幂等开户：已存在返回既有账户（与真实适配器的 uk_user_currency 语义一致）。
func (m *memRepo) Create(_ context.Context, userID uint64, currency Currency) (*Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.accts[userID]; ok {
		c := *a
		return &c, nil
	}
	a := &Account{ID: userID, UserID: userID, Currency: currency}
	m.accts[userID] = a
	c := *a
	return &c, nil
}

func (m *memRepo) UpdateWithVersion(_ context.Context, a *Account) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.casErr != nil {
		return 0, m.casErr
	}
	cur, ok := m.accts[a.UserID]
	if !ok {
		return 0, ErrAccountNotFound
	}
	// CAS：DB 中的 version 必须等于「a.Version - 1」（a 已自增过）
	if cur.Version != a.Version-1 {
		return 0, nil // CAS 失败
	}
	c := *a
	m.accts[a.UserID] = &c
	m.updates++
	return 1, nil
}

// InTx 模拟事务：持锁串行化 + **失败回滚**。
//
// 回滚是必需的：真实 InnoDB 事务会撤销已写入的更新；
// 替身若不回滚，就测不出「外层失败 → 余额不变」这条原子性不变量。
func (m *memRepo) InTx(ctx context.Context, fn func(context.Context) error) error {
	m.txMu.Lock()
	defer m.txMu.Unlock()

	// 快照（深拷贝，因为 Account 是指针）
	m.mu.Lock()
	snap := make(map[uint64]*Account, len(m.accts))
	for k, v := range m.accts {
		c := *v
		snap[k] = &c
	}
	snapUpdates := m.updates
	m.mu.Unlock()

	if err := fn(ctx); err != nil {
		m.mu.Lock()
		m.accts = snap
		m.updates = snapUpdates
		m.mu.Unlock()
		return err
	}
	return nil
}

func testAccount() *Account {
	return &Account{
		ID: 1, UserID: 508, Currency: CurrencyCNY,
		AvailableCents: 10000, FrozenCents: 0, Version: 0,
	}
}

func newSvc(t *testing.T, accts ...*Account) (*AccountService, *memRepo) {
	t.Helper()
	repo := newMemRepo(accts...)
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatalf("NewAccountService: %v", err)
	}
	return s, repo
}

// TestGetAccount 读账户。
func TestGetAccount(t *testing.T) {
	s, _ := newSvc(t, testAccount())
	a, err := s.Get(context.Background(), 508, CurrencyCNY)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if a.AvailableCents != 10000 {
		t.Errorf("余额 = %d", a.AvailableCents)
	}
}

// TestGetNotFound 不存在的账户必须返回 ErrAccountNotFound（调用方可据此自动建户）。
func TestGetNotFound(t *testing.T) {
	s, _ := newSvc(t)
	_, err := s.Get(context.Background(), 999, CurrencyCNY)
	if !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("应返回 ErrAccountNotFound，实际 %v", err)
	}
}

// TestApplyDeltaCredit 入账。
func TestApplyDeltaCredit(t *testing.T) {
	s, repo := newSvc(t, testAccount())
	a, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, 500, noopLedger)
	if err != nil {
		t.Fatalf("ApplyDelta: %v", err)
	}
	if a.AvailableCents != 10500 {
		t.Errorf("余额 = %d，期望 10500", a.AvailableCents)
	}
	if a.Version != 1 {
		t.Errorf("version = %d，期望 1", a.Version)
	}
	if repo.updates != 1 {
		t.Errorf("更新次数 = %d", repo.updates)
	}
}

// TestApplyDeltaDebit 出账（余额充足时正常扣减）。
func TestApplyDeltaDebit(t *testing.T) {
	s, _ := newSvc(t, testAccount())
	a, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, -300, noopLedger)
	if err != nil {
		t.Fatalf("ApplyDelta: %v", err)
	}
	if a.AvailableCents != 9700 {
		t.Errorf("余额 = %d，期望 9700", a.AvailableCents)
	}
}

// TestApplyDeltaRejectsInsufficientBalance **FIN-AMT-1 回归**。
//
// 出账不得把余额扣成负数：DB 层移除 `available_cents >= 0`
// 只是为了承载 ETL 历史负值（SCHEMA-DESIGN §2.1 B-3），
// 业务扣款必须在应用层拦住，否则「负余额购买任意服务」可直接套现。
//
// 断言三件事：错误码、余额不变、台账未写。
func TestApplyDeltaRejectsInsufficientBalance(t *testing.T) {
	poor := testAccount()
	poor.AvailableCents = 100
	s, repo := newSvc(t, poor)
	ledgerCalls := 0

	_, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, -150,
		func(context.Context, *AccountLock) error {
			ledgerCalls++
			return nil
		})
	if err == nil {
		t.Fatal("余额不足必须被拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINInsufficientBalance {
		t.Fatalf("错误码应为 FIN_INSUFFICIENT_BALANCE，实际 %v", err)
	}
	if ledgerCalls != 0 {
		t.Errorf("余额不足时不得调用台账回调，实际 %d 次", ledgerCalls)
	}
	if repo.updates != 0 {
		t.Errorf("余额不足时不得写库，实际 %d 次更新", repo.updates)
	}
	a, gerr := s.Get(context.Background(), 508, CurrencyCNY)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if a.AvailableCents != 100 {
		t.Errorf("余额应保持 100，实际 %d", a.AvailableCents)
	}
}

// TestApplyDeltaInTxRejectsInsufficientBalance 调用方事务内同样必须拦。
//
// `ApplyDeltaInTx` 是两个生产扣款入口（billing 的 Deduct / 退款结算）实际走的路径，
// 只在 `ApplyDelta` 里加检查会漏掉真正的资金写口。
func TestApplyDeltaInTxRejectsInsufficientBalance(t *testing.T) {
	repo := newMemRepo(testAccount())
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatal(err)
	}

	var txErr error
	// 这里刻意忽略 InTx 的返回：它会在回调返回错误时回滚并原样返回该错误，
	// 断言对象是回调里捕获的 txErr（同一次调用产生的同一个错误）。
	if txRunErr := repo.InTx(context.Background(), func(txCtx context.Context) error {
		_, txErr = s.ApplyDeltaInTx(txCtx, 508, CurrencyCNY, -15000)
		return txErr
	}); txRunErr == nil {
		t.Fatal("余额不足时 InTx 应返回错误（事务需回滚）")
	}
	if e := errs.As(txErr); e == nil || e.Code != errs.CodeFINInsufficientBalance {
		t.Fatalf("应返回 FIN_INSUFFICIENT_BALANCE，实际 %v", txErr)
	}
	a, gerr := s.Get(context.Background(), 508, CurrencyCNY)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if a.AvailableCents != 10000 {
		t.Errorf("事务回滚后余额应保持 10000，实际 %d", a.AvailableCents)
	}
	if repo.updates != 0 {
		t.Errorf("余额不足时不得写库，实际 %d 次更新", repo.updates)
	}
}

// TestApplyDeltaAllowsCreditOnNegativeBalance 负余额账户必须能靠入账回正。
//
// 存量负余额（ETL 承载的 allow_negative 历史值）若连入账都被拒绝，
// 用户充值/退款永远无法补平，账户会被永久锁死。
func TestApplyDeltaAllowsCreditOnNegativeBalance(t *testing.T) {
	neg := testAccount()
	neg.AvailableCents = -2000
	s, _ := newSvc(t, neg)

	a, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, 3000, noopLedger)
	if err != nil {
		t.Fatalf("负余额账户的入账必须放行: %v", err)
	}
	if a.AvailableCents != 1000 {
		t.Errorf("余额 = %d，期望 1000", a.AvailableCents)
	}
}

// TestApplyDeltaRejectsDebitOnNegativeBalance 已经是负数的账户再出账直接拒绝。
//
// 这类账户的每一分出账都只会把窟窿挖得更深，没有任何正当业务场景。
func TestApplyDeltaRejectsDebitOnNegativeBalance(t *testing.T) {
	neg := testAccount()
	neg.AvailableCents = -2000
	s, _ := newSvc(t, neg)

	_, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, -1, noopLedger)
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINInsufficientBalance {
		t.Fatalf("应返回 FIN_INSUFFICIENT_BALANCE，实际 %v", err)
	}
}

// TestApplyDeltaRejectsInvalidInput 入参校验。
func TestApplyDeltaRejectsInvalidInput(t *testing.T) {
	s, _ := newSvc(t, testAccount())
	cases := []struct {
		name     string
		userID   uint64
		currency Currency
		delta    int64
	}{
		{"userID 为 0", 0, CurrencyCNY, 100},
		{"非法币种", 508, "USD", 100},
		{"delta 为 0", 508, CurrencyCNY, 0},
		{"delta 超出上限", 508, CurrencyCNY, (int64(1) << 53) + 1},
		{"delta 低于下限", 508, CurrencyCNY, -(int64(1) << 53) - 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.ApplyDelta(context.Background(), tc.userID, tc.currency, tc.delta, noopLedger)
			if err == nil {
				t.Fatal("应报错")
			}
			if e := errs.As(err); e == nil || e.Code != errs.CodeFINAmountInvalid {
				t.Errorf("错误码不符: %v", err)
			}
		})
	}
}

// TestApplyDeltaOverflow 余额溢出必须被拦（Go 整数溢出会静默回绕）。
//
// **用例设计要点**：delta 必须在上限（2^53）之内，否则会先被入参校验拦住，
// 测不到真正的溢出分支。这里用「余额接近 int64 上限 + delta 在允许范围内」构造。
func TestApplyDeltaOverflow(t *testing.T) {
	big := testAccount()
	// 余额设为 int64 最大值附近，delta 取 2^53（合法入参）→ 相加必溢出
	big.AvailableCents = int64(^uint64(0) >> 1) // math.MaxInt64
	s, _ := newSvc(t, big)

	_, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, int64(1)<<53, noopLedger)
	if err == nil {
		t.Fatal("溢出应被拒绝")
	}
	// 溢出是**服务端数据异常**，不是入参错误 → 专用码（500 而非 422）
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINBalanceOverflow {
		t.Errorf("错误码应为 FIN_BALANCE_OVERFLOW（数据异常），实际 %v", err)
	}
}

// TestApplyDeltaUnderflow 下溢同样必须被拦。
func TestApplyDeltaUnderflow(t *testing.T) {
	small := testAccount()
	small.AvailableCents = -int64(^uint64(0)>>1) - 1 // math.MinInt64
	s, _ := newSvc(t, small)

	_, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, -(int64(1) << 53), noopLedger)
	if err == nil {
		t.Fatal("下溢应被拒绝")
	}
}

// TestApplyDeltaCASRetry CAS 失败时必须重试（新事务、重新读 version）。
func TestApplyDeltaCASRetry(t *testing.T) {
	// 构造一个「第一次读到的 version 已过期」的场景：
	// 在 GetForUpdate 与 UpdateWithVersion 之间由另一个写入者改了 version。
	repo := newRaceRepo(testAccount())
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatal(err)
	}

	a, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, 100, noopLedger)
	if err != nil {
		t.Fatalf("重试后应成功: %v", err)
	}
	if repo.casFailures != 1 {
		t.Errorf("应发生 1 次 CAS 失败，实际 %d", repo.casFailures)
	}
	if a.AvailableCents != 10100 {
		t.Errorf("余额 = %d，期望 10100（只加一次）", a.AvailableCents)
	}
}

// raceRepo 在第一次 CAS 时注入一次「version 已被别人改过」。
type raceRepo struct {
	*memRepo
	casFailures int
	injected    bool
}

func newRaceRepo(a *Account) *raceRepo {
	return &raceRepo{memRepo: newMemRepo(a)}
}

func (r *raceRepo) UpdateWithVersion(ctx context.Context, a *Account) (int64, error) {
	r.memRepo.mu.Lock()
	if !r.injected {
		r.injected = true
		r.casFailures++
		// 模拟别人先改了 version
		if cur, ok := r.memRepo.accts[a.UserID]; ok {
			cur.Version++
		}
		r.memRepo.mu.Unlock()
		return 0, nil // CAS 失败
	}
	r.memRepo.mu.Unlock()
	return r.memRepo.UpdateWithVersion(ctx, a)
}

// TestApplyDeltaExhaustsRetries CAS 持续失败时必须返回 409，且不得无界重试。
func TestApplyDeltaExhaustsRetries(t *testing.T) {
	repo := newAlwaysFailingCASRepo(testAccount())
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatal(err)
	}
	_, aerr := s.ApplyDelta(context.Background(), 508, CurrencyCNY, 100, noopLedger)
	if aerr == nil {
		t.Fatal("持续 CAS 失败应返回错误")
	}
	if e := errs.As(aerr); e == nil || e.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("应返回 FIN_CONCURRENT_MODIFIED，实际 %v", aerr)
	}
	// 重试次数必须有界：初始 + maxCASRetries
	if repo.attempts != DefaultCASRetries+1 {
		t.Errorf("尝试次数 = %d，期望 %d（有界）", repo.attempts, DefaultCASRetries+1)
	}
}

type alwaysFailingCASRepo struct {
	*memRepo
	attempts int
}

func newAlwaysFailingCASRepo(a *Account) *alwaysFailingCASRepo {
	return &alwaysFailingCASRepo{memRepo: newMemRepo(a)}
}

func (r *alwaysFailingCASRepo) UpdateWithVersion(context.Context, *Account) (int64, error) {
	r.attempts++
	return 0, nil
}

// TestConcurrentApplyDelta 并发入账不得丢更新。
//
// 这是财务域的**核心不变量**：N 次并发 +1 必须得到 +N。
// 注意：内存替身用 txMu 模拟行锁；真实 MySQL 的行锁行为需集成测试（ADR-011）。
func TestConcurrentApplyDelta(t *testing.T) {
	s, _ := newSvc(t, testAccount())
	const n = 50

	var wg sync.WaitGroup
	var errCount int
	var mu sync.Mutex
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, 1, noopLedger); err != nil {
				mu.Lock()
				errCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if errCount > 0 {
		t.Fatalf("%d 次并发中有 %d 次失败", n, errCount)
	}
	a, err := s.Get(context.Background(), 508, CurrencyCNY)
	if err != nil {
		t.Fatal(err)
	}
	if a.AvailableCents != 10000+n {
		t.Fatalf("余额 = %d，期望 %d（并发丢更新）", a.AvailableCents, 10000+n)
	}
}

// TestGetPropagatesRepoError 仓储错误必须向上传播（不能当成「不存在」）。
func TestGetPropagatesRepoError(t *testing.T) {
	repo := newMemRepo(testAccount())
	boom := errors.New("db down")
	repo.getErr = boom
	s, serr := NewAccountService(repo)
	if serr != nil {
		t.Fatalf("NewAccountService: %v", serr)
	}

	_, err := s.Get(context.Background(), 508, CurrencyCNY)
	if !errors.Is(err, boom) {
		t.Fatalf("应传播仓储错误，实际 %v", err)
	}
}

// TestNewRejectsNilRepo nil 仓储必须报错。
func TestNewRejectsNilRepo(t *testing.T) {
	if _, err := NewAccountService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// TestCurrencyValid 币种校验。
func TestCurrencyValid(t *testing.T) {
	if !CurrencyCNY.Valid() {
		t.Error("CNY 应合法")
	}
	for _, c := range []Currency{"USD", "cny", ""} {
		if c.Valid() {
			t.Errorf("%q 不应合法", c)
		}
	}
}

// TestApplyDeltaInTxJoinsCallerTx **BLOCKER 修复验证**（review-fin-1 account.go:109）。
//
// 退款/调账需要「余额变动 + 台账 + 退款单」原子提交。
// `ApplyDeltaInTx` 必须在**调用方的事务**内执行，而不是自己开一个。
func TestApplyDeltaInTxJoinsCallerTx(t *testing.T) {
	repo := newMemRepo(testAccount())
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 模拟调用方事务：先改余额，再写"台账"，最后一起提交
	var accountAfter int64
	err = repo.InTx(ctx, func(txCtx context.Context) error {
		acc, aerr := s.ApplyDeltaInTx(txCtx, 508, CurrencyCNY, 500)
		if aerr != nil {
			return aerr
		}
		accountAfter = acc.AvailableCents
		return nil
	})
	if err != nil {
		t.Fatalf("ApplyDeltaInTx: %v", err)
	}
	if accountAfter != 10500 {
		t.Errorf("余额 = %d，期望 10500", accountAfter)
	}
	if repo.updates != 1 {
		t.Errorf("应更新 1 次，实际 %d", repo.updates)
	}
}

// TestApplyDeltaInTxRollbackOnOuterError 调用方事务回滚时，余额变动必须一起回滚。
//
// 这是原子性的实质：不能出现「余额变了但业务单没写」。
func TestApplyDeltaInTxRollbackOnOuterError(t *testing.T) {
	repo := newMemRepo(testAccount())
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	boom := errors.New("台账写入失败")
	err = repo.InTx(ctx, func(txCtx context.Context) error {
		if _, aerr := s.ApplyDeltaInTx(txCtx, 508, CurrencyCNY, 500); aerr != nil {
			return aerr
		}
		return boom // 后续步骤失败 → 整个事务回滚
	})
	if !errors.Is(err, boom) {
		t.Fatalf("应返回调用方错误，实际 %v", err)
	}

	// 关键：余额必须回到 10000
	a, gerr := s.Get(ctx, 508, CurrencyCNY)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if a.AvailableCents != 10000 {
		t.Fatalf("回滚后余额 = %d，期望 10000（原子性被破坏）", a.AvailableCents)
	}
}

// TestApplyDeltaInTxNoLocalRetry CAS 失败时 ApplyDeltaInTx **不自行重试**。
//
// 局部重试会破坏外层事务的原子性；必须由调用方整体重做。
func TestApplyDeltaInTxNoLocalRetry(t *testing.T) {
	repo := newAlwaysFailingCASRepo(testAccount())
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatal(err)
	}

	_, aerr := s.ApplyDeltaInTx(context.Background(), 508, CurrencyCNY, 100)
	if aerr == nil {
		t.Fatal("CAS 失败应返回错误")
	}
	if e := errs.As(aerr); e == nil || e.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("应返回 FIN_CONCURRENT_MODIFIED，实际 %v", aerr)
	}
	if repo.attempts != 1 {
		t.Errorf("尝试次数 = %d，期望 1（不在本层重试）", repo.attempts)
	}
}

// TestApplyDeltaInTxValidation 入参校验与 ApplyDelta 一致。
func TestApplyDeltaInTxValidation(t *testing.T) {
	s, _ := newSvc(t, testAccount())
	for _, tc := range []struct {
		name   string
		userID uint64
		cur    Currency
		delta  int64
	}{
		{"userID 为 0", 0, CurrencyCNY, 100},
		{"非法币种", 508, "USD", 100},
		{"delta 为 0", 508, CurrencyCNY, 0},
		{"delta 超上限", 508, CurrencyCNY, (int64(1) << 53) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.ApplyDeltaInTx(context.Background(), tc.userID, tc.cur, tc.delta); err == nil {
				t.Error("应报错")
			}
		})
	}
}

// TestSafeAdd 溢出防线单测（财务域最后一道数值保护）。
func TestSafeAdd(t *testing.T) {
	ok := []struct{ a, b, want int64 }{
		{100, 50, 150},
		{100, -50, 50},
		{0, 0, 0},
		{-100, -50, -150},
	}
	for _, c := range ok {
		got, err := safeAdd(c.a, c.b)
		if err != nil {
			t.Errorf("safeAdd(%d,%d) 不应报错: %v", c.a, c.b, err)
		}
		if got != c.want {
			t.Errorf("safeAdd(%d,%d) = %d，期望 %d", c.a, c.b, got, c.want)
		}
	}

	// 溢出
	if _, err := safeAdd(math.MaxInt64, 1); err == nil {
		t.Error("正溢出应被拦")
	}
	// 下溢
	if _, err := safeAdd(math.MinInt64, -1); err == nil {
		t.Error("负溢出应被拦")
	}
}

// TestApplyDeltaRequiresLedger **HIGH 回归**（终审发现）。
//
// 钱动了必须有台账。若允许 nil 回调，调用方可以只改余额不记台账，
// 账务恒等式（Σ台账变动 == 余额）就被破坏且无人察觉。
func TestApplyDeltaRequiresLedger(t *testing.T) {
	s, _ := newSvc(t, testAccount())
	if _, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, 100, nil); err == nil {
		t.Fatal("nil 台账回调必须被拒（禁止只改余额不记台账）")
	}
}

// TestApplyDeltaLedgerFailureRollsBack 台账写失败必须整笔回滚。
func TestApplyDeltaLedgerFailureRollsBack(t *testing.T) {
	s, repo := newSvc(t, testAccount()) // 余额 10000
	ctx := context.Background()
	boom := errors.New("台账写入失败")

	_, err := s.ApplyDelta(ctx, 508, CurrencyCNY, 500, func(context.Context, *AccountLock) error {
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("应返回台账错误，实际 %v", err)
	}
	a, gerr := s.Get(ctx, 508, CurrencyCNY)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if a.AvailableCents != 10000 {
		t.Fatalf("台账失败后余额应回滚到 10000，实际 %d", a.AvailableCents)
	}
	if repo.updates != 0 {
		t.Errorf("回滚后不应留下更新，实际 %d 次", repo.updates)
	}
}

// TestApplyDeltaPassesCorrectBeforeBalance 回调收到的凭据余额必须是**变动前**值。
func TestApplyDeltaPassesCorrectBeforeBalance(t *testing.T) {
	s, _ := newSvc(t, testAccount()) // 10000
	var got int64
	_, err := s.ApplyDelta(context.Background(), 508, CurrencyCNY, 500,
		func(_ context.Context, lock *AccountLock) error {
			got = lock.BalanceCents()
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if got != 10000 {
		t.Errorf("凭据余额 = %d，期望变动前的 10000", got)
	}
}

// TestOpenAccountCreatesThenIdempotent **FIN-ACCT-1**：开户幂等。
//
// 首次调用插入零余额账户；再次调用原样返回既有账户（不重置余额、不报错）。
// 没有这条路径时，新用户永远无法充值、退款永久 409 FIN_ACCOUNT_NOT_FOUND。
func TestOpenAccountCreatesThenIdempotent(t *testing.T) {
	repo := newMemRepo() // 没有任何账户
	s, err := NewAccountService(repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	acc, err := s.OpenAccount(ctx, 508, CurrencyCNY)
	if err != nil {
		t.Fatalf("开户失败: %v", err)
	}
	if acc.UserID != 508 || acc.Currency != CurrencyCNY {
		t.Fatalf("开户返回的账户不对: %+v", acc)
	}
	if acc.AvailableCents != 0 {
		t.Errorf("新账户余额应为 0，实际 %d", acc.AvailableCents)
	}

	// 给账户充点钱，再开户一次：余额不能被重置
	if _, derr := s.ApplyDelta(ctx, 508, CurrencyCNY, 1234, func(context.Context, *AccountLock) error {
		return nil
	}); derr != nil {
		t.Fatal(derr)
	}
	again, err := s.OpenAccount(ctx, 508, CurrencyCNY)
	if err != nil {
		t.Fatalf("重复开户必须幂等成功: %v", err)
	}
	if again.AvailableCents != 1234 {
		t.Errorf("重复开户不得重置余额，实际 %d", again.AvailableCents)
	}
}

// TestOpenAccountRejectsInvalidTarget 非法 userID / 币种必须拒绝。
func TestOpenAccountRejectsInvalidTarget(t *testing.T) {
	s, _ := newSvc(t)
	if _, err := s.OpenAccount(context.Background(), 0, CurrencyCNY); err == nil {
		t.Error("userID=0 应报错")
	}
	if _, err := s.OpenAccount(context.Background(), 508, Currency("USD")); err == nil {
		t.Error("不支持的币种应报错")
	}
}
