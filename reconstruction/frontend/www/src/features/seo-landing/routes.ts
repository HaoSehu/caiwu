import { createElement } from 'react'
import type { RouteObject } from 'react-router'

import { SeoLandingPage } from './pages/SeoLandingPage'
import type { SeoLandingSlug } from './data/types'

/**
 * SEO 落地页路由（5 条）。
 *
 * **只定义、不自建 Router**：由主 `router.tsx` 统一挂载在 `SiteLayout` 的
 * `children` 下。
 *
 * 路径与旧站一致（旧站 `app/router/routes.ts` 的 `page.path` 形如 `/<slug>`）：
 *   `/cloud-server`、`/hong-kong-server`、`/us-server`、
 *   `/high-defense-server`、`/cloud-pc`
 *
 * 为什么逐条写死而不是用一条 `:slug` 通配：
 *   顶层 `:slug` 会吞掉所有未命中字面量的路径（`/foo`、拼错的 `/product`
 *   都会静默变成某个落地页或空页），把「404 → 回首页」的通配规则废掉。
 *   5 条固定路径既与旧站 URL 一一对应，也让未收录路径继续走通配。
 *
 * 本文件是 `.ts`（约定路由文件名为 `routes.ts`），JSX 用 `createElement` 表达。
 * 落地页匿名可见，没有权限守卫。
 */
const ROUTES: readonly { slug: SeoLandingSlug; path: string }[] = [
  { slug: 'cloud-server', path: 'cloud-server' },
  { slug: 'hong-kong-server', path: 'hong-kong-server' },
  { slug: 'us-server', path: 'us-server' },
  { slug: 'high-defense-server', path: 'high-defense-server' },
  { slug: 'cloud-pc', path: 'cloud-pc' },
]

export const seoLandingRoutes: RouteObject[] = ROUTES.map((route) => ({
  path: route.path,
  element: createElement(SeoLandingPage, { slug: route.slug }),
}))
