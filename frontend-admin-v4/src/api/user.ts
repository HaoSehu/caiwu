import { request, unwrapData } from '@/utils/request';

import type { PagedListParams } from './types';

export interface UserListParams extends PagedListParams {
  user_id?: number | string;
  status?: number | string;
}

export interface PageParams {
  page?: number;
  page_size?: number;
  [key: string]: unknown;
}

export interface AdminUser {
  id: number | string;
  /** 登录账号（手机号/邮箱/用户名）；Go 侧 `account` */
  account?: string;
  phone?: string;
  email?: string;
  nickname?: string;
  display_name?: string;
  company?: string;
  qq?: string;
  admin_note?: string;
  real_name?: string;
  id_card?: string;
  id_card_masked?: string;
  member_level?: Record<string, unknown> | null;
  member_level_id?: number | string | null;
  promotion_ambassador?: Record<string, unknown> | null;
  promotion_ambassador_id?: number | string | null;
  referrer_user_id?: number | string | null;
  last_login_at?: string;
  last_login_ip?: string;
  cash_balance?: number | string;
  credit_limit?: number | string;
  referral_withdrawn_balance?: number | string;
  opened_product_count?: number | string;
  status?: number | string;
  verification_status?: number | string;
  is_verified?: number | boolean;
  created_at?: string;
}

export interface UserCreatePayload {
  email?: string;
  nickname?: string;
  phone: string;
  password?: string;
}

export interface UserRechargePayload {
  amount: number;
  remark: string;
  /** 幂等键：同一补录请求 10 分钟内仅入账一次（打开对话框时生成，防双击/重试双入账） */
  idempotency_key?: string;
}

/** 补录线下收款方式（与后端 ManualPaymentGateway 枚举一致）：仅审计记录，Payment.gateway 固定 manual */
export type ManualPaymentGateway = 'cash' | 'bank_transfer' | 'alipay' | 'wechat' | 'other';

export interface UserManualInvoicePayload {
  amount: number;
  paid_at?: string;
  trade_no?: string;
  payment_gateway: ManualPaymentGateway;
  remark: string;
}

export interface UserManualOrderPayload {
  service_id: number;
  type: 'new' | 'renew' | 'upgrade';
  amount: number;
  billing_cycle?: string;
  paid_at?: string;
  trade_no?: string;
  payment_gateway: ManualPaymentGateway;
  remark: string;
}

export interface UserRechargeRecord {
  id: number;
  record_no: string;
  scene: string;
  entry_type: string;
  direction: 'in' | 'out' | string;
  amount: string;
  currency: string;
  remark: string;
  operator_name: string;
  invoice_id: number | null;
  invoice_no: string;
  order_id: number | null;
  payment_id: number | null;
  trace_id: string;
  created_at: string;
}

export interface UserUpdatePayload {
  nickname?: string;
  phone?: string;
  password?: string;
  status?: number | string;
  admin_note?: string;
}

export interface UserDetailResponse {
  user?: AdminUser;
  stats?: Record<string, number | string>;
  referral?: Record<string, unknown> | null;
}

export interface UserServicePayload {
  product_id: number;
  billing_cycle: string;
  source_type?: 'manual' | 'upstream';
  status: number | string;
  name?: string;
  amount: number;
  auto_renew?: number;
  create_order?: number;
  create_invoice?: number;
  deduct_balance?: number;
  upstream_host_id?: number | null;
  upstream_status?: string;
  os?: string;
  remark?: string;
}

export interface ServiceMetaPayload {
  supplier_id?: number | null;
  upstream_host_id?: number | null;
  amount?: number;
  locked_pricing?: Record<string, { enabled?: boolean; manual_amount?: number | null }>;
  clear_locked_pricing?: boolean;
  service_name?: string;
}

interface UserServiceV2DetailPayload {
  service?: Record<string, unknown> | null;
}

interface UserServiceV2ConnectionPayload {
  connection?: Record<string, unknown> | null;
}

