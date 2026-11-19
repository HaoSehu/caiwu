import { useQuery } from '@tanstack/react-query'
import { Button, Empty, Space, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'
import { useNavigate } from 'react-router'

import { formatCents } from '@/shared/format/money'
import { listUsers, type AdminUser, type UserStatus, type UserVerificationStatus } from '../api'

/** 每页条数：后端 admin 默认 20。 */
const PAGE_SIZE = 20

/** 账户状态文案。unknown 如实显示「未知」——它与「已禁用」对运营的含义相反。 */
const STATUS_META: Record<UserStatus, { label: string; color: string }> = {
  active: { label: '正常', color: 'green' },
  disabled: { label: '已禁用', color: 'red' },
  unknown: { label: '未知', color: 'gray' },
}

/** 会员视图的实名状态（none/pending/verified/failed/unknown）。 */
const VERIFICATION_META: Record<UserVerificationStatus, { label: string; color: string }> = {
  none: { label: '未提交', color: 'gray' },
  pending: { label: '待审核', color: 'orange' },
  verified: { label: '已认证', color: 'green' },
  failed: { label: '认证失败', color: 'red' },
  unknown: { label: '未知', color: 'gray' },
}

/**
 * 列定义。
 *
 * 操作列用 button + navigate 而不是 `<Link>` 包按钮：Arco 的 Button 渲染成
 * `<button>`，外面再套 `<a>` 会产生「按钮里嵌链接」的无效嵌套，键盘与
 * 读屏器的语义都会乱。
 *
 * 参数类型写成 `(path: string) => void`：react-router 的 navigate 返回
 * Promise，不显式标注会让 eslint 在 `columns=` 处报 no-misused-promises。
 */
function buildColumns(navigate: (path: string) => void): TableColumnProps<AdminUser>[] {
  return [
    { title: 'ID', dataIndex: 'id', width: 90 },
    { title: '账号', dataIndex: 'account' },
    { title: '展示名', dataIndex: 'display_name' },
    {
      title: '手机号',
      dataIndex: 'phone_masked',
      width: 140,
      render: (_: unknown, row: AdminUser) => row.phone_masked ?? '—',
    },
    {
      title: '实名',
      dataIndex: 'verification_status',
      width: 110,
      render: (_: unknown, row: AdminUser) => {
        const meta = VERIFICATION_META[row.verification_status]
        return <Tag color={meta.color}>{meta.label}</Tag>
      },
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 100,
      render: (_: unknown, row: AdminUser) => {
        const meta = STATUS_META[row.status]
        return <Tag color={meta.color}>{meta.label}</Tag>
      },
    },
    {
      title: '累计消费',
      dataIndex: 'total_sales_cents',
      width: 130,
      align: 'right',
      // 金额走整数分格式化，禁止 toFixed / parseFloat
      render: (_: unknown, row: AdminUser) => formatCents(row.total_sales_cents),
    },
    { title: '注册时间', dataIndex: 'created_at', width: 180 },
    {
      title: '操作',
      // key 必须显式给：Arco 默认用 dataIndex 作列的 React key，
      // 操作列复用 'id' 会与第一列「ID」撞 key（控制台报 duplicate key）。
      key: 'actions',
      dataIndex: 'id',
      width: 150,
      fixed: 'right',
      render: (_: unknown, row: AdminUser) => (
        <Space size={4}>
          <Button
            type="text"
            size="small"
            onClick={() => {
              navigate(`/identity/users/${encodeURIComponent(row.id)}`)
            }}
          >
            详情
          </Button>
          <Button
            type="text"
            size="small"
            onClick={() => {
              navigate(`/identity/users/${encodeURIComponent(row.id)}/services`)
            }}
          >
            服务
          </Button>
        </Space>
      ),
    },
  ]
}

/**
 * 用户列表。
 *
 * 后端接口已就绪（`GET /api/v1/admin/identity/users`），
 * 字段以 internal/identity/http.go 的 `adminUserDTO` 为准（见 ../api.ts）。
 */
export function UserListPage() {
  const navigate = useNavigate()
  const { data, isPending, isError, error } = useQuery({
    queryKey: ['identity', 'users', 1],
    queryFn: () => listUsers({ page: 1, pageSize: PAGE_SIZE }),
  })

  if (isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
  }
  if (isError) {
    return <Empty description={error instanceof Error ? error.message : '加载失败'} />
  }
  if (data.data.length === 0) {
    return <Empty description="暂无用户" />
  }

  return (
    <Table<AdminUser>
      rowKey="id"
      // 包一层丢掉 navigate 的 Promise 返回值：useNavigate 的签名可能是
      // `(to) => Promise<void>`，直接当 `(path) => void` 传会触发 no-misused-promises
      columns={buildColumns((path) => {
        void navigate(path)
      })}
      data={data.data}
      pagination={{
        current: data.meta.page,
        pageSize: data.meta.page_size,
        total: data.meta.total,
        showTotal: true,
      }}
      border={{ wrapper: true, cell: true }}
      scroll={{ x: 1300 }}
    />
  )
}
