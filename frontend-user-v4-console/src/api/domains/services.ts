import type { QueryParams, RequestConfig } from '@/api/http';
import {
  dataEnvelope,
  getEnvelope,
  LONG_RUNNING_REQUEST_CONFIG,
  postEnvelope,
  putEnvelope,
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
  ServiceNameUpdatePayload,
  ServiceOperationLogPayload,
  ServiceOverviewPayload,
  ServicePasswordResetPayload,
  ServicePowerActionPayload,
  ServiceReinstallOptionsPayload,
  ServiceReinstallPayload,
  ServiceRemarkUpdatePayload,
  ServiceRenewPreview,
  ServiceTrafficPackageOrderPayload,
  ServiceTrafficPackagePreview,
  ServiceTrafficPackageQuote,
  ServiceVncPayload,
} from '@/types/client';

interface V2ServiceDetailPayload {
  service?: ConsoleServiceDetail | null;
}

interface V2ServiceConnectionPayload {
  connection?: ConsoleConnectionInfo | null;
}

interface V2ServiceRuntimePayload {
  runtime?: Partial<ConsoleServiceDetail> | null;
  // 运行态刷新同时携带 actions（含 vnc 能力标记），否则实例进入中间态后标签不会隐藏
  actions?: Record<string, unknown> | null;
}

function v2ServiceDetail(id: number | string, config?: RequestConfig) {
  return getEnvelope<V2ServiceDetailPayload>(`/v2/client/services/${id}`, config).then((response) =>
    dataEnvelope(response, (response.data?.service || {}) as ConsoleServiceDetail),
  );
}

// 只取连接信息：详情主体由 v2ServiceDetail 负责，避免同一份详情被并发请求重复拉取并相互覆盖
function v2ServiceConnection(id: number | string) {
  return getEnvelope<V2ServiceConnectionPayload>(`/v2/client/services/${id}/connection`).then((response) =>
    dataEnvelope(response, response.data?.connection || null),
  );
}