function normalizeV2ServicePayload(payload: UserServiceV2DetailPayload | Record<string, unknown> | null | undefined) {
  const service = ((payload as UserServiceV2DetailPayload | undefined)?.service || payload || {}) as Record<
    string,
    unknown
  >;
  const renewal = (service.renewal || {}) as Record<string, unknown>;

  return {
    ...service,
    renew_pricing_cycles: Array.isArray(service.renew_pricing_cycles)
      ? service.renew_pricing_cycles
      : Array.isArray(renewal.cycles)
        ? renewal.cycles
        : [],
  };
}

async function v2UserServiceDetail(id: number | string, serviceId: number | string, syncRemote = true) {
  const [detailPayload, connectionPayload] = await Promise.all([
    request.get<UserServiceV2DetailPayload>({
      url: `/v2/admin/users/${id}/services/${serviceId}`,
      // sync_remote=0 时后端只用本地快照，跳过上游四段串行网络往返；远程状态由页面异步补丁
      params: syncRemote ? undefined : { sync_remote: 0 },
    }),
    request.get<UserServiceV2ConnectionPayload>({ url: `/v2/admin/users/${id}/services/${serviceId}/connection` }),
  ]);
  const service = normalizeV2ServicePayload(detailPayload);

  return {
    ...service,
    connection: connectionPayload.connection || null,
  };
}

/** Go 会员状态（字符串）→ 前端数字码（0 禁用 / 1 正常）。 */
const USER_STATUS_FROM_GO: Record<string, number> = { active: 1, disabled: 0 };

/**
 * 把 Go 的 `adminUserDTO` 归一化成页面消费的 AdminUser。
 *
 * 三处系统性差异（与账单/订单同源）：
 *   - **状态枚举**：Go 是 `active/disabled` 字符串，页面用数字 0/1；
 *   - **字段名**：Go 的 `display_name` 对应页面的 `nickname`；
 *   - **金额**：Go 的 `total_sales_cents` 是分，页面按元用 `cash_balance`。
 * 漏任何一项都不会报错：状态列显示异常、昵称列空白、金额差 100 倍。
 */
function normalizeGoAdminUser(raw: unknown): AdminUser {
  const row = unwrapData<Record<string, unknown>>(raw) || {};
  const statusRaw = typeof row.status === 'string' ? row.status : '';
  const mapped = USER_STATUS_FROM_GO[statusRaw];

  return {
    id: row.id as AdminUser['id'],
    account: row.account as string | undefined,
    display_name: row.display_name as string | undefined,
    // 页面列用 nickname 渲染昵称；Go 的列名是 display_name。
    nickname: row.display_name as string | undefined,
    phone: row.phone_masked as string | undefined,
    company: row.company as string | undefined,
    member_level_id: row.member_level_id as string | null | undefined,
    real_name: row.real_name as string | undefined,
    status: mapped ?? (row.status as number | string | undefined),
    // Go 的 verification_status 是字符串（none/pending/verified/failed），
    // 页面用数字判断；这里保留原值并由页面自行兼容，同时给出 is_verified 布尔。
    verification_status: row.verification_status as string | undefined,
    is_verified: Boolean(row.verified),
    created_at: row.created_at as string | undefined,
    // Go 的用户 DTO 不返回余额（余额属 finance 域），页面会另调 finance 接口；
    // 这里显式留空而不是填 0，避免把「没查」显示成「余额为 0」。
  } as AdminUser;
}

