import { useQuery } from '@tanstack/react-query'
import { Button, Card, Spin, Statistic } from '@arco-design/web-react'

import { ApiErrorBanner } from './ApiErrorBanner'
import { BALANCE_QUERY_KEY, getBalance } from '../api'
import type { BalanceSummary } from '../api'
import { formatCentsSafe } from '../format'

/**
 * 余额概览（账户首页）。
 *
 * **金额一律整数分**：后端返回 `available_cents` / `frozen_cents`，
 * 这里只调 `formatCents` 做展示，不做任何元/分换算或加减——
 * 展示层一旦引入浮点，对账就会在分位上出现无法解释的差异。
 *
 * 余额接口独立于流水接口：二者互不依赖，各自管理查询，
 * 其中一个失败不影响另一个的展示。
 */
export function BalanceOverview() {
  const { data, isPending, isError, error, refetch, isFetching } = useQuery<BalanceSummary>({
    queryKey: BALANCE_QUERY_KEY,
    queryFn: getBalance,
  })

  if (isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
  }

  if (isError) {
    return (
      <Card title="余额概览">
        <ApiErrorBanner error={error} />
        <Button
          loading={isFetching}
          onClick={() => {
            void refetch()
          }}
        >
          重试
        </Button>
      </Card>
    )
  }

  const cards: readonly { title: string; cents: number; hint?: string }[] = [
    {
      title: '可用余额',
      cents: data.available_cents,
      hint: '可直接用于支付与续费',
    },
    {
      title: '冻结中',
      cents: data.frozen_cents,
      hint: '进行中的交易暂时占用，完成后自动释放',
    },
  ]

  return (
    <div
      style={{
        display: 'grid',
        gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))',
        gap: 12,
      }}
    >
      {cards.map((card) => (
        <Card key={card.title}>
          {/* 值已由 formatCents 格式化（千分位 + 两位小数），
              不再交给 Statistic 二次处理，避免它按数值类型再格式化一遍。 */}
          <Statistic title={card.title} value={formatCentsSafe(card.cents)} />
          {card.hint && (
            <div style={{ marginTop: 6, fontSize: 12, color: 'var(--color-text-3)' }}>
              {card.hint}
            </div>
          )}
        </Card>
      ))}
      <Card>
        <Statistic title="币种" value={data.currency} />
        <div style={{ marginTop: 6, fontSize: 12, color: 'var(--color-text-3)' }}>
          当前账户只支持 CNY 结算
        </div>
      </Card>
    </div>
  )
}
