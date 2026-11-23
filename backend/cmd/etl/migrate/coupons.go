// 优惠券两张表（`coupons` / `coupon_campaigns`）。
//
// # 多态折扣列（最容易错的一处）
//
// 旧库 `discount_value` 是**多态列**：`discount_type` 决定它的含义。
//
//	discount_type = fixed      → 金额（元）  → discount_value_cents（分）
//	discount_type = percentage → 折扣率（90 = 9 折）→ discount_percent_bp（万分比 9000）
//
// **percentage 不是「90%」而是「9 折」**：9000 bp = 90%。直接把 90 写进
// `discount_percent_bp` 会变成 0.9%（差 100 倍），且校验能过（>=0），
// 不会报错——这类错误只能靠对账发现，因此这里按 type 严格分流。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// CouponsTable 迁移 `coupons` → `billing_coupons`。
type CouponsTable struct{}

// Name 返回表名。
func (CouponsTable) Name() string { return "billing_coupons" }

// NewCursor 返回老库最大 id。
func (CouponsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "coupons")
}

const upsertCouponSQL = `
INSERT INTO billing_coupons (
  id, coupon_campaign_id, name, code, description, distribution_type, discount_scope,
  discount_type, discount_value_cents, discount_percent_bp, min_amount_cents,
  max_discount_amount_cents, billing_cycles, product_ids, requires_product_ids,
  first_order_only, only_old_client, is_discount, total_usage_limit, per_user_limit,
  used_count, status, sort_order, starts_at, expires_at, remark, operator_name,
  trace_id, created_at, updated_at, deleted_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE name = VALUES(name), status = VALUES(status),
  used_count = VALUES(used_count), deleted_at = VALUES(deleted_at),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批券模板。
func (CouponsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, coupon_campaign_id, name, code, description, distribution_type,
       discount_scope, discount_type, discount_value, min_amount, max_discount_amount,
       billing_cycles, product_ids, requires_product_ids, first_order_only,
       only_old_client, is_discount, total_usage_limit, per_user_limit, used_count,
       status, sort_order, starts_at, expires_at, remark, operator, trace_id,
       created_at, updated_at, deleted_at
FROM coupons WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 coupons 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id              uint64
			campaignID      sql.NullInt64
			name, code      string
			description, distributionType, discountScope sql.NullString
			discountType    string
			discountValue   string
			minAmount, maxDiscount sql.NullString
			billingCycles, productIDs, requiresProductIDs sql.NullString
			firstOrderOnly, onlyOldClient, isDiscount bool
			totalUsageLimit, perUserLimit sql.NullInt64
			usedCount       int64
			status          int8
			sortOrder       sql.NullInt64
			startsAt, expiresAt sql.NullTime
			remark, operator, traceID sql.NullString
			createdAt, updatedAt, deletedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &campaignID, &name, &code, &description,
			&distributionType, &discountScope, &discountType, &discountValue, &minAmount,
			&maxDiscount, &billingCycles, &productIDs, &requiresProductIDs,
			&firstOrderOnly, &onlyOldClient, &isDiscount, &totalUsageLimit,
			&perUserLimit, &usedCount, &status, &sortOrder, &startsAt, &expiresAt,
			&remark, &operator, &traceID, &createdAt, &updatedAt, &deletedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 coupons 失败: %w", serr)
		}

		valueCents, percentBp, derr := couponDiscount(discountType, discountValue)
		if derr != nil {
			return maxID, count, fmt.Errorf("券 %d 折扣值转换失败: %w", id, derr)
		}
		minCents, err := ParseDecimalCents(minAmount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("券 %d min_amount 解析失败: %w", id, err)
		}
		maxCents, err := ParseDecimalCents(maxDiscount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("券 %d max_discount 解析失败: %w", id, err)
		}

		if _, eerr := target.ExecContext(ctx, upsertCouponSQL,
			id, nullInt(campaignID), name, code, nullStr(description),
			nullStr(distributionType), nullStr(discountScope), discountType,
			valueCents, percentBp, minCents, maxCents,
			nullStr(billingCycles), nullStr(productIDs), nullStr(requiresProductIDs),
			firstOrderOnly, onlyOldClient, isDiscount, nullInt(totalUsageLimit),
			nullInt(perUserLimit), usedCount, status, nullInt(sortOrder),
			nullTime(startsAt), nullTime(expiresAt), nullStr(remark), nullStr(operator),
			nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
			nullTime(deletedAt),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_coupons id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (CouponsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "coupons", "billing_coupons")
}

// CouponCampaignsTable 迁移 `coupon_campaigns` → `billing_coupon_campaigns`。
type CouponCampaignsTable struct{}

// Name 返回表名。
func (CouponCampaignsTable) Name() string { return "billing_coupon_campaigns" }

// NewCursor 返回老库最大 id。
func (CouponCampaignsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "coupon_campaigns")
}

const upsertCouponCampaignSQL = `
INSERT INTO billing_coupon_campaigns (
  id, name, description, weekdays, trigger_time, issue_quantity, valid_duration_hours,
  discount_scope, discount_type, discount_value_cents, discount_percent_bp,
  min_amount_cents, max_discount_amount_cents, billing_cycles, product_ids,
  requires_product_ids, first_order_only, only_old_client, is_discount,
  per_user_limit, status, sort_order, last_dispatched_at, last_coupon_id, remark,
  operator_name, trace_id, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), last_dispatched_at = VALUES(last_dispatched_at),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批发券活动。
