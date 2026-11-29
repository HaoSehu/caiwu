import { request } from '@/utils/request';

export interface AdminLoginPayload {
  username?: string;
  account?: string;
  password?: string;
  [key: string]: unknown;
}

export interface AdminProfilePayload {
  nickname?: string;
}

export interface AdminPasswordPayload {
  current_password: string;
  password: string;
  password_confirmation: string;
}

export interface AdminMfaChallengePayload {
  challenge_token: string;
  // 动态码或恢复码，二者长度不同但同一字段承载。
  code: string;
}

export interface AdminMfaEnablePayload {
  code: string;
}

export interface AdminMfaDisablePayload {
  password: string;
  code: string;
}

export const adminAuthApi = {
  // 登录已切 Go：`/admin/auth/login` 只接受 username/password（DisallowUnknownFields）。
  login: (data: AdminLoginPayload) => request.post({ url: '/admin/auth/login', data }),
  // 双因素第二步：挑战凭证 + 动态码换正式令牌，两条登录路径共用同一接口层。
  verifyMfa: (data: AdminMfaChallengePayload) => request.post({ url: '/admin/auth/login/mfa', data }),
  // 当前管理员资料：后端每次回源重算权限码，刷新页面即反映角色调整。
  info: () => request.get({ url: '/admin/auth/me' }),
  // Go 契约无管理员资料更新端点：显式拒绝，不静默打旧后端。
  updateProfile: (_data: AdminProfilePayload) => Promise.reject(new Error('Go 未提供管理员资料更新端点')),
  // Go 契约无管理员改密端点：显式拒绝。
  updatePassword: (_data: AdminPasswordPayload) => Promise.reject(new Error('Go 未提供管理员改密端点')),
  mfaSetup: () => request.post({ url: '/admin/auth/mfa/setup' }),
  mfaEnable: (data: AdminMfaEnablePayload) => request.post({ url: '/admin/auth/mfa/enable', data }),
  mfaDisable: (data: AdminMfaDisablePayload) => request.post({ url: '/admin/auth/mfa/disable', data }),
  logout: () => request.post({ url: '/admin/auth/logout' }),
};
