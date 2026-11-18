import type { ReactNode } from 'react'
import { Alert } from '@arco-design/web-react'

import { ApiError } from '@/api/problem'

/**
 * 下单入口的错误展示（域内实现）。
 *
 * 官网没有 `shared/ui/`，硬约束是「只写本域目录、不改 shared/」，
 * 因此本域落一份等价实现（与 console 端 `features/<域>/components/ApiErrorBanner`
 * 同口径）。展示遵循 RFC 9457：`title` + `detail`，附 `code` / `request_id`。
 *
 * 官网特有的分支：
 *   - 429「询价过于频繁」：匿名询价按 IP 限流，用户会反复点「刷新价格」，
 *     必须明确告知等一会儿，而不是让人以为是网站坏了。
 *   - 503 段：后端 handler 可能尚未接线，用户不该以为是自己操作错了。
 */

interface ActionableError {
  level: 'warning' | 'error' | 'info'
  title: string
  advice: string
}

const ACTIONABLE: Record<string, ActionableError> = {
  CAT_PRODUCT_OFF_SALE: {
    level: 'warning',
    title: '该商品已下架',
    advice: '商品可能刚刚停售。请返回产品列表选择其他商品，或联系客服确认替代方案。',
  },
  CAT_PRODUCT_NOT_FOUND: {
    level: 'error',
    title: '商品不存在',
    advice: '链接可能已失效。请返回产品列表重新选择。',
  },
}

export function ApiErrorBanner({ error }: { error: unknown }): ReactNode {
  if (!(error instanceof ApiError)) return null

  const { title, code, request_id: requestId } = error.problem
  const actionable = code ? ACTIONABLE[code] : undefined

  if (!actionable && error.httpStatus === 429) {
    return (
      <Alert
        type="warning"
        showIcon
        title="操作过于频繁"
        content={
          <>
            <div>价格是实时计算的，匿名用户可以查询的次数有限。请稍等一分钟再试。</div>
            {requestId && <RequestId value={requestId} />}
          </>
        }
        style={{ marginBottom: 12 }}
      />
    )
  }

  if (!actionable && error.httpStatus >= 500) {
    return (
      <Alert
        type="warning"
        showIcon
        title="服务暂时不可用"
        content={
          <>
            <div>
              价格查询或商品信息暂时取不到（HTTP {String(error.httpStatus)}）。
              这不代表你的操作有问题，可以稍后重试。
            </div>
            {requestId && <RequestId value={requestId} />}
          </>
        }
        style={{ marginBottom: 12 }}
      />
    )
  }

  if (actionable) {
    return (
      <Alert
        type={actionable.level}
        showIcon
        title={actionable.title}
        content={
          <>
            <div>{actionable.advice}</div>
            {code && <CodeLine value={code} />}
            {requestId && <RequestId value={requestId} />}
          </>
        }
        style={{ marginBottom: 12 }}
      />
    )
  }

  return (
    <Alert
      type="error"
      showIcon
      title={title}
      content={
        <>
          <div>{error.message}</div>
          {code && <CodeLine value={code} />}
          {requestId && <RequestId value={requestId} />}
        </>
      }
      style={{ marginBottom: 12 }}
    />
  )
}

function CodeLine({ value }: { value: string }) {
  return (
    <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
      错误码：{value}
    </div>
  )
}

/** 追踪 ID：报障时用户可直接复制，前端不解读其含义。 */
function RequestId({ value }: { value: string }) {
  return (
    <div style={{ marginTop: 6, color: 'var(--color-text-3)', fontSize: 12 }}>
      request_id: {value}
    </div>
  )
}