func (CouponCampaignsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, name, description, weekdays, trigger_time, issue_quantity,
       valid_duration_hours, discount_scope, discount_type, discount_value,
       min_amount, max_discount_amount, billing_cycles, product_ids,
       requires_product_ids, first_order_only, only_old_client, is_discount,
       per_user_limit, status, sort_order, last_dispatched_at, last_coupon_id,
       remark, operator, trace_id, created_at, updated_at
FROM coupon_campaigns WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 coupon_campaigns 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id             uint64
			name           string
			description    sql.NullString
			weekdays       sql.NullString
			triggerTime    sql.NullString
			issueQuantity  sql.NullInt64
			validHours     sql.NullInt64
			discountScope  sql.NullString
			discountType   string
			discountValue  string
			minAmount, maxDiscount sql.NullString
			billingCycles, productIDs, requiresProductIDs sql.NullString
			firstOrderOnly, onlyOldClient, isDiscount bool
			perUserLimit   sql.NullInt64
			status         int8
			sortOrder      sql.NullInt64
			lastDispatchedAt sql.NullTime
			lastCouponID   sql.NullInt64
			remark, operator, traceID sql.NullString
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &name, &description, &weekdays, &triggerTime,
			&issueQuantity, &validHours, &discountScope, &discountType, &discountValue,
			&minAmount, &maxDiscount, &billingCycles, &productIDs, &requiresProductIDs,
			&firstOrderOnly, &onlyOldClient, &isDiscount, &perUserLimit, &status,
			&sortOrder, &lastDispatchedAt, &lastCouponID, &remark, &operator, &traceID,
			&createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 coupon_campaigns 失败: %w", serr)
		}
		valueCents, percentBp, derr := couponDiscount(discountType, discountValue)
		if derr != nil {
			return maxID, count, fmt.Errorf("活动 %d 折扣值转换失败: %w", id, derr)
		}
		minCents, err := ParseDecimalCents(minAmount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("活动 %d min_amount 解析失败: %w", id, err)
		}
		maxCents, err := ParseDecimalCents(maxDiscount.String)
		if err != nil {
			return maxID, count, fmt.Errorf("活动 %d max_discount 解析失败: %w", id, err)
		}
		if _, eerr := target.ExecContext(ctx, upsertCouponCampaignSQL,
			id, name, nullStr(description), nullStr(weekdays), nullStr(triggerTime),
			nullInt(issueQuantity), nullInt(validHours), nullStr(discountScope),
			discountType, valueCents, percentBp, minCents, maxCents,
			nullStr(billingCycles), nullStr(productIDs), nullStr(requiresProductIDs),
			firstOrderOnly, onlyOldClient, isDiscount, nullInt(perUserLimit), status,
			nullInt(sortOrder), nullTime(lastDispatchedAt), nullInt(lastCouponID),
			nullStr(remark), nullStr(operator), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_coupon_campaigns id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (CouponCampaignsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "coupon_campaigns", "billing_coupon_campaigns")
}

// UserCouponsTable 迁移 `user_coupons`（仅 `operator` → `operator_name`）。
type UserCouponsTable struct{}

// Name 返回表名。
func (UserCouponsTable) Name() string { return "billing_user_coupons" }

// NewCursor 返回老库最大 id。
func (UserCouponsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "user_coupons")
}

const upsertUserCouponSQL = `
INSERT INTO billing_user_coupons (
  id, uid, coupon_id, user_id, receive_type, status, claimed_at, used_at,
  revoked_at, reserved_until, granted_at, last_used_at, remark, operator_name,
  trace_id, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), used_at = VALUES(used_at),
  revoked_at = VALUES(revoked_at), last_used_at = VALUES(last_used_at),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批领券记录。
func (UserCouponsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, uid, coupon_id, user_id, receive_type, status, claimed_at, used_at,
       revoked_at, reserved_until, granted_at, last_used_at, remark, operator,
       trace_id, created_at, updated_at
FROM user_coupons WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 user_coupons 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, couponID, userID uint64
			uid            sql.NullString
			receiveType    sql.NullString
			status         string
			claimedAt, usedAt, revokedAt, reservedUntil, grantedAt, lastUsedAt sql.NullTime
			remark, operator, traceID sql.NullString
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &uid, &couponID, &userID, &receiveType, &status,
			&claimedAt, &usedAt, &revokedAt, &reservedUntil, &grantedAt, &lastUsedAt,
			&remark, &operator, &traceID, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 user_coupons 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertUserCouponSQL,
			id, nullStr(uid), couponID, userID, nullStr(receiveType), status,
			nullTime(claimedAt), nullTime(usedAt), nullTime(revokedAt),
			nullTime(reservedUntil), nullTime(grantedAt), nullTime(lastUsedAt),
			nullStr(remark), nullStr(operator), nullStr(traceID),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 billing_user_coupons id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (UserCouponsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "user_coupons", "billing_user_coupons")
}

// couponDiscount 按 discount_type 把多态 discount_value 拆成两列。
//
// fixed → 分；percentage → 万分比（旧库存 90 表示 9 折 = 9000 bp）。
// 未知类型**报错**而不是猜：猜错会让优惠力度差 100 倍且不触发任何校验。
func couponDiscount(discountType, value string) (cents int64, bp int64, err error) {
	switch strings.ToLower(strings.TrimSpace(discountType)) {
	case "fixed", "override":
		// override 在旧库同样按金额处理（见 000010 注释：fixed/override 存金额）。
		c, cerr := ParseDecimalCents(value)
		if cerr != nil {
			return 0, 0, cerr
		}
		return c, 0, nil
	case "percentage", "percent":
		// 旧库存的是「百分数形式的折扣率」：90 = 9 折 = 90% → 9000 bp。
		b, berr := percentToBps(value)
		if berr != nil {
			return 0, 0, berr
		}
		return 0, int64(b), nil
	default:
		return 0, 0, fmt.Errorf("未知的 discount_type %q", discountType)
	}
}
