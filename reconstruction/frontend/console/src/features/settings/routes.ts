import { createElement } from 'react'
import type { ReactElement } from 'react'
import type { RouteObject } from 'react-router'
import { Navigate } from 'react-router'

import { Can } from '@/shared/auth/RequireAuth'

import { ApiKeysPage } from './pages/ApiKeysPage'
import { NotificationPreferencesPage } from './pages/NotificationPreferencesPage'
import { SettingsPage } from './pages/SettingsPage'

/**
 * 设置域路由定义。
 *
 * **只定义、不自建 Router**：由主 `router.tsx` 统一挂载。接入方式是把原来的
 * 占位路由：
 *
 * ```tsx
 * { path: 'settings', element: <RoutePlaceholder title="设置" /> },
 * ```
 *
 * 替换为一行展开：
 *
 * ```tsx
 * import { settingsRoutes } from './features/settings/routes'
 * ...
 * ...settingsRoutes,
 * ```
 *
 * 本文件是 `.ts`（不是 `.tsx`）：本批次约定路由文件名为 `routes.ts`，
 * 因此 JSX 用 `createElement` 表达，不改成 `.tsx`。
 *
 * 路径设计：
 *   - `/settings`                  → 重定向到 `/settings/notifications`（避免空壳页）
 *   - `/settings/notifications`     通知偏好
 *   - `/settings/api-keys`          API 密钥
 *
 * 权限：
 *   - 通知偏好：`notification.preference.view`（编辑另需 `.edit`；后端才是真边界）
 *   - API 密钥：client 侧权限集没有对应码，**不加前端门禁**——
 *     不拿未定义的权限码欺骗 UI（会导致「永远看不到」或「永远看得到」），
 *     由后端 403 裁决并在页面上渲染成错误横幅。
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

/** 受保护布局的子路由（相对路径 `settings`，挂载后即为 `/settings/*`）。 */
export const settingsRoutes: RouteObject[] = [
  {
    path: 'settings',
    element: createElement(SettingsPage),
    children: [
      {
        index: true,
        element: createElement(Navigate, { to: '/settings/notifications', replace: true }),
      },
      {
        path: 'notifications',
        element: createElement(Can, {
          code: 'notification.preference.view',
          fallback: createElement(NoPermission, { what: '查看通知偏好' }),
          children: createElement(NotificationPreferencesPage),
        }),
      },
      { path: 'api-keys', element: createElement(ApiKeysPage) },
    ],
  },
]
