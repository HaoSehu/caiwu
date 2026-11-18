import { getJSON, postJSON } from '@/api/client'
import type { Page } from '@/api/client'

/**
 * notification 域的管理端 API 层。
 *
 * 字段以 `internal/notification/http.go` 的 `templateDTO` / `deliveryDTO`
 * 为**唯一真源**：这里只声明响应形状，绝不臆造后端没有的字段。
 *
 * 两条硬约束：
 *   1. ID 是字符串——后端把 uint64 序列化成 string（避免 JS 53 位精度丢失）。
 *      本层与页面都不得 `Number(id)` / `parseInt(id)`。
 *   2. 投递记录的 `payload` 在库里是密文（`PayloadEncrypted`），handler 的
 *      `deliveryDTO` **刻意不映射**它（见 http.go「响应 DTO 与映射」注释）。
 *      若某天响应里出现 payload* 字段，那是后端泄露密文的 bug：不要展示，
 *      交由后端修复；本层也不会为它声明类型。
 */

const TEMPLATES_PATH = '/api/v1/admin/notification/templates'
const DELIVERIES_PATH = '/api/v1/admin/notification/deliveries'

// ── 枚举与类型守卫 ──────────────────────────────────────────────────────
//
// 后端枚举是 string 的别名，JSON 里没有额外约束；因此响应 DTO 里保留
// `string`，只有经过守卫收窄后才参与标签映射——避免把后端未来新增的取值
// 显示成空白，也避免前端 `as Channel` 这类不校验的断言。

const CHANNELS = ['email', 'sms', 'message'] as const
/** 发送渠道（与 Go 端 `Channel` 同值）。 */
export type Channel = (typeof CHANNELS)[number]

/** 渠道守卫：只认后端确实会返回的三个值。 */
export function isChannel(value: unknown): value is Channel {
  return CHANNELS.some((c) => c === value)
}

const AUDIENCES = ['user', 'customer', 'admin'] as const
/** 模板受众（与 Go 端 `Audience` 同值）。 */
export type Audience = (typeof AUDIENCES)[number]

/** 受众守卫。 */
export function isAudience(value: unknown): value is Audience {
  return AUDIENCES.some((a) => a === value)
}

const DELIVERY_STATUSES = [
  'pending',
  'processing',
  'accepted',
  'delivered',
  'failed',
  'unknown',
] as const
/** 投递状态（与 Go 端 `DeliveryStatus` 同值）。 */
export type DeliveryStatus = (typeof DELIVERY_STATUSES)[number]

/** 投递状态守卫。 */
export function isDeliveryStatus(value: unknown): value is DeliveryStatus {
  return DELIVERY_STATUSES.some((s) => s === value)
}

// ── 展示文案 ────────────────────────────────────────────────────────────
//
// 文案与枚举放在同一处：模板页与投递页都要显示渠道，两页各写一份必然漂移。
// 未知取值原样回显（见各 Label 函数的兜底分支），不静默吞掉。

const CHANNEL_LABELS: Record<Channel, string> = {
  email: '邮件',
  sms: '短信',
  message: '站内信',
}

/** 渠道的展示文案；未知取值原样返回，便于发现后端新枚举未同步。 */
export function channelLabel(channel: string): string {
  return isChannel(channel) ? CHANNEL_LABELS[channel] : channel
}

const AUDIENCE_LABELS: Record<Audience, string> = {
  user: '会员',
  customer: '客户',
  admin: '管理员',
}

/** 受众的展示文案。 */
export function audienceLabel(audience: string): string {
  return isAudience(audience) ? AUDIENCE_LABELS[audience] : audience
}

const STATUS_LABELS: Record<DeliveryStatus, string> = {
  pending: '待投递',
  processing: '投递中',
  accepted: '渠道已受理',
  delivered: '已送达',
  failed: '失败',
  unknown: '结果未知',
}

/** 投递状态的展示文案。 */
export function deliveryStatusLabel(status: string): string {
  return isDeliveryStatus(status) ? STATUS_LABELS[status] : status
}

const STATUS_COLORS: Record<DeliveryStatus, string> = {
  pending: 'orange',
  processing: 'arcoblue',
  accepted: 'blue',
  delivered: 'green',
  failed: 'red',
  // unknown 是终态但结果不可判定，用灰色表示「需要人工看」而不是「失败」
  unknown: 'gray',
}

