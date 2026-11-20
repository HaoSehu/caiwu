/**
 * Go 资金流水（`GET /client/finance/ledger`）的读取与「区间内现金收支」聚合。
 *
 * 契约（Go，统一成功信封）：
 *   - 响应是 `{ code: 0, message: "ok",
 *     data: { list: LedgerEntry[], total, page, page_size, total_pages },
 *     links: { self, next, prev } }`；
 *   - `id` 是十进制字符串（超过 2^53 也不许转 number）；
 *   - `change_cents` 带符号、必须落在安全整数范围内；
 *   - `currency` 恒为 `CNY`；`source_type` 为 `null` 或非空字符串；
 *   - `from` / `to` 是 RFC 3339 时间，服务端按**闭区间**过滤。
 *
 * 聚合口径（调用方只拉 `account_type = cash`）：
 *   - 充值：只认 `recharge` 且变动为正。`payment_credit`（第三方支付入账）、
 *     `refund_credit`（退款回余额）、`referral_reward`、`manual_credit`、`calibration`
 *     都不是充值事件——把它们并进充值总额会让「充值」混入退款与人工调增；
 *   - 账单支付：`consumption` 且变动为负、`source_type = billing_invoice_payment`；
 *   - 每日消费：变动为负的 `consumption` 或 `sms_payg`；
 *   - 退款（`refund_credit` / `refund_debit`）、调整（`manual_*` / `calibration`）、
 *     冻结（`freeze` / `unfreeze`）既不算充值也不算消费；
 *   - 日期按**浏览器本地自然日**归档（`new Date(iso)` 后取本地年月日），
 *     不能截取 UTC 字符串前 10 位——东八区 00:00–07:59 的流水会被记到前一天。
 *
 * 任何一页不完整、重复、越界、字段损坏或总量超限都整体失败（抛错），
 * 不返回部分结果、不把缺失当 0；`isCurrent()` 变为假后抛错且不再翻页，
 * 保证过期请求不会被发布。
 */

export const ledgerEventTypes = [
  'recharge',
  'payment_credit',
  'refund_credit',
  'referral_reward',
  'manual_credit',
  'calibration',
  'consumption',
  'refund_debit',
  'manual_debit',
  'sms_payg',
  'freeze',
  'unfreeze',
  'restore',
] as const;

export type LedgerEventType = (typeof ledgerEventTypes)[number];

/** 现金账单支付在台账上的来源标记。 */
export const INVOICE_PAYMENT_SOURCE = 'billing_invoice_payment';

/** 现金账户类型；非 cash 行不属于本模块的统计范围。 */
export const CASH_ACCOUNT_TYPE = 'cash';

export interface LedgerEntry {
  /** 十进制字符串，原样保留（可能超过 Number.MAX_SAFE_INTEGER）。 */
  id: string;
  accountType: string;
  eventType: LedgerEventType;
  /** wire 上的 `null` 原样保留为 `null`。 */
  sourceType: string | null;
  currency: 'CNY';
  /** 带符号整数分：正为入账，负为出账。 */
  changeCents: number;
  /** 原样保留的 RFC 3339 时间。 */
  createdAt: string;
}

export interface LedgerPage {
  items: LedgerEntry[];
  page: number;
  pageSize: number;
  total: number;
}

export interface CashActivity {
  rechargeCents: number;
  invoicePaymentCents: number;
  /** 键为本地自然日 `YYYY-MM-DD`。 */
  spendingByDay: Record<string, number>;
}

export type LedgerPageFetcher = (page: number, pageSize: number, from: string, to: string) => Promise<LedgerPage>;

/** 单次读取的条数上限：20 页 × 100 条（Go 的 page_size 上限是 100）。 */
export const MAX_LEDGER_ENTRIES = 2000;
export const LEDGER_PAGE_SIZE = 100;
export const MAX_LEDGER_PAGES = MAX_LEDGER_ENTRIES / LEDGER_PAGE_SIZE;

const RFC3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/;

/**
 * 方向由事件类型决定的入账/出账集合。
 *
 * 符号与事件方向相反（例如「充值」却是扣款）说明这一行已损坏。这种行既不能
 * 当成 0 忽略（会吞掉一笔真实变动），也不能猜它本该是什么方向，只能整批拒绝。
 * `calibration` 可正可负，`restore` / `freeze` / `unfreeze` 不表示净流入流出，
 * 因此都不约束方向。
 */
