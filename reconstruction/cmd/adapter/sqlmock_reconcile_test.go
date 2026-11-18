package adapter

// 对账数据源与差异仓储的 SQL 执行测试。
//
// # 为什么对账 SQL 必须被执行过
//
// 门禁第 3 条（财务重算一致）与第 4 条（台账链条无断裂）都落在这几条 SQL 上。
// 它们的错误形态极其隐蔽：
//   - `SumLedgerChanges` 忘了 `account_type = 'cash'` → 有返利的用户永远对不上；
//   - `SumLotRemaining` 多写了 `remaining_cents > 0` → 迁移账户永远对不上；
//   - `CheckLedgerChain` 的窗口分区写成按 user_id → 多账户用户假断裂；
//   - `Upsert` 的 ON DUPLICATE 不清 resolved_* → 「已处理」的差异再次出现时隐身。
//
// 这些都不会报错，只会让门禁给出错误的结论。这里逐条把语句里的**关键条件**
// 与参数顺序钉死。

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/finance"
)

func newFinanceReconcileRepoMust(t *testing.T, db *sql.DB) *FinanceReconcileRepo {
	t.Helper()
	r, err := NewFinanceReconcileRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceReconcileRepo: %v", err)
	}
	return r
}

func newFinanceDiffRepoMust(t *testing.T, db *sql.DB) *FinanceDiffRepo {
	t.Helper()
	r, err := NewFinanceDiffRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceDiffRepo: %v", err)
	}
	return r
}

// TestSQLReconcileUserIDsOnlyCNY 对账账户清单只取 CNY 现金账户。
func TestSQLReconcileUserIDsOnlyCNY(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceReconcileRepoMust(t, db)

	mock.ExpectQuery("SELECT user_id FROM finance_accounts WHERE currency = 'CNY' ORDER BY user_id").
		WillReturnRows(sqlmock.NewRows([]string{"user_id"}).AddRow(uint64(508)).AddRow(uint64(509)))

	ids, err := repo.ListAccountUserIDs(context.Background())
	if err != nil {
		t.Fatalf("ListAccountUserIDs: %v", err)
	}
	if len(ids) != 2 || ids[0] != 508 || ids[1] != 509 {
		t.Fatalf("账户清单 = %v，期望 [508 509]", ids)
	}
	mustMet(t, mock)
}

// TestSQLReconcileAccountBalance 余额读取与「账户不存在」的哨兵翻译。
func TestSQLReconcileAccountBalance(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceReconcileRepoMust(t, db)

	mock.ExpectQuery("SELECT available_cents FROM finance_accounts WHERE user_id = ? AND currency = 'CNY'").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"available_cents"}).AddRow(int64(7000)))
	mock.ExpectQuery("SELECT available_cents FROM finance_accounts").
		WithArgs(uint64(999)).
		WillReturnError(sql.ErrNoRows)

	got, err := repo.AccountBalance(context.Background(), 508)
	if err != nil || got != 7000 {
		t.Fatalf("AccountBalance = (%d, %v)，期望 (7000, nil)", got, err)
	}
	if _, err := repo.AccountBalance(context.Background(), 999); !errors.Is(err, finance.ErrAccountNotFound) {
		t.Fatalf("账户不存在应返回 ErrAccountNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReconcileSumLedgerChangesOnlyCash **只统计 cash**：
// 返利等非现金子账户混进来会让「Σ 台账 == 余额」对每个有返利的用户都失败。
func TestSQLReconcileSumLedgerChangesOnlyCash(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceReconcileRepoMust(t, db)

	mock.ExpectQuery("SELECT COALESCE(SUM(change_cents), 0) FROM finance_ledger_entries WHERE user_id = ? AND account_type = 'cash'").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(-3000)))

	sum, err := repo.SumLedgerChanges(context.Background(), 508)
	if err != nil || sum != -3000 {
		t.Fatalf("SumLedgerChanges = (%d, %v)，期望 (-3000, nil)", sum, err)
	}
	mustMet(t, mock)
}

// TestSQLReconcileSumLotRemainingNoPositiveFilter **不得带 remaining_cents > 0**：
// 负数校准批次必须计入，否则迁移账户的恒等式永不成立（FIN-LOT-2）。
func TestSQLReconcileSumLotRemainingNoPositiveFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceReconcileRepoMust(t, db)

	mock.ExpectQuery("SELECT COALESCE(SUM(remaining_cents), 0) FROM finance_funding_lots WHERE user_id = ?").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(6800)))

	sum, err := repo.SumLotRemaining(context.Background(), 508)
	if err != nil || sum != 6800 {
		t.Fatalf("SumLotRemaining = (%d, %v)，期望 (6800, nil)", sum, err)
	}
	mustMet(t, mock)
}

// TestSQLReconcileCheckLedgerChainPartitionByAccount 链条检查必须**按 account_id 分区**。
//
// 按 user_id 分区会让多账户用户在账户切换处「假断裂」，
// 门禁第 4 条从此长期误报、最后被关掉。
func TestSQLReconcileCheckLedgerChainPartitionByAccount(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceReconcileRepoMust(t, db)

	mock.ExpectQuery("LAG(balance_after_cents) OVER (PARTITION BY account_id ORDER BY id)").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(0)))

	broken, err := repo.CheckLedgerChain(context.Background(), 508)
	if err != nil {
		t.Fatalf("CheckLedgerChain: %v", err)
	}
	if broken != 0 {
		t.Fatalf("无断裂应返回 0，实际 %d", broken)
	}
	mustMet(t, mock)
}

