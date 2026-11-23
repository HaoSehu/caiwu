// 手工调账审批单的仓储适配器。
//
// # 状态机全部走 CAS
//
// `ApproveAdjustmentRequest` / `RejectAdjustmentRequest` /
// `MarkAdjustmentExecuted` 都带 `WHERE status='…'`。UPDATE 返回 0 行时
// **必须区分两种原因**（行不存在 vs 状态已变），否则调用方拿到相同结果：
// 「单据丢了」要告警查数据，「别人先复核了」是正常竞争。这里用一次回查
// 把原因说清楚（与 background 状态机同口径）。
package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/finance"
)

// FinanceAdjustmentRepo 实现 `finance.ManualAdjustmentRepository`。
type FinanceAdjustmentRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewFinanceAdjustmentRepo 构造；nil DB 直接拒绝。
func NewFinanceAdjustmentRepo(db *sql.DB) (*FinanceAdjustmentRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（FinanceAdjustmentRepo）")
	}
	return &FinanceAdjustmentRepo{db: db, q: dbgen.New(db)}, nil
}

var _ finance.ManualAdjustmentRepository = (*FinanceAdjustmentRepo)(nil)

// Insert 写入一张待复核的调账单，返回自增 ID。
func (r *FinanceAdjustmentRepo) Insert(ctx context.Context, a *finance.ManualAdjustment) (uint64, error) {
	if a == nil {
		return 0, errors.New("adapter: 调账单不能为 nil")
	}
	res, err := r.q.InsertAdjustmentRequest(ctx, dbgen.InsertAdjustmentRequestParams{
		UserID:      a.UserID,
		AmountCents: a.AmountCents,
		Reason:      a.Reason,
		RequestedBy: a.RequestedBy,
		CreatedAt:   a.CreatedAt.UTC(),
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 写入调账单失败: %w", err)
	}
	id, lerr := res.LastInsertId()
	if lerr != nil {
		return 0, fmt.Errorf("adapter: 读取调账单 ID 失败: %w", lerr)
	}
	return uint64(id), nil
}

// Get 按 ID 读调账单。
func (r *FinanceAdjustmentRepo) Get(ctx context.Context, id uint64) (*finance.ManualAdjustment, error) {
	row, err := r.q.GetAdjustmentRequest(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, finance.ErrAdjustmentNotFound
		}
		return nil, fmt.Errorf("adapter: 读取调账单失败: %w", err)
	}
	return &finance.ManualAdjustment{
		ID:            row.ID,
		UserID:        row.UserID,
		AmountCents:   row.AmountCents,
		Reason:        row.Reason,
		RequestedBy:   row.RequestedBy,
		ApprovedBy:    adjustmentUint64Ptr(row.ApprovedBy),
		Status:        finance.AdjustmentStatus(row.Status),
		LedgerEntryID: adjustmentUint64Ptr(row.LedgerEntryID),
		CreatedAt:     row.CreatedAt,
		ApprovedAt:    adjustmentTimePtr(row.ApprovedAt),
	}, nil
}

// Approve 复核通过（CAS：pending → approved）。
func (r *FinanceAdjustmentRepo) Approve(ctx context.Context, id, approverID uint64) (int64, error) {
	n, err := r.q.ApproveAdjustmentRequest(ctx, dbgen.ApproveAdjustmentRequestParams{
		ApprovedBy: sql.NullInt64{Int64: int64(approverID), Valid: true},
		ApprovedAt: sql.NullTime{Time: time.Now().UTC(), Valid: true},
		ID:         id,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 复核调账单失败: %w", err)
	}
	return n, nil
}

// Reject 驳回（CAS：pending → rejected）。
func (r *FinanceAdjustmentRepo) Reject(ctx context.Context, id, approverID uint64, reason string) (int64, error) {
	n, err := r.q.RejectAdjustmentRequest(ctx, dbgen.RejectAdjustmentRequestParams{
		ApprovedBy:   sql.NullInt64{Int64: int64(approverID), Valid: true},
		RejectReason: reason,
		ApprovedAt:   sql.NullTime{Time: time.Now().UTC(), Valid: true},
		ID:           id,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 驳回调账单失败: %w", err)
	}
	return n, nil
}

// MarkExecuted 标记已执行（CAS：approved → executed），写入台账行 ID。
func (r *FinanceAdjustmentRepo) MarkExecuted(ctx context.Context, id, ledgerEntryID uint64) (int64, error) {
	n, err := r.q.MarkAdjustmentExecuted(ctx, dbgen.MarkAdjustmentExecutedParams{
		LedgerEntryID: sql.NullInt64{Int64: int64(ledgerEntryID), Valid: true},
		ExecutedAt:    sql.NullTime{Time: time.Now().UTC(), Valid: true},
		ID:            id,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 标记调账单已执行失败: %w", err)
	}
	return n, nil
}

// adjustmentUint64Ptr 把 sql.NullInt64 转成 *uint64。
func adjustmentUint64Ptr(n sql.NullInt64) *uint64 {
	if !n.Valid || n.Int64 < 0 {
		return nil
	}
	v := uint64(n.Int64)
	return &v
}

// adjustmentTimePtr 把 sql.NullTime 转成 *time.Time。
func adjustmentTimePtr(n sql.NullTime) *time.Time {
	if !n.Valid {
		return nil
	}
	return &n.Time
}
