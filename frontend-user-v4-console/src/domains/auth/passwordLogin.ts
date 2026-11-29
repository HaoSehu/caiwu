import type { ClientMePayload, ClientUserInfo } from '@/types/client';

/** Reads the top-level access_token of the login response; anything missing/blank/non-string is a protocol violation. */
export function readAccessToken(payload: unknown): string {
  const token = payload && typeof payload === 'object' ? (payload as Record<string, unknown>).access_token : undefined;
  if (typeof token !== 'string' || !token.trim()) {
    throw new Error('login response missing access_token');
  }
  return token.trim();
}

/** Maps `/auth/me` wire payload onto ClientUserInfo. Requires string id and account; id is never coerced to a number. */
export function readClientProfile(p: ClientMePayload): ClientUserInfo {
  const id = typeof p.id === 'string' ? p.id.trim() : '';
  const account = typeof p.account === 'string' ? p.account.trim() : '';
  if (!id || !account) {
    throw new Error('client profile missing id or account');
  }
  const displayName = typeof p.display_name === 'string' ? p.display_name : '';

  const profile = {
    id,
    account,
    name: displayName || account,
    nickname: displayName,
    display_name: displayName,
    phone: p.phone_masked ?? undefined,
    email: p.email ?? undefined,
    is_verified: p.verified ? 1 : 0,
    roles: ['client'],
    status: p.status,
    created_at: p.created_at,
    member_level_id: p.member_level_id,
    verification_status: p.verification_status,
    customer_type: p.customer_type,
  };
  // account_policy 随 /auth/me 下发，必须透传给 store hydrate；
  // 否则账户策略弹窗永远拿不到策略，未绑手机/未实名的强制引导会静默失效。
  const accountPolicy = (p as unknown as Record<string, unknown>).account_policy;
  if (accountPolicy !== undefined) {
    (profile as unknown as Record<string, unknown>).account_policy = accountPolicy;
  }
  return profile as ClientUserInfo;
}

/** Only HTTP 401 counts as an unauthorized failure. */
export function isUnauthorized(error: unknown): boolean {
  const response = (error as { response?: { status?: unknown } } | null)?.response;
  return response?.status === 401;
}
