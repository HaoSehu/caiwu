import { createElement } from 'react'
import type { ReactElement } from 'react'
import type { RouteObject } from 'react-router'

import { Can } from '@/shared/auth/RequireAuth'

import { ServiceDetailPage } from './pages/ServiceDetailPage'
import { ServiceListPage } from './pages/ServiceListPage'
import { ServiceRenewPage } from './pages/ServiceRenewPage'

/**
 * 服务域路由定义。
 *
 * **只定义、不自建 Router**：由主 `router.tsx` 统一挂载。接入方式是把原来的
 * 占位路由：
 *
 * ```tsx
 * { path: 'services', element: <RoutePlaceholder title="我的服务" /> },
 * ```
 *
 * 替换为一行展开：
 *
 * ```tsx
 * import { servicesRoutes } from './features/services/routes'
 * ...
 * ...servicesRoutes,
 * ```
 *
 * 本文件是 `.ts`（不是 `.tsx`）：本批次约定路由文件名为 `routes.ts`，
 * 因此 JSX 用 `createElement` 表达，不改成 `.tsx`。
 *
 * 路径用**平铺的同级路由**而不是嵌套 children：
 *   - `/services`                 服务列表（含分组概览）
 *   - `/services/:id`            服务详情（到期时间 + 续费入口 + 自动续费）
 *   - `/services/:id/renew`      续费页（报价 → 下单）
 *
 * 平铺的理由：三个页面互不嵌套、没有共享外壳，嵌套只会引入一层「无 element
 * 的布局路由」（依赖隐式 `<Outlet />`），读路由表时多一次推理。react-router
 * 对 `/services/:id/renew` 与 `/services/:id` 会按段数精确打分，静态段 `renew`
 * 优先，不存在互相抢匹配的问题。
 *
 * 权限：
 *   - 列表/详情：`serviceconsole.service.view`
 *   - 续费：`serviceconsole.service.renew`（前端只是隐藏入口，真正的边界在后端）
 *
 * 无权限时不白屏：给出明确的「无权限」说明页，而不是跳转或空白。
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

/** 受保护布局的子路由（相对路径 `services`，挂载后即为 `/services/*`）。 */
export const servicesRoutes: RouteObject[] = [
  {
    path: 'services',
    element: createElement(Can, {
      code: 'serviceconsole.service.view',
      fallback: createElement(NoPermission, { what: '查看服务' }),
      children: createElement(ServiceListPage),
    }),
  },
  {
    path: 'services/:id',
    element: createElement(Can, {
      code: 'serviceconsole.service.view',
      fallback: createElement(NoPermission, { what: '查看服务详情' }),
      children: createElement(ServiceDetailPage),
    }),
  },
  {
    path: 'services/:id/renew',
    element: createElement(Can, {
      code: 'serviceconsole.service.renew',
      fallback: createElement(NoPermission, { what: '为该服务续费' }),
      children: createElement(ServiceRenewPage),
    }),
  },
]
