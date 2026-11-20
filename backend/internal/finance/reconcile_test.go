package finance

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeReconcileRepo 用内存数据模拟对账数据源。
type fakeReconcileRepo struct {
	userIDs []uint64
	balance map[uint64]int64
	ledger  map[uint64]int64
	lots    map[uint64]int64
	broken  map[uint64]uint64
	balErr  error
}

func (f *fakeReconcileRepo) ListAccountUserIDs(context.Context) ([]uint64, error) {
	return f.userIDs, nil
}

func (f *fakeReconcileRepo) AccountBalance(_ context.Context, uid uint64) (int64, error) {
	if f.balErr != nil {
		return 0, f.balErr
	}
	return f.balance[uid], nil
}

func (f *fakeReconcileRepo) SumLedgerChanges(_ context.Context, uid uint64) (int64, error) {
	return f.ledger[uid], nil
}

func (f *fakeReconcileRepo) SumLotRemaining(_ context.Context, uid uint64) (int64, error) {
	return f.lots[uid], nil
}

func (f *fakeReconcileRepo) CheckLedgerChain(_ context.Context, uid uint64) (uint64, error) {
	return f.broken[uid], nil
}

func newReconcileSvc(t *testing.T, repo ReconcileRepository) (*ReconcileService, *memDiffs) {
	t.Helper()
	diffs := newMemDiffs()
	rs, err := NewReconciliationService(diffs, nil)
	if err != nil {
		t.Fatalf("NewReconciliationService: %v", err)
	}
	s, err := NewReconcileService(repo, rs)
	if err != nil {
		t.Fatalf("NewReconcileService: %v", err)
	}
	return s, diffs
}

// TestReconcileAllConsistent 全部一致时 OK。
func TestReconcileAllConsistent(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{508, 509},
		balance: map[uint64]int64{508: 10000, 509: 500},
		ledger:  map[uint64]int64{508: 10000, 509: 500},
		lots:    map[uint64]int64{508: 10000, 509: 500},
		broken:  map[uint64]uint64{},
	}
	s, diffs := newReconcileSvc(t, repo)

	res, err := s.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.OK() {
		t.Fatalf("应一致，实际差异: %+v", res.Diffs)
	}
	if res.AccountsChecked != 2 {
		t.Errorf("检查账户数 = %d", res.AccountsChecked)
	}
	if res.LedgerSumCents != 10500 || res.AccountSumCents != 10500 {
		t.Errorf("汇总 = %d/%d", res.LedgerSumCents, res.AccountSumCents)
	}
	// 无差异时不应写入任何差异记录
	if len(diffs.diffs) != 0 {
		t.Errorf("一致时不应写差异，实际 %d 条", len(diffs.diffs))
	}
}

// TestReconcileDetectsLedgerMismatch 台账汇总与余额不一致必须被检出。
func TestReconcileDetectsLedgerMismatch(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{508},
		balance: map[uint64]int64{508: 10000},
		ledger:  map[uint64]int64{508: 9900}, // 差 100
		lots:    map[uint64]int64{508: 10000},
		broken:  map[uint64]uint64{},
	}
	s, diffs := newReconcileSvc(t, repo)

	res, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.OK() {
		t.Fatal("应检出差异")
	}
	if len(res.Diffs) != 1 {
		t.Fatalf("应 1 条差异，实际 %d: %+v", len(res.Diffs), res.Diffs)
	}
	d := res.Diffs[0]
	if d.Kind != DiffKindLedgerVsAccount {
		t.Errorf("差异类型 = %q", d.Kind)
	}
	if d.Expected != 9900 || d.Actual != 10000 {
		t.Errorf("expected/actual = %d/%d", d.Expected, d.Actual)
	}
	// 差异必须落库（进入运营处理流程）
	if len(diffs.diffs) != 1 {
		t.Fatalf("差异应落库，实际 %d 条", len(diffs.diffs))
	}
	for _, rec := range diffs.diffs {
		if rec.Status != DiffOpen {
			t.Errorf("差异状态应为 open，实际 %q", rec.Status)
		}
	}
}

// TestReconcileDetectsLotsMismatch 批次剩余与余额不一致必须被检出。
func TestReconcileDetectsLotsMismatch(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{508},
		balance: map[uint64]int64{508: 10000},
		ledger:  map[uint64]int64{508: 10000},
		lots:    map[uint64]int64{508: 9500},
		broken:  map[uint64]uint64{},
	}
	s, _ := newReconcileSvc(t, repo)

	res, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diffs) != 1 || res.Diffs[0].Kind != DiffKindLotsVsAccount {
		t.Fatalf("应检出批次差异: %+v", res.Diffs)
	}
}

// TestReconcileDetectsBrokenChain 台账 balance_after 链条断裂必须被检出。
func TestReconcileDetectsBrokenChain(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{508},
		balance: map[uint64]int64{508: 10000},
		ledger:  map[uint64]int64{508: 10000},
		lots:    map[uint64]int64{508: 10000},
		broken:  map[uint64]uint64{508: 12345},
	}
	s, _ := newReconcileSvc(t, repo)

	res, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diffs) != 1 || res.Diffs[0].Kind != DiffKindLedgerChain {
		t.Fatalf("应检出链条断裂: %+v", res.Diffs)
	}
	if !strings.Contains(res.Diffs[0].Note, "12345") {
		t.Errorf("应指出断裂行号: %q", res.Diffs[0].Note)
	}
}

