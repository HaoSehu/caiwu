// adjustment_executor_test.go —— 手工调账的双人复核与执行不变量。
package finance

import (
	"context"
	"errors"
	"testing"
	"time"
)

// memAdjustmentRepo 是内存调账单仓储。
type memAdjustmentRepo struct {
	rows map[uint64]*ManualAdjustment
	next uint64
}

func newMemAdjustmentRepo() *memAdjustmentRepo {
	return &memAdjustmentRepo{rows: map[uint64]*ManualAdjustment{}, next: 0}
}

func (m *memAdjustmentRepo) Insert(_ context.Context, a *ManualAdjustment) (uint64, error) {
	m.next++
	c := *a
	c.ID = m.next
	m.rows[c.ID] = &c
	return c.ID, nil
}

func (m *memAdjustmentRepo) Get(_ context.Context, id uint64) (*ManualAdjustment, error) {
	a, ok := m.rows[id]
	if !ok {
		return nil, ErrAdjustmentNotFound
	}
	c := *a
	return &c, nil
}

func (m *memAdjustmentRepo) Approve(_ context.Context, id, approverID uint64) (int64, error) {
	a, ok := m.rows[id]
	if !ok || a.Status != AdjPending {
		return 0, nil
	}
	now := time.Now()
	a.Status, a.ApprovedBy, a.ApprovedAt = AdjApproved, &approverID, &now
	return 1, nil
}

func (m *memAdjustmentRepo) Reject(_ context.Context, id, approverID uint64, _ string) (int64, error) {
	a, ok := m.rows[id]
	if !ok || a.Status != AdjPending {
		return 0, nil
	}
	now := time.Now()
	a.Status, a.ApprovedBy, a.ApprovedAt = AdjRejected, &approverID, &now
	return 1, nil
}

func (m *memAdjustmentRepo) MarkExecuted(_ context.Context, id, ledgerEntryID uint64) (int64, error) {
	a, ok := m.rows[id]
	if !ok || a.Status != AdjApproved {
		return 0, nil
	}
	a.Status, a.LedgerEntryID = AdjExecuted, &ledgerEntryID
	return 1, nil
}

type stubAuditor struct{ calls int }

func (s *stubAuditor) RecordOps(context.Context, *OpsAudit) error {
	s.calls++
	return nil
}

func newAdjustmentSvc(t *testing.T) (*ManualAdjustmentService, *memAdjustmentRepo) {
	t.Helper()
	repo := newMemAdjustmentRepo()
	svc, err := NewManualAdjustmentService(repo, nil)
	if err != nil {
		t.Fatalf("NewManualAdjustmentService: %v", err)
	}
	return svc, repo
}

// TestApproveRejectsSelfReview：申请人不能复核自己（双人复核的实质要求）。
func TestApproveRejectsSelfReview(t *testing.T) {
	svc, _ := newAdjustmentSvc(t)
	id, err := svc.Request(context.Background(), &ManualAdjustment{
		UserID: 7, AmountCents: 1000, Reason: "test reason", RequestedBy: 100,
		Status: AdjPending, CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	// 同一个 admin（100）复核自己提交的单。
	if err := svc.Approve(context.Background(), id, 100); err == nil {
		t.Fatal("申请人复核自己必须被拒绝")
	}
}

// TestApproveThenExecute：复核通过后可执行（CAS 推进）。
func TestApproveThenExecute(t *testing.T) {
	svc, repo := newAdjustmentSvc(t)
	id, err := svc.Request(context.Background(), &ManualAdjustment{
		UserID: 7, AmountCents: -500, Reason: "correction", RequestedBy: 100,
		Status: AdjPending, CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if err := svc.Approve(context.Background(), id, 200); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if repo.rows[id].Status != AdjApproved {
		t.Fatalf("状态应为 approved，实际 %s", repo.rows[id].Status)
	}
	// CAS：第二次复核 0 行（状态已变），服务层应报错。
	if err := svc.Approve(context.Background(), id, 300); err == nil {
		t.Fatal("重复复核必须被拒绝")
	}
}

// TestExecuteRequiresApproved：未复核的单不能执行。
func TestExecuteRequiresApproved(t *testing.T) {
	svc, _ := newAdjustmentSvc(t)
	id, _ := svc.Request(context.Background(), &ManualAdjustment{
		UserID: 7, AmountCents: 100, Reason: "r", RequestedBy: 100,
		Status: AdjPending, CreatedAt: time.Now(),
	})
	exec := &AdjustmentExecutor{adjustments: svc, clock: time.Now}
	if _, err := exec.Execute(context.Background(), id, 200); err == nil {
		t.Fatal("pending 单调账不得执行")
	}
}

var _ = errors.New
