/**
 * billing 域前端 API 层。
 *
 * 字段真源：`internal/billing/http.go` 的 `invoiceDTO`。
 * 这里**逐字**照抄 json tag，不做前端改名——改名会让「后端改了字段、
 * 前端静默显示空白」这类问题拖到线上才被发现。
 *
 * 两条账户级红线在本文件里也必须成立：
 *   1. 金额是 int64 整数分：守卫要求安全整数，展示交给 shared/format/money.ts
 *   2. ID 是字符串：后端把 uint64 序列化成 string（避免 JS 精度丢失），
 *      所以 `id` / `user_id` 等*永远是 string*，绝不能 `Number(...)` 后再用
 */
import { getJSON, postJSON } from '@/api/client'

/** 待退款队列（管理端）。后端不提供 page/total，只按 limit 截断。 */
const REQUIRING_REFUND_PATH = '/api/v1/admin/billing/invoices/requiring-refund'

/** 账单状态（`internal/billing/model.go` 的 InvoiceStatus）。 */
export const INVOICE_STATUSES = ['unpaid', 'paid', 'cancelled', 'refunded'] as const
export type InvoiceStatus = (typeof INVOICE_STATUSES)[number]

/**
 * 待退款处理状态（`internal/billing/model.go` 的 RequiresRefundState）。
 *
 * 比执行卡里列的五个值多一个 `offset`：后端真源里有「已手工冲抵」，
 * 前端漏掉它就会把正常数据判成未知状态。
 */
export const REFUND_STATES = [
  'none',
  'flagged',
  'in_progress',
  'resolved',
  'offset',
  'cleared',
] as const
export type RequiresRefundState = (typeof REFUND_STATES)[number]

/**
 * `invoiceDTO` 的前端镜像。
 *
 * 金额一律是整数分；`*_at` 是 RFC3339 字符串或 null（后端用指针表达「未发生」）。
 */
export interface InvoiceRow {
  id: string
  invoice_no: string
  user_id: string
  order_id: string | null
  origin_invoice_id: string | null
  product_id: string | null
  type: string
  status: InvoiceStatus
  currency: string
  billing_cycle: string
  quantity: number
  /** 目录价（未扣优惠）——展示时不要用它代替应付 */
  amount_cents: number
  discount_cents: number
  member_discount_cents: number
  /** 应付（已扣优惠），恒等于 amount - discount - member_discount */
  payable_cents: number
  /** 已付（资金事实上收到多少） */
  paid_cents: number
  /** 已退累计；可退上限 = paid_cents - refund_cents */
  refund_cents: number
  /** 派生状态（0 < paid < payable），后端不落库 */
  partially_paid: boolean
  due_at: string | null
  paid_at: string | null
  cancelled_at: string | null
  fulfillment_pending: boolean
  /** 审计痕迹：曾打标即为 true，后端永不复位 */
  requires_refund: boolean
  requires_refund_state: RequiresRefundState
  created_at: string
  updated_at: string
}

// ── 运行时守卫 ──────────────────────────────────────────────────────────
//
// `getJSON<InvoiceRow[]>` 只是编译期承诺；响应来自网络，必须真正校验。
// 校验失败的记录直接报错而不是「尽量渲染」：金额字段若不是安全整数，
// formatCents 会抛 RangeError，那时错误点离真正原因已经很远了。

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isNullableString(value: unknown): value is string | null {
  return value === null || typeof value === 'string'
}

/** 整数分必须是安全整数：超出 2^53 分的数据无法被前端的整数运算正确展示。 */
function isSafeInt(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value)
}

function isBool(value: unknown): value is boolean {
  return typeof value === 'boolean'
}

function isOneOf<T extends string>(value: unknown, allowed: readonly T[]): value is T {
  return typeof value === 'string' && allowed.some((item) => item === value)
}

/** 供筛选控件把 Arco 回传的 `unknown` 收窄成合法状态值。 */
export function isInvoiceStatus(value: unknown): value is InvoiceStatus {
  return isOneOf(value, INVOICE_STATUSES)
}

function isInvoiceRow(value: unknown): value is InvoiceRow {
  if (!isRecord(value)) return false
  return (
    typeof value.id === 'string' &&
    typeof value.invoice_no === 'string' &&
    typeof value.user_id === 'string' &&
    isNullableString(value.order_id) &&
    isNullableString(value.origin_invoice_id) &&
    isNullableString(value.product_id) &&
    typeof value.type === 'string' &&
    isOneOf(value.status, INVOICE_STATUSES) &&
    typeof value.currency === 'string' &&
    typeof value.billing_cycle === 'string' &&
    isSafeInt(value.quantity) &&
    isSafeInt(value.amount_cents) &&
    isSafeInt(value.discount_cents) &&
    isSafeInt(value.member_discount_cents) &&
    isSafeInt(value.payable_cents) &&
    isSafeInt(value.paid_cents) &&
    isSafeInt(value.refund_cents) &&
    isBool(value.partially_paid) &&
    isNullableString(value.due_at) &&
    isNullableString(value.paid_at) &&
    isNullableString(value.cancelled_at) &&
    isBool(value.fulfillment_pending) &&
    isBool(value.requires_refund) &&
    // 未知的退款状态不静默放过：那会把后端新增的生命周期状态伪装成「正常」
    isOneOf(value.requires_refund_state, REFUND_STATES) &&
    typeof value.created_at === 'string' &&
    typeof value.updated_at === 'string'
  )
}

function isInvoiceRowList(value: unknown): value is InvoiceRow[] {
  return Array.isArray(value) && value.every(isInvoiceRow)
}

/**
 * 解析 `{"data": [...]}`。
 *
 * 该接口**故意**没有 meta/links：服务层不返回 total，伪造一个会让运营
 * 误判积压量（见 `internal/billing/http.go` 的 listRequiringRefund 注释）。
 * 因此这里只认 data 数组，任何 meta 都不看。
 */
function toInvoiceRows(raw: unknown): InvoiceRow[] {
  if (!isRecord(raw)) {
    throw new Error('待退款账单响应不是 JSON 对象')
  }
  const data: unknown = raw.data
  if (!isInvoiceRowList(data)) {
    throw new Error('待退款账单响应的 data 不是合法的账单数组')
  }
  return data
}

// ── 查询与命令 ──────────────────────────────────────────────────────────

/**
 * 拉取待退款队列（`requires_refund_state = 'flagged'`）。
 *
 * @param limit 单次拉取上限，后端合法范围 1..100，越界会被静默归一到 50
 */
export async function listRequiringRefundInvoices(limit: number): Promise<InvoiceRow[]> {
  const raw = await getJSON<unknown>(REQUIRING_REFUND_PATH, { limit })
  return toInvoiceRows(raw)
}

/**
 * 认领待退款账单（flagged → in_progress）。
 *
 * 认领是服务端的 CAS，本身幂等且并发安全：两人同时点，后到者收到 409。
 * 因此这里**不需要** Idempotency-Key（那是资金类写操作的约束）。
 */
export async function claimRefundInvoice(invoiceId: string): Promise<void> {
  // 后端回 204 无响应体：用 undefined 而不是 void（void 不能作泛型实参）
  await postJSON<undefined>(
    `/api/v1/admin/billing/invoices/${encodeURIComponent(invoiceId)}/refund-claim`,
    {},
  )
}
