// 同构表的声明式清单。
//
// 这些表老库与新库**列名一一对应**，没有口径换算（金额已是分、无快照打包、
// 无枚举归一）。用 `NewUniform` 生成迁移，避免为每张表各写 100 行。
//
// 只放真正同构的表。凡涉及以下任一情况，必须手写：
//   - 金额是 DECIMAL 元（需 ParseDecimalCents）
//   - 有快照列打包 / 枚举归一 / 派生列
//   - 新库多列或列名不同
package migrate

// sms 域同构表（10 张）。
//
// `sql.NullTime` 类列都标 KindTime：老库 timestamp 按 +08:00 写入，
// 不转会整体偏移 8 小时。

func smsCols(names ...string) []Column {
	out := make([]Column, len(names))
	for i, n := range names {
		out[i] = Column{Name: n, Kind: KindDirect}
	}
	return out
}

// withTime 把指定列标成 KindTime。
func withTime(cols []Column, names ...string) []Column {
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	for i := range cols {
		if set[cols[i].Name] {
			cols[i].Kind = KindTime
		}
	}
	return cols
}

// SMSUniformTables 返回 sms 域的同构表清单。
func SMSUniformTables() []Table {
	return []Table{
		NewUniform("sms_channels", "sms_channels",
			withTime(smsCols("id", "code", "name", "provider_key", "provider_channel_id",
				"status", "priority", "weight", "price_cents_per_segment", "daily_cap",
				"supports_regions_json", "last_health_at", "created_at", "updated_at"),
				"last_health_at", "created_at", "updated_at")),

		NewUniform("sms_channel_routes", "sms_channel_routes",
			withTime(smsCols("id", "user_id", "channel_id", "priority", "match_type",
				"match_value", "status", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("sms_message_recipients", "sms_message_recipients",
			withTime(smsCols("id", "batch_id", "message_id", "seq", "recipient",
				"recipient_masked", "recipient_hash", "status", "blocked_by", "reason_code",
				"reason_text", "provider_code", "billable_count", "created_at"),
				"created_at")),

		NewUniform("sms_package_skus", "sms_package_skus",
			withTime(smsCols("id", "code", "name", "count", "valid_days", "price_cents",
				"status", "sort_order", "description", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("sms_payg_charges", "sms_payg_charges",
			withTime(smsCols("id", "user_id", "batch_id", "message_id", "quantity",
				"unit_price_cents", "amount_cents", "status", "ledger_entry_id", "created_at"),
				"created_at")),

		NewUniform("sms_pack_transactions", "sms_pack_transactions",
			withTime(smsCols("id", "pack_id", "user_id", "type", "delta_count",
				"count_after", "message_id", "operator_type", "operator_id", "remark", "created_at"),
				"created_at")),

		NewUniform("sms_provider_templates", "sms_provider_templates",
			withTime(smsCols("id", "plugin_key", "title", "business_code",
				"provider_template_id", "provider_sign", "content", "remark",
				"variables_json", "status", "reject_reason", "raw_json", "synced_at",
				"created_at", "updated_at"),
				"synced_at", "created_at", "updated_at")),

		NewUniform("sms_anomaly_events", "sms_anomaly_events",
			withTime(smsCols("id", "user_id", "rule_code", "window_start", "window_end",
				"metric_value", "threshold", "baseline_value", "status", "email_sent_at",
				"detail_json", "created_at"),
				"window_start", "window_end", "email_sent_at", "created_at")),

		NewUniform("sms_guard_events", "sms_guard_events",
			withTime(smsCols("id", "user_id", "batch_id", "scope", "rule_code",
				"recipient_hash", "recipient_masked", "limit_value", "current_value", "hit_at"),
				"hit_at")),

		NewUniform("sms_templates", "sms_templates",
			withTime(smsCols("id", "user_id", "is_platform", "name", "scene", "content",
				"variables_json", "remark", "status", "reject_reason", "provider_key",
				"provider_template_id", "provider_status", "provider_status_text",
				"provider_reason", "provider_submitted_at", "provider_synced_at",
				"submitted_at", "reviewed_by", "reviewed_at", "usage_count",
				"created_at", "updated_at"),
				"provider_submitted_at", "provider_synced_at", "submitted_at",
				"reviewed_at", "created_at", "updated_at")),
	}
}
