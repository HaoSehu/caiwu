import { Card, Empty, Spin, Typography } from '@arco-design/web-react'
import { useQuery } from '@tanstack/react-query'
import { Link } from 'react-router'

import { listProducts } from '../api'
import type { SiteProduct } from '../api'
import { ApiErrorBanner } from '../components/ApiErrorBanner'
import { billingCycleLabel, formatCentsSafe } from '../format'

/**
 * 下单入口：商品选择。
 *
 * 面向**未登录访客**：只读、不带 token。选中商品后进入 `CheckoutPage`
 * （选择周期与配置），那里再引导到用户中心。
 *
 * 不复用 `features/products` 的列表页：那是「浏览商品」的展示面（含描述、
 * 价格起），本页是「去下单」的功能面（含可售周期与库存状态），
 * 两个页面的信息取舍不同，强行合并会让两侧都别扭。
 */
export function CheckoutEntryPage() {
  const { data, isPending, isError, error } = useQuery({
    queryKey: ['www', 'checkout-entry', 'products'],
    queryFn: listProducts,
  })

  if (isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
  }
  if (isError) {
    return (
      <div>
        <ApiErrorBanner error={error} />
        <Empty description="暂时无法加载商品列表" />
      </div>
    )
  }
  if (data.length === 0) {
    return <Empty description="暂无可购买的商品" />
  }

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div>
        <h2 style={{ margin: 0, fontSize: 20, fontWeight: 500 }}>选择商品</h2>
        <Typography.Paragraph style={{ margin: '6px 0 0', color: 'var(--color-text-2)' }}>
          选择要购买的商品，进入下一步选择周期与配置。下单与支付在用户中心完成。
        </Typography.Paragraph>
      </div>

      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(280px, 1fr))', gap: 16 }}>
        {data.map((product) => (
          <ProductCard key={product.id} product={product} />
        ))}
      </div>
    </div>
  )
}

function ProductCard({ product }: { product: SiteProduct }) {
  const name = product.display_name ?? product.name
  const cycles = product.billing_cycles ?? []
  const soldOut = product.stock_available === false

  return (
    <Card
      title={name}
      style={{ border: '1px solid var(--color-border-2)' }}
      extra={
        soldOut ? (
          <span style={{ fontSize: 12, color: 'var(--color-text-3)' }}>暂时缺货</span>
        ) : null
      }
    >
      <Typography.Paragraph style={{ color: 'var(--color-text-2)', minHeight: 44 }}>
        {product.summary ?? ''}
      </Typography.Paragraph>

      <div style={{ fontSize: 18, fontWeight: 500 }}>
        {formatCentsSafe(product.price_from_cents)}
        <span style={{ fontSize: 13, fontWeight: 400, color: 'var(--color-text-3)' }}> 起</span>
      </div>

      {cycles.length > 0 && (
        <div style={{ marginTop: 6, fontSize: 12, color: 'var(--color-text-3)' }}>
          可选：{cycles.map((c) => billingCycleLabel(c)).join(' / ')}
        </div>
      )}

      <div style={{ marginTop: 12 }}>
        <Link to={`/checkout/${encodeURIComponent(product.id)}`}>选择周期与配置 →</Link>
      </div>
    </Card>
  )
}
