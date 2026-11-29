import type { PagedListParams } from '@/api/types';
import { request, unwrapData } from '@/utils/request';

/** 短信运营面（管理端）。租户自助发送走 /client/sms，不在这里。 */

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
    request.get<{ list: SmsAccountRecord[]; total: number }>({ url: '/admin/sms/accounts', params }),
  // 已切 Go：返回 {account, anti_abuse, smart_check, packages, recent_charges} 五键。
  // 需解信封——旧 /v2 直接返回扁平对象，不解包会让五个键全是 undefined。
  account: async (userId: number | string) =>
    unwrapData<Record<string, unknown>>(await request.get({ url: `/admin/sms/accounts/${userId}` })),
  updateAccount: (userId: number | string, data: Record<string, unknown>) =>
    request.patch({ url: `/admin/sms/accounts/${userId}`, data }),
  grantPackage: (userId: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/admin/sms/accounts/${userId}/package_grants`, data }),

  // 签名审核
  signatures: (params?: SmsSignatureListParams) =>
    request.get<{ list: SmsSignatureRecord[]; total: number }>({ url: '/admin/sms/signatures', params }),
  signatureSummary: () =>
    request.get<{ pending: number; approved: number; rejected: number; offline: number }>({
      url: '/admin/sms/signatures/summary',
    }),
  // 已切 Go：管理端跨租户详情（会员端那条会因归属不符 404）。
  signature: (id: number | string) => request.get({ url: `/admin/sms/signatures/${id}` }),
  // 审核通过：Go 的请求体是 {note, reason, provider_sign_id}，
  // 而页面传的是 {provider_sign_id, remark}——`remark` 会触发 422（Go 拒绝未知字段），
  // 这里做一次字段改名。`provider_sign_id` 同名直通（该 ID 落库后签名才能真正发送）。
  approveSignature: (id: number | string, data: Record<string, unknown>) =>
    request.post({
      url: `/admin/sms/signatures/${id}/approve`,
      data: {
        provider_sign_id: data.provider_sign_id ?? '',
        note: data.note ?? data.remark ?? '',
      },
    }),
  // 驳回：Go 的请求体是 {reason}，与页面同名。注意 Go 侧 reason 至少 5 字符。
  rejectSignature: (id: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/admin/sms/signatures/${id}/reject`, data }),
  offlineSignature: (id: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/admin/sms/signatures/${id}/offline`, data }),
  // 上游审核状态同步：单条刷新 / 批量同步待审
  // Go 契约无单条签名同步端点：显式拒绝（仅保留批量同步）。
  syncSignature: (_id: number | string) =>
    Promise.reject<SmsSignatureRecord>(new Error('Go 未提供单条短信签名同步端点')),
  syncAllSignatures: () =>
    request.post<{ configured: boolean; checked: number; updated: number }>({
      url: '/admin/sms/signatures/upstream_syncs',
    }),

  // 模板管理（scope=tenant 租户模板；scope=platform 平台免审核模板）
  templates: (params?: Record<string, unknown>) =>
    request.get<{ list: SmsTemplateRecord[]; total: number }>({ url: '/admin/sms/templates', params }),
  templateSummary: () =>
    request.get<{ pending: number; approved: number; rejected: number; offline: number }>({
      url: '/admin/sms/templates/summary',
    }),
  // 已切 Go：跨租户详情，形状与列表项一致。
  template: (id: number | string) => request.get({ url: `/admin/sms/templates/${id}` }),
  approveTemplate: (id: number | string, data?: Record<string, unknown>) =>
    request.post({ url: `/admin/sms/templates/${id}/approve`, data }),
  rejectTemplate: (id: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/admin/sms/templates/${id}/reject`, data }),
  offlineTemplate: (id: number | string, data: Record<string, unknown>) =>
    request.post({ url: `/admin/sms/templates/${id}/offline`, data }),
  // Go 契约无单条模板同步端点：显式拒绝（仅保留批量同步）。
  syncTemplate: (_id: number | string) => Promise.reject<SmsTemplateRecord>(new Error('Go 未提供单条短信模板同步端点')),
  syncAllTemplates: () =>
    request.post<{ configured: boolean; checked: number; updated: number }>({
      url: '/admin/sms/templates/upstream_syncs',
    }),
  createPlatformTemplate: (data: Record<string, unknown>) =>
    request.post({ url: '/admin/sms/templates/platform', data }),
  updatePlatformTemplate: (id: number | string, data: Record<string, unknown>) =>
    request.put({ url: `/admin/sms/templates/platform/${id}`, data }),
  deletePlatformTemplate: (id: number | string) => request.delete({ url: `/admin/sms/templates/platform/${id}` }),

  // 设置：允许租户提交模板
  templateSubmit: () =>
    request.get<{ enabled: boolean; description: string }>({ url: '/admin/sms/settings/template_submit' }),
  updateTemplateSubmit: (data: { enabled: boolean }) =>
    request.put<{ enabled: boolean; description: string }>({ url: '/admin/sms/settings/template_submit', data }),

  // 全局监控
  monitorOverview: (params?: Record<string, unknown>) =>
    request.get<SmsMonitorOverview>({ url: '/admin/sms/monitor/overview', params }),
  monitorTrends: (params?: Record<string, unknown>) =>
    request.get<{ granularity: string; list: SmsMonitorTrendRow[] }>({ url: '/admin/sms/monitor/trends', params }),
  monitorMessages: (params?: Record<string, unknown>) =>
    request.get<{ list: SmsMonitorMessageRecord[]; total: number }>({ url: '/admin/sms/monitor/messages', params }),
  // Go 契约无单条监控消息详情端点：显式拒绝。
  monitorMessageDetail: (_messageId: string) =>
    Promise.reject<Record<string, unknown>>(new Error('Go 未提供短信监控消息详情端点')),
  monitorAnomalies: (params?: Record<string, unknown>) =>
    request.get<{ list: Array<Record<string, unknown>>; total: number }>({
      url: '/admin/sms/monitor/events',
      params,
    }),

  // 签名黑名单：contains 包含字段型 / exact 精准匹配型
  // Go 契约无签名黑名单端点：空页 / 显式拒绝。
  signatureBlacklists: (_params?: SmsSignatureBlacklistListParams) => Promise.resolve({ list: [], total: 0 }),
  // Go 契约无签名黑名单端点：空页 / 显式拒绝。
  createSignatureBlacklist: (_data: Record<string, unknown>) =>
    Promise.reject<SmsSignatureBlacklistRecord>(new Error('Go 未提供签名黑名单创建端点')),
  updateSignatureBlacklist: (_id: number | string, _data: Record<string, unknown>) =>
    Promise.reject<SmsSignatureBlacklistRecord>(new Error('Go 未提供签名黑名单更新端点')),
  deleteSignatureBlacklist: (_id: number | string) => Promise.reject<void>(new Error('Go 未提供签名黑名单删除端点')),

  // 全局设置：智能检查 / 定价 / 货架
  // Go 契约无智能检查设置端点：空对象 / 显式拒绝。
  smartCheck: () => Promise.resolve({} as SmsSmartCheckSettings),
  updateSmartCheck: (_data: Record<string, unknown>) =>
    Promise.reject<SmsSmartCheckSettings>(new Error('Go 未提供短信智能检查设置端点')),
  // Go 契约无智能检查事件端点：空列表。
  anomalyEvents: (_params?: Record<string, unknown>) => Promise.resolve({ list: [], total: 0 }),
  pricing: () => request.get<SmsPricingPayload>({ url: '/admin/sms/pricing' }),
  updatePricing: (data: Record<string, unknown>) => request.put<SmsPricingPayload>({ url: '/admin/sms/pricing', data }),
  // Go 契约无短信资源包 SKU 端点：空列表 / 显式拒绝。
  packageSkus: () => Promise.resolve({ list: [] as SmsPackageSkuRecord[] }),
  createPackageSku: (_data: Record<string, unknown>) =>
    Promise.reject<SmsPackageSkuRecord>(new Error('Go 未提供短信资源包创建端点')),
  updatePackageSku: (_id: number | string, _data: Record<string, unknown>) =>
    Promise.reject<SmsPackageSkuRecord>(new Error('Go 未提供短信资源包更新端点')),
  deletePackageSku: (_id: number | string) =>
    Promise.reject<{ mode: 'deleted' | 'offline'; id: number }>(new Error('Go 未提供短信资源包删除端点')),
};