/** 投递状态的 Tag 颜色；未知取值给灰色，保证不渲染出无样式 Tag。 */
export function deliveryStatusColor(status: string): string {
  return isDeliveryStatus(status) ? STATUS_COLORS[status] : 'gray'
}

/** 投递状态筛选项（顺序与状态机一致，便于运营按流程找）。 */
export const DELIVERY_STATUS_OPTIONS: { value: DeliveryStatus; label: string }[] =
  DELIVERY_STATUSES.map((status) => ({ value: status, label: STATUS_LABELS[status] }))

// ── 响应 DTO ────────────────────────────────────────────────────────────

/**
 * 模板（`templateDTO`）。
 *
 * 只读字段原样保留：`subject` / `scene_code` / `description` 后端会把空串
 * 渲染成 null，所以类型是 `string | null` 而非可选字段——「缺失」与「空」
 * 在这里有区别。
 */
export interface TemplateDTO {
  /** uint64 → string */
  id: string
  channel: string
  code: string
  name: string
  description: string | null
  audience: string
  scene_code: string | null
  subject: string | null
  content: string
  variables: string[]
  provider_variables: Record<string, string>
  provider_template_id: string | null
  enabled: boolean
  custom: boolean
  sort_order: number
}

/**
 * 投递记录（`deliveryDTO`）。
 *
 * **响应里不存在 payload**（密文红线）；若后端哪天加上来，也不在本类型中
 * 声明，页面自然不会渲染。
 */
export interface DeliveryDTO {
  /** uint64 → string */
  id: string
  /** uint64 → string */
  recipient_id: string
  request_key: string
  channel: string
  /** 渠道的中文名（后端给出，可能为空串） */
  channel_name: string
  status: string
  attempts: number
  /** RFC 3339；零值时间表示「未排期」，由页面判定 */
  next_attempt_at: string
  queue_after: string
  error_code: string | null
  created_at: string
  updated_at: string
}

// ── 查询参数 ────────────────────────────────────────────────────────────

/** 模板列表查询条件（page / page_size 必填，其余为可选过滤）。 */
export interface TemplateListQuery {
  page: number
  page_size: number
  channel?: Channel
  audience?: Audience
}

/** 投递列表查询条件。 */
export interface DeliveryListQuery {
  page: number
  page_size: number
  status?: DeliveryStatus
}

// ── 请求函数 ────────────────────────────────────────────────────────────

/**
 * 拉取模板列表。
 *
 * `enabled` / `scene_code` 后端也支持，但管理页暂不提供这两个筛选；
 * 不传即不过滤，避免为了「参数完整」传一个用户没选过的值。
 */
export async function listTemplates(q: TemplateListQuery): Promise<Page<TemplateDTO>> {
  const params: Record<string, string | number> = {
    page: q.page,
    page_size: q.page_size,
  }
  // exactOptionalPropertyTypes 下不能给可选字段赋 undefined，逐个判断后写入
  if (q.channel !== undefined) params.channel = q.channel
  if (q.audience !== undefined) params.audience = q.audience

  return getJSON<Page<TemplateDTO>>(TEMPLATES_PATH, params)
}

/** 拉取投递记录列表。 */
export async function listDeliveries(q: DeliveryListQuery): Promise<Page<DeliveryDTO>> {
  const params: Record<string, string | number> = {
    page: q.page,
    page_size: q.page_size,
  }
  if (q.status !== undefined) params.status = q.status

  return getJSON<Page<DeliveryDTO>>(DELIVERIES_PATH, params)
}

/**
 * 人工重试一条失败的投递。
 *
 * 后端返回 202 + 当前任务快照（重试只是重新入队，此刻没有「已送达」的事实）。
 * 幂等由服务层保证：连点不会产生第二条投递，所以前端不做按钮级去重预算，
 * 只用 `isPending` 挡住同一行的重复提交。
 */
export async function retryDelivery(id: string): Promise<DeliveryDTO> {
  // ID 来自后端自增主键，理论上是纯数字；仍然 encode 一次，防止拼接出意外路径
  return postJSON<DeliveryDTO>(`${DELIVERIES_PATH}/${encodeURIComponent(id)}/retry`, {})
}
