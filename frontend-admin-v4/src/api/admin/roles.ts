import { request, unwrapData } from '@/utils/request';

export interface PermissionItem {
  key: string;
  module?: string;
  module_label?: string;
  group?: string;
  group_label?: string;
  name?: string;
  description?: string;
  action?: string;
  action_label?: string;
  risk_level?: 'low' | 'medium' | 'high' | string;
  is_dangerous?: boolean;
  is_all?: boolean;
  sort?: number;
}

export interface RoleRecord {
  id: number | string;
  name?: string;
  label?: string;
  permissions?: string[];
  stored_permissions?: string[];
  admin_count?: number | string;
  is_builtin?: boolean;
  is_locked?: boolean;
  can_edit_permissions?: boolean;
  can_delete?: boolean;
  created_at?: string | null;
  updated_at?: string | null;
}

export interface RolePayload {
  name: string;
  label: string;
  permissions: string[];
}

/** Go 的分组目录 → 页面消费的扁平权限列表。 */
function flattenPermissionGroups(raw: unknown): PermissionItem[] {
  const groups = unwrapData<Array<Record<string, unknown>>>(raw);
  if (!Array.isArray(groups)) return [];
  const out: PermissionItem[] = [];
  for (const g of groups) {
    const groupCode = String(g.code ?? '');
    const groupName = String(g.name ?? '');
    const items = Array.isArray(g.permissions) ? (g.permissions as Record<string, unknown>[]) : [];
    for (const p of items) {
      out.push({
        // 页面的主键叫 key，Go 叫 code。
        key: String(p.code ?? ''),
        code: String(p.code ?? ''),
        name: String(p.name ?? ''),
        description: String(p.description ?? ''),
        group: groupCode,
        module: groupCode,
        group_label: groupName,
        module_label: groupName,
        // Go 用 risk 字符串（low/medium/high），页面用 risk_level 同名不同键。
        risk_level: String(p.risk ?? 'low'),
        is_dangerous: Boolean(p.high_risk),
      } as PermissionItem);
    }
  }
  return out;
}

export const adminRoleApi = {
  permissions: async () => ({
    list: flattenPermissionGroups(await request.get({ url: '/admin/permissions' })),
  }),
  list: async (params?: { keyword?: string }) =>
    unwrapData<{ list?: RoleRecord[] }>(await request.get({ url: '/admin/roles', params })),
  // Go 侧没有 GET /admin/roles/{id}（列表已含完整字段），暂时保留 /v2。
  detail: (id: number | string) => request.get<RoleRecord>({ url: `/v2/admin/roles/${id}` }),
  create: async (data: RolePayload) => unwrapData<RoleRecord>(await request.post({ url: '/admin/roles', data })),
  // Go 侧更新是 PATCH（部分更新）；旧 /v2 是 PUT 全量覆盖。
  update: async (id: number | string, data: RolePayload) =>
    unwrapData<RoleRecord>(await request.patch({ url: `/admin/roles/${id}`, data })),
  delete: (id: number | string) => request.delete({ url: `/admin/roles/${id}` }),
  copy: (id: number | string) => request.post({ url: `/admin/roles/${id}/copies` }),
};
