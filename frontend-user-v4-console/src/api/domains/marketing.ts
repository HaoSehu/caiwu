import type { QueryParams } from '@/api/http';
import { getEnvelope, postEnvelope } from '@/api/http';
import type {
  PagedList,
  ReferralAccountLogRecord,
  ReferralOverviewPayload,
  ReferralRewardRecord,
  ReferralUserBrief,
  ReferralWithdrawalApplyResult,
  ReferralWithdrawalRecord,
} from '@/types/client';

export default {
  referralOverview: () => getEnvelope<ReferralOverviewPayload>('/v2/client/referral/overview'),
  referralRewards: (params?: QueryParams) =>
    getEnvelope<PagedList<ReferralRewardRecord>>('/v2/client/referral/rewards', { params }),
  referralAccountLogs: (params?: QueryParams) =>
    getEnvelope<PagedList<ReferralAccountLogRecord>>('/v2/client/referral/account-logs', { params }),
  referralWithdrawals: (params?: QueryParams) =>
    getEnvelope<PagedList<ReferralWithdrawalRecord>>('/v2/client/referral/withdrawals', { params }),
  referralDirectReferrals: (params?: QueryParams) =>
    getEnvelope<PagedList<ReferralUserBrief>>('/v2/client/referral/direct-referrals', { params }),
  applyWithdrawal: (data: Record<string, unknown>) =>
    postEnvelope<ReferralWithdrawalApplyResult>('/v2/client/referral/withdrawals', data),
};
