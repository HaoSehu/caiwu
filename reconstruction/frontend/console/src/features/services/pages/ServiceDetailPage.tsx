import type { ReactNode } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate, useParams } from 'react-router'
import {
  Alert,
  Button,
  Card,
  Descriptions,
  Divider,
  Skeleton,
  Space,
  Switch,
} from '@arco-design/web-react'

import { getService, setAutoRenew } from '../api'
import { formatDateTime, formatExpiresAt } from '../format'
import { ApiErrorBanner } from '../components/ApiErrorBanner'
import { ServiceQueryError } from '../components/ServiceQueryError'
import { ServiceStatusTag } from '../components/ServiceStatusTag'
import type { ServiceInstance } from '../types'

/**
 * 服务详情。
 *
 * 契约：`GET /api/v1/client/services/{id}`（含 `allowed_actions`）。
 *
 * 关键取舍：
 *   1. **续费入口由 `allowed_actions.renew` 决定**（fail-closed）。未知控制台模板
 *      后端返回全 false，前端不得按服务类型自行推断——推错会让用户点进一个
 *      必然失败的续费页。
 *   2. **自动续费开关是 PATCH，不是本地状态**。点击后立刻发请求，成功用响应
 *      回填缓存；失败回退（Arco Switch 是受控组件，checked 来自 query 数据，
 *      未成功时不会停留在一个「看起来已开」的假状态）。
 *   3. 已终止的服务不允许开自动续费：终止是终态，开关没有意义。
 *      一次性 / 永久有效 / 不支持续费的服务同理——开了也不会执行，
 *      展示一个能点但无效的 switch 只会让用户困惑。
 */
