import { request } from '@/utils/request';

import type {
  MemberLevelGroupDiscountMatrix,
  MemberLevelGroupDiscountRule,
  MemberLevelPayload,
  MemberLevelRecord,
} from './types';

interface MemberLevelListResponse {
  list?: MemberLevelRecord[];
}

export const memberLevelsApi = {
  list: async () => {
    const response = await request.get<MemberLevelListResponse>({ url: '/admin/member_levels' });
    return response.list || [];
  },
  create: (data: MemberLevelPayload) => request.post<MemberLevelRecord>({ url: '/admin/member_levels', data }),
  // Go 契约无会员等级更新/删除/分组折扣端点：显式拒绝或空矩阵。
  update: (_id: number | string, _data: MemberLevelPayload) =>
    Promise.reject<MemberLevelRecord>(new Error('Go 未提供会员等级更新端点')),
  delete: (_id: number | string) => Promise.reject<void>(new Error('Go 未提供会员等级删除端点')),
  groupDiscounts: (_id: number | string) => Promise.resolve({} as MemberLevelGroupDiscountMatrix),
  syncGroupDiscounts: (
    _id: number | string,
    _rules: Array<MemberLevelGroupDiscountRule & { marketing_product_group_id: number | string }>,
  ) => Promise.reject<void>(new Error('Go 未提供会员等级分组折扣端点')),
};
