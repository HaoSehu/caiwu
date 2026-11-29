import type { QueryParams, RequestConfig } from '@/api/http';
import {
  dataEnvelope,
  getEnvelope,
  LONG_RUNNING_REQUEST_CONFIG,
  postEnvelope,
  request,
  SILENT_LONG_RUNNING_REQUEST_CONFIG,
} from '@/api/http';
import type {
  ApiEnvelope,
  ConsoleConnectionInfo,
  ConsoleServiceDetail,
  MonitorBatchPayload,
  NatForwardingPayload,
  PagedList,
  SecurityGroupPayload,
  SecurityRulePayload,
  ServiceInstance,
  ServiceOperationLogPayload,
  ServiceOverviewPayload,
  ServicePasswordResetPayload,
  ServicePowerActionPayload,
  ServiceReinstallOptionsPayload,
  ServiceReinstallPayload,
  ServiceRenewPreview,
  ServiceTrafficPackageOrderPayload,
  ServiceTrafficPackagePreview,
  ServiceTrafficPackageQuote,
  ServiceVncPayload,
} from '@/types/client';

function v2ServiceDetail(id: number | string, config?: RequestConfig) {
  return getEnvelope<Record<string, unknown>>(`/client/services/${id}`, config).then((response) => {
    const payload = (response.data || {}) as Record<string, unknown>;
    return dataEnvelope(response, (payload.service || payload) as ConsoleServiceDetail);
  });
}

// 只取连接信息：详情主体由 v2ServiceDetail 负责，避免同一份详情被并发请求重复拉取并相互覆盖
function v2ServiceConnection(id: number | string) {
  return getEnvelope<Record<string, unknown>>(`/client/services/${id}/connection`).then((response) => {
    const payload = (response.data || {}) as Record<string, unknown>;
    return dataEnvelope(response, (payload.connection || payload) as ConsoleConnectionInfo);
  });
}

function v2ServiceRuntime(id: number | string) {
  // Go 无独立 runtime 端点：详情已包含运行态与 actions。
  return getEnvelope<Partial<ConsoleServiceDetail>>(`/client/services/${id}`, SILENT_LONG_RUNNING_REQUEST_CONFIG).then(
    (response) => dataEnvelope(response, (response.data || {}) as Partial<ConsoleServiceDetail>),
  );
}

/** Go 服务状态（字符串）→ 前端数字码（0 开通中 1 运行中 2 已暂停 3 已删除 4 异常）。 */
const SERVICE_STATUS_FROM_GO: Record<string, number> = {
  provisioning: 0,
  active: 1,
  suspended: 2,
  terminated: 3,
  failed: 4,
};

/** 前端数字状态 → Go 的筛选参数值。 */
const SERVICE_STATUS_TO_GO: Record<string, string> = {
  '0': 'provisioning',
  '1': 'active',
  '2': 'suspended',
  '3': 'terminated',
  '4': 'failed',
};

/**
 * 把 Go 的 `serviceResponse` 归一化成页面消费的 ServiceInstance。
 *
 * 三处差异（与前几批同源）：
 *   - **状态**：Go 是 `active/suspended/...` 字符串，页面用数字 0..4；
 *   - **金额**：Go 的 `amount_cents` 是分；
 *   - **自动续费**：Go 是 boolean，页面用 `auto_renew` 的 0/1。
 */
function normalizeGoService(raw: unknown): ServiceInstance {
  const row = (raw && typeof raw === 'object' ? raw : {}) as Record<string, unknown>;
  const statusRaw = typeof row.status === 'string' ? row.status : '';
  const mappedStatus = SERVICE_STATUS_FROM_GO[statusRaw];

  return {
    ...row,
    id: Number(row.id ?? 0),
    status: mappedStatus ?? (row.status as number | string | undefined),
    name: row.name as string | undefined,
    auto_renew: row.auto_renew ? 1 : 0,
    expires_at: row.expires_at as string | undefined,
    created_at: row.created_at as string | undefined,
    billing_cycle: row.billing_cycle as string | undefined,
    // 列表不返回商品信息（Go 的 serviceResponse 只有 catalog_services 的列），
    // 页面会显示成空——与旧 /v2 相比这是可见的信息缺失，已在文档登记。
  } as ServiceInstance;
}

