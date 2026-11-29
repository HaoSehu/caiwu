export interface PageResult<T> {
  list: T[];
  total: number;
  page?: number;
  page_size?: number;
  total_pages?: number;
  links?: unknown;
}

export interface EnvelopeLike {
  code?: unknown;
  message?: unknown;
  data?: unknown;
  links?: unknown;
}

export class EnvelopeError extends Error {
  code: string;

  constructor(code: string, message: string) {
    super(message);
    this.name = "EnvelopeError";
    this.code = code;
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null;
}

function envelopeFailure(message: string): never {
  throw new EnvelopeError("PLT_ENVELOPE_INVALID", message);
}

/**
 * 校验 Go 统一信封并取出 data。
 *
 * 过渡期仍可能遇到旧端点的裸 payload：没有 code/data 时原样返回，
 * 让尚未迁移的调用点保持可用；一旦出现 code/data 形状，就必须 code=0。
 */
export function unwrapData<T>(raw: unknown): T {
  if (isRecord(raw) && "code" in raw && "data" in raw) {
    if (Number(raw.code) !== 0) {
      envelopeFailure(
        typeof raw.message === "string" && raw.message.trim()
          ? raw.message
          : "接口返回失败",
      );
    }
    return raw.data as T;
  }
  return raw as T;
}

function optionalNumber(value: unknown): number | undefined {
  if (value === undefined || value === null) return undefined;
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : undefined;
}

/**
 * 解包分页响应。
 *
 * 兼容两种形状：
 * - Go 信封：`{code, message, data:{list,total,...}, links}`
 * - 过渡期裸 payload：`{list,total,...}`
 *
 * `links` 位于信封顶层（不在 data 内），统一提到返回值顶层。
 */
export function unwrapPage<T>(raw: unknown): PageResult<T> {
  const envelope = isRecord(raw) ? raw : {};
  const data = unwrapData<unknown>(raw);
  if (!isRecord(data) || !Array.isArray(data.list) || !Number.isFinite(Number(data.total))) {
    envelopeFailure("分页响应缺少 list 或 total");
  }
  return {
    list: data.list as T[],
    total: Number(data.total),
    page: optionalNumber(data.page),
    page_size: optionalNumber(data.page_size),
    total_pages: optionalNumber(data.total_pages),
    links: envelope.links ?? data.links,
  };
}