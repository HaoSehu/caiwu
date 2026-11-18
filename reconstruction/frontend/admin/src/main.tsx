import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { RouterProvider, createBrowserRouter } from 'react-router'
import { ConfigProvider } from '@arco-design/web-react'
import zhCN from '@arco-design/web-react/es/locale/zh-CN'
import '@arco-design/web-react/dist/css/arco.css'

import { routes } from './router'
import { ApiError } from './api/problem'

/**
 * TanStack Query 的全局配置。
 *
 * 重试策略：只对**幂等**的 GET 重试；资金类写操作（POST/PUT/DELETE）**绝不自动重试**——
 * 后端虽有 Idempotency-Key，但前端无脑重试会在「网络超时但服务端已成功」时
 * 制造一次额外的幂等冲突体验。写操作失败应交给用户显式决定。
 */
const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      // 4xx 不重试（参数错/无权限/不存在，重试无意义）
      retry: (failureCount, error) => {
        if (error instanceof ApiError && error.httpStatus < 500) return false
        return failureCount < 2
      },
      staleTime: 30_000,
      refetchOnWindowFocus: false,
    },
    mutations: {
      retry: false,
    },
  },
})

const router = createBrowserRouter(routes)

const rootEl = document.getElementById('root')
if (!rootEl) {
  throw new Error('缺少 #root 挂载点')
}

createRoot(rootEl).render(
  <StrictMode>
    <ConfigProvider locale={zhCN}>
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    </ConfigProvider>
  </StrictMode>,
)
