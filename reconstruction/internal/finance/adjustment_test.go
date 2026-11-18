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

// memAdjustments 是 ManualAdjustmentRepository 的内存实现。
type memAdjustments struct {
	mu     sync.Mutex
	items  map[uint64]*ManualAdjustment
	nextID uint64
}

func newMemAdjustments() *memAdjustments {
	return &memAdjustments{items: map[uint64]*ManualAdjustment{}, nextID: 1}
}

func (m *memAdjustments) Insert(_ context.Context, a *ManualAdjustment) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextID
	m.nextID++
	c := *a
	c.ID = id
	m.items[id] = &c
	return id, nil
}

func (m *memAdjustments) Get(_ context.Context, id uint64) (*ManualAdjustment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.items[id]
	if !ok {
		return nil, errs.New(errs.CodePLTNotFound, "调账单不存在")
	}
	c := *a
	return &c, nil
}

// Approve 实现状态 CAS：仅 pending → approved，且返回受影响行数。
func (m *memAdjustments) Approve(_ context.Context, id, approverID uint64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.items[id]
	if !ok {
		return 0, errors.New("not found")
	}
	if a.Status != AdjPending { // CAS：状态已变 → 0 行
		return 0, nil
	}
	now := time.Now().UTC()
	a.Status = AdjApproved
	a.ApprovedBy = &approverID
	a.ApprovedAt = &now
	return 1, nil
}

func (m *memAdjustments) Reject(_ context.Context, id, approverID uint64, reason string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.items[id]
	if !ok {
		return 0, errors.New("not found")
	}
	if a.Status != AdjPending {
		return 0, nil
	}
	a.Status = AdjRejected
	a.ApprovedBy = &approverID
	a.Reason = a.Reason + " | rejected: " + reason
	return 1, nil
}

func (m *memAdjustments) MarkExecuted(_ context.Context, id, ledgerEntryID uint64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.items[id]
	if !ok {
		return 0, errors.New("not found")
	}
	if a.Status != AdjApproved {
		return 0, nil
	}
	a.Status = AdjExecuted
	a.LedgerEntryID = &ledgerEntryID
	return 1, nil
}

func newAdjSvc(t *testing.T) (*ManualAdjustmentService, *memAdjustments) {
	t.Helper()
	repo := newMemAdjustments()
	s, err := NewManualAdjustmentService(repo, func() time.Time {
		return time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewManualAdjustmentService: %v", err)
	}
	return s, repo
}

func testAdjustment() *ManualAdjustment {
	return &ManualAdjustment{
		UserID: 508, AmountCents: 5000,
		Reason: "客户投诉补偿，已核实", RequestedBy: 1,
	}
}

// TestRequestAdjustment 提交调账申请。
func TestRequestAdjustment(t *testing.T) {
	s, repo := newAdjSvc(t)
	id, err := s.Request(context.Background(), testAdjustment())
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if id == 0 {
		t.Error("应返回 ID")
	}
	a := repo.items[id]
	if a.Status != AdjPending {
		t.Errorf("状态 = %q，期望 pending", a.Status)
	}
}

// TestAdjustmentRejectsInvalidInput 入参校验。
func TestAdjustmentRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*ManualAdjustment)
	}{
		{"userID 为 0", func(a *ManualAdjustment) { a.UserID = 0 }},
		{"金额为 0", func(a *ManualAdjustment) { a.AmountCents = 0 }},
		{"金额超上限", func(a *ManualAdjustment) { a.AmountCents = MaxManualAdjustmentCents + 1 }},
		{"金额低于下限", func(a *ManualAdjustment) { a.AmountCents = -MaxManualAdjustmentCents - 1 }},
		{"缺申请人", func(a *ManualAdjustment) { a.RequestedBy = 0 }},
		{"空理由", func(a *ManualAdjustment) { a.Reason = "" }},
		{"占位理由 test", func(a *ManualAdjustment) { a.Reason = "test" }},
		{"占位理由 测试", func(a *ManualAdjustment) { a.Reason = "测试" }},
		{"占位理由 xxx", func(a *ManualAdjustment) { a.Reason = "xxx" }},
		{"理由超长", func(a *ManualAdjustment) { a.Reason = strings.Repeat("x", 501) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newAdjSvc(t)
			a := testAdjustment()
			tc.mod(a)
			if _, err := s.Request(context.Background(), a); err == nil {
				t.Error("应报错")
			}
		})
	}
}

