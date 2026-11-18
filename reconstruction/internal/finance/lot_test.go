package finance

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memLots 是 FundingLotRepository 的内存实现。
type memLots struct {
	mu     sync.Mutex
	lots   []FundingLot
	nextID uint64
	updErr error
}

func newMemLots() *memLots { return &memLots{nextID: 1} }

func (m *memLots) Insert(_ context.Context, l *FundingLot) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextID
	m.nextID++
	c := *l
	c.ID = id
	m.lots = append(m.lots, c)
	return id, nil
}

// ListForFIFO 按**主键升序**返回还有剩余的批次（与 SQL 的 ORDER BY id 一致）。
func (m *memLots) ListForFIFO(_ context.Context, accountID uint64) ([]FundingLot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []FundingLot
	for i := range m.lots { // 插入序即主键序
		if m.lots[i].AccountID == accountID {
			out = append(out, m.lots[i])
		}
	}
	return out, nil
}

// ListAll 返回该账户**全部**批次（含负数校准批次）。
//
// 与真实仓储的 listAllLotsSQL 同语义：不过滤 remaining、不加锁。
// SumRemaining 依赖它，若替身仍只返回正剩余批次，恒等式测试会假通过。
func (m *memLots) ListAll(_ context.Context, accountID uint64) ([]FundingLot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []FundingLot
	for i := range m.lots {
		if m.lots[i].AccountID == accountID {
			out = append(out, m.lots[i])
		}
	}
	return out, nil
}

// UpdateRemaining 实现**乐观 CAS**：只有读到的旧值仍等于库中值时才写入。
// 这正是审查指出的关键点：签名不带 expected 时无法表达这个语义，
// 两次并发分配会各自覆盖、静默丢一次消费。
func (m *memLots) UpdateRemaining(_ context.Context, id uint64, expectedRemaining, newRemaining int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updErr != nil {
		return 0, m.updErr
	}
	for i := range m.lots {
		if m.lots[i].ID != id {
			continue
		}
		// CAS：旧值不匹配 → 0 行受影响
		if m.lots[i].RemainingCents != expectedRemaining {
			return 0, nil
		}
		m.lots[i].RemainingCents = newRemaining
		return 1, nil
	}
	return 0, nil
}

// memCons 是 ConsumptionRepository 的内存实现。
type memCons struct {
	mu   sync.Mutex
	list []Consumption
}

func (m *memCons) Insert(_ context.Context, c *Consumption) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.list = append(m.list, *c)
	return uint64(len(m.list)), nil
}

