import { useMemo, useState } from 'react'
import { Button, Card, Divider, Space, Spin, Tag, Typography } from '@arco-design/web-react'
import { useQuery } from '@tanstack/react-query'
import { Link, useParams } from 'react-router'

import { createQuote, getProduct } from '../api'
import type { ConfigValue } from '../api'
import { ApiErrorBanner } from '../components/ApiErrorBanner'
import { ConfigForm } from '../components/ConfigForm'
import type { ConfigFormValues } from '../config'
import { firstMissingField, initialConfigValues, parseConfigFields, toConfigPayload } from '../config'
import { buildUserCenterCheckoutUrl } from '../consoleUrl'
import { formatCentsSafe, formatDateTime, billingCycleLabel, isRecurringCycle } from '../format'
import { useDebouncedValue } from '../hooks/useDebouncedValue'

/**
 * 下单入口：选择周期与配置。
 *
 * 流程（官网不做鉴权、不建单）：
 *   1. 读取商品详情，拿到可售周期与配置项
 *   2. 用户选周期、填配置 → 匿名询价，展示后端给出的**应付金额**
 *   3. 点「去用户中心下单」→ 整页跳到用户中心（`/login`，带 product_id / billing_cycle）
 *
 * 金额：只展示后端给的整数分，一律 `formatCents`；**前端不做任何金额运算**
 * （不折算周期、不叠加折扣、不算「省了多少」）。
 *
 * 询价失败不阻断流程：官网只负责把「商品 + 周期」带到用户中心，
 * 真正的定价与建单在那边完成；此处降级为展示「起价」并提示以用户中心为准。
 */
export function CheckoutPage() {
  const params = useParams<{ productId: string }>()
  const productId = params.productId ?? ''

  const productQuery = useQuery({
    queryKey: ['www', 'checkout-entry', 'product', productId],
    queryFn: () => getProduct(productId),
    enabled: productId !== '',
  })

  if (productId === '') {
    return <Typography.Text type="error">缺少商品 ID，请从商品列表进入。</Typography.Text>
  }

  if (productQuery.isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
  }

  if (productQuery.isError) {
    return (
      <div>
        <ApiErrorBanner error={productQuery.error} />
        <Link to="/checkout">← 返回商品选择</Link>
      </div>
    )
  }

  return (
    <CheckoutForm
      key={productQuery.data.id}
      productId={productQuery.data.id}
      name={productQuery.data.display_name ?? productQuery.data.name}
      fullPath={productQuery.data.full_path}
      priceFromCents={productQuery.data.price_from_cents}
      cycles={productQuery.data.billing_cycles ?? []}
      configSchema={productQuery.data.config_schema}
      stockAvailable={productQuery.data.stock_available}
    />
  )
}

