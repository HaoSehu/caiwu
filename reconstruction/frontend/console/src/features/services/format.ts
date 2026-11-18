/**
 * 服务域的时间与文案格式化。
 *
 * 只做展示转换，**不解析、不比较、不参与业务判断**——
 * 「是否即将到期」「还剩几天」一律由后端给出（或由列表 `expiring_count` 表达），
 * 前端用本地时钟算天数会与服务器时区/时钟漂移打架。
 */

import { formatCents } from '@/shared/format/money'

/**
 * RFC 3339 → 本地可读时间（本地时区，24 小时制）。
 *
 * 解析失败时**原样返回**而不是 `Invalid Date`：原样至少能看出后端发了什么，
 * 便于报障；显示 `Invalid Date` 只会让人以为页面坏了。
 */
export function formatDateTime(iso: string | null | undefined): string {  if (!iso) return '—'
  const ms = Date.parse(iso)
  if (Number.isNaN(ms)) return iso
  return new Date(ms).toLocaleString('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  })
}

/**
 * 展示用金额：整数分 → `¥1,234.56`，**异常输入降级为 `—`**。
 *
 * 为什么在外面再包一层：`formatCents` 对「非安全整数」会抛 `RangeError`
 * （这是正确的——金额不该被静默截断）。但后端 `int64` 的最大值约 9.22e18，
 * 远超 JS 安全整数上限 9.0e15；一旦出现极端值或字段缺失（`undefined`），
 * 直接调用会把整页渲染打断成白屏。这里把「数据异常」降级成可见的 `—`，
 * 页面其余部分继续可用——异常本身仍能被用户看见并报障。
 *
 * **仍然不做任何算术**：只做类型/范围判断后转发给 `formatCents`。
 */
export function formatCentsSafe(cents: number | null | undefined): string {
  if (typeof cents !== 'number' || !Number.isSafeInteger(cents)) return '—'
  return formatCents(cents)
}

/** 到期时间：`null` 是「永久有效」而非「未设置」，两者文案必须不同。 */
export function formatExpiresAt(iso: string | null | undefined): string {
  if (!iso) return '永久有效'
  return formatDateTime(iso)
}

/** 状态 → 中文标签。未知状态原样返回，方便联调时发现契约漂移。 */
const STATUS_LABELS: Record<string, string> = {
  pending: '待开通',
  provisioning: '开通中',
  active: '运行中',
  suspended: '已暂停',
  expired: '已过期',
  terminated: '已终止',
  failed: '异常',
}

export function serviceStatusLabel(status: string): string {
  return STATUS_LABELS[status] ?? status
}

/**
 * 状态 → Arco Tag 颜色。
 *
 * 只用语义色，不给每个状态配花哨颜色：这是「平实列表流」，
 * 状态是信息不是装饰。
 */
export function serviceStatusColor(status: string): string {
  switch (status) {
    case 'active':
      return 'green'
    case 'pending':
    case 'provisioning':
      return 'arcoblue'
    case 'suspended':
      return 'orange'
    case 'expired':
    case 'failed':
      return 'red'
    default:
      // terminated 与未知状态：中性灰
      return 'gray'
  }
}

/** 计费周期 → 中文。 */
const CYCLE_LABELS: Record<string, string> = {
  monthly: '月付',
  quarterly: '季付',
  semiannually: '半年付',
  annually: '年付',
  biennially: '两年付',
  triennially: '三年付',
  onetime: '一次性',
}

export function billingCycleLabel(cycle: string): string {
  return CYCLE_LABELS[cycle] ?? cycle
}

/**
 * 服务续费可选周期（与后端 `BillingCycle` 的周期项一致）。
 *
 * 不含 `onetime`：一次性商品没有续费语义，后端对它也没有有效的续费报价。
 * 顺序按「短周期 → 长周期」，与旧系统 `ServiceRenewService::CYCLE_SORT_MAP` 一致。
 */
export const RENEWAL_CYCLES = [
  'monthly',
  'quarterly',
  'semiannually',
  'annually',
  'biennially',
  'triennially',
] as const

export type RenewalCycle = (typeof RENEWAL_CYCLES)[number]

/** 账单状态 → 中文（续费下单后展示）。 */
const INVOICE_STATUS_LABELS: Record<string, string> = {
  unpaid: '待支付',
  paid: '已支付',
  partially_paid: '部分支付',
  cancelled: '已取消',
  refunded: '已退款',
}

export function invoiceStatusLabel(status: string): string {
  return INVOICE_STATUS_LABELS[status] ?? status
}