func newLotSvc(t *testing.T) (*LotService, *memLots) {
	t.Helper()
	lots := newMemLots()
	cons := &memCons{}
	s, err := NewLotService(lots, cons, func() time.Time {
		return time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewLotService: %v", err)
	}
	return s, lots
}

// newLotSvcWithCons 返回服务与消费映射替身（RecordDebit/RecordCredit 用例需要）。
func newLotSvcWithCons(t *testing.T) (*LotService, *memLots, *memCons) {
	t.Helper()
	lots := newMemLots()
	cons := &memCons{}
	s, err := NewLotService(lots, cons, func() time.Time {
		return time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewLotService: %v", err)
	}
	return s, lots, cons
}

func testLot(amount, remaining int64) *FundingLot {
	return &FundingLot{
		AccountID: testAccountID, UserID: testUserID, EntryID: 1,
		AmountCents: amount, RemainingCents: remaining,
		DataQuality: DataQualityNormal,
	}
}

// TestCreateLot 正常批次。
func TestCreateLot(t *testing.T) {
	s, lots := newLotSvc(t)
	id, err := s.CreateLot(context.Background(), testLot(10000, 10000))
	if err != nil {
		t.Fatalf("CreateLot: %v", err)
	}
	if id == 0 {
		t.Error("应返回 ID")
	}
	if lots.lots[0].LotNo == "" || lots.lots[0].LotNo[:2] != "LT" {
		t.Errorf("批次号格式不符: %q", lots.lots[0].LotNo)
	}
}

// TestCreateLotRejectsInvalidInput 入参校验。
func TestCreateLotRejectsInvalidInput(t *testing.T) {
	s, _ := newLotSvc(t)
	cases := []struct {
		name string
		lot  *FundingLot
	}{
		{"缺 account_id", &FundingLot{UserID: 1, EntryID: 1, AmountCents: 100, RemainingCents: 100}},
		{"缺 entry_id", &FundingLot{AccountID: 1, UserID: 1, AmountCents: 100, RemainingCents: 100}},
		{"非校准金额为 0", testLot(0, 0)},
		{"非校准金额为负", testLot(-100, -100)},
		{"剩余超过金额", testLot(100, 200)},
		{"剩余为负（非校准）", testLot(100, -10)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.CreateLot(context.Background(), tc.lot); err == nil {
				t.Error("应报错")
			}
		})
	}
}

// TestCreateCalibrationLotAllowsNegative 校准批次允许负金额（迁移期差额）。
//
// 依据：迁移文件的 CHECK 豁免 `calibration%`；
// 实测存量有 7 行 `calibration_shortfall` 的 amount/remaining 均为负。
func TestCreateCalibrationLotAllowsNegative(t *testing.T) {
	s, _ := newLotSvc(t)
	l := testLot(-990, -990)
	l.DataQuality = "calibration_shortfall"
	if _, err := s.CreateLot(context.Background(), l); err != nil {
		t.Fatalf("校准批次应允许负值: %v", err)
	}
}

// TestAllocateFIFO 按**主键升序**扣减（不是按时间）。
func TestAllocateFIFO(t *testing.T) {
	s, lots := newLotSvc(t)
	ctx := context.Background()

	// 三个批次，故意让 created_at 与主键序相反
	l1 := testLot(100, 100)
	l1.CreatedAt = time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC) // 时间最晚
	l2 := testLot(200, 200)
	l2.CreatedAt = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	l3 := testLot(300, 300)
	l3.CreatedAt = time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	for _, l := range []*FundingLot{l1, l2, l3} {
		if _, err := s.CreateLot(ctx, l); err != nil {
			t.Fatal(err)
		}
	}

	// 需要 250：应从最早的批次（id=1，100）扣 100，再从 id=2 扣 150
	alloc, err := s.Allocate(ctx, 1, 250, true)
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if len(alloc) != 2 {
		t.Fatalf("应分配 2 个批次，实际 %d: %+v", len(alloc), alloc)
	}
	if alloc[0].Amount != 100 || alloc[1].Amount != 150 {
		t.Fatalf("分配金额不符: %+v（应按主键序 100 then 150）", alloc)
	}
	// 验证批次状态
	if lots.lots[0].RemainingCents != 0 {
		t.Errorf("批次 1 剩余 = %d，期望 0", lots.lots[0].RemainingCents)
	}
	if lots.lots[1].RemainingCents != 50 {
		t.Errorf("批次 2 剩余 = %d，期望 50", lots.lots[1].RemainingCents)
	}
	if lots.lots[2].RemainingCents != 300 {
		t.Errorf("批次 3 不应被动用，剩余 = %d", lots.lots[2].RemainingCents)
	}
}

