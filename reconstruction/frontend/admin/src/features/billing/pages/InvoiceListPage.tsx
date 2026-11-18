import { useMemo, useState } from 'react'
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Empty, Input, Select, Space, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { formatCents } from '@/shared/format/money'
import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import {
  claimRefundInvoice,
  isInvoiceStatus,
  listRequiringRefundInvoices,
  type InvoiceRow,
  type InvoiceStatus,
  type RequiresRefundState,
} from '../api'

/** 账单状态的展示文案与颜色。Record 键全 → 后端新增状态时编译期就会报错。 */
const STATUS_META: Record<InvoiceStatus, { label: string; color: string }> = {
  unpaid: { label: '未支付', color: 'orange' },
  paid: { label: '已支付', color: 'green' },
  cancelled: { label: '已取消', color: 'gray' },
  refunded: { label: '已退款', color: 'blue' },
}

/** 待退款处理状态的展示文案与颜色。**只有 flagged 需要人动手。** */
const REFUND_STATE_META: Record<RequiresRefundState, { label: string; color: string }> = {
  none: { label: '未标记', color: 'gray' },
  flagged: { label: '待处理', color: 'red' },
  in_progress: { label: '处理中', color: 'orange' },
  resolved: { label: '已退款', color: 'green' },
  offset: { label: '已冲抵', color: 'arcoblue' },
  cleared: { label: '已清除', color: 'gray' },
}

/** 单次拉取条数选项。后端上限 100，越界会被静默归一到 50，所以只给合法值。 */
const LIMIT_OPTIONS = [20, 50, 100]

const columns: TableColumnProps<InvoiceRow>[] = [
  { title: 'ID', dataIndex: 'id', width: 90 },
  { title: '账单号', dataIndex: 'invoice_no', width: 200 },
  { title: '用户 ID', dataIndex: 'user_id', width: 110 },
  {
    title: '应付',
    dataIndex: 'payable_cents',
    width: 130,
    align: 'right',
    // 应付是「已扣优惠后该收多少」；不要拿 amount_cents（目录价）顶替，
    // 否则有优惠的账单会一直显示成多收钱。
    render: (_: unknown, row: InvoiceRow) => formatCents(row.payable_cents),
  },
  {
    title: '已付',
    dataIndex: 'paid_cents',
    width: 130,
    align: 'right',
    render: (_: unknown, row: InvoiceRow) => formatCents(row.paid_cents),
  },
  {
    title: '状态',
    dataIndex: 'status',
    width: 110,
    render: (_: unknown, row: InvoiceRow) => (
      <Tag color={STATUS_META[row.status].color}>{STATUS_META[row.status].label}</Tag>
    ),
  },
  {
    title: '待退款状态',
    dataIndex: 'requires_refund_state',
    width: 130,
    render: (_: unknown, row: InvoiceRow) => (
      <Tag color={REFUND_STATE_META[row.requires_refund_state].color}>
        {REFUND_STATE_META[row.requires_refund_state].label}
      </Tag>
    ),
  },
]

/**
 * 待退款账单人工队列。
 *
 * 这个页面对应的**不是分页列表**：`GET /admin/billing/invoices/requiring-refund`
 * 只按 `requires_refund_state = 'flagged'` 取前 `limit` 条，服务层不返回总数。
 * 所以：
 *   - 页面上的「共 N 条」只代表**本次已加载**的条数，不能当作积压量；
 *   - 分页是前端对已加载快照切页，不会去服务端翻页（那样会重复拉到同一批）。
 * 真正的积压统计要等后端提供 count 接口，这里不伪造。
 */
