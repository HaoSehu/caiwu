import { request, unwrapData } from '@/utils/request';

import type { PagedListParams } from '../types';

export interface StaffListParams extends PagedListParams {
  status?: number | string;
  role_id?: number | string;
}

export interface StaffRoleOption {
  id: number | string;
  name?: string;
  label?: string;
}

export interface StaffRecord {
  id: number | string;
  username?: string;
  nickname?: string;
  email?: string;
  status?: number | string;
  role_id?: number | string | null;
  role?: StaffRoleOption | null;
  role_label?: string;
  permissions?: string[];
  last_login_at?: string | null;
  last_login_ip?: string;
  created_at?: string | null;
  updated_at?: string | null;
}

export interface StaffPayload {
  username?: string;
  nickname?: string | null;
  email?: string | null;
  role_id: number | string;
  status: number;
}

export interface CreateStaffPayload extends StaffPayload {
  password: string;
}

/** Go 员工状态（字符串）→ 前端数字码（0 禁用 / 1 正常）。 */
const STAFF_STATUS_FROM_GO: Record<string, number> = { active: 1, disabled: 0 };

/**
 * 把 Go 的 `staffMemberDTO` 归一化成页面消费的 StaffRecord。
 *
 * 差异：状态是 `active/disabled` 字符串（页面用数字）、
 * `display_name` 对应页面的 `nickname`、`roles` 是 `{id,name}` 数组。
 */
function normalizeGoStaff(raw: unknown): StaffRecord {
  const row = unwrapData<Record<string, unknown>>(raw) || {};
  const statusRaw = typeof row.status === 'string' ? row.status : '';
  const mapped = STAFF_STATUS_FROM_GO[statusRaw];
  return {
    ...row,
    id: row.id as StaffRecord['id'],
    username: row.username as string | undefined,
    display_name: row.display_name as string | undefined,
    nickname: row.display_name as string | undefined,
    email: row.email as string | null | undefined,
    status: mapped ?? (row.status as number | string | undefined),
    roles: row.roles,
    mfa_enabled: row.mfa_enabled as boolean | undefined,
    last_login_at: row.last_login_at as string | null | undefined,
    created_at: row.created_at as string | undefined,
  } as StaffRecord;
}

export const adminStaffApi = {
  list: async (params: StaffListParams) => {
    const page = unwrapData<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>(
      await request.get({ url: '/admin/staff', params }),
    );
    return { ...page, list: (page?.list || []).map(normalizeGoStaff) };
  },
  // Go 侧未挂载 GET /admin/staff/{id}（其文件头明确记录了该契约缺口），保留 /v2。
  detail: (id: number | string) => request.get<StaffRecord>({ url: `/v2/admin/staff/${id}` }),
  // 同上：Go 未挂载 GET /admin/staff/roles，保留 /v2。
  roles: () => request.get<{ list?: StaffRoleOption[] }>({ url: '/v2/admin/staff/roles' }),
  create: async (data: CreateStaffPayload) => normalizeGoStaff(await request.post({ url: '/admin/staff', data })),
  // Go 侧更新是 PATCH（部分更新）；旧 /v2 是 PUT 全量覆盖。
  update: async (id: number | string, data: StaffPayload) =>
    normalizeGoStaff(await request.patch({ url: `/admin/staff/${id}`, data })),
  // 契约是 PUT + {status: active|disabled}（旧库是 PATCH + {enabled}）。
  toggleStatus: (id: number | string, enabled: boolean) =>
    request.put({ url: `/admin/staff/${id}/status`, data: { status: enabled ? 'active' : 'disabled' } }),
  // 契约字段是 new_password（旧库是 password + password_confirmation）。
  resetPassword: (id: number | string, data: { password: string; password_confirmation: string }) =>
    request.post({ url: `/admin/staff/${id}/password_resets`, data: { new_password: data.password } }),
  delete: (id: number | string) => request.delete({ url: `/admin/staff/${id}` }),
};
