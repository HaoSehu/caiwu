/**
 * 金额格式化：后端传**整数分**，前端只做展示，不做金额计算。
 *
 * 硬约束（执行卡 §四）：
 *   后端一律 int64 最小单位（分）；前端**禁止** parseFloat / toFixed 做金额运算。
 *
 * 为什么不能用 float：
 *   0.1 + 0.2 !== 0.3。金额一旦经过 IEEE754 就会在分位上产生误差，
 *   对账时表现为「差 1 分」，排查代价极高。
 *
 * 本文件只做两件事：
 *   1. `formatCents` —— 整数分 → 展示字符串（千分位 + 两位小数）
 *   2. `parseYuan`   —— 用户输入的「元」字符串 → 整数分（严格校验，失败返回 null）
 * 所有算术都在整数域完成。
 */

/** 分/元换算基数。 */
const CENTS_PER_YUAN = 100

/**
 * 把整数分格式化为人民币展示。
 *
 * @param cents 整数分（可负，表示欠费/退款）
 * @param opts.withSymbol 是否加 `¥` 前缀（默认 true）
 * @returns 如 `¥1,234.56`；负数 `-¥1,234.56`
 *
 * 不用 `Intl.NumberFormat` 的 currency 模式，因为它在某些环境下会做
 * 隐式浮点转换，且不同 Node/浏览器实现的小数位处理有差异。
 * 这里手工做整数除法/取模，完全确定。
 */
export function formatCents(
  cents: number,
  opts: { withSymbol?: boolean } = {},
): string {
  if (!Number.isSafeInteger(cents)) {
    // 超出安全整数范围（> 2^53 分 ≈ 9 万亿亿元）说明数据异常，不静默截断
    throw new RangeError(`金额不是安全整数: ${String(cents)}`)
  }
  const withSymbol = opts.withSymbol ?? true
  const negative = cents < 0
  const abs = Math.abs(cents)

  const yuan = Math.trunc(abs / CENTS_PER_YUAN)
  const fen = abs % CENTS_PER_YUAN

  const yuanStr = groupThousands(String(yuan))
  const fenStr = String(fen).padStart(2, '0')

  const sign = negative ? '-' : ''
  const symbol = withSymbol ? '¥' : ''
  return `${sign}${symbol}${yuanStr}.${fenStr}`
}

/** 整数部分加千分位分隔（不使用正则以外的浮点操作）。 */
function groupThousands(digits: string): string {
  if (digits.length <= 3) return digits
  const parts: string[] = []
  for (let end = digits.length; end > 0; end -= 3) {
    parts.unshift(digits.slice(Math.max(0, end - 3), end))
  }
  return parts.join(',')
}

/**
 * 把用户输入的「元」字符串解析为整数分。
 *
 * 严格规则（任一不满足即返回 null，**不猜测用户意图**）：
 *   - 仅允许数字、最多一个小数点、小数点后 0~2 位
 *   - 不允许负号（退款等负向操作由专门入口处理，不在通用输入里）
 *   - 不允许千分位逗号（避免 `1,5` 到底是 15 还是 1.5 的歧义）
 *   - 不接受科学计数法
 *
 * @example parseYuan('12.34') === 1234
 * @example parseYuan('12.345') === null   // 超过 2 位小数
 * @example parseYuan('')        === null
 */
export function parseYuan(input: string): number | null {
  const s = input.trim()
  if (s === '') return null

  // ^\d+ 或 ^\d*\.\d{1,2}$ —— 不允许负号/逗号/科学计数
  if (!/^\d+(\.\d{1,2})?$/.test(s) && !/^\.\d{1,2}$/.test(s)) {
    return null
  }

  const [intPart = '0', fracPart = ''] = s.split('.')
  const yuan = Number(intPart === '' ? '0' : intPart)
  if (!Number.isSafeInteger(yuan)) return null

  const fen = Number((fracPart + '00').slice(0, 2))
  if (!Number.isSafeInteger(fen)) return null

  const total = yuan * CENTS_PER_YUAN + fen
  if (!Number.isSafeInteger(total)) return null
  return total
}

/** 整数分 → 纯数字字符串（用于 input 的 value，无符号无千分位）。 */
export function centsToInput(cents: number): string {
  if (!Number.isSafeInteger(cents)) {
    throw new RangeError(`金额不是安全整数: ${String(cents)}`)
  }
  const abs = Math.abs(cents)
  const yuan = Math.trunc(abs / CENTS_PER_YUAN)
  const fen = abs % CENTS_PER_YUAN
  return `${String(yuan)}.${String(fen).padStart(2, '0')}`
}
