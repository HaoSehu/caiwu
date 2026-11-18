import type { ReactNode } from 'react'
import { Tag } from '@arco-design/web-react'

import type { TicketAuthorType, TicketPriority, TicketStatus } from '../types'

/**
 * 工单的状态 / 优先级 / 作者标签。
 *
 * 集中在一处的原因：旧系统在三四个页面各写一份 `resolveXxxTheme`，
 * 新增一个状态时总有页面漏改，同一个状态在不同页显示成不同颜色。
 *
 * **未知值原样展示**：状态枚举在 OpenAPI（`open|pending|resolved|closed`）
 * 与领域模型（`open|in_progress|resolved|closed`）之间尚未收敛。前端不做猜测：
 * 遇到不认识的码用默认标签显示原始字符串——这样联调时能立刻看出后端发了什么，
 * 而不是显示成「未知」后再去翻日志。
 *
 * 查表刻意用 `Record<string, …>` 而不是 `Record<TicketStatus, …>`：后者在类型
 * 层面宣称「一定命中」，会让 `if (!meta)` 被判为死代码，而运行时后端完全可能
 * 发来枚举外的值（字段是 `string`，不是枚举）。
 */

const STATUS_META: Readonly<Record<string, { label: string; color: string }>> = {
  open: { label: '待处理', color: 'orange' },
  pending: { label: '处理中', color: 'arcoblue' },
  in_progress: { label: '处理中', color: 'arcoblue' },
  resolved: { label: '已解决', color: 'green' },
  closed: { label: '已关闭', color: 'gray' },
}

export function TicketStatusTag({ status }: { status: TicketStatus }): ReactNode {
  const meta = STATUS_META[status]
  if (!meta) {
    return <Tag>{status}</Tag>
  }
  return <Tag color={meta.color}>{meta.label}</Tag>
}

const PRIORITY_META: Readonly<Record<string, { label: string; color?: string }>> = {
  low: { label: '低' },
  normal: { label: '中' },
  high: { label: '高', color: 'orange' },
  urgent: { label: '紧急', color: 'red' },
}

export function TicketPriorityTag({ priority }: { priority: TicketPriority }): ReactNode {
  const meta = PRIORITY_META[priority]
  if (!meta) {
    return <Tag>{priority}</Tag>
  }
  if (!meta.color) {
    return <Tag>{meta.label}</Tag>
  }
  return <Tag color={meta.color}>{meta.label}</Tag>
}

/** 回复作者类型 → 展示名。 */
const AUTHOR_LABEL: Readonly<Record<string, string>> = {
  client: '我',
  staff: '客服',
  system: '系统',
}

/** 回复作者展示名：优先用后端给的 author_name，缺省回退到类型名。 */
export function authorLabel(authorType: TicketAuthorType, authorName?: string): string {
  const base = AUTHOR_LABEL[authorType] ?? authorType
  return authorName ? `${authorName}（${base}）` : base
}