// TestSQLDiffUpsertReopensAndClearsResolved 差异重复上报必须**重开**并清空处理痕迹。
func TestSQLDiffUpsertReopensAndClearsResolved(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceDiffRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_reconciliation_diffs (object_type, object_id, expected_value, actual_value, status, details) VALUES (?, ?, ?, ?, 'open', ?) ON DUPLICATE KEY UPDATE expected_value = VALUES(expected_value), actual_value = VALUES(actual_value), status = 'open', details = VALUES(details), resolved_at = NULL, resolved_by = NULL, resolution_note = NULL").
		WithArgs("finance_account:ledger_vs_account", uint64(508), "7000", "6900", []byte(`{"delta":100}`)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT id FROM finance_reconciliation_diffs WHERE object_type = ? AND object_id = ?").
		WithArgs("finance_account:ledger_vs_account", uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(31)))

	d := &finance.ReconciliationDiff{
		ObjectType:    "finance_account:ledger_vs_account",
		ObjectID:      508,
		ExpectedValue: "7000",
		ActualValue:   "6900",
		Details:       []byte(`{"delta":100}`),
	}
	id, err := repo.Upsert(context.Background(), d)
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if id != 31 || d.ID != 31 {
		t.Fatalf("差异 ID = %d / 回填 %d，期望 31（LastInsertId 在更新路径不可靠，必须回读）", id, d.ID)
	}
	mustMet(t, mock)
}

// TestSQLDiffUpsertNilDetailsWritesNull 空 details 必须写 NULL（不是空字节切片）。
func TestSQLDiffUpsertNilDetailsWritesNull(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceDiffRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_reconciliation_diffs").
		WithArgs("t", uint64(1), "a", "b", nil).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT id FROM finance_reconciliation_diffs").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(1)))

	if _, err := repo.Upsert(context.Background(), &finance.ReconciliationDiff{
		ObjectType: "t", ObjectID: 1, ExpectedValue: "a", ActualValue: "b",
	}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLDiffListScanOrder 差异列表的 11 列扫描（含三个可空处理字段）。
func TestSQLDiffListScanOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceDiffRepoMust(t, db)

	mock.ExpectQuery("FROM finance_reconciliation_diffs WHERE status = ? ORDER BY created_at ASC, id ASC LIMIT ?").
		WithArgs("open", 50).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "object_type", "object_id", "expected_value", "actual_value", "status",
			"details", "created_at", "resolved_at", "resolved_by", "resolution_note",
		}).
			AddRow(uint64(31), "finance_account:ledger_vs_account", uint64(508), "7000", "6900", "open",
				[]byte(`{}`), testTime, nil, nil, "").
			AddRow(uint64(32), "finance_account:lots_vs_account", uint64(508), "7000", "6800", "ignored",
				nil, testTime, testTime, int64(7), "差额来自迁移校准"))

	list, err := repo.List(context.Background(), finance.DiffStatus("open"), 0) // limit<=0 → 默认 50
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("条数 = %d，期望 2", len(list))
	}
	if list[0].ResolvedAt != nil || list[0].ResolvedBy != nil {
		t.Fatalf("未处理差异的解决字段必须为 nil: %+v", list[0])
	}
	if list[1].ResolvedAt == nil || list[1].ResolvedBy == nil || *list[1].ResolvedBy != 7 {
		t.Fatalf("已处理差异的解决字段映射错误: %+v", list[1])
	}
	if list[1].ResolutionNote != "差额来自迁移校准" || list[1].Status != finance.DiffStatus("ignored") {
		t.Fatalf("状态/说明映射错误: %+v", list[1])
	}
	mustMet(t, mock)
}

// TestSQLDiffResolveCASArgs 处理必须带 `status = 'open'` 前置条件与参数顺序。
func TestSQLDiffResolveCASArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceDiffRepoMust(t, db)

	mock.ExpectExec("UPDATE finance_reconciliation_diffs SET status = ?, resolved_at = UTC_TIMESTAMP(3), resolved_by = ?, resolution_note = ? WHERE id = ? AND status = 'open'").
		WithArgs("resolved", uint64(7), "已核对银行流水", uint64(31)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.Resolve(context.Background(), 31, 7, finance.DiffStatus("resolved"), "已核对银行流水")
	if err != nil || n != 1 {
		t.Fatalf("Resolve = (%d, %v)，期望 (1, nil)", n, err)
	}
	mustMet(t, mock)
}

// TestSQLDiffCountOpen 未处理计数（供告警与门禁）。
func TestSQLDiffCountOpen(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceDiffRepoMust(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM finance_reconciliation_diffs WHERE status = 'open'").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(4)))

	n, err := repo.CountOpen(context.Background())
	if err != nil || n != 4 {
		t.Fatalf("CountOpen = (%d, %v)，期望 (4, nil)", n, err)
	}
	mustMet(t, mock)
}