function v2ServiceRuntime(id: number | string) {
  return getEnvelope<V2ServiceRuntimePayload>(
    `/v2/client/services/${id}/runtime`,
    SILENT_LONG_RUNNING_REQUEST_CONFIG,
  ).then((response) =>
    dataEnvelope(response, {
      ...((response.data?.runtime || {}) as Partial<ConsoleServiceDetail>),
      // actions 单独合并：运行态接口的 runtime 负载不含该键，丢掉它会让能力标记停在首屏值
      ...(response.data?.actions ? { actions: response.data.actions as ConsoleServiceDetail['actions'] } : {}),
    }),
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
  groupedOverview: () => getEnvelope<ServiceOverviewPayload>('/v2/client/services/grouped-overview'),
  serviceDetail: (id: number | string) => v2ServiceDetail(id, { silentError: true }),
  serviceConnection: (id: number | string) => v2ServiceConnection(id),
  serviceRemoteStatus: (id: number | string) => v2ServiceRuntime(id),
  serviceConfig: (id: number | string) => request.get(`/v2/client/services/${id}/config`),
  updateServiceName: (id: number | string, data: Record<string, unknown>) =>
    putEnvelope<ServiceNameUpdatePayload>(`/v2/client/services/${id}/name`, data),
  updateServiceRemark: (id: number | string, data: Record<string, unknown>) =>
    putEnvelope<ServiceRemarkUpdatePayload>(`/v2/client/services/${id}/remark`, data),
  serviceTrafficPackages: (id: number | string) =>
    getEnvelope<ServiceTrafficPackagePreview>(`/v2/client/services/${id}/traffic-packages`),
  quoteTrafficPackage: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServiceTrafficPackageQuote>(`/v2/client/services/${id}/traffic-packages/quote`, data),
  createTrafficPackageOrder: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServiceTrafficPackageOrderPayload>(`/v2/client/services/${id}/traffic-packages/orders`, data),
  serviceRenewPreview: (id: number | string, params?: QueryParams) =>
    getEnvelope<ServiceRenewPreview>(`/v2/client/services/${id}/renewals`, { params }),
  createRenewOrder: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<{ id?: number; status?: number; service_id?: number }>(`/v2/client/services/${id}/renewals`, data),
  // Go 侧是 PATCH /auto_renew（旧 /v2 是 PUT /renewals/auto）。
  // 但 Go 的 renewals 预览/下单是**报价单模型**（quote_id/currency），
  // 与页面的 cycles/available_coupons 结构不兼容，因此续费仍走 /v2，
  // 只有这个独立的自动续费开关可以安全切换。
  updateAutoRenew: (id: number | string, data: Record<string, unknown>) =>
    request.patch(`/client/services/${id}/auto_renew`, data),
  servicePower: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServicePowerActionPayload>(`/v2/client/services/${id}/power-actions`, data),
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
    getEnvelope<ServiceReinstallOptionsPayload>(`/v2/client/services/${id}/reinstallations/options`, { params }),
  serviceResetPassword: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServicePasswordResetPayload>(`/v2/client/services/${id}/password-resets`, data),
  serviceReinstall: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServiceReinstallPayload>(`/v2/client/services/${id}/reinstallations`, data),
  serviceOperationLogs: (id: number | string, params?: QueryParams) =>
    getEnvelope<ServiceOperationLogPayload>(`/client/services/${id}/operation_logs`, { params }),
  serviceMonitor: (id: number | string, params?: QueryParams, config: Record<string, unknown> = {}) =>
    request.get(`/v2/client/services/${id}/monitor`, { params, ...config }),
  serviceMonitorBatch: (id: number | string, params?: QueryParams, config: Record<string, unknown> = {}) =>
    request.get<ApiEnvelope<MonitorBatchPayload>, ApiEnvelope<MonitorBatchPayload>>(
      `/v2/client/services/${id}/monitor/batch`,
      { params, ...config },
    ),
  serviceNatForwardings: (id: number | string) =>
    request.get<ApiEnvelope<NatForwardingPayload>, ApiEnvelope<NatForwardingPayload>>(
      `/v2/client/services/${id}/nat-forwardings`,
      LONG_RUNNING_REQUEST_CONFIG,
    ),
  createNatForwarding: (id: number | string, data: Record<string, unknown>) =>
    request.post(`/v2/client/services/${id}/nat-forwardings`, data, LONG_RUNNING_REQUEST_CONFIG),
  deleteNatForwarding: (id: number | string, forwardingId: number | string) =>
    request.delete(`/v2/client/services/${id}/nat-forwardings/${forwardingId}`, LONG_RUNNING_REQUEST_CONFIG),
  serviceSecurityGroups: (id: number | string, params?: QueryParams) =>
    getEnvelope<SecurityGroupPayload>(`/v2/client/services/${id}/security-groups`, { params }),
  serviceSecurityGroupRules: (id: number | string, groupId: number | string) =>
    getEnvelope<SecurityRulePayload>(`/v2/client/services/${id}/security-groups/${groupId}/rules`),
  createSecurityGroup: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<{ message?: string }>(`/v2/client/services/${id}/security-groups`, data),
  applySecurityGroup: (id: number | string, groupId: number | string) =>
    postEnvelope<{ message?: string }>(`/v2/client/services/${id}/security-groups/${groupId}/apply`),
  deleteSecurityGroup: (id: number | string, groupId: number | string) =>
    request.delete<ApiEnvelope<{ message?: string }>, ApiEnvelope<{ message?: string }>>(
      `/v2/client/services/${id}/security-groups/${groupId}`,
    ),
  createSecurityRule: (id: number | string, groupId: number | string, data: Record<string, unknown>) =>
    postEnvelope<{ message?: string }>(`/v2/client/services/${id}/security-groups/${groupId}/rules`, data),
  deleteSecurityRule: (id: number | string, groupId: number | string, ruleId: number | string) =>
    request.delete<ApiEnvelope<{ message?: string }>, ApiEnvelope<{ message?: string }>>(
      `/v2/client/services/${id}/security-groups/${groupId}/rules/${ruleId}`,
    ),
  serviceVnc: (id: number | string, config: Record<string, unknown> = {}) =>
    getEnvelope<ServiceVncPayload>(`/v2/client/services/${id}/vnc`, config),
  vncToken: (token: string) => request.get(`/v2/client/vnc-tokens/${token}`),
};
