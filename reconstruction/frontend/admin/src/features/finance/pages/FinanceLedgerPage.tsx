import { useQuery } from '@tanstack/react-query'
import { Empty, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { getJSON } from '@/api/client'
import type { Page } from '@/api/client'
import { formatCents } from '@/shared/format/money'

interface LedgerRow {
  /** **字符串**：后端 formatID 把 uint64 转成 string（JS 精度上限） */
  id: string
  entry_no: string
  /** **字符串**：同上；本页只展示，不参与运算 */
  user_id: string
  /** 账户类型（backend: account_type，如 balance） */
  account_type: string
  event_type: string
  currency: string
  /** 变动额（**整数分**，可负） */
  change_cents: number
  /** 变动后余额（**整数分**） */
  balance_after_cents: number
  /** 备注；后端空串输出 null */
  remark: string | null
  created_at: string
}

const columns: TableColumnProps<LedgerRow>[] = [
  { title: '流水号', dataIndex: 'entry_no', width: 200 },
  { title: '用户', dataIndex: 'user_id', width: 100 },
  {
    title: '事件类型',
    dataIndex: 'event_type',
    width: 140,
    render: (_: unknown, row: LedgerRow) => <Tag>{row.event_type}</Tag>,
  },
  {
    title: '变动额',
    dataIndex: 'change_cents',
    width: 140,
    align: 'right',
    render: (_: unknown, row: LedgerRow) => (
      <span style={{ color: row.change_cents < 0 ? 'var(--color-danger-6)' : 'var(--color-success-6)' }}>
        {formatCents(row.change_cents)}
      </span>
    ),
  },
  {
    title: '变动后余额',
    dataIndex: 'balance_after_cents',
    width: 160,
    align: 'right',
    // 金额一律走 formatCents（整数分 → 展示），禁止 toFixed / parseFloat
    render: (_: unknown, row: LedgerRow) => formatCents(row.balance_after_cents),
  },
  { title: '备注', dataIndex: 'remark' },
  { title: '时间', dataIndex: 'created_at', width: 180 },
]

/**
 * 全站资金流水。
 *
 * 补的是旧系统的缺口（P0 红队 B-2）：`grep -n "ledger" routes/v2-admin.php` **零命中**，
 * 运营核查 ack_pending / 对账差异时看不到全站流水。
 *
 * 后端 `LedgerQueryService.QueryAdmin` 已实现（P3-FIN-008），HTTP handler 待接线。
 */
export function FinanceLedgerPage() {
  const { data, isPending, isError, error } = useQuery({
    queryKey: ['finance', 'ledger', 1],
    queryFn: () =>
      getJSON<Page<LedgerRow>>('/api/v1/admin/finance/ledger', {
        page: 1,
        page_size: 20,
      }),
  })

  if (isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
  }
  if (isError) {
    return <Empty description={error instanceof Error ? error.message : '加载失败'} />
  }
  if (data.data.length === 0) {
    return <Empty description="暂无流水" />
  }

  return (
    <Table<LedgerRow>
      rowKey="id"
      columns={columns}
      data={data.data}
      pagination={{
        current: data.meta.page,
        pageSize: data.meta.page_size,
        total: data.meta.total,
        showTotal: true,
      }}
      border={{ wrapper: true, cell: true }}
      scroll={{ x: 1200 }}
    />
  )
}
