import { ApiError, getJSON, postJSON } from '@/api/client'
import type { Page } from '@/api/client'
import { toApiError } from '@/api/problem'
import { useAuth } from '@/shared/auth/useAuth'

import type { Ticket, TicketAttachment, TicketPriority, TicketReply, TicketStatus } from './types'

/**
 * 工单域的数据访问层。
 *
 * 只做三件事：拼路径、传参、把返回类型钉死。**不做**字段重命名或默认值填充——
 * 后端缺失字段时前端应如实呈现（如 `reply_count` 缺省按 0 展示由组件决定）。
 *
 * 路径全部是绝对路径，走 `/api/v1/client/*`。跨到 `/admin/*` 会被
 * `authz.RequireType` 拒绝（403），因此这里不提供管理端入口。
 */

/** 用户端列表页大小（docs/API-DESIGN.md §1.2：client 15 / admin 20）。 */
export const LIST_PAGE_SIZE = 15

/**
 * 回复分页大小。
 *
 * 比列表大得多：回复是「一段对话」，拆成 15 条一页会让人为了看上下文反复翻页。
 * 取 50（后端上限 100，见 API-DESIGN §1.2 `page_size` 1–100）。
 */
export const REPLIES_PAGE_SIZE = 50

/** 工单列表查询条件。 */
export interface ListTicketsParams {
  page: number
  /** 空串表示「全部状态」；不传该 query 参数 */
  status?: TicketStatus | ''
  /** 关键词；空串时不传 */
  q?: string
}

/** 工单列表。 */
export function listTickets(params: ListTicketsParams): Promise<Page<Ticket>> {
  const query: Record<string, string | number> = { page: params.page, page_size: LIST_PAGE_SIZE }
  if (params.status) query.status = params.status
  if (params.q) query.q = params.q
  return getJSON<Page<Ticket>>('/api/v1/client/tickets', query)
}

/** 工单详情。 */
export function getTicket(id: string): Promise<Ticket> {
  return getJSON<Ticket>(`/api/v1/client/tickets/${encodeURIComponent(id)}`)
}

/** 工单回复分页。 */
export function listTicketReplies(
  id: string,
  page: number,
): Promise<Page<TicketReply>> {
  return getJSON<Page<TicketReply>>(`/api/v1/client/tickets/${encodeURIComponent(id)}/replies`, {
    page,
    // 对话按时间正序阅读；具体排序由后端决定（API-DESIGN §1.2 默认 -created_at），
    // 前端只负责把一页一页拼起来，不自行重排——重排会让「翻页后的位置」不可预期
    page_size: REPLIES_PAGE_SIZE,
  })
}

/** 创建工单请求体（字段名与后端 JSON 一致）。 */
export interface CreateTicketBody {
  subject: string
  /** 受理分类（领域内叫 department，对外契约叫 category） */
  category: string
  content: string
  priority?: TicketPriority
  /** 关联服务（可选）；空值不传，后端按「不关联」处理 */
  service_id?: string
  attachment_ids?: readonly string[]
}

/** 创建工单。成功返回 201 + 新工单（列表页会据此跳详情）。 */
export function createTicket(body: CreateTicketBody): Promise<Ticket> {
  return postJSON<Ticket>('/api/v1/client/tickets', body)
}

/** 新增回复请求体。 */
export interface CreateReplyBody {
  content: string
  attachment_ids?: readonly string[]
}

/** 新增回复。回复成功后后端会把工单状态改回 `open`。 */
export function createTicketReply(id: string, body: CreateReplyBody): Promise<TicketReply> {
  return postJSON<TicketReply>(`/api/v1/client/tickets/${encodeURIComponent(id)}/replies`, body)
}

/**
 * 关闭工单（204 无返回体）。
 *
 * 返回类型用 `Promise<undefined>` 而不是 `Promise<void>`：`client.ts` 的
 * `postJSON<T>` 需要显式类型参数，而 lint 规则禁止把 `void` 当类型实参。
 * `undefined` 准确表达了「204 时 `handle()` 返回 undefined」这一事实。
 */
export function closeTicket(id: string): Promise<undefined> {
  return postJSON<undefined>(`/api/v1/client/tickets/${encodeURIComponent(id)}/close`, {})
}

/** 重开工单（204 无返回体）。语义同 `closeTicket`。 */
export function reopenTicket(id: string): Promise<undefined> {
  return postJSON<undefined>(`/api/v1/client/tickets/${encodeURIComponent(id)}/reopen`, {})
}

/**
 * 从 problem+json 中取出 `errors[]` 的字段 → 文案映射。
 *
 * 只用于把 422 的字段级错误回填到表单（Arco Form 的 `setFields`）。
 * 非 ApiError 或没有 `errors` 时返回空 Map，调用方据此决定是否回填。
 */
export function apiFieldErrors(error: unknown): ReadonlyMap<string, string> {
  const out = new Map<string, string>()
  if (!(error instanceof ApiError)) return out
  for (const item of error.problem.errors ?? []) {
    out.set(item.field, item.message)
  }
  return out
}

/** 附件单文件上限（OpenAPI：单文件 ≤ 5 MB）。 */
export const MAX_ATTACHMENT_BYTES = 5 * 1024 * 1024

/** 允许的图片类型（OpenAPI：仅 jpg/png/webp）。 */
export const ALLOWED_ATTACHMENT_TYPES: readonly string[] = ['image/jpeg', 'image/png', 'image/webp']

/** 单次提交的附件上限（OpenAPI：maxItems 10；领域侧对回复限制 9，取更严的 9）。 */
export const MAX_ATTACHMENTS = 9

/**
 * 上传响应 → `TicketAttachment` 的运行时校验。
 *
 * 为什么需要它：Arco 的 `UploadItem.response` 类型是 `object | undefined`，
 * 页面要从里面取附件 id。直接 `as` 会把「后端返回了别的东西」静默变成
 * `undefined.id` 崩溃；这里只在字段齐全时采信，否则认为该文件未成功上传。
 */
export function isTicketAttachment(value: unknown): value is TicketAttachment {
  if (typeof value !== 'object' || value === null) return false
  const v = value as Partial<Record<keyof TicketAttachment, unknown>>
  return (
    typeof v.id === 'string' &&
    typeof v.filename === 'string' &&
    typeof v.content_type === 'string' &&
    typeof v.size_bytes === 'number' &&
    typeof v.url === 'string'
  )
}

/**
 * 上传工单图片。
 *
 * 为什么不用 `api/client.ts` 的 postJSON：那条路径固定 `Content-Type: application/json`，
 * 而这里必须是 `multipart/form-data`（浏览器要自己带 boundary，不能手写）。
 * `client.ts` 本批次不可改，因此在域内单独实现，但**401 处理与 problem 解析
 * 与 client.ts 保持一致**：401 清会话、非 2xx 全部走 `ApiError`。
 */
export async function uploadTicketAttachment(file: File): Promise<TicketAttachment> {
  const form = new FormData()
  form.append('file', file)

  const token = useAuth.getState().accessToken
  const res = await fetch('/api/v1/client/tickets/attachments', {
    method: 'POST',
    headers: {
      Accept: 'application/json',
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
    },
    credentials: 'include',
    body: form,
  })

  if (!res.ok) {
    if (res.status === 401) {
      useAuth.getState().clear()
    }
    throw await toApiError(res)
  }
  return (await res.json()) as TicketAttachment
}