// TestApproveRejectsSelfApproval **核心**：复核人不得是申请人。
//
// 这是双人复核的实质——旧系统只有一道权限码，单人即可改余额。
func TestApproveRejectsSelfApproval(t *testing.T) {
	s, _ := newAdjSvc(t)
	ctx := context.Background()
	id, err := s.Request(ctx, testAdjustment())
	if err != nil {
		t.Fatal(err)
	}

	// 申请人 1 尝试自己复核
	err = s.Approve(ctx, id, 1)
	if err == nil {
		t.Fatal("自己复核自己应被拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeIDNForbidden {
		t.Fatalf("应返回 IDN_FORBIDDEN，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "双人复核") {
		t.Errorf("文案应说明双人复核: %v", err)
	}
}

// TestApproveByOtherSucceeds 他人复核成功。
func TestApproveByOtherSucceeds(t *testing.T) {
	s, repo := newAdjSvc(t)
	ctx := context.Background()
	id, recErr := s.Request(ctx, testAdjustment())
	if recErr != nil {
		t.Fatal(recErr)
	}

	if err := s.Approve(ctx, id, 2); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	a := repo.items[id]
	if a.Status != AdjApproved {
		t.Errorf("状态 = %q", a.Status)
	}
	if a.ApprovedBy == nil || *a.ApprovedBy != 2 {
		t.Error("应记录复核人")
	}
}

// TestApproveRequiresApproverID 复核必须记录复核人。
func TestApproveRequiresApproverID(t *testing.T) {
	s, _ := newAdjSvc(t)
	ctx := context.Background()
	id, recErr := s.Request(ctx, testAdjustment())
	if recErr != nil {
		t.Fatal(recErr)
	}
	if err := s.Approve(ctx, id, 0); err == nil {
		t.Fatal("缺复核人应报错")
	}
}

// TestApproveOnlyPending 只有 pending 可复核（防重复复核）。
func TestApproveOnlyPending(t *testing.T) {
	s, _ := newAdjSvc(t)
	ctx := context.Background()
	id, recErr := s.Request(ctx, testAdjustment())
	if recErr != nil {
		t.Fatal(recErr)
	}
	if err := s.Approve(ctx, id, 2); err != nil {
		t.Fatal(err)
	}
	// 再次复核
	if err := s.Approve(ctx, id, 3); err == nil {
		t.Fatal("已复核的调账单不应可再次复核")
	}
}

// TestRejectAdjustment 驳回。
func TestRejectAdjustment(t *testing.T) {
	s, repo := newAdjSvc(t)
	ctx := context.Background()
	id, recErr := s.Request(ctx, testAdjustment())
	if recErr != nil {
		t.Fatal(recErr)
	}

	if err := s.Reject(ctx, id, 2, "金额与凭证不符"); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if repo.items[id].Status != AdjRejected {
		t.Error("状态应为 rejected")
	}
}

// TestRejectRequiresReason 驳回必须写明理由。
func TestRejectRequiresReason(t *testing.T) {
	s, _ := newAdjSvc(t)
	ctx := context.Background()
	id, recErr := s.Request(ctx, testAdjustment())
	if recErr != nil {
		t.Fatal(recErr)
	}
	if err := s.Reject(ctx, id, 2, ""); err == nil {
		t.Fatal("驳回必须写理由")
	}
}

// TestMarkExecutedOnlyApproved 只有 approved 可标记执行。
func TestMarkExecutedOnlyApproved(t *testing.T) {
	s, repo := newAdjSvc(t)
	ctx := context.Background()
	id, recErr := s.Request(ctx, testAdjustment())
	if recErr != nil {
		t.Fatal(recErr)
	}

	// pending 时执行 → 拒绝
	if err := s.MarkExecuted(ctx, id, 100); err == nil {
		t.Fatal("pending 状态不应可执行")
	}

	if err := s.Approve(ctx, id, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkExecuted(ctx, id, 100); err != nil {
		t.Fatalf("approved 后应可执行: %v", err)
	}
	if repo.items[id].Status != AdjExecuted {
		t.Error("状态应为 executed")
	}
	if repo.items[id].LedgerEntryID == nil || *repo.items[id].LedgerEntryID != 100 {
		t.Error("应关联台账行 ID")
	}
}

// TestAdjustmentFullLifecycle 完整流程：申请 → 复核 → 执行。
func TestAdjustmentFullLifecycle(t *testing.T) {
	s, repo := newAdjSvc(t)
	ctx := context.Background()

	id, err := s.Request(ctx, testAdjustment())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Approve(ctx, id, 2); err != nil {
		t.Fatal(err)
	}
	if err = s.MarkExecuted(ctx, id, 200); err != nil {
		t.Fatal(err)
	}

	a := repo.items[id]
	if a.Status != AdjExecuted {
		t.Errorf("终态 = %q", a.Status)
	}
	// 三要素齐全
	if a.RequestedBy == 0 || a.ApprovedBy == nil || a.LedgerEntryID == nil {
		t.Error("申请人/复核人/台账行必须齐全")
	}
}

// TestAdjustmentAllowsNegative 调减（负金额）应允许。
func TestAdjustmentAllowsNegative(t *testing.T) {
	s, _ := newAdjSvc(t)
	a := testAdjustment()
	a.AmountCents = -3000
	if _, err := s.Request(context.Background(), a); err != nil {
		t.Fatalf("调减应允许: %v", err)
	}
}

// TestNewManualAdjustmentServiceRejectsNil nil 仓储必须报错。
func TestNewManualAdjustmentServiceRejectsNil(t *testing.T) {
	if _, err := NewManualAdjustmentService(nil, nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// TestAdjustmentStatusValid 状态校验。
func TestAdjustmentStatusValid(t *testing.T) {
	for _, st := range []AdjustmentStatus{AdjPending, AdjApproved, AdjExecuted, AdjRejected} {
		if !st.Valid() {
			t.Errorf("%q 应合法", st)
		}
	}
	for _, st := range []AdjustmentStatus{"", "done", "PENDING"} {
		if st.Valid() {
			t.Errorf("%q 不应合法", st)
		}
	}
}

// TestMarkExecutedRejectsStaleCAS **HIGH 回归**（审查发现）。
//
// 服务层先 Get 再 MarkExecuted，两步之间状态可能被改。
// 前置检查（Get 到的状态）挡不住这种窗口，必须靠仓储的 affected 行数兜住。
//
// 用「前置状态正确但 CAS 返回 0」的仓储精确触达这条防线——
// 这正是并发窗口里会发生的情形。
func TestMarkExecutedRejectsStaleCAS(t *testing.T) {
	base := newMemAdjustments()
	s, err := NewManualAdjustmentService(&staleMarkExec{memAdjustments: base}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	id, rerr := s.Request(ctx, testAdjustment())
	if rerr != nil {
		t.Fatal(rerr)
	}
	if aerr := s.Approve(ctx, id, 2); aerr != nil {
		t.Fatal(aerr)
	}

	// 此时 Get 返回 approved（前置检查通过），但 CAS 恒返回 0
	err = s.MarkExecuted(ctx, id, 100)
	if err == nil {
		t.Fatal("CAS 返回 0 时必须报错，否则调用方会重复落账")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("应返回 FIN_CONCURRENT_MODIFIED，实际 %v", err)
	}
}

// staleCASAdjustments 的 MarkExecuted 恒定返回 0，模拟「读后被别人改」的窗口。
// staleMarkExec 只让 MarkExecuted 返回 0（Approve/Reject 走原实现）。
type staleMarkExec struct{ *memAdjustments }

func (s *staleMarkExec) MarkExecuted(context.Context, uint64, uint64) (int64, error) {
	return 0, nil
}

// staleApprove 只让 Approve 返回 0。
type staleApprove struct{ *memAdjustments }

func (s *staleApprove) Approve(context.Context, uint64, uint64) (int64, error) {
	return 0, nil
}

// TestApproveRejectsStaleCAS 同理：复核的 CAS 返回 0 必须报错。
func TestApproveRejectsStaleCAS(t *testing.T) {
	base := newMemAdjustments()
	s, err := NewManualAdjustmentService(&staleApprove{memAdjustments: base}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, rerr := s.Request(ctx, testAdjustment())
	if rerr != nil {
		t.Fatal(rerr)
	}

	if aerr := s.Approve(ctx, id, 2); aerr == nil {
		t.Fatal("CAS 返回 0 时必须报错（并发复核只有一个能成功）")
	}
}

// TestApproveConcurrentOnlyOneWins 并发复核只有一个成功。
func TestApproveConcurrentOnlyOneWins(t *testing.T) {
	s, _ := newAdjSvc(t)
	ctx := context.Background()
	id, rerr := s.Request(ctx, testAdjustment())
	if rerr != nil {
		t.Fatal(rerr)
	}

	const n = 8
	var wg sync.WaitGroup
	var okCount int
	var mu sync.Mutex
	for i := uint64(0); i < n; i++ {
		approver := 100 + i
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Approve(ctx, id, approver); err == nil {
				mu.Lock()
				okCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if okCount != 1 {
		t.Fatalf("%d 个并发复核中 %d 个成功，期望恰好 1", n, okCount)
	}
}
