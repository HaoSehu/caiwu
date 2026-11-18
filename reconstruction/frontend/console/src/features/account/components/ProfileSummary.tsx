import { useQuery } from '@tanstack/react-query'
import { Button, Card, Descriptions, Spin, Tag } from '@arco-design/web-react'
import { useNavigate } from 'react-router'

import { ApiErrorBanner } from './ApiErrorBanner'
import { PROFILE_QUERY_KEY, getProfile } from '../api'
import type { ClientProfile } from '../api'
import { customerTypeLabel, formatAccountTime, formatCentsSafe } from '../format'

/** 资料概览是否展示「去编辑」入口（账户首页展示，资料页自身不展示）。 */
interface ProfileSummaryProps {
  showEditAction?: boolean
}

/**
 * 当前登录用户的资料概览。
 *
 * **只读**：编辑在「资料编辑」页。这里展示服务端返回的字段，
 * 缺省字段显示 `—` 而不是空串——空白会让人分不清「没填」和「没加载出来」。
 *
 * 资料不缓存副作用：查询键与资料编辑页共用（`PROFILE_QUERY_KEY`），
 * 编辑成功后两处同时刷新，不会出现「一处已改、另一处还是旧值」。
 */
export function ProfileSummary({ showEditAction = false }: ProfileSummaryProps) {
  const navigate = useNavigate()

  const { data, isPending, isError, error } = useQuery<ClientProfile>({
    queryKey: PROFILE_QUERY_KEY,
    queryFn: getProfile,
  })

  if (isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
  }

  if (isError) {
    return (
      <Card title="账户资料">
        <ApiErrorBanner error={error} />
      </Card>
    )
  }

  const rows: readonly { label: string; value: string }[] = [
    { label: '登录账号', value: data.account },
    { label: '显示名称', value: data.display_name ?? '—' },
    { label: '客户类型', value: customerTypeLabel(data.customer_type) },
    { label: '会员等级', value: data.member_level?.name ?? '—' },
    { label: '绑定邮箱', value: data.email ?? '—' },
    { label: '绑定手机', value: data.phone_masked ?? '—' },
    { label: '注册时间', value: formatAccountTime(data.created_at) },
  ]

  return (
    <Card
      title="账户资料"
      extra={
        showEditAction ? (
          <Button
            type="text"
            onClick={() => {
              void navigate('/account/profile')
            }}
          >
            编辑资料
          </Button>
        ) : undefined
      }
    >
      <Descriptions
        column={2}
        border
        data={rows.map((row) => ({ label: row.label, value: row.value }))}
      />
      <div
        style={{
          marginTop: 12,
          display: 'flex',
          alignItems: 'center',
          gap: 12,
          flexWrap: 'wrap',
        }}
      >
        <span style={{ color: 'var(--color-text-3)', fontSize: 12 }}>实名状态</span>
        {data.verified === true ? (
          <Tag color="green">已实名</Tag>
        ) : data.verified === false ? (
          <Tag color="orange">未实名</Tag>
        ) : (
          <span style={{ color: 'var(--color-text-3)' }}>—</span>
        )}
      </div>
      {/* 余额不在资料卡里展示：可花余额的唯一真源是 finance 账户
          （`BalanceOverview` 已展示可用/冻结）。资料上的 `balance_cents`
          是历史字段，两处同时显示一旦不一致，用户只会更困惑。 */}
      {data.referral_balance_cents !== undefined && (
        <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
          推荐奖励余额：{formatCentsSafe(data.referral_balance_cents)}
        </div>
      )}
    </Card>
  )
}
