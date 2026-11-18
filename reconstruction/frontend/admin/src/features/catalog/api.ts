import { getJSON } from '@/api/client'
import type { Page } from '@/api/client'

/**
 * catalog 域管理端接口。
 *
 * 字段与 `internal/catalog/http.go` 的 `productResponse` 逐一对齐：
 *   - `id` / `group_id` 是**字符串**（后端 uint64 → string，避免 JS 精度丢失）
 *   - `pricing_cents` 是 `{周期: 整数分}`，**不是**单个数字，禁止当金额直接展示
 *
 * 不在此层做展示转换（周期文案、库存「不限」都是页面职责），
 * 这样同一份查询函数也能被后续的详情/编辑页复用。
 */

/** 商品售卖状态闭集（见 catalog/model.go 的 ProductStatus）。 */
export type ProductStatus = 'on_sale' | 'off_sale' | 'sold_out'

/**
 * 商品 DTO。
 *
 * `status` 刻意声明为 `string` 而不是 `ProductStatus`：后端是派生值透传，
 * 前端不应对服务端返回值做「不可能出错」的假设；展示时用类型守卫收窄。
 */
export interface ProductDTO {
  id: string
  name: string
  group_id: string | null
  product_type: string
  service_type: string | null
  console_template: string
  purchase_template_key: string | null
  display_name: string | null
  remark: string | null
  /**
   * 各计费周期的售价，单位**整数分**。
   * 键是 BillingCycle（monthly/quarterly/…/onetime）。
   */
  pricing_cents: Record<string, number>
  setup_fee_cents: number
  /** 库存；-1 表示不限（与建表注释一致） */
  stock: number
  status: string
  sort_order: number
  auto_setup: boolean
  /** 后端透传的 JSON 原文，形状不定，前端不消费 */
  config_options?: unknown
  purchase_requires?: unknown
}

/** 管理端列表查询条件（`status` / `group_id` 缺省即不过滤）。 */
export interface ProductListQuery {
  page: number
  pageSize: number
  status?: ProductStatus | undefined
  /** 字符串形式的数字 ID，空串视为不过滤 */
  groupId?: string | undefined
}

/**
 * 拉取管理端商品列表。
 *
 * 与 `/site/products` 的关键差异：这里**默认含下架商品**——
 * 运营核查下架商品时不应该要再加一个开关。
 */
export function listProducts(q: ProductListQuery): Promise<Page<ProductDTO>> {
  const params: Record<string, string | number> = {
    page: q.page,
    page_size: q.pageSize,
  }
  if (q.status !== undefined) {
    params.status = q.status
  }
  if (q.groupId !== undefined && q.groupId !== '') {
    params.group_id = q.groupId
  }
  return getJSON<Page<ProductDTO>>('/api/v1/admin/catalog/products', params)
}

/** 把后端返回的任意状态字符串收窄为闭集枚举。 */
export function isProductStatus(value: unknown): value is ProductStatus {
  return value === 'on_sale' || value === 'off_sale' || value === 'sold_out'
}

/**
 * 计费周期 → 中文后缀。
 *
 * 为什么不直接显示后端枚举：`annually` 对运营不如「年」直观；
 * 遇到未知周期时回退原值，避免静默显示空白（新周期上线时能立刻被发现）。
 */
const CYCLE_LABELS: Record<string, string> = {
  monthly: '月付',
  quarterly: '季付',
  semiannually: '半年付',
  annually: '年付',
  biennially: '两年付',
  triennially: '三年付',
  onetime: '一次性',
}

export function cycleLabel(cycle: string): string {
  return CYCLE_LABELS[cycle] ?? cycle
}
