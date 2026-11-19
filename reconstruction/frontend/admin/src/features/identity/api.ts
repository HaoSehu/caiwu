/**
 * identity 域管理端 API 层。
 *
 * 字段真源是**后端 DTO**（不按 OpenAPI 手抄）：
 *   - `internal/identity/http.go` 的 `adminUserDTO`
 *   - `internal/identity/admin_ops.go` 的 `adminUserServiceDTO` / `adminVerificationDTO`
 *   - 余额摘要来自 `internal/finance/http.go` 的 `adminLedgerEntryDTO`
 *
 * 三条硬约束在本文件里逐条落地：
 *   1. **ID 一律 string**：后端把 uint64 序列化成字符串，`Number(id)` 会在
 *      id > 2^53 时静默丢精度，两个不同用户会指向同一行。
 *   2. **金额是整数分**：只做安全整数校验，展示交给 shared/format/money.ts。
 *   3. **证件号不虚构**：后端 `id_card_masked` 当前恒为 null（库里是密文，
 *      没有解密设施）。前端不猜、不推导，只如实显示「未提供」。
 */
import { ApiError, getJSON, postJSON } from '@/api/client'
import type { Page } from '@/api/client'

// ── 会员（adminUserDTO） ────────────────────────────────────────────────

/**
 * 会员视图的实名状态（后端 `verificationLabel`）。
 *
 * 取值是 none / pending / verified / failed / unknown：注意**不是**审核列表的
 * approved / rejected——两者语义相近但词汇不同（见 adminVerificationLabel），
 * 混用会让筛选和高亮匹配不上。
 */
export const USER_VERIFICATION_STATUSES = ['none', 'pending', 'verified', 'failed', 'unknown'] as const
export type UserVerificationStatus = (typeof USER_VERIFICATION_STATUSES)[number]

/** 账户状态（后端 `userStatusLabel`；脏数据输出 unknown）。 */
export const USER_STATUSES = ['active', 'disabled', 'unknown'] as const
export type UserStatus = (typeof USER_STATUSES)[number]

/**
 * 会员详情（`adminUserDTO`，列表与详情共用形状）。
 *
 * 详情比列表多 fill 的字段：real_name / verified_at / referral_* /
 * admin_note / promotion_ambassador_id / last_login_*。列表行这些字段是零值。
 *
 * **没有** email / balance_cents / id_card：前者属 PII 且无脱敏列，
 * 后者是密文不可回显，余额归 finance 域。
 */
export interface AdminUser {
  id: string
  account: string
  display_name: string
  phone_masked: string | null
  customer_type: string
  member_level_id: string | null
  verification_status: UserVerificationStatus
  verified: boolean
  status: UserStatus
  /** 累计消费（整数分） */
  total_sales_cents: number
  company: string
  /** 实名姓名（不是证件号） */
  real_name: string
  verified_at: string | null
  referral_code: string | null
  referrer_user_id: string | null
  /** 运营备注；仅详情路径填充 */
  admin_note: string | null
  /** 推广大使档位（marketing 域 ID）；仅详情路径填充 */
  promotion_ambassador_id: string | null
  last_login_at: string | null
  last_login_ip: string | null
  created_at: string
}

// ── 会员服务实例（adminUserServiceDTO） ─────────────────────────────────

/**
 * 服务状态过滤值（`internal/identity/admin_ops.go` 的白名单）。
 *
 * `expired` 是派生值（到期已过且未终止），其余与库内 0..4 一一对应。
 * 刻意不叫 `pending`：同一实例在客户端列表叫 provisioning，管理端叫 pending
 * 会让客服以为是两种状态。
 */
export const SERVICE_STATUSES = [
  'provisioning',
  'active',
  'suspended',
  'expired',
  'terminated',
  'failed',
] as const
export type ServiceStatus = (typeof SERVICE_STATUSES)[number]

/** 服务实例（管理端视图）。不含 provision_data（加密凭据）。 */
export interface AdminUserService {
  id: string
  product_id: string
  name: string
  domain: string
  billing_cycle: string
  /** 当前账期金额（整数分） */
  amount_cents: number
  /** 后端为稳定字符串；脏数据可能超出上述闭集，展示层按原值兜底 */
  status: string
  expires_at: string | null
  auto_renew: boolean
  suspended_reason: string | null
  created_at: string | null
}

