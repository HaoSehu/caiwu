import type { ReactNode } from 'react'
import { Alert } from '@arco-design/web-react'

import { ApiError } from '@/api/problem'

/**
 * 服务域的业务错误展示（域内实现）。
 *
 * 为什么不从别处 import：console 端目前没有 `shared/ui/` 公共版本；
 * `features/settings` 与 `features/support` 各自持有一份，硬约束是「只写本域
 * 目录、不改 shared/ 与其他域」，因此本域也落一份等价实现。等公共版本落地后
 * 只需替换本文件的实现，调用方无需改动。
 *
 * 展示口径遵循 RFC 9457：`title` + `detail`，并附 `code` / `request_id`。
 * 500 段（尤其 503）单独说明——本批次后端 handler 可能尚未接线，
 * 用户不该以为是自己操作错了。
 */

interface ActionableError {
  level: 'warning' | 'error' | 'info'
  title: string
  advice: string
}

/** 业务码 → 处理指引（键为 problem+json 的 `code`）。 */
const ACTIONABLE: Record<string, ActionableError> = {
  FIN_INSUFFICIENT_BALANCE: {
    level: 'warning',
    title: '账户余额不足',
    advice: '续费会从账户余额扣款。请先充值后再回来完成续费；本次未生成任何订单。',
  },
  FIN_ACK_PENDING: {
    level: 'warning',
    title: '该操作已提交资金，但终态未确认',
    advice:
      '请勿重复提交。请到「财务 / 资金流水」核对这笔操作的最终状态；' +
      '重复提交会被幂等键拦截，但仍建议先核对。',
  },
  FIN_IDEMPOTENCY_CONFLICT: {
    level: 'error',
    title: '同一幂等键被用于了不同内容',
    advice: '页面可能发出了两次内容不同的请求。请刷新后重试；若持续出现，请报障并附 request_id。',
  },
  FIN_CONCURRENT_MODIFIED: {
    level: 'warning',
    title: '账户数据已被其他操作修改',
    advice: '请刷新页面查看最新状态后再操作。系统没有执行你的这次修改。',
  },
  BIL_INVOICE_STATUS_INVALID: {
    level: 'warning',
    title: '账单状态不允许该操作',
    advice: '请刷新后查看账单最新状态。这张账单可能已被支付、取消或退款。',
  },
  CAT_PRODUCT_OFF_SALE: {
    level: 'error',
    title: '该商品已下架',
    advice: '已下架商品无法续费。请联系客服确认替代方案，或等待重新上架。',
  },
}

export function ApiErrorBanner({ error }: { error: unknown }): ReactNode {
  if (!(error instanceof ApiError)) return null

  const { title, code, request_id: requestId } = error.problem
  const actionable = code ? ACTIONABLE[code] : undefined

  // 500 段（尤其 503）：后端可能尚未接线，或服务暂时不可用。
  if (!actionable && error.httpStatus >= 500) {
    return (
      <Alert
        type="warning"
        showIcon
        title="服务暂时不可用"
        content={
          <>
            <div>
              该功能可能尚未上线或后端暂不可用（HTTP {String(error.httpStatus)}）。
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
