import { useCallback, useMemo, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate, useParams } from 'react-router'
import {
  Alert,
  Button,
  Card,
  Descriptions,
  Divider,
  Radio,
  Result,
  Skeleton,
  Space,
  Tag,
} from '@arco-design/web-react'

import { createRenewal, getRenewalQuote, getService, newIdempotencyKey } from '../api'
import type { CreateRenewalBody } from '../api'
import {
  RENEWAL_CYCLES,
  billingCycleLabel,
  formatCentsSafe,
  formatDateTime,
  formatExpiresAt,
  invoiceStatusLabel,
} from '../format'
import type { RenewalCycle } from '../format'
import { ApiErrorBanner } from '../components/ApiErrorBanner'
import { ServiceQueryError } from '../components/ServiceQueryError'
import { ServiceStatusTag } from '../components/ServiceStatusTag'
import type { Invoice, PriceQuote, RenewalQuote } from '../types'

/**
 * 续费页。
 *
 * 契约：`GET /client/services/{id}/renewals`（报价）+ `POST …/renewals`（下单）。
 *
 * 金额处理（硬约束）：
 *   - 后端 `amount_cents` / `list_price_cents` / `discount_cents` 均为**整数分**；
 *   - 展示一律 `formatCents`，**不做任何本地金额算术**，包括「原价 - 优惠」：
 *     那是后端的口径，前端重算只会与账单金额对不上；
 *   - `discount_cents` 与 `member_discount_cents` 分开展示（它们是两类折扣，
 *     后端是否叠加由后端决定，前端不推断）。
 *
 * 幂等（资金写操作）：
 *   - 幂等键在**用户点击续费那一刻**生成，并保存在 ref 里；
 *     同一次「提交意图」下的双击 / 失败重试都复用同一个键。
 *   - 只有在「选择周期变化」或「上次已成功」时才作废旧键，生成新键。
 *     这样网络超时后重试不会产生第二张账单。
 */
