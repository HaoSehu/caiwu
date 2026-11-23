// 其余域的同构表声明（38 张）。
//
// 这些表老库与新库**列名与顺序完全一致**，金额已是分，无口径换算。
// 用 `NewUniform` 声明，避免手写 38 × 100 行。

package migrate

// uniformCols 取列名并全部标 KindDirect。
func uniformCols(names ...string) []Column {
	out := make([]Column, len(names))
	for i, n := range names {
		out[i] = Column{Name: n, Kind: KindDirect}
	}
	return out
}

// markTime 把指定列标成 KindTime。
func markTime(cols []Column, names ...string) []Column {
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

// PlatformUniformTables 返回 platform / notification / plugin / upstream /
// provisioning / catalog 等的同构表。
func PlatformUniformTables() []Table {
	return []Table{
		// ── identity 补充 ──
		NewUniform("identity_api_call_logs", "api_call_logs",
			markTime(uniformCols("id", "api_key_id", "user_id", "method", "path", "status",
				"business_code", "ip_address", "duration_ms", "request_id", "created_at"),
				"created_at")),

		NewUniform("identity_member_levels", "member_levels",
			markTime(uniformCols("id", "name", "status", "remark", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("identity_user_notifications", "user_notifications",
			markTime(uniformCols("id", "user_id", "type", "title", "content", "link", "data",
				"read_at", "created_at", "updated_at"),
				"read_at", "created_at", "updated_at")),

		// ── catalog 补充 ──
		NewUniform("catalog_approval_requests", "approval_requests",
			markTime(uniformCols("id", "subject_type", "subject_id", "action", "risk_level",
				"payload_hash", "status", "requested_by", "decided_by", "reason",
				"decided_at", "created_at", "updated_at"),
				"decided_at", "created_at", "updated_at")),

		NewUniform("catalog_attribute_schemas", "catalog_attribute_schemas",
			markTime(uniformCols("id", "product_type_code", "version", "schema_json",
				"checksum", "is_active", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("catalog_first_product_groups", "first_product_groups",
			markTime(uniformCols("id", "code", "product_type", "name", "slug", "description",
				"icon", "banner_image", "sort_order", "is_visible", "is_system",
				"created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("catalog_second_product_groups", "second_product_groups",
			markTime(uniformCols("id", "first_product_group_id", "name", "slug", "description",
				"banner_image", "sort_order", "is_visible", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("catalog_third_product_groups", "third_product_groups",
			markTime(uniformCols("id", "second_product_group_id", "name", "slug", "description",
				"sort_order", "is_visible", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("catalog_product_groups", "marketing_product_groups",
			markTime(uniformCols("id", "name", "sort_order", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("catalog_product_group_items", "marketing_product_group_items",
			markTime(uniformCols("id", "marketing_product_group_id", "product_id",
				"created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("catalog_product_releases", "product_releases",
			markTime(uniformCols("id", "product_id", "version", "manifest_json", "checksum",
				"status", "requested_by", "approved_by", "publish_at", "published_at",
				"superseded_by", "reason", "created_at", "updated_at"),
				"publish_at", "published_at", "created_at", "updated_at")),

		NewUniform("catalog_product_upstream_bindings", "product_upstream_bindings",
			markTime(uniformCols("id", "product_id", "supplier_plugin_binding_id", "plugin_id",
				"provider_key", "upstream_product_id", "upstream_product_snapshot_json",
				"option_schema_json", "provision_policy_json", "auto_setup", "status",
				"last_synced_at", "last_sync_error", "created_at", "updated_at"),
				"last_synced_at", "created_at", "updated_at")),

		NewUniform("catalog_service_upstream_bindings", "service_upstream_bindings",
			markTime(uniformCols("id", "service_id", "product_upstream_binding_id",
				"supplier_plugin_binding_id", "plugin_id", "provider_key",
				"upstream_service_id", "upstream_account_id", "runtime_snapshot_json",
				"connection_snapshot_json", "status_snapshot", "last_synced_at",
				"last_sync_error", "created_at", "updated_at"),
				"last_synced_at", "created_at", "updated_at")),

		NewUniform("catalog_service_tracking_records", "service_tracking_records",
			markTime(uniformCols("id", "service_id", "user_id", "tracked_at", "content",
				"images", "operator_id", "operator_name", "created_at", "updated_at"),
				"tracked_at", "created_at", "updated_at")),

		// ── content 补充 ──
		NewUniform("content_media_files", "media_files",
			markTime(uniformCols("id", "filename", "path", "url", "mime_type", "size",
				"width", "height", "group", "disk", "object_key", "uploaded_by",
				"created_at", "updated_at"),
				"created_at", "updated_at")),

		// ── notification ──
		NewUniform("notification_message_configurations", "message_configurations",
			markTime(uniformCols("id", "audience", "message_type", "configuration_encrypted",
				"revision", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("notification_message_deliveries", "message_deliveries",
			markTime(uniformCols("id", "recipient_id", "request_key", "channel",
				"channel_name", "payload_encrypted", "status", "attempts", "next_attempt_at",
				"queue_after", "lease_key", "lease_until", "error_code", "created_at",
				"updated_at"),
				"next_attempt_at", "queue_after", "lease_until", "created_at", "updated_at")),

		NewUniform("notification_message_delivery_attempt_logs", "message_delivery_attempt_logs",
			markTime(uniformCols("id", "delivery_id", "attempt_no", "status", "error_code",
				"duration_ms", "created_at", "finished_at"),
				"created_at", "finished_at")),

		NewUniform("notification_message_delivery_attempts", "message_delivery_attempts",
			markTime(uniformCols("id", "message_log_id", "attempt_no", "status", "error_code",
				"error_msg", "duration_ms", "created_at", "finished_at"),
				"created_at", "finished_at")),

		NewUniform("notification_message_logs", "message_logs",
			markTime(uniformCols("id", "plugin_id", "driver_key", "trace_id", "delivery_key",
				"channel", "recipient", "template_code", "subject", "content", "params_json",
				"provider", "request_id", "status", "error_msg", "sent_at", "origin_type",
				"origin_id", "created_at", "updated_at"),
				"sent_at", "created_at", "updated_at")),

		NewUniform("notification_message_recipients", "message_recipients",
			markTime(uniformCols("id", "message_id", "audience", "account_id", "target_key",
				"group_key", "group_name", "read_at", "created_at"),
				"read_at", "created_at")),

		NewUniform("notification_message_scene_templates", "message_scene_templates",
			markTime(uniformCols("id", "audience", "scene_code", "channel", "template_code",
				"sort_order", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("notification_messages", "messages",
			markTime(uniformCols("id", "event_key", "scene", "purpose", "business_type",
				"business_id", "created_at"),
				"created_at")),

		NewUniform("notification_notice_reads", "notice_reads",
			markTime(uniformCols("id", "user_id", "article_id", "read_at", "created_at"),
				"read_at", "created_at")),

		NewUniform("notification_notification_templates", "notification_templates",
			markTime(uniformCols("id", "channel", "code", "name", "description", "audience",
				"scene_code", "subject", "content", "variables_json",
				"provider_variables_json", "provider_template_id", "is_enabled",
				"is_custom", "sort_order", "created_at", "updated_at"),
				"created_at", "updated_at")),

		// ── marketing ──
		NewUniform("marketing_release_events", "release_events",
			markTime(uniformCols("id", "release_id", "product_id", "event", "actor_id",
				"actor_name", "before_json", "after_json", "checksum", "reason", "trace_id",
				"occurred_at", "created_at"),
				"occurred_at", "created_at")),

		NewUniform("marketing_release_rollouts", "release_rollouts",
			markTime(uniformCols("id", "release_id", "scope_type", "scope_value",
				"percentage", "starts_at", "ends_at", "is_enabled", "created_at", "updated_at"),
				"starts_at", "ends_at", "created_at", "updated_at")),

		// ── upstream ──
		NewUniform("upstream_suppliers", "suppliers",
			markTime(uniformCols("id", "name", "code", "contact_name", "contact_phone",
				"contact_email", "website", "status", "sort_order", "notes",
				"created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("upstream_supplier_plugin_bindings", "supplier_plugin_bindings",
			markTime(uniformCols("id", "supplier_id", "plugin_id", "provider_key",
				"environment", "status", "priority", "base_url", "account_name", "config_json",
				"secret_json", "has_secret_json", "last_checked_at", "last_check_status",
				"last_check_error", "created_by", "updated_by", "created_at", "updated_at"),
				"last_checked_at", "created_at", "updated_at")),

		// ── plugin ──
		NewUniform("plugin_integration_plugins", "integration_plugins",
			markTime(uniformCols("id", "domain", "slug", "plugin_key", "name", "version",
				"manifest_hash", "provider_class", "entry_class", "capabilities_json",
				"config_schema_json", "status", "installed_at", "enabled_at", "disabled_at",
				"installed_by", "enabled_by", "source_hash", "created_at", "updated_at"),
				"installed_at", "enabled_at", "disabled_at", "created_at", "updated_at")),

		NewUniform("plugin_integration_plugin_bindings", "integration_plugin_bindings",
			markTime(uniformCols("id", "domain", "plugin_id", "binding_type", "bindable_type",
				"bindable_id", "binding_key", "provider_key", "priority", "status",
				"config_json", "secret_json", "has_secret_json", "runtime_policy_json",
				"created_by", "updated_by", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("plugin_integration_plugin_configs", "integration_plugin_configs",
			markTime(uniformCols("id", "plugin_id", "config_json", "secret_json",
				"has_secret_json", "updated_by", "created_at", "updated_at"),
				"created_at", "updated_at")),

		NewUniform("plugin_integration_plugin_runtime_logs", "integration_plugin_runtime_logs",
			markTime(uniformCols("id", "trace_id", "domain", "plugin_id", "plugin_key", "slug",
				"action", "binding_id", "bindable_type", "bindable_id", "actor_type",
				"actor_id", "status", "duration_ms", "error_code", "error_message",
				"request_meta_json", "response_meta_json", "created_at"),
				"created_at")),

		// ── provisioning ──
		NewUniform("provisioning_service_provision_attempts", "service_provision_attempts",
			markTime(uniformCols("id", "service_id", "service_upstream_binding_id", "plugin_id",
				"provider_key", "action", "attempt_status", "trace_id", "request_meta_json",
				"response_meta_json", "error_code", "error_message", "attempted_at",
				"created_at", "updated_at"),
				"attempted_at", "created_at", "updated_at")),

		NewUniform("provisioning_service_runtime_snapshots", "service_runtime_snapshots",
			markTime(uniformCols("id", "service_id", "service_upstream_binding_id", "plugin_id",
				"provider_key", "status_key", "status_text", "resource_json", "metrics_json",
				"snapshot_json", "synced_at", "created_at", "updated_at"),
				"synced_at", "created_at", "updated_at")),

		// ── platform ──
		NewUniform("platform_schedule_task_runs", "schedule_task_runs",
			markTime(uniformCols("id", "parent_run_id", "schedule_tick_id", "task_key",
				"task_name", "rule_description", "source", "queue", "status", "attempt",
				"duration_ms", "summary", "error_msg", "queued_at", "started_at",
				"finished_at", "manual_retry_at", "manual_retry_by", "created_at", "updated_at"),
				"queued_at", "started_at", "finished_at", "manual_retry_at",
				"created_at", "updated_at")),

		// ── serviceconsole ──
		NewUniform("serviceconsole_customer_menu_profiles", "customer_menu_profiles",
			markTime(uniformCols("id", "customer_type", "menu_keys_json",
				"action_whitelist_json", "version", "created_at", "updated_at"),
				"created_at", "updated_at")),

		// ── system ──
		NewUniform("system_installation", "system_installation",
			markTime(uniformCols("id", "app_version", "adopted_at", "upgraded_at",
				"created_at", "updated_at"),
				"adopted_at", "upgraded_at", "created_at", "updated_at")),

		NewUniform("system_upgrade_runs", "system_upgrade_runs",
			markTime(uniformCols("id", "from_version", "to_version", "status", "pending_count",
				"executed_count", "executed_migrations", "backup_path", "error_message",
				"operator", "client_ip", "started_at", "finished_at", "created_at", "updated_at"),
				"started_at", "finished_at", "created_at", "updated_at")),
	}
}