/** 服务列表查询条件。`status` 缺省即不过滤。 */
export interface UserServiceListQuery {
  page: number
  pageSize: number
  status?: ServiceStatus | undefined
}

/** 供筛选控件把 Arco 回传的 `unknown` 收窄成合法服务状态值。 */
export function isServiceStatus(value: unknown): value is ServiceStatus {
  return isOneOf(value, SERVICE_STATUSES)
}

// ── 实名审核（adminVerificationDTO） ────────────────────────────────────

/**
 * 审核列表的状态词汇（后端 `adminVerificationLabel`）。
 *
 * 用 approved / rejected 而不是 verified / failed：这是 openapi
 * `adminListIdentityVerifications` 的枚举，也是后端 `status` 查询参数的取值。
 */
export const VERIFICATION_STATUSES = ['none', 'pending', 'approved', 'rejected', 'unknown'] as const
export type VerificationStatus = (typeof VERIFICATION_STATUSES)[number]

/**
 * 实名审核行。
 *
 * `id` 是**会员 ID**：实名状态挂在 identity_users 上，没有独立主键。
 * 因此 approve/reject 的路径参数直接用它。
 */
export interface AdminVerification {
  id: string
  display_name: string
  phone_masked: string | null
  real_name: string
  verification_status: VerificationStatus
  verification_message: string
  verified_at: string | null
  /** 当前恒为 null（证件号是密文，无解密设施） */
  id_card_masked: string | null
  created_at: string
}

/** 审核列表查询条件。`status` 缺省即「全部已提交记录」。 */
export interface VerificationListQuery {
  page: number
  pageSize: number
  status?: VerificationStatus | undefined
}

/** 审核列表允许按状态筛选的取值（none/unknown 不属于可查询队列）。 */
export const VERIFICATION_FILTERS = ['pending', 'approved', 'rejected'] as const
export type VerificationFilter = (typeof VERIFICATION_FILTERS)[number]

/**
 * 审核动作的说明长度上限。
 *
 * 后端 `maxVerificationMessage = 255`，按 rune 计（中文按字算）。前端用
 * `[...text].length` 计字符，不能用 `text.length`（UTF-16 码元），否则中文
 * 会被多算，用户可以输入的长度不足后端允许的一半。
 */
export const VERIFICATION_MESSAGE_MAX = 255

// ── 余额摘要（adminLedgerEntryDTO 的只读子集） ─────────────────────────

/**
 * 与用户有关的最新现金流水（用于推导余额摘要）。
 *
 * 管理端没有「按用户查账户」的端点（openapi 的
 * `/admin/identity/users/{id}/finance-account` 仍是 x-implemented: false），
 * 因此这里取 `/admin/finance/ledger` 的最新一条 cash 流水：
 * 台账 append-only，`balance_after_cents` 就是该笔之后的余额。
 * **只能用 cash 账户类型**：推荐奖励账户的余额语义不同，混在一起会显示成错的数。
 */
export interface LatestCashLedger {
  /** 变动后余额（整数分） */
  balance_after_cents: number
  currency: string
  created_at: string
}

// ── 运行时守卫 ──────────────────────────────────────────────────────────

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isNullableString(value: unknown): value is string | null {
  return value === null || typeof value === 'string'
}

/** 整数分必须是安全整数：超出 2^53 的数据无法被前端整数运算正确展示。 */
function isSafeInt(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value)
}

function isOneOf<T extends string>(value: unknown, allowed: readonly T[]): value is T {
  return typeof value === 'string' && allowed.some((item) => item === value)
}

function isAdminUser(value: unknown): value is AdminUser {
  if (!isRecord(value)) return false
  return (
    typeof value.id === 'string' &&
    typeof value.account === 'string' &&
    typeof value.display_name === 'string' &&
    isNullableString(value.phone_masked) &&
    typeof value.customer_type === 'string' &&
    isNullableString(value.member_level_id) &&
    isOneOf(value.verification_status, USER_VERIFICATION_STATUSES) &&
    typeof value.verified === 'boolean' &&
    isOneOf(value.status, USER_STATUSES) &&
    isSafeInt(value.total_sales_cents) &&
    typeof value.company === 'string' &&
    typeof value.real_name === 'string' &&
    isNullableString(value.verified_at) &&
    isNullableString(value.referral_code) &&
    isNullableString(value.referrer_user_id) &&
    isNullableString(value.admin_note) &&
    isNullableString(value.promotion_ambassador_id) &&
    isNullableString(value.last_login_at) &&
    isNullableString(value.last_login_ip) &&
    typeof value.created_at === 'string'
  )
}

