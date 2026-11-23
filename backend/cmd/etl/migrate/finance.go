// finance 域的表迁移：现金账户与资金台账。
//
// # 这两张表的特殊性
//
// `finance_accounts` 是**余额唯一真源**，`finance_ledger_entries` 是 append-only
// 台账。迁移顺序必须是「账户先、台账后」：台账行可能带 `account_id` 外键语义
// （新库没有真 FK，但业务查询会 JOIN）。
//
// # 负余额
//
// 老库 `available_amount` 允许负值（`allow_negative=true` 保留历史异常），
// 新库 `available_cents` 同样允许负值（见 000001 迁移的 B-3 注释）。
// ETL 必须原样搬运——**不能**把负余额「修正」为 0：那会让账实不符永远查不出来。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
)

// FinanceAccountsTable 迁移 `finance_accounts`。
type FinanceAccountsTable struct{}

// Name 返回表名。
func (FinanceAccountsTable) Name() string { return "finance_accounts" }

// NewCursor 返回老库最大 id。
func (FinanceAccountsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "finance_accounts")
}

const upsertFinanceAccountSQL = `
INSERT INTO finance_accounts (id, user_id, currency, available_cents, frozen_cents, version, created_at, updated_at)
VALUES (?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  user_id = VALUES(user_id), currency = VALUES(currency),
  available_cents = VALUES(available_cents), frozen_cents = VALUES(frozen_cents),
  version = VALUES(version), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批账户。
func (FinanceAccountsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, user_id, currency, available_amount, frozen_amount, version, created_at, updated_at
FROM finance_accounts WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 finance_accounts 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, userID        uint64
			currency          string
			available, frozen string
			version           uint64
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &userID, &currency, &available, &frozen, &version,
			&createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 finance_accounts 失败: %w", serr)
		}
		avCents, aerr := ParseDecimalCents(available)
		if aerr != nil {
			return maxID, count, fmt.Errorf("账户 %d 可用余额解析失败: %w", id, aerr)
		}
		frCents, ferr := ParseDecimalCents(frozen)
		if ferr != nil {
			return maxID, count, fmt.Errorf("账户 %d 冻结余额解析失败: %w", id, ferr)
		}
		ca := LegacyTime(mustTime(createdAt, mustTime(updatedAt, LegacyTime0())))
		ua := LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0())))
		if _, eerr := target.ExecContext(ctx, upsertFinanceAccountSQL,
			id, userID, currency, avCents, frCents, version, ca, ua); eerr != nil {
			return maxID, count, fmt.Errorf("写入 finance_accounts id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 可用余额合计 + 冻结余额合计。
func (FinanceAccountsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "finance_accounts", "finance_accounts"); err != nil {
		return err
	}
	if err := compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(available_amount * 100)), 0) FROM `finance_accounts`",
		"SELECT COALESCE(SUM(available_cents), 0) FROM finance_accounts",
		"可用余额合计"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(frozen_amount * 100)), 0) FROM `finance_accounts`",
		"SELECT COALESCE(SUM(frozen_cents), 0) FROM finance_accounts",
		"冻结余额合计")
}

// FinanceLedgerTable 迁移 `finance_ledger_entries`（append-only 台账）。
type FinanceLedgerTable struct{}

// Name 返回表名。
func (FinanceLedgerTable) Name() string { return "finance_ledger_entries" }

// NewCursor 返回老库最大 id。
func (FinanceLedgerTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "finance_ledger_entries")
}

const upsertFinanceLedgerSQL = `
INSERT INTO finance_ledger_entries (
  id, entry_no, account_id, user_id, account_type, event_type, change_cents,
  balance_after_cents, currency, source_type, source_id, origin_type, origin_id,
  funding_lot_id, operator_type, operator_id, operator_name, remark, trace_id, created_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  entry_no = VALUES(entry_no), account_id = VALUES(account_id),
  change_cents = VALUES(change_cents), balance_after_cents = VALUES(balance_after_cents),
  remark = VALUES(remark)`

// MigrateBatch 迁移一批台账行。
func (FinanceLedgerTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, entry_no, account_id, user_id, account_type, event_type, change_amount,
       balance_after, currency, funding_lot_id, source_type, source_id, origin_type,
       origin_id, operator_type, operator_id, operator_name, remark, trace_id, created_at
FROM finance_ledger_entries WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 finance_ledger_entries 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id                            uint64
			entryNo, accountType, eventType string
			accountID                     sql.NullInt64
			userID                        uint64
			change, balanceAfter          string
			currency                      string
			fundingLotID                  sql.NullInt64
			sourceType, originType        sql.NullString
			sourceID, originID            sql.NullInt64
			operatorType                  sql.NullString
			operatorID                    sql.NullInt64
			operatorName, remark          sql.NullString
			traceID                       sql.NullString
			createdAt                     sql.NullTime
		)
		if serr := rows.Scan(&id, &entryNo, &accountID, &userID, &accountType, &eventType,
			&change, &balanceAfter, &currency, &fundingLotID, &sourceType, &sourceID,
			&originType, &originID, &operatorType, &operatorID, &operatorName, &remark,
			&traceID, &createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 finance_ledger_entries 失败: %w", serr)
		}
		changeCents, cerr := ParseDecimalCents(change)
		if cerr != nil {
			return maxID, count, fmt.Errorf("台账 %d 变动额解析失败: %w", id, cerr)
		}
		afterCents, berr := ParseDecimalCents(balanceAfter)
		if berr != nil {
			return maxID, count, fmt.Errorf("台账 %d 余额解析失败: %w", id, berr)
		}
		if _, eerr := target.ExecContext(ctx, upsertFinanceLedgerSQL,
			id, entryNo, nullInt(accountID), userID, accountType, eventType,
			changeCents, afterCents, currency,
			nullStr(sourceType), nullInt(sourceID), nullStr(originType), nullInt(originID),
			nullInt(fundingLotID),
			nullStr(operatorType), nullInt(operatorID), nullStr(operatorName),
			nullStr(remark), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 finance_ledger_entries id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 变动额合计必须为 0（借贷/增减平衡）之外，还要比对新旧合计相等。
func (FinanceLedgerTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "finance_ledger_entries", "finance_ledger_entries"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(change_amount * 100)), 0) FROM `finance_ledger_entries`",
		"SELECT COALESCE(SUM(change_cents), 0) FROM finance_ledger_entries",
		"台账变动额合计")
}
