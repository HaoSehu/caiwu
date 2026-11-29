const IDEMPOTENCY_KEY_PATTERN = /^[A-Za-z0-9_-]{16,128}$/;

export class IdempotencyKeyError extends Error {
  code = "PLT_IDEMPOTENCY_KEY_INVALID";

  constructor(message: string) {
    super(message);
    this.name = "IdempotencyKeyError";
  }
}

/**
 * 校验调用方传入的幂等键。
 *
 * 规则（契约 `IdempotencyKeyRequired`）：16..128 位，仅允许字母、数字、
 * 下划线与连字符。非法键必须在发请求前拦下，避免必然 422。
 *
 * 共享客户端**不会**为资金写自动生成随机键：一次业务动作必须只生成一次，
 * 重试时复用同一个键，否则重试会被后端判成两次合法操作。
 */
export function resolveIdempotencyKey(value: unknown): string {
  const key = typeof value === "string" ? value.trim() : "";
  if (!IDEMPOTENCY_KEY_PATTERN.test(key)) {
    throw new IdempotencyKeyError(
      "幂等键格式不合法（需 16..128 位，仅限字母、数字、下划线与连字符）",
    );
  }
  return key;
}

/**
 * 由业务动作生成一次幂等键，调用方负责在重试时复用。
 * 不要在 HTTP 客户端拦截器里调用本函数。
 */
export function createIdempotencyKey(): string {
  const uuid = globalThis.crypto?.randomUUID?.();
  if (uuid) {
    return uuid.replace(/-/g, "");
  }
  const random = Math.random().toString(36).slice(2).padEnd(16, "0");
  return `${Date.now()}${random}`.slice(0, 32);
}