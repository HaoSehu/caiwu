import type { ReactNode } from 'react'
import { Navigate, useLocation } from 'react-router'
import { useAuth } from './useAuth'
import type { PermissionCode } from './useAuth'

/**
 * 受保护路由的统一守卫。
 *
 * **设计取舍（重要）**：
 *
 * 这里**不判断 token 是否过期**，只看「本地有没有 token」。理由：
 *
 *   1. 在 render 期间调用 `Date.now()` 违反 React 纯度规则；
 *      用 effect + setState 追踪又会引入「首帧误判」与额外渲染。
 *   2. **过期本来就该由后端判定**——token 过期时后端返回 401，
 *      `api/client.ts` 的 `handle()` 会清会话，下次渲染本守卫自然发现 `accessToken === null`
 *      并重定向。这条路径与「用户被禁用」「refresh 失败」完全一致，只有一处逻辑。
 *   3. 前端若自行判过期，反而可能与后端时钟不一致（客户端时钟可被篡改/漂移），
 *      造成「token 还有效却被踢」或「已失效却放行」。
 *
 * 因此守卫只回答一个问题：**本地有没有 token**。
 * 有效期由服务端裁决，这是唯一的真源。
 */
export function RequireAuth({ children }: { children: ReactNode }) {
  const accessToken = useAuth((s) => s.accessToken)
  const location = useLocation()

  if (!accessToken) {
    // 记住来源，登录后跳回；用 state 而非 query，避免 URL 泄漏路径
    return <Navigate to="/login" replace state={{ from: location.pathname }} />
  }
  return <>{children}</>
}

/**
 * 按钮/区块级的权限守卫。
 *
 * 用法：`<Can code="billing.invoice.pay">…</Can>`
 *
 * **注意**：这只是 UI 层的隐藏，真正的鉴权在后端。
 * 前端隐藏按钮是体验优化，不是安全边界。
 */
export function Can({
  code,
  children,
  fallback = null,
}: {
  code: PermissionCode
  children: ReactNode
  fallback?: ReactNode
}) {
  const allowed = useAuth((s) => s.permissions.has(code))
  return <>{allowed ? children : fallback}</>
}
