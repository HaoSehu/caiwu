import { request } from '@/utils/request';

import type { MarketingProductGroupPayload, MarketingProductGroupRecord } from './types';

export const marketingProductGroupApi = {
  list: async () => {
    const response = await request.get<MarketingProductGroupRecord[]>({ url: '/admin/marketing_groups' });
    return Array.isArray(response) ? response : [];
  },
  // Go 契约无营销分组详情/更新/删除/商品同步端点：显式拒绝。
  show: (_id: number | string) => Promise.reject<MarketingProductGroupRecord>(new Error('Go 未提供营销分组详情端点')),
  create: (data: MarketingProductGroupPayload) =>
    request.post<MarketingProductGroupRecord>({ url: '/admin/marketing_groups', data }),
  update: (_id: number | string, _data: MarketingProductGroupPayload) =>
    Promise.reject<MarketingProductGroupRecord>(new Error('Go 未提供营销分组更新端点')),
  delete: (_id: number | string) => Promise.reject<void>(new Error('Go 未提供营销分组删除端点')),
  syncProducts: (_id: number | string, _productIds: Array<number | string>) =>
    Promise.reject<void>(new Error('Go 未提供营销分组商品同步端点')),
};