export function ServiceDetailPage() {
  const params = useParams<{ id: string }>()
  const id = params.id
  const navigate = useNavigate()
  const queryClient = useQueryClient()

  const query = useQuery({
    queryKey: ['console', 'services', 'detail', id ?? ''],
    queryFn: () => getService(id ?? ''),
    // id 为空时不发请求（路由参数缺失属于编程错误，不该打后端）
    enabled: Boolean(id),
  })

  const toggleAutoRenew = useMutation({
    mutationFn: (enabled: boolean) => setAutoRenew(id ?? '', enabled),
    onSuccess: (updated) => {
      // 用服务端返回值回填详情缓存，而不是乐观改本地值：
      // 后端可能因策略拒绝（如已过期服务不允许开启）并返回原值
      queryClient.setQueryData(['console', 'services', 'detail', id ?? ''], updated)
      void queryClient.invalidateQueries({ queryKey: ['console', 'services', 'list'] })
    },
  })

  if (!id) {
    return <Alert type="error" showIcon title="缺少服务 ID" />
  }

  if (query.isPending) {
    return (
      <Card>
        <Skeleton animation text={{ rows: 5, width: ['60%', '80%', '70%', '50%', '65%'] }} />
      </Card>
    )
  }

  if (query.isError) {
    return (
      <ServiceQueryError
        error={query.error}
        onRetry={() => {
          void query.refetch()
        }}
        notFoundExtra={
          <Button
            onClick={() => {
              void navigate('/services')
            }}
          >
            返回服务列表
          </Button>
        }
      />
    )
  }

  const svc = query.data
  const canRenew = svc.allowed_actions?.renew === true
  const isTerminated = svc.status === 'terminated'
  const isExpired = svc.status === 'expired'

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 12, alignItems: 'center' }}>
        <Link to="/services">← 我的服务</Link>
      </div>

      {isExpired && (
        <Alert
          type="warning"
          showIcon
          title="该服务已过期"
          content={
            <span>
              过期服务可能已被暂停或回收。续费可以恢复服务（若后端仍允许），
              请以续费报价页的可用周期为准。
            </span>
          }
        />
      )}

      <Card
        title={
          <Space size={8}>
            <span>{svc.name}</span>
            <ServiceStatusTag status={svc.status} />
          </Space>
        }
        extra={
          canRenew ? (
            <Button
              type="primary"
              onClick={() => {
                void navigate(`/services/${encodeURIComponent(svc.id)}/renew`)
              }}
            >
              续费
            </Button>
          ) : (
            // 不给按钮而不是给一个禁用按钮：禁用按钮会让用户反复猜「为什么不能点」
            <span style={{ color: 'var(--color-text-3)', fontSize: 12 }}>
              该服务当前不支持在线续费
            </span>
          )
        }
      >
        <Descriptions
          column={{ xs: 1, md: 2, lg: 3 }}
          data={describeService(svc)}
          labelStyle={{ color: 'var(--color-text-3)' }}
        />
      </Card>

      <Card title="续费与到期">
        <div
          style={{
            display: 'grid',
            gridTemplateColumns: 'minmax(0, 1fr) auto',
            gap: 12,
            alignItems: 'center',
          }}
        >
          <div style={{ minWidth: 0 }}>
            <div style={{ fontSize: 13, color: 'var(--color-text-3)' }}>到期时间</div>
            <div style={{ fontSize: 16, marginTop: 2 }}>{formatExpiresAt(svc.expires_at)}</div>
            {svc.expires_at ? (
              <div style={{ fontSize: 12, color: 'var(--color-text-3)', marginTop: 2 }}>
                到期后服务可能被暂停，开启自动续费可在余额充足时自动续期。
              </div>
            ) : (
              <div style={{ fontSize: 12, color: 'var(--color-text-3)', marginTop: 2 }}>
                永久有效，无需续费。
              </div>
            )}
          </div>
          {canRenew ? (
            <Button
              onClick={() => {
                void navigate(`/services/${encodeURIComponent(svc.id)}/renew`)
              }}
            >
              去续费
            </Button>
          ) : null}
        </div>

        <Divider style={{ margin: '16px 0' }} />

        <div
          style={{
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
            gap: 16,
          }}
        >
          <div style={{ minWidth: 0 }}>
            <div style={{ fontWeight: 500 }}>自动续费</div>
            <div style={{ color: 'var(--color-text-3)', fontSize: 12, marginTop: 2 }}>
              开启后系统在到期前按余额充足度自动续费；余额不足会跳过，不会视为失败。
            </div>
          </div>
          <Switch
            checked={svc.auto_renew === true}
            // isPending 期间禁用（Arco 的 loading 也已视觉上锁住开关），避免并发 PATCH 打架
            loading={toggleAutoRenew.isPending}
            // 自动续费只对「可续费的周期服务」有意义：
            //   - 终止态是终态，开关无意义
            //   - 一次性/不可续费商品（renew=false）开了也不会执行
            // 永久有效的服务（expires_at=null）同样不需要续费
            disabled={isTerminated || !canRenew || svc.expires_at === null}
            onChange={(checked) => {
              toggleAutoRenew.mutate(checked)
            }}
          />
        </div>
        {toggleAutoRenew.isError && (
          <div style={{ marginTop: 12 }}>
            <ApiErrorBanner error={toggleAutoRenew.error} />
          </div>
        )}
        {toggleAutoRenew.isSuccess && (
          <Alert
            type="success"
            showIcon
            title={`自动续费已${svc.auto_renew === true ? '开启' : '关闭'}`}
            style={{ marginTop: 12 }}
          />
        )}
      </Card>

      {svc.remark && svc.remark.trim() !== '' ? (
        <Card title="备注">
          <div style={{ whiteSpace: 'pre-wrap' }}>{svc.remark}</div>
        </Card>
      ) : null}
    </div>
  )
}

/**
 * 详情字段。
 *
 * 缺失字段显示 `—` 而不是隐藏：用户需要知道「这个字段后端没给」，
 * 而不是以为页面漏了一整块。`menu_code` 与 `product_name` 分开列，
 * 因为分组口径是一级菜单 code，不是商品类型。
 *
 * 注意：`ServiceInstance` 契约没有 `billing_cycle` 字段（续费周期在报价里），
 * 所以这里不列计费周期——不伪造后端未声明的字段。
 */
function describeService(svc: ServiceInstance): {
  label: string
  value: ReactNode
  span?: number
}[] {
  return [
    { label: '服务 ID', value: svc.id },
    { label: '主机名', value: svc.hostname ?? '—' },
    { label: '分组', value: svc.menu_name ?? svc.menu_code },
    { label: '商品', value: svc.product_name ?? '—' },
    { label: '规格', value: svc.spec_summary ?? '—', span: 2 },
    { label: '地域', value: svc.region ?? '—' },
    { label: '系统', value: svc.os_image ?? '—' },
    { label: '创建时间', value: formatDateTime(svc.created_at) },
  ]
}
