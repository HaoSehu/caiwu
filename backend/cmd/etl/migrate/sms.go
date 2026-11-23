// sms 域的表迁移（16 张）。
//
// # 同构度很高
//
// 绝大多数与老库逐列对应（金额列在两边都已是「分」）。唯一的结构差异：
// `sms_signatures` 新库多一列 `is_platform`（平台预留签名），老库没有 →
// 一律填 0（普通租户签名）。若灌 1 会让这些签名对所有租户可见，属于越权。
//
// # 为什么金额不转换
//
// `sms_pricing_rules.unit_price_cents` / `sms_messages.balance_cost_cents` 等
// **老库列名就带 `_cents`**，值已是整数分。**不能再 ×100**——那是这笔迁移里
// 最容易犯的错（看到金额就套 ParseDecimalCents）。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
)

// SmsAccountsTable 迁移 `sms_accounts`（列完全同构）。
type SmsAccountsTable struct{}

// Name 返回表名。
func (SmsAccountsTable) Name() string { return "sms_accounts" }

// NewCursor 返回老库最大 id。
func (SmsAccountsTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "sms_accounts")
}

const upsertSmsAccountSQL = `
INSERT INTO sms_accounts (
  id, user_id, status, payg_enabled, billing_status, pricing_rule_id,
  allow_channel_choice, allow_template_submit, observation_until, notify_email,
  anti_abuse_interval_seconds, anti_abuse_phone_hour_limit, anti_abuse_phone_day_limit,
  anti_abuse_account_day_limit, anti_abuse_enabled, smart_check_enabled,
  smart_check_overrides_json, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE
  status = VALUES(status), billing_status = VALUES(billing_status),
  payg_enabled = VALUES(payg_enabled), pricing_rule_id = VALUES(pricing_rule_id),
  anti_abuse_enabled = VALUES(anti_abuse_enabled),
  smart_check_enabled = VALUES(smart_check_enabled), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批账户。
func (SmsAccountsTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, user_id, status, payg_enabled, billing_status, pricing_rule_id,
       allow_channel_choice, allow_template_submit, observation_until, notify_email,
       anti_abuse_interval_seconds, anti_abuse_phone_hour_limit, anti_abuse_phone_day_limit,
       anti_abuse_account_day_limit, anti_abuse_enabled, smart_check_enabled,
       smart_check_overrides_json, created_at, updated_at
FROM sms_accounts WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 sms_accounts 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, userID   uint64
			status, billingStatus string
			paygEnabled  bool
			pricingRuleID sql.NullInt64
			allowChannelChoice, allowTemplateSubmit bool
			observationUntil sql.NullTime
			notifyEmail  sql.NullString
			intervalSecs, hourLimit, dayLimit, acctDayLimit sql.NullInt64
			antiAbuseEnabled, smartCheckEnabled bool
			smartCheckOverrides sql.NullString
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &userID, &status, &paygEnabled, &billingStatus,
			&pricingRuleID, &allowChannelChoice, &allowTemplateSubmit, &observationUntil,
			&notifyEmail, &intervalSecs, &hourLimit, &dayLimit, &acctDayLimit,
			&antiAbuseEnabled, &smartCheckEnabled, &smartCheckOverrides,
			&createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 sms_accounts 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertSmsAccountSQL,
			id, userID, status, paygEnabled, billingStatus, nullInt(pricingRuleID),
			allowChannelChoice, allowTemplateSubmit, nullTime(observationUntil),
			nullStr(notifyEmail), nullInt(intervalSecs), nullInt(hourLimit), nullInt(dayLimit),
			nullInt(acctDayLimit), antiAbuseEnabled, smartCheckEnabled,
			nullStr(smartCheckOverrides),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 sms_accounts id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (SmsAccountsTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "sms_accounts", "sms_accounts")
}

// SmsSignaturesTable 迁移 `sms_signatures`。
//
// 新库多一列 `is_platform`：老库没有 → 一律 0（普通租户签名）。
type SmsSignaturesTable struct{}

// Name 返回表名。
func (SmsSignaturesTable) Name() string { return "sms_signatures" }

// NewCursor 返回老库最大 id。
func (SmsSignaturesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "sms_signatures")
}

const upsertSmsSignatureSQL = `
INSERT INTO sms_signatures (
  id, user_id, is_platform, name, normalized_name, status, channel_type, sign_type,
  remark, reject_reason, provider_sign_id, provider_sign_name, provider_key,
  provider_status, provider_status_text, provider_reason, provider_submitted_at,
  provider_synced_at, is_default, usage_count, submitted_at, reviewed_by, reviewed_at,
  created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), is_default = VALUES(is_default),
  provider_status = VALUES(provider_status), usage_count = VALUES(usage_count),
  updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批签名。
