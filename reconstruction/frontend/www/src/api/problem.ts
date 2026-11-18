/**
 * RFC 9457 `application/problem+json` 解析。
 *
 * 后端统一用 problem+json（ADR：不用 code=0 信封），前端必须按标准解析，
 * 而不是去读 `data.code` / `data.message`。
 *
 * 规范字段（docs/API-DESIGN.md §1.3）：
 *   type       URI，标识错误类型（可用于前端映射文案）
 *   title      面向人的简短摘要（同 type 应稳定）
 *   status     HTTP 状态码（冗余，但用于交叉校验）
 *   detail     本次出现的具体说明（可含变量）
 *   instance   本次请求的 URI
 *
 * 后端扩展字段（本项目约定）：
 *   code       业务码 `DOMAIN_REASON`，如 BIL_INVOICE_PAID（前端用它做精确分支）
 *   request_id 全链路追踪 ID，便于用户报障时定位
 */

/** 字段级校验错误，仅 422 响应携带（docs/API-DESIGN.md §1.3）。 */
export interface ProblemFieldError {
  readonly field: string
  readonly message: string
}

/** Problem 是 RFC 9457 的 JSON 形态。 */
export interface Problem {
  readonly type: string
  readonly title: string
  readonly status: number
  readonly detail?: string
  readonly instance?: string
  /** 业务码，如 `FIN_INSUFFICIENT_BALANCE` / `IDN_FORBIDDEN` */
  readonly code?: string
  readonly request_id?: string
  /** 字段级校验错误，仅 422 携带；表单可据此逐字段标红 */
  readonly errors?: readonly ProblemFieldError[]
}

/** 把后端 `errors` 宽松解析为字段错误数组（内容不合法时丢弃，不猜测）。 */
function parseFieldErrors(raw: unknown): readonly ProblemFieldError[] | undefined {
  if (!Array.isArray(raw)) return undefined
  const out: ProblemFieldError[] = []
  for (const item of raw) {
    if (typeof item !== 'object' || item === null) continue
    const { field, message } = item as { field?: unknown; message?: unknown }
    if (typeof field === 'string' && typeof message === 'string') {
      out.push({ field, message })
    }
  }
  return out.length > 0 ? out : undefined
}

/** ApiError 是携带 Problem 的异常，供 TanStack Query 的 onError 处理。 */
export class ApiError extends Error {
  readonly problem: Problem
  /** 原始 HTTP 状态码（problem.status 可能缺失或与它不一致） */
  readonly httpStatus: number

  constructor(problem: Problem, httpStatus: number) {
    // detail 比 title 更具体，优先展示
    super(problem.detail ?? problem.title)
    this.name = 'ApiError'
    this.problem = problem
    this.httpStatus = httpStatus
  }

  /** 业务码是否匹配（用于精确分支，如余额不足需引导充值）。 */
  isCode(code: string): boolean {
    return this.problem.code === code
  }

  /** 取某字段的校验错误文案（仅 422 携带）；没有则返回 undefined。 */
  fieldError(field: string): string | undefined {
    return this.problem.errors?.find((e) => e.field === field)?.message
  }
}

/** 判断响应是否为 problem+json。 */
export function isProblemResponse(res: Response): boolean {
  const ct = res.headers.get('content-type') ?? ''
  return ct.includes('application/problem+json')
}

/**
 * 从 HTTP 响应构造错误。
 *
 * - problem+json  → 按 RFC 9457 解析
 * - 其它 JSON     → 兜底：不假设 code=0 信封，只取 message/error 字段
 * - 非 JSON       → 用状态文本
 *
 * **绝不**把响应体原样拼进用户可见文案——可能含内网地址或 SQL 片段。
 */
export async function toApiError(res: Response): Promise<ApiError> {
  if (isProblemResponse(res)) {
    try {
      const raw = (await res.json()) as Partial<Problem> & { errors?: unknown }
      const errors = parseFieldErrors(raw.errors)
      return new ApiError(
        {
          type: raw.type ?? 'about:blank',
          title: raw.title ?? defaultTitle(res.status),
          status: raw.status ?? res.status,
          ...(raw.detail !== undefined ? { detail: raw.detail } : {}),
          ...(raw.instance !== undefined ? { instance: raw.instance } : {}),
          ...(raw.code !== undefined ? { code: raw.code } : {}),
          ...(raw.request_id !== undefined ? { request_id: raw.request_id } : {}),
          ...(errors !== undefined ? { errors } : {}),
        },
        res.status,
      )
    } catch {
      // problem+json 声明了但解析失败：不信任内容
      return new ApiError(
        { type: 'about:blank', title: defaultTitle(res.status), status: res.status },
        res.status,
      )
    }
  }

  return new ApiError(
    { type: 'about:blank', title: defaultTitle(res.status), status: res.status },
    res.status,
  )
}

/** 状态码 → 中文摘要（与后端 codeTitle 保持语义一致，但不依赖它）。 */
function defaultTitle(status: number): string {
  switch (status) {
    case 400:
      return '请求参数有误'
    case 401:
      return '未登录或登录已过期'
    case 403:
      return '没有权限执行该操作'
    case 404:
      return '资源不存在'
    case 409:
      return '操作冲突，请刷新后重试'
    case 422:
      return '提交的内容不合法'
    case 429:
      return '操作过于频繁，请稍后再试'
    default:
      if (status >= 500) return '服务暂时不可用'
      return '请求失败'
  }
}