const CREDIT_EVENTS: ReadonlySet<LedgerEventType> = new Set([
  'recharge',
  'payment_credit',
  'refund_credit',
  'referral_reward',
  'manual_credit',
]);

const DEBIT_EVENTS: ReadonlySet<LedgerEventType> = new Set([
  'consumption',
  'refund_debit',
  'manual_debit',
  'sms_payg',
]);

function record(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function hasOwn(object: object, key: string) {
  return Object.prototype.hasOwnProperty.call(object, key);
}

function text(value: unknown, field: string): string {
  if (typeof value !== 'string' || !value.trim()) throw new Error(`流水字段 ${field} 无效`);
  return value;
}

export function ledgerId(value: unknown) {
  if (typeof value !== 'string' || !/^[1-9]\d*$/.test(value)) throw new Error('流水标识无效');
  return value;
}

function integer(value: unknown, field: string, min = 0) {
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < min)
    throw new Error(`流水字段 ${field} 无效`);
  return value;
}

function isEventType(value: unknown): value is LedgerEventType {
  return typeof value === 'string' && (ledgerEventTypes as readonly string[]).includes(value);
}

/**
 * 解析 RFC 3339 时间戳。
 *
 * 除了 `new Date()` 的 NaN 检查，还按字段核对日历是否真实存在：
 * 各引擎对 `2026-02-30T...` 这类越界日期并不一致（有的回滚到 3 月 2 日），
 * 只依赖 `Date` 会把不存在的日期当成合法时间混进统计。
 */
export function readRfc3339(value: unknown, field: string): Date {
  if (typeof value !== 'string' || !RFC3339.test(value))
    throw new Error(`流水字段 ${field} 不是 RFC 3339 时间`);
  const [year, month, day, hour, minute, second] = value
    .slice(0, 19)
    .split(/[-T:]/)
    .map((part) => Number(part));
  if (month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 59)
    throw new Error(`流水字段 ${field} 不是合法时间`);
  const calendar = new Date(Date.UTC(year, month - 1, day));
  if (calendar.getUTCFullYear() !== year || calendar.getUTCMonth() !== month - 1 || calendar.getUTCDate() !== day)
    throw new Error(`流水字段 ${field} 不是合法时间`);
  // ECMAScript 只保证解析 3 位小数秒；纳秒（Go 之外的上游可能给）先截到毫秒再交给 Date。
  const date = new Date(value.replace(/(\.\d{3})\d+(?=Z|[+-]\d{2}:\d{2}$)/, '$1'));
  if (Number.isNaN(date.getTime())) throw new Error(`流水字段 ${field} 不是合法时间`);
  return date;
}

/**
 * 校验 camelCase 流水模型（`readLedgerEntry` 与聚合层共用）。
 *
 * 聚合层拿到的是 API 层已经解析过的 `LedgerPage`，不能再按 snake_case 重读一遍；
 * 但「不信任上游对象」这条不变式仍然成立，所以这里逐字段复核。
 */
function assertLedgerEntry(value: unknown): LedgerEntry {
  if (!record(value) || 'data' in value || 'meta' in value) throw new Error('流水格式无效');
  const { id, accountType, eventType, sourceType, currency, changeCents, createdAt } = value;
  if (currency !== 'CNY') throw new Error('流水币种无效');
  if (!isEventType(eventType)) throw new Error('流水事件类型无效');
  if (sourceType !== null && typeof sourceType !== 'string') throw new Error('流水字段 source_type 无效');
  if (typeof sourceType === 'string' && !sourceType.trim()) throw new Error('流水字段 source_type 无效');
  // 显式收窄：上面的 typeof 检查不会跨语句把 unknown 变成 string|null。
  const normalizedSourceType: string | null = typeof sourceType === 'string' ? sourceType : null;
  const cents = integer(changeCents, 'change_cents', Number.MIN_SAFE_INTEGER);
  // 零变动是历史迁移可能留下的「渠道证据」行：不改余额，因此不计入任何桶，
  // 但也不视为损坏——它既不是充值也不是消费，把它当错误会让整张图表不可用。
  if (CREDIT_EVENTS.has(eventType) && cents < 0) throw new Error('流水入账金额方向错误');
  if (DEBIT_EVENTS.has(eventType) && cents > 0) throw new Error('流水出账金额方向错误');
  const created = text(createdAt, 'created_at');
  readRfc3339(created, 'created_at');
  return {
    id: ledgerId(id),
    accountType: text(accountType, 'account_type'),
    eventType,
    sourceType: normalizedSourceType,
    currency: 'CNY',
    changeCents: cents,
    createdAt: created,
  };
}

