import type { PagedListParams } from '@/api/types';
import { request } from '@/utils/request';

/** 短信运营面（管理端）。租户自助发送走 /v2/client/sms，不在这里。 */

export interface SmsAccountRecord {
  user_id: number;
  nickname: string;
  email: string;
  status: string;
  payg_enabled: boolean;
  billing_status: string;
  available_remaining: number;
  expired_remaining: number;
  active_pack_count: number;
  month_count: number;
  month_amount_cents: number;
  blocked_24h: number;
  smart_check_enabled: boolean;
  anti_abuse_enabled: boolean;
  last_sent_at: string | null;
  created_at: string | null;
}

export interface SmsAccountListParams extends PagedListParams {
  keyword?: string;
  payg_enabled?: boolean | string;
  has_package?: boolean | string;
}

export interface SmsSignatureRecord {
  id: number;
  user_id: number;
  user: { id: number; nickname: string; email: string } | null;
  name: string;
  normalized_name: string;
  status: string;
  /** 短信通道：personal 个人 / enterprise 企业；空串=未填写（历史数据） */
  channel_type: string;
  channel_type_label: string;
  /** 签名类型：app / website / other；空串=未填写 */
  sign_type: string;
  sign_type_label: string;
  remark: string;
  reject_reason: string;
  provider_sign_id: string;
  provider_sign_name: string;
  /** 承接提审的上游插件 key（如 mcloud）；空=未提交上游 */
  provider_key: string;
  /** 上游审核状态：空串/pending/approved/rejected/deleted/failed */
  provider_status: string;
  provider_status_label: string;
  /** 该上游是否需要运营商审核；MC 云（售卖）代报备为 false */
  provider_review_required: boolean;
  /** 列表实际展示的运营商审核文案（无需运营商审核 / 运营商审核中 / 运营商审核通过 / 运营商驳回…） */
  provider_review_label: string;
  provider_status_text: string;
  /** 上游驳回/失败原因原文 */
  provider_reason: string;
  provider_submitted_at: string | null;
  provider_synced_at: string | null;
  is_default: boolean;
  sendable: boolean;
  submitted_at: string | null;
  reviewed_at: string | null;
  created_at: string | null;
}

export interface SmsSignatureListParams extends PagedListParams {
  status?: string;
  user_id?: number | string;
  keyword?: string;
  start_date?: string;
  end_date?: string;
}

export interface SmsSignatureBlacklistRecord {
  id: number;
  keyword: string;
  /** 匹配方式：contains 包含字段型 / exact 精准匹配型 */
  match_type: string;
  match_type_label: string;
  reason: string;
  status: boolean;
  created_by: number | null;
  created_at: string | null;
  updated_at: string | null;
}

export interface SmsSignatureBlacklistListParams extends PagedListParams {
  keyword?: string;
  match_type?: string;
  status?: boolean | string;
}

export interface SmsChannelRecord {
  id: number;
  code: string;
  name: string;
  provider_key: string;
  provider_channel_id: number;
  status: boolean;
  priority: number;
  weight: number;
  price_cents_per_segment: number;
  daily_cap: number;
  last_health_at: string | null;
  created_at: string | null;
}

export interface SmsMonitorOverview {
  totals: {
    sent: number;
    success: number;
    failed: number;
    blocked: number;
    consumed: number;
    billable: number;
  };
  rates: { success_rate: number; failure_rate: number; block_rate: number };
  active_tenants: number;
  anomaly_events: number;
  guard_events: number;
}

export interface SmsMonitorTrendRow {
  bucket: string;
  sent: number;
  success: number;
  failed: number;
  blocked: number;
  success_rate: number;
  block_rate: number;
}

