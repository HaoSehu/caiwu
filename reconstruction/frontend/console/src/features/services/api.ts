import { getJSON, patchJSON } from '@/api/client'
import type { Page } from '@/api/client'
import { toApiError } from '@/api/problem'
import { useAuth } from '@/shared/auth/useAuth'

import type {
  Invoice,
  RenewalQuote,
  ServiceGroupOverview,
  ServiceInstance,
  ServiceStatusFilter,
} from './types'
import type { RenewalCycle } from './format'

/**
 * 服务域的数据访问层。
 *
 * 契约来源：`api/openapi.yaml`
 *   - `GET   /client/services`                      列表（`group_by=menu|none`、`status`、`q`）
 *   - `GET   /client/services/overview`             分组概览
 *   - `GET   /client/services/{id}`                 详情（含 `allowed_actions`）
 *   - `GET   /client/services/{id}/renewals`        续费报价（多周期）
 *   - `POST  /client/services/{id}/renewals`        创建续费订单（**必须**带 Idempotency-Key）
 *   - `PATCH /client/services/{id}/auto-renew`      自动续费开关
 *
 * 只做三件事：拼路径、传参、钉死返回类型。**不做**字段改名、默认值填充，
 * 也不在客户端做金额加减（报价的 `amount_cents` 就是应付金额）。
 *
 * 越权防护：后端从 JWT 取 userID，前端不传 `user_id`——传了也不会被采信。
 */

/** 用户端列表页大小（docs/API-DESIGN.md §1.2：client 15 / admin 20）。 */
export const LIST_PAGE_SIZE = 15

/** 续费报价在页面侧的缓存时长：超过后按「报价可能已过期」提示重新获取。 */
export const RENEWAL_QUOTE_STALE_MS = 60_000

/** 列表查询条件。 */
export interface ListServicesParams {
  page: number
  /** 不传 = 全部状态 */
  status?: ServiceStatusFilter | ''
  /** 名称 / 主机名 / ID 模糊搜索；空串不传 */
  q?: string
}

/**
 * 服务列表（平铺）。
 *
 * 传 `group_by=none` 明确表示不需要服务端分组：本域列表按行展示并自行分页，
 * 服务端分组只影响「分组概览」的计数口径，行数据仍是同一个 `ServiceInstance` 数组。
 */
export function listServices(params: ListServicesParams): Promise<Page<ServiceInstance>> {
  const query: Record<string, string | number> = {
    page: params.page,
    page_size: LIST_PAGE_SIZE,
    group_by: 'none',
  }
  if (params.status) query.status = params.status
  if (params.q) query.q = params.q
  return getJSON<Page<ServiceInstance>>('/api/v1/client/services', query)
}

/** 分组概览。响应是 `{ data: [...] }` 而不是分页信封（无 meta）。 */
export function getServicesOverview(): Promise<{ data: ServiceGroupOverview[] }> {
  return getJSON<{ data: ServiceGroupOverview[] }>('/api/v1/client/services/overview')
}

/** 服务详情。 */
export function getService(id: string): Promise<ServiceInstance> {
  return getJSON<ServiceInstance>(`/api/v1/client/services/${encodeURIComponent(id)}`)
}

/**
 * 续费报价。
 *
 * `billing_cycle` 不传时由后端返回默认周期（顶层字段）+ `options` 各周期报价。
 * **`user_coupon_id` 不暴露给用户手填**：券是账户侧资产，手填 ID 既不可发现
 * 也不安全；等有「选券」界面再作为参数开放。
 */
export function getRenewalQuote(
  id: string,
  billingCycle?: RenewalCycle,
): Promise<RenewalQuote> {
  const query: Record<string, string> = {}
  if (billingCycle) query.billing_cycle = billingCycle
  return getJSON<RenewalQuote>(
    `/api/v1/client/services/${encodeURIComponent(id)}/renewals`,
    query,
  )
}

/**
 * 生成幂等键。
 *
 * 后端要求 `^[A-Za-z0-9_-]{16,128}$`。`crypto.randomUUID()`（36 字符，含连字符）
 * 满足字符集与长度；**不用时间戳**——同一毫秒内双击会撞键。
 * 不支持 Web Crypto 的环境直接抛错，而不是退化成可碰撞的键：
 * 资金类写操作宁可不发。
 */
export function newIdempotencyKey(): string {
  // 类型层 `globalThis.crypto` 是非可选的，但非安全上下文（http）里它运行时为 undefined，
  // 因此按可选读取而不是相信 lib.dom 的类型
  const { crypto: cryptoObj } = globalThis as { crypto?: Crypto }
  if (typeof cryptoObj?.randomUUID !== 'function') {
    throw new Error('当前环境不支持 crypto.randomUUID，无法安全地发起续费请求')
  }
  return cryptoObj.randomUUID()
}

/** 续费下单请求体。 */
export interface CreateRenewalBody {
  billing_cycle: RenewalCycle
  /** 可选的报价 ID（后端据此校验报价未被篡改 / 未过期） */
  quote_id?: string
  user_coupon_id?: string | null
}

/**
 * 创建续费订单。
 *
 * **幂等键由调用方传入**，而不是这里现场生成：用户双击、网络重试、
 * React StrictMode 双调用等场景都必须复用同一个键，否则会重复建单。
 * 键的生命周期由页面在「开始一次新的续费意图」时创建。
 *
 * `postJSON` 不暴露自定义 header，而本批次硬约束是只写本域目录；因此这里
 * 内联一个只多一个 header 的等价实现，URL 解析与 problem+json 解析仍复用
 * `@/api/*`（**不**另写一套错误解析）。
 */
export async function createRenewal(
  id: string,
  body: CreateRenewalBody,
  idempotencyKey: string,
): Promise<Invoice> {
  const token = useAuth.getState().accessToken
  const res = await fetch(
    new URL(`/api/v1/client/services/${encodeURIComponent(id)}/renewals`, window.location.origin),
    {
      method: 'POST',
      headers: {
        Accept: 'application/json',
        'Content-Type': 'application/json',
        'Idempotency-Key': idempotencyKey,
        ...(token ? { Authorization: `Bearer ${token}` } : {}),
      },
      credentials: 'include',
      body: JSON.stringify(body),
    },
  )

  if (!res.ok) {
    // 与 api/client.ts 的 handle() 保持同一语义：401 清会话，其余转 ApiError
    if (res.status === 401) {
      useAuth.getState().clear()
    }
    throw await toApiError(res)
  }
  if (res.status === 204 || res.status === 202) {
    // 契约上 201 返回 Invoice；204/202 属于异常路径，交由调用方按 undefined 处理
    return undefined as unknown as Invoice
  }
  return (await res.json()) as Invoice
}

/** 自动续费开关（PATCH，返回更新后的服务）。 */
export function setAutoRenew(id: string, enabled: boolean): Promise<ServiceInstance> {
  return patchJSON<ServiceInstance>(
    `/api/v1/client/services/${encodeURIComponent(id)}/auto-renew`,
    { enabled },
  )
}