// TestReconcileChainDiffRecordsEntryID 链条断裂落库时用**行号**而非金额（金额字段对它无意义）。
func TestReconcileChainDiffRecordsEntryID(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{508},
		balance: map[uint64]int64{508: 100},
		ledger:  map[uint64]int64{508: 100},
		lots:    map[uint64]int64{508: 100},
		broken:  map[uint64]uint64{508: 9876543210},
	}
	s, diffs := newReconcileSvc(t, repo)

	if _, err := s.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(diffs.diffs) != 1 {
		t.Fatalf("应落库 1 条，实际 %d", len(diffs.diffs))
	}
	for _, rec := range diffs.diffs {
		if rec.ActualValue != "9876543210" {
			t.Errorf("实际值应为行号 9876543210，实际 %q", rec.ActualValue)
		}
		if rec.ExpectedValue != "0" {
			t.Errorf("期望值应为 0，实际 %q", rec.ExpectedValue)
		}
	}
}

// TestReconcileMultipleDiffsPerUser 同一用户可同时有多类差异。
func TestReconcileMultipleDiffsPerUser(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{508},
		balance: map[uint64]int64{508: 10000},
		ledger:  map[uint64]int64{508: 9900},
		lots:    map[uint64]int64{508: 9500},
		broken:  map[uint64]uint64{508: 777},
	}
	s, _ := newReconcileSvc(t, repo)

	res, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diffs) != 3 {
		t.Fatalf("应有 3 条差异（三类各一），实际 %d: %+v", len(res.Diffs), res.Diffs)
	}
}

// TestVerifyGatePasses 门禁通过。
func TestVerifyGatePasses(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{508},
		balance: map[uint64]int64{508: 100},
		ledger:  map[uint64]int64{508: 100},
		lots:    map[uint64]int64{508: 100},
		broken:  map[uint64]uint64{},
	}
	s, _ := newReconcileSvc(t, repo)
	if err := s.VerifyGate(context.Background()); err != nil {
		t.Fatalf("门禁应通过: %v", err)
	}
}

// TestVerifyGateFailsOnDiff 有差异时门禁失败，且错误信息包含摘要。
func TestVerifyGateFailsOnDiff(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{508},
		balance: map[uint64]int64{508: 100},
		ledger:  map[uint64]int64{508: 90},
		lots:    map[uint64]int64{508: 100},
		broken:  map[uint64]uint64{},
	}
	s, _ := newReconcileSvc(t, repo)

	err := s.VerifyGate(context.Background())
	if err == nil {
		t.Fatal("有差异时门禁应失败")
	}
	for _, want := range []string{"1 条差异", "user=508", "kind=ledger_vs_account"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误信息应包含 %q: %v", want, err)
		}
	}
}

// TestVerifyGateFailsOnEmptySet **空集不能证明一致性**。
//
// 一个账户都没检查就报「通过」是假绿——这是门禁最容易自欺的地方。
func TestVerifyGateFailsOnEmptySet(t *testing.T) {
	repo := &fakeReconcileRepo{userIDs: []uint64{}}
	s, _ := newReconcileSvc(t, repo)

	err := s.VerifyGate(context.Background())
	if err == nil {
		t.Fatal("没有账户时门禁不应通过（空集不能证明一致性）")
	}
	if !strings.Contains(err.Error(), "空集") {
		t.Errorf("文案应说明空集: %v", err)
	}
}

// TestRunPropagatesRepoError 仓储错误必须传播（不能当成「一致」）。
func TestRunPropagatesRepoError(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{508},
		balance: map[uint64]int64{},
		balErr:  errors.New("db down"),
	}
	s, _ := newReconcileSvc(t, repo)

	if _, err := s.Run(context.Background()); err == nil {
		t.Fatal("仓储错误应传播")
	}
}

// TestNewReconcileServiceRejectsNil 依赖不得为 nil。
func TestNewReconcileServiceRejectsNil(t *testing.T) {
	repo := &fakeReconcileRepo{}
	diffs := newMemDiffs()
	rs, serr := NewReconciliationService(diffs, nil)
	if serr != nil {
		t.Fatal(serr)
	}
	if _, err := NewReconcileService(nil, rs); err == nil {
		t.Error("nil repo 应报错")
	}
	if _, err := NewReconcileService(repo, nil); err == nil {
		t.Error("nil diffs 应报错（差异必须落库）")
	}
}

// TestReconcileStableOrder 复跑结果稳定（用户按 ID 升序处理）。
func TestReconcileStableOrder(t *testing.T) {
	repo := &fakeReconcileRepo{
		userIDs: []uint64{900, 100, 500}, // 乱序输入
		balance: map[uint64]int64{900: 1, 100: 2, 500: 3},
		ledger:  map[uint64]int64{900: 0, 100: 0, 500: 0}, // 全部不一致
		lots:    map[uint64]int64{900: 1, 100: 2, 500: 3},
		broken:  map[uint64]uint64{},
	}
	s, _ := newReconcileSvc(t, repo)

	res, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var order []uint64
	for _, d := range res.Diffs {
		order = append(order, d.UserID)
	}
	want := []uint64{100, 500, 900}
	if len(order) != len(want) {
		t.Fatalf("差异数 = %d，期望 %d", len(order), len(want))
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("顺序 = %v，期望 %v（复跑必须稳定）", order, want)
		}
	}
}