/** 严格读取一条流水；任何 PHP 嵌套信封都视为协议错误。 */
export function readLedgerEntry(raw: unknown): LedgerEntry {
  if (!record(raw) || 'data' in raw || 'meta' in raw) throw new Error('流水格式无效');
  return assertLedgerEntry({
    id: raw.id,
    accountType: raw.account_type,
    eventType: raw.event_type,
    sourceType: raw.source_type,
    currency: raw.currency,
    changeCents: raw.change_cents,
    createdAt: raw.created_at,
  });
}

/** 严格读取一页；分页元数据必须自洽（`total_pages = ceil(total / page_size)`）。 */
export function readLedgerPage(raw: unknown): LedgerPage {
  // 成功响应是 {code:0, message:"ok", data:{list,total,page,page_size,total_pages}, links}（ADR-0001）
  if (!record(raw) || !record(raw.data) || raw.code !== 0) throw new Error('流水列表格式无效');
  const data = raw.data;
  if (!Array.isArray(data.list)) throw new Error('流水列表格式无效');
  const page = integer(data.page, 'page', 1);
  const pageSize = integer(data.page_size, 'page_size', 1);
  const total = integer(data.total, 'total');
  if (!hasOwn(data, 'total_pages') || data.total_pages !== Math.ceil(total / pageSize))
    throw new Error('流水分页信息不一致');
  return { items: data.list.map(readLedgerEntry), page, pageSize, total };
}

/**
 * 校验一页**已经解析过**的 camelCase 结果，并返回形如 wire 的裸记录。
 *
 * 聚合层的 `fetchPage` 由 API 层提供，理论上已经过了 `readLedgerPage`；
 * 但「上游给的每一个对象都不可信」这条不变式不能靠调用约定维持，
 * 所以这里把模型字段映射回与 wire 完全一致的键名，再走同一套校验。
 */
function toWireShape(entry: Record<string, unknown>) {
  return {
    id: entry.id,
    account_type: entry.accountType,
    event_type: entry.eventType,
    source_type: entry.sourceType,
    currency: entry.currency,
    change_cents: entry.changeCents,
    created_at: entry.createdAt,
  };
}

/** 本地自然日（浏览器时区），不是 UTC 日期。 */
function civilDate(date: Date) {
  const year = date.getFullYear();
  const month = String(date.getMonth() + 1).padStart(2, '0');
  const day = String(date.getDate()).padStart(2, '0');
  return `${year}-${month}-${day}`;
}

function safeSum(left: number, right: number) {
  const sum = left + right;
  if (!Number.isSafeInteger(sum)) throw new Error('流水合计超出金额范围');
  return sum;
}

function magnitude(changeCents: number) {
  const value = -changeCents;
  if (!Number.isSafeInteger(value)) throw new Error('流水合计超出金额范围');
  return value;
}

/** 整秒时间戳：Go 的 RFC3339 输出不带小数秒，边界比较必须按秒对齐。 */
function secondOf(date: Date) {
  return Math.floor(date.getTime() / 1000);
}

/**
 * 负向 `consumption` 且来源是账单余额支付：计入「账单支付」。
 *
 * 退款扣回（`refund_debit`）同样是负向，但它是撤销支付而非新的支付，
 * 不能算进账单支付总额。
 */
function isInvoicePayment(entry: LedgerEntry) {
  return entry.changeCents < 0 && entry.eventType === 'consumption' && entry.sourceType === INVOICE_PAYMENT_SOURCE;
}

/** 日消费只认「负向 consumption」与「sms_payg」；退款/调整/冻结不在这里计入。 */
function spendingCents(entry: LedgerEntry) {
  const spends = entry.changeCents < 0 && (entry.eventType === 'consumption' || entry.eventType === 'sms_payg');
  return spends ? magnitude(entry.changeCents) : 0;
}

/** 充值只认正向来账的 `recharge`；`payment_credit` / 退款不入此列。 */
function rechargeCents(entry: LedgerEntry) {
  return entry.eventType === 'recharge' && entry.changeCents > 0 ? entry.changeCents : 0;
}

/** 规整调用方时间：必须是合法 Date，转成 RFC 3339（UTC，毫秒精度）。 */
function toRfc3339(value: unknown, field: string) {
  if (!(value instanceof Date) || Number.isNaN(value.getTime())) throw new Error(`统计区间 ${field} 无效`);
  const iso = value.toISOString();
  if (!RFC3339.test(iso)) throw new Error(`统计区间 ${field} 无效`);
  return iso;
}

