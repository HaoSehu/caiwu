import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Link } from 'react-router'
import { Button, Card, Empty, Input, Radio, Space, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import type { Page } from '@/api/client'

import { listServices, LIST_PAGE_SIZE } from '../api'
import { formatExpiresAt, serviceStatusLabel } from '../format'
import { ServiceQueryError } from '../components/ServiceQueryError'
import { ServiceStatusTag } from '../components/ServiceStatusTag'
import { ServiceGroupSummary } from '../components/ServiceGroupSummary'
import { SERVICE_STATUS_FILTERS } from '../types'
import type { ServiceInstance, ServiceStatusFilter } from '../types'

/**
 * 状态筛选选项：空串表示「全部」。
 *
 * 值来自 `SERVICE_STATUS_FILTERS`（与 OpenAPI 的 `status` 枚举一致），
 * 文案复用 `serviceStatusLabel`——避免页面里再抄一份状态中文名，
 * 否则加了新状态会漏改这一处。
 */
const STATUS_OPTIONS: { label: string; value: ServiceStatusFilter | '' }[] = [
  { label: '全部', value: '' },
  ...SERVICE_STATUS_FILTERS.map((value) => ({
    label: serviceStatusLabel(value),
    value,
  })),
]

const columns: TableColumnProps<ServiceInstance>[] = [
  {
    title: '服务',
    dataIndex: 'name',
    width: 240,
    render: (_: unknown, row: ServiceInstance) => (
      <div style={{ minWidth: 0 }}>
        <Link to={`/services/${encodeURIComponent(row.id)}`}>{row.name}</Link>
        {row.hostname ? (
          <div style={{ color: 'var(--color-text-3)', fontSize: 12, marginTop: 2 }}>
            {row.hostname}
          </div>
        ) : null}
      </div>
    ),
  },
  {
    title: '分组',
    dataIndex: 'menu_name',
    width: 130,
    render: (_: unknown, row: ServiceInstance) => row.menu_name ?? row.menu_code,
  },
  {
    title: '规格',
    dataIndex: 'spec_summary',
    render: (_: unknown, row: ServiceInstance) => row.spec_summary ?? '—',
  },
  {
    title: '状态',
    dataIndex: 'status',
    width: 100,
    render: (_: unknown, row: ServiceInstance) => <ServiceStatusTag status={row.status} />,
  },
  {
    title: '到期时间',
    dataIndex: 'expires_at',
    width: 170,
    // 已过期的服务在列表里仍需可见（历史凭证），但到期时间标红以示区别
    render: (_: unknown, row: ServiceInstance) => (
      <span
        style={{
          color: row.status === 'expired' ? 'var(--color-danger-6)' : undefined,
        }}
      >
        {formatExpiresAt(row.expires_at)}
      </span>
    ),
  },
  {
    title: '自动续费',
    dataIndex: 'auto_renew',
    width: 100,
    render: (_: unknown, row: ServiceInstance) =>
      row.auto_renew === true ? <Tag color="green">已开启</Tag> : <Tag>未开启</Tag>,
  },
  {
    title: '操作',
    dataIndex: 'id',
    width: 140,
    render: (_: unknown, row: ServiceInstance) => {
      // fail-closed：只有后端明确给出 renew=true 才显示续费入口，
      // 前端不按「服务类型」自行推测（allowed_actions 由控制台模板决定）
      const canRenew = row.allowed_actions?.renew === true
      return (
        <Space size={4}>
          <Link to={`/services/${encodeURIComponent(row.id)}`}>详情</Link>
          {canRenew ? (
            <Link to={`/services/${encodeURIComponent(row.id)}/renew`}>续费</Link>
          ) : null}
        </Space>
      )
    },
  },
]

/**
 * 服务实例列表（「我的服务」）。
 *
 * 数据源：`GET /api/v1/client/services?group_by=none`。
 *
 * 三个刻意的取舍：
 *   1. **分组概览单独查询、失败不阻塞列表**。overview 是辅助信息（各菜单计数），
 *      它 503 时列表仍应可用；把两者塞进一个查询会让整体一起挂掉。
 *   2. **不做服务端分组展示**：列表接口没有 `menu_code` 过滤参数，
 *      做「点分组筛选」只能是假交互；分组口径改由概览区展示计数。
 *   3. **翻页保留旧数据**（`keepPreviousData`），避免每翻一页整表闪成 loading。
 */
export function ServiceListPage() {
  const [page, setPage] = useState(1)
  const [status, setStatus] = useState<ServiceStatusFilter | ''>('')
  const [keyword, setKeyword] = useState('')
  /** 已提交的搜索词（与输入框分离，避免每敲一个字就打一次接口） */
  const [q, setQ] = useState('')

  const query = useQuery({
    queryKey: ['console', 'services', 'list', page, status, q],
    queryFn: () =>
      listServices({
        page,
        status,
        q,
      }),
    // 翻页时沿用上一页数据，只有首屏才整页 loading
    placeholderData: (previous: Page<ServiceInstance> | undefined) => previous,
  })

  function applyFilters(nextStatus: ServiceStatusFilter | '', nextQ: string): void {
    setStatus(nextStatus)
    setQ(nextQ)
    setPage(1)
  }

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
        <h2 style={{ margin: 0, fontSize: 18, fontWeight: 500 }}>我的服务</h2>
        <p style={{ margin: 0, color: 'var(--color-text-2)' }}>
          查看已开通的实例、到期时间，并对即将到期的服务发起续费。
        </p>
      </div>

      {/* 概览失败只降级为一行说明，不覆盖列表 */}
      <ServiceGroupSummary />

      <Card bodyStyle={{ padding: 12 }}>
        <div
          style={{
            display: 'flex',
            flexWrap: 'wrap',
            gap: 12,
            alignItems: 'center',
            justifyContent: 'space-between',
          }}
        >
          <Radio.Group
            type="button"
            size="small"
            value={status}
            onChange={(value) => {
              const next = STATUS_OPTIONS.find((item) => item.value === value)?.value
              applyFilters(next ?? '', q)
            }}
            options={STATUS_OPTIONS.map((item) => ({ label: item.label, value: item.value }))}
          />
          <Input.Search
            allowClear
            placeholder="按名称 / 主机名 / ID 搜索"
            value={keyword}
            onChange={(value) => {
              setKeyword(value)
              // 清空输入框时立即恢复全量，不必再点搜索
              if (value === '') applyFilters(status, '')
            }}
            onSearch={(value) => {
              applyFilters(status, value.trim())
            }}
            style={{ width: 260, maxWidth: '100%' }}
          />
        </div>
      </Card>

      {query.isPending ? (
        <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
      ) : query.isError ? (
        <ServiceQueryError
          error={query.error}
          onRetry={() => {
            void query.refetch()
          }}
        />
      ) : query.data.data.length === 0 ? (
        <Card>
          <Empty
            description={
              status || q
                ? '没有符合筛选条件的服务，试试放宽条件。'
                : '还没有已开通的服务。'
            }
          />
          {status || q ? (
            <div style={{ textAlign: 'center', marginTop: 12 }}>
              <Button
                onClick={() => {
                  setKeyword('')
                  applyFilters('', '')
                }}
              >
                清除筛选
              </Button>
            </div>
          ) : null}
        </Card>
      ) : (
        <Card bodyStyle={{ padding: 0 }}>
          <Table<ServiceInstance>
            rowKey="id"
            columns={columns}
            data={query.data.data}
            pagination={{
              current: query.data.meta.page,
              pageSize: query.data.meta.page_size || LIST_PAGE_SIZE,
              total: query.data.meta.total,
              showTotal: true,
              onChange: (p) => {
                setPage(p)
              },
            }}
            border={{ wrapper: true, cell: true }}
            scroll={{ x: 1000 }}
            noDataElement="暂无服务"
          />
        </Card>
      )}
    </div>
  )
}
