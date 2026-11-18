import { createElement } from 'react'
import type { RouteObject } from 'react-router'

import { TicketCreatePage } from './pages/TicketCreatePage'
import { TicketDetailPage } from './pages/TicketDetailPage'
import { TicketListPage } from './pages/TicketListPage'

/**
 * 工单域路由。
 *
 * **由主 router 统一挂载**（本文件不自行 createBrowserRouter）：这里只导出
 * 相对路径的子路由，挂到受保护布局 `<Route path="/">` 的 `children` 下。
 *
 * 路径：
 *   `/tickets`          列表
 *   `/tickets/create`   创建
 *   `/tickets/:id`      详情与回复
 *
 * `tickets/create` 排在 `tickets/:id` **之前**：react-router 按声明顺序打分，
 * 静态段优先于动态段，但保持「静态在前」的写法能让读者一眼看出二者不冲突，
 * 不必去查匹配规则。
 *
 * 三个页面都依赖登录态：`RequireAuth` 在主 router 的父路由上统一包住，
 * 这里不重复写鉴权。
 *
 * 用 `createElement` 而不是 JSX：本文件名按约定固定为 `routes.ts`（非 `.tsx`），
 * 而 `.ts` 不允许 JSX。路由表只有三行元素，可读性损失可以忽略。
 */
export const supportRoutes: RouteObject[] = [
  { path: 'tickets', element: createElement(TicketListPage) },
  { path: 'tickets/create', element: createElement(TicketCreatePage) },
  { path: 'tickets/:id', element: createElement(TicketDetailPage) },
]
