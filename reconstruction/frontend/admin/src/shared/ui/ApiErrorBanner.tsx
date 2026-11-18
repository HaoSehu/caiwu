import type { ReactNode } from 'react'
import { Alert } from '@arco-design/web-react'

import { ApiError } from '@/api/problem'

/**
 * 业务错误的人话展示。
 *
 * **为什么需要它**：财务域的有些错误码不是「操作失败」，而是「需要人去做一件事」——
 * 最典型的是 `FIN_ACK_PENDING`：**资金已提交但终态未确认，必须人工核对**。
 * 如果只弹一个「操作失败」，运营会重试，而重试是错的（会造成重复扣款）。
 *
 * 本组件把这类「需要人工介入」的错误码渲染成明确的行动指引，
 * 而不是通用错误提示。
 */

/** 需要人工介入的错误码 → 处理指引。 */
const ACTIONABLE: Record<string, { title: string; advice: string; level: 'warning' | 'error' }> = {
  FIN_ACK_PENDING: {
    level: 'warning',
    title: '该操作已提交资金，但终态未确认',
    advice:
      '请勿重复提交。请到「对账差异 / ack_pending 待核销」列表核对这笔操作的最终状态；' +
      '核对完成后再决定是否重新发起。重复提交会被幂等键拦截，但仍建议先核对。',
  },
  FIN_IDEMPOTENCY_CONFLICT: {
    level: 'error',
    title: '同一幂等键被用于了不同内容',
    advice: '这说明页面可能发出了两次内容不同的请求。请刷新后重试；若持续出现，请报障并附 trace_id。',
  },
  FIN_CONCURRENT_MODIFIED: {
    level: 'warning',
    title: '数据已被其他人修改',
    advice: '请刷新页面查看最新状态后再操作。系统没有执行你的这次修改。',
  },
  FIN_LOT_INSUFFICIENT: {
    level: 'error',
    title: '批次不足以说明这笔支出的来源',
    advice: '这是账务数据问题，请联系财务核对可消费批次。系统已拒绝本次操作。',
  },
}

export function ApiErrorBanner({ error }: { error: unknown }): ReactNode {
  if (!(error instanceof ApiError)) {
    return null
  }
  const code = error.problem.code
  const actionable = code ? ACTIONABLE[code] : undefined

  if (actionable) {
    return (
      <Alert
        type={actionable.level}
        title={actionable.title}
        content={
          <>
            <div>{actionable.advice}</div>
            {error.problem.trace_id && (
              <div style={{ marginTop: 6, color: 'var(--color-text-3)', fontSize: 12 }}>
                trace_id: {error.problem.trace_id}
              </div>
            )}
          </>
        }
        style={{ marginBottom: 12 }}
      />
    )
  }

  return (
    <Alert
      type="error"
      title={error.problem.title}
      content={error.message}
      style={{ marginBottom: 12 }}
    />
  )
}
