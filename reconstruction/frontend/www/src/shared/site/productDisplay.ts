/**
 * 官网商品展示的公共口径（列表页与详情页共用）。
 *
 * 只做「周期枚举 → 文案」与「整数分 → 价格行」，**不做任何金额算术**：
 * 价格来自后端 `pricing_cents`（周期 → 整数分），前端不折算周期、
 * 不比较大小、不算优惠——任何派生金额都应由后端报价给出。
 */

/** 周期 → 中文名。未知周期原样展示，不猜成「月付」（猜错会让访客按错误周期理解价格）。 */
export const CYCLE_LABEL: Record<string, string> = {
  monthly: '月付',
  quarterly: '季付',
  semiannually: '半年付',
  annually: '年付',
  biennially: '两年付',
  triennially: '三年付',
  onetime: '一次性',
  one_time: '一次性',
  month: '月付',
  year: '年付',
  once: '一次性',
}

/** 展示顺序固定为后端 `BillingCycle` 枚举顺序；未知周期在 `priceRows` 里排到最后。 */
export const CYCLE_ORDER: readonly string[] = [
  'monthly',
  'quarterly',
  'semiannually',
  'annually',
  'biennially',
  'triennially',
  'onetime',
  'one_time',
]

/** 一条「周期 / 价格（整数分）」展示行。 */
export interface PriceRow {
  cycle: string
  cents: number
}

/** 周期文案；未知值原样返回，联调时能直接看见契约漂移。 */
export function cycleLabel(cycle: string): string {
  return CYCLE_LABEL[cycle] ?? cycle
}

/**
 * `pricing_cents` → 有序价格行。
 *
 * 非安全整数（后端异常值）整行丢弃而不是截断：宁可不展示这一档，
 * 也不给访客一个错误的数字（`formatCents` 对非安全整数会抛错）。
 */
export function priceRows(
  pricing: Record<string, number> | null | undefined,
): PriceRow[] {
  if (pricing === null || pricing === undefined) return []
  const known: PriceRow[] = []
  const unknown: PriceRow[] = []

  for (const [cycle, cents] of Object.entries(pricing)) {
    if (!Number.isSafeInteger(cents)) continue
    const row = { cycle, cents }
    if (CYCLE_ORDER.includes(cycle)) known.push(row)
    else unknown.push(row)
  }

  known.sort((a, b) => CYCLE_ORDER.indexOf(a.cycle) - CYCLE_ORDER.indexOf(b.cycle))
  unknown.sort((a, b) => a.cycle.localeCompare(b.cycle))
  return [...known, ...unknown]
}

/**
 * 库存文案。
 *
 * `-1` 是后端「不限库存」的哨兵值（与建表注释一致），直接渲染会让访客
 * 把 -1 当成脏数据；`0` 明确写「售罄」，不用「0」这种需要读者自己解释的说法。
 */
export function stockLabel(stock: number | null | undefined): string {
  if (typeof stock !== 'number') return '—'
  if (stock === -1) return '不限'
  if (stock === 0) return '售罄'
  return String(stock)
}
