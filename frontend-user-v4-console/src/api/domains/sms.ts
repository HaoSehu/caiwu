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
  overview: (params?: QueryParams) => getEnvelope<SmsOverviewPayload>('/client/sms/account', { params }),
  messages: (params?: QueryParams) => getEnvelope<PagedList<SmsMessageRecord>>('/client/sms/messages', { params }),
  messageAggregates: (params?: QueryParams) =>
    getEnvelope<{ list: Array<Record<string, unknown>> }>('/client/sms/messages/aggregates', { params }),
  messageDetail: (messageId: string) =>
    getEnvelope<SmsMessageDetailPayload>(`/client/sms/messages/${encodeURIComponent(messageId)}`),
  messageRecipients: (messageId: string, params?: QueryParams) =>
    getEnvelope<PagedList<SmsMessageRecipientRecord>>(
      `/client/sms/messages/${encodeURIComponent(messageId)}/recipients`,
      { params },
    ),

  // 在线发送测试
  // Go 契约无短信发送选项端点：显式拒绝，不静默打旧后端。
  sendOptions: () => Promise.reject<ApiEnvelope<SmsSendOptionsPayload>>(new Error('Go 未提供短信发送选项端点')),
  sendTest: (data: Record<string, unknown>) => postEnvelope<SmsTestSendResult>('/client/sms/test_sends', data),

  // 签名
  signatures: (params?: QueryParams) =>
    getEnvelope<PagedList<SmsSignatureRecord>>('/client/sms/signatures', { params }),
  signature: (id: number | string) => getEnvelope<SmsSignatureRecord>(`/client/sms/signatures/${id}`),
  createSignature: (data: Record<string, unknown>) => postEnvelope<SmsSignatureRecord>('/client/sms/signatures', data),
  // 后端路由是 PATCH（v2-client.php:122），不是 PUT
  updateSignature: (id: number | string, data: Record<string, unknown>) =>
    request.patch<ApiEnvelope<SmsSignatureRecord>, ApiEnvelope<SmsSignatureRecord>>(
      `/client/sms/signatures/${id}`,
      data,
    ),
  deleteSignature: (id: number | string) => request.delete(`/client/sms/signatures/${id}`),
  submitSignature: (id: number | string) => postEnvelope<SmsSignatureRecord>(`/client/sms/signatures/${id}/submit`, {}),
  // 手动刷新上游审核结果（后端会打一次 MC 云签名列表）
  syncSignature: (id: number | string) =>
    // 已切 Go：会员端刷新自己签名的上游审核状态。
    postEnvelope<SmsSignatureRecord>(`/client/sms/signatures/${id}/sync`, {}),
  offlineSignature: (id: number | string) =>
    postEnvelope<SmsSignatureRecord>(`/client/sms/signatures/${id}/offline`, {}),

  // 资源包：我的 / 流水。
  // 货架与建单不在这里：购买已经统一收到官网（/products/sms）完成，
  // 控制台只做余量与明细，避免两个页面各摆一套选购。
  packages: (params?: QueryParams) =>
    getEnvelope<PagedList<SmsResourcePackRecord> & { summary?: SmsResourcePackSummary }>('/client/sms/packages', {
      params,
    }),
  packageTransactions: (id: number | string, params?: QueryParams) =>
    getEnvelope<PagedList<SmsPackTransactionRecord>>(`/client/sms/packages/${id}/transactions`, { params }),

  // 设置
  antiAbuse: () => getEnvelope<SmsAntiAbuseSettings>('/client/sms/settings/anti_abuse'),
  updateAntiAbuse: (data: Record<string, unknown>) =>
    request.patch<ApiEnvelope<SmsAntiAbuseSettings>, ApiEnvelope<SmsAntiAbuseSettings>>(
      '/client/sms/settings/anti_abuse',
      data,
    ),
  smartCheck: () => getEnvelope<SmsSmartCheckSettings>('/client/sms/settings/smart_check'),
  updateSmartCheck: (data: Record<string, unknown>) =>
    putEnvelope<SmsSmartCheckSettings>('/client/sms/settings/smart_check', data),
  guardEvents: (params?: QueryParams) =>
    getEnvelope<PagedList<SmsGuardEventRecord>>('/client/sms/settings/anti_abuse/events', { params }),
  anomalyEvents: (params?: QueryParams) =>
    getEnvelope<PagedList<SmsAnomalyEventRecord>>('/client/sms/settings/smart_check/events', { params }),

  // 接入信息
  accessInfo: () => getEnvelope<SmsAccessInfoPayload>('/client/sms/access_info'),
};
