import { deleteJSON, getJSON, patchJSON, postJSON } from '@/api/client'
import type { Page } from '@/api/client'

/**
 * 设置域的数据访问层（通知偏好 / 开放 API 密钥）。
 *
 * 契约来源：`api/openapi.yaml`
 *   - `NotificationPreferences`（`GET/PATCH /client/auth/me/notification-preferences`）
 *   - `ApiKey` / `ApiKeyCreated` / `ApiCallLog`（`/client/api-keys*`）
 * 与 `reconstruction/internal/gen/api.gen.go` 同源。
 *
 * 约定：
 *   - ID 对外是字符串，不做 Number 转换（避免超过 2^53 时精度丢失）
 *   - 时间原样展示 RFC 3339 字符串，不做本地时区换算
 *   - 本域**没有任何金额字段**；将来若出现必须用 `_cents` 整数 + formatCents
 *   - 「明文密钥只返回一次」：`ApiKeyCreated.api_secret` 仅在创建响应中出现，
 *     列表接口永远只有 `api_id`，不存在「重新查看」的调用
 */

/** 用户端列表页大小（docs/API-DESIGN.md §1.2：client 15 / admin 20）。 */
export const LIST_PAGE_SIZE = 15

// ───────────────────────── 通知偏好 ─────────────────────────

/** 通知渠道开关。三个渠道都是必填（spec `required: [inapp, email, sms]`）。 */
export interface NotificationChannels {
  inapp: boolean
  email: boolean
  sms: boolean
}

/**
 * 通知偏好。
 *
 * `event_toggles` 是「消息场景 key → 开关」的稀疏表：
 * **键不存在表示沿用渠道默认**，因此不能用 `false` 冒充「未设置」。
 */
export interface NotificationPreferences {
  channels: NotificationChannels
  event_toggles?: Record<string, boolean>
}

/** 读取通知偏好。 */
export function getNotificationPreferences(): Promise<NotificationPreferences> {
  return getJSON<NotificationPreferences>('/api/v1/client/auth/me/notification-preferences')
}

/** 更新通知偏好（PATCH 的是整份偏好，不是增量）。 */
export function updateNotificationPreferences(
  body: NotificationPreferences,
): Promise<NotificationPreferences> {
  return patchJSON<NotificationPreferences>(
    '/api/v1/client/auth/me/notification-preferences',
    body,
  )
}

/**
 * 用户可配置的消息场景。
 *
 * key 取自旧系统 `App\Constants\UserNotificationType` 的场景编码
 * （新库 `notification_messages.scene` / 模板 `scene_code` 同域），
 * 只列**面向客户**的场景；管理员侧场景不在此暴露。
 * 顺序即展示顺序，按「钱 → 服务 → 工单 → 账户」排列。
 *
 * 注意：这里不保证后端已实现全部场景。若后端收到未知 key，按契约仍可保存
 * （`event_toggles` 是开放 map），但该开关不会生效——所以文案里明确「未列出的场景
 * 沿用渠道默认」，不做虚假承诺。
 */
export interface NotificationScene {
  key: string
  label: string
  description: string
}

export const NOTIFICATION_SCENES: readonly NotificationScene[] = [
  {
    key: 'order_paid',
    label: '订单支付成功',
    description: '订单完成支付后发送开通与金额确认。',
  },
  {
    key: 'order_refunded',
    label: '退款到账',
    description: '退款完成后通知到账金额与去向。',
  },
  {
    key: 'invoice_payment_reminder',
    label: '账单待支付',
    description: '账单生成后的缴费提醒。',
  },
  {
    key: 'invoice_overdue_reminder',
    label: '账单逾期',
    description: '账单超过缴费期限后的逾期提醒。',
  },
  {
    key: 'service_due',
    label: '服务即将到期',
    description: '服务到期前的续费提醒。',
  },
  {
    key: 'auto_renew_upcoming',
    label: '即将自动续费',
    description: '自动续费执行前的提醒。',
  },
  {
    key: 'auto_renew_notice',
    label: '自动续费账单已生成',
    description: '自动续费扣款后生成的账单通知。',
  },
  {
    key: 'service_expired',
    label: '服务到期暂停',
    description: '服务到期被暂停时的通知。',
  },
  {
    key: 'service_activated',
    label: '服务开通成功',
    description: '实例开通完成后发送的交付信息。',
  },
  {
    key: 'ticket_staff_reply',
    label: '工单收到回复',
    description: '客服回复工单时提醒。',
  },
  {
    key: 'real_name_approved',
    label: '实名认证结果',
    description: '实名认证通过或未通过的通知。',
  },
]

// ───────────────────────── API 密钥 ─────────────────────────

