import { getJSON, postJSON } from '@/api/client'
import type { Page } from '@/api/client'
import { toApiError } from '@/api/problem'
import { useAuth } from '@/shared/auth/useAuth'

/**
 * content 域（文章）的数据访问层。
 *
 * 契约真源是 `internal/content/http.go` 的 `adminArticleSummaryDTO` 与
 * `articleWriteRequest`，**不是** `api/openapi.yaml` 的 `ContentArticle`：
 * OpenAPI 把字段写成 `pinned` / `published_at` / `views`，与领域模型与迁移
 * （`is_pinned` / `publish_at` / `view_count`）已经漂移，照 OpenAPI 写会全部取不到值。
 *
 * 约定：
 *   - id 是字符串：后端把 uint64 序列化成 string，禁止 Number() 转换（>2^53 会丢精度）
 *   - 时间原样展示 RFC 3339（UTC），不做本地时区换算，避免与审计时间产生歧义
 *   - 本域没有金额字段
 */

/** 管理端列表页大小（docs/API-DESIGN.md §1.2：admin 20）。 */
export const LIST_PAGE_SIZE = 20

/** 内容类型：公告 / 帮助（两套独立导航）。 */
export type ArticleKind = 'notice' | 'help'

/** 发布状态机：草稿 → 已发布 → 已下线，已下线可再次发布。 */
export type ArticleStatus = 'draft' | 'published' | 'offline'

/** 管理端列表项（`adminArticleSummaryDTO`，继承公开摘要但不含正文）。 */
export interface AdminArticleSummary {
  id: string
  kind: ArticleKind
  category_id: string | null
  category_name: string | null
  title: string
  slug: string
  summary: string | null
  cover_image: string | null
  is_pinned: boolean
  is_recommended: boolean
  sort_order: number
  view_count: number
  publish_at: string | null
  created_at: string | null
  updated_at: string | null
  status: ArticleStatus
  last_published_at: string | null
  created_by: string | null
  updated_by: string | null
  operator: string | null
  remark: string | null
  deleted_at: string | null
}

/** 创建/修改/发布后的回包（`adminArticleDetailDTO`）。 */
export interface AdminArticleDetail extends AdminArticleSummary {
  content: string
  keywords: string | null
  require_reread_at: string | null
  trace_id: string | null
}

/**
 * 写请求体（`articleWriteRequest`）。
 *
 * **每个字段都必须显式发送**：PATCH 是全量替换，省略的可选标量按 null/false/0
 * 落库。少发一个字段不是「保持不变」，而是把它清空。
 */
export interface ArticleWriteBody {
  kind: ArticleKind
  category_id: string | null
  title: string
  slug: string
  summary: string | null
  content: string
  keywords: string | null
  cover_image: string | null
  is_pinned: boolean
  is_recommended: boolean
  sort_order: number
  publish_at: string | null
  require_reread_at: string | null
  operator: string | null
  remark: string | null
}

/** 列表查询条件；未设置的项不传（后端按「不过滤」处理）。 */
export interface ListArticlesParams {
  page: number
  pageSize?: number | undefined
  kind?: ArticleKind | undefined
  status?: ArticleStatus | undefined
  keyword?: string | undefined
  includeDeleted?: boolean | undefined
}

/**
 * 管理端文章列表（含草稿与已下线；includeDeleted 时含已软删行）。
 *
 * 排序由后端固定：置顶 → sort_order → publish_at 倒序 → id 倒序。
 */
export function listAdminArticles(params: ListArticlesParams): Promise<Page<AdminArticleSummary>> {
  const query: Record<string, string | number> = {
    page: params.page,
    page_size: params.pageSize ?? LIST_PAGE_SIZE,
  }
  if (params.kind !== undefined) query.kind = params.kind
  if (params.status !== undefined) query.status = params.status
  if (params.includeDeleted === true) query.include_deleted = 'true'
  if (params.keyword !== undefined && params.keyword !== '') query.q = params.keyword

  return getJSON<Page<AdminArticleSummary>>('/api/v1/admin/content/articles', query)
}

/**
 * 修改文章（PATCH）。
 *
 * 后端以「读到的当前状态」做 CAS 前置：并发下别人先发布/下线，本次保存会
 * 返回 422 而不是静默覆盖。
 */
export function updateArticle(id: string, body: ArticleWriteBody): Promise<AdminArticleDetail> {
  return patchJSON<AdminArticleDetail>(`/api/v1/admin/content/articles/${encodeURIComponent(id)}`, body)
}

/**
 * 发布文章。
 *
 * 不是幂等操作：每次发布都会刷新 publish_at，重复发布会被领域状态机拒绝（422）。
 * 因此调用方必须先让运营确认，不要做成「保存即发布」。
 */
export function publishArticle(id: string): Promise<AdminArticleDetail> {
  return postJSON<AdminArticleDetail>(
    `/api/v1/admin/content/articles/${encodeURIComponent(id)}/publish`,
    {},
  )
}

/**
 * PATCH 封装。
 *
 * `api/client.ts` 只导出了 GET/POST，而本批只允许改 content 域的文件，
 * 所以在域内补一份。接线阶段应迁回 client.ts 并删掉这里——两处并存只是
 * 过渡态，不是新约定（token 与 401 清理的行为与 client.ts 保持一致）。
 */
async function patchJSON<T>(path: string, body: unknown): Promise<T> {
  const token = useAuth.getState().accessToken
  const res = await fetch(new URL(path, window.location.origin), {
    method: 'PATCH',
    headers: {
      Accept: 'application/json',
      'Content-Type': 'application/json',
      ...(token === null ? {} : { Authorization: `Bearer ${token}` }),
    },
    credentials: 'include',
    body: JSON.stringify(body),
  })
  if (res.status === 401) {
    useAuth.getState().clear()
  }
  if (!res.ok) {
    throw await toApiError(res)
  }
  return (await res.json()) as T
}
