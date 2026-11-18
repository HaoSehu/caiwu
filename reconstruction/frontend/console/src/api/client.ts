import { ApiError, toApiError } from './problem'
import { useAuth } from '@/shared/auth/useAuth'

/**
 * HTTP 客户端（用户中心）。
 *
 * 职责边界（刻意保持窄）：
 *   - 拼 URL、带 token、解析 problem+json、统一 401 处理
 *   - **不做**业务字段转换（那是各 feature 的 api 层职责）
 *   - **不做**缓存（TanStack Query 负责）
 *
 * 与后端的分段约定（docs/API-DESIGN.md §1.1）：
 *   用户中心只访问 `/api/v1/client/*`；`/api/v1/admin/*` 属于管理端，
 *   跨端调用会被 `authz.RequireType` 拒绝（403）。因此这里在类型层面
 *   就把前缀固化成常量，业务层只写相对路径（如 `'auth/me'`）。
 */

/** 用户中心 API 前缀。 */
export const CLIENT_API_PREFIX = '/api/v1/client/'

/** 分页元数据（docs/API-DESIGN.md §1.2：`data` 是数组，元数据独立）。 */
export interface PageMeta {
  page: number
  page_size: number
  total: number
  total_pages: number
}

/** 分页链接。 */
export interface PageLinks {
  self: string
  next: string | null
  prev: string | null
}

/** 列表响应信封：`data` + `meta` + `links`。 */
export interface Page<T> {
  data: T[]
  meta: PageMeta
  links: PageLinks
}

/** 查询参数：只接受标量，数组用逗号拼接由调用方负责。 */
export type QueryParams = Record<string, string | number | boolean | undefined>

function authHeader(): Record<string, string> {
  const token = useAuth.getState().accessToken
  return token ? { Authorization: `Bearer ${token}` } : {}
}

/** 相对路径 → 带 client 前缀的绝对路径（已是绝对路径则原样返回）。 */
function resolvePath(path: string): string {
  if (path.startsWith('/')) return path
  return CLIENT_API_PREFIX + path.replace(/^\//, '')
}

function buildURL(path: string, params?: QueryParams): URL {
  const url = new URL(resolvePath(path), window.location.origin)
  if (params) {
    for (const [k, v] of Object.entries(params)) {
      if (v === undefined) continue
      url.searchParams.set(k, String(v))
    }
  }
  return url
}

/**
 * 统一处理响应。
 *
 * 401 时清理本地会话——但**不在这里直接改 location**，
 * 而是由 RequireAuth 在下次渲染时发现 token 为空而重定向，
 * 避免在 fetch 里做导航导致 React 状态与浏览器历史不同步。
 */
async function handle<T>(res: Response): Promise<T> {
  if (res.status === 401) {
    useAuth.getState().clear()
    throw await toApiError(res)
  }
  if (!res.ok) {
    throw await toApiError(res)
  }
  // 204 无内容
  if (res.status === 204 || res.status === 202) {
    return undefined as T
  }
  return (await res.json()) as T
}

export async function getJSON<T>(path: string, params?: QueryParams): Promise<T> {
  const res = await fetch(buildURL(path, params), {
    method: 'GET',
    headers: { Accept: 'application/json', ...authHeader() },
    credentials: 'include', // refresh token 走 HttpOnly Cookie
  })
  return handle<T>(res)
}

export async function postJSON<T>(path: string, body: unknown): Promise<T> {
  const res = await fetch(buildURL(path), {
    method: 'POST',
    headers: {
      Accept: 'application/json',
      'Content-Type': 'application/json',
      ...authHeader(),
    },
    credentials: 'include',
    body: JSON.stringify(body),
  })
  return handle<T>(res)
}

export async function patchJSON<T>(path: string, body: unknown): Promise<T> {
  const res = await fetch(buildURL(path), {
    method: 'PATCH',
    headers: {
      Accept: 'application/json',
      'Content-Type': 'application/json',
      ...authHeader(),
    },
    credentials: 'include',
    body: JSON.stringify(body),
  })
  return handle<T>(res)
}

export async function putJSON<T>(path: string, body: unknown): Promise<T> {
  const res = await fetch(buildURL(path), {
    method: 'PUT',
    headers: {
      Accept: 'application/json',
      'Content-Type': 'application/json',
      ...authHeader(),
    },
    credentials: 'include',
    body: JSON.stringify(body),
  })
  return handle<T>(res)
}

export async function deleteJSON<T>(path: string): Promise<T> {
  const res = await fetch(buildURL(path), {
    method: 'DELETE',
    headers: { Accept: 'application/json', ...authHeader() },
    credentials: 'include',
  })
  return handle<T>(res)
}

export { ApiError }