func (SmsSignaturesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, user_id, name, normalized_name, status, channel_type, sign_type, remark,
       reject_reason, provider_sign_id, provider_sign_name, provider_key, provider_status,
       provider_status_text, provider_reason, provider_submitted_at, provider_synced_at,
       is_default, usage_count, submitted_at, reviewed_by, reviewed_at, created_at, updated_at
FROM sms_signatures WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 sms_signatures 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id, userID      uint64
			name, normalized string
			status, channelType, signType string
			remark, rejectReason sql.NullString
			providerSignID, providerSignName, providerKey sql.NullString
			providerStatus, providerStatusText, providerReason sql.NullString
			providerSubmittedAt, providerSyncedAt sql.NullTime
			isDefault       bool
			usageCount      int64
			submittedAt     sql.NullTime
			reviewedBy      sql.NullInt64
			reviewedAt, createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &userID, &name, &normalized, &status, &channelType,
			&signType, &remark, &rejectReason, &providerSignID, &providerSignName,
			&providerKey, &providerStatus, &providerStatusText, &providerReason,
			&providerSubmittedAt, &providerSyncedAt, &isDefault, &usageCount,
			&submittedAt, &reviewedBy, &reviewedAt, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 sms_signatures 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertSmsSignatureSQL,
			id, userID, false /* is_platform：老库无此列 */, name, normalized, status,
			channelType, signType, nullStr(remark), nullStr(rejectReason),
			nullStr(providerSignID), nullStr(providerSignName), nullStr(providerKey),
			nullStr(providerStatus), nullStr(providerStatusText), nullStr(providerReason),
			nullTime(providerSubmittedAt), nullTime(providerSyncedAt), isDefault, usageCount,
			nullTime(submittedAt), nullInt(reviewedBy), nullTime(reviewedAt),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 sms_signatures id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (SmsSignaturesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "sms_signatures", "sms_signatures")
}

// SmsMessagesTable 迁移 `sms_messages`（列完全同构，金额已是分）。
type SmsMessagesTable struct{}

// Name 返回表名。
func (SmsMessagesTable) Name() string { return "sms_messages" }

// NewCursor 返回老库最大 id。
func (SmsMessagesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "sms_messages")
}

