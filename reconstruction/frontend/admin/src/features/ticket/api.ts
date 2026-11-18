import { getJSON, postJSON } from '@/api/client'
import type { Page } from '@/api/client'

/**
 * 工单域的数据访问层。
 *
 * 契约真源：internal/ticket/http.go（ticketDTO / assignRequest / transitionRequest）。
 * 这里**只做**「请求拼装 + DTO 声明」，不复制后端的业务校验：
 * 状态机边集、角色权限、关闭来源都由服务层裁决，前端提前拦截只会让两处规则漂移。
 *
 * 两处容易写错的地方：
 *   - ID 一律是 **string**（后端 formatID 把 uint64 序列化成字符串，避免 JS 精度丢失）
 *   - 工单没有金额列；若将来加赔付字段，同样走 shared/format/money.ts 的整数分
 */

/** 后端允许的状态名（ticket.Status.String()）。 */
export type TicketStatus = 'open' | 'in_progress' | 'resolved' | 'closed'

/** 后端允许的优先级名。 */
export type TicketPriority = 'low' | 'medium' | 'high' | 'urgent'

/**
 * 列表行（对应 ticketDTO）。
 *
 * status / priority 刻意声明为 string 而不是联合类型：后端对历史脏行会输出
 * `status(7)` 这类未知值（domain Status.String() 的兜底分支）。若这里写成联合
 * 类型，展示层就会被迫断言「一定是已知值」，脏行会渲染成空白而不是可诊断的原文。
 */
export interface TicketRow {
  id: string
  user_id: string
  department: string
  subject: string
  priority: string
  status: string
  service_id: string | null
  assignee_id: string | null
  close_reason: string | null
  /** RFC 3339（UTC）；历史行可能为 null */
  created_at: string | null
  updated_at: string | null
}

/** 列表查询参数（服务端支持 page / page_size / status / user_id）。 */
export interface TicketListParams {
  page: number
  page_size: number
  status?: TicketStatus
}

/** 拉取管理端工单列表（跨用户）。 */
export function fetchTickets(params: TicketListParams): Promise<Page<TicketRow>> {
  // 条件拼参而不是传 undefined：getJSON 会把 undefined 序列化成字符串 "undefined"
  const query: Record<string, string | number> = {
    page: params.page,
    page_size: params.page_size,
  }
  if (params.status !== undefined) {
    query.status = params.status
  }
  return getJSON<Page<TicketRow>>('/api/v1/admin/tickets', query)
}

/**
 * 指派工单。
 *
 * assignee_id 必须是**字符串**：后端 assignRequest.AssigneeID 是 string，
 * 传 number 会在 DecodeJSON 阶段报「字段类型不匹配」。
 * 指派到 open 工单时后端会顺带推进到 in_progress，前端不需要再调 transition。
 */
export function assignTicket(ticketId: string, assigneeId: string): Promise<void> {
  // 后端成功返回 204（httpx.NoContent），client.handle 对其返回 undefined
  return postJSON<undefined>(
    `/api/v1/admin/tickets/${encodeURIComponent(ticketId)}/assign`,
    { assignee_id: assigneeId },
  )
}

/**
 * 推进工单状态。
 *
 * **请求体只有 status，不带 close_reason**：
 *   1. 后端 transitionRequest 只有 `status` 一个字段，且 DecodeJSON 开了
 *      DisallowUnknownFields——多传 close_reason 会直接 422「包含未知字段」；
 *   2. 关闭来源是审计字段，由服务端按操作人身份映射成 admin/client/auto
 *      （model.closeReasonForRole），前端自选等于给了伪造入口。
 *
 * 合法的目标状态由后端状态机裁决（逐级前进，或任意未关闭态直接关闭）。
 */
export function transitionTicket(ticketId: string, to: TicketStatus): Promise<void> {
  // 同上：204 无响应体
  return postJSON<undefined>(
    `/api/v1/admin/tickets/${encodeURIComponent(ticketId)}/transition`,
    { status: to },
  )
}

/** 状态中文名。未知编码原样返回，方便运维在页面上定位脏数据。 */
export function statusLabel(status: string): string {
  switch (status) {
    case 'open':
      return '待处理'
    case 'in_progress':
      return '处理中'
    case 'resolved':
      return '已解决'
    case 'closed':
      return '已关闭'
    default:
      return status
  }
}

/** 状态对应的 Arco Tag 颜色（平实管理端：只用语义色，不自定义主题）。 */
export function statusColor(status: string): string {
  switch (status) {
    case 'open':
      return 'blue'
    case 'in_progress':
      return 'orange'
    case 'resolved':
      return 'green'
    case 'closed':
      return 'gray'
    default:
      return 'gray'
  }
}

/** 优先级中文名。 */
export function priorityLabel(priority: string): string {
  switch (priority) {
    case 'low':
      return '低'
    case 'medium':
      return '中'
    case 'high':
      return '高'
    case 'urgent':
      return '紧急'
    default:
      return priority
  }
}

/** 优先级颜色：紧急/高需要一眼看见，其余保持中性。 */
export function priorityColor(priority: string): string {
  switch (priority) {
    case 'urgent':
      return 'red'
    case 'high':
      return 'orangered'
    case 'medium':
      return 'blue'
    case 'low':
      return 'gray'
    default:
      return 'gray'
  }
}

/** 状态过滤器的取值（'all' 是前端哨兵，不发给后端）。 */
export const STATUS_FILTERS = ['all', 'open', 'in_progress', 'resolved', 'closed'] as const
export type StatusFilter = (typeof STATUS_FILTERS)[number]

/** 类型守卫：Select 的 onChange 给的是 unknown，收窄后才允许进入查询参数。 */
export function isStatusFilter(value: string): value is StatusFilter {
  return (STATUS_FILTERS as readonly string[]).includes(value)
}

/** 类型守卫：校验任意字符串是否为后端已知状态。 */
export function isTicketStatus(value: string): value is TicketStatus {
  return value === 'open' || value === 'in_progress' || value === 'resolved' || value === 'closed'
}

/**
 * 当前状态下允许的目标状态。
 *
 * 这是 model.Status.CanTransitionTo 的前端镜像，**只用于禁用无意义的按钮**，
 * 不作为安全边界——真正的拒绝在后端。镜像漏掉一条边最多是少一个按钮，
 * 多写一条边则会被后端 422 打回，不会造成非法写入。
 */
export function allowedTransitions(current: string): TicketStatus[] {
  switch (current) {
    case 'open':
      return ['in_progress', 'closed']
    case 'in_progress':
      return ['resolved', 'closed']
    case 'resolved':
      return ['closed']
    default:
      // closed 是终态；未知编码同样不给操作，避免把脏行推到更脏的状态
      return []
  }
}
