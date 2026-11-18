/**
 * 服务域（服务实例 / 续费）的对外契约类型。
 *
 * 来源：`api/openapi.yaml` 的 `ServiceInstance` / `ServiceGroupOverview` /
 * `RenewalQuote` / `PriceQuote` / `Invoice`（与 `reconstruction/internal/gen/api.gen.go` 同源）。
 *
 * 约定：
 *   - ID 对外一律是**字符串**，不转 Number（避免超过 2^53 时精度丢失）
 *   - 时间原样保留 RFC 3339 字符串，展示层再用 `format.ts` 格式化
 *   - 金额一律整数分（`_cents`），展示只经 `formatCents`，本域不做任何金额算术
 *   - 可选字段按「缺失即未知」处理：缺了就如实显示「—」，不编造默认值
 */

/**
 * 服务生命周期状态。
 *
 * 两处口径不完全一致：
 *   - OpenAPI `ServiceStatus`：`pending | active | suspended | expired | terminated`
 *   - `internal/catalog/model.go`：`provisioning | active | suspended | terminated | failed`
 *
 * 收成联合类型而不是只取一边：接口首次联调时不会因为多出一个状态而白屏；
 * 未知状态由 `ServiceStatusTag` 灰色原样展示，**不猜测语义**。
 */
export type ServiceStatus =
  | 'pending'
  | 'active'
  | 'suspended'
  | 'expired'
  | 'terminated'
  | 'provisioning'
  | 'failed'

/**
 * 服务可用动作（fail-closed 策略）。
 *
 * 后端按服务所属控制台模板计算，未知模板返回全 false。前端**必须**据此决定
 * 按钮可用性，不得自行推测（`api/openapi.yaml` 的 `ServiceAllowedActions`）。
 *
 * 字段做成可选：后端未接线/漏字段时按 false 处理（`=== true` 才显示入口），
 * 这是 fail-closed 的前端一致实现。
 */
export interface ServiceAllowedActions {
  power_on?: boolean
  power_off?: boolean
  restart?: boolean
  reset_password?: boolean
  reinstall?: boolean
  vnc?: boolean
  renew?: boolean
  upgrade?: boolean
  manage_nat?: boolean
  manage_security_group?: boolean
  manage_traffic_package?: boolean
}

/** 服务实例（列表与详情共用同一视图）。 */
export interface ServiceInstance {
  id: string
  name: string
  hostname?: string | null
  remark?: string | null
  status: ServiceStatus
  /** 一级菜单 code（**不是** product_type），服务端分组口径 */
  menu_code: string
  menu_name?: string
  product_id?: string
  product_name?: string
  product_type_code?: string
  /** 规格摘要，如 `2C4G / 40G SSD / 5Mbps` */
  spec_summary?: string
  region?: string | null
  os_image?: string | null
  /** null 表示永久有效（旧库遗留行），不是「未知」 */
  expires_at?: string | null
  auto_renew?: boolean
  allowed_actions?: ServiceAllowedActions
  created_at: string
}

/** 按一级菜单聚合的分组概览（前 5 个可见菜单 + 「其他服务」兜底）。 */
export interface ServiceGroupOverview {
  code: string
  name: string
  count: number
  /** 30 天内到期数量 */
  expiring_count?: number
  /** true 表示「其他服务」兜底分组 */
  is_fallback?: boolean
}

/** 计费周期，与 `internal/catalog/model.go` 的 `BillingCycle` 逐字一致。 */
export type BillingCycle =
  | 'monthly'
  | 'quarterly'
  | 'semiannually'
  | 'annually'
  | 'biennially'
  | 'triennially'
  | 'onetime'

/**
 * 报价（`PriceQuote`）。
 *
 * `amount_cents` 是**已计各类折扣后的应付**，前端不再做任何加减——
 * 折扣项只用于展示明细，重复计算会得出与后端不一致的金额。
 */
export interface PriceQuote {
  quote_id: string
  currency?: string
  list_price_cents?: number
  discount_cents?: number
  member_discount_cents?: number
  amount_cents: number
  billing_cycle?: BillingCycle
  /** 报价过期时刻（RFC 3339） */
  expires_at: string
}

/** 续费报价（`RenewalQuote`）：顶层是默认周期，`options` 是各周期可选报价。 */
export interface RenewalQuote extends PriceQuote {
  service_id?: string
  current_expires_at?: string | null
  new_expires_at?: string | null
  options?: PriceQuote[]
}

/** 账单状态（`InvoiceStatus`）。`partially_paid` 为派生状态。 */
export type InvoiceStatus = 'unpaid' | 'paid' | 'partially_paid' | 'cancelled' | 'refunded'

/** 账单类型（`InvoiceType`）。续费下单只应出现 `renew`，其余按原值展示。 */
export type InvoiceType =
  | 'new'
  | 'renew'
  | 'recharge'
  | 'upgrade'
  | 'deduction'
  | 'refund'
  | 'referral_credit'
  | 'manual'

/** 续费下单返回的账单（只声明本域页面展示所需字段）。 */
export interface Invoice {
  id: string
  invoice_no: string
  type: InvoiceType
  status: InvoiceStatus
  currency?: string
  amount_cents?: number
  discount_cents?: number
  member_discount_cents?: number
  payable_cents: number
  created_at: string
}

/** 列表状态筛选（只取 OpenAPI `GET /client/services` 的 `status` 枚举）。 */
export const SERVICE_STATUS_FILTERS = [
  'pending',
  'active',
  'suspended',
  'expired',
  'terminated',
] as const

export type ServiceStatusFilter = (typeof SERVICE_STATUS_FILTERS)[number]
