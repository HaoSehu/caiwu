import { request } from '@/utils/request';

import type { VerificationListParams, VerificationRecord } from './types';

export const verificationsApi = {
  list: (params: VerificationListParams) =>
    request.get<{ list?: VerificationRecord[]; total?: number; page?: number; page_size?: number }>({
      url: '/admin/identity/verifications',
      params,
    }),
  summary: () =>
    request.get<{
      stats?: Record<string, number>;
      config?: Record<string, unknown>;
    }>({ url: '/admin/identity/verifications/summary' }),
  // Go 契约无实名详情端点：显式拒绝，不静默打旧后端。
  detail: (_id: number | string) => Promise.reject<VerificationRecord>(new Error('Go 未提供实名详情端点')),
  // Go 契约无实名历史端点：显式拒绝。
  history: (_id: number | string) =>
    Promise.reject<{ user_name?: string; list?: VerificationRecord[] }>(new Error('Go 未提供实名历史端点')),
  // Go 契约无解绑端点：显式拒绝。
  unbind: (_id: number | string, _data: { reject_reason: string }) =>
    Promise.reject<void>(new Error('Go 未提供实名解绑端点')),
};
