import { getJSON, postJSON } from '@/api/client'
import type { Page } from '@/api/client'

/**
 * 下单入口的数据访问层（公开站点 `/api/v1/site/*`，匿名可达、不带 token）。
 *
 * 契约来源 `api/openapi.yaml`：
 *   - `GET  /site/products`                    商品列表
 *   - `GET  /site/products/{id}`               商品详情（含 `billing_cycles` / `config_schema`）
 *   - `POST /site/products/{id}/quotes`        询价（匿名，IP 级限流）
 *
 * 只拼路径、钉死返回类型，**不做**字段改名与默认值填充；
 * 金额字段是**整数分**，展示一律交给 `formatCents`，本层不做任何运算。
 */

/** 配置值：只允许标量（与 `config` 的 additionalProperties 收敛口径一致）。 */
export type ConfigValue = string | number | boolean

/** 公开商品（`SiteProduct`）。字段与 OpenAPI 一一对应，只声明用到的。 */
export interface SiteProduct {
  id: string
  name: string
  /** 运营配置的展示名；为空时用 `name` */
  display_name?: string
  /** 多级分组拼接后的完整路径 */
  full_path: string
  summary?: string
  /** 起售价（**整数分**） */
  price_from_cents: number
  /** 可售计费周期（如 `monthly` / `annually` / `one_time`） */
  billing_cycles?: string[]
  /** 配置项描述（形态不固定，由 `config.ts` 做防御式解析） */
  config_schema?: Record<string, unknown>
  /** 是否有货；只有后端明确给 `false` 时才视为缺货 */
  stock_available?: boolean
}

/** 报价（`PriceQuote`）。 */
export interface PriceQuote {
  quote_id: string
  /** 应付金额（**整数分**，已含折扣，前端不重算） */
  amount_cents: number
  /** 报价过期时刻（RFC 3339） */
  expires_at: string
  currency?: string
  list_price_cents?: number
  discount_cents?: number
  member_discount_cents?: number
  billing_cycle?: string
}

/** 询价请求体（`siteCreateProductQuote`）。 */
export interface QuoteBody {
  billing_cycle: string
  quantity: number
  config: Readonly<Record<string, ConfigValue>>
}

/** 商品列表（官网只需要第一页，用作「下单入口」的商品选择）。 */
export async function listProducts(): Promise<SiteProduct[]> {
  const page = await getJSON<Page<SiteProduct>>('/api/v1/site/products', {
    page: 1,
    page_size: 50,
  })
  return page.data
}

/** 商品详情。 */
export function getProduct(id: string): Promise<SiteProduct> {
  return getJSON<SiteProduct>(`/api/v1/site/products/${encodeURIComponent(id)}`)
}

/**
 * 询价。
 *
 * 匿名调用，后端按 IP 限流（429 由 `ApiErrorBanner` 单独说明）。
 * 数量恒为 1：旧系统与 `CheckoutService` 都只接受 1，前端不提供数量输入，
 * 避免给出「可以买多台」的假象。
 */
export function createQuote(id: string, body: QuoteBody): Promise<PriceQuote> {
  return postJSON<PriceQuote>(`/api/v1/site/products/${encodeURIComponent(id)}/quotes`, body)
}
