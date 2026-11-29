import { request } from '@/utils/request';

export type IntegrationPluginDomain = 'captcha' | 'verification' | 'payment' | 'mail' | 'sms' | 'upstream' | 'addons';

export interface IntegrationPluginConfigSchema {
  key: string;
  label?: string;
  title?: string;
  type?: string;
  required?: boolean;
  secret?: boolean;
  options?: Record<string, string> | Array<{ label?: string; value?: string | number | boolean }>;
  default?: unknown;
  value?: unknown;
  placeholder?: string;
  description?: string;
  content?: string;
  theme?: 'success' | 'info' | 'warning' | 'error';
  width?: 'full' | 'half';
  disabled?: boolean;
  visible?: boolean;
  min?: number;
  max?: number;
  step?: number;
  rows?: number;
  visible_when?: {
    field?: string;
    operator?: 'eq' | 'neq' | 'in' | 'not_in';
    value?: unknown;
  };
}

export interface IntegrationPluginRecord {
  id?: number | string | null;
  domain: IntegrationPluginDomain;
  slug: string;
  key: string;
  name: string;
  version?: string;
  entry_class?: string;
  provider_class?: string | null;
  capabilities?: string[];
  config_schema?: IntegrationPluginConfigSchema[];
  base_path?: string;
  is_installed?: boolean;
  is_enabled?: boolean;
  can_enable?: boolean;
  enable_disabled_reason?: string | null;
  status?: number;
  installed_at?: string | null;
  updated_at?: string | null;
  config?: Record<string, unknown>;
  has_secret_values?: Record<string, boolean>;
  secret_previews?: Record<string, IntegrationPluginSecretPreview>;
  binding_counts?: Record<string, number>;
  business_reference_count?: number;
  delete_mode?: 'delete' | 'disable_archive' | 'not_installed' | string;
  manifest_missing?: boolean;
  has_update?: boolean;
  latest_runtime_log?: IntegrationPluginRuntimeLog | null;
}

export interface IntegrationPluginRuntimeLog {
  id?: number | string;
  trace_id?: string;
  action?: string;
  status?: string;
  error_message?: string;
  created_at?: string | null;
}

export interface IntegrationPluginHealthCheckResult {
  healthy: boolean;
  message: string;
  entry_class?: string;
  provider_class?: string | null;
  details?: Record<string, unknown>;
}

export interface IntegrationPluginSecretPreview {
  type?: string;
  configured?: boolean;
  count?: number;
  items?: Array<Record<string, unknown>>;
}

export interface IntegrationPluginSecretValueResponse {
  key: string;
  value: unknown;
}

export interface IntegrationPluginActionResult {
  id?: number | string;
  status?: string;
  task_id?: string;
  message?: string;
  detail?: Record<string, unknown>;
}

export interface IntegrationPluginUpgradeDiff {
  added?: string[];
  removed?: string[];
  changed?: string[];
}

export interface IntegrationPluginUpgradeResponse {
  plugin?: V2IntegrationPluginRecord;
  previous_version?: string;
  upgrade_diff?: IntegrationPluginUpgradeDiff;
}

export interface IntegrationPluginListResponse {
  list?: IntegrationPluginRecord[];
  total?: number;
  page?: number;
  page_size?: number;
}

type V2IntegrationPluginRecord = IntegrationPluginRecord & {
  configured_credentials?: Record<string, boolean>;
  credential_previews?: Record<string, IntegrationPluginSecretPreview>;
};

interface V2IntegrationPluginDetailResponse {
  plugin?: V2IntegrationPluginRecord;
}

interface V2IntegrationPluginSchemaResponse {
  schema?: Array<IntegrationPluginConfigSchema & { sensitive?: boolean }>;
}

function normalizeV2PluginSchemaField(
  field: IntegrationPluginConfigSchema & { sensitive?: boolean },
): IntegrationPluginConfigSchema {
  return {
    ...field,
    secret: Boolean(field.secret ?? field.sensitive),
  };
}

