import { formatCents } from '@/shared/format/money'

/**
 * 下单入口的展示格式化。
 *
 * 只做展示转换，**不解析、不比较、不参与业务判断**。
 */

/**
 * 展示用金额：整数分 → `¥1,234.56`，**异常输入降级为 `—`**。
 *
 * `formatCents` 对非安全整数会抛 `RangeError`（这是正确的），
 * 但字段缺失/后端给超范围值时会把整页打断成白屏。这里把「数据异常」
 * 降级成可见的 `—`，页面其余部分继续可用。
 *
 * **不做任何算术**：只做类型/范围判断后转发给 `formatCents`。
 */
export function formatCentsSafe(cents: number | null | undefined): string {
  if (typeof cents !== 'number' || !Number.isSafeInteger(cents)) return '—'
  return formatCents(cents)
}

/**
 * RFC 3339 → 本地可读时间。
 *
 * 解析失败时原样返回而不是 `Invalid Date`：原样至少能看出后端发了什么。
 */
export function formatDateTime(iso: string | null | undefined): string {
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

/** 计费周期 → 中文标签；未知周期原样返回（联调时能看见契约漂移）。 */
const CYCLE_LABELS: Record<string, string> = {
  monthly: '月付',
  quarter: '季付',
  quarterly: '季付',
  semiannually: '半年付',
  annually: '年付',
  biennially: '两年付',
  triennially: '三年付',
  one_time: '一次性',
  month: '月付',
  year: '年付',
  once: '一次性',
}

export function billingCycleLabel(cycle: string): string {
  return CYCLE_LABELS[cycle] ?? cycle
}

/** 周期是否带续费语义（用于文案：一次性商品没有「续费」）。 */
export function isRecurringCycle(cycle: string): boolean {
  return cycle !== 'one_time' && cycle !== 'once'
}
