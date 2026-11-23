// billing 域的表迁移：账单、订单、支付、充值记录、账单明细。
//
// # 金额口径（**违反必致账实不符**）
//
// 000010 迁移的注释写明了三条换算规则，这里逐条落实：
//
//  1. **invoices.amount 是折后应付价**，新库 `amount_cents` 是目录价：
//     `amount_cents = old.amount + old.discount + old.member_discount_amount`；
//     `payable_cents = old.amount`。
//  2. **旧 invoices.type 的 `normal` 归一为 `new`**（新库 CHECK 只认 new/renew/…）。
//  3. **orders 的 7 个快照列打包成 `product_snapshot`**。
//
// # 幂等
//
// `INSERT ... ON DUPLICATE KEY UPDATE` 会更新金额列——重跑时若换算逻辑变了，
// 新值会覆盖旧值。这是**有意的**：换算错误修好后重跑应当生效，而不是被
// 「已存在」挡住留下错值。
package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// BillingInvoicesTable 迁移 `invoices` → `billing_invoices`。
type BillingInvoicesTable struct{}

// Name 返回表名。
func (BillingInvoicesTable) Name() string { return "billing_invoices" }

// NewCursor 返回老库最大 id。
func (BillingInvoicesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "invoices")
}

const upsertInvoiceSQL = `
INSERT INTO billing_invoices (
  id, invoice_no, user_id, order_id, origin_invoice_id, product_id,
  product_spec_snapshot, product_type_snapshot, service_id, type, status, currency,
  billing_cycle, quantity, amount_cents, discount_cents, member_discount_cents,
  payable_cents, paid_cents, coupon_id, user_coupon_id, coupon_code,
  config_snapshot, config_pricing_snapshot, coupon_snapshot, member_discount_snapshot,
  due_at, paid_at, cancelled_at, fulfillment_pending, fulfillment_pending_at,
  fulfillment_cleared_at, requires_refund, requires_refund_state, requires_refund_at,
  requires_refund_cleared_at, requires_refund_note, refund_cents, refund_method,
  refund_trace_id, refunded_at, remark, operator_name, trace_id, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  status = VALUES(status), payable_cents = VALUES(payable_cents),
  paid_cents = VALUES(paid_cents), amount_cents = VALUES(amount_cents),
  discount_cents = VALUES(discount_cents), member_discount_cents = VALUES(member_discount_cents),
  refund_cents = VALUES(refund_cents), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批账单。
func (BillingInvoicesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, invoice_no, user_id, order_id, origin_invoice_id, product_id,
       product_spec_snapshot, product_type_snapshot, service_id, type, amount,
       currency, discount, member_discount_amount, paid_amount, status, due_date,
       paid_at, coupon_id, user_coupon_id, coupon_code, billing_cycle, quantity,
       config_snapshot, config_pricing_snapshot, coupon_snapshot, member_discount_snapshot,
       fulfillment_pending, fulfillment_pending_at, fulfillment_cleared_at, requires_refund,
       refund_trace_id, refund_method, refund_amount, refunded_at, remark, operator,
       trace_id, created_at, updated_at
FROM invoices WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 invoices 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id                        uint64
			invoiceNo                 string
			userID                    uint64
			orderID, originInvoiceID  sql.NullInt64
			productID, serviceID      sql.NullInt64
			productSpec, productType  sql.NullString
			typ, currency             string
			amount, discount, memberDiscount, paidAmount string
			status                    string
			dueDate, paidAt           sql.NullTime
			couponID, userCouponID    sql.NullInt64
			couponCode                sql.NullString
			billingCycle              sql.NullString
			quantity                  sql.NullInt64
			configSnapshot, configPricing, couponSnapshot, memberDiscountSnapshot sql.NullString
			fulfillmentPending        bool
			fulfillmentPendingAt, fulfillmentClearedAt sql.NullTime
			requiresRefund            bool
			refundTraceID, refundMethod sql.NullString
			refundAmount              sql.NullString
			refundedAt                sql.NullTime
			remark, operator, traceID sql.NullString
			createdAt, updatedAt      sql.NullTime
		)
		if serr := rows.Scan(&id, &invoiceNo, &userID, &orderID, &originInvoiceID, &productID,
			&productSpec, &productType, &serviceID, &typ, &amount, &currency, &discount,
			&memberDiscount, &paidAmount, &status, &dueDate, &paidAt, &couponID, &userCouponID,
			&couponCode, &billingCycle, &quantity, &configSnapshot, &configPricing,
			&couponSnapshot, &memberDiscountSnapshot, &fulfillmentPending, &fulfillmentPendingAt,
			&fulfillmentClearedAt, &requiresRefund, &refundTraceID, &refundMethod, &refundAmount,
			&refundedAt, &remark, &operator, &traceID, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 invoices 失败: %w", serr)
		}

		amountCents, aerr := ParseDecimalCents(amount)
		if aerr != nil {
			return maxID, count, fmt.Errorf("账单 %d amount 解析失败: %w", id, aerr)
		}
		discountCents, derr := ParseDecimalCents(discount)
		if derr != nil {
			return maxID, count, fmt.Errorf("账单 %d discount 解析失败: %w", id, derr)
		}
		memberCents, merr := ParseDecimalCents(memberDiscount)
		if merr != nil {
			return maxID, count, fmt.Errorf("账单 %d member_discount 解析失败: %w", id, merr)
		}
		paidCents, perr := ParseDecimalCents(paidAmount)
		if perr != nil {
			return maxID, count, fmt.Errorf("账单 %d paid_amount 解析失败: %w", id, perr)
		}
		var refundCents int64
		if refundAmount.Valid {
			refundCents, err = ParseDecimalCents(refundAmount.String)
			if err != nil {
				return maxID, count, fmt.Errorf("账单 %d refund_amount 解析失败: %w", id, err)
			}
		}

		// 口径 1：旧 amount 是折后应付价，新 amount_cents 是目录价。
		grossCents := amountCents + discountCents + memberCents
		payableCents := amountCents

		// 口径 2：normal → new。
		newType := typ
		if newType == "normal" {
			newType = "new"
		}

		// 派生 requires_refund_state：老库只有布尔标记，新库拆成「是否打标 + 状态」。
		// 打标过且未清除 → pending；否则 none。清空时间老库没有，留空。
		refundState := "none"
		if requiresRefund {
			refundState = "pending"
		}

		if _, eerr := target.ExecContext(ctx, upsertInvoiceSQL,
			id, invoiceNo, userID, nullInt(orderID), nullInt(originInvoiceID), nullInt(productID),
			nullStr(productSpec), nullStr(productType), nullInt(serviceID), newType, status, currency,
			nullStr(billingCycle), nullInt(quantity),
			grossCents, discountCents, memberCents, payableCents, paidCents,
			nullInt(couponID), nullInt(userCouponID), nullStr(couponCode),
			nullStr(configSnapshot), nullStr(configPricing), nullStr(couponSnapshot),
			nullStr(memberDiscountSnapshot),
			nullTime(dueDate), nullTime(paidAt), nil, // cancelled_at：老库无此列
			fulfillmentPending, nullTime(fulfillmentPendingAt), nullTime(fulfillmentClearedAt),
			requiresRefund, refundState, nil, nil, "",
			refundCents, nullStr(refundMethod), nullStr(refundTraceID), nullTime(refundedAt),
			nullStr(remark), nullStr(operator), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_invoices id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 应付合计 + 已付合计。
//
// 老库的「应付」是 `amount`（折后），新库对应的列是 `payable_cents`。
// 目录价 `amount_cents` 老库没有对应列，因此只对账 payable/paid。
func (BillingInvoicesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "invoices", "billing_invoices"); err != nil {
		return err
	}
	if err := compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(amount * 100)), 0) FROM `invoices`",
		"SELECT COALESCE(SUM(payable_cents), 0) FROM billing_invoices",
		"应付合计"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(paid_amount * 100)), 0) FROM `invoices`",
		"SELECT COALESCE(SUM(paid_cents), 0) FROM billing_invoices",
		"已付合计")
}

// BillingOrdersTable 迁移 `orders` → `billing_orders`。
type BillingOrdersTable struct{}

// Name 返回表名。
func (BillingOrdersTable) Name() string { return "billing_orders" }

// NewCursor 返回老库最大 id。
func (BillingOrdersTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "orders")
}

const upsertOrderSQL = `
INSERT INTO billing_orders (
  id, order_no, user_id, product_id, product_snapshot, provision_plan_json, type, status,
  currency, amount_cents, discount_cents, member_discount_cents, paid_cents, refund_cents,
  billing_cycle, quantity, coupon_id, user_coupon_id, coupon_code, service_id,
  projection_type, paid_at, refunded_at, remark, operator_name, trace_id, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  status = VALUES(status), paid_cents = VALUES(paid_cents),
  refund_cents = VALUES(refund_cents), product_snapshot = VALUES(product_snapshot),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批订单。
func (BillingOrdersTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, order_no, user_id, product_id, product_spec_snapshot, product_type_snapshot,
       service_id, type, amount, currency, discount, member_discount_amount, paid_amount,
       refund_amount, billing_cycle, quantity, coupon_id, user_coupon_id, coupon_code,
       config_snapshot, config_pricing_snapshot, provision_plan_json, coupon_snapshot,
       member_discount_snapshot, service_snapshot, status, paid_at, refunded_at,
       created_at, updated_at, remark, operator, trace_id, projection_type
FROM orders WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 orders 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id uint64
			orderNo string
			userID uint64
			productID, serviceID sql.NullInt64
			productSpec, productType sql.NullString
			typ, amount, currency, discount, memberDiscount, paidAmount sql.NullString
			refundAmount sql.NullString
			billingCycle sql.NullString
			quantity sql.NullInt64
			couponID, userCouponID sql.NullInt64
			couponCode sql.NullString
			configSnapshot, configPricing, provisionPlan, couponSnapshot, memberDiscountSnapshot, serviceSnapshot sql.NullString
			status string
			paidAt, refundedAt, createdAt, updatedAt sql.NullTime
			remark, operator, traceID sql.NullString
			projectionType sql.NullString
		)
		if serr := rows.Scan(&id, &orderNo, &userID, &productID, &productSpec, &productType,
			&serviceID, &typ, &amount, &currency, &discount, &memberDiscount, &paidAmount,
			&refundAmount, &billingCycle, &quantity, &couponID, &userCouponID, &couponCode,
			&configSnapshot, &configPricing, &provisionPlan, &couponSnapshot,
			&memberDiscountSnapshot, &serviceSnapshot, &status, &paidAt, &refundedAt,
			&createdAt, &updatedAt, &remark, &operator, &traceID, &projectionType); serr != nil {
			return maxID, count, fmt.Errorf("扫描 orders 失败: %w", serr)
		}

		amountCents, err := ParseDecimalCents(amount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("订单 %d amount 解析失败: %w", id, err)
		}
		discountCents, err := ParseDecimalCents(discount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("订单 %d discount 解析失败: %w", id, err)
		}
		memberCents, err := ParseDecimalCents(memberDiscount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("订单 %d member_discount 解析失败: %w", id, err)
		}
		paidCents, err := ParseDecimalCents(paidAmount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("订单 %d paid_amount 解析失败: %w", id, err)
		}
		refundCents, err := ParseDecimalCents(refundAmount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("订单 %d refund_amount 解析失败: %w", id, err)
		}

		// 口径 3：7 个快照列打包。
		snapshot := packSnapshots(map[string]*string{
			"product_spec":     nullStr(productSpec),
			"product_type":     nullStr(productType),
			"config":           nullStr(configSnapshot),
			"config_pricing":   nullStr(configPricing),
			"coupon":           nullStr(couponSnapshot),
			"member_discount":  nullStr(memberDiscountSnapshot),
			"service":          nullStr(serviceSnapshot),
		})

		if _, eerr := target.ExecContext(ctx, upsertOrderSQL,
			id, orderNo, userID, nullInt(productID), snapshot, nullStr(provisionPlan),
			typ.String, status, currency,
			amountCents, discountCents, memberCents, paidCents, refundCents,
			nullStr(billingCycle), nullInt(quantity),
			nullInt(couponID), nullInt(userCouponID), nullStr(couponCode), nullInt(serviceID),
			nullStr(projectionType), nullTime(paidAt), nullTime(refundedAt),
			nullStr(remark), nullStr(operator), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_orders id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 已付合计 + 退款合计。
func (BillingOrdersTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "orders", "billing_orders"); err != nil {
		return err
	}
	if err := compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(paid_amount * 100)), 0) FROM `orders`",
		"SELECT COALESCE(SUM(paid_cents), 0) FROM billing_orders",
		"订单已付合计"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(refund_amount * 100)), 0) FROM `orders`",
		"SELECT COALESCE(SUM(refund_cents), 0) FROM billing_orders",
		"订单退款合计")
}

