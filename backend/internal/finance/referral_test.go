package finance

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

// memReferral 是 ReferralRepository 的内存实现。
type memReferral struct {
	mu     sync.Mutex
	accts  map[uint64]*ReferralAccount
	txMu   sync.Mutex // 模拟行锁串行化
	updErr error
}

func newMemReferral() *memReferral {
	return &memReferral{accts: map[uint64]*ReferralAccount{}}
}

func (m *memReferral) GetByUser(_ context.Context, userID uint64) (*ReferralAccount, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.accts[userID]
	if !ok {
		return nil, ErrReferralAccountNotFound
	}
	c := *a
	return &c, nil
}

func (m *memReferral) GetForUpdate(ctx context.Context, userID uint64) (*ReferralAccount, error) {
	return m.GetByUser(ctx, userID)
}

// EnsureAccount 幂等开户（与适配器的 INSERT IGNORE 同语义）。
func (m *memReferral) EnsureAccount(_ context.Context, userID uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.accts[userID]; !ok {
		m.accts[userID] = &ReferralAccount{UserID: userID}
	}
	return nil
}

func (m *memReferral) UpdateWithVersion(_ context.Context, a *ReferralAccount) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updErr != nil {
		return 0, m.updErr
	}
	cur, ok := m.accts[a.UserID]
	if !ok {
		return 0, ErrReferralAccountNotFound
	}
	if cur.Version != a.Version-1 {
		return 0, nil
	}
	c := *a
	m.accts[a.UserID] = &c
	return 1, nil
}

// InTx 模拟事务：先快照，fn 失败则回滚。
//
// **这一步是必需的**：真实 DB 的事务会回滚 UpdateWithVersion；
// 若替身不回滚，就测不到「审计失败 → 钱不变」这条不变量。
func (m *memReferral) InTx(ctx context.Context, fn func(context.Context) error) error {
	m.txMu.Lock()
	defer m.txMu.Unlock()

	// 快照
	m.mu.Lock()
	snap := make(map[uint64]*ReferralAccount, len(m.accts))
	for k, v := range m.accts {
		c := *v
		snap[k] = &c
	}
	m.mu.Unlock()

	if err := fn(ctx); err != nil {
		// 回滚
		m.mu.Lock()
		m.accts = snap
		m.mu.Unlock()
		return err
	}
	return nil
}

// memReferralAuditor 记录审计调用。
type memReferralAuditor struct {
	mu       sync.Mutex
	calls    []auditCall
	failWith error
}

type auditCall struct {
	userID uint64
	action string
	before int64
	after  int64
	note   string
}

func newMemReferralAuditor() *memReferralAuditor { return &memReferralAuditor{} }

func (m *memReferralAuditor) Record(_ context.Context, userID uint64, action string, before, after int64, note string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failWith != nil {
		return m.failWith
	}
	m.calls = append(m.calls, auditCall{userID, action, before, after, note})
	return nil
}

func newReferralSvc(t *testing.T) (*ReferralService, *memReferral, *memReferralAuditor) {
	t.Helper()
	repo := newMemReferral()
	aud := newMemReferralAuditor()
	s, err := NewReferralService(repo, aud)
	if err != nil {
		t.Fatalf("NewReferralService: %v", err)
	}
	// 预置账户
	repo.accts[508] = &ReferralAccount{
		ID: 1, UserID: 508, UpdatedAt: time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC),
	}
	return s, repo, aud
}

// TestAddReward 奖励计入冻结。
func TestAddReward(t *testing.T) {
	s, repo, aud := newReferralSvc(t)
	a, err := s.AddReward(context.Background(), 508, 1000, "推荐奖励 #1")
	if err != nil {
		t.Fatalf("AddReward: %v", err)
	}
	if a.FrozenCents != 1000 {
		t.Errorf("冻结 = %d，期望 1000", a.FrozenCents)
	}
	if a.Version != 1 {
		t.Errorf("version = %d，期望 1", a.Version)
	}
	// 必须留痕
	if len(aud.calls) != 1 {
		t.Fatalf("应留痕 1 次，实际 %d", len(aud.calls))
	}
	if aud.calls[0].action != string(ActionRewardFrozen) {
		t.Errorf("审计动作 = %q", aud.calls[0].action)
	}
	if repo.accts[508].FrozenCents != 1000 {
		t.Error("应持久化")
	}
}

// TestUnfreeze 冻结 → 可提现（总额不变）。
func TestUnfreeze(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	ctx := context.Background()
	if _, err := s.AddReward(ctx, 508, 1000, "reward"); err != nil {
		t.Fatal(err)
	}
	a, err := s.Unfreeze(ctx, 508, 600, "解冻")
	if err != nil {
		t.Fatalf("Unfreeze: %v", err)
	}
	if a.FrozenCents != 400 || a.AvailableCents != 600 {
		t.Errorf("冻结/可提现 = %d/%d，期望 400/600", a.FrozenCents, a.AvailableCents)
	}
	if total, terr := a.Total(); terr != nil || total != 1000 {
		t.Errorf("总额 = %d (err=%v)，期望 1000（解冻不应改变总额）", total, terr)
	}
}