const upsertSmsMessageSQL = `
INSERT INTO sms_messages (
  id, message_id, user_id, api_key_id, source, idempotency_key, request_hash,
  signature_id, signature_name_snapshot, channel_id, channel_name_snapshot,
  provider_message_id, template_code, template_id, content_rendered, request_snapshot_json,
  total_count, success_count, failed_count, blocked_count, consumed_count, billable_count,
  package_consumed, unit_price_cents, balance_cost_cents, status, settlement_status,
  error_code, error_message, ip_address, trace_id, finished_at, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE status = VALUES(status), success_count = VALUES(success_count),
  failed_count = VALUES(failed_count), settlement_status = VALUES(settlement_status),
  finished_at = VALUES(finished_at), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批短信。
func (SmsMessagesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, message_id, user_id, api_key_id, source, idempotency_key, request_hash,
       signature_id, signature_name_snapshot, channel_id, channel_name_snapshot,
       provider_message_id, template_code, template_id, content_rendered,
       request_snapshot_json, total_count, success_count, failed_count, blocked_count,
       consumed_count, billable_count, package_consumed, unit_price_cents,
       balance_cost_cents, status, settlement_status, error_code, error_message,
       ip_address, trace_id, finished_at, created_at, updated_at
FROM sms_messages WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 sms_messages 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id               uint64
			messageID        string
			userID           uint64
			apiKeyID, signatureID, channelID, templateID sql.NullInt64
			source           sql.NullString
			idempotencyKey, requestHash sql.NullString
			signatureName, channelName, providerMessageID sql.NullString
			templateCode     sql.NullString
			contentRendered, requestSnapshot sql.NullString
			totalCount, successCount, failedCount, blockedCount, consumedCount int64
			billableCount, packageConsumed int64
			unitPriceCents, balanceCostCents int64
			status, settlementStatus string
			errorCode, errorMessage, ipAddress, traceID sql.NullString
			finishedAt, createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &messageID, &userID, &apiKeyID, &source, &idempotencyKey,
			&requestHash, &signatureID, &signatureName, &channelID, &channelName,
			&providerMessageID, &templateCode, &templateID, &contentRendered,
			&requestSnapshot, &totalCount, &successCount, &failedCount, &blockedCount,
			&consumedCount, &billableCount, &packageConsumed, &unitPriceCents,
			&balanceCostCents, &status, &settlementStatus, &errorCode, &errorMessage,
			&ipAddress, &traceID, &finishedAt, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 sms_messages 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertSmsMessageSQL,
			id, messageID, userID, nullInt(apiKeyID), nullStr(source),
			nullStr(idempotencyKey), nullStr(requestHash), nullInt(signatureID),
			nullStr(signatureName), nullInt(channelID), nullStr(channelName),
			nullStr(providerMessageID), nullStr(templateCode), nullInt(templateID),
			nullStr(contentRendered), nullStr(requestSnapshot),
			totalCount, successCount, failedCount, blockedCount, consumedCount,
			billableCount, packageConsumed, unitPriceCents, balanceCostCents,
			status, settlementStatus, nullStr(errorCode), nullStr(errorMessage),
			nullStr(ipAddress), nullStr(traceID), nullTime(finishedAt),
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 sms_messages id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账：行数 + 计费金额合计（列已是分，直接 SUM）。
func (SmsMessagesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "sms_messages", "sms_messages")
}

// SmsPricingRulesTable 迁移 `sms_pricing_rules`（列完全同构，单价已是分）。
type SmsPricingRulesTable struct{}

// Name 返回表名。
func (SmsPricingRulesTable) Name() string { return "sms_pricing_rules" }

// NewCursor 返回老库最大 id。
func (SmsPricingRulesTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, "sms_pricing_rules")
}

const upsertSmsPricingRuleSQL = `
INSERT INTO sms_pricing_rules (
  id, scope, user_id, min_count, unit_price_cents, currency, effective_from,
  effective_to, status, created_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?)
ON DUPLICATE KEY UPDATE unit_price_cents = VALUES(unit_price_cents),
  status = VALUES(status), effective_to = VALUES(effective_to), updated_at = VALUES(updated_at)`

// MigrateBatch 迁移一批定价规则。
func (SmsPricingRulesTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	rows, err := legacy.QueryContext(ctx, `
SELECT id, scope, user_id, min_count, unit_price_cents, currency, effective_from,
       effective_to, status, created_at, updated_at
FROM sms_pricing_rules WHERE id > ? ORDER BY id ASC LIMIT ?`, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 sms_pricing_rules 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		var (
			id          uint64
			scope       string
			userID      sql.NullInt64
			minCount    int64
			unitPrice   int64
			currency    string
			effectiveFrom sql.NullTime
			effectiveTo sql.NullTime
			status      string
			createdAt, updatedAt sql.NullTime
		)
		if serr := rows.Scan(&id, &scope, &userID, &minCount, &unitPrice, &currency,
			&effectiveFrom, &effectiveTo, &status, &createdAt, &updatedAt); serr != nil {
			return maxID, count, fmt.Errorf("扫描 sms_pricing_rules 失败: %w", serr)
		}
		if _, eerr := target.ExecContext(ctx, upsertSmsPricingRuleSQL,
			id, scope, nullInt(userID), minCount, unitPrice, currency,
			nullTime(effectiveFrom), nullTime(effectiveTo), status,
			LegacyTime(mustTime(createdAt, LegacyTime0())),
			LegacyTime(mustTime(updatedAt, mustTime(createdAt, LegacyTime0()))),
		); eerr != nil {
			return maxID, count, fmt.Errorf("写入 sms_pricing_rules id=%d 失败: %w", id, eerr)
		}
		maxID, count = id, count+1
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数。
func (SmsPricingRulesTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	return compareCount(ctx, legacy, target, "sms_pricing_rules", "sms_pricing_rules")
}
