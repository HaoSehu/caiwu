import { createElement } from 'react'
import type { ReactElement } from 'react'
import type { RouteObject } from 'react-router'

import { Can } from '@/shared/auth/RequireAuth'

import { AccountHomePage } from './pages/AccountHomePage'
import { ProfileEditPage } from './pages/ProfileEditPage'
import { SecuritySettingsPage } from './pages/SecuritySettingsPage'

/**
 * 账户域路由定义。
 *
 * **只定义、不自建 Router**：由主 `router.tsx` 统一挂到受保护布局
 * （`<RequireAuth><AppLayout /></RequireAuth>`）的 `children` 下。
 * 接入方式是把原来的占位路由：
 *
 * ```tsx
 * { path: 'account', element: <RoutePlaceholder title="账户" /> },
 * ```
 *
 * 替换为一行展开（`...accountRoutes,`）。路径写全（`account`，而不是 `''`），
 * 挂载方不需要依赖「父路径恰好是 /account」这种隐含前提。
 *
 * 本文件是 `.ts`（本批次约定路由文件名），因此 JSX 用 `createElement` 表达，
 * 与 `features/services`、`features/settings`、`features/support` 的写法一致。
 *
 * 路径设计：
 *   - `/account`            账户首页（余额概览 + 最近流水 + 资料概览）
 *   - `/account/profile`    资料编辑
 *   - `/account/security`   安全设置（改密码 / 换绑手机 / 换绑邮箱）
 *
 * 权限：
 *   - 首页/资料编辑：不设前端门禁。资料与余额是账户的基础视图，
 *     client 侧权限集里对应的码（`identity.profile.view` /
 *     `finance.account.view`）在登录时基本必然授予；若真的缺失，
 *     后端返回 403，页面用错误横幅明确说明——不拿权限码猜测可见性。
 *   - 安全设置：`identity.security.manage`（换绑、改密是安全操作）。
 *     前端隐藏只是体验优化，真正的边界在后端。
 */

/** 无权限说明页（比白屏或裸 403 更清楚）。 */
function NoPermission({ what = '该功能' }: { what?: string }): ReactElement {
  return createElement(
    'div',
    { style: { background: '#fff', border: '1px solid var(--color-border-2)', padding: 24 } },
    createElement('h2', { style: { margin: 0, fontSize: 16, fontWeight: 500 } }, '无权限'),
    createElement(
      'p',
      { style: { margin: '8px 0 0', color: 'var(--color-text-2)' } },
      `当前账户没有${what}的权限，请联系账户管理员。`,
    ),
  )
}

/** 受保护布局的子路由。 */
export const accountRoutes: RouteObject[] = [
  { path: 'account', element: createElement(AccountHomePage) },
  { path: 'account/profile', element: createElement(ProfileEditPage) },
  {
    path: 'account/security',
    element: createElement(Can, {
      code: 'identity.security.manage',
      fallback: createElement(NoPermission, { what: '管理账户安全设置' }),
      children: createElement(SecuritySettingsPage),
    }),
  },
]
