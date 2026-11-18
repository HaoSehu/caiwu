import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Card, Empty, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { getJSON } from '@/api/client'
import type { Page } from '@/api/client'
import { formatCents } from '@/shared/format/money'

/** 台账行（对应后端 `finance.LedgerEntry` 的对外视图）。 */
interface LedgerRow {
  id: number
  entry_no: string
  event_type: string
  /** 变动额（**整数分**，可负） */
  change_cents: number
  /** 变动后余额（**整数分**） */
  balance_after_cents: number
  remark: string
  created_at: string
}

const columns: TableColumnProps<LedgerRow>[] = [
  { title: '流水号', dataIndex: 'entry_no', width: 200 },
  {
    title: '类型',
    dataIndex: 'event_type',
    width: 120,
    render: (_: unknown, row: LedgerRow) => <Tag>{row.event_type}</Tag>,
  },
  {
    title: '变动',
    dataIndex: 'change_cents',
    width: 130,
    align: 'right',
    // 负数用红色。金额一律走 formatCents，不做本地算术。
    render: (_: unknown, row: LedgerRow) => (
      <span style={{ color: row.change_cents < 0 ? 'var(--color-danger-6)' : 'var(--color-success-6)' }}>
        {formatCents(row.change_cents)}
      </span>
    ),
  },
  {
    title: '余额',
    dataIndex: 'balance_after_cents',
    width: 140,
    align: 'right',
    render: (_: unknown, row: LedgerRow) => formatCents(row.balance_after_cents),
  },
  { title: '备注', dataIndex: 'remark' },
  { title: '时间', dataIndex: 'created_at', width: 170 },
]

/**
 * 资金流水。
 *
 * **越权防护**：后端 `/api/v1/client/finance/ledger` 由服务端从 JWT 取 userID，
 * 前端不传 user_id——传了也不会被采信。
 */
export function LedgerTable() {
  const [page, setPage] = useState(1)

  const { data, isPending, isError, error } = useQuery({
    queryKey: ['console', 'finance', 'ledger', page],
    queryFn: () =>
      getJSON<Page<LedgerRow>>('/api/v1/client/finance/ledger', {
        page,
        page_size: 15, // 用户端分页 15，与管理端 20 区分（API-DESIGN §1.2）
      }),
  })

  if (isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
  }
  if (isError) {
    return <Empty description={error instanceof Error ? error.message : '加载失败'} />
  }
  if (data.data.length === 0) {
    return <Empty description="暂无流水" />
  }

  return (
    <Card>
      <Table<LedgerRow>
        rowKey="id"
        columns={columns}
        data={data.data}
        pagination={{
          current: data.meta.page,
          pageSize: data.meta.page_size,
          total: data.meta.total,
          onChange: (p) => {
            setPage(p)
          },
        }}
        border={{ wrapper: true, cell: true }}
        scroll={{ x: 900 }}
      />
    </Card>
  )
}