// BillingPaymentsTable 迁移 `payments` → `billing_payments`。
type BillingPaymentsTable struct{}

// Name 返回表名。
func (BillingPaymentsTable) Name() string { return "billing_payments" }

// NewCursor 返回老库最大 id。
func (BillingPaymentsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "payments")
}

const upsertPaymentSQL = `
INSERT INTO billing_payments (
  id, payment_no, user_id, invoice_id, order_id, plugin_id, plugin_key, plugin_name,
  gateway_key, payment_type, option_key, option_name, amount_cents, currency, status,
  out_trade_no, gateway_trade_no, callback_raw, paid_at, remark, operator_name, trace_id,
  created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  status = VALUES(status), gateway_trade_no = VALUES(gateway_trade_no),
  paid_at = VALUES(paid_at), callback_raw = VALUES(callback_raw), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批支付。
func (BillingPaymentsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, payment_no, user_id, order_id, invoice_id, plugin_id, plugin_key, plugin_name,
       gateway_key, payment_type, option_key, option_name, trade_no, amount, currency,
       status, callback_raw, paid_at, created_at, updated_at, remark, operator, trace_id
FROM payments WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 payments 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id uint64
			paymentNo string
			userID uint64
			orderID, invoiceID, pluginID sql.NullInt64
			pluginKey, pluginName, gatewayKey, paymentType, optionKey, optionName sql.NullString
			tradeNo sql.NullString
			amount, currency string
			status string
			callbackRaw sql.NullString
			paidAt, createdAt, updatedAt sql.NullTime
			remark, operator, traceID sql.NullString
		)
		if serr := rows.Scan(&id, &paymentNo, &userID, &orderID, &invoiceID, &pluginID,
			&pluginKey, &pluginName, &gatewayKey, &paymentType, &optionKey, &optionName,
			&tradeNo, &amount, &currency, &status, &callbackRaw, &paidAt, &createdAt,
			&updatedAt, &remark, &operator, &traceID); serr != nil {
			return maxID, count, fmt.Errorf("扫描 payments 失败: %w", serr)
		}
		amountCents, err := ParseDecimalCents(amount)
		if err != nil {
			return maxID, count, fmt.Errorf("支付 %d amount 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertPaymentSQL,
			id, paymentNo, userID, nullInt(invoiceID), nullInt(orderID), nullInt(pluginID),
			nullStr(pluginKey), nullStr(pluginName), nullStr(gatewayKey),
			nullStr(paymentType), nullStr(optionKey), nullStr(optionName),
			amountCents, currency, status,
			nil, // out_trade_no：老库没有该列
			nullStr(tradeNo), nullStr(callbackRaw), nullTime(paidAt),
			nullStr(remark), nullStr(operator), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_payments id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 金额合计。
func (BillingPaymentsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "payments", "billing_payments"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(amount * 100)), 0) FROM `payments`",
		"SELECT COALESCE(SUM(amount_cents), 0) FROM billing_payments",
		"支付金额合计")
}

// BillingRechargeRecordsTable 迁移 `recharge_records`。
type BillingRechargeRecordsTable struct{}

// Name 返回表名。
func (BillingRechargeRecordsTable) Name() string { return "billing_recharge_records" }

// NewCursor 返回老库最大 id。
func (BillingRechargeRecordsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "recharge_records")
}

const upsertRechargeSQL = `
INSERT INTO billing_recharge_records (
  id, record_no, user_id, order_id, invoice_id, payment_id, account_transaction_id,
  refund_id, origin_recharge_record_id, scene, direction, amount_cents, currency,
  entry_type, remark, operator_type, operator_id, operator_name, trace_id,
  created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE amount_cents = VALUES(amount_cents), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批充值记录。
func (BillingRechargeRecordsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, record_no, user_id, order_id, invoice_id, payment_id, account_transaction_id,
       refund_id, origin_recharge_record_id, scene, direction, amount, currency,
       entry_type, remark, operator_type, operator_id, operator_name, trace_id,
       created_at, updated_at
FROM recharge_records WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 recharge_records 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id uint64
			recordNo string
			userID uint64
			orderID, invoiceID, paymentID, acctTxID, refundID, originID sql.NullInt64
			scene, direction string
			amount, currency string
			entryType sql.NullString
			remark sql.NullString
			operatorType sql.NullString
			operatorID sql.NullInt64
			operatorName, traceID sql.NullString
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &recordNo, &userID, &orderID, &invoiceID, &paymentID,
			&acctTxID, &refundID, &originID, &scene, &direction, &amount, &currency,
			&entryType, &remark, &operatorType, &operatorID, &operatorName, &traceID,
			&createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 recharge_records 失败: %w", serr)
		}
		amountCents, err := ParseDecimalCents(amount)
		if err != nil {
			return maxID, count, fmt.Errorf("充值记录 %d amount 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertRechargeSQL,
			id, recordNo, userID, nullInt(orderID), nullInt(invoiceID), nullInt(paymentID),
			nullInt(acctTxID), nullInt(refundID), nullInt(originID), scene, direction,
			amountCents, currency, nullStr(entryType), nullStr(remark),
			nullStr(operatorType), nullInt(operatorID), nullStr(operatorName), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_recharge_records id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 金额合计。
func (BillingRechargeRecordsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "recharge_records", "billing_recharge_records"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(amount * 100)), 0) FROM `recharge_records`",
		"SELECT COALESCE(SUM(amount_cents), 0) FROM billing_recharge_records",
		"充值金额合计")
}

