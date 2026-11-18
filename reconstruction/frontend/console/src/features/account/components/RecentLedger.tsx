import { useQuery } from '@tanstack/react-query'
import { Button, Card, Empty, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'
import { useNavigate } from 'react-router'

import { ApiErrorBanner } from './ApiErrorBanner'
import { HOME_LEDGER_SIZE, listLedger } from '../api'
import type { LedgerRow } from '../api'
import { eventTypeLabel, formatAccountTime, formatCentsSafe } from '../format'

const columns: TableColumnProps<LedgerRow>[] = [
  {
    title: '时间',
    dataIndex: 'created_at',
    width: 170,
    render: (_: unknown, row: LedgerRow) => formatAccountTime(row.created_at),
  },
  {
    title: '类型',
    dataIndex: 'event_type',
    width: 130,
    // 未知事件类型原样展示（见 format.ts），不猜语义、不留空
    render: (_: unknown, row: LedgerRow) => <Tag>{eventTypeLabel(row.event_type)}</Tag>,
  },
  {
    title: '变动',
    dataIndex: 'change_cents',
    width: 130,
    align: 'right',
    // 金额一律走 formatCentsSafe（内部仍是 formatCents，只多拦了缺失/异常值）；
    // 负数用红色仅作视觉区分，不改变数值
    render: (_: unknown, row: LedgerRow) => (
      <span
        style={{
          color: row.change_cents < 0 ? 'var(--color-danger-6)' : 'var(--color-success-6)',
        }}
      >
        {formatCentsSafe(row.change_cents)}
      </span>
    ),
  },
  {
    title: '余额',
    dataIndex: 'balance_after_cents',
    width: 140,
    align: 'right',
    render: (_: unknown, row: LedgerRow) => formatCentsSafe(row.balance_after_cents),
  },
  {
    title: '备注',
    dataIndex: 'remark',
    render: (_: unknown, row: LedgerRow) => row.remark ?? '—',
  },
]

/**
 * 最近流水（账户首页）。
 *
 * 只取前 5 条：账户首页是「概览」，完整流水的分页、筛选在 finance 域，
 * 这里再做一个分页表格会让两处重复维护同一套查询逻辑。
 *
 * 空列表**不隐藏**：账户首页缺少流水区块会让人误以为「加载失败」；
 * 明确显示「暂无流水」，比空白更可解释。
 */
export function RecentLedger() {
  const navigate = useNavigate()

  const { data, isPending, isError, error, refetch, isFetching } = useQuery({
    queryKey: ['console', 'account', 'recent-ledger'],
    // 复用 api 层的 listLedger：路径与分页约定只写在一处，
    // 避免「同一个接口两种拼法」在将来改路径时漏掉一处
    queryFn: () => listLedger(1, HOME_LEDGER_SIZE),
  })

  const goFinance = (): void => {
    void navigate('/finance')
  }

  if (isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
  }

  if (isError) {
    return (
      <Card title="最近流水">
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

  return (
    <Card
      title="最近流水"
      extra={
        <Button type="text" onClick={goFinance}>
          查看全部
        </Button>
      }
    >
      {data.data.length === 0 ? (
        <Empty description="暂无流水记录，充值到账后会显示在这里" />
      ) : (
        <Table<LedgerRow>
          rowKey="id"
          columns={columns}
          data={data.data}
          pagination={false}
          border={{ wrapper: true, cell: true }}
          scroll={{ x: 760 }}
        />
      )}
    </Card>
  )
}
