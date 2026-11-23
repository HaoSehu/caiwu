// 其余结构差异表：user_accounts / member_level_group_discounts /
// finance_operations / finance_reconciliation_diffs / finance_refunds /
// finance_refund_allocations / schedule_ticks / archive_audit_logs。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
)

// UserAccountsTable 迁移 `user_accounts` → `identity_user_accounts`。
//
// # 大幅瘦身：这是有意的
//
// 旧 `user_accounts` 有 5 个余额列（cash / referral_frozen / referral_available /
// referral_pending_withdrawal / referral_withdrawn）。新库**只保留授信额度**：
//
//	现金余额   → finance_accounts（唯一真源）
//	返利余额   → referral_accounts（唯一真源）
//
// 因此 ETL **只搬 credit_limit**，其余四列不写。这不是「丢数据」——
// 那些余额在各自的真源表里由本批次的 finance / referral 迁移负责。
// 把旧 user_accounts 的余额也搬过来会制造**第二个真源**，账实不符时无法判断谁对。
type UserAccountsTable struct{}

// Name 返回表名。
func (UserAccountsTable) Name() string { return "identity_user_accounts" }

// NewCursor 返回老库最大 id。
//
// 这张表的主键是 `user_id`（没有自增 id），因此游标取 MAX(user_id)。
func (UserAccountsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	var maxID sql.NullInt64
	if err := legacy.QueryRowContext(ctx, "SELECT MAX(user_id) FROM user_accounts").Scan(&maxID); err != nil {
		return 0, fmt.Errorf("读取 user_accounts 最大 user_id 失败: %w", err)
	}
	if !maxID.Valid {
		return 0, nil
	}
	return uint64(maxID.Int64), nil
}

const upsertUserAccountSQL = `
INSERT INTO identity_user_accounts (user_id, credit_limit_cents, version, created_at, updated_at)
VALUES (?,?,?,?,?)
ON DUPLICATE KEY UPDATE credit_limit_cents = VALUES(credit_limit_cents),
  version = VALUES(version), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批账户授信。
func (UserAccountsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT user_id, credit_limit, version, created_at, updated_at
FROM user_accounts WHERE user_id > ? ORDER BY user_id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 user_accounts 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			userID    uint64
			creditLimit string
			version   uint64
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&userID, &creditLimit, &version, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 user_accounts 失败: %w", serr)
		}
		cents, err := ParseDecimalCents(creditLimit)
		if err != nil {
			return maxID, count, fmt.Errorf("账户 %d credit_limit 解析失败: %w", userID, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertUserAccountSQL,
			userID, cents, version,
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 identity_user_accounts user_id=%d 失败: %w", userID, eerr)
		}
		maxID, count = userID, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数（不比对余额——余额真源在别的表）。
func (UserAccountsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "user_accounts", "identity_user_accounts")
}

// MemberLevelGroupDiscountsTable 迁移 `member_level_group_discounts`。
//
// 旧库 `discount_type` 已是 TINYINT（1=比例 / 2=固定），与新库同语义；
// `discount_value` 按 type 拆成 `discount_ratio_bp`（万分比）或
// `discount_amount_cents`（分）。
type MemberLevelGroupDiscountsTable struct{}

// Name 返回表名。
func (MemberLevelGroupDiscountsTable) Name() string { return "identity_member_level_group_discounts" }

// NewCursor 返回老库最大 id。
func (MemberLevelGroupDiscountsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "member_level_group_discounts")
}

const upsertMemberDiscountSQL = `
INSERT INTO identity_member_level_group_discounts (
  id, member_level_id, marketing_product_group_id, discount_type,
  discount_ratio_bp, discount_amount_cents, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE discount_ratio_bp = VALUES(discount_ratio_bp),
  discount_amount_cents = VALUES(discount_amount_cents), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批等级折扣。
func (MemberLevelGroupDiscountsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, member_level_id, marketing_product_group_id, discount_type, discount_value,
       created_at, updated_at
FROM member_level_group_discounts WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 member_level_group_discounts 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, levelID, groupID uint64
			discountType         int
			discountValue        string
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &levelID, &groupID, &discountType, &discountValue,
			&createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 member_level_group_discounts 失败: %w", serr)
		}

		var ratioBP, amountCents sql.NullInt64
		switch discountType {
		case 1: // 保留比例（旧库存 0-100 的百分数，如 90.00 = 九折）
			bp, err := percentToBps(discountValue)
			if err != nil {
				return maxID, count, fmt.Errorf("等级折扣 %d 比例解析失败: %w", id, err)
			}
			ratioBP = sql.NullInt64{Int64: int64(bp), Valid: true}
		case 2: // 固定减免（元）
			c, err := ParseDecimalCents(discountValue)
			if err != nil {
				return maxID, count, fmt.Errorf("等级折扣 %d 固定金额解析失败: %w", id, err)
			}
			amountCents = sql.NullInt64{Int64: c, Valid: true}
		default:
			return maxID, count, fmt.Errorf("等级折扣 %d 未知 discount_type=%d", id, discountType)
		}

		if _, eerr := target.ExecContext(ctx, upsertMemberDiscountSQL,
			id, levelID, groupID, discountType, ratioBP, amountCents,
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 identity_member_level_group_discounts id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (MemberLevelGroupDiscountsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "member_level_group_discounts",
		"identity_member_level_group_discounts")
}

// FinanceRefundsTable 迁移 `finance_refunds` → `finance_refunds`。
//
// # 新库大幅精简：这是有意的
//
// 旧表有 24 列（含插件快照、gateway_key、payment_type、funds_moved、
// data_origin、delivery_evidence 等）。新库只保留 9 列：
//
//	退款自身的金额与状态、原因、操作人
//
// 插件/网关相关的「怎么退的」信息在新库由 `billing_gateway_logs` 承载
// （按 trace_id 关联），因此**不重复搬运**。`refund_invoice_id` 也不在新库
// ——红字冲抵改由 `billing_invoices.origin_invoice_id` 表达。
type FinanceRefundsTable struct{}

// Name 返回表名。
func (FinanceRefundsTable) Name() string { return "finance_refunds" }

// NewCursor 返回老库最大 id。
func (FinanceRefundsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "finance_refunds")
}

