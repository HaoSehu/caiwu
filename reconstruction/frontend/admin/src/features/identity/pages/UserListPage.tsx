import { useQuery } from '@tanstack/react-query'
import { Empty, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { getJSON } from '@/api/client'
import type { Page } from '@/api/client'

interface UserRow {
  /**
   * **ID 是字符串**：后端把 uint64 序列化成 string（避免 JS number 的
   * 53 位精度上限）。声明成 number 会在 id > 2^53 时静默丢精度。
   */
  id: string
  /** 登录账号（后端 adminUserDTO.account；**没有** email 字段：完整邮箱属 PII，本域不外发） */
  account: string
  /** 展示名（后端 adminUserDTO.display_name，非昵称 nickname） */
  display_name: string
  /** 脱敏手机号；无则 null */
  phone_masked: string | null
  customer_type: string
  verification_status: string
  verified: boolean
  /** 账户状态：active / disabled；后端对意外值输出 unknown */
  status: string
  /** 累计消费（整数分；前端只展示，不参与运算） */
  total_sales_cents: number
  created_at: string
}

const columns: TableColumnProps<UserRow>[] = [
  { title: 'ID', dataIndex: 'id', width: 90 },
  { title: '账号', dataIndex: 'account' },
  { title: '展示名', dataIndex: 'display_name' },
  {
    title: '状态',
    dataIndex: 'status',
    width: 100,
    render: (_: unknown, row: UserRow) =>
      row.status === 'active' ? (
        <Tag color="green">正常</Tag>
      ) : row.status === 'disabled' ? (
        <Tag color="red">已禁用</Tag>
      ) : (
        // 后端 userStatusLabel 对意外取值输出 "unknown"：如实展示「未知」，
        // 不把它当成「已禁用」（两者对运营的含义完全相反）
        <Tag>未知</Tag>
      ),
  },
  { title: '注册时间', dataIndex: 'created_at', width: 180 },
]

/**
 * 用户列表。
 *
 * 后端接口已就绪（`GET /api/v1/admin/identity/users`），
 * 字段以 internal/identity/http.go 的 DTO 为准。
 */
export function UserListPage() {
  const { data, isPending, isError, error } = useQuery({
    queryKey: ['identity', 'users', 1],
    queryFn: () =>
      getJSON<Page<UserRow>>('/api/v1/admin/identity/users', {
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
    return <Empty description="暂无用户" />
  }

  return (
    <Table<UserRow>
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
    />
  )
}
