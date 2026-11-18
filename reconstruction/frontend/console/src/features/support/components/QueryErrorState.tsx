import type { ReactNode } from 'react'
import { Button, Result } from '@arco-design/web-react'

import { ApiError } from '@/api/problem'
import { ApiErrorBanner } from './ApiErrorBanner'

/**
 * 列表/详情查询失败的整页兜底。
 *
 * 为什么不用 `Empty`：查询失败不是「没有数据」，把 503/403 显示成「暂无数据」
 * 会让人以为数据真的为空，从而不再重试。这里用 `Result` 给出状态、原因与
 * 「重新加载」动作。
 *
 * 404 单独成一种：工单不存在（或不属于当前用户，后端刻意都返回 404 以防
 * 探测他人工单）时，重试没有意义，只给「返回列表」。
 *
 * 不吞错误：`ApiErrorBanner` 在上方展示 title/detail/code/request_id。
 */
export function QueryErrorState({
  error,
  onRetry,
  fallbackText,
  extra,
}: {
  error: unknown
  onRetry: () => void
  /** 非 ApiError 时的兜底文案（如断网导致的 TypeError） */
  fallbackText: string
  /** 额外的动作按钮（如「返回工单列表」） */
  extra?: ReactNode
}): ReactNode {
  const status = error instanceof ApiError ? error.httpStatus : 0
  const message = error instanceof Error ? error.message : fallbackText

  if (status === 404) {
    return (
      <Result
        status="404"
        title="工单不存在"
        subTitle="它可能已被删除，或不属于当前账号。"
        extra={extra}
      />
    )
  }

  if (status === 403) {
    return (
      <Result status="403" title="没有查看权限" subTitle={message} extra={extra} />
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
            {extra}
          </div>
        }
      />
    </div>
  )
}
