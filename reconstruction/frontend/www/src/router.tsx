import type { RouteObject } from 'react-router'
import { Navigate } from 'react-router'

import { SiteLayout } from './shared/layout/SiteLayout'
import { HomePage } from './features/home/pages/HomePage'
import { ProductListPage } from './features/products/pages/ProductListPage'
import { productDetailRoutes } from './features/product-detail/routes'
import { checkoutEntryRoutes } from './features/checkout-entry/routes'
import { NoticeListPage } from './features/content/pages/NoticeListPage'
import { NoticeDetailPage } from './features/content/pages/NoticeDetailPage'
import { HelpListPage } from './features/content/pages/HelpListPage'
import { HelpDetailPage } from './features/content/pages/HelpDetailPage'
import { LegalPage } from './features/content/pages/LegalPage'
import { AboutPage } from './features/content/pages/AboutPage'
import { seoLandingRoutes } from './features/seo-landing/routes'
import { SmsPage } from './features/sms/pages/SmsPage'

/**
 * 官网路由。
 *
 * 官网**不要求登录**（面向访客），因此没有 RequireAuth。
 * 下单/登录入口只是链接到用户中心，不在这里嵌登录表单。
 *
 * 内容栏目（公告 / 帮助 / 法务 / 关于）的路径与旧站一一对应：
 *   `/notices`、`/notices/:id`、`/help`、`/help/:id`、`/terms`、`/privacy`、`/about`。
 * 只有段值换了标识：新后端按 slug 取文章，所以 `:id` 段里放的是 slug。
 */
export const routes: RouteObject[] = [
  {
    path: '/',
    element: <SiteLayout />,
    children: [
      { index: true, element: <HomePage /> },
      { path: 'products', element: <ProductListPage /> },
      /*
       * 短信产品页。
       *
       * 旧站有两条路由：`/products/sms` 与 `/products/sms/:code`（详情页靠 code
       * 预选同一份货架）。新后端**没有短信货架接口**，页面用静态数据渲染，
       * 没有可对齐的真实货架编码，因此本批只挂概览页；详情路由等接口就绪后补，
       * 免得挂一条「编码永远匹配不上」的空壳地址。
       *
       * 旧的 `/sms` 重定向（旧站为已分享链接保留）本批未挂：站外引用量未知，
       * 需要时再补一条 `{ path: 'sms', element: <Navigate to="/products/sms" replace /> }`。
       *
       * 与 `productDetailRoutes` 的 `products/:id` 不冲突：react-router 按段打分，
       * 静态段 `sms` 永远比动态段 `:id` 更具体，顺序无关。
       */
      { path: 'products/sms', element: <SmsPage /> },
      ...productDetailRoutes,
      ...checkoutEntryRoutes,
      { path: 'notices', element: <NoticeListPage /> },
      { path: 'notices/:id', element: <NoticeDetailPage /> },
      { path: 'help', element: <HelpListPage /> },
      { path: 'help/:id', element: <HelpDetailPage /> },
      { path: 'terms', element: <LegalPage doc="terms" /> },
      { path: 'privacy', element: <LegalPage doc="privacy" /> },
      { path: 'about', element: <AboutPage /> },
      ...seoLandingRoutes,
    ],
  },
  { path: '*', element: <Navigate to="/" replace /> },
]
