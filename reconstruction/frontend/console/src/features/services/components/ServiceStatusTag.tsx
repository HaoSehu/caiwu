import { Tag } from '@arco-design/web-react'

import { serviceStatusColor, serviceStatusLabel } from '../format'

/**
 * 服务状态标签。
 *
 * 入参收成 `string` 而不是 `ServiceStatus` 联合：未知状态（后端新增了枚举
 * 而前端还没跟上）按灰色原样展示，猜测语义会掩盖契约漂移。
 */
export function ServiceStatusTag({ status }: { status: string }) {
  const color = serviceStatusColor(status)
  return (
    <Tag color={color} size="small" style={{ marginRight: 0 }}>
      {serviceStatusLabel(status)}
    </Tag>
  )
}
