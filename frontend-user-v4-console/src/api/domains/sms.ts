import type { QueryParams } from '@/api/http';
import { getEnvelope, postEnvelope, putEnvelope, request } from '@/api/http';
import type { ApiEnvelope, PagedList } from '@/types/client';
import type {
  SmsAccessInfoPayload,
  SmsAnomalyEventRecord,
  SmsAntiAbuseSettings,
  SmsGuardEventRecord,
  SmsMessageDetailPayload,
  SmsMessageRecipientRecord,
  SmsMessageRecord,
  SmsOverviewPayload,
  SmsPackTransactionRecord,
  SmsResourcePackRecord,
  SmsResourcePackSummary,
  SmsSendOptionsPayload,
  SmsSignatureRecord,
  SmsSmartCheckSettings,
  SmsTemplateRecord,
  SmsTestSendResult,
} from '@/types/sms';

/**
 * 短信售卖（客户端）接口。
 *
 * 购买只创建账单，不在这里扣款：拿到 invoice_id 后跳既有账单支付页，
 * 支付成功由服务端按 kind=sms_package 发放资源包。
 */
export default {
  // 概览 / 发送记录
  overview: (params?: QueryParams) => getEnvelope<SmsOverviewPayload>('/v2/client/sms/overview', { params }),
  messages: (params?: QueryParams) => getEnvelope<PagedList<SmsMessageRecord>>('/v2/client/sms/messages', { params }),
  messageAggregates: (params?: QueryParams) =>
    getEnvelope<{ list: Array<Record<string, unknown>> }>('/v2/client/sms/messages/aggregates', { params }),
  messageDetail: (messageId: string) =>
    getEnvelope<SmsMessageDetailPayload>(`/v2/client/sms/messages/${encodeURIComponent(messageId)}`),
  messageRecipients: (messageId: string, params?: QueryParams) =>
    getEnvelope<PagedList<SmsMessageRecipientRecord>>(
      `/v2/client/sms/messages/${encodeURIComponent(messageId)}/recipients`,
      { params },
    ),

  // 在线发送测试
  sendOptions: () => getEnvelope<SmsSendOptionsPayload>('/v2/client/sms/send-options'),
  sendTest: (data: Record<string, unknown>) => postEnvelope<SmsTestSendResult>('/v2/client/sms/test-sends', data),

  // 签名
  signatures: (params?: QueryParams) =>
    getEnvelope<PagedList<SmsSignatureRecord>>('/v2/client/sms/signatures', { params }),
  signature: (id: number | string) => getEnvelope<SmsSignatureRecord>(`/v2/client/sms/signatures/${id}`),
  createSignature: (data: Record<string, unknown>) =>
    postEnvelope<SmsSignatureRecord>('/v2/client/sms/signatures', data),
  // 后端路由是 PATCH（v2-client.php:122），不是 PUT
  updateSignature: (id: number | string, data: Record<string, unknown>) =>
    request.patch<ApiEnvelope<SmsSignatureRecord>, ApiEnvelope<SmsSignatureRecord>>(
      `/v2/client/sms/signatures/${id}`,
      data,
    ),
  deleteSignature: (id: number | string) => request.delete(`/v2/client/sms/signatures/${id}`),
  submitSignature: (id: number | string) =>
    postEnvelope<SmsSignatureRecord>(`/v2/client/sms/signatures/${id}/submissions`, {}),
  // 手动刷新上游审核结果（后端会打一次 MC 云签名列表）
  syncSignature: (id: number | string) =>
    postEnvelope<SmsSignatureRecord>(`/v2/client/sms/signatures/${id}/upstream-syncs`, {}),
  offlineSignature: (id: number | string) =>
    postEnvelope<SmsSignatureRecord>(`/v2/client/sms/signatures/${id}/offlinings`, {}),

  // 模板：与签名同构（提交开关由后端下发 submit_enabled 控制入口）
  templates: (params?: QueryParams) =>
    getEnvelope<PagedList<SmsTemplateRecord> & { submit_enabled?: boolean }>('/v2/client/sms/templates', { params }),
  platformTemplates: () =>
    getEnvelope<{ list: SmsTemplateRecord[]; total: number }>('/v2/client/sms/templates/platform'),
  template: (id: number | string) => getEnvelope<SmsTemplateRecord>(`/v2/client/sms/templates/${id}`),
  createTemplate: (data: Record<string, unknown>) =>
    postEnvelope<SmsTemplateRecord>('/v2/client/sms/templates', data),
  updateTemplate: (id: number | string, data: Record<string, unknown>) =>
    request.patch<ApiEnvelope<SmsTemplateRecord>, ApiEnvelope<SmsTemplateRecord>>(
      `/v2/client/sms/templates/${id}`,
      data,
    ),
  deleteTemplate: (id: number | string) => request.delete(`/v2/client/sms/templates/${id}`),
  submitTemplate: (id: number | string) =>
    postEnvelope<SmsTemplateRecord>(`/v2/client/sms/templates/${id}/submissions`, {}),
  syncTemplate: (id: number | string) =>
    postEnvelope<SmsTemplateRecord>(`/v2/client/sms/templates/${id}/upstream-syncs`, {}),

  // 资源包：我的 / 流水。
  // 货架与建单不在这里：购买已经统一收到官网（/products/sms）完成，
  // 控制台只做余量与明细，避免两个页面各摆一套选购。
  packages: (params?: QueryParams) =>
    getEnvelope<PagedList<SmsResourcePackRecord> & { summary?: SmsResourcePackSummary }>('/v2/client/sms/packages', {
      params,
    }),
  packageTransactions: (id: number | string, params?: QueryParams) =>
    getEnvelope<PagedList<SmsPackTransactionRecord>>(`/v2/client/sms/packages/${id}/transactions`, { params }),

  // 设置
  antiAbuse: () => getEnvelope<SmsAntiAbuseSettings>('/v2/client/sms/settings/anti-abuse'),
  updateAntiAbuse: (data: Record<string, unknown>) =>
    putEnvelope<SmsAntiAbuseSettings>('/v2/client/sms/settings/anti-abuse', data),
  smartCheck: () => getEnvelope<SmsSmartCheckSettings>('/v2/client/sms/settings/smart-check'),
  updateSmartCheck: (data: Record<string, unknown>) =>
    putEnvelope<SmsSmartCheckSettings>('/v2/client/sms/settings/smart-check', data),
  guardEvents: (params?: QueryParams) =>
    getEnvelope<PagedList<SmsGuardEventRecord>>('/v2/client/sms/anti-abuse/events', { params }),
  anomalyEvents: (params?: QueryParams) =>
    getEnvelope<PagedList<SmsAnomalyEventRecord>>('/v2/client/sms/smart-check/events', { params }),

  // 接入信息
  accessInfo: () => getEnvelope<SmsAccessInfoPayload>('/v2/client/sms/access-info'),
};
