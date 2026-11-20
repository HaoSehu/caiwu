package adapter

// 对账差异（`finance_reconciliation_diffs`）与对账数据源的适配器。
//
// # 解决什么（审计 FIN-RECON-1）
//
// 1. `finance.ReconcileRepository` 与 `finance.DiffRepository` 此前**没有任何实现**，
//    `VerifyGate` / `Run` 在生产里根本跑不起来，门禁第 3 条「财务重算一致」
//    没有数据源。
// 2. 差异写入的唯一键 `uk_object(object_type, object_id)` 会让同一用户的三类差异
//    互相覆盖——域层已把 kind 编进 object_type（见 `diffObjectType`），
//    本适配器按 `(object_type, object_id)` 做 Upsert，与唯一键严格对齐。
//
// # 只读 vs 写入
//
// `ReconcileRepository` 全是只读查询；`DiffRepository.Upsert` 是唯一写入点。
// 两者都走 `billingConn`：对账任务可能被放进事务（便于一致性快照），
// 也可能独立运行（每次查询自带快照）——由调用方决定，适配器不强制。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/finance"
)

// ─────────────────────────────────────────────────────────────
// 对账数据源
// ─────────────────────────────────────────────────────────────

// FinanceReconcileRepo 实现 `finance.ReconcileRepository`（只读）。
type FinanceReconcileRepo struct {
	db *sql.DB
}

// NewFinanceReconcileRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewFinanceReconcileRepo(db *sql.DB) (*FinanceReconcileRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceReconcileRepo{db: db}, nil
}

// 编译期断言。
var _ finance.ReconcileRepository = (*FinanceReconcileRepo)(nil)

// listReconcileUserIDsSQL 列出全部有现金账户的用户。
const listReconcileUserIDsSQL = `
SELECT user_id FROM finance_accounts WHERE currency = 'CNY' ORDER BY user_id`

// ListAccountUserIDs 返回全部待检查账户的 userID。
func (r *FinanceReconcileRepo) ListAccountUserIDs(ctx context.Context) ([]uint64, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("adapter: 对账仓储未初始化")
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listReconcileUserIDsSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取对账账户列表失败: %w", err)
	}
	defer rows.Close()
	var out []uint64
	for rows.Next() {
		var uid uint64
		if serr := rows.Scan(&uid); serr != nil {
			return nil, fmt.Errorf("adapter: 解析对账账户行失败: %w", serr)
		}
		out = append(out, uid)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历对账账户失败: %w", rerr)
	}
	return out, nil
}

// accountBalanceSQL 读账户当前余额（分）。
const accountBalanceSQL = `
SELECT available_cents FROM finance_accounts WHERE user_id = ? AND currency = 'CNY'`

// AccountBalance 返回账户当前余额（分）。
func (r *FinanceReconcileRepo) AccountBalance(ctx context.Context, userID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("adapter: 对账仓储未初始化")
	}
	var cents int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, accountBalanceSQL, userID).Scan(&cents); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, finance.ErrAccountNotFound
		}
		return 0, fmt.Errorf("adapter: 读取 user %d 余额失败: %w", userID, err)
	}
	return cents, nil
}

// sumLedgerChangesSQL 汇总某用户全部 cash 台账的变动（分）。
//
// **只统计 cash**：返利等非现金子账户的台账不改变现金余额，
// 混进来会让「Σ 台账 == 余额」对每个有返利的用户都失败。
const sumLedgerChangesSQL = `
SELECT COALESCE(SUM(change_cents), 0)
FROM finance_ledger_entries
WHERE user_id = ? AND account_type = 'cash'`

// SumLedgerChanges 返回台账变动汇总（分）。
func (r *FinanceReconcileRepo) SumLedgerChanges(ctx context.Context, userID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("adapter: 对账仓储未初始化")
	}
	var sum int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, sumLedgerChangesSQL, userID).Scan(&sum); err != nil {
		return 0, fmt.Errorf("adapter: 汇总 user %d 台账失败: %w", userID, err)
	}
	return sum, nil
}

// sumLotRemainingSQL 汇总某用户**全部**批次剩余（含负数校准批次）。
//
// **不能带 `remaining_cents > 0` 过滤**：负数校准批次（迁移期差额）
// 必须计入求和，否则恒等式对任何迁移账户都不成立（FIN-LOT-2 同源）。
const sumLotRemainingSQL = `
SELECT COALESCE(SUM(remaining_cents), 0)
FROM finance_funding_lots
WHERE user_id = ?`

