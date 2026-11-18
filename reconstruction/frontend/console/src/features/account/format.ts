import { formatCents } from '@/shared/format/money'

/**
 * 账户域的展示格式化。
 *
 * 只放**账户域特有**的映射：金额格式化统一用 `shared/format/money.ts`
 * （那里是整数运算，本文件不重复实现、也不做任何金额算术）。
 */

/**
 * 金额展示的**防崩**包装。
 *
 * `formatCents` 对非安全整数（浮点、NaN、超出 2^53）会抛 `RangeError`——
 * 这是正确的：金额异常不能静默截断。但在渲染期抛出会直接把整页打白，
 * 而「某一条流水的金额字段坏了」不该让用户看不到自己的余额。
 *
 * 因此这里分成三种情况，且**不做任何本地转换**（不取整、不 `Number()` 强转）：
 *   - 字段缺失（null/undefined）→ `—`
 *   - 非安全整数（后端数据异常）→ `金额异常`（明确标记，不假装正常）
 *   - 正常 → 交给 `formatCents`
 */
export function formatCentsSafe(cents: number | null | undefined): string {
  if (cents === null || cents === undefined) return '—'
  if (!Number.isSafeInteger(cents)) return '金额异常'
  return formatCents(cents)
}

/** 客户类型 → 中文（未知值原样返回，不猜语义）。 */
export function customerTypeLabel(t: string | undefined): string {
  switch (t) {
    case 'personal':
      return '个人'
    case 'enterprise':
      return '企业'
    case 'channel':
      return '渠道'
    default:
      return t ?? '—'
  }
}

/**
 * 流水事件类型 → 中文。
 *
 * 取值以 `internal/finance/ledger.go` 的 `EventType` 白名单为准；
 * 未登记的值原样展示——后端新增事件类型时界面不会显示空白，
 * 也不会被错标成某个已知类型。
 */
const EVENT_TYPE_LABELS: Record<string, string> = {
  recharge: '充值',
  payment_credit: '支付入账',
  refund_credit: '退款入账',
  referral_reward: '推荐奖励',
  manual_credit: '人工调增',
  calibration: '余额校准',
  consumption: '消费扣款',
  refund_debit: '退款扣回',
  manual_debit: '人工调减',
  sms_payg: '短信按量扣费',
  freeze: '冻结',
  unfreeze: '解冻',
  restore: '批次回补',
}

export function eventTypeLabel(t: string): string {
  return EVENT_TYPE_LABELS[t] ?? t
}

/**
 * RFC 3339 → 本地可读时间。
 *
 * 解析失败原样返回（而不是 `Invalid Date`）：后端发的是什么，
 * 报障时就该看到什么。
 */
export function formatAccountTime(iso: string | null | undefined): string {
  if (!iso) return '—'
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
