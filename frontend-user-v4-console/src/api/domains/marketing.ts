import type { QueryParams } from '@/api/http';
import { getEnvelope, postEnvelope } from '@/api/http';
import type {
  PagedList,
  ReferralAccountLogRecord,
  ReferralOverviewPayload,
  ReferralRewardRecord,
  ReferralWithdrawalApplyResult,
  ReferralWithdrawalRecord,
} from '@/types/client';

export default {
  referralOverview: () => getEnvelope<ReferralOverviewPayload>('/client/referral/overview'),
  referralRewards: (params?: QueryParams) =>
    getEnvelope<PagedList<ReferralRewardRecord>>('/client/referral/rewards', { params }),
  referralAccountLogs: (params?: QueryParams) =>
    getEnvelope<PagedList<ReferralAccountLogRecord>>('/client/referral/ledger_entries', { params }),
  referralWithdrawals: (params?: QueryParams) =>
    getEnvelope<PagedList<ReferralWithdrawalRecord>>('/client/referral/withdrawals', { params }),
  // Go 契约无「直接推荐人列表」端点：返回空信封，避免静默打旧后端。
  referralDirectReferrals: (_params?: QueryParams) =>
    Promise.resolve({ code: 0, message: 'ok', data: { list: [], total: 0 } }),
  applyWithdrawal: (data: Record<string, unknown>) =>
    postEnvelope<ReferralWithdrawalApplyResult>('/client/referral/withdrawals', data),
};
