// catalog 域的表迁移：商品类型、商品、服务实例。
//
// 三张表与老库几乎同构：`products.setup_fee`(DECIMAL) → `setup_fee_cents`(分)，
// `services.amount`(DECIMAL) → `amount_cents`(分)，其余列逐一对应。
//
// # 依赖顺序
//
//	product_types → products → services
//
// `products.product_type` 是类型编码（字符串，不是 FK），但业务查询会按它 JOIN
// 类型的 `code`；`services.product_id` 引用 products。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
)

// ProductTypesTable 迁移 `product_types`（列完全同构）。
type ProductTypesTable struct{}

// Name 返回表名。
func (ProductTypesTable) Name() string { return "catalog_product_types" }

// NewCursor 返回老库最大 id。
func (ProductTypesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "product_types")
}

const upsertProductTypeSQL = `
INSERT INTO catalog_product_types (
  id, code, label, icon, purchase_template_key, console_template_key,
  capabilities_json, billing_mode, fulfillment_mode, plugin_driven, sort_order,
  is_enabled, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  code = VALUES(code), label = VALUES(label), icon = VALUES(icon),
  capabilities_json = VALUES(capabilities_json), billing_mode = VALUES(billing_mode),
  fulfillment_mode = VALUES(fulfillment_mode), plugin_driven = VALUES(plugin_driven),
  sort_order = VALUES(sort_order), is_enabled = VALUES(is_enabled),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批商品类型。
func (ProductTypesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven, sort_order,
       is_enabled, created_at, updated_at
FROM product_types WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 product_types 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id                        uint64
			code, label               string
			icon, purchaseTpl, consoleTpl sql.NullString
			capabilities              sql.NullString
			billingMode, fulfillmentMode sql.NullString
			pluginDriven              bool
			sortOrder                 sql.NullInt64
			isEnabled                 bool
			createdAt, updatedAt      sql.NullTime
		)
		if serr := rows.Scan(&id, &code, &label, &icon, &purchaseTpl, &consoleTpl,
			&capabilities, &billingMode, &fulfillmentMode, &pluginDriven, &sortOrder,
			&isEnabled, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 product_types 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertProductTypeSQL,
			id, code, label, nullStr(icon), nullStr(purchaseTpl), nullStr(consoleTpl),
			nullStr(capabilities), nullStr(billingMode), nullStr(fulfillmentMode),
			pluginDriven, nullInt(sortOrder), isEnabled,
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 catalog_product_types id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (ProductTypesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "product_types", "catalog_product_types")
}

// ProductsTable 迁移 `products` → `catalog_products`。
type ProductsTable struct{}

// Name 返回表名。
func (ProductsTable) Name() string { return "catalog_products" }

// NewCursor 返回老库最大 id。
func (ProductsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "products")
}

const upsertProductSQL = `
INSERT INTO catalog_products (
  id, name, product_group_id, service_type_code, product_type, console_template,
  purchase_template_key, active_release_id, custom_display_name, remark, pricing,
  setup_fee_cents, config_options, purchase_requires, stock, status, sort_order,
  auto_setup, created_at, updated_at, deleted_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  name = VALUES(name), product_type = VALUES(product_type),
  pricing = VALUES(pricing), setup_fee_cents = VALUES(setup_fee_cents),
  config_options = VALUES(config_options), stock = VALUES(stock),
  status = VALUES(status), sort_order = VALUES(sort_order),
  active_release_id = VALUES(active_release_id), deleted_at = VALUES(deleted_at),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批商品。
func (ProductsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, name, product_group_id, service_type_code, product_type, console_template,
       purchase_template_key, active_release_id, custom_display_name, remark, pricing,
       setup_fee, config_options, purchase_requires, stock, status, sort_order,
       auto_setup, created_at, updated_at, deleted_at
FROM products WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 products 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id                    uint64
			name                  string
			productGroupID        sql.NullInt64
			serviceTypeCode       sql.NullString
			productType           string
			consoleTemplate, purchaseTpl sql.NullString
			activeReleaseID       sql.NullInt64
			customDisplayName, remark sql.NullString
			pricing               sql.NullString
			setupFee              sql.NullString
			configOptions         sql.NullString
			purchaseRequires      sql.NullString
			stock                 sql.NullInt64
			status                int8
			sortOrder             sql.NullInt64
			autoSetup             bool
			createdAt, updatedAt, deletedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &name, &productGroupID, &serviceTypeCode, &productType,
			&consoleTemplate, &purchaseTpl, &activeReleaseID, &customDisplayName, &remark,
			&pricing, &setupFee, &configOptions, &purchaseRequires, &stock, &status,
			&sortOrder, &autoSetup, &createdAt, &updatedAt, &deletedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 products 失败: %w", serr)
		}
		setupFeeCents, err := ParseDecimalCents(setupFee.String)
		if err != nil {
			return maxID, count, fmt.Errorf("商品 %d setup_fee 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertProductSQL,
			id, name, nullInt(productGroupID), nullStr(serviceTypeCode), productType,
			nullStr(consoleTemplate), nullStr(purchaseTpl), nullInt(activeReleaseID),
			nullStr(customDisplayName), nullStr(remark), nullStr(pricing),
			setupFeeCents, nullStr(configOptions), nullStr(purchaseRequires), nullInt(stock),
			status, nullInt(sortOrder), autoSetup,
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
			nullTime(deletedAt),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 catalog_products id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 初装费合计。
func (ProductsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "products", "catalog_products"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(setup_fee * 100)), 0) FROM `products`",
		"SELECT COALESCE(SUM(setup_fee_cents), 0) FROM catalog_products",
		"商品初装费合计")
}

