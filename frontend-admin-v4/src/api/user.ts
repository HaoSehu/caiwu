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

async function v2UserServiceDetail(
  _id: number | string,
  _serviceId: number | string,
  _syncRemote = true,
): Promise<UserServiceV2DetailPayload & { connection?: UserServiceV2ConnectionPayload['connection'] }> {
  throw new Error('Go 未提供管理端服务详情/连接端点');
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
  // Go 契约无用户创建/通用更新/删除端点：显式拒绝（启停走 enable/disable）。
  create: (_data: UserCreatePayload) => Promise.reject<Record<string, unknown>>(new Error('Go 未提供用户创建端点')),
  update: (_id: number | string, _data: UserUpdatePayload) => Promise.reject<void>(new Error('Go 未提供用户更新端点')),
  delete: (_id: number | string) => Promise.reject<void>(new Error('Go 未提供用户删除端点')),
  // Go 侧是 POST /disable 与 /enable（不是 PATCH /status 带 enabled 字段），
  // 且没有独立的「启用中」中间态——直接按布尔分流两条端点。
  toggleStatus: (id: number | string, enabled: boolean) =>
    request.post({ url: `/admin/identity/users/${id}/${enabled ? 'enable' : 'disable'}` }),
  // Go 契约无会员等级调整端点：显式拒绝。
  adjustMemberLevel: (_id: number | string, _memberLevelId: number | null) =>
    Promise.reject<void>(new Error('Go 未提供会员等级调整端点')),
  // Go 契约无推广大使调整端点：显式拒绝。
  adjustPromotionAmbassador: (_id: number | string, _promotionAmbassadorId: number | null) =>
    Promise.reject<void>(new Error('Go 未提供推广大使调整端点')),
  // Go 契约无后台补录充值端点：显式拒绝。
  recharge: (_id: number | string, _data: UserRechargePayload) =>
    Promise.reject<void>(new Error('Go 未提供后台补录充值端点')),
  loginAs: (id: number | string) =>
    request.post<{ login_code?: string; target_url?: string }>({ url: `/admin/identity/users/${id}/login_as` }),
  services: (id: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: `/admin/identity/users/${id}/services`,
      params,
    }),
  // Go 契约无后台手工开通服务端点：显式拒绝。
  storeService: (_id: number | string, _data: UserServicePayload) =>
    Promise.reject<UserServiceV2DetailPayload>(new Error('Go 未提供后台手工开通服务端点')),
  invoices: (id: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: '/admin/billing/invoices',
      params: { user_id: id, ...params },
    }),
  orders: (id: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: '/admin/billing/orders',
      params: { user_id: id, ...params },
    }),
  // Go 契约无后台充值记录端点：返回空页。
  rechargeRecords: (_id: number | string, _params: PageParams) =>
    Promise.resolve({ list: [], total: 0, page: 1, page_size: 20 }),
  storeManualInvoice: (id: number | string, data: UserManualInvoicePayload) =>
    request.post<{ message?: string }>({ url: `/admin/identity/users/${id}/manual_invoices`, data }),
  storeManualOrder: (id: number | string, data: UserManualOrderPayload) =>
    request.post<{ message?: string }>({ url: `/admin/identity/users/${id}/manual_orders`, data }),
  // Go 管理端工单列表不支持按用户过滤：返回空页，避免越权展示全量工单。
  tickets: (_id: number | string, _params: PageParams) =>
    Promise.resolve({ list: [], total: 0, page: 1, page_size: 20 }),
  // Go 契约无用户级操作/短信/邮件日志端点：返回空页。
  operationLogs: (_id: number | string, _params: PageParams) =>
    Promise.resolve({ list: [], total: 0, page: 1, page_size: 20 }),
  smsLogs: (_id: number | string, _params: PageParams) =>
    Promise.resolve({ list: [], total: 0, page: 1, page_size: 20 }),
  emailLogs: (_id: number | string, _params: PageParams) =>
    Promise.resolve({ list: [], total: 0, page: 1, page_size: 20 }),
  serviceDetail: (id: number | string, serviceId: number | string, syncRemote = true) =>
    v2UserServiceDetail(id, serviceId, syncRemote),
  // Go 契约无管理端服务远程状态端点：显式拒绝。
  serviceRemoteStatus: (_id: number | string, _serviceId: number | string) =>
    Promise.reject<UserServiceV2DetailPayload>(new Error('Go 未提供管理端服务远程状态端点')),
  refreshServiceStatuses: (id: number | string, data: { service_ids: Array<number | string> }) =>
    request.post({ url: `/admin/identity/users/${id}/services/refresh_statuses`, data }),
  // Go 契约无管理端服务电源动作端点：显式拒绝。
  servicePower: (_id: number | string, _serviceId: number | string, _data: { action: string }) =>
    Promise.reject<{ detail?: Record<string, unknown>; message?: string }>(
      new Error('Go 未提供管理端服务电源动作端点'),
    ),
  // Go 契约无管理端服务改密端点：显式拒绝。
  serviceResetPassword: (
    _id: number | string,
    _serviceId: number | string,
    _data: { password: string; password_confirmation?: string },
  ) => Promise.reject<void>(new Error('Go 未提供管理端服务改密端点')),
  // Go 契约无管理端服务删除端点：显式拒绝。
  serviceDelete: (_id: number | string, _serviceId: number | string) =>
    Promise.reject<void>(new Error('Go 未提供管理端服务删除端点')),
  serviceTransfer: (
    id: number | string,
    serviceId: number | string,
    data: { target_user_id: number; remark?: string },
  ) =>
    request
      .post<UserServiceV2DetailPayload>({
        url: `/admin/identity/users/${id}/services/${serviceId}/transfers`,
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
      url: `/admin/identity/users/${id}/services/${serviceId}/operation_logs`,
      params,
    }),
  serviceTrackingRecords: (id: number | string, serviceId: number | string, params: PageParams) =>
    request.get<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>({
      url: `/admin/identity/users/${id}/services/${serviceId}/tracking_records`,
      params,
    }),
  serviceTrackingStore: (
    id: number | string,
    serviceId: number | string,
    data: { tracked_at: string; content: string; images?: Array<{ url: string; name?: string }> },
  ) =>
    request.post<{ record?: Record<string, unknown> }>({
      url: `/admin/identity/users/${id}/services/${serviceId}/tracking_records`,
      data,
    }),
  // Go 契约无跟踪记录删除/图片上传/服务元信息更新端点：显式拒绝。
  serviceTrackingDelete: (_id: number | string, _serviceId: number | string, _recordId: number | string) =>
    Promise.reject<void>(new Error('Go 未提供跟踪记录删除端点')),
  serviceTrackingUpload: (_id: number | string, _serviceId: number | string, _data: FormData) =>
    Promise.reject<{ image?: { id?: number; url?: string; filename?: string } }>(
      new Error('Go 未提供服务跟踪图片上传端点'),
    ),
  updateServiceMeta: (_id: number | string, _serviceId: number | string, _data: ServiceMetaPayload) =>
    Promise.reject<UserServiceV2DetailPayload>(new Error('Go 未提供服务元信息更新端点')),
  // Go 契约无 OS 选项端点：返回空分组。
  osOptions: () => Promise.resolve({ groups: [] as Record<string, unknown>[] }),
  // Go 契约无用户 API Key 端点：返回空页；风控处置显式拒绝。
  apiKeys: (_id: number | string, _params: { page?: number; page_size?: number; keyword?: string; status?: string }) =>
    Promise.resolve({ list: [], total: 0, page: 1, page_size: 20 }),
  disableApiKey: (_id: number | string, _apiKeyId: number | string) =>
    Promise.reject<void>(new Error('Go 未提供用户 API Key 禁用端点')),
  enableApiKey: (_id: number | string, _apiKeyId: number | string) =>
    Promise.reject<void>(new Error('Go 未提供用户 API Key 启用端点')),
  deleteApiKey: (_id: number | string, _apiKeyId: number | string) =>
    Promise.reject<void>(new Error('Go 未提供用户 API Key 删除端点')),
};
