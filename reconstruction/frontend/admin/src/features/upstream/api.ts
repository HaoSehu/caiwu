import { getJSON, postJSON } from '@/api/client'
import type { Page } from '@/api/client'

/**
 * upstream（供应商）管理端接口。
 *
 * 契约真源：`internal/upstream/http.go` 的 supplierDTO 与路由表。
 * 三条硬约定（与后端逐条对齐，不要按直觉改）：
 *   - `id` 是**字符串**：后端把 uint64 序列化成 string 以避免 JS 精度丢失；
 *   - `status` 是 0|1 的闭集（0=停用 1=启用），不是布尔；
 *   - 列表信封是 `{data, meta, links}`，不是旧系统的 `list/total` 平铺结构。
 */

/** 供应商状态闭集，与后端 SupplierStatus 一一对应。 */
export type SupplierStatus = 0 | 1

/**
 * supplierDTO 的前端镜像。
 *
 * 可空字段在后端是 `*string`（JSON null），因此这里用 `string | null` 而不是
 * `string | undefined`：展示层要能区分「后端明确给了 null」与「字段缺失」，
 * 虽然后者对 DTO 来说不应发生，但 null 是契约内的正常值。
 */
export interface SupplierRow {
  id: string
  name: string
  code: string
  contact_name: string | null
  contact_phone: string | null
  contact_email: string | null
  website: string | null
  status: SupplierStatus
  sort_order: number
  notes: string | null
  created_at: string | null
  updated_at: string | null
}

/** 新建供应商的请求体（字段与 createSupplierRequest 对齐）。 */
export interface CreateSupplierInput {
  name: string
  code: string
  contact_name?: string
  contact_phone?: string
  contact_email?: string
  website?: string
  status?: SupplierStatus
  sort_order?: number
  notes?: string
}

/** 列表筛选条件。status 用 null 表示「不筛选」——0 是合法状态，不能拿零值当未选。 */
export interface SupplierFilter {
  keyword: string
  status: SupplierStatus | null
}

/**
 * 拉取供应商列表。
 *
 * page_size 上限 100 由后端归一化；前端传超界值不会报错，但 meta 会回填真实值，
 * 因此分页器必须以 `meta.page_size` 为准（不要用本地 state 覆盖）。
 */
export async function listSuppliers(
  page: number,
  pageSize: number,
  filter: SupplierFilter,
): Promise<Page<SupplierRow>> {
  // 空参数不入 query：后端把空 keyword 当「不筛选」，但多传一个空串会让
  // links.self 里出现 `keyword=`，翻页时携带无意义的参数
  const params: Record<string, string | number> = { page, page_size: pageSize }
  if (filter.keyword !== '') params.keyword = filter.keyword
  if (filter.status !== null) params.status = filter.status
  return getJSON<Page<SupplierRow>>('/api/v1/admin/upstream/suppliers', params)
}

/**
 * 新建供应商。
 *
 * 编码冲突返回 **409 + problem+json**（UPS_SUPPLIER_CODE_TAKEN），detail 里带
 * 业务原因；调用方应把 ApiError 直接交给 ApiErrorBanner，不要吞掉 detail。
 */
export async function createSupplier(input: CreateSupplierInput): Promise<SupplierRow> {
  return postJSON<SupplierRow>('/api/v1/admin/upstream/suppliers', input)
}

/**
 * 启用 / 停用供应商（幂等：重复提交同一状态不报错）。
 *
 * 返回更新后的完整资源，调用方成功后 invalidate 列表即可，不必本地拼接行数据。
 */
export async function setSupplierStatus(
  id: string,
  status: SupplierStatus,
): Promise<SupplierRow> {
  return postJSON<SupplierRow>(
    `/api/v1/admin/upstream/suppliers/${encodeURIComponent(id)}/status`,
    { status },
  )
}
