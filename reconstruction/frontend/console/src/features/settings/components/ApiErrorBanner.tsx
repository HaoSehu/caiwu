import type { ReactNode } from 'react'
import { Alert } from '@arco-design/web-react'

import { ApiError } from '@/api/problem'

/**
 * 设置域的业务错误展示。
 *
 * **为什么不放在 shared/ui**：本批次只允许写 `features/settings/`（硬约束），
 * 且 `frontend/admin` 的同名组件不可跨应用 import（两个工程独立构建、
 * 各自的 `@/api/problem` 是不同模块实例，`instanceof` 判断会失败）。
 * 等 shared/ui 统一时再上提，届时本文件删除即可。
 *
 * 与「通用错误提示」的区别：这里把**需要人去做一件事**的错误码
 * （而非「操作失败」）渲染成明确指引。设置域的典型场景：
 *   - 密钥数量达到上限 → 先删旧密钥，而不是反复点创建
 *   - 密钥并发变更       → 刷新后再改，避免覆盖他人的修改
 *   - 服务端未接线(503)  → 明确告知「功能尚未上线」，不让用户以为是自己填错
 */

interface ActionableError {
  level: 'warning' | 'error' | 'info'
  title: string
  advice: string
}

/** 业务码 → 处理指引（键为 problem+json 的 `code`）。 */
const ACTIONABLE: Record<string, ActionableError> = {
  IDN_API_KEY_LIMIT_REACHED: {
    level: 'warning',
    title: '密钥数量已达上限',
    advice: '请先删除不再使用的密钥后再创建。删除不可恢复，删除前请确认调用方已切换。',
  },
  IDN_API_KEY_CONFLICT: {
    level: 'warning',
    title: '密钥状态已被其他操作改变',
    advice: '请刷新列表查看最新状态后再操作。系统没有执行你的这次修改。',
  },
  IDN_API_KEY_DISABLED: {
    level: 'info',
    title: '该密钥当前为禁用状态',
    advice: '需要恢复调用请先启用；禁用状态下的请求会被后端直接拒绝。',
  },
}

export function ApiErrorBanner({ error }: { error: unknown }): ReactNode {
  // 网络层失败（fetch 抛 TypeError / 代理不可达）不是 problem+json，
  // 但也必须让人看到「请求没发出去」，而不是留一块空白。
  if (!(error instanceof ApiError)) {
    const text =
      error instanceof Error ? error.message : typeof error === 'string' ? error : ''
    return (
      <Alert
        type="error"
        showIcon
        title="无法连接到服务"
        content={
          <>
            <div>{text || '请求未能发出或响应无法解析。'}</div>
            <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
              请检查网络或稍后重试；若持续出现请联系运维。
            </div>
          </>
        }
        style={{ marginBottom: 12 }}
      />
    )
  }

  const code = error.problem.code
  const actionable = code ? ACTIONABLE[code] : undefined
  const requestId = error.problem.request_id

  // 500 段（尤其 503）在本批次很常见：后端 handler 可能还没接线。
  // 单独说清楚，避免用户怀疑自己填错。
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

  // 其余一律按 RFC 9457 的 title + detail 展示。
  // 422 的字段级错误由表单负责回填，这里只显示整体原因。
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
