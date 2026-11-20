/**
 * 服务维度资金流水（`GET /client/finance/services/{serviceId}/ledger`）的读取。
 *
 * 契约（Go，统一成功信封，与全局流水 `ledger.ts` 是不同端点）：
 *   - 响应是 `{ code: 0, message: "ok",
 *     data: { list: Entry[], total, page, page_size, total_pages,
 *             summary: { income_cents, expense_cents, refund_cents } },
 *     links: { self, next, prev } }`；
 *   - `summary` 在 `data` 内（与 list 同级），是**整个服务**的口径，不是当前页合计；
 *   - `id` 是十进制字符串（可能超过 2^53，不许转 number）；
 *   - `entry_no` 非空；`invoice_no` 恒为字符串（与账单无关的事件为空串），
 *     只有 `remark` 允许 `null`；
 *   - `change_cents` 带符号（正入账、负出账），必须是安全整数；
 *   - `created_at` 是带时区偏移的 RFC 3339；
 *   - `summary` 是**整个服务**的口径，不是当前页合计，三列都是非负整数分。
 *
 * 任何字段损坏、分页元数据自洽性不成立或汇总缺失都整体失败（抛错），
 * 不返回部分结果、不把缺失当 0。
 */

// 必须带 `.ts` 扩展名：本文件被 tests/serviceLedger.test.mjs 用 node --experimental-strip-types
// 直接加载，Node 的 ESM 解析不做扩展名补全（Vite 两种写法都接受）。
import { formatBalanceText } from './balance.ts';
// 复用全局流水的 RFC 3339 校验：它不仅查格式，还核对日历是否真实存在
// （`2026-02-30T...` 这类越界日期在部分引擎会被静默回滚，只查 `Date` 会放行）。
import { readRfc3339 } from './ledger.ts';

export interface ServiceLedgerEntry {
  /** 十进制字符串，原样保留（可能超过 Number.MAX_SAFE_INTEGER）。 */
  id: string;
  entryNo: string;
  /** 关联账单号；与账单无关的事件为空串。 */
  invoiceNo: string;
  /** 事件类型是开放集合（后端新增类型不应让页面整块报错），只校验非空字符串。 */
  eventType: string;
  /** 带符号整数分：正为入账，负为出账。 */
  changeCents: number;
  /** 原样保留的 RFC 3339 时间。 */
  createdAt: string;
  remark: string | null;
}

export interface ServiceLedgerSummary {
  incomeCents: number;
  expenseCents: number;
  refundCents: number;
}

export interface ServiceLedgerPage {
  items: ServiceLedgerEntry[];
  page: number;
  pageSize: number;
  total: number;
  summary: ServiceLedgerSummary;
}

const RFC3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/;
const DECIMAL_ID = /^[1-9]\d*$/;

function record(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function text(value: unknown, field: string): string {
  if (typeof value !== 'string' || !value.trim()) throw new Error(`服务流水字段 ${field} 无效`);
  return value;
}

function integer(value: unknown, field: string, min = 0) {
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < min)
    throw new Error(`服务流水字段 ${field} 无效`);
  return value;
}

function readId(value: unknown) {
  if (typeof value !== 'string' || !DECIMAL_ID.test(value)) throw new Error('服务流水标识无效');
  return value;
}

function readCreatedAt(value: unknown): string {
  if (typeof value !== 'string' || !RFC3339.test(value) || Number.isNaN(new Date(value).getTime()))
    throw new Error('服务流水字段 created_at 不是合法 RFC 3339 时间');
  // 正则与 Date 都通过还不够：`2026-02-30T06:30:00Z` 会被 Date 接受，
  // 这里再走一次日历校验，与全局流水同一口径。
  readRfc3339(value, 'created_at');
  return value;
}

/** `invoice_no` 允许空串，但必须存在且是字符串；`remark` 是唯一的可空字段。 */
function readInvoiceNo(value: unknown): string {
  if (typeof value !== 'string') throw new Error('服务流水字段 invoice_no 无效');
  return value;
}

function readRemark(value: unknown): string | null {
  if (value === null) return null;
  if (typeof value === 'string') return value;
  throw new Error('服务流水字段 remark 无效');
}

/** 严格读取一条服务流水；PHP 嵌套信封或未知形状一律视为协议错误。 */
export function readServiceLedgerEntry(raw: unknown): ServiceLedgerEntry {
  if (!record(raw) || 'data' in raw || 'meta' in raw) throw new Error('服务流水格式无效');
  return {
    id: readId(raw.id),
    entryNo: text(raw.entry_no, 'entry_no'),
    invoiceNo: readInvoiceNo(raw.invoice_no),
    eventType: text(raw.event_type, 'event_type'),
    changeCents: integer(raw.change_cents, 'change_cents', Number.MIN_SAFE_INTEGER),
    createdAt: readCreatedAt(raw.created_at),
    remark: readRemark(raw.remark),
  };
}

/** 汇总三列是全服务口径的非负整数分。 */
export function readServiceLedgerSummary(raw: unknown): ServiceLedgerSummary {
  if (!record(raw)) throw new Error('服务流水汇总格式无效');
  return {
    incomeCents: integer(raw.income_cents, 'income_cents'),
    expenseCents: integer(raw.expense_cents, 'expense_cents'),
    refundCents: integer(raw.refund_cents, 'refund_cents'),
  };
}

/** 严格读取一页；分页元数据必须自洽（`total_pages = ceil(total / page_size)`）。 */
export function readServiceLedgerPage(raw: unknown): ServiceLedgerPage {
  // 成功响应是 {code:0, message:"ok", data:{list,total,page,page_size,total_pages,summary}, links}（ADR-0001）
  if (!record(raw) || !record(raw.data) || raw.code !== 0) throw new Error('服务流水列表格式无效');
  const data = raw.data;
  if (!Array.isArray(data.list)) throw new Error('服务流水列表格式无效');
  const page = integer(data.page, 'page', 1);
  const pageSize = integer(data.page_size, 'page_size', 1);
  const total = integer(data.total, 'total');
  if (data.total_pages !== Math.ceil(total / pageSize)) throw new Error('服务流水分页信息不一致');
  return {
    items: data.list.map(readServiceLedgerEntry),
    page,
    pageSize,
    total,
    summary: readServiceLedgerSummary(data.summary),
  };
}

/**
 * 服务流水的带符号金额文案：正数带 `+`，负号在 `¥` 之前。
 *
 * `null` 表示「尚未加载或加载失败」，必须显示 `--` 而不是 `¥0.00`——
 * 把未知当成零会让一次失败的查询看起来像「这个服务没有任何资金往来」。
 */
export function formatServiceLedgerAmount(cents: number | null): string {
  if (cents === null || !Number.isSafeInteger(cents)) return '--';
  const text = formatBalanceText(Math.abs(cents));
  return cents < 0 ? `-${text}` : `+${text}`;
}
