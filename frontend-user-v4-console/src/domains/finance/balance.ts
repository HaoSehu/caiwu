const CURRENCY_SYMBOL = '¥';

/** 解析余额字段：顶层裸对象、币种严格 CNY、`available_cents` 为安全整数（分）。 */
export function readAvailableCents(payload: unknown): number {
  if (payload === null || typeof payload !== 'object') {
    throw new Error('余额数据无效：响应不是对象');
  }
  const { currency, available_cents: cents } = payload as Record<string, unknown>;
  if (currency !== 'CNY') {
    throw new Error('余额数据无效：币种不是 CNY');
  }
  if (typeof cents !== 'number' || !Number.isSafeInteger(cents)) {
    throw new TypeError('余额数据无效：可用余额不是整数分');
  }
  return cents;
}

/** 整数分 → 带符号文案；未知/不安全整数给 `--`。纯字符串拆位，MAX_SAFE_INTEGER 也不丢分。 */
export function formatBalanceText(cents: number | null): string {
  if (cents === null || !Number.isSafeInteger(cents)) {
    return '--';
  }
  const digits = Math.abs(cents).toString().padStart(3, '0');
  const sign = cents < 0 ? '-' : '';
  return `${CURRENCY_SYMBOL}${sign}${digits.slice(0, -2)}.${digits.slice(-2)}`;
}
