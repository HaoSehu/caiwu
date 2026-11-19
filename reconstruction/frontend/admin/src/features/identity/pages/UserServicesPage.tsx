import { useState } from 'react'
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { Button, Empty, Select, Space, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'
import { useNavigate, useParams } from 'react-router'

import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import { formatCents } from '@/shared/format/money'
import {
  cycleLabel,
  isServiceStatus,
  listUserServices,
  SERVICE_STATUSES,
  type AdminUserService,
  type ServiceStatus,
} from '../api'

/** 每页条数：后端 admin 默认 20，与列表页一致。 */
const PAGE_SIZE = 20

/**
 * 服务状态 → 展示文案与颜色。
 *
 * Record 键覆盖后端白名单全集：后端新增状态时这里编译期就会报错，
 * 而不是线上显示成一个没有说明的空白标签。
 */
const STATUS_META: Record<ServiceStatus, { label: string; color: string }> = {
  provisioning: { label: '开通中', color: 'arcoblue' },
  active: { label: '运行中', color: 'green' },
  suspended: { label: '已暂停', color: 'orange' },
  expired: { label: '已过期', color: 'red' },
  terminated: { label: '已终止', color: 'gray' },
  failed: { label: '异常', color: 'red' },
}

/**
 * 状态渲染。
 *
 * 后端对脏数据会输出 unknown（不在 SERVICE_STATUSES 里）。这里按原值回显，
 * 不强行映射到某个已知状态——把异常当成「运行中」会让客服误判。
 */
function renderStatus(status: string) {
  if (isServiceStatus(status)) {
    const meta = STATUS_META[status]
    return <Tag color={meta.color}>{meta.label}</Tag>
  }
  return <Tag>{status}</Tag>
}

const columns: TableColumnProps<AdminUserService>[] = [
  { title: '服务 ID', dataIndex: 'id', width: 90 },
  { title: '服务名', dataIndex: 'name' },
  { title: '域名', dataIndex: 'domain' },
  { title: '商品 ID', dataIndex: 'product_id', width: 100 },
  {
    title: '计费周期',
    dataIndex: 'billing_cycle',
    width: 110,
    render: (_: unknown, row: AdminUserService) => cycleLabel(row.billing_cycle),
  },
  {
    title: '金额',
    dataIndex: 'amount_cents',
    width: 130,
    align: 'right',
    // 金额一律走整数分格式化；不要 toFixed / parseFloat
    render: (_: unknown, row: AdminUserService) => formatCents(row.amount_cents),
  },
  {
    title: '状态',
    dataIndex: 'status',
    width: 100,
    render: (_: unknown, row: AdminUserService) => renderStatus(row.status),
  },
  {
    title: '到期时间',
    dataIndex: 'expires_at',
    width: 180,
    // null 表示「无到期时间」（如一次性服务），与「已过期」是两回事
    render: (_: unknown, row: AdminUserService) => row.expires_at ?? '—',
  },
  {
    title: '自动续费',
    dataIndex: 'auto_renew',
    width: 100,
    render: (_: unknown, row: AdminUserService) => (row.auto_renew ? '是' : '否'),
  },
  {
    title: '暂停原因',
    dataIndex: 'suspended_reason',
    width: 180,
    render: (_: unknown, row: AdminUserService) => row.suspended_reason ?? '—',
  },
]

/**
 * 会员服务实例列表 `/identity/users/:id/services`。
 *
 * 后端先校验会员存在再查服务：所以「空列表」确实代表该用户没有服务，
 * 而不是用户 ID 写错（后者会返回 404）。页面据此区分两种空态。
 *
 * 筛选走服务端：`status` 由后端白名单校验，前端不本地过滤——
 * 那样会在翻页时与服务端结果集不一致。
 */
export function UserServicesPage() {
  const { id } = useParams<{ id: string }>()
  const navigate = useNavigate()
  const userId = id ?? ''

  const [page, setPage] = useState(1)
  const [status, setStatus] = useState<ServiceStatus | 'all'>('all')

  const services = useQuery({
    queryKey: ['identity', 'user', userId, 'services', page, status],
    queryFn: () =>
      listUserServices(userId, {
        page,
        pageSize: PAGE_SIZE,
        ...(status === 'all' ? {} : { status }),
      }),
    enabled: userId !== '',
    // 翻页时保留上一页，避免整表闪成加载态
    placeholderData: keepPreviousData,
  })

  if (userId === '') {
    return <Empty description="缺少用户 ID" />
  }

  return (
    <div>
      <Space wrap style={{ marginBottom: 12 }}>
        <Button onClick={() => { void navigate(`/identity/users/${encodeURIComponent(userId)}`) }}>
          返回用户详情
        </Button>
        <Select
          style={{ width: 160 }}
          value={status}
          onChange={(value: unknown) => {
            // Arco 的 onChange 回传 any；未知值一律回到「全部」，不发非法请求
            setStatus(isServiceStatus(value) ? value : 'all')
            setPage(1)
          }}
          options={[
            { label: '全部状态', value: 'all' },
            ...SERVICE_STATUSES.map((item) => ({ label: STATUS_META[item].label, value: item })),
          ]}
        />
      </Space>

      {/* 加载与错误都保留上一次的表格：刷新失败时不该把已有数据整块清空 */}
      {services.isError && <ApiErrorBanner error={services.error} />}

      {services.isPending ? (
        <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
      ) : services.isError ? (
        // 详情页链接仍在上面，用户不至于卡死
        <Empty description="服务列表加载失败" />
      ) : services.data.data.length === 0 ? (
        <Empty description={status === 'all' ? '该用户暂无服务实例' : '当前筛选条件下没有服务'} />
      ) : (
        <Table<AdminUserService>
          rowKey="id"
          columns={columns}
          data={services.data.data}
          loading={services.isFetching}
          pagination={{
            current: services.data.meta.page,
            pageSize: services.data.meta.page_size,
            total: services.data.meta.total,
            showTotal: true,
            onChange: (pageNumber: number) => {
              setPage(pageNumber)
            },
          }}
          border={{ wrapper: true, cell: true }}
          scroll={{ x: 1400 }}
        />
      )}
    </div>
  )
}