export const userApi = {
  list: async (params: UserListParams) => {
    // 参数名与取值都要翻译：页面用 keyword / 数字状态，Go 用 q / active|disabled。
    const wire: Record<string, unknown> = { page: params.page, page_size: params.page_size };
    const src = params as Record<string, unknown>;
    if (src.keyword) wire.q = src.keyword;
    if (src.user_id) wire.user_id = src.user_id;
    if (src.status !== undefined && src.status !== '') {
      wire.status = String(src.status) === '1' ? 'active' : 'disabled';
    }
    const page = unwrapData<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>(
      await request.get({ url: '/admin/identity/users', params: wire }),
    );
    return { ...page, list: (page?.list || []).map(normalizeGoAdminUser) };
  },
  detail: async (id: number | string): Promise<UserDetailResponse> => {
    const row = unwrapData<Record<string, unknown>>(await request.get({ url: `/admin/identity/users/${id}` }));
    // 详情页读 `response.user` / `response.stats` / `response.referral` 的嵌套形状。
    // Go 详情把运营字段都摊在同一个对象里，这里把其余字段收进 stats，
    // 让页面既拿得到用户本体，也拿得到「累计消费/服务数」这类统计。
    const user = normalizeGoAdminUser(row);
    const stats = row
      ? {
          total_sales_cents: row.total_sales_cents,
          opened_product_count: row.opened_product_count,
          last_login_at: row.last_login_at,
          last_login_ip: row.last_login_ip,
        }
      : {};
    return { user, stats: stats as Record<string, number | string>, referral: null };
  },
  // 以下 Go 侧尚无对应端点，保留 /v2：
  // 创建、改资料、删除、调会员等级、调推广大使、补录充值、代登录、手工账单、
  // 服务实例详情/连接/远程状态/电源动作/改密/转移/删除、API Key 管理、各类日志。
  create: (data: UserCreatePayload) => request.post({ url: '/v2/admin/users', data }),
  update: (id: number | string, data: UserUpdatePayload) => request.put({ url: `/v2/admin/users/${id}`, data }),
  delete: (id: number | string) => request.delete({ url: `/v2/admin/users/${id}` }),
  // Go 侧是 POST /disable 与 /enable（不是 PATCH /status 带 enabled 字段），
  // 且没有独立的「启用中」中间态——直接按布尔分流两条端点。
  toggleStatus: (id: number | string, enabled: boolean) =>
    request.post({ url: `/admin/identity/users/${id}/${enabled ? 'enable' : 'disable'}` }),
  adjustMemberLevel: (id: number | string, memberLevelId: number | null) =>
    request.patch({ url: `/v2/admin/users/${id}/member-level`, data: { member_level_id: memberLevelId } }),
  adjustPromotionAmbassador: (id: number | string, promotionAmbassadorId: number | null) =>
    request.patch({
      url: `/v2/admin/users/${id}/promotion-ambassador`,
      data: { promotion_ambassador_id: promotionAmbassadorId },
    }),
  recharge: (id: number | string, data: UserRechargePayload) =>
    request.post({ url: `/v2/admin/users/${id}/recharges`, data }),
  loginAs: (id: number | string) =>
    request.post<{ login_code?: string; target_url?: string }>({ url: `/v2/admin/users/${id}/login-as` }),
  services: (id: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: `/v2/admin/users/${id}/services`,
      params,
    }),
  storeService: (id: number | string, data: UserServicePayload) =>
    request
      .post<UserServiceV2DetailPayload>({
        url: `/v2/admin/users/${id}/services`,
        data: { source_type: 'manual', ...data },
      })
      .then(normalizeV2ServicePayload),
  invoices: (id: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: '/v2/admin/invoices',
      params: { user_id: id, ...params },
    }),
  orders: (id: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: `/v2/admin/users/${id}/orders`,
      params,
    }),
  rechargeRecords: (id: number | string, params: PageParams) =>
    request.get<{ list?: UserRechargeRecord[]; total?: number; page?: number; page_size?: number }>({
      url: `/v2/admin/users/${id}/recharge-records`,
      params,
    }),
  storeManualInvoice: (id: number | string, data: UserManualInvoicePayload) =>
    request.post<{ message?: string }>({ url: `/v2/admin/users/${id}/manual-invoices`, data }),
  storeManualOrder: (id: number | string, data: UserManualOrderPayload) =>
    request.post<{ message?: string }>({ url: `/v2/admin/users/${id}/manual-orders`, data }),
  tickets: (id: number | string, params: PageParams) =>
    request.get<{
      list?: Record<string, unknown>[];
      total?: number;
      page?: number;
      page_size?: number;
      summary?: unknown;
    }>({
      url: `/v2/admin/users/${id}/tickets`,
      params,
    }),
  operationLogs: (id: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: `/v2/admin/users/${id}/operation-logs`,
      params,
    }),
  smsLogs: (id: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: `/v2/admin/users/${id}/sms-logs`,
      params,
    }),
  emailLogs: (id: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: `/v2/admin/users/${id}/email-logs`,
      params,
    }),
  serviceDetail: (id: number | string, serviceId: number | string, syncRemote = true) =>
    v2UserServiceDetail(id, serviceId, syncRemote),
  serviceRemoteStatus: (id: number | string, serviceId: number | string) =>
    request
      .get<UserServiceV2DetailPayload>({ url: `/v2/admin/users/${id}/services/${serviceId}/remote-status` })
      .then(normalizeV2ServicePayload),
  refreshServiceStatuses: (id: number | string, data: { service_ids: Array<number | string> }) =>
    request.post({ url: `/v2/admin/users/${id}/services/refresh-statuses`, data }),
  servicePower: (id: number | string, serviceId: number | string, data: { action: string }) =>
    request.post<{ detail?: Record<string, unknown>; message?: string }>({
      url: `/v2/admin/users/${id}/services/${serviceId}/power-actions`,
      data,
    }),
  serviceResetPassword: (
    id: number | string,
    serviceId: number | string,
    data: { password: string; password_confirmation?: string },
  ) =>
    request.post({
      url: `/v2/admin/users/${id}/services/${serviceId}/password-resets`,
      data: {
        ...data,
        password_confirmation: data.password_confirmation || data.password,
      },
    }),
  serviceDelete: (id: number | string, serviceId: number | string) =>
    request.delete({ url: `/v2/admin/users/${id}/services/${serviceId}` }),
  serviceTransfer: (
    id: number | string,
    serviceId: number | string,
    data: { target_user_id: number; remark?: string },
  ) =>
    request
      .post<UserServiceV2DetailPayload>({
        url: `/v2/admin/users/${id}/services/${serviceId}/transfers`,
        data,
      })
      .then(normalizeV2ServicePayload),
  serviceOperationLogs: (id: number | string, serviceId: number | string, params: PageParams) =>
    request.get<{
      list?: Record<string, unknown>[];
      total?: number;
      page?: number;
      page_size?: number;
      summary?: Record<string, unknown>;
    }>({
      url: `/v2/admin/users/${id}/services/${serviceId}/operation-logs`,
      params,
    }),
  serviceTrackingRecords: (id: number | string, serviceId: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: `/v2/admin/users/${id}/services/${serviceId}/tracking-records`,
      params,
    }),
  serviceTrackingStore: (
    id: number | string,
    serviceId: number | string,
    data: { tracked_at: string; content: string; images?: Array<{ url: string; name?: string }> },
  ) =>
    request.post<{ record?: Record<string, unknown> }>({
      url: `/v2/admin/users/${id}/services/${serviceId}/tracking-records`,
      data,
    }),
  serviceTrackingDelete: (id: number | string, serviceId: number | string, recordId: number | string) =>
    request.delete({ url: `/v2/admin/users/${id}/services/${serviceId}/tracking-records/${recordId}` }),
  serviceTrackingUpload: (id: number | string, serviceId: number | string, data: FormData) =>
    request.post<{ image?: { id?: number; url?: string; filename?: string } }>({
      url: `/v2/admin/users/${id}/services/${serviceId}/tracking-images`,
      data,
      headers: { 'Content-Type': 'multipart/form-data' },
    }),
  updateServiceMeta: (id: number | string, serviceId: number | string, data: ServiceMetaPayload) =>
    request
      .put<UserServiceV2DetailPayload>({ url: `/v2/admin/users/${id}/services/${serviceId}/meta`, data })
      .then(normalizeV2ServicePayload),
  osOptions: () => request.get<{ groups?: Record<string, unknown>[] }>({ url: '/v2/admin/os-options' }),
  // 开放 API 密钥：管理端只读检索 + 风控处置，不提供创建（明文只能交付给用户本人）。
  apiKeys: (id: number | string, params: { page?: number; page_size?: number; keyword?: string; status?: string }) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: `/v2/admin/users/${id}/api-keys`,
      params,
    }),
  disableApiKey: (id: number | string, apiKeyId: number | string) =>
    request.post({ url: `/v2/admin/users/${id}/api-keys/${apiKeyId}/disablings` }),
  enableApiKey: (id: number | string, apiKeyId: number | string) =>
    request.post({ url: `/v2/admin/users/${id}/api-keys/${apiKeyId}/enablings` }),
  deleteApiKey: (id: number | string, apiKeyId: number | string) =>
    request.delete({ url: `/v2/admin/users/${id}/api-keys/${apiKeyId}` }),
};
