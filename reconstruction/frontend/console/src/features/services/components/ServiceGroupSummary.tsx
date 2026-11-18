import { useQuery } from '@tanstack/react-query'
import { Card, Spin, Tag } from '@arco-design/web-react'

import { getServicesOverview } from '../api'

/**
 * 分组概览（`GET /client/services/overview`）。
 *
 * 分组口径是**一级菜单 code**，不是 `product_type`：两个一级菜单同为
 * `cloud_server` 时也必须分别成组（R-16 / C-SVC-001）。前端只展示后端给的
 * `code` / `name` / `count`，不自己按商品类型合并或重排。
 *
 * **失败只降级、不阻塞列表**：概览是辅助信息。它 503 时整页列表仍应可用，
 * 因此这里**不**渲染整页错误态，只留一行中性说明——列表的成败由列表页负责。
 * 首屏用 skeleton 高度的 Spin 避免布局跳动。
 */
export function ServiceGroupSummary() {
  const { data, isPending, isError } = useQuery({
    queryKey: ['console', 'services', 'overview'],
    queryFn: getServicesOverview,
    staleTime: 60_000,
  })

  if (isPending) {
    return (
      <Card bodyStyle={{ padding: 12 }}>
        <Spin size={16} style={{ display: 'block', margin: '4px auto' }} />
      </Card>
    )
  }

  if (isError) {
    return (
      <Card bodyStyle={{ padding: 12 }}>
        <span style={{ color: 'var(--color-text-3)', fontSize: 12 }}>
          分组概览暂不可用，不影响下方列表。
        </span>
      </Card>
    )
  }

  const groups = data.data
  if (groups.length === 0) {
    return null
  }

  return (
    <Card bodyStyle={{ padding: 12 }}>
      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 8 }}>
        {groups.map((group) => (
          <Tag
            key={group.code}
            size="medium"
            // 兜底分组用中性色，与真实一级菜单区分
            color={group.is_fallback === true ? 'gray' : 'arcoblue'}
          >
            {group.name} · {String(group.count)} 个
            {group.expiring_count !== undefined && group.expiring_count > 0 ? (
              // 用「·」分隔而不是只靠 margin：内联文本拼接时（读屏/复制/纯文本
              // 渲染）没有空格会把「1 个」与「1 个即将到期」粘成「1 个1 个」
              <span style={{ marginLeft: 8, color: 'var(--color-warning-6)' }}>
                · {String(group.expiring_count)} 个即将到期
              </span>
            ) : null}
          </Tag>
        ))}
      </div>
    </Card>
  )
}
