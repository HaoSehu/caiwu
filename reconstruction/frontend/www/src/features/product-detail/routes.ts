import { createElement } from 'react'
import type { RouteObject } from 'react-router'

import { ProductDetailPage } from './pages/ProductDetailPage'

/**
 * 产品详情域路由。
 *
 * **只定义、不自建 Router**：由主 `router.tsx` 统一挂载。
 *
 * 路径是相对路径 `products/:id`，与产品列表的 `products` 同级挂载；
 * react-router 按段数精确打分，`products/:id` 不会抢走 `products` 的匹配。
 *
 * 本文件是 `.ts`（约定路由文件名为 `routes.ts`），JSX 用 `createElement` 表达。
 * 官网不套 `RequireAuth`：详情页匿名可见。
 */
export const productDetailRoutes: RouteObject[] = [
  {
    path: 'products/:id',
    element: createElement(ProductDetailPage),
  },
]