function isAdminUserService(value: unknown): value is AdminUserService {
  if (!isRecord(value)) return false
  return (
    typeof value.id === 'string' &&
    typeof value.product_id === 'string' &&
    typeof value.name === 'string' &&
    typeof value.domain === 'string' &&
    typeof value.billing_cycle === 'string' &&
    isSafeInt(value.amount_cents) &&
    typeof value.status === 'string' &&
    isNullableString(value.expires_at) &&
    typeof value.auto_renew === 'boolean' &&
    isNullableString(value.suspended_reason) &&
    isNullableString(value.created_at)
  )
}

function isAdminVerification(value: unknown): value is AdminVerification {
  if (!isRecord(value)) return false
  return (
    typeof value.id === 'string' &&
    typeof value.display_name === 'string' &&
    isNullableString(value.phone_masked) &&
    typeof value.real_name === 'string' &&
    isOneOf(value.verification_status, VERIFICATION_STATUSES) &&
    typeof value.verification_message === 'string' &&
    isNullableString(value.verified_at) &&
    isNullableString(value.id_card_masked) &&
    typeof value.created_at === 'string'
  )
}

/**
 * 校验分页信封并逐行校验 `<T>`。
 *
 * `getJSON<Page<T>>` 只是编译期承诺；金额字段若拿到非安全整数，
 * formatCents 会在渲染时抛 RangeError，错误点离真正原因很远。这里提前报错。
 */
function toPage<T>(
  raw: unknown,
  isRow: (value: unknown) => value is T,
  what: string,
): Page<T> {
  if (!isRecord(raw)) {
    throw new Error(`${what}响应不是 JSON 对象`)
  }
  const data: unknown = raw.data
  const meta: unknown = raw.meta
  if (!Array.isArray(data) || !data.every(isRow)) {
    throw new Error(`${what}响应的 data 不是合法数组`)
  }
  if (
    !isRecord(meta) ||
    !isSafeInt(meta.page) ||
    !isSafeInt(meta.page_size) ||
    !isSafeInt(meta.total) ||
    !isSafeInt(meta.total_pages)
  ) {
    throw new Error(`${what}响应缺少合法的分页元数据`)
  }
  // links 只用于透传，不校验内部字段；后端保证存在
  const links = isRecord(raw.links) ? raw.links : { self: '', next: null, prev: null }
  return {
    data,
    meta: {
      page: meta.page,
      page_size: meta.page_size,
      total: meta.total,
      total_pages: meta.total_pages,
    },
    links: {
      self: typeof links.self === 'string' ? links.self : '',
      next: isNullableString(links.next) ? links.next : null,
      prev: isNullableString(links.prev) ? links.prev : null,
    },
  }
}

// ── 查询与命令 ──────────────────────────────────────────────────────────

/** 拉取会员列表（管理端）。 */
export async function listUsers(q: { page: number; pageSize: number }): Promise<Page<AdminUser>> {
  const raw = await getJSON<unknown>('/api/v1/admin/identity/users', {
    page: q.page,
    page_size: q.pageSize,
  })
  return toPage(raw, isAdminUser, '会员列表')
}

/** 拉取会员详情。`id` 是字符串形式的会员 ID。 */
export async function getUser(id: string): Promise<AdminUser> {
  const raw = await getJSON<unknown>(`/api/v1/admin/identity/users/${encodeURIComponent(id)}`)
  if (!isAdminUser(raw)) {
    throw new Error('会员详情响应字段不合法')
  }
  return raw
}

/**
 * 拉取某会员的服务实例。
 *
 * 后端先校验会员存在（不存在返回 404），所以空列表只代表「确实没有服务」。
 */
export async function listUserServices(
  id: string,
  q: UserServiceListQuery,
): Promise<Page<AdminUserService>> {
  const params: Record<string, string | number> = {
    page: q.page,
    page_size: q.pageSize,
  }
  if (q.status !== undefined) {
    params.status = q.status
  }
  const raw = await getJSON<unknown>(
    `/api/v1/admin/identity/users/${encodeURIComponent(id)}/services`,
    params,
  )
  return toPage(raw, isAdminUserService, '会员服务列表')
}