// BillingInvoiceItemsTable 迁移 `invoice_items`。
type BillingInvoiceItemsTable struct{}

// Name 返回表名。
func (BillingInvoiceItemsTable) Name() string { return "billing_invoice_items" }

// NewCursor 返回老库最大 id。
func (BillingInvoiceItemsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "invoice_items")
}

const upsertInvoiceItemSQL = `
INSERT INTO billing_invoice_items (
  id, invoice_id, item_name, item_type, quantity, unit_price_cents,
  discount_amount_cents, line_amount_cents, meta_json, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE line_amount_cents = VALUES(line_amount_cents),
  unit_price_cents = VALUES(unit_price_cents), discount_amount_cents = VALUES(discount_amount_cents)`

// MigrateBatch 迁移一批明细。
func (BillingInvoiceItemsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, invoice_id, item_name, item_type, quantity, unit_price, discount_amount,
       line_amount, meta_json, created_at, updated_at
FROM invoice_items WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 invoice_items 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, invoiceID uint64
			itemName string
			itemType sql.NullString
			quantity sql.NullInt64
			unitPrice, discountAmount, lineAmount sql.NullString
			metaJSON sql.NullString
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &invoiceID, &itemName, &itemType, &quantity,
			&unitPrice, &discountAmount, &lineAmount, &metaJSON, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 invoice_items 失败: %w", serr)
		}
		unitCents, err := ParseDecimalCents(unitPrice.String)
		if err != nil {
			return maxID, count, fmt.Errorf("明细 %d unit_price 解析失败: %w", id, err)
		}
		discCents, err := ParseDecimalCents(discountAmount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("明细 %d discount_amount 解析失败: %w", id, err)
		}
		lineCents, err := ParseDecimalCents(lineAmount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("明细 %d line_amount 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertInvoiceItemSQL,
			id, invoiceID, itemName, nullStr(itemType), nullInt(quantity),
			unitCents, discCents, lineCents, nullStr(metaJSON),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_invoice_items id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 行金额合计。
func (BillingInvoiceItemsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "invoice_items", "billing_invoice_items"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(line_amount * 100)), 0) FROM `invoice_items`",
		"SELECT COALESCE(SUM(line_amount_cents), 0) FROM billing_invoice_items",
		"明细行金额合计")
}

// packSnapshots 把多个快照列打包成一个 JSON 对象（跳过 nil）。
//
// 全空时返回 `{}`：新库列是 `JSON NOT NULL`，写 NULL 会违反约束。
func packSnapshots(fields map[string]*string) string {
	out := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		if v == nil || *v == "" {
			continue
		}
		// 老库这些列存的是 JSON 文本；若某行是坏 JSON，包成字符串保留原值
		// 而不是丢弃——迁移不得静默丢数据。
		if json.Valid([]byte(*v)) {
			out[k] = json.RawMessage(*v)
		} else {
			b, _ := json.Marshal(*v)
			out[k] = b
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "{}"
	}
	return string(b)
}