/** 密钥权限范围，与 `ApiKeyScope` 枚举逐字一致（改动需同步 openapi.yaml）。 */
export type ApiKeyScope =
  | 'service:read'
  | 'service:write'
  | 'network:read'
  | 'network:write'
  | 'billing:read'
  | 'key:manage'
  | 'sms:read'
  | 'sms:write'

/** scope 的展示文案。 */
export interface ApiKeyScopeOption {
  value: ApiKeyScope
  label: string
  description: string
}

export const API_KEY_SCOPES: readonly ApiKeyScopeOption[] = [
  { value: 'service:read', label: '服务查询', description: '读取实例信息、状态与配置' },
  { value: 'service:write', label: '服务操作', description: '开机 / 关机 / 重启 / 重装等变更操作' },
  { value: 'network:read', label: '网络查询', description: '读取安全组与端口转发' },
  { value: 'network:write', label: '网络变更', description: '修改安全组与端口转发' },
  { value: 'billing:read', label: '账单查询', description: '读取订单、账单与资金流水' },
  { value: 'key:manage', label: '密钥管理', description: '管理本账户下的开放 API 密钥' },
  { value: 'sms:read', label: '短信查询', description: '读取短信发送记录与余量' },
  { value: 'sms:write', label: '短信发送', description: '通过开放 API 发送短信（产生费用）' },
]

/** 密钥视图（列表与更新接口共用）。 */
export interface ApiKeyRecord {
  id: string
  name: string
  /** 可公开的 API ID；老数据可能缺失，缺失时按 `--` 展示 */
  api_id?: string
  scopes: ApiKeyScope[]
  ip_allowlist?: string[]
  enabled: boolean
  /** null / 缺失 = 从未调用 */
  last_used_at?: string | null
  /** null / 缺失 = 长期有效 */
  expires_at?: string | null
  created_at: string
}

/** 创建响应：比列表多一个**一次性**明文密钥。 */
export interface ApiKeyCreated extends ApiKeyRecord {
  api_secret: string
}

/** 调用记录（保留 90 天，后端每日清理）。 */
export interface ApiCallLog {
  id: string
  method: string
  path: string
  status: number
  duration_ms?: number
  ip?: string
  created_at: string
}

/** 密钥分页列表。 */
export function listApiKeys(page: number): Promise<Page<ApiKeyRecord>> {
  return getJSON<Page<ApiKeyRecord>>('/api/v1/client/api-keys', {
    page,
    page_size: LIST_PAGE_SIZE,
  })
}

/** 创建密钥请求体。 */
export interface CreateApiKeyBody {
  name: string
  scopes: readonly ApiKeyScope[]
  ip_allowlist?: readonly string[]
}

/** 创建密钥。**明文 `api_secret` 只在这次响应里出现。** */
export function createApiKey(body: CreateApiKeyBody): Promise<ApiKeyCreated> {
  return postJSON<ApiKeyCreated>('/api/v1/client/api-keys', body)
}

/** 修改密钥的可编辑字段（名称 / 权限 / IP 白名单）。 */
export interface UpdateApiKeyBody {
  name?: string
  scopes?: readonly ApiKeyScope[]
  ip_allowlist?: readonly string[]
}

/** 修改密钥。 */
export function updateApiKey(id: string, body: UpdateApiKeyBody): Promise<ApiKeyRecord> {
  return patchJSON<ApiKeyRecord>(`/api/v1/client/api-keys/${encodeURIComponent(id)}`, body)
}

/** 删除密钥（不可恢复，204 无返回体）。 */
export function deleteApiKey(id: string): Promise<undefined> {
  return deleteJSON<undefined>(`/api/v1/client/api-keys/${encodeURIComponent(id)}`)
}

/** 启用 / 禁用密钥（204；禁用立即生效）。 */
export function setApiKeyEnabled(id: string, enabled: boolean): Promise<undefined> {
  const action = enabled ? 'enable' : 'disable'
  return postJSON<undefined>(
    `/api/v1/client/api-keys/${encodeURIComponent(id)}/${action}`,
    {},
  )
}

/** 单个密钥的调用记录。 */
export function listApiKeyCallLogs(id: string, page: number): Promise<Page<ApiCallLog>> {
  return getJSON<Page<ApiCallLog>>(
    `/api/v1/client/api-keys/${encodeURIComponent(id)}/call-logs`,
    { page, page_size: LIST_PAGE_SIZE },
  )
}

/**
 * 把多行文本解析为 IP 白名单。
 *
 * 用户输入格式宽松（每行一个，也允许逗号/空格分隔），但**不做格式校验**：
 * IP/CIDR 的合法性由后端裁决，前端猜测会造成「提示合法却被拒」或反之。
 * 这里只负责拆分与去空，并保留原始顺序。
 */
export function parseIpAllowlist(raw: string, max = 20): string[] {
  return raw
    .split(/[\s,]+/)
    .map((item) => item.trim())
    .filter((item) => item.length > 0)
    .slice(0, max)
}