export function InvoiceListPage() {
  const queryClient = useQueryClient()
  const [limit, setLimit] = useState(50)
  const [keyword, setKeyword] = useState('')
  const [status, setStatus] = useState<InvoiceStatus | 'all'>('all')
  const [page, setPage] = useState(1)

  const { data, isPending, isError, error, isFetching } = useQuery({
    // limit 进 key：改条数必须重新拉，而不是复用旧快照切页
    queryKey: ['billing', 'invoices', 'requiring-refund', limit],
    queryFn: () => listRequiringRefundInvoices(limit),
    // 切条数时保留上一批数据，避免表格整体闪成加载态
    placeholderData: keepPreviousData,
  })

  const claim = useMutation({
    mutationFn: (invoiceId: string) => claimRefundInvoice(invoiceId),
    // 认领改的是服务端状态，成功后必须重拉，否则按钮还停在可点状态
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ['billing', 'invoices', 'requiring-refund'] })
    },
  })

  // 筛选在前端做：接口没有筛选参数，本地过滤不会与后端语义打架
  const rows = useMemo(() => {
    const list = data ?? []
    const kw = keyword.trim().toLowerCase()
    return list.filter((row) => {
      if (status !== 'all' && row.status !== status) return false
      if (kw === '') return true
      // 账单号与用户 ID 都能搜：运营手里往往只有一个用户 ID
      return row.invoice_no.toLowerCase().includes(kw) || row.user_id.includes(kw)
    })
  }, [data, keyword, status])

  if (isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
  }

  return (
    <div>
      {/* 错误与加载提示常驻顶部：刷新失败时不要清空已有表格，让人还能看到旧数据 */}
      {isError && <ApiErrorBanner error={error} />}
      {claim.isError && <ApiErrorBanner error={claim.error} />}

      <Space style={{ marginBottom: 12 }} wrap>
        <Input
          allowClear
          placeholder="账单号 / 用户 ID"
          style={{ width: 240 }}
          value={keyword}
          onChange={(value: string) => {
            setKeyword(value)
            setPage(1)
          }}
        />
        <Select
          style={{ width: 160 }}
          value={status}
          onChange={(value: unknown) => {
            // Arco 的 onChange 回传 any；这里显式收窄，未知值当作「全部」
            setStatus(isInvoiceStatus(value) ? value : 'all')
            setPage(1)
          }}
          options={[
            { label: '全部状态', value: 'all' },
            { label: '未支付', value: 'unpaid' },
            { label: '已支付', value: 'paid' },
            { label: '已取消', value: 'cancelled' },
            { label: '已退款', value: 'refunded' },
          ]}
        />
        <Select
          style={{ width: 140 }}
          value={limit}
          onChange={(value: unknown) => {
            // 只接受预设值：后端对越界 limit 会静默回落到 50，前端给非法值会让人困惑
            if (typeof value === 'number' && LIMIT_OPTIONS.includes(value)) {
              setLimit(value)
              setPage(1)
            }
          }}
          options={LIMIT_OPTIONS.map((n) => ({ label: `最多 ${n} 条`, value: n }))}
        />
        <Button
          loading={isFetching}
          onClick={() => {
            void queryClient.invalidateQueries({ queryKey: ['billing', 'invoices', 'requiring-refund'] })
          }}
        >
          刷新
        </Button>
      </Space>

      {rows.length === 0 ? (
        <Empty description={data && data.length > 0 ? '当前筛选条件下没有账单' : '暂无待退款账单'} />
      ) : (
        <Table<InvoiceRow>
          rowKey="id"
          columns={[
            ...columns,
            {
              title: '操作',
              dataIndex: 'id',
              width: 110,
              render: (_: unknown, row: InvoiceRow) => (
                <Button
                  type="text"
                  size="small"
                  // 只有 flagged 可认领：其余状态要么已被人认领，要么流程已结束
                  disabled={row.requires_refund_state !== 'flagged'}
                  loading={claim.isPending && claim.variables === row.id}
                  onClick={() => {
                    claim.mutate(row.id)
                  }}
                >
                  认领
                </Button>
              ),
            },
          ]}
          data={rows}
          pagination={{
            current: page,
            pageSize: 20,
            total: rows.length,
            // 文案刻意写「已加载」：接口不返回 total，这不是积压总量
            showTotal: (total: number) => `已加载 ${String(total)} 条`,
            onChange: (pageNumber: number) => {
              setPage(pageNumber)
            },
          }}
          border={{ wrapper: true, cell: true }}
          scroll={{ x: 1100 }}
        />
      )}
    </div>
  )
}