// SumLotRemaining 返回批次剩余汇总（分）。
func (r *FinanceReconcileRepo) SumLotRemaining(ctx context.Context, userID uint64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("adapter: 对账仓储未初始化")
	}
	var sum int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, sumLotRemainingSQL, userID).Scan(&sum); err != nil {
		return 0, fmt.Errorf("adapter: 汇总 user %d 批次失败: %w", userID, err)
	}
	return sum, nil
}

// checkLedgerChainSQL 找出 balance_after 链条断裂的第一行。
//
// **用「相邻行断链」而非「累计和对比」**：后者会把「断链」与「余额本身错误」
// 混为一谈，且无法定位断裂行。窗口函数按 id 升序取上一行 balance_after，
// 断言 `prev_balance_after + change_cents == balance_after`。
//
// 返回断裂行的 id；无断裂则返回 NULL（用 MIN + 子查询给 0）。
// MySQL 8 窗口函数；`prev` 为 NULL 的行（该账户第一行）不参与断裂判定。
//
// 注意：本查询按 user_id 聚合，同时覆盖该用户多个账户的情形——
// balance_after 是账户级链条，跨账户比较会假断裂。因此先按 account_id
// 分区，再在用户范围内取第一个断裂行。
const checkLedgerChainSQL = `
SELECT COALESCE(MIN(t.id), 0)
FROM (
  SELECT id, change_cents, balance_after_cents,
         LAG(balance_after_cents) OVER (PARTITION BY account_id ORDER BY id) AS prev_after
  FROM finance_ledger_entries
  WHERE user_id = ? AND account_type = 'cash'
) t
WHERE t.prev_after IS NOT NULL
  AND t.prev_after + t.change_cents <> t.balance_after_cents`

// CheckLedgerChain 返回该用户台账链条断裂处的行 ID（0 表示无断裂）。
func (r *FinanceReconcileRepo) CheckLedgerChain(ctx context.Context, userID uint64) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("adapter: 对账仓储未初始化")
	}
	var id uint64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, checkLedgerChainSQL, userID).Scan(&id); err != nil {
		return 0, fmt.Errorf("adapter: 校验 user %d 台账链失败: %w", userID, err)
	}
	return id, nil
}

// ─────────────────────────────────────────────────────────────
// 对账差异
// ─────────────────────────────────────────────────────────────

// FinanceDiffRepo 实现 `finance.DiffRepository`。
type FinanceDiffRepo struct {
	db *sql.DB
}

// NewFinanceDiffRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewFinanceDiffRepo(db *sql.DB) (*FinanceDiffRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceDiffRepo{db: db}, nil
}

// 编译期断言。
var _ finance.DiffRepository = (*FinanceDiffRepo)(nil)

// upsertDiffSQL 按 `uk_object(object_type, object_id)` 写入或更新差异。
//
// **重复上报必须更新原记录而不是新增**：运营需要判断「这条是新问题还是老问题」。
// 已 resolved/ignored 的记录被重新发现时，**重新打开为 open**——
// 差异再次出现说明处理没生效，保留旧的「已处理」会让问题永久隐身。
// 但 resolved_at/resolved_by/resolution_note 保留：审计需要看到「谁曾处理过」。
// 它们的清空交给下一轮处理时的 Resolve 写入。
const upsertDiffSQL = `
INSERT INTO finance_reconciliation_diffs
  (object_type, object_id, expected_value, actual_value, status, details)
VALUES (?, ?, ?, ?, 'open', ?)
ON DUPLICATE KEY UPDATE
  expected_value = VALUES(expected_value),
  actual_value   = VALUES(actual_value),
  status         = 'open',
  details        = VALUES(details),
  resolved_at    = NULL,
  resolved_by    = NULL,
  resolution_note = NULL`