// TestUnfreezeInsufficient 冻结不足必须拒绝。
func TestUnfreezeInsufficient(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	_, err := s.Unfreeze(context.Background(), 508, 100, "解冻")
	if err == nil {
		t.Fatal("冻结不足应拒绝")
	}
	if !strings.Contains(err.Error(), "冻结余额不足") {
		t.Errorf("文案: %v", err)
	}
}

// TestWithdrawalLifecycle 完整提现生命周期：申请 → 到账。
func TestWithdrawalLifecycle(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	ctx := context.Background()
	if _, err := s.AddReward(ctx, 508, 1000, "reward"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Unfreeze(ctx, 508, 1000, "unfreeze"); err != nil {
		t.Fatal(err)
	}

	// 申请提现
	a, err := s.RequestWithdrawal(ctx, 508, 800, "申请提现")
	if err != nil {
		t.Fatalf("RequestWithdrawal: %v", err)
	}
	if a.AvailableCents != 200 || a.PendingWithdrawalCents != 800 {
		t.Errorf("可提现/处理中 = %d/%d，期望 200/800", a.AvailableCents, a.PendingWithdrawalCents)
	}

	// 到账
	a, err = s.SettleWithdrawal(ctx, 508, 800, "提现到账")
	if err != nil {
		t.Fatalf("SettleWithdrawal: %v", err)
	}
	if a.PendingWithdrawalCents != 0 || a.WithdrawnCents != 800 {
		t.Errorf("处理中/已提现 = %d/%d，期望 0/800", a.PendingWithdrawalCents, a.WithdrawnCents)
	}
	if total, terr := a.Total(); terr != nil || total != 1000 {
		t.Errorf("总额 = %d (err=%v)，期望 1000", total, terr)
	}
}

// TestWithdrawalRejected 提现被拒（处理中 → 可提现）。
func TestWithdrawalRejected(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	ctx := context.Background()
	if _, err := s.AddReward(ctx, 508, 1000, "r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Unfreeze(ctx, 508, 1000, "u"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestWithdrawal(ctx, 508, 500, "req"); err != nil {
		t.Fatal(err)
	}

	a, err := s.RejectWithdrawal(ctx, 508, 500, "账户信息有误")
	if err != nil {
		t.Fatalf("RejectWithdrawal: %v", err)
	}
	if a.PendingWithdrawalCents != 0 || a.AvailableCents != 1000 {
		t.Errorf("处理中/可提现 = %d/%d，期望 0/1000", a.PendingWithdrawalCents, a.AvailableCents)
	}
}

// TestWithdrawalInsufficient 可提现不足必须拒绝。
func TestWithdrawalInsufficient(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	_, err := s.RequestWithdrawal(context.Background(), 508, 100, "req")
	if err == nil {
		t.Fatal("可提现不足应拒绝")
	}
}

// TestSettleInsufficient 处理中不足必须拒绝。
func TestSettleInsufficient(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	_, err := s.SettleWithdrawal(context.Background(), 508, 100, "settle")
	if err == nil {
		t.Fatal("处理中不足应拒绝")
	}
}

// TestReferralAuditRequired 审计写失败必须整笔回滚（不允许「钱变了但没留痕」）。
func TestReferralAuditRequired(t *testing.T) {
	s, repo, aud := newReferralSvc(t)
	aud.failWith = errors.New("audit db down")

	_, err := s.AddReward(context.Background(), 508, 1000, "reward")
	if err == nil {
		t.Fatal("审计失败应整笔回滚")
	}
	// 关键：钱不能变
	if repo.accts[508].FrozenCents != 0 {
		t.Fatalf("审计失败时余额不得变动，实际 %d", repo.accts[508].FrozenCents)
	}
}

// TestReferralConcurrentSameAccount 并发加奖励不得丢更新。
func TestReferralConcurrentSameAccount(t *testing.T) {
	s, repo, _ := newReferralSvc(t)
	const n = 30

	var wg sync.WaitGroup
	var errCount int
	var mu sync.Mutex
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.AddReward(context.Background(), 508, 10, "r"); err != nil {
				mu.Lock()
				errCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if errCount > 0 {
		t.Fatalf("%d 次并发中 %d 次失败", n, errCount)
	}
	if repo.accts[508].FrozenCents != n*10 {
		t.Fatalf("冻结 = %d，期望 %d（丢更新）", repo.accts[508].FrozenCents, n*10)
	}
}

// TestReferralNegativeRejected 四列不得为负（迁移文件 CHECK 的应用层对应）。
func TestReferralNegativeRejected(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	// 直接尝试解冻超过冻结额
	if _, err := s.Unfreeze(context.Background(), 508, 1, "x"); err == nil {
		t.Fatal("应拒绝产生负值")
	}
}

// TestReferralRejectsNonPositive 金额必须为正。
func TestReferralRejectsNonPositive(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	ctx := context.Background()
	for _, amt := range []int64{0, -1} {
		if _, err := s.AddReward(ctx, 508, amt, "x"); err == nil {
			t.Errorf("AddReward(%d) 应拒绝", amt)
		}
		if _, err := s.Unfreeze(ctx, 508, amt, "x"); err == nil {
			t.Errorf("Unfreeze(%d) 应拒绝", amt)
		}
	}
}

// TestNewReferralServiceRejectsNil 依赖不得为 nil。
func TestNewReferralServiceRejectsNil(t *testing.T) {
	repo := newMemReferral()
	aud := newMemReferralAuditor()
	if _, err := NewReferralService(nil, aud); err == nil {
		t.Error("nil repo 应报错")
	}
	if _, err := NewReferralService(repo, nil); err == nil {
		t.Error("nil auditor 应报错（变动必须留痕）")
	}
}

// TestReferralTotalSum 总额守恒（四个动作都不改变总额）。
func TestReferralTotalSum(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	ctx := context.Background()
	if _, err := s.AddReward(ctx, 508, 1000, "r"); err != nil {
		t.Fatal(err)
	}
	start := int64(1000)

	steps := []func() error{
		func() error { _, e := s.Unfreeze(ctx, 508, 1000, "u"); return e },
		func() error { _, e := s.RequestWithdrawal(ctx, 508, 400, "req"); return e },
		func() error { _, e := s.RejectWithdrawal(ctx, 508, 100, "rej"); return e },
		func() error { _, e := s.SettleWithdrawal(ctx, 508, 300, "set"); return e },
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("步骤 %d: %v", i, err)
		}
		a, err := s.Get(ctx, 508)
		if err != nil {
			t.Fatal(err)
		}
		if total, terr := a.Total(); terr != nil || total != start {
			t.Fatalf("步骤 %d 后总额 = %d (err=%v)，期望 %d（守恒被破坏）", i, total, terr, start)
		}
	}
}

// TestGetReferralNotFound 不存在的账户返回 ErrReferralAccountNotFound。
//
// **不能用现金账户的 ErrAccountNotFound**：两者是不同的哨兵。
// 断言错哨兵的测试在以前能过，只是因为桩当时返回的也是错的那个——
// 而真实适配器（GetByUser）返回的是 ErrReferralAccountNotFound，
// 于是「桩通过、生产失败」。这正是该测试此前盖住的缺口。
func TestGetReferralNotFound(t *testing.T) {
	s, _, _ := newReferralSvc(t)
	_, err := s.Get(context.Background(), 999)
	if !errors.Is(err, ErrReferralAccountNotFound) {
		t.Fatalf("应返回 ErrReferralAccountNotFound，实际 %v", err)
	}
}

// TestReferralTotalOverflowRejected **LOW 回归**：四列合计溢出必须报错。
func TestReferralTotalOverflowRejected(t *testing.T) {
	a := &ReferralAccount{
		FrozenCents:            math.MaxInt64 - 10,
		AvailableCents:         100,
		PendingWithdrawalCents: 0,
		WithdrawnCents:         0,
	}
	if _, err := a.Total(); err == nil {
		t.Fatal("四列合计溢出必须报错（裸 + 会静默回绕）")
	}
}

// TestAddRewardOpensAccountOnFirstReward：账户不存在时首次入账**必须成功**。
//
// 这是返利链路的核心回归：`referral_accounts` 此前全仓没有任何 INSERT，
// 而 mutate → GetForUpdate 在账户不存在时直接报 ErrReferralAccountNotFound，
// 于是 AddReward / Unfreeze 对「从未有返利账户」的会员永远失败——
// 佣金没有入口，提现链路无钱可提。
func TestAddRewardOpensAccountOnFirstReward(t *testing.T) {
	repo := newMemReferral() // 刻意不预置账户
	aud := newMemReferralAuditor()
	s, err := NewReferralService(repo, aud)
	if err != nil {
		t.Fatalf("NewReferralService: %v", err)
	}

	a, err := s.AddReward(context.Background(), 999, 2500, "首笔推荐奖励")
	if err != nil {
		t.Fatalf("首次入账必须成功（开户在 mutate 内完成）: %v", err)
	}
	if a.FrozenCents != 2500 {
		t.Fatalf("冻结 = %d，期望 2500", a.FrozenCents)
	}
	if repo.accts[999] == nil {
		t.Fatal("必须落库（开户 + 入账）")
	}
	if len(aud.calls) != 1 {
		t.Fatalf("必须留痕 1 次，实际 %d", len(aud.calls))
	}
}

// TestEnsureAccountIdempotent：重复开户无副作用（不重置已有余额）。
func TestEnsureAccountIdempotent(t *testing.T) {
	repo := newMemReferral()
	repo.accts[700] = &ReferralAccount{UserID: 700, FrozenCents: 800, AvailableCents: 200, Version: 5}

	if err := repo.EnsureAccount(context.Background(), 700); err != nil {
		t.Fatalf("EnsureAccount: %v", err)
	}
	a := repo.accts[700]
	if a.FrozenCents != 800 || a.AvailableCents != 200 || a.Version != 5 {
		t.Fatalf("重复开户不得改动已有余额：%+v", a)
	}
}
