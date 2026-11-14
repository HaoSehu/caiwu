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

export default {
  services: (params?: QueryParams) => getEnvelope<PagedList<ServiceInstance>>('/v2/client/services', { params }),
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
  updateAutoRenew: (id: number | string, data: Record<string, unknown>) =>
    request.put(`/v2/client/services/${id}/renewals/auto`, data),
  servicePower: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServicePowerActionPayload>(`/v2/client/services/${id}/power-actions`, data),
  serviceModuleStatus: (id: number | string, params?: QueryParams) =>
    request.get(`/v2/client/services/${id}/module-status`, { params }),
  servicePowerStatus: (id: number | string) =>
    getEnvelope<{ service_id?: number; power_status?: string; power_label?: string }>(
      `/v2/client/services/${id}/power-status`,
    ),
  serviceReinstallOptions: (id: number | string, params?: QueryParams) =>
    getEnvelope<ServiceReinstallOptionsPayload>(`/v2/client/services/${id}/reinstallations/options`, { params }),
  serviceResetPassword: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServicePasswordResetPayload>(`/v2/client/services/${id}/password-resets`, data),
  serviceReinstall: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<ServiceReinstallPayload>(`/v2/client/services/${id}/reinstallations`, data),
  serviceOperationLogs: (id: number | string, params?: QueryParams) =>
    getEnvelope<ServiceOperationLogPayload>(`/v2/client/services/${id}/operation-logs`, { params }),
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
