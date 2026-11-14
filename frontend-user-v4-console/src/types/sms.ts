/**
 * 短信售卖（客户端）领域类型。
 *
 * 字段命名与后端 Resource 一一对应，不在前端做二次改名：短信模块的
 * 「计费条数 / 扣包条数 / 余额成本」三个口径容易混淆，保持原名可以减少误读。
 */

export interface SmsPackageCatalogRecord {
  id: number;
  code: string;
  name: string;
  count: number;
  valid_days: number;
  price: string;
  price_cents: number;
  description: string;
  /** 短信独立售卖：价格由货架项自持，不绑商品 */
  status: boolean;
  /** 上架且有正价才可购买；缺价时前端禁用下单入口 */
  purchasable: boolean;
  /** 单条成本（分） */
  unit_price_cents: number;
}

export interface SmsResourcePackRecord {
  id: number;
  package_no: string;
  name: string;
  source: string;
  total_count: number;
  used_count: number;
  remaining_count: number;
  status: string;
  usable: boolean;
  effective_at: string | null;
  expires_at: string | null;
  remark: string;
  created_at: string | null;
}

export interface SmsResourcePackSummary {
  available_remaining?: number;
  expiring_7d_remaining?: number;
  expiring_remaining?: number;
  expired_remaining?: number;
  active_pack_count?: number;
  [key: string]: unknown;
}

export interface SmsMeteredSummary {
  month_count?: number;
  month_amount_cents?: number;
  month_amount?: string;
  [key: string]: unknown;
}

export interface SmsPackTransactionRecord {
  id: number;
  type: string;
  type_label: string;
  delta_count: number;
  count_after: number;
  message_id: number | null;
  remark: string;
  created_at: string | null;
}

export interface SmsMessageRecord {
  message_id: string;
  status: string;
  status_label: string;
  source: string;
  signature_id: number | null;
  signature_name: string;
  template_code: string;
  total: number;
  success: number;
  failed: number;
  blocked: number;
  consumed: number;
  billable_count: number;
  package_consumed: number;
  unit_price_cents: number;
  balance_cost_cents: number;
  balance_cost: string;
  created_at: string | null;
  finished_at: string | null;
}

export interface SmsMessageRecipientRecord {
  seq: number;
  recipient: string;
  status: string;
  blocked_by: string;
  reason_code: string;
  reason_text: string;
  provider_code: string;
  billable_count: number;
  created_at: string | null;
}

export interface SmsMessageDetailPayload {
  message: SmsMessageRecord;
  request_snapshot: Record<string, unknown>;
  reasons: Array<Record<string, unknown>>;
}

export interface SmsSignatureRecord {
  id: number;
  name: string;
  normalized_name: string;
  status: string;
  status_label: string;
  is_default: boolean;
  reject_reason: string;
  remark: string;
  usage_count: number;
  sendable: boolean;
  submitted_at: string | null;
  reviewed_at: string | null;
  created_at: string | null;
}

export interface SmsOverviewSummary {
  sent: number;
  success: number;
  failed: number;
  blocked: number;
  consumed: number;
  billable: number;
  success_rate: number;
  block_rate: number;
}

export interface SmsOverviewPayload {
  summary: SmsOverviewSummary;
  trend: Array<{ date: string; sent: number; success: number; failed: number; blocked: number; consumed: number }>;
  recent: SmsMessageRecord[];
  packages: SmsResourcePackSummary;
  metered: SmsMeteredSummary;
  account: {
    status: string;
    payg_enabled: boolean;
    billing_status: string;
    unit_price_cents: number;
    balance_cents: number;
  };
}

export interface SmsSendOptionsPayload {
  signatures: Array<{ id: number; name: string; is_default: boolean; sendable: boolean }>;
  channels: Array<{ id: number; name: string; [key: string]: unknown }>;
  unit_price_cents: number;
  package_available: number;
  balance_cents: number;
  limits: Record<string, unknown> | null;
  max_phones: number;
}

export interface SmsTestSendResult {
  items: Array<{
    recipient: string;
    status: string;
    blocked_by: string;
    reason_code: string;
    reason_text: string;
    billable_count: number;
  }>;
  [key: string]: unknown;
}

export interface SmsAntiAbuseSettings {
  enabled: boolean;
  interval_seconds: number;
  phone_hour_limit: number;
  phone_day_limit: number;
  account_day_limit: number;
  description: string;
}

export interface SmsSmartCheckSettings {
  enabled: boolean;
  alert_email: string;
  observation: { until: string | null; in_observation: boolean };
  rules: Array<{ code: string; label: string; threshold: number; multiplier: number; source: string }>;
  description: string;
}

export interface SmsGuardEventRecord {
  id: number;
  scope: string;
  rule_code: string;
  rule_label: string;
  recipient: string;
  limit_value: number;
  current_value: number;
  message_id: number | null;
  hit_at: string;
}

export interface SmsAnomalyEventRecord {
  id: number;
  rule_code: string;
  rule_label: string;
  metric_value: number;
  threshold: number;
  baseline_value: number;
  status: string;
  status_label: string;
  window_start: string;
  window_end: string;
  email_sent_at: string | null;
  created_at: string | null;
}

export interface SmsAccessInfoPayload {
  keys: Array<{
    id: number;
    name: string;
    api_id: string;
    secret_hint: string;
    status: string;
    scopes: string[];
    sms_scope_granted: boolean;
    last_used_at: string | null;
  }>;
  api_id: string;
  secret_hint: string;
  sms_scope_granted: boolean;
  scope_catalog: Array<{ key: string; label: string }>;
  api_manage_path: string;
  docs_path: string;
}
