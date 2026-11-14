/**
 * 短信售卖（客户端）领域类型。
 *
 * 字段命名与后端 Resource 一一对应，不在前端做二次改名：短信模块的
 * 「计费条数 / 扣包条数 / 余额成本」三个口径容易混淆，保持原名可以减少误读。
 *
 * 货架（SmsPackageCatalogRecord）不在这里：控制台已不再选购资源包，
 * 货架与建单只在官网（/products/sms）出现，控制台只消费「我的资源包」与流水。
 */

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
  /** 短信通道：personal 个人 / enterprise 企业；空串=未填写（历史数据） */
  channel_type: string;
  channel_type_label: string;
  /** 签名类型：app / website / other；空串=未填写 */
  sign_type: string;
  sign_type_label: string;
  is_default: boolean;
  reject_reason: string;
  remark: string;
  usage_count: number;
  sendable: boolean;
  /** 上游/运营商是否已回填报备信息（有签名 ID 或签名文案即视为已报备） */
  provider_synced: boolean;
  /** 上游（MC 云）审核状态：空串=未提交，pending/approved/rejected/deleted/failed */
  provider_status: string;
  provider_status_label: string;
  /** 该上游是否需要运营商审核；MC 云（售卖）代报备为 false */
  provider_review_required: boolean;
  /** 实际展示的运营商审核文案（无需运营商审核 / 运营商审核中 / 运营商审核通过 / 运营商驳回…） */
  provider_review_label: string;
  provider_status_text: string;
  /** 上游驳回/失败原因原文 */
  provider_reason: string;
  provider_submitted_at: string | null;
  provider_synced_at: string | null;
  submitted_at: string | null;
  reviewed_at: string | null;
  created_at: string | null;
}

/** 租户/平台短信模板（发送时按 id 引用） */
export interface SmsTemplateRecord {
  id: number;
  name: string;
  /** verify 验证码 / notify 通知 / marketing 营销 */
  scene: string;
  scene_label: string;
  status: string;
  status_label: string;
  content: string;
  variables: string[];
  remark: string;
  reject_reason: string;
  /** true = 平台预置免审核模板（只读可用） */
  is_platform: boolean;
  provider_status: string;
  provider_status_label: string;
  provider_review_required: boolean;
  provider_review_label: string;
  provider_status_text: string;
  provider_reason: string;
  provider_synced_at: string | null;
  usage_count: number;
  sendable: boolean;
  submitted_at: string | null;
  reviewed_at: string | null;
  created_at: string | null;
}

/** 发送表单可选模板（只含可用项） */
export interface SmsSendOptionTemplate {
  id: number;
  name: string;
  scene: string;
  scene_label: string;
  content: string;
  variables: string[];
  is_platform: boolean;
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
  templates?: SmsSendOptionTemplate[];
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