function normalizeV2PluginRecord(
  record?: V2IntegrationPluginRecord,
  schema?: V2IntegrationPluginSchemaResponse,
): IntegrationPluginRecord {
  const plugin = record || ({} as V2IntegrationPluginRecord);

  return {
    ...plugin,
    config_schema: Array.isArray(schema?.schema)
      ? schema.schema.map((field) => normalizeV2PluginSchemaField(field))
      : plugin.config_schema || [],
    has_secret_values: plugin.has_secret_values || plugin.configured_credentials || {},
    secret_previews: plugin.secret_previews || plugin.credential_previews || {},
  };
}

export const pluginsApi = {
  list: (params?: { domain?: IntegrationPluginDomain | ''; page?: number; page_size?: number }) =>
    request.get<IntegrationPluginListResponse>({ url: '/admin/integration_plugins', params }),
  // Go 契约无批量扫描端点：仅刷新列表。
  scan: async (params?: { domain?: IntegrationPluginDomain | '' }) =>
    request.get<IntegrationPluginListResponse>({ url: '/admin/integration_plugins', params }),
  // Go 契约无插件安装端点：显式拒绝。
  install: async (_data: { domain: IntegrationPluginDomain; slug: string }) =>
    Promise.reject<ReturnType<typeof normalizeV2PluginRecord>>(new Error('Go 未提供插件安装端点')),
  // 路由为复数 upgrades（backend/routes/v2-admin.php:374 注册为 {plugin}/upgrade），
  // 单数 upgrade 未注册会直接 404，切勿改回单数。
  upgrade: (id: number | string) =>
    request.post<IntegrationPluginUpgradeResponse>({
      url: `/admin/integration_plugins/${id}/upgrade`,
    }),
  // Go 契约无插件详情/schema 端点：显式拒绝。
  detail: async (_id: number | string) =>
    Promise.reject<ReturnType<typeof normalizeV2PluginRecord>>(new Error('Go 未提供插件详情端点')),
  updateConfig: async (id: number | string, config: Record<string, unknown>) => {
    // Go 契约有 config PUT，无 schema GET：直接返回配置结果。
    const detail = await request.put<V2IntegrationPluginDetailResponse>({
      url: `/admin/integration_plugins/${id}/config`,
      data: { config },
    });

    return normalizeV2PluginRecord(detail.plugin);
  },
  // Go 契约无密钥明查端点：显式拒绝。
  revealSecret: (_id: number | string, _key: string) =>
    Promise.reject<IntegrationPluginSecretValueResponse>(new Error('Go 未提供插件密钥明查端点')),
  enable: (id: number | string) =>
    request.put<IntegrationPluginActionResult>({
      url: `/admin/integration_plugins/${id}/status`,
      data: { enabled: true },
    }),
  disable: (id: number | string) =>
    request.put<IntegrationPluginActionResult>({
      url: `/admin/integration_plugins/${id}/status`,
      data: { enabled: false },
    }),
  // Go 契约无插件删除/任务端点：显式拒绝。
  remove: (_id: number | string, _force = false) =>
    Promise.reject<IntegrationPluginActionResult>(new Error('Go 未提供插件删除端点')),
  healthCheck: (_id: number | string) =>
    Promise.reject<IntegrationPluginActionResult>(new Error('Go 未提供插件健康检查端点')),
  testEmail: (_id: number | string, _data: { account_index: number; to: string }) =>
    Promise.reject<IntegrationPluginActionResult>(new Error('Go 未提供插件邮件测试端点')),
  testSms: (_id: number | string, _data: { phone: string }) =>
    Promise.reject<IntegrationPluginActionResult>(new Error('Go 未提供插件短信测试端点')),
  listSmsTemplatePresets: (_id: number | string) =>
    Promise.reject<IntegrationPluginActionResult>(new Error('Go 未提供插件预置短信模板端点')),
};
