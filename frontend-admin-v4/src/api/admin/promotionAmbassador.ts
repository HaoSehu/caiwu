import { request } from '@/utils/request';

import type { PromotionAmbassadorPayload, PromotionAmbassadorRecord } from './types';

interface PromotionAmbassadorListResponse {
  list?: PromotionAmbassadorRecord[];
}

export const promotionAmbassadorsApi = {
  list: async () => {
    const response = await request.get<PromotionAmbassadorListResponse>({ url: '/admin/promotion_ambassadors' });
    return response.list || [];
  },
  create: (data: PromotionAmbassadorPayload) =>
    request.post<PromotionAmbassadorRecord>({ url: '/admin/promotion_ambassadors', data }),
  // Go 契约无推广大使更新/删除端点：显式拒绝。
  update: (_id: number | string, _data: PromotionAmbassadorPayload) =>
    Promise.reject<PromotionAmbassadorRecord>(new Error('Go 未提供推广大使更新端点')),
  delete: (_id: number | string) => Promise.reject<void>(new Error('Go 未提供推广大使删除端点')),
};
