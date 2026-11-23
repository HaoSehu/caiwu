// 金额/列名有差异但结构对应的表。
//
// # 三类差异
//
//  1. **仅金额改名**（`amount` → `amount_cents`，`operator` → `operator_name`）：
//     `account_transactions` / `finance_consumptions` / `finance_funding_lots` /
//     `payment_callbacks`。
//  2. **金额 + 费率拆分**（`discount_value` → `discount_value_cents` +
//     `discount_percent_bp`）：`coupons` / `coupon_campaigns`。
//  3. **枚举/结构变化**：见各表注释。
//
// 本文件覆盖「能确定映射」的表。**无法确定映射的（如 finance_operations、
// finance_reconciliation_diffs、schedule_ticks）另行说明**，不做猜测性转换——
// 猜错会让账实不符且难以发现。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// ── account_transactions ─────────────────────────────────────────────

// AccountTransactionsTable 迁移 `account_transactions`。
//
// 差异：`change_amount`/`balance_after` → `*_cents`；`operator` → `operator_name`。
type AccountTransactionsTable struct{}

// Name 返回表名。
func (AccountTransactionsTable) Name() string { return "billing_account_transactions" }

// NewCursor 返回老库最大 id。
func (AccountTransactionsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "account_transactions")
}

const upsertAccountTxSQL = `
INSERT INTO billing_account_transactions (
  id, user_id, account_type, event_type, change_cents, currency, balance_after_cents,
  source_type, source_id, origin_type, origin_id, remark, operator_name, trace_id,
  created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE change_cents = VALUES(change_cents),
  balance_after_cents = VALUES(balance_after_cents), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批账户流水。
func (AccountTransactionsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, user_id, account_type, event_type, change_amount, currency, balance_after,
       source_type, source_id, origin_type, origin_id, remark, operator, trace_id,
       created_at, updated_at
FROM account_transactions WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 account_transactions 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id          uint64
			userID      uint64
			accountType, eventType string
			change, currency, balanceAfter string
			sourceType, originType sql.NullString
			sourceID, originID sql.NullInt64
			remark, operator, traceID sql.NullString
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &userID, &accountType, &eventType, &change, &currency,
			&balanceAfter, &sourceType, &sourceID, &originType, &originID, &remark,
			&operator, &traceID, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 account_transactions 失败: %w", serr)
		}
		changeCents, err := ParseDecimalCents(change)
		if err != nil {
			return maxID, count, fmt.Errorf("流水 %d change_amount 解析失败: %w", id, err)
		}
		afterCents, err := ParseDecimalCents(balanceAfter)
		if err != nil {
			return maxID, count, fmt.Errorf("流水 %d balance_after 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertAccountTxSQL,
			id, userID, accountType, eventType, changeCents, currency, afterCents,
			nullStr(sourceType), nullInt(sourceID), nullStr(originType), nullInt(originID),
			nullStr(remark), nullStr(operator), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_account_transactions id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 变动额合计。
func (AccountTransactionsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "account_transactions", "billing_account_transactions"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(change_amount * 100)), 0) FROM `account_transactions`",
		"SELECT COALESCE(SUM(change_cents), 0) FROM billing_account_transactions",
		"账户流水变动额合计")
}

// ── finance_consumptions ─────────────────────────────────────────────

// FinanceConsumptionsTable 迁移 `finance_consumptions`（三列金额改名）。
type FinanceConsumptionsTable struct{}

// Name 返回表名。
func (FinanceConsumptionsTable) Name() string { return "finance_consumptions" }

// NewCursor 返回老库最大 id。
func (FinanceConsumptionsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "finance_consumptions")
}

const upsertConsumptionSQL = `
INSERT INTO finance_consumptions (
  id, account_id, user_id, lot_id, entry_id, source_type, source_id,
  amount_cents, restored_cents, refunded_cents, restored_entry_id, created_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE amount_cents = VALUES(amount_cents),
  restored_cents = VALUES(restored_cents), refunded_cents = VALUES(refunded_cents)`

// MigrateBatch 迁移一批消耗记录。
func (FinanceConsumptionsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, account_id, user_id, lot_id, entry_id, source_type, source_id,
       amount, restored_amount, refunded_amount, restored_entry_id, created_at
FROM finance_consumptions WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 finance_consumptions 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, accountID, userID uint64
			lotID, entryID sql.NullInt64
			sourceType sql.NullString
			sourceID sql.NullInt64
			amount, restored, refunded string
			restoredEntryID sql.NullInt64
			createdAt sql.NullTime
		)
		if serr := rows.Scan(&id, &accountID, &userID, &lotID, &entryID, &sourceType,
			&sourceID, &amount, &restored, &refunded, &restoredEntryID, &createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 finance_consumptions 失败: %w", serr)
		}
		amountCents, err := ParseDecimalCents(amount)
		if err != nil {
			return maxID, count, fmt.Errorf("消耗 %d amount 解析失败: %w", id, err)
		}
		restoredCents, err := ParseDecimalCents(restored)
		if err != nil {
			return maxID, count, fmt.Errorf("消耗 %d restored 解析失败: %w", id, err)
		}
		refundedCents, err := ParseDecimalCents(refunded)
		if err != nil {
			return maxID, count, fmt.Errorf("消耗 %d refunded 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertConsumptionSQL,
			id, accountID, userID, nullInt(lotID), nullInt(entryID), nullStr(sourceType),
			nullInt(sourceID), amountCents, restoredCents, refundedCents,
			nullInt(restoredEntryID), LegacyTime(mustTime(createdAt, LegacyTime0())),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 finance_consumptions id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 消耗金额合计。
func (FinanceConsumptionsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "finance_consumptions", "finance_consumptions"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(amount * 100)), 0) FROM `finance_consumptions`",
		"SELECT COALESCE(SUM(amount_cents), 0) FROM finance_consumptions",
		"消耗金额合计")
}

// ── finance_funding_lots ─────────────────────────────────────────────

// FinanceFundingLotsTable 迁移 `finance_funding_lots`（两列金额改名）。
type FinanceFundingLotsTable struct{}

// Name 返回表名。
func (FinanceFundingLotsTable) Name() string { return "finance_funding_lots" }

// NewCursor 返回老库最大 id。
func (FinanceFundingLotsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "finance_funding_lots")
}

const upsertFundingLotSQL = `
INSERT INTO finance_funding_lots (
  id, lot_no, account_id, user_id, entry_id, source_type, source_id, origin_type,
  origin_id, amount_cents, remaining_cents, data_quality, created_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE amount_cents = VALUES(amount_cents),
  remaining_cents = VALUES(remaining_cents)`

// MigrateBatch 迁移一批资金批次。
func (FinanceFundingLotsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, lot_no, account_id, user_id, entry_id, source_type, source_id, origin_type,
       origin_id, amount, remaining_amount, data_quality, created_at
FROM finance_funding_lots WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 finance_funding_lots 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id       uint64
			lotNo    string
			accountID, userID uint64
			entryID  sql.NullInt64
			sourceType sql.NullString
			sourceID sql.NullInt64
			originType sql.NullString
			originID sql.NullInt64
			amount, remaining string
			dataQuality sql.NullString
			createdAt sql.NullTime
		)
		if serr := rows.Scan(&id, &lotNo, &accountID, &userID, &entryID, &sourceType,
			&sourceID, &originType, &originID, &amount, &remaining, &dataQuality,
			&createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 finance_funding_lots 失败: %w", serr)
		}
		amountCents, err := ParseDecimalCents(amount)
		if err != nil {
			return maxID, count, fmt.Errorf("批次 %d amount 解析失败: %w", id, err)
		}
		remainingCents, err := ParseDecimalCents(remaining)
		if err != nil {
			return maxID, count, fmt.Errorf("批次 %d remaining 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertFundingLotSQL,
			id, lotNo, accountID, userID, nullInt(entryID), nullStr(sourceType),
			nullInt(sourceID), nullStr(originType), nullInt(originID),
			amountCents, remainingCents, nullStr(dataQuality),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 finance_funding_lots id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 金额合计 + 剩余合计。
func (FinanceFundingLotsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "finance_funding_lots", "finance_funding_lots"); err != nil {
		return err
	}
	if err := compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(amount * 100)), 0) FROM `finance_funding_lots`",
		"SELECT COALESCE(SUM(amount_cents), 0) FROM finance_funding_lots",
		"资金批次金额合计"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(remaining_amount * 100)), 0) FROM `finance_funding_lots`",
		"SELECT COALESCE(SUM(remaining_cents), 0) FROM finance_funding_lots",
		"资金批次剩余合计")
}

// ── payment_callbacks ────────────────────────────────────────────────

// PaymentCallbacksTable 迁移 `payment_callbacks`。
//
// 差异：`is_verified` → `signature_ok`，`payload_json` → `raw_payload`，
// `operator` → `operator_name`。
type PaymentCallbacksTable struct{}

// Name 返回表名。
func (PaymentCallbacksTable) Name() string { return "billing_payment_callbacks" }

// NewCursor 返回老库最大 id。
func (PaymentCallbacksTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "payment_callbacks")
}

const upsertPaymentCallbackSQL = `
INSERT INTO billing_payment_callbacks (
  id, payment_id, plugin_id, callback_type, gateway_key, gateway_trade_no,
  signature_ok, raw_payload, received_at, remark, operator_name, trace_id,
  created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE signature_ok = VALUES(signature_ok),
  raw_payload = VALUES(raw_payload), remark = VALUES(remark)`

// MigrateBatch 迁移一批回调凭证。
func (PaymentCallbacksTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, payment_id, plugin_id, gateway_key, callback_type, gateway_trade_no,
       payload_json, is_verified, received_at, remark, operator, trace_id,
       created_at, updated_at
FROM payment_callbacks WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 payment_callbacks 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, paymentID uint64
			pluginID      sql.NullInt64
			gatewayKey, callbackType string
			tradeNo, payload sql.NullString
			isVerified    bool
			receivedAt    sql.NullTime
			remark, operator, traceID sql.NullString
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &paymentID, &pluginID, &gatewayKey, &callbackType,
			&tradeNo, &payload, &isVerified, &receivedAt, &remark, &operator, &traceID,
			&createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 payment_callbacks 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertPaymentCallbackSQL,
			id, paymentID, nullInt(pluginID), callbackType, gatewayKey, nullStr(tradeNo),
			isVerified, nullStr(payload), nullTime(receivedAt), nullStr(remark),
			nullStr(operator), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_payment_callbacks id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (PaymentCallbacksTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "payment_callbacks", "billing_payment_callbacks")
}

// ── gateway_logs ─────────────────────────────────────────────────────

// GatewayLogsTable 迁移 `gateway_logs`（新库去掉 detail_key/updated_at）。
type GatewayLogsTable struct{}

// Name 返回表名。
func (GatewayLogsTable) Name() string { return "billing_gateway_logs" }

// NewCursor 返回老库最大 id。
func (GatewayLogsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "gateway_logs")
}

const upsertGatewayLogSQL = `
INSERT INTO billing_gateway_logs (
  id, plugin_id, plugin_key, gateway_key, gateway, action, out_trade_no, trade_no,
  invoice_id, trace_id, request_data, response_data, result_status, error_msg,
  ip_address, created_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE result_status = VALUES(result_status), error_msg = VALUES(error_msg)`

// MigrateBatch 迁移一批网关日志。
func (GatewayLogsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, plugin_id, plugin_key, gateway_key, gateway, action, out_trade_no, trade_no,
       invoice_id, trace_id, request_data, response_data, result_status, error_msg,
       ip_address, created_at
FROM gateway_logs WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 gateway_logs 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id uint64
			pluginID sql.NullInt64
			pluginKey, gatewayKey, gateway, action sql.NullString
			outTradeNo, tradeNo sql.NullString
			invoiceID sql.NullInt64
			traceID sql.NullString
			requestData, responseData sql.NullString
			resultStatus, errorMsg, ipAddress sql.NullString
			createdAt sql.NullTime
		)
		if serr := rows.Scan(&id, &pluginID, &pluginKey, &gatewayKey, &gateway, &action,
			&outTradeNo, &tradeNo, &invoiceID, &traceID, &requestData, &responseData,
			&resultStatus, &errorMsg, &ipAddress, &createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 gateway_logs 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertGatewayLogSQL,
			id, nullInt(pluginID), nullStr(pluginKey), nullStr(gatewayKey),
			nullStr(gateway), nullStr(action), nullStr(outTradeNo), nullStr(tradeNo),
			nullInt(invoiceID), nullStr(traceID), nullStr(requestData),
			nullStr(responseData), nullStr(resultStatus), nullStr(errorMsg),
			nullStr(ipAddress), LegacyTime(mustTime(createdAt, LegacyTime0())),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_gateway_logs id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (GatewayLogsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "gateway_logs", "billing_gateway_logs")
}

// ── platform_activity_logs ───────────────────────────────────────────

// ActivityLogsTable 迁移 `activity_logs` → `platform_activity_logs`。
//
// 新库去掉了 `updated_at`（append-only 不需要）与两个 context 展开列
// （`context_status` / `context_request_id`）——后两者在旧库是**生成列**，
// 由 context 派生，不搬运即可（新库查询直接读 context JSON）。
type ActivityLogsTable struct{}

// Name 返回表名。
func (ActivityLogsTable) Name() string { return "platform_activity_logs" }

// NewCursor 返回老库最大 id。
func (ActivityLogsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "activity_logs")
}

const upsertActivityLogSQL = `
INSERT INTO platform_activity_logs (
  id, event_id, stream, actor_type, actor_id, actor_name, module, action, description,
  subject_type, subject_id, context, ip_address, trace_id, created_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE description = VALUES(description), context = VALUES(context)`

// MigrateBatch 迁移一批审计日志。
func (ActivityLogsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, event_id, stream, actor_type, actor_id, actor_name, module, action,
       description, subject_type, subject_id, context, ip_address, trace_id, created_at
FROM activity_logs WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 activity_logs 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id uint64
			eventID, stream sql.NullString
			actorType string
			actorID sql.NullInt64
			actorName sql.NullString
			module, action, description string
			subjectType sql.NullString
			subjectID sql.NullInt64
			context sql.NullString
			ipAddress, traceID sql.NullString
			createdAt sql.NullTime
		)
		if serr := rows.Scan(&id, &eventID, &stream, &actorType, &actorID, &actorName,
			&module, &action, &description, &subjectType, &subjectID, &context,
			&ipAddress, &traceID, &createdAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 activity_logs 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertActivityLogSQL,
			id, nullStr(eventID), nullStr(stream), actorType, nullInt(actorID),
			nullStr(actorName), module, action, description, nullStr(subjectType),
			nullInt(subjectID), nullStr(context), nullStr(ipAddress), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 platform_activity_logs id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (ActivityLogsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "activity_logs", "platform_activity_logs")
}

// ── 其余差异表的映射推导辅助 ──────────────────────────────────────────

// detectDiscountColumns 判断旧 coupons.discount_type 对应的新列。
//
// 新库把「固定金额」与「百分比」拆成两列（`discount_value_cents` /
// `discount_percent_bp`）。旧库只有一列 `discount_value`，由 `discount_type`
// 决定语义：`fixed` → 分；`percent` → 基点。
//
// **必须按 type 分流**：把 8.5（percent）当 8.5 元写进 *_cents 会让优惠券
// 价值差两个数量级，且校验能过（>= 0），不会报错。
func discountValues(discountType, value string) (cents int64, bps int64, err error) {
	switch strings.ToLower(strings.TrimSpace(discountType)) {
	case "fixed", "amount", "cash":
		c, cerr := ParseDecimalCents(value)
		return c, 0, cerr
	case "percent", "percentage", "rate":
		b, berr := percentToBps(value)
		return 0, int64(b), berr
	default:
		return 0, 0, fmt.Errorf("未知的折扣类型 %q（无法判断是金额还是百分比）", discountType)
	}
}
