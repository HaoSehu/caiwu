import type { AxiosRequestConfig } from 'axios';

import { SILENT_ERROR_CONFIG } from '@/api/http';
import type {
  ApiEnvelope,
  ClientAlipayAccount,
  ClientAuthSessionPayload,
  ClientMePayload,
  ClientNotificationPreferences,
  ClientTokenPayload,
  ClientVerificationPayload,
} from '@/types/client';
import request from '@/utils/request';

type RequestConfig = AxiosRequestConfig & { silentError?: boolean; authBearer?: boolean };

// 已登录态下发验证码（校验已绑定号码 / 绑定新号码）：公开发码路由需显式携带凭证，
// 后端据此把验证码归属到当前账号；缺凭证会落到 guest 归属，提交时按用户 ID 校验必然失败。
export const AUTH_BOUND_CODE_CONFIG: RequestConfig = { authBearer: true };

function getEnvelope<T>(url: string, config?: RequestConfig) {
  return request.get<ApiEnvelope<T>, ApiEnvelope<T>>(url, config);
}

function postEnvelope<T>(url: string, data?: Record<string, unknown>, config?: RequestConfig) {
  return request.post<ApiEnvelope<T>, ApiEnvelope<T>>(url, data, config);
}

/**
 * 验证码发送载荷。
 *
 * `purpose` 必填：后端据此决定校验分支——登录/重置类（login、reset_password）做账号枚举保护，
 * 绑定类（verify_bound_phone/verify_bound_email/change_email）校验目标必须等于当前已绑定值。
 * 把 purpose 设为必填是为了让 TS 拦住遗漏（历史上 register/forgot-password 的邮箱分支曾漏传）。
 */
export interface SendAccountCodePayload {
  purpose: string;
  phone?: string;
  email?: string;
  captcha?: unknown;
}

function newIdempotencyKey() {
  return (
    globalThis.crypto?.randomUUID?.().replace(/-/g, '') ?? `${Date.now()}${Math.random()}`.padEnd(32, '0').slice(0, 32)
  );
}

/**
 * 把 Go 实名会话（`created/redirecting/pending/approved/rejected/expired/closed`）
 * 映射成页面消费的旧载荷：1=成功，4=处理中，2=失败/可重启。
 */
function mapVerificationSession(raw: unknown): ClientVerificationPayload {
  const session = (raw && typeof raw === 'object' ? raw : {}) as Record<string, unknown>;
  const status = String(session.status || '');
  const mappedStatus =
    status === 'approved' ? 1 : status === 'created' || status === 'redirecting' || status === 'pending' ? 4 : 2;
  const redirectUrl = String(session.redirect_url || '');
  return {
    ...session,
    certify_id: String(session.id || ''),
    status: mappedStatus,
    message: String(session.reject_reason || ''),
    url: redirectUrl,
    qr_code_url: redirectUrl,
    can_restart: status === 'rejected' || status === 'expired' || status === 'closed',
  };
}