// Upsert 写入或更新一条差异，返回其 ID。
func (r *FinanceDiffRepo) Upsert(ctx context.Context, d *finance.ReconciliationDiff) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("adapter: 对账差异仓储未初始化")
	}
	if d == nil {
		return 0, errors.New("adapter: 差异记录不能为 nil")
	}
	var details any
	if len(d.Details) > 0 {
		details = d.Details
	}
	conn := billingConn(ctx, r.db)
	if _, err := conn.ExecContext(ctx, upsertDiffSQL,
		d.ObjectType, d.ObjectID, d.ExpectedValue, d.ActualValue, details); err != nil {
		return 0, fmt.Errorf("adapter: 写入对账差异失败（%s/%d）: %w", d.ObjectType, d.ObjectID, err)
	}
	// 回读 ID：ON DUPLICATE KEY UPDATE 的 LastInsertId 在更新路径不可靠，
	// 必须按唯一键再查一次（这正是 `uk_object` 存在的意义）。
	var id uint64
	if err := conn.QueryRowContext(ctx, getDiffIDSQL, d.ObjectType, d.ObjectID).Scan(&id); err != nil {
		return 0, fmt.Errorf("adapter: 回读对账差异 ID 失败: %w", err)
	}
	d.ID = id
	return id, nil
}

const getDiffIDSQL = `
SELECT id FROM finance_reconciliation_diffs WHERE object_type = ? AND object_id = ?`

// diffColumns 是差异表的列集（与 scan 顺序一致）。
const diffColumns = `
  id, object_type, object_id, expected_value, actual_value, status,
  details, created_at, resolved_at, resolved_by, resolution_note`

// listDiffsSQL 按状态列出差异。
const listDiffsSQL = `
SELECT ` + diffColumns + `
FROM finance_reconciliation_diffs
WHERE status = ?
ORDER BY created_at ASC, id ASC
LIMIT ?`

// List 按状态查询差异。
func (r *FinanceDiffRepo) List(ctx context.Context, status finance.DiffStatus, limit int) ([]finance.ReconciliationDiff, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("adapter: 对账差异仓储未初始化")
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listDiffsSQL, string(status), limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询对账差异失败: %w", err)
	}
	defer rows.Close()
	var out []finance.ReconciliationDiff
	for rows.Next() {
		var d finance.ReconciliationDiff
		var st string
		var details []byte
		var resolvedAt sql.NullTime
		var resolvedBy sql.NullInt64
		var note sql.NullString
		if serr := rows.Scan(&d.ID, &d.ObjectType, &d.ObjectID, &d.ExpectedValue, &d.ActualValue,
			&st, &details, &d.CreatedAt, &resolvedAt, &resolvedBy, &note); serr != nil {
			return nil, fmt.Errorf("adapter: 解析对账差异行失败: %w", serr)
		}
		d.Status = finance.DiffStatus(st)
		d.Details = details
		if resolvedAt.Valid {
			t := resolvedAt.Time
			d.ResolvedAt = &t
		}
		if resolvedBy.Valid {
			id, cErr := nullUint64(resolvedBy)
			if cErr != nil {
				return nil, fmt.Errorf("adapter: 差异 %d 的 resolved_by 非法: %w", d.ID, cErr)
			}
			d.ResolvedBy = id
		}
		d.ResolutionNote = note.String
		out = append(out, d)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历对账差异失败: %w", rerr)
	}
	return out, nil
}

// resolveDiffSQL 条件更新：只有 open 状态可被处理。
const resolveDiffSQL = `
UPDATE finance_reconciliation_diffs
SET status = ?, resolved_at = UTC_TIMESTAMP(3), resolved_by = ?, resolution_note = ?
WHERE id = ? AND status = 'open'`

// Resolve 标记差异为已处理/已忽略，返回受影响行数。
func (r *FinanceDiffRepo) Resolve(ctx context.Context, id, operatorID uint64, status finance.DiffStatus, note string) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("adapter: 对账差异仓储未初始化")
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, resolveDiffSQL,
		string(status), operatorID, note, id)
	if err != nil {
		return 0, fmt.Errorf("adapter: 处理对账差异 %d 失败: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取差异处理行数失败: %w", err)
	}
	return n, nil
}

// countOpenDiffSQL 统计未处理差异数。
const countOpenDiffSQL = `
SELECT COUNT(*) FROM finance_reconciliation_diffs WHERE status = 'open'`

// CountOpen 统计未处理差异数（供告警与门禁）。
func (r *FinanceDiffRepo) CountOpen(ctx context.Context) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("adapter: 对账差异仓储未初始化")
	}
	var n int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, countOpenDiffSQL).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计未处理差异失败: %w", err)
	}
	return n, nil
}
