import { create } from 'zustand'

/**
 * 登录态与权限。
 *
 * 只存**客户端需要的**信息：access token、过期时刻、权限码。
 * 不存用户资料（那些走 TanStack Query 缓存），避免两处数据不一致。
 *
 * Token 存放位置：
 *   - access token 放内存（本 store）+ sessionStorage（刷新页面不丢）
 *   - **refresh token 由后端下发 HttpOnly Cookie**，前端读不到也不需要读
 *     （见 docs/design/p1/SSO-SESSION-REVOKE.md）
 */

/** 权限码，与后端 `IDN_FORBIDDEN` 的权限模型一致。 */
export type PermissionCode = string

interface AuthState {
  /** access token；null 表示未登录 */
  accessToken: string | null
  /** 过期时刻（epoch ms）；用于主动刷新判断 */
  expiresAt: number | null
  /** 权限码集合 */
  permissions: ReadonlySet<PermissionCode>

  /** 登录成功后写入 */
  setSession: (token: string, expiresAt: number, permissions: readonly string[]) => void
  /** 登出（本地清理；服务端吊销由后端接口负责） */
  clear: () => void
  /** 是否持有某个权限码 */
  can: (code: PermissionCode) => boolean
}

const SS_KEY = 'caiwu.admin.session'

/** 从 sessionStorage 恢复（刷新页面不丢登录态）。 */
function restore(): Pick<AuthState, 'accessToken' | 'expiresAt' | 'permissions'> {
  try {
    const raw = sessionStorage.getItem(SS_KEY)
    if (!raw) return { accessToken: null, expiresAt: null, permissions: new Set() }
    const parsed = JSON.parse(raw) as {
      token?: unknown
      exp?: unknown
      perms?: unknown
    }
    if (typeof parsed.token !== 'string' || typeof parsed.exp !== 'number') {
      return { accessToken: null, expiresAt: null, permissions: new Set() }
    }
    // 已过期的 token 不恢复，避免发出必然 401 的请求
    if (parsed.exp <= Date.now()) {
      sessionStorage.removeItem(SS_KEY)
      return { accessToken: null, expiresAt: null, permissions: new Set() }
    }
    const perms = Array.isArray(parsed.perms)
      ? parsed.perms.filter((p): p is string => typeof p === 'string')
      : []
    return { accessToken: parsed.token, expiresAt: parsed.exp, permissions: new Set(perms) }
  } catch {
    // sessionStorage 不可用（隐私模式/被禁用）→ 当作未登录，功能降级但不崩
    return { accessToken: null, expiresAt: null, permissions: new Set() }
  }
}

export const useAuth = create<AuthState>((set, get) => ({
  ...restore(),

  setSession: (token, expiresAt, permissions) => {
    const perms = new Set(permissions)
    try {
      sessionStorage.setItem(
        SS_KEY,
        JSON.stringify({ token, exp: expiresAt, perms: permissions }),
      )
    } catch {
      // 存不进去不影响本次会话使用（内存里已有）
    }
    set({ accessToken: token, expiresAt, permissions: perms })
  },

  clear: () => {
    try {
      sessionStorage.removeItem(SS_KEY)
    } catch {
      // 忽略
    }
    set({ accessToken: null, expiresAt: null, permissions: new Set() })
  },

  can: (code) => get().permissions.has(code),
}))
