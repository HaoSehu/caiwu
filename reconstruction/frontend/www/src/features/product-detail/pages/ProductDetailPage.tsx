import { Alert, Button, Card, Divider, Empty, Skeleton, Tag, Typography } from '@arco-design/web-react'
import { useQuery } from '@tanstack/react-query'
import { Link, useNavigate, useParams } from 'react-router'

import { ApiError } from '@/api/problem'
import { getProduct } from '@/features/site/api'
import { formatCents } from '@/shared/format/money'
import { shouldHandleInApp } from '@/shared/site/link'
import { cycleLabel, priceRows, stockLabel } from '@/shared/site/productDisplay'

import { ApiErrorBanner } from '../components/ApiErrorBanner'

/**
 * 产品详情页（官网）。
 *
 * 契约：`GET /api/v1/site/products/{id}`（公开、匿名可读，路径参数是数字 ID）。
 *
 * 关键取舍：
 *   1. **官网不承载购买**：`立即购买` 进入站内 `/checkout/:id`（选周期与配置），
 *      由它把用户带到用户中心完成登录、下单与支付。这与旧站「带商品去结算」
 *      的行为一致，只是中间多了一步新站自己的结算入口。
 *   2. **价格只展示，不计算**：`pricing_cents` 是「周期 → 整数分」，
 *      逐档用 `formatCents` 输出，不折算月均、不叠加折扣。
 *   3. **`stock === -1` 表示不限**：直接渲染会让访客把 -1 当脏数据，
 *      统一走 `stockLabel`（不限 / 售罄 / 数量）。
 *   4. **售罄不隐藏按钮而是禁用**：隐藏会让访客以为链接坏了。
 */

export function ProductDetailPage() {
  const params = useParams<{ id: string }>()
  const navigate = useNavigate()
  const id = params.id

  const query = useQuery({
    queryKey: ['www', 'product-detail', id ?? ''],
    queryFn: () => getProduct(id ?? ''),
    // 路由参数缺失属于编程错误，不该打后端
    enabled: Boolean(id),
  })

  if (id === undefined || id === '') {
    return <Alert type="error" showIcon title="缺少商品 ID" />
  }

  if (query.isPending) {
    return (
      <Card>
        <Skeleton animation text={{ rows: 6, width: ['50%', '90%', '80%', '60%', '70%', '40%'] }} />
      </Card>
    )
  }

  if (query.isError) {
    const isNotFound = query.error instanceof ApiError && query.error.httpStatus === 404
    return (
      <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
        <Link to="/products">← 返回产品列表</Link>
        {isNotFound ? (
          <Empty description="该产品不存在或已下架" />
        ) : (
          <ApiErrorBanner error={query.error} />
        )}
      </div>
    )
  }

  const product = query.data
  const title = product.display_name ?? product.name
  const pricing = priceRows(product.pricing_cents)
  const soldOut = product.stock === 0

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div>
        <Link to="/products">← 返回产品列表</Link>
      </div>

      <div className="www-product-detail-top">
        <style>{PAGE_CSS}</style>

        <Card style={{ border: '1px solid var(--color-border-2)' }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
            <Typography.Title heading={4} style={{ margin: 0 }}>
              {title}
            </Typography.Title>
            {soldOut ? <Tag color="gray">售罄</Tag> : null}
          </div>

          <Typography.Paragraph style={{ margin: '10px 0 0', color: 'var(--color-text-2)' }}>
            {product.remark ?? '暂无产品介绍。'}
          </Typography.Paragraph>

          <Divider style={{ margin: '16px 0' }} />

          <div style={{ display: 'flex', gap: 32, flexWrap: 'wrap', fontSize: 13 }}>
            <div>
              <span style={{ color: 'var(--color-text-3)' }}>库存：</span>
              {stockLabel(product.stock)}
            </div>
            <div>
              <span style={{ color: 'var(--color-text-3)' }}>开户费：</span>
              {/* 0 分是「免开户费」，不是未配置；用文案说清，避免访客看到 ¥0.00 起疑 */}
              {product.setup_fee_cents === 0 ? '免费' : formatCents(product.setup_fee_cents)}
            </div>
          </div>
        </Card>

        {/* 右侧购买信息：价格按周期逐档列出，主操作进入结算入口 */}
        <Card style={{ border: '1px solid var(--color-border-2)', alignSelf: 'start' }}>
          <div style={{ fontSize: 13, color: 'var(--color-text-3)' }}>价格</div>

          {pricing.length === 0 ? (
            <div style={{ margin: '12px 0', color: 'var(--color-text-3)' }}>价格待定，请咨询销售</div>
          ) : (
            <div style={{ margin: '8px 0 4px', display: 'flex', flexDirection: 'column' }}>
              {pricing.map((row, index) => (
                <div key={row.cycle}>
                  {index > 0 ? <Divider style={{ margin: '8px 0' }} /> : null}
                  <div style={{ display: 'flex', justifyContent: 'space-between', gap: 12 }}>
                    <span style={{ color: 'var(--color-text-2)', fontSize: 13 }}>
                      {cycleLabel(row.cycle)}
                    </span>
                    <span style={{ fontSize: 16, fontWeight: 500 }}>{formatCents(row.cents)}</span>
                  </div>
                </div>
              ))}
            </div>
          )}

          <div style={{ marginTop: 16 }}>
            {soldOut ? (
              <Button type="primary" long disabled>
                暂时无法购买
              </Button>
            ) : (
              /*
               * 用 Button 的 href 渲染成单个 <a>（不要 Link 套 Button：那是 <a><button>，
               * 非法嵌套，读屏与键盘焦点都会错乱）。
               *
               * 点击时只拦截「无修饰键的左键点击」改走 SPA 路由：
               * Ctrl/⌘+点击、中键、右键「新标签打开」都要保留浏览器原生行为，
               * 一律 preventDefault 会让这些习惯用法失效。
               */
              <Button
                type="primary"
                long
                href={`/checkout/${encodeURIComponent(product.id)}`}
                onClick={(event) => {
                  if (shouldHandleInApp(event)) {
                    event.preventDefault()
                    void navigate(`/checkout/${encodeURIComponent(product.id)}`)
                  }
                }}
              >
                立即购买
              </Button>
            )}
          </div>

          {soldOut ? (
            <Typography.Paragraph
              style={{ margin: '10px 0 0', fontSize: 12, color: 'var(--color-text-3)' }}
            >
              该产品当前无库存，补货后可下单。
            </Typography.Paragraph>
          ) : (
            <Typography.Paragraph
              style={{ margin: '10px 0 0', fontSize: 12, color: 'var(--color-text-3)' }}
            >
              选择周期与配置后，将前往用户中心完成登录与支付；官网不收集账号信息。
            </Typography.Paragraph>
          )}
        </Card>
      </div>

      <Typography.Paragraph style={{ margin: 0, fontSize: 12, color: 'var(--color-text-3)' }}>
        最终金额以下单时的报价为准（可能包含优惠与配置项价格）。
      </Typography.Paragraph>
    </div>
  )
}

/** 宽屏左右并排（介绍 / 购买），窄屏上下堆叠。只做布局，不做装饰。 */const PAGE_CSS = `
.www-product-detail-top {
  display: grid;
  grid-template-columns: minmax(0, 1fr) 300px;
  gap: 16px;
  align-items: start;
}
@media (max-width: 768px) {
  .www-product-detail-top { grid-template-columns: minmax(0, 1fr); }
}
`
