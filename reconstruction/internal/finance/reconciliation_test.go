package finance

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memDiffs 是 DiffRepository 的内存实现。
type memDiffs struct {
	mu     sync.Mutex
	diffs  map[string]*ReconciliationDiff // key: objectType|objectID
	nextID uint64
}

func newMemDiffs() *memDiffs {
	return &memDiffs{diffs: map[string]*ReconciliationDiff{}, nextID: 1}
}

func diffKey(objectType string, objectID uint64) string {
	return objectType + "\x00" + itoa(objectID)
}

func (m *memDiffs) Upsert(_ context.Context, d *ReconciliationDiff) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := diffKey(d.ObjectType, d.ObjectID)
	if ex, ok := m.diffs[k]; ok {
		// 同一对象只保留一条：更新期望/实际值与状态
		ex.ExpectedValue = d.ExpectedValue
		ex.ActualValue = d.ActualValue
		ex.Details = d.Details
		if ex.Status != DiffResolved && ex.Status != DiffIgnored {
			ex.Status = d.Status
		}
		return ex.ID, nil
	}
	id := m.nextID
	m.nextID++
	c := *d
	c.ID = id
	m.diffs[k] = &c
	return id, nil
}

func (m *memDiffs) List(_ context.Context, status DiffStatus, limit int) ([]ReconciliationDiff, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ReconciliationDiff
	for _, d := range m.diffs {
		if d.Status == status {
			out = append(out, *d)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// Resolve 条件更新：仅 open → resolved/ignored，返回受影响行数。
func (m *memDiffs) Resolve(_ context.Context, id, operatorID uint64, status DiffStatus, note string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.diffs {
		if d.ID != id {
			continue
		}
		if d.Status != DiffOpen { // CAS：已处理过
			return 0, nil
		}
		d.Status = status
		now := time.Now().UTC()
		d.ResolvedAt = &now
		d.ResolvedBy = &operatorID
		d.ResolutionNote = note
		return 1, nil
	}
	return 0, errors.New("diff not found")
}

func (m *memDiffs) CountOpen(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, d := range m.diffs {
		if d.Status == DiffOpen {
			n++
		}
	}
	return n, nil
}

func newDiffSvc(t *testing.T) (*ReconciliationService, *memDiffs) {
	t.Helper()
	repo := newMemDiffs()
	s, err := NewReconciliationService(repo, func() time.Time {
		return time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewReconciliationService: %v", err)
	}
	return s, repo
}

func testDiff() *ReconciliationDiff {
	return &ReconciliationDiff{
		ObjectType: "finance_account", ObjectID: 314,
		ExpectedValue: "1000", ActualValue: "900",
	}
}

// TestRecordDiff 记录差异。
func TestRecordDiff(t *testing.T) {
	s, repo := newDiffSvc(t)
	id, err := s.Record(context.Background(), testDiff())
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	if id == 0 {
		t.Error("应返回 ID")
	}
	if len(repo.diffs) != 1 {
		t.Fatal("应写入 1 条")
	}
}

// TestRecordSameObjectMerges 同一对象重复上报应更新原记录，不产生重复。
//
// 否则运营无法判断「这是新问题还是老问题」。
func TestRecordSameObjectMerges(t *testing.T) {
	s, repo := newDiffSvc(t)
	ctx := context.Background()

	if _, err := s.Record(ctx, testDiff()); err != nil {
		t.Fatal(err)
	}
	d2 := testDiff()
	d2.ActualValue = "800" // 差异变化了
	if _, err := s.Record(ctx, d2); err != nil {
		t.Fatal(err)
	}
	if len(repo.diffs) != 1 {
		t.Fatalf("同一对象应只有 1 条，实际 %d", len(repo.diffs))
	}
	for _, d := range repo.diffs {
		if d.ActualValue != "800" {
			t.Errorf("应更新为最新实际值，实际 %q", d.ActualValue)
		}
	}
}

// TestRecordRejectsNoDifference 期望值与实际值相同不构成差异。
func TestRecordRejectsNoDifference(t *testing.T) {
	s, _ := newDiffSvc(t)
	d := testDiff()
	d.ActualValue = d.ExpectedValue
	if _, err := s.Record(context.Background(), d); err == nil {
		t.Fatal("无差异不应记录")
	}
}

// TestRecordValidation 入参校验。
func TestRecordValidation(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*ReconciliationDiff)
	}{
		{"空 object_type", func(d *ReconciliationDiff) { d.ObjectType = "" }},
		{"object_id 为 0", func(d *ReconciliationDiff) { d.ObjectID = 0 }},
		{"空期望值", func(d *ReconciliationDiff) { d.ExpectedValue = "" }},
		{"空实际值", func(d *ReconciliationDiff) { d.ActualValue = "" }},
		{"期望值超长", func(d *ReconciliationDiff) { d.ExpectedValue = strings.Repeat("x", 129) }},
		{"非法状态", func(d *ReconciliationDiff) { d.Status = DiffStatus("bogus") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newDiffSvc(t)
			d := testDiff()
			tc.mod(d)
			if _, err := s.Record(context.Background(), d); err == nil {
				t.Error("应报错")
			}
		})
	}
}

// TestListOpen 运营查询待处理差异。
func TestListOpen(t *testing.T) {
	s, _ := newDiffSvc(t)
	ctx := context.Background()
	for i := uint64(1); i <= 3; i++ {
		d := testDiff()
		d.ObjectID = i
		if _, err := s.Record(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.ListOpen(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("应列出 3 条，实际 %d", len(list))
	}
}

// TestResolveDiffRequiresOperatorAndNote 处理差异必须记录操作人与理由。
func TestResolveDiffRequiresOperatorAndNote(t *testing.T) {
	s, _ := newDiffSvc(t)
	ctx := context.Background()
	id, err := s.Record(ctx, testDiff())
	if err != nil {
		t.Fatal(err)
	}

	if rerr := s.Resolve(ctx, id, 0, DiffResolved, "note"); rerr == nil {
		t.Error("缺操作人应报错")
	}
	if rerr := s.Resolve(ctx, id, 1, DiffResolved, ""); rerr == nil {
		t.Error("缺理由应报错")
	}
	if rerr := s.Resolve(ctx, id, 1, DiffOpen, "note"); rerr == nil {
		t.Error("不能把状态设为 open（那是未处理）")
	}
	if rerr := s.Resolve(ctx, 0, 1, DiffResolved, "note"); rerr == nil {
		t.Error("ID 为 0 应报错")
	}
}

// TestResolveSuccess 正常处理。
func TestResolveSuccess(t *testing.T) {
	s, repo := newDiffSvc(t)
	ctx := context.Background()
	id, recErr := s.Record(ctx, testDiff())
	if recErr != nil {
		t.Fatal(recErr)
	}

	if rerr := s.Resolve(ctx, id, 1, DiffResolved, "已在台账补记 calibration 行"); rerr != nil {
		t.Fatalf("Resolve: %v", rerr)
	}
	for _, d := range repo.diffs {
		if d.Status != DiffResolved {
			t.Errorf("状态 = %s", d.Status)
		}
		if d.ResolvedBy == nil || *d.ResolvedBy != 1 {
			t.Error("应记录操作人")
		}
		if d.ResolutionNote == "" {
			t.Error("应记录理由")
		}
	}
}

// TestResolveCannotReResolve 已处理的差异不得重复处理（防止覆盖原始意见）。
func TestResolveCannotReResolve(t *testing.T) {
	s, _ := newDiffSvc(t)
	ctx := context.Background()
	id, recErr := s.Record(ctx, testDiff())
	if recErr != nil {
		t.Fatal(recErr)
	}

	if rerr := s.Resolve(ctx, id, 1, DiffResolved, "first"); rerr != nil {
		t.Fatal(rerr)
	}
	if rerr := s.Resolve(ctx, id, 2, DiffIgnored, "second"); rerr == nil {
		t.Fatal("已处理的差异不应可再次处理")
	}
}

// TestRequireCleanFromGate 门禁：存在未处理差异时必须报错。
func TestRequireCleanFromGate(t *testing.T) {
	s, _ := newDiffSvc(t)
	ctx := context.Background()

	// 初始无差异 → 通过
	if err := s.RequireClean(ctx); err != nil {
		t.Fatalf("无差异应通过: %v", err)
	}

	id, recErr := s.Record(ctx, testDiff())
	if recErr != nil {
		t.Fatal(recErr)
	}
	err := s.RequireClean(ctx)
	if err == nil {
		t.Fatal("有未处理差异时门禁应失败")
	}
	if !strings.Contains(err.Error(), "1 条未处理") {
		t.Errorf("错误应说明数量: %v", err)
	}

	// 处理后通过
	if rerr := s.Resolve(ctx, id, 1, DiffResolved, "已核实"); rerr != nil {
		t.Fatal(rerr)
	}
	if err := s.RequireClean(ctx); err != nil {
		t.Fatalf("处理完应通过: %v", err)
	}
}

// TestOpenCount 统计未处理差异。
func TestOpenCount(t *testing.T) {
	s, _ := newDiffSvc(t)
	ctx := context.Background()
	for i := uint64(1); i <= 5; i++ {
		d := testDiff()
		d.ObjectID = i
		if _, err := s.Record(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.OpenCount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("未处理数 = %d，期望 5", n)
	}
}

// TestNewReconciliationServiceRejectsNil nil 仓储必须报错。
func TestNewReconciliationServiceRejectsNil(t *testing.T) {
	if _, err := NewReconciliationService(nil, nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// TestDiffStatusValid 状态校验。
func TestDiffStatusValid(t *testing.T) {
	for _, s := range []DiffStatus{DiffOpen, DiffResolved, DiffIgnored} {
		if !s.Valid() {
			t.Errorf("%q 应合法", s)
		}
	}
	for _, s := range []DiffStatus{"", "pending", "OPEN"} {
		if s.Valid() {
			t.Errorf("%q 不应合法", s)
		}
	}
}

// TestRecordPropagatesRepoError 仓储错误必须传播，且不得被伪造成业务错误。
//
// 旧写法在 `errs.As(err) != nil` 分支里只 `t.Logf` 错误码，等于「匹配与否都通过」
// （审计 TEST-VOID-1）。仓储层的 "db down" 是**基础设施故障**：
// Record 原样返回它，errs.From 会归一成 PLT_INTERNAL；若哪天有人把它
// 包成 FIN_* 业务码，客户端就会以为是自己请求错了而不再重试——这里钉死这一点。
func TestRecordPropagatesRepoError(t *testing.T) {
	repo := &failingDiffs{}
	s, serr := NewReconciliationService(repo, nil)
	if serr != nil {
		t.Fatal(serr)
	}
	_, err := s.Record(context.Background(), testDiff())
	if err == nil {
		t.Fatal("仓储错误应传播")
	}
	if !strings.Contains(err.Error(), "db down") {
		t.Fatalf("必须保留底层错误（否则无法定位根因），实际 %v", err)
	}
	if e := errs.As(err); e != nil {
		t.Fatalf("仓储故障不得被包装成业务错误码（实际 %s），否则客户端会误当成请求错误", e.Code)
	}
	if code := errs.From(err).Code; code != errs.CodePLTInternal {
		t.Fatalf("仓储故障应归一为 %s，实际 %s", errs.CodePLTInternal, code)
	}
}

type failingDiffs struct{}

func (failingDiffs) Upsert(context.Context, *ReconciliationDiff) (uint64, error) {
	return 0, errors.New("db down")
}
func (failingDiffs) List(context.Context, DiffStatus, int) ([]ReconciliationDiff, error) {
	return nil, nil
}
func (failingDiffs) Resolve(context.Context, uint64, uint64, DiffStatus, string) (int64, error) {
	return 0, nil
}
func (failingDiffs) CountOpen(context.Context) (int64, error) { return 0, nil }

// TestRecordRejectsPreResolvedStatus **自查发现的缺陷**。
//
// Record 只应由对账任务（发现差异）调用，创建时必须为 open。
// 允许直接写 resolved/ignored 会绕过 Resolve 的「操作人 + 理由」校验，
// 留下一条无人负责的「已处理」记录。
func TestRecordRejectsPreResolvedStatus(t *testing.T) {
	for _, st := range []DiffStatus{DiffResolved, DiffIgnored} {
		t.Run(string(st), func(t *testing.T) {
			s, _ := newDiffSvc(t)
			d := testDiff()
			d.Status = st
			if _, err := s.Record(context.Background(), d); err == nil {
				t.Fatalf("创建时状态为 %q 应被拒绝（会绕过操作人与理由校验）", st)
			}
		})
	}
}

// TestRecordForcesOpen 即使传入 open 也归一化为 open。
func TestRecordForcesOpen(t *testing.T) {
	s, repo := newDiffSvc(t)
	d := testDiff()
	d.Status = DiffOpen
	if _, err := s.Record(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	for _, rec := range repo.diffs {
		if rec.Status != DiffOpen {
			t.Errorf("状态 = %q，期望 open", rec.Status)
		}
	}
}

// TestDoubleResolveDiffRejected 差异重复处理必须被拒（不能覆盖首条意见）。
func TestDoubleResolveDiffRejected(t *testing.T) {
	s, _ := newDiffSvc(t)
	ctx := context.Background()
	id, rerr := s.Record(ctx, testDiff())
	if rerr != nil {
		t.Fatal(rerr)
	}

	if err := s.Resolve(ctx, id, 1, DiffResolved, "处理人A"); err != nil {
		t.Fatalf("首次处理应成功: %v", err)
	}
	if err := s.Resolve(ctx, id, 2, DiffIgnored, "处理人B"); err == nil {
		t.Fatal("重复处理必须被拒（否则覆盖原始处理意见）")
	}
}
