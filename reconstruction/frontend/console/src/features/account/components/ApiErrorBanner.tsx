import type { ReactNode } from 'react'
import { Alert } from '@arco-design/web-react'

import { ApiError } from '@/api/problem'

/**
 * 账户域的业务错误展示。
 *
 * **为什么不放 shared/ui**：本批次硬约束只允许写
 * `features/account/`；`frontend/admin` 的同名组件不能跨应用 import
 * （两个工程独立构建，各自的 `@/api/problem` 是不同的模块实例，
 * `instanceof` 会失败）。等 shared/ui 统一时上提本文件即可。
 *
 * 与「通用错误提示」的差别：把**需要人去做一件事**的状态写成明确指引。
 * 账户域的典型场景：
 *   - 后端 handler 尚未接线（503）——要说明「不是你填错了」
 *   - 验证码限流（429）——要说明等多久、别连点
 *   - 账号被禁用（403 IDN_ACCOUNT_DISABLED）——继续操作没有意义
 *   - 改密后会话已全部吊销——必须重新登录
 */

interface ActionableError {
  level: 'warning' | 'error' | 'info'
  title: string
  advice: string
}

/** 业务码 → 处理指引（键为 problem+json 的 `code`）。 */
const ACTIONABLE: Record<string, ActionableError> = {
  IDN_ACCOUNT_DISABLED: {
    level: 'error',
    title: '账号已被禁用',
    advice: '当前账号无法继续操作。请联系客服核实账号状态，处理完成后重新登录。',
  },
  PLT_RATE_LIMITED: {
    level: 'warning',
    title: '操作过于频繁',
    advice: '验证码或提交请求触发了限流。请按提示等待后再试，连续点击只会延长等待时间。',
  },
  IDN_FORBIDDEN: {
    level: 'error',
    title: '没有权限执行该操作',
    advice: '当前登录态可能已变化。请刷新页面；若仍被拒绝，请重新登录。',
  },
}

export function ApiErrorBanner({ error }: { error: unknown }): ReactNode {
  if (!(error instanceof ApiError)) return null

  const code = error.problem.code
  const actionable = code ? ACTIONABLE[code] : undefined
  const requestId = error.problem.request_id

  // 500 段在本批次很常见（后端 handler 可能尚未接线），必须与「输入错误」区分开。
  if (!actionable && error.httpStatus >= 500) {
    return (
      <Alert
        type="warning"
        showIcon
        title="服务暂时不可用"
        content={
          <>
            <div>
              该功能可能尚未上线或后端暂不可用（HTTP {error.httpStatus}）。
              这不代表你的输入有问题，可以稍后重试。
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
        type={actionable.level === 'info' ? 'info' : actionable.level}
        showIcon
        title={actionable.title}
        content={
          <>
            <div>{actionable.advice}</div>
            {requestId && <RequestId value={requestId} />}
          </>
        }
        style={{ marginBottom: 12 }}
      />
    )
  }

  // 其余按 RFC 9457 展示 title + detail；字段级 422 由表单负责回填，这里只给整体原因。
  return (
    <Alert
      type="error"
      showIcon
      title={error.problem.title}
      content={
        <>
          <div>{error.message}</div>
          {code && (
            <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
              错误码：{code}
            </div>
          )}
          {requestId && <RequestId value={requestId} />}
        </>
      }
      style={{ marginBottom: 12 }}
    />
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