/** 拉取实名审核列表（只含「提交过实名」的记录）。 */
export async function listVerifications(
  q: VerificationListQuery,
): Promise<Page<AdminVerification>> {
  const params: Record<string, string | number> = {
    page: q.page,
    page_size: q.pageSize,
  }
  if (q.status !== undefined) {
    params.status = q.status
  }
  const raw = await getJSON<unknown>('/api/v1/admin/identity/verifications', params)
  return toPage(raw, isAdminVerification, '实名审核列表')
}

/**
 * 审核通过。
 *
 * `message` 可省略（后端落默认说明「审核通过」）。成功返回 204，没有响应体。
 * 只有 pending 能进入 verified；重复审核会被后端以 422 拒绝，前端不要吞掉。
 */
export async function approveVerification(id: string, message?: string): Promise<void> {
  const body = message !== undefined && message.trim() !== '' ? { message } : {}
  await postJSON<undefined>(
    `/api/v1/admin/identity/verifications/${encodeURIComponent(id)}/approve`,
    body,
  )
}

/**
 * 驳回实名。
 *
 * 原因**必填**：它会写进 verification_message 展示给用户，空原因等于让用户
 * 面对「被拒绝但不知道为什么」。前端的必填校验只是为了少一次往返，
 * 后端仍会独立校验（两处都不能省）。
 */
export async function rejectVerification(id: string, message: string): Promise<void> {
  await postJSON<undefined>(
    `/api/v1/admin/identity/verifications/${encodeURIComponent(id)}/reject`,
    { message },
  )
}

/**
 * 读取该会员最新一笔**现金**流水的余额。
 *
 * 返回 null 表示没有任何现金流水——此时余额**未知**，不能显示成 ¥0.00：
 * 账户缺失与余额为零是两种完全不同的状态（前者说明初始化链路有问题）。
 */
export async function getLatestCashLedger(userId: string): Promise<LatestCashLedger | null> {
  const raw = await getJSON<unknown>('/api/v1/admin/finance/ledger', {
    page: 1,
    page_size: 1,
    user_id: userId,
    account_type: 'cash',
  })
  if (!isRecord(raw)) {
    throw new Error('资金流水响应不是 JSON 对象')
  }
  const data: unknown = raw.data
  if (!Array.isArray(data)) {
    throw new Error('资金流水响应的 data 不是数组')
  }
  const first: unknown = data[0]
  // 空数组是合法结果（该用户没有现金流水），不是错误
  if (first === undefined) return null
  if (
    !isRecord(first) ||
    !isSafeInt(first.balance_after_cents) ||
    typeof first.currency !== 'string' ||
    typeof first.created_at !== 'string'
  ) {
    throw new Error('资金流水响应字段不合法')
  }
  return {
    balance_after_cents: first.balance_after_cents,
    currency: first.currency,
    created_at: first.created_at,
  }
}

// ── 最近订单（依赖：管理端订单列表尚未接线） ────────────────────────────

/**
 * 订单行。
 *
 * **字段来源是已存在的后端 DTO**：`internal/billing/http.go` 的 `orderDTO`
 * （订单的权威形状）。管理端的 `GET /api/v1/admin/billing/orders` 目前
 * `x-implemented: false`，路由表里也没有它——等它接线时返回的必然是同一份
 * 订单投影（AdminOrder = Order + 用户摘要），所以这里按 orderDTO 写死字段，
 * 不去抄 OpenAPI 的同名 schema（两者在 discount/paid 上并不一致）。
 *
 * 金额全是整数分；`*_cents` 缺失会让守卫直接报错，而不是显示 ¥0.00。
 */
export interface UserOrderRow {
  id: string
  order_no: string
  type: string
  status: string
  currency: string
  amount_cents: number
  /** 已付快照（不是资金真源） */
  paid_cents: number
  billing_cycle: string
  quantity: number
  service_id: string | null
  paid_at: string | null
  created_at: string
}

