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

export const clientAuthApi = {
  login: ({ account, password }: { account: string; password: string }) =>
    request.post<ClientTokenPayload>('/client/auth/login', { account, password }, SILENT_ERROR_CONFIG),
  loginByCode: (data: Record<string, unknown>) =>
    postEnvelope<ClientAuthSessionPayload>('/client/auth/login/code', data),
  register: (data: Record<string, unknown>) => postEnvelope<ClientAuthSessionPayload>('/client/auth/register', data),
  // Go 侧无「代登录码兑换」端点，保留 /v2。
  exchangeLoginAsCode: (data: Record<string, unknown>) =>
    postEnvelope<ClientAuthSessionPayload>('/v2/client/auth/login-as/exchange', data),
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
  // 实名验证：Go 是**会话模型**（POST /client/verification/sessions），
  // 旧的 init/qrcode/close/status/restart 五条语义不同，暂保留 /v2。
  initVerification: (data: Record<string, unknown>) =>
    postEnvelope<ClientVerificationPayload>('/v2/client/verification/init', data, SILENT_ERROR_CONFIG),
  verificationQrcode: (data: Record<string, unknown>) =>
    postEnvelope<ClientVerificationPayload>('/v2/client/verification/qrcode', data, SILENT_ERROR_CONFIG),
  closeVerificationSession: (data: Record<string, unknown>) =>
    postEnvelope<ClientVerificationPayload>('/v2/client/verification/close', data, SILENT_ERROR_CONFIG),
  verificationStatus: (params?: Record<string, unknown>) =>
    getEnvelope<ClientVerificationPayload>('/v2/client/verification/status', { params, ...SILENT_ERROR_CONFIG }),
  restartVerification: () =>
    postEnvelope<ClientVerificationPayload>('/v2/client/verification/restart', undefined, SILENT_ERROR_CONFIG),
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
  // 改绑前的「验证当前绑定」两步在 Go 侧没有独立端点（改绑走 PATCH /me/phone 的验证码流程），保留 /v2。
  verifyBoundPhoneCode: (data: Record<string, unknown>) =>
    request.post('/v2/client/auth/phone/verify-bound-code', data),
  verifyBoundEmailCode: (data: Record<string, unknown>) =>
    request.post('/v2/client/auth/email/verify-bound-code', data),
  resetPassword: (data: Record<string, unknown>) => request.post('/client/auth/password/reset', data),
  logout: () => request.post('/client/auth/logout'),
};
