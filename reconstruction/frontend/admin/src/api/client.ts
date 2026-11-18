import { ApiError, toApiError } from './problem'
import { useAuth } from '@/shared/auth/useAuth'

/**
 * HTTP 客户端。
 *
 * 职责边界（刻意保持窄）：
 *   - 拼 URL、带 token、解析 problem+json、统一 401 处理
 *   - **不做**业务字段转换（那是各 feature 的 api 层职责）
 *   - **不做**缓存（TanStack Query 负责）
 */

/** 分页元数据（API-DESIGN §1.2）。 */
export interface PageMeta {
  page: number
  page_size: number
  total: number
  total_pages: number
}

/** 分页链接（API-DESIGN §1.2）。 */
export interface PageLinks {
  self: string
  next: string | null
  prev: string | null
}

/**
 * 列表响应信封：`data` + `meta` + `links`。
 *
 * **不是**旧的 `list/total/page/page_size` 平铺结构（那是被淘汰的形态）。
 * 见 `docs/API-DESIGN.md` §1.2 的「为何改」一节。
 */
export interface Page<T> {
  data: T[]
  meta: PageMeta
  links: PageLinks
}

function authHeader(): Record<string, string> {
  const token = useAuth.getState().accessToken
  return token ? { Authorization: `Bearer ${token}` } : {}
}

/**
 * 统一处理响应。
 *
 * 401 时清理本地会话并跳登录——但**不在这里直接改 location**，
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
  if (res.status === 204) {
    return undefined as T
  }
  return (await res.json()) as T
}

export async function getJSON<T>(path: string, params?: Record<string, string | number>): Promise<T> {
  const url = new URL(path, window.location.origin)
  if (params) {
    for (const [k, v] of Object.entries(params)) {
      url.searchParams.set(k, String(v))
    }
  }
  const res = await fetch(url, {
    method: 'GET',
    headers: { Accept: 'application/json', ...authHeader() },
    credentials: 'include', // refresh token 走 HttpOnly Cookie
  })
  return handle<T>(res)
}

export async function postJSON<T>(path: string, body: unknown): Promise<T> {
  const res = await fetch(new URL(path, window.location.origin), {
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

export { ApiError }
