/**
 * 工单域的对外契约类型。
 *
 * 来源：`api/openapi.yaml` 的 `Ticket` / `TicketReply` / `Attachment`
 * （与 `reconstruction/internal/gen/api.gen.go` 同源）。
 *
 * 后端约定（docs/API-DESIGN.md §1.1）：
 *   - ID 对外是**字符串**（避免 JS 精度问题），不要转 Number
 *   - 时间是 RFC 3339 带时区偏移的字符串，原样展示，不做本地时区换算
 *   - 本域没有金额字段；若将来加入（如付费工单），必须用 `_cents` 整数 + formatCents
 */

/**
 * 工单生命周期状态。
 *
 * 注意两处口径不完全一致：
 *   - OpenAPI 的 `TicketStatus` 枚举写的是 `open | pending | resolved | closed`；
 *   - `internal/ticket/model.go` 的领域状态是 `open | in_progress | resolved | closed`。
 *
 * 前端把两种写法都收进联合类型，目的是**不要在接口第一次联调时白屏**：
 * 未知状态按灰色标签原样展示（见 components/TicketBadges.tsx），不猜测语义。
 * 等契约收敛后删掉多余的那个。
 */
export type TicketStatus = 'open' | 'pending' | 'in_progress' | 'resolved' | 'closed'

export type TicketPriority = 'low' | 'normal' | 'high' | 'urgent'

export type TicketAuthorType = 'client' | 'staff' | 'system'

/** 工单附件（后端返回完整 URL，前端不做拼接）。 */
export interface TicketAttachment {
  id: string
  filename: string
  content_type: string
  size_bytes: number
  url: string
}

/** 工单（列表与详情共用同一视图）。 */
export interface Ticket {
  id: string
  ticket_no: string
  subject: string
  category?: string
  status: TicketStatus
  priority: TicketPriority
  content?: string
  service_id?: string | null
  attachments?: TicketAttachment[]
  reply_count?: number
  last_reply_at?: string | null
  created_at: string
  updated_at?: string
}

/** 工单回复。 */
export interface TicketReply {
  id: string
  ticket_id: string
  content: string
  author_type: TicketAuthorType
  author_name?: string
  internal?: boolean
  attachments?: TicketAttachment[]
  recalled_at?: string | null
  created_at: string
}

/**
 * 列表筛选器可选状态。
 *
 * 只放 OpenAPI 中 `GET /client/tickets` 的 `status` 参数枚举值——
 * 传枚举外的值后端会直接 422，所以这里不能跟着领域模型的 `in_progress` 走。
 */
export const FILTER_STATUSES: readonly TicketStatus[] = ['open', 'pending', 'resolved', 'closed']

/** 优先级展示顺序（低 → 紧急）。 */
export const TICKET_PRIORITIES: readonly TicketPriority[] = ['low', 'normal', 'high', 'urgent']
