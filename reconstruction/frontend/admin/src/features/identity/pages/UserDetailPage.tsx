import { useQuery } from '@tanstack/react-query'
import {
  Button,
  Card,
  Descriptions,
  Empty,
  Grid,
  Space,
  Spin,
  Table,
  Tag,
} from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'
import type { ReactNode } from 'react'
import { Link, useNavigate, useParams } from 'react-router'

import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import { formatCents } from '@/shared/format/money'
import {
  customerTypeLabel,
  displayIdCard,
  getLatestCashLedger,
  getUser,
  listUserRecentOrders,
  type AdminUser,
  type LatestCashLedger,
  type UserOrderRow,
  type UserVerificationStatus,
} from '../api'

const { Row, Col } = Grid

const USER_STATUS_META: Record<string, { label: string; color: string }> = {
  active: { label: '正常', color: 'green' },
  disabled: { label: '已禁用', color: 'red' },
  // 后端对意外值输出 unknown：如实展示「未知」，不能当成已禁用
  unknown: { label: '未知', color: 'gray' },
}

/**
 * 会员视图的实名状态（none/pending/verified/failed/unknown）。
 *
 * 与审核列表的 approved/rejected 是两套词汇，不要混用——这里刻意单独定义。
 */
const VERIFICATION_META: Record<UserVerificationStatus, { label: string; color: string }> = {
  none: { label: '未提交', color: 'gray' },
  pending: { label: '待审核', color: 'orange' },
  verified: { label: '已认证', color: 'green' },
  failed: { label: '认证失败', color: 'red' },
  unknown: { label: '未知', color: 'gray' },
}

/** 订单状态（后端 billing.OrderStatus）。 */
const ORDER_STATUS_META: Record<string, { label: string; color: string }> = {
  pending: { label: '待支付', color: 'orange' },
  paid: { label: '已支付', color: 'green' },
  cancelled: { label: '已取消', color: 'gray' },
  refunded: { label: '已退款', color: 'blue' },
}

/** 空值统一显示成「—」：空白单元格无法区分「没有」与「加载失败」。 */
function orDash(value: string | null | undefined): string {
  if (value === null || value === undefined || value.trim() === '') return '—'
  return value
}

const orderColumns: TableColumnProps<UserOrderRow>[] = [
  { title: '订单号', dataIndex: 'order_no', width: 190 },
  {
    title: '类型',
    dataIndex: 'type',
    width: 90,
    render: (_: unknown, row: UserOrderRow) => <Tag>{row.type}</Tag>,
  },
  {
    title: '金额',
    dataIndex: 'amount_cents',
    width: 130,
    align: 'right',
    render: (_: unknown, row: UserOrderRow) => formatCents(row.amount_cents),
  },
  {
    title: '状态',
    dataIndex: 'status',
    width: 100,
    render: (_: unknown, row: UserOrderRow) => {
      // 未知状态原样回显，而不是当作「已支付」——状态是资金语义，猜错代价高
      const meta = ORDER_STATUS_META[row.status]
      return meta ? <Tag color={meta.color}>{meta.label}</Tag> : <Tag>{row.status}</Tag>
    },
  },
  { title: '创建时间', dataIndex: 'created_at', width: 180 },
]

/**
 * 余额摘要。
 *
 * 管理端没有「按用户查账户」的端点（openapi 的 finance-account 仍是
 * x-implemented: false），所以用最新一条 cash 流水的 `balance_after_cents`。
 * 三种状态必须区分开：
 *   加载中 / 没有流水（余额未知）/ 有余额
 * ——把「查不到」渲染成 ¥0.00 会让人以为用户真的一分钱没有。
 */
function BalanceSummary({
  query,
}: {
  query: {
    isPending: boolean
    isError: boolean
    error: unknown
    data: LatestCashLedger | null | undefined
  }
}) {
  if (query.isPending) {
    return <span style={{ color: 'var(--color-text-3)' }}>加载中…</span>
  }
  if (query.isError) {
    return <span style={{ color: 'var(--color-danger-6)' }}>读取失败</span>
  }
  const ledger = query.data
  if (!ledger) {
    return <span style={{ color: 'var(--color-text-3)' }}>无现金流水（余额未知）</span>
  }
  return (
    <span>
      {formatCents(ledger.balance_after_cents)}
      <span style={{ marginLeft: 8, color: 'var(--color-text-3)', fontSize: 12 }}>
        （{ledger.created_at} 流水后余额）
      </span>
    </span>
  )
}

/**
 * 概要卡片。
 *
 * 不用 Arco 的 `Statistic`：它的 `value` 只接受 string/number/Dayjs，
 * 而余额的三种状态（加载中/未知/金额）与标签需要元素。这里用平实的
 * 「标签 + 值」布局，也避免 Statistic 自带的大号数字在管理端显得突兀。
 */
function SummaryItem({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div style={{ minWidth: 180 }}>
      <div style={{ color: 'var(--color-text-3)', fontSize: 12, marginBottom: 4 }}>{label}</div>
      <div style={{ fontSize: 15 }}>{children}</div>
    </div>
  )
}

/**
 * 「最近订单」区块的内容。
 *
 * 抽成函数是为了让 TanStack Query 的四种状态各自可读：加载 / 出错 /
 * 接口未就绪 / 有数据（含空列表）。**不**把「未就绪」渲染成空表——
 * 那会被运营读成「该用户没下过单」，两种结论的处理方式完全不同。
 */