/**
 * 翻页读完全部现金流水，并按事件语义聚合。
 *
 * 区间是**闭区间**：`from` / `to` 原样转 RFC 3339 发给服务端，同时用于本地复核
 * 返回行是否越界——两端不一致时宁可报错，也不发布一个来路不明的合计。
 *
 * @param from 区间起点（含）
 * @param to 区间终点（含；调用方通常传最后一天 23:59:59.999）
 * @param fetchPage 由 API 层提供：必须已按 `account_type=cash` 限定
 * @param isCurrent 每次回包后检查；为假立即抛错（过期请求不得发布任何结果）
 */
export async function loadCashActivity(
  from: Date,
  to: Date,
  fetchPage: LedgerPageFetcher,
  isCurrent: () => boolean = () => true,
): Promise<CashActivity> {
  const fromText = toRfc3339(from, 'from');
  const toText = toRfc3339(to, 'to');
  if (from.getTime() > to.getTime()) throw new Error('统计区间的起点晚于终点');
  if (typeof fetchPage !== 'function') throw new Error('统计缺少流水读取函数');
  if (typeof isCurrent !== 'function') throw new Error('统计缺少过期检查函数');
  if (!isCurrent()) throw new Error('统计请求已过期');

  let recharge = 0;
  let invoicePayments = 0;
  const spendingByDay: Record<string, number> = {};
  const seen = new Set<string>();
  let total = -1;

  for (let page = 1; ; page++) {
    if (page > MAX_LEDGER_PAGES) throw new Error('流水过多，无法完整统计');
    const batch = await fetchPage(page, LEDGER_PAGE_SIZE, fromText, toText);
    if (!isCurrent()) throw new Error('统计请求已过期');
    if (!record(batch)) throw new Error('未能取得完整现金流水');
    const { page: gotPage, pageSize: gotPageSize, total: gotTotal, items } = batch;
    if (
      !Array.isArray(items) ||
      typeof gotPage !== 'number' ||
      !Number.isSafeInteger(gotPage) ||
      gotPage !== page ||
      typeof gotPageSize !== 'number' ||
      gotPageSize !== LEDGER_PAGE_SIZE ||
      typeof gotTotal !== 'number' ||
      !Number.isSafeInteger(gotTotal) ||
      gotTotal < 0 ||
      gotTotal > MAX_LEDGER_ENTRIES
    )
      throw new Error('未能取得完整现金流水');
    if (total === -1) total = gotTotal;
    if (total !== gotTotal) throw new Error('流水总数在翻页过程中发生变化');
    // 每页必须恰好是本页应有的条数：短页代表被截断，长页代表分页越界。
    if (items.length !== Math.min(LEDGER_PAGE_SIZE, total - seen.size))
      throw new Error('未能取得完整现金流水');

    for (const raw of items) {
      if (!record(raw)) throw new Error('流水格式无效');
      // 先去重再校验：重复 ID 是分页错位，报错文案应指向分页而不是字段格式。
      if (typeof raw.id === 'string' && seen.has(raw.id)) throw new Error('流水分页数据已出现重复');
      const entry = readLedgerEntry(toWireShape(raw));
      if (seen.has(entry.id)) throw new Error('流水分页数据已出现重复');
      seen.add(entry.id);
      if (entry.accountType !== CASH_ACCOUNT_TYPE) throw new Error('现金流水中混入了非现金账户');
      const at = readRfc3339(entry.createdAt, 'created_at');
      // Go 按 `time.RFC3339` 输出，**没有小数秒**：调用方若传 .500 之类的起点，
      // 同一秒内的行会以整秒回显而看起来「早于区间」。所以边界比较统一按秒取整，
      // 既不误杀同秒的合法行，也仍能拦住真正越界的日期。
      if (secondOf(at) < secondOf(from) || secondOf(at) > secondOf(to))
        throw new Error('流水超出统计区间');

      recharge = safeSum(recharge, rechargeCents(entry));
      if (isInvoicePayment(entry)) invoicePayments = safeSum(invoicePayments, magnitude(entry.changeCents));
      const spend = spendingCents(entry);
      if (spend > 0) {
        const day = civilDate(at);
        spendingByDay[day] = safeSum(hasOwn(spendingByDay, day) ? spendingByDay[day] : 0, spend);
      }
    }
    if (seen.size === total) {
      return { rechargeCents: recharge, invoicePaymentCents: invoicePayments, spendingByDay };
    }
  }
}
