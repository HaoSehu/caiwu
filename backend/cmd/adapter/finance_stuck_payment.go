package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/finance"
)

// FinancePendingRestoreRepo 实现 finance.PendingRestoreRepository。
//
// # 为什么在 finance 域而不是 billing
//
// 「滞留的是资金」，运营在财务后台处理。billing 只负责**执行**回补
// （它知道 ref 怎么用），读列表与读详情属财务域的查询能力。
type FinancePendingRestoreRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewFinancePendingRestoreRepo 构造；nil DB 直接拒绝。
func NewFinancePendingRestoreRepo(db *sql.DB) (*FinancePendingRestoreRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinancePendingRestoreRepo{db: db, q: dbgen.New(db)}, nil
}

var _ finance.PendingRestoreRepository = (*FinancePendingRestoreRepo)(nil)

// ListPending 列出未闭环的滞留记录，按创建时间升序。
func (r *FinancePendingRestoreRepo) ListPending(ctx context.Context, limit, offset int32) ([]finance.PendingRestore, int64, error) {
	rows, err := r.q.ListPendingRestores(ctx, dbgen.ListPendingRestoresParams{
		Limit: limit, Offset: offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询滞留回补失败: %w", err)
	}
	total, err := r.q.CountPendingRestores(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计滞留回补失败: %w", err)
	}

	out := make([]finance.PendingRestore, 0, len(rows))
	for _, row := range rows {
		out = append(out, finance.PendingRestore{
			ID:          row.ID,
			InvoiceID:   row.InvoiceID,
			UserID:      row.UserID,
			AmountCents: row.AmountCents,
			LastError:   row.LastError,
			CreatedAt:   row.CreatedAt,
		})
	}
	return out, total, nil
}

// Get 按 id 读一条完整记录（含 ref）。
//
// 无行返回 finance.ErrPendingRestoreNotFound，而不是裸 sql.ErrNoRows：
// 域层要靠哨兵区分「不存在」与「存储故障」。
func (r *FinancePendingRestoreRepo) Get(ctx context.Context, id uint64) (*finance.PendingRestoreDetail, error) {
	row, err := r.q.GetPendingRestore(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, finance.ErrPendingRestoreNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取滞留回补失败: %w", err)
	}
	return &finance.PendingRestoreDetail{
		PendingRestore: finance.PendingRestore{
			ID:          row.ID,
			InvoiceID:   row.InvoiceID,
			UserID:      row.UserID,
			AmountCents: row.AmountCents,
			LastError:   row.LastError,
			CreatedAt:   row.CreatedAt,
		},
		Ref:        row.Ref,
		ReplayedAt: nullTimePtr(row.ReplayedAt),
	}, nil
}

// FinanceNewCustomerDailyRepo 实现 finance.NewCustomerDailyRepository。
//
// **跨域读 identity_users**：本适配器在 `cmd/adapter`，是唯一允许同时
// 看到两个域的地方（finance 域本身不 import identity）。
type FinanceNewCustomerDailyRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewFinanceNewCustomerDailyRepo 构造。
func NewFinanceNewCustomerDailyRepo(db *sql.DB) (*FinanceNewCustomerDailyRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceNewCustomerDailyRepo{db: db, q: dbgen.New(db)}, nil
}

var _ finance.NewCustomerDailyRepository = (*FinanceNewCustomerDailyRepo)(nil)

// CountByDay 统计 [from, to) 内按 UTC 自然日分组的新增客户。
func (r *FinanceNewCustomerDailyRepo) CountByDay(ctx context.Context, from, to time.Time) ([]finance.NewCustomerDay, error) {
	rows, err := r.q.CountNewCustomersDaily(ctx, dbgen.CountNewCustomersDailyParams{
		CreatedAt:   from,
		CreatedAt_2: to,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 统计新增客户失败: %w", err)
	}
	out := make([]finance.NewCustomerDay, 0, len(rows))
	for _, row := range rows {
		out = append(out, finance.NewCustomerDay{Day: row.Day, Total: row.Total})
	}
	return out, nil
}
