import type { RouteObject } from 'react-router'
import { Navigate } from 'react-router'

import { AppLayout } from './shared/layout/AppLayout'
import { RequireAuth } from './shared/auth/RequireAuth'
import { LoginPage } from './features/auth/pages/LoginPage'
import { FinancePage } from './features/finance/pages/FinancePage'
import { accountRoutes } from './features/account/routes'
import { servicesRoutes } from './features/services/routes'
import { settingsRoutes } from './features/settings/routes'
import { supportRoutes } from './features/support/routes'

/**
 * 路由表。
 *
 * 结构约定（执行卡 §三）：
 *   - 受保护路由统一包在 `<RequireAuth>` 里，不逐页写鉴权
 *   - 页面按业务域放在 `features/<domain>/pages/`，路由只做拼装
 *   - 未匹配路径回首页，不显示 404 白屏
 *
 * **本批次只出骨架**：业务页面（account / finance / services / tickets / settings）
 * 由后续批次落到 `src/features/<domain>/pages/`，届时把下面的
 * `<RoutePlaceholder>` 换成真实页面即可，路由结构不变。
 *
 * `/login` 必须在受保护路由之外独立存在：缺少它时，`RequireAuth` 的
 * `Navigate to="/login"` 会落到通配路由 → 回 `/` → 再被 `RequireAuth`
 * 重定向，形成重定向环。
 */

export const routes: RouteObject[] = [
  { path: '/login', element: <LoginPage /> },
  {
    path: '/',
    element: (
      <RequireAuth>
        <AppLayout />
      </RequireAuth>
    ),
    children: [
      { index: true, element: <Navigate to="/account" replace /> },
      // 各域自带路由定义，此处只做拼装（避免 router.tsx 变成一个巨大的表）
      ...accountRoutes,
      { path: 'finance', element: <FinancePage /> },
      ...servicesRoutes,
      ...supportRoutes,
      ...settingsRoutes,
    ],
  },
  { path: '*', element: <Navigate to="/" replace /> },
]
