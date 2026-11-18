import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { RouterProvider, createBrowserRouter } from 'react-router'
import { ConfigProvider } from '@arco-design/web-react'
import zhCN from '@arco-design/web-react/es/locale/zh-CN'
import '@arco-design/web-react/dist/css/arco.css'

import { routes } from './router'

/**
 * 官网的 Query 配置。
 *
 * 官网面向**未登录访客**，数据以产品目录为主（变化慢），
 * 因此 staleTime 比管理端长（5 分钟），减少无谓请求。
 */
const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      retry: 1,
      staleTime: 5 * 60_000,
      refetchOnWindowFocus: false,
    },
    mutations: { retry: false },
  },
})

const rootEl = document.getElementById('root')
if (!rootEl) {
  throw new Error('缺少 #root 挂载点')
}

createRoot(rootEl).render(
  <StrictMode>
    <ConfigProvider locale={zhCN}>
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={createBrowserRouter(routes)} />
      </QueryClientProvider>
    </ConfigProvider>
  </StrictMode>,
)
