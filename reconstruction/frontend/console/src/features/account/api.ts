import { getJSON, patchJSON, postJSON, putJSON } from '@/api/client'
import type { Page } from '@/api/client'
import { ApiError } from '@/api/problem'

/**
 * 账户域的数据访问层（资料 / 安全设置 / 余额 / 最近流水）。
 *
 * 契约来源（与 `internal/gen/api.gen.go`、`api/openapi.yaml` 同源）：
 *   - `GET/PATCH /client/auth/me`                       资料读写
 *   - `PUT /client/auth/me/password`                    改密码（**吊销全部会话**）
 *   - `PATCH /client/auth/me/phone`、`PATCH /client/auth/me/email`  换绑
 *   - `POST /client/auth/codes/sms`、`/codes/email`     发验证码（用途 `bind_*`）
 *
 * 余额/流水的路径以**已实现的后端**为准（`internal/finance/http.go:136-137`：
 * `/client/finance/balance`、`/client/finance/ledger`）。
 * `api/openapi.yaml` 里另有一份 `/client/ledger-entries`（legacy 规格写法），
 * 二者尚未收敛；本域跟随已落地的 handler，与 `features/finance` 保持一致，
 * 避免同一个数字在两处用不同路径取。
 *
 * 约定（docs/API-DESIGN.md §1.1）：
 *   - ID 对外是字符串，不做 Number 转换（避免超过 2^53 时精度丢失）
 *   - 金额一律 `_cents` **整数分**；本文件不做任何换算，展示统一走 `format.ts`
 *   - 时间原样是 RFC 3339 字符串，不在这里解析
 *   - 错误是 RFC 9457 problem+json，由 `api/client.ts` 抛 `ApiError`
 */

/** 资料查询的缓存键（多个页面共用同一份资料）。 */
export const PROFILE_QUERY_KEY = ['console', 'account', 'profile'] as const

/** 余额查询的缓存键。 */
export const BALANCE_QUERY_KEY = ['console', 'account', 'balance'] as const

/** 账户首页「最近流水」条数（完整流水在 finance 域，按 15 条分页）。 */
export const HOME_LEDGER_SIZE = 5

/** 客户类型（OpenAPI `ClientProfile.customer_type`）。 */
export type CustomerType = 'personal' | 'enterprise' | 'channel'

/** 会员等级（可空：非会员账号后端不返回该字段）。 */
export interface MemberLevel {
  id?: string
  name?: string
}

/**
 * 当前用户资料（OpenAPI `ClientProfile`）。
 *
 * 注意：`company` / `timezone` 只在 PATCH 请求体里出现，GET 响应**不返回**，
 * 因此这里没有这两个字段——界面不能凭空显示它们的「当前值」。
 */
export interface ClientProfile {
  id: string
  account: string
  display_name?: string
  email?: string
  /** 脱敏手机号，如 `138****5678`；未绑定时不返回 */
  phone_masked?: string
  customer_type: CustomerType
  member_level?: MemberLevel | null
  /** 余额（**整数分**） */
  balance_cents?: number
  /** 推荐奖励余额（**整数分**） */
  referral_balance_cents?: number
  verified?: boolean
  created_at?: string
}

/** 资金账户余额（`internal/finance/http.go` 的 `balanceDTO`）。 */
export interface BalanceSummary {
  currency: string
  /** 可用余额（**整数分**） */
  available_cents: number
  /** 冻结余额（**整数分**） */
  frozen_cents: number
}

/** 资金流水行（`internal/finance/http.go` 的 `ledgerEntryDTO`，client 可见字段）。 */
export interface LedgerRow {
  id: string
  entry_no: string
  account_type: string
  /** 事件类型（如 `recharge` / `consumption`），展示文案见 `format.ts` */
  event_type: string
  /** 变动额（**整数分**，可负） */
  change_cents: number
  /** 变动后余额（**整数分**） */
  balance_after_cents: number
  currency: string
  source_type: string | null
  source_id: string | null
  remark: string | null
  created_at: string
}