function isUserOrderRow(value: unknown): value is UserOrderRow {
  if (!isRecord(value)) return false
  return (
    typeof value.id === 'string' &&
    typeof value.order_no === 'string' &&
    typeof value.type === 'string' &&
    typeof value.status === 'string' &&
    typeof value.currency === 'string' &&
    isSafeInt(value.amount_cents) &&
    isSafeInt(value.paid_cents) &&
    typeof value.billing_cycle === 'string' &&
    isSafeInt(value.quantity) &&
    isNullableString(value.service_id) &&
    isNullableString(value.paid_at) &&
    typeof value.created_at === 'string'
  )
}

/** 订单列表依赖是否就绪（接口未接线时页面据此给出说明，而不是报一个费解的 404）。 */
export type UserOrdersResult =
  | { kind: 'ok'; page: Page<UserOrderRow> }
  | { kind: 'unavailable'; reason: string }

/**
 * 拉取该会员的最近订单。
 *
 * 接口未接线时后端会返回 404（路由不存在）或 405，这里把它们翻译成
 * `unavailable`，让页面显示「接口未就绪」而不是一条红色报错——那会让运营
 * 以为用户数据出了问题。其余错误（401/403/5xx）照常抛出。
 */
export async function listUserRecentOrders(
  userId: string,
  pageSize: number,
): Promise<UserOrdersResult> {
  let raw: unknown
  try {
    raw = await getJSON<unknown>('/api/v1/admin/billing/orders', {
      page: 1,
      page_size: pageSize,
      user_id: userId,
    })
  } catch (err) {
    // 只把「路由不存在/方法不允许」当成未就绪；鉴权与服务端故障必须暴露。
    // 用 ApiError 判型而不是 duck typing：client 的 handle() 对所有非 2xx 都抛它。
    if (err instanceof ApiError && (err.httpStatus === 404 || err.httpStatus === 405)) {
      return {
        kind: 'unavailable',
        reason: '管理端订单列表接口尚未接线（openapi: adminListOrders x-implemented=false）',
      }
    }
    throw err
  }
  return { kind: 'ok', page: toPage(raw, isUserOrderRow, '会员订单列表') }
}

// ── 展示辅助 ────────────────────────────────────────────────────────────

/** 计费周期 → 中文（未知值原样返回，避免新周期上线后显示空白）。 */
const CYCLE_LABELS: Record<string, string> = {
  monthly: '月付',
  quarterly: '季付',
  semiannually: '半年付',
  annually: '年付',
  biennially: '两年付',
  triennially: '三年付',
  onetime: '一次性',
}

export function cycleLabel(cycle: string): string {
  return CYCLE_LABELS[cycle] ?? cycle
}

/** 客户类型 → 中文。 */
const CUSTOMER_TYPE_LABELS: Record<string, string> = {
  personal: '个人',
  enterprise: '企业',
  channel: '渠道',
}

export function customerTypeLabel(customerType: string): string {
  return CUSTOMER_TYPE_LABELS[customerType] ?? customerType
}

/**
 * 证件号的**防御性**脱敏展示。
 *
 * 后端当前只会给 null（证件号是密文、没有解密设施），这个函数是为那一天准备
 * 的：一旦某个版本开始回传掩码值，或误传了长串，页面也只显示「前 6 后 4」。
 * 绝不原样渲染 18 位字符串——那可能是明文证件号，也可能是形似证号的密文。
 */
export function displayIdCard(raw: string | null): string {
  if (raw === null || raw.trim() === '') {
    return '未提供'
  }
  const value = raw.trim()
  // 已经足够短的值（如 138****5678 风格的短掩码）本身不含完整证件号，原样展示
  if (value.length <= 8) {
    return value
  }
  const head = value.slice(0, 6)
  const tail = value.slice(-4)
  return `${head}${'*'.repeat(value.length - 10)}${tail}`
}

/**
 * 按 rune（Unicode 码点）计字符数，与后端 `utf8.RuneCountInString` 口径一致。
 *
 * 不能用 `text.length`：那是 UTF-16 码元数，中文之外的代理对会被算成 2。
 * 也不用展开运算符：它对复杂 emoji 的分段口径与 Go 的 rune 不一致，
 * 这里只关心「码点个数」，显式按 `codePointAt` 前进最贴近后端。
 */
export function runeLength(text: string): number {
  let count = 0
  for (let i = 0; i < text.length; ) {
    const code = text.codePointAt(i)
    if (code === undefined) break
    count += 1
    // 码点 > 0xFFFF 时占用两个 UTF-16 码元
    i += code > 0xffff ? 2 : 1
  }
  return count
}