export function ServiceRenewPage() {
  const params = useParams<{ id: string }>()
  const id = params.id
  const navigate = useNavigate()
  const queryClient = useQueryClient()

  const [cycle, setCycle] = useState<RenewalCycle>('monthly')
  /** crypto.randomUUID 不可用时的显式提示（不静默失败） */
  const [keyUnavailable, setKeyUnavailable] = useState(false)
  /**
   * 幂等键：懒生成并复用。
   * 用 ref 而不是 state：改键不应触发渲染，也不该被 StrictMode 的
   * 双调用打乱（useRef 的初始化是同步且幂等的）。
   */
  const idempotencyKeyRef = useRef<string | null>(null)

  const serviceQuery = useQuery({
    queryKey: ['console', 'services', 'detail', id ?? ''],
    queryFn: () => getService(id ?? ''),
    enabled: Boolean(id),
  })

  const quoteQuery = useQuery({
    queryKey: ['console', 'services', 'renewal-quote', id ?? '', cycle],
    queryFn: () => getRenewalQuote(id ?? '', cycle),
    enabled: Boolean(id),
    // 报价会过期（Quote.expires_at），页面停留久了不应拿旧价下单
    staleTime: 30_000,
    gcTime: 5 * 60_000,
  })

  const renew = useMutation({
    mutationFn: (payload: { body: CreateRenewalBody; key: string }) =>
      createRenewal(id ?? '', payload.body, payload.key),
    onSuccess: () => {
      // 成功即作废旧键：下一次续费必须是新的「提交意图」
      idempotencyKeyRef.current = null
      // 服务详情与列表的到期时间已变化，失效缓存
      void queryClient.invalidateQueries({ queryKey: ['console', 'services', 'detail', id ?? ''] })
      void queryClient.invalidateQueries({ queryKey: ['console', 'services', 'list'] })
      void queryClient.invalidateQueries({ queryKey: ['console', 'services', 'overview'] })
    },
  })

  /** 取（或创建）幂等键。crypto 不可用时返回 null，交给调用方给出明确提示。 */
  const ensureKey = useCallback((): string | null => {
    if (idempotencyKeyRef.current) return idempotencyKeyRef.current
    try {
      const key = newIdempotencyKey()
      idempotencyKeyRef.current = key
      return key
    } catch {
      return null
    }
  }, [])

  const selectedQuote: PriceQuote | null = useMemo(
    () => pickQuote(quoteQuery.data, cycle),
    [quoteQuery.data, cycle],
  )

  if (!id) {
    return <Alert type="error" showIcon title="缺少服务 ID" />
  }

  if (serviceQuery.isPending) {
    return (
      <Card>
        <Skeleton animation text={{ rows: 4, width: ['50%', '70%', '60%', '40%'] }} />
      </Card>
    )
  }

  if (serviceQuery.isError) {
    return (
      <ServiceQueryError
        error={serviceQuery.error}
        onRetry={() => {
          void serviceQuery.refetch()
        }}
        notFoundExtra={<Link to="/services">返回服务列表</Link>}
      />
    )
  }

  const svc = serviceQuery.data

  // 成功态优先：下单后服务/报价都已经变了，继续展示选择区会误导用户再点一次
  if (renew.isSuccess) {
    return <RenewalSuccess invoice={renew.data} serviceId={svc.id} />
  }

  const canRenew = svc.allowed_actions?.renew === true
  if (!canRenew) {
    return (
      <Card title="无法续费">
        <Alert
          type="warning"
          showIcon
          title="该服务当前不支持在线续费"
          content="可能是一次性商品、已终止，或服务尚未完成开通。如有疑问请联系客服。"
        />
        <div style={{ marginTop: 16 }}>
          <Button
            onClick={() => {
              void navigate(`/services/${encodeURIComponent(svc.id)}`)
            }}
          >
            返回服务详情
          </Button>
        </div>
      </Card>
    )
  }

  /** 当前周期是否拿到可用报价（没有则禁止下单，但周期选择仍可切换） */
  const noQuoteForCycle = quoteQuery.isSuccess && selectedQuote === null

  function submit(): void {
    if (!selectedQuote) return
    const key = ensureKey()
    if (!key) {
      setKeyUnavailable(true)
      // 不静默失败：无法安全地生成幂等键就不发请求
      return
    }
    setKeyUnavailable(false)
    renew.mutate({
      body: {
        billing_cycle: cycle,
        quote_id: selectedQuote.quote_id,
      },
      key,
    })
  }

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 12, alignItems: 'center' }}>
        <Link to={`/services/${encodeURIComponent(svc.id)}`}>← 服务详情</Link>
      </div>

      <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
        <h2 style={{ margin: 0, fontSize: 18, fontWeight: 500 }}>续费 {svc.name}</h2>
        <Space size={8}>
          <ServiceStatusTag status={svc.status} />
          <span style={{ color: 'var(--color-text-3)', fontSize: 12 }}>
            当前到期：{formatExpiresAt(svc.expires_at)}
          </span>
        </Space>
      </div>

      <Card title="选择续费周期">
        {quoteQuery.isPending ? (
          <Skeleton animation text={{ rows: 3, width: ['80%', '60%', '40%'] }} />
        ) : quoteQuery.isError ? (
          <div>
            <ApiErrorBanner error={quoteQuery.error} />
            <Button
              onClick={() => {
                void quoteQuery.refetch()
              }}
            >
              重新获取报价
            </Button>
          </div>
        ) : (
          <>
            {/* 周期选择始终可见：否则当前周期恰好无报价时，用户无法切到别的周期 */}
            <Radio.Group
              type="button"
              value={cycle}
              onChange={(value) => {
                const next = RENEWAL_CYCLES.find((c) => c === value)
                if (next) {
                  setCycle(next)
                  // 换周期 = 新的提交意图：作废旧幂等键，避免把上一周期的键
                  // 用到另一份报价上（后端会按「同键不同内容」判冲突）
                  idempotencyKeyRef.current = null
                  setKeyUnavailable(false)
                  renew.reset()
                }
              }}
              options={availableCycles(quoteQuery.data).map((c) => ({
                label: billingCycleLabel(c),
                value: c,
              }))}
            />

            <Divider style={{ margin: '16px 0' }} />

            {selectedQuote ? (
              <>
                <QuoteBreakdown quote={selectedQuote} />

                <div style={{ marginTop: 16, color: 'var(--color-text-3)', fontSize: 12 }}>
                  续费订单将从账户余额扣款；余额不足时下单会失败且不扣任何金额。 报价有效至{' '}
                  {formatDateTime(selectedQuote.expires_at)}。
                </div>
              </>
            ) : (
              <Alert
                type="warning"
                showIcon
                title="该周期暂无可用报价"
                content="可能商品已下架，或该周期不可售。请换一个周期，或联系客服。"
              />
            )}
          </>
        )}
      </Card>

      {keyUnavailable && (
        <Alert
          type="error"
          showIcon
          title="当前浏览器无法安全地发起续费"
          content="缺少 Web Crypto（crypto.randomUUID）。请使用较新版本的浏览器，或改用 App 续费。"
        />
      )}
      {renew.isError && <ApiErrorBanner error={renew.error} />}

      <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8 }}>
        <Button
          onClick={() => {
            void navigate(`/services/${encodeURIComponent(svc.id)}`)
          }}
        >
          取消
        </Button>
        <Button
          type="primary"
          loading={renew.isPending}
          disabled={!selectedQuote || noQuoteForCycle || quoteQuery.isPending || quoteQuery.isError}
          onClick={submit}
        >
          {selectedQuote
            ? `确认续费 ${formatCentsSafe(selectedQuote.amount_cents)}`
            : '确认续费'}
        </Button>
      </div>
    </div>
  )
}

