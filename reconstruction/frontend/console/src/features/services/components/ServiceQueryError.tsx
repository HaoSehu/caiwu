import type { ReactNode } from 'react'
import { Button, Result } from '@arco-design/web-react'

import { ApiError } from '@/api/problem'

import { ApiErrorBanner } from './ApiErrorBanner'

/**
 * 查询失败的整页兜底。
 *
 * 为什么不用 `Empty`：查询失败不是「没有数据」。把 503/403 显示成「暂无服务」
 * 会让人以为账号下真的没有服务，从而不再重试——这是最糟的误导。
 *
 * 404 与 403 单独成态：
 *   - 404：服务不存在或不属于当前用户（后端刻意都返 404 防探测），
 *     重试无意义，只给「返回列表」。
 *   - 403：契约上不应发生（用户只能看自己的服务），但一旦出现
 *     多半是会话类型不对（admin token 访问 client 接口），提示重新登录。
 */
export function ServiceQueryError({
  error,
  onRetry,
  notFoundExtra,
}: {
  error: unknown
  onRetry: () => void
  /** 404 时的额外动作（通常是「返回服务列表」） */
  notFoundExtra?: ReactNode
}): ReactNode {
  const status = error instanceof ApiError ? error.httpStatus : 0
  const message = error instanceof Error ? error.message : '加载失败'

  if (status === 404) {
    return (
      <Result
        status="404"
        title="服务不存在"
        subTitle="它可能已被释放，或不属于当前账号。"
        extra={notFoundExtra}
      />
    )
  }

  if (status === 403) {
    return (
      <div>
        <ApiErrorBanner error={error} />
        <Result
          status="403"
          title="没有查看权限"
          subTitle={message}
          extra={
            <Button
              onClick={() => {
                onRetry()
              }}
            >
              重新加载
            </Button>
          }
        />
      </div>
    )
  }

  return (
    <div>
      <ApiErrorBanner error={error} />
      <Result
        status="500"
        title="加载失败"
        subTitle={message}
        extra={
          <div style={{ display: 'flex', gap: 8, justifyContent: 'center' }}>
            <Button type="primary" onClick={onRetry}>
              重新加载
            </Button>
            {notFoundExtra}
          </div>
        }
      />
    </div>
  )
}