function CheckoutForm({
  productId,
  name,
  fullPath,
  priceFromCents,
  cycles,
  configSchema,
  stockAvailable,
}: {
  productId: string
  name: string
  fullPath: string
  priceFromCents: number
  cycles: readonly string[]
  configSchema: Record<string, unknown> | undefined
  stockAvailable: boolean | undefined
}) {
  const fields = useMemo(() => parseConfigFields(configSchema), [configSchema])

  const [cycle, setCycle] = useState<string>(cycles[0] ?? '')
  const [values, setValues] = useState<ConfigFormValues>(() => initialConfigValues(fields))

  /**
   * 询价用的配置快照：值变化后延迟 500ms 再参与请求，
   * 避免每敲一个字符都打一次匿名询价接口。
   */
  const debouncedValues = useDebouncedValue(values, 500)
  const configPayload = useMemo(
    () => toConfigPayload(fields, debouncedValues),
    [fields, debouncedValues],
  )
  const configSignature = useMemo(
    () =>
      JSON.stringify(
        Object.keys(configPayload)
          .sort()
          .map((k) => [k, configPayload[k]]),
      ),
    [configPayload],
  )

  const missingField = firstMissingField(fields, values)

  const quoteQuery = useQuery({
    queryKey: ['www', 'checkout-entry', 'quote', productId, cycle, configSignature],
    queryFn: () =>
      createQuote(productId, { billing_cycle: cycle, quantity: 1, config: configPayload }),
    // 必填项没填完不询价：后端会按「配置不完整」拒绝，徒增一次 422 与限流计数
    enabled: cycle !== '' && stockAvailable !== false && missingField === null,
    // 报价会过期（`expires_at`）：停留久了不能拿旧价去下单，30 秒后视为过期
    staleTime: 30_000,
    gcTime: 5 * 60_000,
    retry: false,
  })

  const soldOut = stockAvailable === false
  const noCycles = cycles.length === 0
  const checkoutUrl = buildUserCenterCheckoutUrl({ productId, billingCycle: cycle })
  const canProceed = !soldOut && !noCycles && cycle !== '' && missingField === null

  function setValue(key: string, value: ConfigValue) {
    setValues((prev) => ({ ...prev, [key]: value }))
  }

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 12, alignItems: 'center' }}>
        <Link to="/checkout">← 商品选择</Link>
      </div>

      <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
        <h2 style={{ margin: 0, fontSize: 18, fontWeight: 500 }}>{name}</h2>
        <span style={{ color: 'var(--color-text-3)', fontSize: 12 }}>{fullPath}</span>
      </div>

      {soldOut && (
        <Card>
          <Typography.Text type="warning">
            该商品当前暂无库存，暂时无法购买。请稍后再试，或联系客服了解到货时间。
          </Typography.Text>
        </Card>
      )}

      {noCycles && (
        <Card>
          <Typography.Text type="warning">
            该商品暂未配置可售周期，无法在线下单。请联系客服确认购买方式。
          </Typography.Text>
        </Card>
      )}

      <Card title="选择计费周期">
        {noCycles ? (
          <span style={{ color: 'var(--color-text-3)' }}>暂无可选周期</span>
        ) : (
          <Space direction="vertical" size={8} style={{ width: '100%' }}>
            <div style={{ display: 'flex', flexWrap: 'wrap', gap: 8 }}>
              {cycles.map((c) => {
                const selected = c === cycle
                return (
                  <Button
                    key={c}
                    type={selected ? 'primary' : 'secondary'}
                    aria-pressed={selected}
                    onClick={() => {
                      setCycle(c)
                    }}
                  >
                    {billingCycleLabel(c)}
                  </Button>
                )
              })}
            </div>
            <span style={{ fontSize: 12, color: 'var(--color-text-3)' }}>
              {isRecurringCycle(cycle) ? '该周期为周期付费，到期需续费。' : '该周期为一次性付费。'}
            </span>
          </Space>
        )}
      </Card>

      <Card title="商品配置">
        <ConfigForm fields={fields} values={values} disabled={soldOut} onChange={setValue} />
        {missingField && (
          <div style={{ marginTop: 12, fontSize: 12, color: 'rgb(var(--orange-6))' }}>
            请先填写「{missingField.label}」。
          </div>
        )}
      </Card>

      <Card title="价格">
        {soldOut || noCycles ? (
          <span style={{ color: 'var(--color-text-3)' }}>当前不可下单</span>
        ) : missingField ? (
          // 询价被必填项挡住：这里不能显示「正在计算」，那会永远转圈
          <Typography.Paragraph style={{ margin: 0, color: 'var(--color-text-2)' }}>
            填写完必填配置后自动计算价格。该商品起价为{' '}
            <strong>{formatCentsSafe(priceFromCents)}</strong>。
          </Typography.Paragraph>
        ) : quoteQuery.isPending ? (
          <Spin tip="正在计算价格…" />
        ) : quoteQuery.isError ? (
          <div>
            <ApiErrorBanner error={quoteQuery.error} />
            <Typography.Paragraph style={{ margin: 0, color: 'var(--color-text-2)' }}>
              暂时取不到实时价格。该商品起价为{' '}
              <strong>{formatCentsSafe(priceFromCents)}</strong>，
              最终金额以用户中心下单页为准。
            </Typography.Paragraph>
          </div>
        ) : (
          <QuoteSummary
            amountCents={quoteQuery.data.amount_cents}
            listPriceCents={quoteQuery.data.list_price_cents}
            discountCents={quoteQuery.data.discount_cents}
            memberDiscountCents={quoteQuery.data.member_discount_cents}
            expiresAt={quoteQuery.data.expires_at}
            cycle={cycle}
          />
        )}
      </Card>

      <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8, alignItems: 'center' }}>
        <span style={{ fontSize: 12, color: 'var(--color-text-3)', marginRight: 'auto' }}>
          下单与支付在用户中心完成，未登录时会先要求登录。
        </span>
        {canProceed ? (
          <Button type="primary" href={checkoutUrl}>
            去用户中心下单 →
          </Button>
        ) : (
          <Button type="primary" disabled>
            去用户中心下单 →
          </Button>
        )}
      </div>
    </div>
  )
}

/**
 * 价格明细。
 *
 * 只展示后端给出的分项，**不做减法**：`amount_cents` 就是应付金额。
 * 原价与折扣并排展示即可，前端算「省了多少」很容易与账单对不上。
 */
function QuoteSummary({
  amountCents,
  listPriceCents,
  discountCents,
  memberDiscountCents,
  expiresAt,
  cycle,
}: {
  amountCents: number
  listPriceCents?: number | undefined
  discountCents?: number | undefined
  memberDiscountCents?: number | undefined
  expiresAt: string
  cycle: string
}) {
  const hasBreakdown =
    (listPriceCents !== undefined && listPriceCents > 0) ||
    (discountCents !== undefined && discountCents > 0) ||
    (memberDiscountCents !== undefined && memberDiscountCents > 0)

  return (
    <div>
      {hasBreakdown && (
        <div
          style={{
            display: 'flex',
            flexDirection: 'column',
            gap: 6,
            fontSize: 13,
            color: 'var(--color-text-2)',
            marginBottom: 12,
          }}
        >
          {listPriceCents !== undefined && listPriceCents > 0 && (
            <Row label="原价" value={formatCentsSafe(listPriceCents)} />
          )}
          {memberDiscountCents !== undefined && memberDiscountCents > 0 && (
            <Row label="会员折扣" value={`-${formatCentsSafe(memberDiscountCents)}`} />
          )}
          {discountCents !== undefined && discountCents > 0 && (
            <Row label="优惠" value={`-${formatCentsSafe(discountCents)}`} />
          )}
          <Divider style={{ margin: '4px 0' }} />
        </div>
      )}

      <div style={{ display: 'flex', alignItems: 'baseline', justifyContent: 'space-between', gap: 12 }}>
        <span style={{ color: 'var(--color-text-3)' }}>应付金额</span>
        <span style={{ fontSize: 24, fontWeight: 500 }}>{formatCentsSafe(amountCents)}</span>
      </div>

      <div style={{ marginTop: 6, display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'center' }}>
        <Tag>{billingCycleLabel(cycle)}</Tag>
        <span style={{ fontSize: 12, color: 'var(--color-text-3)' }}>
          报价有效至 {formatDateTime(expiresAt)}，最终金额以用户中心为准。
        </span>
      </div>
    </div>
  )
}

function Row({ label, value }: { label: string; value: string }) {
  return (
    <div style={{ display: 'flex', justifyContent: 'space-between', maxWidth: 320 }}>
      <span style={{ color: 'var(--color-text-3)' }}>{label}</span>
      <span>{value}</span>
    </div>
  )
}