/**
 * 从报价里取出当前周期对应的那一份。
 *
 * 优先在 `options[]` 里按 `billing_cycle` 找；找不到且顶层报价的
 * `billing_cycle` 与之相符（或后端未标周期）时，用顶层报价兜底。
 * **不匹配就返回 null**：宁可让用户换周期，也不拿错周期的价格下单。
 */
function pickQuote(quote: RenewalQuote | undefined, cycle: RenewalCycle): PriceQuote | null {
  if (!quote) return null
  const fromOptions = quote.options?.find((item) => item.billing_cycle === cycle)
  if (fromOptions) return fromOptions
  if (quote.billing_cycle === undefined || quote.billing_cycle === cycle) {
    return quote
  }
  return null
}

/** 可选周期：`options` 里出现过的周期优先，缺省时退回本地全集。 */
function availableCycles(quote: RenewalQuote | undefined): RenewalCycle[] {
  const fromServer = quote?.options
    ?.map((item) => item.billing_cycle)
    .filter((c): c is RenewalCycle => c !== undefined && (RENEWAL_CYCLES as readonly string[]).includes(c))
  if (fromServer && fromServer.length > 0) {
    // 去重并保持本地展示顺序
    return RENEWAL_CYCLES.filter((c) => fromServer.includes(c))
  }
  return [...RENEWAL_CYCLES]
}

/**
 * 价格明细。
 *
 * 只展示后端给出的分项，**不做减法**：`amount_cents` 就是应付金额。
 * 若原价与应付都给了，也只是并排展示，不计算「省了多少」——
 * 优惠可能来自会员折扣、优惠券、活动叠加，前端算出来的「省额」很容易与
 * 账单上的数字不一致，反而引发客诉。
 */
function QuoteBreakdown({ quote }: { quote: PriceQuote }) {
  const items: { label: string; value: string }[] = []
  if (quote.list_price_cents !== undefined) {
    items.push({ label: '原价', value: formatCentsSafe(quote.list_price_cents) })
  }
  if (quote.member_discount_cents !== undefined && quote.member_discount_cents > 0) {
    items.push({ label: '会员折扣', value: `-${formatCentsSafe(quote.member_discount_cents)}` })
  }
  if (quote.discount_cents !== undefined && quote.discount_cents > 0) {
    items.push({ label: '优惠', value: `-${formatCentsSafe(quote.discount_cents)}` })
  }

  return (
    <div>
      {items.length > 0 && (
        <Descriptions
          column={1}
          size="small"
          data={items.map((item) => ({ label: item.label, value: item.value }))}
          labelStyle={{ color: 'var(--color-text-3)', width: 100 }}
        />
      )}
      <div
        style={{
          display: 'flex',
          alignItems: 'baseline',
          justifyContent: 'space-between',
          gap: 12,
          marginTop: items.length > 0 ? 8 : 0,
        }}
      >
        <span style={{ color: 'var(--color-text-3)' }}>应付金额</span>
        <span style={{ fontSize: 24, fontWeight: 500 }}>{formatCentsSafe(quote.amount_cents)}</span>
      </div>
      <div style={{ color: 'var(--color-text-3)', fontSize: 12, marginTop: 4 }}>
        周期：{quote.billing_cycle ? billingCycleLabel(quote.billing_cycle) : '—'}
      </div>
    </div>
  )
}

/** 续费成功页。金额只做展示，不再参与任何计算。 */
function RenewalSuccess({ invoice, serviceId }: { invoice: Invoice; serviceId: string }) {
  return (
    <Result
      status="success"
      title="续费订单已创建"
      subTitle={
        <span>
          账单号 {invoice.invoice_no}，应付 {formatCentsSafe(invoice.payable_cents)}，
          当前状态：{invoiceStatusLabel(invoice.status)}。
        </span>
      }
      extra={
        <Space direction="vertical" size={8}>
          <div>
            <Tag color={invoice.status === 'paid' ? 'green' : 'orange'}>
              {invoiceStatusLabel(invoice.status)}
            </Tag>
          </div>
          {invoice.status !== 'paid' && (
            <span style={{ color: 'var(--color-text-3)', fontSize: 12 }}>
              若为余额扣款，后端会在支付完成后把账单置为已支付；请到「财务」核对。
            </span>
          )}
          <Space size={8}>
            <Link to={`/services/${encodeURIComponent(serviceId)}`}>返回服务详情</Link>
            <Link to="/services">我的服务</Link>
            <Link to="/finance">去财务查看</Link>
          </Space>
        </Space>
      }
    />
  )
}
