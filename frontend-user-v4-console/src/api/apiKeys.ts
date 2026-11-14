import type { AxiosRequestConfig } from 'axios';

import type {
  ApiCallLogFilters,
  ApiEnvelope,
  ApiKeyCallLogListPayload,
  ApiKeyCreatedPayload,
  ApiKeyListPayload,
  ApiKeyRecord,
  ApiKeySavePayload,
} from '@/types/client';
import request from '@/utils/request';

/**
 * 控制台 API 密钥接口（会话态，走 Bearer Token）。
 *
 * 与开放 API 的 HMAC 签名链路完全独立：这里只做「用户管理自己的密钥」。
 * 明文 secret 只在 create() 的响应里出现一次，其余接口一律只有 secret_hint。
 */

type QueryParams = Record<string, unknown> | undefined;
type RequestConfig = (AxiosRequestConfig & { silentError?: boolean }) | undefined;
type Payload = Record<string, unknown>;

function getEnvelope<T>(url: string, config?: RequestConfig) {
  return request.get<ApiEnvelope<T>, ApiEnvelope<T>>(url, config);
}

function postEnvelope<T>(url: string, data?: Payload, config?: RequestConfig) {
  return request.post<ApiEnvelope<T>, ApiEnvelope<T>>(url, data, config);
}

function patchEnvelope<T>(url: string, data?: Payload) {
  return request.patch<ApiEnvelope<T>, ApiEnvelope<T>>(url, data);
}

const apiKeyApi = {
  /** 密钥列表：单用户最多 2 个，后端不回分页信封，直接返回完整列表。 */
  list: () => getEnvelope<ApiKeyListPayload>('/v2/client/api-keys'),

  /** 创建：响应含一次性明文 secret，调用方必须立即展示并引导用户保存。 */
  create: (data: ApiKeySavePayload) => postEnvelope<ApiKeyCreatedPayload>('/v2/client/api-keys', data as Payload),

  /** 更新可编辑字段（名称、权限模板、IP 白名单、限流、过期时间）。后端路由是 PATCH。 */
  update: (id: number | string, data: ApiKeySavePayload) =>
    patchEnvelope<ApiKeyRecord>(`/v2/client/api-keys/${id}`, data as Payload),

  /** 禁用：动作名词风格与既有 /cancellations 一致，用 POST 而非 PUT。 */
  disable: (id: number | string) => postEnvelope<ApiKeyRecord>(`/v2/client/api-keys/${id}/disablings`),

  enable: (id: number | string) => postEnvelope<ApiKeyRecord>(`/v2/client/api-keys/${id}/enablings`),

  /** 物理删除，不可恢复。 */
  remove: (id: number | string) => request.delete<ApiEnvelope<null>, ApiEnvelope<null>>(`/v2/client/api-keys/${id}`),

  /** 单个密钥的调用记录（分页）。 */
  callLogs: (id: number | string, params?: ApiCallLogFilters) =>
    getEnvelope<ApiKeyCallLogListPayload>(`/v2/client/api-keys/${id}/call-logs`, { params: params as QueryParams }),
};

export default apiKeyApi;