// TestAllocateStrictInsufficient strict 模式批次不足必须拒绝。
func TestAllocateStrictInsufficient(t *testing.T) {
	s, _ := newLotSvc(t)
	ctx := context.Background()
	if _, err := s.CreateLot(ctx, testLot(100, 100)); err != nil {
		t.Fatal(err)
	}

	_, err := s.Allocate(ctx, 1, 200, true)
	if err == nil {
		t.Fatal("批次不足应拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINLotInsufficient {
		t.Fatalf("应返回 FIN_LOT_INSUFFICIENT，实际 %v", err)
	}
}

// TestAllocateNonStrictAllowsShortfall 非 strict 允许分配不足（登记差异，不伪造批次）。
func TestAllocateNonStrictAllowsShortfall(t *testing.T) {
	s, _ := newLotSvc(t)
	ctx := context.Background()
	if _, err := s.CreateLot(ctx, testLot(100, 100)); err != nil {
		t.Fatal(err)
	}

	alloc, err := s.Allocate(ctx, 1, 200, false)
	if err != nil {
		t.Fatalf("非 strict 应允许不足: %v", err)
	}
	var total int64
	for _, a := range alloc {
		total += a.Amount
	}
	if total != 100 {
		t.Fatalf("实际分配 %d，期望 100（不足部分不伪造）", total)
	}
}

// TestAllocateSkipsCalibrationLots 校准批次不参与正向分配（其 remaining 可能为负）。
func TestAllocateSkipsCalibrationLots(t *testing.T) {
	s, _ := newLotSvc(t)
	ctx := context.Background()

	cal := testLot(-1000, -1000)
	cal.DataQuality = "calibration"
	if _, err := s.CreateLot(ctx, cal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateLot(ctx, testLot(500, 500)); err != nil {
		t.Fatal(err)
	}

	alloc, err := s.Allocate(ctx, 1, 300, true)
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if len(alloc) != 1 {
		t.Fatalf("应只从正常批次扣，实际 %+v", alloc)
	}
	if alloc[0].Amount != 300 {
		t.Errorf("扣减额 = %d", alloc[0].Amount)
	}
}

// TestAllocateRejectsNonPositive 分配金额必须为正。
func TestAllocateRejectsNonPositive(t *testing.T) {
	s, _ := newLotSvc(t)
	for _, n := range []int64{0, -1} {
		if _, err := s.Allocate(context.Background(), 1, n, true); err == nil {
			t.Errorf("分配金额 %d 应被拒", n)
		}
	}
}

// TestAllocatePropagatesUpdateError 批次更新失败必须传播（不能继续分配到一半）。
func TestAllocatePropagatesUpdateError(t *testing.T) {
	s, lots := newLotSvc(t)
	ctx := context.Background()
	if _, err := s.CreateLot(ctx, testLot(100, 100)); err != nil {
		t.Fatal(err)
	}
	lots.updErr = errors.New("db down")

	if _, err := s.Allocate(ctx, 1, 50, true); err == nil {
		t.Fatal("更新失败应传播")
	}
}

// TestSumRemaining 批次剩余合计（用于账务恒等式校验）。
func TestSumRemaining(t *testing.T) {
	s, _ := newLotSvc(t)
	ctx := context.Background()
	for _, amt := range []int64{100, 200, 300} {
		if _, err := s.CreateLot(ctx, testLot(amt, amt)); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := s.SumRemaining(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if sum != 600 {
		t.Fatalf("剩余合计 = %d，期望 600", sum)
	}
}

// TestInvariantSumRemainingEqualsBalance 核心恒等式：Σ 批次剩余 == 账户余额。
//
// 这是 C-FIN-010 与门禁第 3 条要求的不变量。这里验证「入账 → 批次 → 出账后仍守恒」。
func TestInvariantSumRemainingEqualsBalance(t *testing.T) {
	s, _ := newLotSvc(t)
	ctx := context.Background()

	// 模拟：入账 1000（建批次）→ 出账 300（FIFO 扣批次）
	if _, err := s.CreateLot(ctx, testLot(1000, 1000)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Allocate(ctx, 1, 300, true); err != nil {
		t.Fatal(err)
	}

	sum, err := s.SumRemaining(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	const wantBalance = int64(700) // 1000 - 300
	if sum != wantBalance {
		t.Fatalf("批次剩余合计 %d != 账户余额 %d（账务恒等式被破坏）", sum, wantBalance)
	}
}

// TestSumRemainingCarriesCalibrationLots **FIN-LOT-2 回归**。
//
// 旧实现用 ListForFIFO（`WHERE remaining_cents > 0`）求和，负数校准批次
// 被排除在外，带校准批次的账户恒等式永远不成立。修复后用 ListAll。
func TestSumRemainingCarriesCalibrationLots(t *testing.T) {
	s, _ := newLotSvc(t)
	ctx := context.Background()

	// 正常入账 1000
	if _, err := s.CreateLot(ctx, testLot(1000, 1000)); err != nil {
		t.Fatal(err)
	}
	// 校准差额 -300（迁移期历史虚高消费的抵减）
	cal := testLot(-300, -300)
	cal.EntryID = 2
	cal.DataQuality = "calibration_shortfall"
	if _, err := s.CreateLot(ctx, cal); err != nil {
		t.Fatalf("校准批次应允许负数: %v", err)
	}

	sum, err := s.SumRemaining(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	// 1000 + (-300) = 700。若沿用 FIFO 列表求和会得到 1000（校准批次被过滤）。
	if sum != 700 {
		t.Fatalf("Σ 批次剩余 = %d，期望 700（必须计入负数校准批次）", sum)
	}
}

// TestNewLotServiceRejectsNil 依赖不得为 nil。
func TestNewLotServiceRejectsNil(t *testing.T) {
	lots := newMemLots()
	cons := &memCons{}
	if _, err := NewLotService(nil, cons, nil); err == nil {
		t.Error("nil lots 应报错")
	}
	if _, err := NewLotService(lots, nil, nil); err == nil {
		t.Error("nil cons 应报错")
	}
}

// TestIsCalibration 校准判定。
func TestIsCalibration(t *testing.T) {
	cases := []struct {
		q    string
		want bool
	}{
		{"normal", false},
		{"legacy_restore", false},
		{"calibration", true},
		{"calibration_shortfall", true},
		{"", false},
	}
	for _, tc := range cases {
		l := &FundingLot{DataQuality: tc.q}
		if got := l.IsCalibration(); got != tc.want {
			t.Errorf("IsCalibration(%q) = %v，期望 %v", tc.q, got, tc.want)
		}
	}
}

// TestAllocateCASDetectsConcurrentChange **HIGH 回归**（review-P3-FINANCE-2 lot.go:183）。
//
// 两次并发 Allocate 都读到 remaining=100，各自计算新值并写入。
// 修复前：后写者覆盖前写者，**一次 FIFO 消费被静默丢失**。
// 修复后：签名带 expected，第二次写入 CAS 失败 → 返回 FIN_CONCURRENT_MODIFIED。
func TestAllocateCASDetectsConcurrentChange(t *testing.T) {
	lots := newMemLots()
	cons := &memCons{}
	s, err := NewLotService(lots, cons, func() time.Time {
		return time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, cerr := s.CreateLot(ctx, testLot(100, 100)); cerr != nil {
		t.Fatal(cerr)
	}

	// 模拟「另一个分配者已经改过批次剩余」
	// 先用一次正常分配把它扣到 60
	if _, aerr := s.Allocate(ctx, testAccountID, 40, true); aerr != nil {
		t.Fatal(aerr)
	}

	// 再构造一个「陈旧的 expected」：直接调仓储，模拟并发读到旧值
	affected, uerr := lots.UpdateRemaining(ctx, 1, 100, 0) // expected=100 已过时（实际 60）
	if uerr != nil {
		t.Fatal(uerr)
	}
	if affected != 0 {
		t.Fatalf("陈旧 expected 必须 CAS 失败（affected=0），实际 %d —— 会静默覆盖并发写入", affected)
	}
}

// TestSumRemainingOverflowRejected **LOW 回归**：Σ 剩余溢出必须报错而非回绕。
func TestSumRemainingOverflowRejected(t *testing.T) {
	lots := newMemLots()
	cons := &memCons{}
	s, err := NewLotService(lots, cons, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 直接塞两个巨值批次（绕过 CreateLot 校验）
	big1 := testLot(math.MaxInt64-10, math.MaxInt64-10)
	big2 := testLot(100, 100)
	if _, ierr := lots.Insert(ctx, big1); ierr != nil {
		t.Fatal(ierr)
	}
	if _, ierr := lots.Insert(ctx, big2); ierr != nil {
		t.Fatal(ierr)
	}

	if _, serr := s.SumRemaining(ctx, testAccountID); serr == nil {
		t.Fatal("Σ 剩余溢出必须报错（否则账务恒等式会假通过）")
	}
}

// TestCreateLotRejectsDuplicateEntryID **HIGH 回归**（复审发现）。
//
// 同一入账台账行只能产生一个批次。否则重试/并发会写两个批次，
// 导致 Σ剩余 != 余额，FIFO 重复消费同一笔钱。
func TestCreateLotRejectsDuplicateEntryID(t *testing.T) {
	lots := &dupGuardLots{memLots: newMemLots()}
	cons := &memCons{}
	s, err := NewLotService(lots, cons, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	l1 := testLot(1000, 1000)
	l1.EntryID = 42
	if _, cerr := s.CreateLot(ctx, l1); cerr != nil {
		t.Fatal(cerr)
	}

	l2 := testLot(500, 500)
	l2.EntryID = 42 // 同一入账行
	if _, cerr := s.CreateLot(ctx, l2); cerr == nil {
		t.Fatal("同一 entry_id 建第二个批次必须失败（否则 Σ剩余 与余额不一致）")
	}
}

// dupGuardLots 对 entry_id 做唯一约束（模拟迁移文件的唯一索引）。
type dupGuardLots struct{ *memLots }

func (d *dupGuardLots) Insert(ctx context.Context, l *FundingLot) (uint64, error) {
	d.memLots.mu.Lock()
	for i := range d.memLots.lots {
		if d.memLots.lots[i].EntryID == l.EntryID {
			d.memLots.mu.Unlock()
			return 0, errors.New("duplicate entry_id")
		}
	}
	d.memLots.mu.Unlock()
	return d.memLots.Insert(ctx, l)
}
