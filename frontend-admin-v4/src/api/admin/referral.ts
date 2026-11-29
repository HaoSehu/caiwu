import { request } from '@/utils/request';

import type {
  ReferralListParams,
  ReferralOverview,
  ReferralWithdrawalPayload,
  ReferralWithdrawalRecord,
} from './types';

export const referralApi = {
  overview: () => request.get<ReferralOverview>({ url: '/admin/referral/overview' }),
  // Go 契约无奖励列表端点：空页。
  rewards: (_params: ReferralListParams) => Promise.resolve({ list: [], total: 0, page: 1, page_size: 20 }),
  withdrawals: (params: ReferralListParams) =>
    request.get<{ list?: ReferralWithdrawalRecord[]; total?: number; page?: number; page_size?: number }>({
      url: '/admin/referral_withdrawals',
      params,
    }),
  approveWithdrawal: (id: number | string, data: ReferralWithdrawalPayload) =>
    request.post({ url: `/admin/referral_withdrawals/${id}/approve`, data }),
  rejectWithdrawal: (id: number | string, data: ReferralWithdrawalPayload) =>
    request.post({ url: `/admin/referral_withdrawals/${id}/reject`, data }),
  // 审核通过后回填打款流水号，状态推进为已打款（后端仅允许支付宝方式、仅 APPROVED 状态）
  confirmWithdrawalPayment: (id: number | string, data: { payment_no: string; remark?: string }) =>
    request.post({ url: `/admin/referral_withdrawals/${id}/payment_confirmations`, data }),
  // 审核通过后线下打款失败：资金从已提取退回可提现，状态置为打款失败
  failWithdrawalPayment: (id: number | string, data: { reason: string }) =>
    request.post({ url: `/admin/referral_withdrawals/${id}/payment_failures`, data }),
};