export interface SmsMonitorMessageRecord {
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

export interface SmsPricingTier {
  id?: number;
  min_count: number;
  unit_price_cents: number;
  status?: boolean;
}

export interface SmsPricingPayload {
  default_unit_price_cents: number;
  currency: string;
  tiers: SmsPricingTier[];
  effective_from: string | null;
}

export interface SmsSmartCheckRule {
  code: string;
  label: string;
  threshold: number;
  multiplier: number;
}

export interface SmsSmartCheckSettings {
  observation_days: number;
  cooldown_hours: number;
  rules: SmsSmartCheckRule[];
  email_template_code: string;
  description: string;
}

export interface SmsPackageSkuRecord {
  id: number;
  code: string;
  name: string;
  count: number;
  valid_days: number;
  price: string;
  price_cents: number;
  description: string;
  /** 上架且有正价才可购买 */
  purchasable: boolean;
  /** 单条成本（分） */
  unit_price_cents: number;
  status: boolean;
  /** 排序值，越小越前 */
  sort_order: number;
}

export interface SmsTemplateRecord {
  id: number;
  user_id: number;
  user: { id: number; nickname: string; email: string } | null;
  is_platform: boolean;
  name: string;
  scene: string;
  scene_label: string;
  status: string;
  status_label: string;
  content: string;
  variables: string[];
  remark: string;
  reject_reason: string;
  provider_key: string;
  provider_template_id: string;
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

export const smsApi = {
  // 租户账户
  accounts: (params?: SmsAccountListParams) =>
    request.get<{ list: SmsAccountRecord[]; total: number }>({ url: '/v2/admin/sms/accounts', params }),
  account: (userId: number | string) => request.get({ url: `/v2/admin/sms/accounts/${userId}` }),
  updateAccount: (userId: number | string, data: Record<string, unknown>) =>
    request.patch({ url: `/v2/admin/sms/accounts/${userId}`, data }),
  grantPackage: (userId: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/v2/admin/sms/accounts/${userId}/package-grants`, data }),

  // 签名审核
  signatures: (params?: SmsSignatureListParams) =>
    request.get<{ list: SmsSignatureRecord[]; total: number }>({ url: '/v2/admin/sms/signatures', params }),
  signatureSummary: () =>
    request.get<{ pending: number; approved: number; rejected: number; offline: number }>({
      url: '/v2/admin/sms/signatures/summary',
    }),
  signature: (id: number | string) => request.get({ url: `/v2/admin/sms/signatures/${id}` }),
  approveSignature: (id: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/v2/admin/sms/signatures/${id}/approvals`, data }),
  rejectSignature: (id: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/v2/admin/sms/signatures/${id}/rejections`, data }),
  offlineSignature: (id: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/v2/admin/sms/signatures/${id}/offlinings`, data }),
  // 上游审核状态同步：单条刷新 / 批量同步待审
  syncSignature: (id: number | string) =>
    request.post<SmsSignatureRecord>({ url: `/v2/admin/sms/signatures/${id}/upstream-syncs` }),
  syncAllSignatures: () =>
    request.post<{ configured: boolean; checked: number; updated: number }>({
      url: '/v2/admin/sms/signatures/upstream-syncs',
    }),