function renderOrders(
  query: {
    isPending: boolean
    isError: boolean
    error: unknown
    data: { kind: 'ok'; page: { data: UserOrderRow[] } } | { kind: 'unavailable'; reason: string } | undefined
  },
): ReactNode {
  if (query.isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
  }
  if (query.isError) {
    return (
      <>
        <ApiErrorBanner error={query.error} />
        <Empty description="订单加载失败" />
      </>
    )
  }
  const result = query.data
  if (result === undefined) {
    return <Empty description="订单加载失败" />
  }
  if (result.kind === 'unavailable') {
    return <Empty description={result.reason} />
  }
  if (result.page.data.length === 0) {
    return <Empty description="该用户暂无订单" />
  }
  return (
    <Table<UserOrderRow>
      rowKey="id"
      columns={orderColumns}
      data={result.page.data}
      pagination={false}
      border={{ wrapper: true, cell: true }}
      scroll={{ x: 800 }}
    />
  )
}

/**
 * 会员详情页 `/identity/users/:id`。
 *
 * 四块内容都依赖后端已就绪的接口，唯一例外是「最近订单」：管理端订单列表
 * 还没接线，页面据此显示明确说明而不是一个空表（空表会被误读成「该用户没下过单」）。
 *
 * 证件号：后端 `adminUserDTO` 根本没有这个字段（库里是密文、无解密设施），
 * 这里**不会**去别的接口拼凑，一律显示「未提供」并解释原因。
 */
export function UserDetailPage() {
  const { id } = useParams<{ id: string }>()
  const navigate = useNavigate()
  // 路由参数缺失说明路由配置错了，不是用户输入问题；直接提示而不是发一个 /users/undefined
  const userId = id ?? ''

  const user = useQuery({
    queryKey: ['identity', 'user', userId],
    queryFn: () => getUser(userId),
    enabled: userId !== '',
  })

  const balance = useQuery({
    queryKey: ['identity', 'user', userId, 'cash-ledger'],
    queryFn: () => getLatestCashLedger(userId),
    enabled: userId !== '',
  })

  const orders = useQuery({
    queryKey: ['identity', 'user', userId, 'recent-orders'],
    queryFn: () => listUserRecentOrders(userId, 10),
    enabled: userId !== '',
  })

  if (userId === '') {
    return <Empty description="缺少用户 ID" />
  }
  if (user.isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
  }
  if (user.isError) {
    return (
      <div>
        <ApiErrorBanner error={user.error} />
        <Empty description="用户不存在或加载失败" />
      </div>
    )
  }

  const u: AdminUser = user.data
  const statusMeta = USER_STATUS_META[u.status] ?? { label: u.status, color: 'gray' }
  const verificationMeta = VERIFICATION_META[u.verification_status]

  return (
    <Space direction="vertical" size={16} style={{ display: 'flex' }}>
      <Space wrap>
        <Button onClick={() => { void navigate('/identity/users') }}>返回列表</Button>
        <Link to={`/identity/users/${encodeURIComponent(u.id)}/services`}>
          <Button type="primary">查看服务实例</Button>
        </Link>
      </Space>

      <Card title="概要" bordered>
        <Row gutter={[24, 16]}>
          <Col span={6}>
            <SummaryItem label="累计消费">{formatCents(u.total_sales_cents)}</SummaryItem>
          </Col>
          <Col span={8}>
            <SummaryItem label="余额（现金账户）">
              <BalanceSummary query={balance} />
            </SummaryItem>
          </Col>
          <Col span={5}>
            <SummaryItem label="实名">
              <Tag color={verificationMeta.color}>{verificationMeta.label}</Tag>
            </SummaryItem>
          </Col>
          <Col span={5}>
            <SummaryItem label="账户状态">
              <Tag color={statusMeta.color}>{statusMeta.label}</Tag>
            </SummaryItem>
          </Col>
        </Row>
      </Card>

      <Card title="基本信息" bordered>
        <Descriptions
          column={2}
          border
          colon="："
          data={[
            { label: '用户 ID', value: u.id },
            { label: '账号', value: u.account },
            { label: '展示名', value: orDash(u.display_name) },
            { label: '公司', value: orDash(u.company) },
            { label: '客户类型', value: customerTypeLabel(u.customer_type) },
            { label: '会员等级', value: orDash(u.member_level_id) },
            { label: '手机号', value: orDash(u.phone_masked) },
            { label: '注册时间', value: u.created_at },
            { label: '最近登录', value: orDash(u.last_login_at) },
            { label: '最近登录 IP', value: orDash(u.last_login_ip) },
            { label: '推荐码', value: orDash(u.referral_code) },
            { label: '推荐人 ID', value: orDash(u.referrer_user_id) },
            { label: '推广大使档位', value: orDash(u.promotion_ambassador_id) },
            { label: '运营备注', value: orDash(u.admin_note) },
            {
              label: '账户状态',
              value: <Tag color={statusMeta.color}>{statusMeta.label}</Tag>,
            },
          ]}
        />
      </Card>

      <Card title="实名与证件" bordered>
        <Descriptions
          column={2}
          border
          colon="："
          data={[
            {
              label: '实名状态',
              value: <Tag color={verificationMeta.color}>{verificationMeta.label}</Tag>,
            },
            { label: '是否已认证', value: u.verified ? '是' : '否' },
            { label: '实名姓名', value: orDash(u.real_name) },
            { label: '认证时间', value: orDash(u.verified_at) },
            {
              label: '身份证号',
              value: (
                <span>
                  {displayIdCard(null)}
                  <span style={{ marginLeft: 8, color: 'var(--color-text-3)', fontSize: 12 }}>
                    证件号为加密存储且无解密设施，任何接口都不回显
                  </span>
                </span>
              ),
            },
          ]}
        />
      </Card>

      <Card
        title="最近订单"
        bordered
        extra={
          orders.data?.kind === 'unavailable' ? (
            <Tag color="orange">接口未就绪</Tag>
          ) : undefined
        }
      >
        {renderOrders(orders)}
      </Card>
    </Space>
  )
}