export default {
  services: async (params?: QueryParams) => {
    // 参数名与取值翻译：页面用数字 status，Go 用字符串枚举。
    const wire: Record<string, unknown> = {};
    const src = (params || {}) as Record<string, unknown>;
    for (const key of ['page', 'page_size', 'keyword', 'status_scope', 'quick_filter']) {
      if (src[key] !== undefined && src[key] !== '') wire[key] = src[key];
    }
    if (src.status !== undefined && src.status !== '') {
      const mapped = SERVICE_STATUS_TO_GO[String(src.status)];
      if (mapped) wire.status = mapped;
    }
    const page = await getEnvelope<PagedList<ServiceInstance>>('/client/services', { params: wire });
    // 保留信封形状（调用方按 res.data.list 取），只替换 list 里的每一项。
    return dataEnvelope(page, {
      ...(page.data || {}),
      list: ((page.data?.list || []) as unknown[]).map(normalizeGoService),
    }) as typeof page;
  },
  groupedOverview: () => getEnvelope<ServiceOverviewPayload>('/client/services/overview'),
  serviceDetail: (id: number | string) => v2ServiceDetail(id, { silentError: true }),
  serviceConnection: (id: number | string) => v2ServiceConnection(id),
  serviceRemoteStatus: (id: number | string) => v2ServiceRuntime(id),
  serviceConfig: (id: number | string) => request.get(`/client/services/${id}`),
  updateServiceName: (id: number | string, data: Record<string, unknown>) =>
    request.patch(`/client/services/${id}`, data),
  updateServiceRemark: (id: number | string, data: Record<string, unknown>) =>
    request.patch(`/client/services/${id}`, data),
  serviceTrafficPackages: (id: number | string) =>
    getEnvelope<ServiceTrafficPackagePreview>(`/client/services/${id}/traffic_packages`),
  quoteTrafficPackage: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServiceTrafficPackageQuote>(`/client/services/${id}/traffic_packages/quotes`, data),
  createTrafficPackageOrder: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServiceTrafficPackageOrderPayload>(`/client/services/${id}/traffic_packages`, data),
  serviceRenewPreview: (id: number | string, params?: QueryParams) =>
    getEnvelope<ServiceRenewPreview>(`/client/services/${id}/renewals`, { params }),
  createRenewOrder: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<{ id?: number; status?: number; service_id?: number }>(`/client/services/${id}/renewals`, data),
  // Go 侧是 PATCH /auto_renew（旧 /v2 是 PUT /renewals/auto）。
  // 但 Go 的 renewals 预览/下单是**报价单模型**（quote_id/currency），
  // 与页面的 cycles/available_coupons 结构不兼容，因此续费仍走 /v2，
  // 只有这个独立的自动续费开关可以安全切换。
  updateAutoRenew: (id: number | string, data: Record<string, unknown>) =>
    request.patch(`/client/services/${id}/auto_renew`, data),
  servicePower: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServicePowerActionPayload>(`/client/services/${id}/power_actions`, data),
  serviceModuleStatus: (id: number | string, params?: QueryParams) =>
    request.get(`/client/services/${id}/module_status`, { params }),
  // Go 侧是 power_state，返回 `{state, updated_at}`；旧 /v2 返回 `{power_status, power_label}`。
  // 这里把 state 映射到 power_status，power_label 由调用方按 state 查表（页面目前不消费）。
  servicePowerStatus: (id: number | string) =>
    getEnvelope<{ state?: string; updated_at?: string | null }>(`/client/services/${id}/power_state`).then((res) =>
      dataEnvelope(res, {
        service_id: Number(id),
        power_status: res.data?.state ?? '',
        power_label: res.data?.state ?? '',
      }),
    ),
  serviceReinstallOptions: (id: number | string, params?: QueryParams) =>
    getEnvelope<ServiceReinstallOptionsPayload>(`/client/services/${id}/reinstall_options`, { params }),
  serviceResetPassword: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServicePasswordResetPayload>(`/client/services/${id}/password_resets`, data),
  serviceReinstall: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServiceReinstallPayload>(`/client/services/${id}/reinstallations`, data),
  serviceOperationLogs: (id: number | string, params?: QueryParams) =>
    getEnvelope<ServiceOperationLogPayload>(`/client/services/${id}/operation_logs`, { params }),
  serviceMonitor: (id: number | string, params?: QueryParams, config: Record<string, unknown> = {}) =>
    request.get(`/client/services/${id}/metrics`, { params, ...config }),
  // Go 契约无批量监控端点：显式拒绝，不静默打旧后端。
  serviceMonitorBatch: (_id: number | string, _params?: QueryParams, _config: Record<string, unknown> = {}) =>
    Promise.reject<ApiEnvelope<MonitorBatchPayload>>(new Error('Go 未提供批量监控端点')),
  serviceNatForwardings: (id: number | string) =>
    request.get<ApiEnvelope<NatForwardingPayload>, ApiEnvelope<NatForwardingPayload>>(
      `/client/services/${id}/nat_rules`,
      LONG_RUNNING_REQUEST_CONFIG,
    ),
  createNatForwarding: (id: number | string, data: Record<string, unknown>) =>
    request.post(`/client/services/${id}/nat_rules`, data, LONG_RUNNING_REQUEST_CONFIG),
  deleteNatForwarding: (id: number | string, forwardingId: number | string) =>
    request.delete(`/client/services/${id}/nat_rules/${forwardingId}`, LONG_RUNNING_REQUEST_CONFIG),
  serviceSecurityGroups: (id: number | string, params?: QueryParams) =>
    getEnvelope<SecurityGroupPayload>(`/client/services/${id}/security_groups`, { params }),
  serviceSecurityGroupRules: (id: number | string, groupId: number | string) =>
    getEnvelope<SecurityRulePayload>(`/client/services/${id}/security_groups/${groupId}/rules`),
  createSecurityGroup: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<{ message?: string }>(`/client/services/${id}/security_groups`, data),
  applySecurityGroup: (id: number | string, groupId: number | string) =>
    postEnvelope<{ message?: string }>(`/client/services/${id}/security_groups/${groupId}/apply`),
  // Go 契约无删除安全组端点：显式拒绝，不静默打旧后端。
  deleteSecurityGroup: (_id: number | string, _groupId: number | string) =>
    Promise.reject<ApiEnvelope<{ message?: string }>>(new Error('Go 未提供删除安全组端点')),
  createSecurityRule: (id: number | string, groupId: number | string, data: Record<string, unknown>) =>
    postEnvelope<{ message?: string }>(`/client/services/${id}/security_groups/${groupId}/rules`, data),
  // Go 契约无删除安全组规则端点：显式拒绝，不静默打旧后端。
  deleteSecurityRule: (_id: number | string, _groupId: number | string, _ruleId: number | string) =>
    Promise.reject<ApiEnvelope<{ message?: string }>>(new Error('Go 未提供删除安全组规则端点')),
  serviceVnc: (id: number | string, config: Record<string, unknown> = {}) =>
    getEnvelope<ServiceVncPayload>(`/client/services/${id}/vnc_ticket`, config),
  vncToken: (token: string) => request.get(`/client/vnc_tickets/${token}`),
};