  // 模板管理（scope=tenant 租户模板；scope=platform 平台免审核模板）
  templates: (params?: Record<string, unknown>) =>
    request.get<{ list: SmsTemplateRecord[]; total: number }>({ url: '/v2/admin/sms/templates', params }),
  templateSummary: () =>
    request.get<{ pending: number; approved: number; rejected: number; offline: number }>({
      url: '/v2/admin/sms/templates/summary',
    }),
  template: (id: number | string) => request.get({ url: `/v2/admin/sms/templates/${id}` }),
  approveTemplate: (id: number | string, data?: Record<string, unknown>) =>
    request.post({ url: `/v2/admin/sms/templates/${id}/approvals`, data }),
  rejectTemplate: (id: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/v2/admin/sms/templates/${id}/rejections`, data }),
  offlineTemplate: (id: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/v2/admin/sms/templates/${id}/offlinings`, data }),
  syncTemplate: (id: number | string) =>
    request.post<SmsTemplateRecord>({ url: `/v2/admin/sms/templates/${id}/upstream-syncs` }),
  syncAllTemplates: () =>
    request.post<{ configured: boolean; checked: number; updated: number }>({
      url: '/v2/admin/sms/templates/upstream-syncs',
    }),
  createPlatformTemplate: (data: Record<string, unknown>) =>
    request.post({ url: '/v2/admin/sms/templates/platform', data }),
  updatePlatformTemplate: (id: number | string, data: Record<string, unknown>) =>
    request.put({ url: `/v2/admin/sms/templates/platform/${id}`, data }),
  deletePlatformTemplate: (id: number | string) => request.delete({ url: `/v2/admin/sms/templates/platform/${id}` }),

  // 设置：允许租户提交模板
  templateSubmit: () =>
    request.get<{ enabled: boolean; description: string }>({ url: '/v2/admin/sms/settings/template-submit' }),
  updateTemplateSubmit: (data: { enabled: boolean }) =>
    request.put<{ enabled: boolean; description: string }>({ url: '/v2/admin/sms/settings/template-submit', data }),

  // 全局监控
  monitorOverview: (params?: Record<string, unknown>) =>
    request.get<SmsMonitorOverview>({ url: '/v2/admin/sms/monitor/overview', params }),
  monitorTrends: (params?: Record<string, unknown>) =>
    request.get<{ granularity: string; list: SmsMonitorTrendRow[] }>({ url: '/v2/admin/sms/monitor/trends', params }),
  monitorMessages: (params?: Record<string, unknown>) =>
    request.get<{ list: SmsMonitorMessageRecord[]; total: number }>({ url: '/v2/admin/sms/monitor/messages', params }),
  monitorMessageDetail: (messageId: string) =>
    request.get({ url: `/v2/admin/sms/monitor/messages/${encodeURIComponent(messageId)}` }),
  monitorAnomalies: (params?: Record<string, unknown>) =>
    request.get<{ list: Array<Record<string, unknown>>; total: number }>({
      url: '/v2/admin/sms/monitor/anomalies',
      params,
    }),

  // 通道
  channels: (params?: Record<string, unknown>) =>
    request.get<{ list: SmsChannelRecord[]; total: number }>({ url: '/v2/admin/sms/channels', params }),
  createChannel: (data: Record<string, unknown>) => request.post({ url: '/v2/admin/sms/channels', data }),
  updateChannel: (id: number | string, data: Record<string, unknown>) =>
    request.put({ url: `/v2/admin/sms/channels/${id}`, data }),
  disableChannel: (id: number | string, data?: Record<string, unknown>) =>
    request.post({ url: `/v2/admin/sms/channels/${id}/disablings`, data }),
  enableChannel: (id: number | string) => request.post({ url: `/v2/admin/sms/channels/${id}/enablings` }),
  // signature 必填：插件不保存默认签名，上游每条短信都要求签名
  testChannel: (id: number | string, data: { phone: string; signature: string }) =>
    request.post({ url: `/v2/admin/sms/channels/${id}/test-sends`, data }),

  // 签名黑名单：contains 包含字段型 / exact 精准匹配型
  signatureBlacklists: (params?: SmsSignatureBlacklistListParams) =>
    request.get<{ list: SmsSignatureBlacklistRecord[]; total: number }>({
      url: '/v2/admin/sms/signature-blacklists',
      params,
    }),
  createSignatureBlacklist: (data: Record<string, unknown>) =>
    request.post<SmsSignatureBlacklistRecord>({ url: '/v2/admin/sms/signature-blacklists', data }),
  updateSignatureBlacklist: (id: number | string, data: Record<string, unknown>) =>
    request.put<SmsSignatureBlacklistRecord>({ url: `/v2/admin/sms/signature-blacklists/${id}`, data }),
  deleteSignatureBlacklist: (id: number | string) =>
    request.delete({ url: `/v2/admin/sms/signature-blacklists/${id}` }),

  // 全局设置：智能检查 / 定价 / 货架
  smartCheck: () => request.get<SmsSmartCheckSettings>({ url: '/v2/admin/sms/settings/smart-check' }),
  updateSmartCheck: (data: Record<string, unknown>) =>
    request.put<SmsSmartCheckSettings>({ url: '/v2/admin/sms/settings/smart-check', data }),
  anomalyEvents: (params?: Record<string, unknown>) =>
    request.get<{ list: Array<Record<string, unknown>>; total: number }>({
      url: '/v2/admin/sms/settings/smart-check/events',
      params,
    }),
  pricing: () => request.get<SmsPricingPayload>({ url: '/v2/admin/sms/pricing' }),
  updatePricing: (data: Record<string, unknown>) =>
    request.put<SmsPricingPayload>({ url: '/v2/admin/sms/pricing', data }),
  packageSkus: () => request.get<{ list: SmsPackageSkuRecord[] }>({ url: '/v2/admin/sms/package-skus' }),
  // 短信独立售卖：价格由 price_cents 自持，不绑商品
  createPackageSku: (data: Record<string, unknown>) =>
    request.post<SmsPackageSkuRecord>({ url: '/v2/admin/sms/package-skus', data }),
  // 编辑不传 code（官网链接标识不可变），只改名称/条数/有效期/售价/排序/上下架
  updatePackageSku: (id: number | string, data: Record<string, unknown>) =>
    request.put<SmsPackageSkuRecord>({ url: `/v2/admin/sms/package-skus/${id}`, data }),
  // 删除时若已有售出资源包，后端会降级为下架，返回 mode=offline
  deletePackageSku: (id: number | string) =>
    request.delete<{ mode: 'deleted' | 'offline'; id: number }>({ url: `/v2/admin/sms/package-skus/${id}` }),
};
