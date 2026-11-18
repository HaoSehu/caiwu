import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Button, Card, Empty, Input, Select, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'
import { Link, useNavigate } from 'react-router'

import { listTickets } from '../api'
import { formatTicketTime } from '../format'
import type { Ticket, TicketStatus } from '../types'
import { FILTER_STATUSES } from '../types'
import { QueryErrorState } from '../components/QueryErrorState'
import { TicketPriorityTag, TicketStatusTag } from '../components/TicketBadges'

function statusFilterLabel(s: TicketStatus): string {
  switch (s) {
    case 'open':
      return '待处理'
    case 'pending':
      return '处理中'
    case 'resolved':
      return '已解决'
    case 'closed':
      return '已关闭'
    default:
      return s
  }
}

/** 状态筛选选项。放模块级常量：每帧重建数组会让 Select 的 options 引用变化。 */
const STATUS_OPTIONS = FILTER_STATUSES.map((s) => ({ label: statusFilterLabel(s), value: s }))

const columns: TableColumnProps<Ticket>[] = [
  {
    title: '工单',
    dataIndex: 'subject',
    render: (_: unknown, row: Ticket) => (
      <div>
        <Link to={`/tickets/${encodeURIComponent(row.id)}`}>{row.subject || '（无标题）'}</Link>
        <div style={{ color: 'var(--color-text-3)', fontSize: 12 }}>
          {row.ticket_no || `#${row.id}`}
          {row.category ? ` · ${row.category}` : ''}
        </div>
      </div>
    ),
  },
  {
    title: '状态',
    dataIndex: 'status',
    width: 110,
    render: (_: unknown, row: Ticket) => <TicketStatusTag status={row.status} />,
  },
  {
    title: '优先级',
    dataIndex: 'priority',
    width: 90,
    render: (_: unknown, row: Ticket) => <TicketPriorityTag priority={row.priority} />,
  },
  {
    title: '回复数',
    dataIndex: 'reply_count',
    width: 90,
    align: 'right',
    // 字段缺省按 0 展示；不据此推断「已解决」等语义
    render: (_: unknown, row: Ticket) => String(row.reply_count ?? 0),
  },
  {
    title: '最后回复',
    dataIndex: 'last_reply_at',
    width: 160,
    render: (_: unknown, row: Ticket) => formatTicketTime(row.last_reply_at),
  },
  {
    title: '创建时间',
    dataIndex: 'created_at',
    width: 160,
    render: (_: unknown, row: Ticket) => formatTicketTime(row.created_at),
  },
  {
    title: '附件',
    dataIndex: 'attachments',
    width: 90,
    render: (_: unknown, row: Ticket) =>
      row.attachments && row.attachments.length > 0 ? (
        <Tag>{String(row.attachments.length)} 个</Tag>
      ) : (
        <span style={{ color: 'var(--color-text-3)' }}>—</span>
      ),
  },
  {
    title: '操作',
    dataIndex: 'id',
    width: 100,
    render: (_: unknown, row: Ticket) => (
      <Link to={`/tickets/${encodeURIComponent(row.id)}`}>查看</Link>
    ),
  },
]

/**
 * 工单列表。
 *
 * 数据口径：`GET /api/v1/client/tickets` 由后端从 JWT 取 userID，前端**不传**
 * user_id——传了也不会被采信（越权防护在服务端）。
 *
 * 筛选与分页都在服务端做（`status` / `q` / `page`）。关键词 `q` 上限 100 字符
 * （OpenAPI maxLength），这里不截断也不做本地过滤——截断会让用户以为搜到了全部。
 *
 * 「输入中」与「已提交的查询词」分开存：输入框受控于 `keyword`，按回车/搜索按钮
 * 才写入 `q` 并回到第 1 页，避免每敲一个字就打一次接口。
 *
 * 后端 handler 可能尚未接线：查询失败走 `QueryErrorState`（404/403/5xx 分别
 * 给不同说明 + 重试），不会白屏。
 */
export function TicketListPage() {
  const navigate = useNavigate()
  const [page, setPage] = useState(1)
  const [status, setStatus] = useState<TicketStatus | ''>('')
  const [keyword, setKeyword] = useState('')
  const [q, setQ] = useState('')

  const { data, isPending, isError, error, refetch } = useQuery({
    queryKey: ['console', 'support', 'tickets', page, status, q],
    queryFn: () => listTickets({ page, status, q }),
  })

  const hasFilter = status !== '' || q !== ''

  const applySearch = () => {
    setQ(keyword.trim())
    setPage(1)
  }

  const resetFilters = () => {
    setStatus('')
    setKeyword('')
    setQ('')
    setPage(1)
  }

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <Card>
        <div style={{ display: 'flex', flexWrap: 'wrap', gap: 12, alignItems: 'center' }}>
          <Input.Search
            placeholder="搜索工单标题"
            style={{ width: 260 }}
            allowClear
            value={keyword}
            onChange={(value) => {
              setKeyword(value)
            }}
            onSearch={applySearch}
            onClear={() => {
              setKeyword('')
              setQ('')
              setPage(1)
            }}
          />
          <Select
            placeholder="全部状态"
            style={{ width: 160 }}
            allowClear
            options={STATUS_OPTIONS}
            // 空串表示「全部」：此时不传 value，让 placeholder 正常显示。
            // 传 value={undefined} 在 exactOptionalPropertyTypes 下类型不允许。
            {...(status === '' ? {} : { value: status })}
            onChange={(value: string | undefined) => {
              // 清空时 Arco 回调 undefined；用空串表示「全部」，避免把 'undefined' 传给后端
              setStatus((value as TicketStatus | undefined) ?? '')
              setPage(1)
            }}
          />
          <div style={{ flex: 1 }} />
          <Button type="primary" onClick={() => void navigate('/tickets/create')}>
            提交工单
          </Button>
        </div>
      </Card>

      <Card>
        {isPending ? (
          <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
        ) : isError ? (
          <QueryErrorState
            error={error}
            onRetry={() => {
              void refetch()
            }}
            fallbackText="工单列表加载失败"
          />
        ) : data.data.length === 0 ? (
          <div style={{ textAlign: 'center', padding: '40px 0' }}>
            <Empty description={hasFilter ? '没有符合条件的工单' : '还没有提交过工单'} />
            <div style={{ marginTop: 16 }}>
              {hasFilter ? (
                <Button onClick={resetFilters}>清除筛选条件</Button>
              ) : (
                <Button type="primary" onClick={() => void navigate('/tickets/create')}>
                  提交工单
                </Button>
              )}
            </div>
          </div>
        ) : (
          <Table<Ticket>
            rowKey="id"
            columns={columns}
            data={data.data}
            pagination={{
              current: data.meta.page,
              pageSize: data.meta.page_size,
              total: data.meta.total,
              showTotal: true,
              onChange: (p) => {
                setPage(p)
              },
            }}
            border={{ wrapper: true, cell: true }}
            scroll={{ x: 1000 }}
          />
        )}
      </Card>
    </div>
  )
}
