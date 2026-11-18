import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Empty, Select, Space, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import type { DeliveryDTO, DeliveryStatus } from '../api'
import {
  DELIVERY_STATUS_OPTIONS,
  channelLabel,
  deliveryStatusColor,
  deliveryStatusLabel,
  isDeliveryStatus,
  listDeliveries,
  retryDelivery,
} from '../api'

const PAGE_SIZE = 20

const STATUS_FILTERS: { value: DeliveryStatus | ''; label: string }[] = [
  { value: '', label: '全部状态' },
  ...DELIVERY_STATUS_OPTIONS,
]

/**
 * Arco Select 的 onChange 是 `(value: any, ...)`，在 strictTypeChecked 下
 * 直接使用 any 会命中 no-unsafe-argument，因此按 unknown 接收后收窄。
 */
function asStatusFilter(value: unknown): DeliveryStatus | '' | null {
  if (value === '') return ''
  return isDeliveryStatus(value) ? value : null
}

/**
 * 零值时间识别。
 *
 * 后端 `formatTime` 对零值 `time.Time` 输出 `0001-01-01T00:00:00Z`，
 * `next_attempt_at` 为空时就是它。直接渲染会显示成一个荒谬的日期，
 * 因此单独判定为「未排期」。
 */
function isZeroTime(iso: string): boolean {
  return iso.startsWith('0001-01-01')
}

/** RFC 3339 → 本地时间展示；无效值原样回显，避免静默吞掉后端异常数据。 */
function formatTime(iso: string): string {
  if (iso === '' || isZeroTime(iso)) return '—'
  const ts = Date.parse(iso)
  if (Number.isNaN(ts)) return iso
  return new Date(ts).toLocaleString('zh-CN', { hour12: false })
}

const columns: TableColumnProps<DeliveryDTO>[] = [
  // 所有 ID 均为后端序列化的字符串，原样展示
  { title: 'ID', dataIndex: 'id', width: 90 },
  { title: '接收者 ID', dataIndex: 'recipient_id', width: 120 },
  {
    title: '渠道',
    dataIndex: 'channel',
    width: 100,
    // channel_name 是后端给的中文名，可能为空串；为空时回退到枚举文案
    render: (_: unknown, row: DeliveryDTO) => (
      <Tag>{row.channel_name !== '' ? row.channel_name : channelLabel(row.channel)}</Tag>
    ),
  },
  {
    title: '状态',
    dataIndex: 'status',
    width: 130,
    render: (_: unknown, row: DeliveryDTO) => (
      <Tag color={deliveryStatusColor(row.status)}>{deliveryStatusLabel(row.status)}</Tag>
    ),
  },
  { title: '尝试次数', dataIndex: 'attempts', width: 110, align: 'right' },
  {
    title: '下次尝试时间',
    dataIndex: 'next_attempt_at',
    width: 190,
    render: (_: unknown, row: DeliveryDTO) => formatTime(row.next_attempt_at),
  },
]

/**
 * 投递记录列表（管理端排障视图）。
 *
 * **payload 密文不该出现在本页**：后端 `deliveryDTO` 刻意不映射
 * `PayloadEncrypted`（收件地址与渲染结果密文）。若在这里看到 payload 字段，
 * 说明后端 DTO 映射出了 bug，应报障而不是在页面上展示——密文进响应即泄露。
 * 本页与 `api.ts` 的 `DeliveryDTO` 都不声明该字段。
 */
export function DeliveryListPage() {
  const [page, setPage] = useState(1)
  const [status, setStatus] = useState<DeliveryStatus | ''>('')
  const queryClient = useQueryClient()

  const { data, isPending, isError, error } = useQuery({
    queryKey: ['notification', 'deliveries', page, status],
    queryFn: () =>
      listDeliveries({
        page,
        page_size: PAGE_SIZE,
        ...(status === '' ? {} : { status }),
      }),
  })

  const retry = useMutation({
    mutationFn: (id: string) => retryDelivery(id),
    onSuccess: () => {
      // 重试后该条状态与尝试次数会变（worker 又会继续推进），
      // 必须让列表失效重新拉取，否则页面停在「失败」误导运营重复点击
      void queryClient.invalidateQueries({ queryKey: ['notification', 'deliveries'] })
    },
    // 错误由 retry.error 渲染，这里不弹 toast（避免一闪而过、不可复制 trace_id）
    onError: () => {
      /* 见下方 ApiErrorBanner */
    },
  })

  const filterBar = (
    <Space style={{ marginBottom: 12 }}>
      <Select
        value={status}
        options={STATUS_FILTERS}
        style={{ width: 160 }}
        onChange={(value: unknown) => {
          const next = asStatusFilter(value)
          if (next === null) return
          setStatus(next)
          // 换筛选回到第一页，否则第 N 页可能已无数据
          setPage(1)
        }}
      />
    </Space>
  )

  if (isPending) {
    return (
      <>
        {filterBar}
        <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
      </>
    )
  }

  if (isError) {
    return (
      <>
        {filterBar}
        <ApiErrorBanner error={error} />
        <Empty description="投递记录加载失败" />
      </>
    )
  }

  // 操作列依赖 mutation 状态，因此在数据就绪后再拼列（避免把 hook 塞进 render）
  const actionColumn: TableColumnProps<DeliveryDTO> = {
    title: '操作',
    width: 100,
    render: (_: unknown, row: DeliveryDTO) =>
      // 只有 failed 可重试：unknown 是终态且重发有重复发码/重复计费风险，
      // 后端会拒绝；前端不渲染按钮以免诱导点击
      row.status === 'failed' ? (
        <Button
          size="small"
          type="text"
          loading={retry.isPending && retry.variables === row.id}
          onClick={() => {
            retry.mutate(row.id)
          }}
        >
          重试
        </Button>
      ) : (
        '—'
      ),
  }

  return (
    <>
      {filterBar}
      {retry.isError && <ApiErrorBanner error={retry.error} />}
      {data.data.length === 0 ? (
        <Empty description="没有符合条件的投递记录" />
      ) : (
        <Table<DeliveryDTO>
          rowKey="id"
          columns={[...columns, actionColumn]}
          data={data.data}
          pagination={{
            current: data.meta.page,
            pageSize: data.meta.page_size,
            total: data.meta.total,
            showTotal: true,
            onChange: (nextPage) => {
              setPage(nextPage)
            },
          }}
          border={{ wrapper: true, cell: true }}
          scroll={{ x: 1000 }}
        />
      )}
    </>
  )
}
