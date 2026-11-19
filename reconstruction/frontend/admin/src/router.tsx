import type { RouteObject } from 'react-router'
import { Navigate } from 'react-router'

import { AppLayout } from './shared/layout/AppLayout'
import { LoginPage } from './features/auth/pages/LoginPage'
import { UserListPage } from './features/identity/pages/UserListPage'
import { UserDetailPage } from './features/identity/pages/UserDetailPage'
import { UserServicesPage } from './features/identity/pages/UserServicesPage'
import { VerificationListPage } from './features/identity/pages/VerificationListPage'
import { FinanceLedgerPage } from './features/finance/pages/FinanceLedgerPage'
import { ProductListPage } from './features/catalog/pages/ProductListPage'
import { InvoiceListPage } from './features/billing/pages/InvoiceListPage'
import { SupplierListPage } from './features/upstream/pages/SupplierListPage'
import { TemplateListPage } from './features/notification/pages/TemplateListPage'
import { DeliveryListPage } from './features/notification/pages/DeliveryListPage'
import { TicketListPage } from './features/ticket/pages/TicketListPage'
import { ArticleListPage } from './features/content/pages/ArticleListPage'
import { RequireAuth } from './shared/auth/RequireAuth'

/**
 * 路由表。
 *
 * 结构约定（执行卡 §三）：
 *   - 受保护路由统一包在 `<RequireAuth>` 里，不逐页写鉴权
 *   - 页面按业务域放在 `features/<domain>/pages/`，路由只做拼装
 *   - 未匹配路径回首页，不显示 404 白屏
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
      { index: true, element: <Navigate to="/identity/users" replace /> },
      { path: 'identity/users', element: <UserListPage /> },
      // 详情与服务实例是两级下钻：列表 → 会员 → 该会员的服务
      { path: 'identity/users/:id', element: <UserDetailPage /> },
      { path: 'identity/users/:id/services', element: <UserServicesPage /> },
      // 实名审核独立成员（不是会员列表的子页）：待审核队列是运营的日常入口
      { path: 'identity/verifications', element: <VerificationListPage /> },
      { path: 'finance/ledger', element: <FinanceLedgerPage /> },
      { path: 'catalog/products', element: <ProductListPage /> },
      { path: 'billing/invoices', element: <InvoiceListPage /> },
      { path: 'upstream/suppliers', element: <SupplierListPage /> },
      { path: 'notification/templates', element: <TemplateListPage /> },
      { path: 'notification/deliveries', element: <DeliveryListPage /> },
      { path: 'tickets', element: <TicketListPage /> },
      { path: 'content/articles', element: <ArticleListPage /> },
    ],
  },
  { path: '*', element: <Navigate to="/" replace /> },
]
