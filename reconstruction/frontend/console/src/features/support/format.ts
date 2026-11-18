/**
 * 时间展示。
 *
 * 只做一件事：RFC 3339 字符串 → 本地可读时间。**不解析、不比较、不运算**。
 *
 * 为什么不用 `date-fns` / `dayjs`：本域只展示，不涉及区间计算与排序
 * （排序由后端 `sort=-created_at` 负责）。为了一个格式化函数引入一个依赖
 * 不划算，也会让「时间到底以谁为准」这个问题重新回到前端。
 *
 * 解析失败（后端给了非 RFC 3339 的值）时**原样返回**，而不是显示
 * `Invalid Date`：原样至少能让人看出后端发的是什么，便于报障。
 */

/** 列表/详情统一的时间格式（本地时区，24 小时制）。 */
export function formatTicketTime(iso: string | null | undefined): string {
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

/** 附件体积：只做整数除法展示，与金额无关（不涉及分/元换算）。 */
export function formatBytes(bytes: number): string {
  if (!Number.isSafeInteger(bytes) || bytes < 0) return '—'
  if (bytes < 1024) return `${String(bytes)} B`
  const kib = Math.floor(bytes / 1024)
  if (kib < 1024) return `${String(kib)} KB`
  // 保留一位小数，用整数运算完成（不引入浮点误差到展示层）
  const mibTimesTen = Math.floor((bytes * 10) / (1024 * 1024))
  const whole = Math.floor(mibTimesTen / 10)
  const frac = mibTimesTen % 10
  return `${String(whole)}.${String(frac)} MB`
}
