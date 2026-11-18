import type { ReactNode } from 'react'
import { Alert } from '@arco-design/web-react'

import { ApiError } from '@/api/problem'

/**
 * 业务错误的人话展示（工单域本地实现）。
 *
 * 为什么不直接 import `@/shared/ui/ApiErrorBanner`：console 端目前**没有**
 * `shared/ui/` 目录（只有 admin 端有）。本批次硬约束是「只写本域目录、不改
 * shared/」，所以先在域内落一份等价实现；等 shared/ui 的公共版本落地后，
 * 把本文件的 import 换成 `@/shared/ui/ApiErrorBanner` 即可，调用方无需改动。
 *
 * 与 admin 版的差异：工单域没有 `FIN_ACK_PENDING` 那类「已动资金、需人工核对」
 * 的码，因此不做行动指引映射，只把 RFC 9457 的 title / detail / code /
 * request_id 如实展示——**不猜测**错误含义。
 *
 * 后端 handler 可能尚未接线（503）。503 会走 `defaultTitle` 的「服务暂时不可用」，
 * 页面因此有稳定的提示而不是白屏。
 */
export function ApiErrorBanner({ error }: { error: unknown }): ReactNode {
  if (!(error instanceof ApiError)) {
    return null
  }

  const { title, detail, code, request_id: requestId } = error.problem

  return (
    <Alert
      type="error"
      title={title}
      content={
        <>
          {detail && <div>{detail}</div>}
          <div style={{ marginTop: detail ? 6 : 0, color: 'var(--color-text-3)', fontSize: 12 }}>
            {code ? <span>错误码：{code}</span> : null}
            {code && requestId ? <span>&nbsp;·&nbsp;</span> : null}
            {requestId ? <span>request_id: {requestId}</span> : null}
            {!code && !requestId ? <span>HTTP {String(error.httpStatus)}</span> : null}
          </div>
        </>
      }
      style={{ marginBottom: 12 }}
    />
  )
}
