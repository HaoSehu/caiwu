import { useState } from 'react'
import type { ReactNode } from 'react'
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { Empty, Input, Select, Space, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import { formatCents } from '@/shared/format/money'
import {
  cycleLabel,
  isProductStatus,
  listProducts,
  type ProductDTO,
  type ProductStatus,
} from '../api'

/** 状态 → 标签。文案用运营口径，不直接透出后端枚举。 */
const STATUS_META: Record<ProductStatus, { label: string; color: string }> = {
  on_sale: { label: '在售', color: 'green' },
  off_sale: { label: '已下架', color: 'gray' },
  sold_out: { label: '已售罄', color: 'orange' },
}

/** 展示顺序固定，避免对象键顺序随运行时变化导致金额列上下跳动。 */
const CYCLE_ORDER = [
  'monthly',
  'quarterly',
  'semiannually',
  'annually',
  'biennially',
  'triennially',
  'onetime',
]

/**
 * 库存：`-1` 是「不限」的哨兵值（与建表注释一致），
 * 直接渲染会让运营误以为库存是脏数据。
 */
function formatStock(stock: number): string {
  return stock === -1 ? '不限' : String(stock)
}

/**
 * 售价：一个商品可挂多个计费周期，逐行列出。
 *
 * 只展示后端给出的周期，**不**为缺失周期补 0——
 * 缺失意味着该周期不可购买，补 0 会让人误判成免费。
 */
function renderPricing(pricing: Record<string, number>): ReactNode {
  const cycles = Object.keys(pricing).sort((a, b) => {
    const ai = CYCLE_ORDER.indexOf(a)
    const bi = CYCLE_ORDER.indexOf(b)
    return (ai === -1 ? CYCLE_ORDER.length : ai) - (bi === -1 ? CYCLE_ORDER.length : bi)
  })
  if (cycles.length === 0) {
    return <span style={{ color: 'var(--color-text-3)' }}>未定价</span>
  }
  return (
    <div>
      {cycles.map((cycle) => (
        <div key={cycle}>
          {formatCents(pricing[cycle] ?? 0)} / {cycleLabel(cycle)}
        </div>
      ))}
    </div>
  )
}

const columns: TableColumnProps<ProductDTO>[] = [
  { title: 'ID', dataIndex: 'id', width: 110 },
  {
    title: '名称',
    dataIndex: 'name',
    // 有自定义展示名时两行都给出：运营认的是展示名，排查问题时需要内部 name
    render: (_, row) =>
      row.display_name ? (
        <div>
          <div>{row.display_name}</div>
          <div style={{ color: 'var(--color-text-3)', fontSize: 12 }}>{row.name}</div>
        </div>
      ) : (
        row.name
      ),
  },
  { title: '类型', dataIndex: 'product_type', width: 130 },
  {
    title: '状态',
    dataIndex: 'status',
    width: 100,
    render: (_, row) => {
      // status 是后端派生值（上架 + 售罄 → sold_out）。先收窄再查表，
      // 未知值原样展示——宁可看起来奇怪，也不要硬套成「在售」给出错误结论。
      if (!isProductStatus(row.status)) {
        return <Tag>{row.status}</Tag>
      }
      const meta = STATUS_META[row.status]
      return <Tag color={meta.color}>{meta.label}</Tag>
    },
  },
  {
    title: '售价',
    dataIndex: 'pricing_cents',
    width: 180,
    render: (_, row) => renderPricing(row.pricing_cents),
  },
  {
    title: '库存',
    dataIndex: 'stock',
    width: 90,
    align: 'right',
    render: (_, row) => formatStock(row.stock),
  },
  { title: '排序', dataIndex: 'sort_order', width: 80, align: 'right' },
]

/**
 * 管理端商品列表。
 *
 * 与官网 `/site/products` 的关键差异：这里默认含下架商品，
 * 运营核查下架商品时不该再额外加开关。当前后端只有只读端点，故本页无写操作。
 */
export function ProductListPage() {
  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = useState(20)
  const [status, setStatus] = useState<ProductStatus | ''>('')
  // 分组 ID 用草稿态、回车/失焦才提交：逐字符请求既打后端又无意义
  const [groupIdDraft, setGroupIdDraft] = useState('')
  const [groupId, setGroupId] = useState('')

  const { data, isPending, isFetching, isError, error } = useQuery({
    queryKey: ['catalog', 'products', page, pageSize, status, groupId],
    queryFn: () =>
      listProducts({
        page,
        pageSize,
        status: status === '' ? undefined : status,
        groupId,
      }),
    // 翻页时保留上一页数据，避免表格在每次请求之间闪成空白
    placeholderData: keepPreviousData,
  })

  /** 任何筛选条件变化都回到第 1 页，否则会停在已超出范围的页码上。 */
  function applyFilters(nextStatus: ProductStatus | '', nextGroupId: string) {
    setStatus(nextStatus)
    setGroupId(nextGroupId)
    setPage(1)
  }

  const filterBar = (
    <Space style={{ marginBottom: 12 }} wrap>
      <Select
        style={{ width: 160 }}
        placeholder="全部状态"
        allowClear
        value={status}
        onChange={(value: unknown) => {
          // allowClear 清空时给 undefined，统一归一到 ''
          applyFilters(isProductStatus(value) ? value : '', groupId)
        }}
        options={[
          { label: '在售', value: 'on_sale' },
          { label: '已下架', value: 'off_sale' },
          { label: '已售罄', value: 'sold_out' },
        ]}
      />
      <Input
        style={{ width: 200 }}
        placeholder="分组 ID"
        value={groupIdDraft}
        // 只留数字：分组 ID 是 uint64，先在前端挡住非法字符，
        // 比让后端返回 422 再解析 problem+json 更直接
        onChange={(value: string) => {
          setGroupIdDraft(value.replace(/\D/g, ''))
        }}
        onPressEnter={() => {
          applyFilters(status, groupIdDraft)
        }}
        onBlur={() => {
          applyFilters(status, groupIdDraft)
        }}
        allowClear
      />
    </Space>
  )

  // 首次加载也渲染筛选条：用户不必等数据回来才能改条件
  if (isPending) {
    return (
      <div>
        {filterBar}
        <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
      </div>
    )
  }

  if (isError) {
    return (
      <div>
        {filterBar}
        <ApiErrorBanner error={error} />
        {/* ApiErrorBanner 只渲染 ApiError；网络中断等非 ApiError 需要兜底文案 */}
        <Empty description={error instanceof Error ? error.message : '加载失败'} />
      </div>
    )
  }

  return (
    <div>
      {filterBar}
      <Table<ProductDTO>
        rowKey="id"
        columns={columns}
        data={data.data}
        loading={isFetching}
        noDataElement={<Empty description="没有符合条件的商品" />}
        pagination={{
          current: data.meta.page,
          pageSize: data.meta.page_size,
          total: data.meta.total,
          showTotal: true,
          showJumper: true,
          onChange: (nextPage, nextPageSize) => {
            setPage(nextPage)
            setPageSize(nextPageSize)
          },
        }}
        border={{ wrapper: true, cell: true }}
        scroll={{ x: 1000 }}
      />
    </div>
  )
}