export const clientAuthApi = {
  login: ({ account, password }: { account: string; password: string }) =>
    request.post<ClientTokenPayload>('/client/auth/login', { account, password }, SILENT_ERROR_CONFIG),
  loginByCode: (data: Record<string, unknown>) =>
    postEnvelope<ClientAuthSessionPayload>('/client/auth/login/code', data),
  register: (data: Record<string, unknown>) => postEnvelope<ClientAuthSessionPayload>('/client/auth/register', data),
  exchangeLoginAsCode: (data: Record<string, unknown>) =>
    postEnvelope<ClientAuthSessionPayload>('/admin/auth/login_as/exchange', { exchange_code: data.code }),
  captchaConfig: () => request.get('/client/auth/captcha/config'),
  info: () => request.get<ClientMePayload>('/client/auth/me', SILENT_ERROR_CONFIG),
  // Go 侧资料更新是 PATCH（部分更新）；旧 /v2 是 PUT。
  updateProfile: (data: Record<string, unknown>) => request.patch('/client/auth/me', data),
  // Go 侧改密在 /client/auth/me/password，字段是 new_password（旧库 password）。
  changePassword: (data: Record<string, unknown>) =>
    request.post('/client/auth/me/password', {
      old_password: data.old_password,
      new_password: data.new_password ?? data.password,
    }),
  // 改绑手机/邮箱同样是 PATCH。
  updatePhone: (data: Record<string, unknown>) => request.patch('/client/auth/me/phone', data),
  updateEmail: (data: Record<string, unknown>) => request.patch('/client/auth/me/email', data),
  alipayAccount: () => getEnvelope<ClientAlipayAccount>('/client/auth/me/alipay_account'),
  updateAlipayAccount: (data: Record<string, unknown>) =>
    request.patch<ApiEnvelope<ClientAlipayAccount>, ApiEnvelope<ClientAlipayAccount>>(
      '/client/auth/me/alipay_account',
      data,
    ),
  // 实名验证：Go 是会话模型，请求/响应在 mapVerificationSession 中归一。
  initVerification: (data: Record<string, unknown>) =>
    postEnvelope<Record<string, unknown>>(
      '/client/verification/sessions',
      {
        customer_type: 'personal',
        real_name: data.realname ?? data.real_name,
        id_number: data.idcard ?? data.id_number,
      },
      { ...SILENT_ERROR_CONFIG, headers: { 'Idempotency-Key': newIdempotencyKey() } },
    ).then((response) => ({ ...response, data: mapVerificationSession(response.data) })),
  verificationQrcode: (data: Record<string, unknown>) =>
    getEnvelope<Record<string, unknown>>(`/client/verification/sessions/${data.certify_id}`, SILENT_ERROR_CONFIG).then(
      (response) => ({ ...response, data: mapVerificationSession(response.data) }),
    ),
  closeVerificationSession: (data: Record<string, unknown>) =>
    postEnvelope<Record<string, unknown>>(`/client/verification/sessions/${data.certify_id}/close`, {}),
  verificationStatus: (params?: Record<string, unknown>) =>
    getEnvelope<Record<string, unknown>>(`/client/verification/sessions/${params?.certify_id}`, {
      ...SILENT_ERROR_CONFIG,
      params,
    }).then((response) => ({ ...response, data: mapVerificationSession(response.data) })),
  restartVerification: (certifyId?: string) =>
    certifyId
      ? postEnvelope<Record<string, unknown>>(`/client/verification/sessions/${certifyId}/restart`, {}).then(
          (response) => ({ ...response, data: mapVerificationSession(response.data) }),
        )
      : Promise.reject(new Error('缺少认证会话')),
  verificationFeeConfig: () => request.get('/client/verification/fee_config'),
  notificationPreferences: () => getEnvelope<ClientNotificationPreferences>('/client/auth/me/notification_preferences'),
  // Go 侧通知偏好同样是 PATCH。
  updateNotificationPreferences: (data: Record<string, unknown>) =>
    request.patch<ApiEnvelope<ClientNotificationPreferences>, ApiEnvelope<ClientNotificationPreferences>>(
      '/client/auth/me/notification_preferences',
      data,
    ),
  // 发码：Go 侧是 /client/auth/codes/sms 与 /codes/email。
  sendPhoneCode: (data: SendAccountCodePayload, config?: RequestConfig) =>
    request.post('/client/auth/codes/sms', data, config),
  sendEmailCode: (data: SendAccountCodePayload, config?: RequestConfig) =>
    request.post('/client/auth/codes/email', data, config),
  // Go 改绑流程改为 PATCH /client/auth/me/phone|email（新号验证码 + 当前口令），
  // 旧的「验证当前绑定」两步没有独立端点；页面流程待 B3a 改造。
  verifyBoundPhoneCode: (_data: Record<string, unknown>) =>
    Promise.reject(new Error('Go 改绑流程已改为 PATCH /client/auth/me/phone，旧验证步骤已移除')),
  verifyBoundEmailCode: (_data: Record<string, unknown>) =>
    Promise.reject(new Error('Go 改绑流程已改为 PATCH /client/auth/me/email，旧验证步骤已移除')),
  resetPassword: (data: Record<string, unknown>) => request.post('/client/auth/password/reset', data),
  logout: () => request.post('/client/auth/logout'),
};
