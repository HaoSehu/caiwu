import { createElement } from 'react'
import type { RouteObject } from 'react-router'

import { CheckoutEntryPage } from './pages/CheckoutEntryPage'
import { CheckoutPage } from './pages/CheckoutPage'

/**
 * 下单入口域路由定义。
 *
 * **只定义、不自建 Router**：由主 `router.tsx` 统一挂载（挂在 `SiteLayout`
 * 的 `children` 下）。接入方式是把占位路由替换为一行展开：
 *
 * ```tsx
 * import { checkoutEntryRoutes } from './features/checkout-entry/routes'
 * ...
 * ...checkoutEntryRoutes,
 * ```
 *
 * 本文件是 `.ts`（批次约定路由文件名为 `routes.ts`），因此不用 JSX。
 *
 * 路径（相对挂载点，平铺同级）：
 *   - `checkout`              选择商品（下单入口）
 *   - `checkout/:productId`   选择周期与配置 → 跳用户中心
 *
 * 官网面向**未登录访客**：这里**没有**权限守卫、没有 RequireAuth。
 * 「购买」是整页跳转到用户中心，不在本站嵌登录表单。
 */
export const checkoutEntryRoutes: RouteObject[] = [
  {
    path: 'checkout',
    element: createElement(CheckoutEntryPage),
  },
  {
    path: 'checkout/:productId',
    element: createElement(CheckoutPage),
  },
]