// ServicesTable 迁移 `services` → `catalog_services`。
type ServicesTable struct{}

// Name 返回表名。
func (ServicesTable) Name() string { return "catalog_services" }

// NewCursor 返回老库最大 id。
func (ServicesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "services")
}

const upsertServiceSQL = `
INSERT INTO catalog_services (
  id, user_id, product_id, order_id, invoice_id, name, domain, billing_cycle,
  amount_cents, locked_pricing, renew_coupon_id, renew_coupon_snapshot, status,
  provision_data, expires_at, auto_renew, suspended_reason, created_at, updated_at,
  remark, operator, trace_id, provision_lease_token, provision_lease_until,
  provision_attempts
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  status = VALUES(status), amount_cents = VALUES(amount_cents),
  expires_at = VALUES(expires_at), auto_renew = VALUES(auto_renew),
  suspended_reason = VALUES(suspended_reason), provision_data = VALUES(provision_data),
  provision_lease_token = VALUES(provision_lease_token),
  provision_lease_until = VALUES(provision_lease_until),
  provision_attempts = VALUES(provision_attempts), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批服务实例。
func (ServicesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, user_id, product_id, order_id, invoice_id, name, domain, billing_cycle,
       amount, locked_pricing, renew_coupon_id, renew_coupon_snapshot, status,
       provision_data, expires_at, auto_renew, suspended_reason, created_at, updated_at,
       remark, operator, trace_id, provision_lease_token, provision_lease_until,
       provision_attempts
FROM services WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 services 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id                    uint64
			userID, productID     uint64
			orderID, invoiceID    sql.NullInt64
			name                  string
			domain, billingCycle  sql.NullString
			amount                string
			lockedPricing         sql.NullString
			renewCouponID         sql.NullInt64
			renewCouponSnapshot   sql.NullString
			status                string
			provisionData         sql.NullString
			expiresAt             sql.NullTime
			autoRenew             bool
			suspendedReason       sql.NullString
			createdAt, updatedAt sql.NullTime
			remark, operator, traceID sql.NullString
			leaseToken            sql.NullString
			leaseUntil            sql.NullTime
			attempts              sql.NullInt64
		)
		if serr := rows.Scan(&id, &userID, &productID, &orderID, &invoiceID, &name, &domain,
			&billingCycle, &amount, &lockedPricing, &renewCouponID, &renewCouponSnapshot,
			&status, &provisionData, &expiresAt, &autoRenew, &suspendedReason,
			&createdAt, &updatedAt, &remark, &operator, &traceID, &leaseToken,
			&leaseUntil, &attempts); serr != nil {
			return maxID, count, fmt.Errorf("扫描 services 失败: %w", serr)
		}
		amountCents, err := ParseDecimalCents(amount)
		if err != nil {
			return maxID, count, fmt.Errorf("服务 %d amount 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertServiceSQL,
			id, userID, productID, nullInt(orderID), nullInt(invoiceID), name,
			nullStr(domain), nullStr(billingCycle), amountCents, nullStr(lockedPricing),
			nullInt(renewCouponID), nullStr(renewCouponSnapshot), status,
			nullStr(provisionData), nullTime(expiresAt), autoRenew, nullStr(suspendedReason),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
			nullStr(remark), nullStr(operator), nullStr(traceID),
			nullStr(leaseToken), nullTime(leaseUntil), nullInt(attempts),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 catalog_services id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 服务金额合计。
func (ServicesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, "services", "catalog_services"); err != nil {
		return err
	}
	return compareMoneySum(ctx, legacy, target,
		"SELECT COALESCE(SUM(ROUND(amount * 100)), 0) FROM `services`",
		"SELECT COALESCE(SUM(amount_cents), 0) FROM catalog_services",
		"服务金额合计")
}
