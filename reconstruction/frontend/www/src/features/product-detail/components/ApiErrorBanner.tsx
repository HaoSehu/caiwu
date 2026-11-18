import type { ReactNode } from 'react'
import { Alert } from '@arco-design/web-react'

import { ApiError } from '@/api/problem'

/**
 * 业务错误的人话展示（RFC 9457 problem+json）。
 *
 * 后端错误统一是 `application/problem+json`，`ApiError` 已把 `type` / `title` /
 * `detail` / `code` / `request_id` 解析好。这里只做展示：
 *   - `title` 作为摘要，`detail` 作为具体说明（比 title 更有信息量）
 *   - `code` / `request_id` 小字附在下面，用户报障时可直接复制
 *
 * 不把响应体原文拼进文案：可能含内网地址或 SQL 片段。
 */
export function ApiErrorBanner({ error }: { error: unknown }): ReactNode {
  if (!(error instanceof ApiError)) {
    return (
      <Alert
        type="error"
        showIcon
        title="加载失败"
        content={error instanceof Error ? error.message : '请稍后重试'}
      />
    )
  }

  const { problem } = error
  return (
    <Alert
      type="error"
      showIcon
      title={problem.title}
      content={
        <>
          {problem.detail !== undefined && problem.detail !== '' && <div>{problem.detail}</div>}
          {problem.code !== undefined && (
            <div style={{ marginTop: 6, fontSize: 12, color: 'var(--color-text-3)' }}>
              错误码：{problem.code}
            </div>
          )}
          {problem.request_id !== undefined && (
            <div style={{ fontSize: 12, color: 'var(--color-text-3)' }}>
              request_id：{problem.request_id}
            </div>
          )}
        </>
      }
    />
  )
}
