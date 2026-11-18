import { useQuery } from '@tanstack/react-query'
import { Card, Empty, Spin, Statistic } from '@arco-design/web-react'

import { getJSON } from '@/api/client'
import { formatCents } from '@/shared/format/money'

/**
 * 账户余额概览。
 *
 * **金额一律整数分**：后端返回 `available_cents` 等整数，前端只做展示格式化。
 * 不做任何「元/分」转换的算术——那会引入浮点误差。
 */
export interface BalanceSummary {
  /** 可用余额（分） */
  available_cents: number
  /** 冻结余额（分） */
  frozen_cents: number
  /** 币种，当前只有 CNY */
  currency: string
}

export function BalanceCards() {
  const { data, isPending, isError, error } = useQuery({
    queryKey: ['console', 'finance', 'balance'],
    queryFn: () => getJSON<BalanceSummary>('/api/v1/client/finance/balance'),
  })

  if (isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
  }
  if (isError) {
    return <Empty description={error instanceof Error ? error.message : '加载失败'} />
  }

  return (
    <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))', gap: 12 }}>
      <Card>
        {/* 金额已由 formatCents 格式化（含千分位），
            不再让 Statistic 二次处理（它的 groupSeparator 只接受 boolean）。 */}
        <Statistic title="可用余额" value={formatCents(data.available_cents)} />
      </Card>
      <Card>
        <Statistic title="冻结中" value={formatCents(data.frozen_cents)} />
      </Card>
    </div>
  )
}