/** 更新资料请求体（PATCH 是部分更新，未提供的字段不变）。 */
export interface UpdateProfileBody {
  display_name?: string
  company?: string
  timezone?: string
}

/** 改密码请求体。 */
export interface ChangePasswordBody {
  current_password: string
  new_password: string
}

/** 换绑手机请求体。 */
export interface ChangePhoneBody {
  phone: string
  code: string
  password: string
}

/** 换绑邮箱请求体。 */
export interface ChangeEmailBody {
  email: string
  code: string
  password: string
}

/** 读取当前用户资料。 */
export function getProfile(): Promise<ClientProfile> {
  return getJSON<ClientProfile>('/api/v1/client/auth/me')
}

/**
 * 更新资料。
 *
 * 只提交调用方明确给出的字段：PATCH 语义下漏传即不改，
 * 传空串才是「清空」——两者不能混淆。
 */
export function updateProfile(body: UpdateProfileBody): Promise<ClientProfile> {
  return patchJSON<ClientProfile>('/api/v1/client/auth/me', body)
}

/**
 * 修改密码。
 *
 * 成功后后端**吊销该用户全部会话**（access + refresh），
 * 包括发起本次请求的这台设备——调用方必须引导用户重新登录。
 * 204 无响应体，因此返回 `void`。
 */
export async function changePassword(body: ChangePasswordBody): Promise<void> {
  await putJSON<unknown>('/api/v1/client/auth/me/password', body)
}

/** 换绑手机（需新号码验证码 + 当前密码）。204 无响应体。 */
export async function changePhone(body: ChangePhoneBody): Promise<void> {
  await patchJSON<unknown>('/api/v1/client/auth/me/phone', body)
}

/** 换绑邮箱（需新邮箱验证码 + 当前密码）。204 无响应体。 */
export async function changeEmail(body: ChangeEmailBody): Promise<void> {
  await patchJSON<unknown>('/api/v1/client/auth/me/email', body)
}

/**
 * 发送换绑手机用的短信验证码。
 *
 * `purpose` 只能是 `bind_phone`：后端按「手机号 + 用途」限流，
 * 用途不匹配会让验证码在换绑时校验失败。
 */
export async function sendBindPhoneCode(phone: string): Promise<void> {
  await postJSON<unknown>('/api/v1/client/auth/codes/sms', { phone, purpose: 'bind_phone' })
}

/** 发送换绑邮箱用的邮件验证码（`purpose=bind_email`）。 */
export async function sendBindEmailCode(email: string): Promise<void> {
  await postJSON<unknown>('/api/v1/client/auth/codes/email', { email, purpose: 'bind_email' })
}

/** 账户余额。 */
export function getBalance(): Promise<BalanceSummary> {
  return getJSON<BalanceSummary>('/api/v1/client/finance/balance')
}

/**
 * 资金流水（按时间倒序，排序由后端固定）。
 *
 * 用户身份由访问令牌确定，**不传 user_id**——传了后端会以 422 拒绝
 * （静默忽略会让「筛选没生效」变成难查的问题）。
 */
export function listLedger(page: number, pageSize: number): Promise<Page<LedgerRow>> {
  return getJSON<Page<LedgerRow>>('/api/v1/client/finance/ledger', {
    page,
    page_size: pageSize,
  })
}

/**
 * 从 problem+json 的 `errors[]` 取出字段级错误（仅 422 携带）。
 *
 * 用于把 422 回填到 Arco Form 的对应字段；非 `ApiError` 或无 `errors` 时返回空 Map。
 */
export function apiFieldErrors(error: unknown): ReadonlyMap<string, string> {
  const out = new Map<string, string>()
  if (!(error instanceof ApiError)) return out
  for (const item of error.problem.errors ?? []) {
    out.set(item.field, item.message)
  }
  return out
}