const upsertFinanceRefundSQL = `
INSERT INTO finance_refunds (
  id, refund_no, user_id, invoice_id, amount_cents, status, reason, operator_id, created_at
) VALUES (?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), amount_cents = VALUES(amount_cents)`

// MigrateBatch 迁移一批退款单。
func (FinanceRefundsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, refund_no, user_id, invoice_id, amount, status, reason, operator_id, created_at
FROM finance_refunds WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 finance_refunds 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, userID uint64
			refundNo   string
			invoiceID  sql.NullInt64
			amount     string
			status     string
			reason     sql.NullString
			operatorID sql.NullInt64
			createdAt  sql.NullTime
		)
		if serr := rows.Scan(&id, &refundNo, &userID, &invoiceID, &amount, &status,
			&reason, &operatorID, &createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 finance_refunds 失败: %w", serr)
		}
		cents, err := ParseDecimalCents(amount)
		if err != nil {
			return maxID, count, fmt.Errorf("退款 %d amount 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertFinanceRefundSQL,
			id, refundNo, userID, nullInt(invoiceID), cents, status, nullStr(reason),
			nullInt(operatorID), LegacyTime(mustTime(createdAt, LegacyTime0())),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 finance_refunds id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 退款金额合计。
func (FinanceRefundsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "finance_refunds", "finance_refunds"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(amount * 100)), 0) FROM `finance_refunds`",
		"SELECT COALESCE(SUM(amount_cents), 0) FROM finance_refunds",
		"退款金额合计")
}

// FinanceRefundAllocationsTable 迁移 `finance_refund_allocations`。
//
// 新库精简：旧库的 `allocation_key` / `allocation_type` / `lot_id` 不在新表中
// （新库只记「哪次退款抵哪次消耗、多少钱」）。**`lot_id` 丢失是有意**：
// 资金批次由 `finance_consumptions` 关联，不需要在分摊行上再存一份。
type FinanceRefundAllocationsTable struct{}

// Name 返回表名。
func (FinanceRefundAllocationsTable) Name() string { return "finance_refund_allocations" }

// NewCursor 返回老库最大 id。
func (FinanceRefundAllocationsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "finance_refund_allocations")
}

const upsertRefundAllocationSQL = `
INSERT INTO finance_refund_allocations (id, refund_id, consumption_id, amount_cents, created_at)
VALUES (?,?,?,?,?)
ON DUPLICATE KEY UPDATE amount_cents = VALUES(amount_cents)`

// MigrateBatch 迁移一批分摊行。
func (FinanceRefundAllocationsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, refund_id, consumption_id, amount, created_at
FROM finance_refund_allocations WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 finance_refund_allocations 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, refundID uint64
			consumptionID sql.NullInt64
			amount         string
			createdAt      sql.NullTime
		)
		if serr := rows.Scan(&id, &refundID, &consumptionID, &amount, &createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 finance_refund_allocations 失败: %w", serr)
		}
		cents, err := ParseDecimalCents(amount)
		if err != nil {
			return maxID, count, fmt.Errorf("分摊 %d amount 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertRefundAllocationSQL,
			id, refundID, nullInt(consumptionID), cents,
			LegacyTime(mustTime(createdAt, LegacyTime0())),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 finance_refund_allocations id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 分摊金额合计。
func (FinanceRefundAllocationsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "finance_refund_allocations",
		"finance_refund_allocations"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(amount * 100)), 0) FROM `finance_refund_allocations`",
		"SELECT COALESCE(SUM(amount_cents), 0) FROM finance_refund_allocations",
		"退款分摊金额合计")
}
