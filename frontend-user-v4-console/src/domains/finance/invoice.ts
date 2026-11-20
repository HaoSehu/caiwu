export const invoiceStatusLabels = {
  unpaid: '待支付',
  paid: '已支付',
  cancelled: '已取消',
  refunded: '已退款',
} as const;

type InvoiceStatus = keyof typeof invoiceStatusLabels;

export interface Invoice {
  id: string;
  invoiceNo: string;
  orderId: string | null;
  status: InvoiceStatus;
  currency: 'CNY';
  amountCents: number;
  payableCents: number;
  paidCents: number;
  refundCents: number;
  type: string;
  createdAt: string;
  dueAt: string | null;
  paidAt: string | null;
}

export function amountDueCents(invoice: Invoice) {
  return invoice.status === 'unpaid' ? invoice.payableCents - invoice.paidCents : 0;
}

function record(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function text(value: unknown, field: string) {
  if (typeof value !== 'string' || !value.trim()) throw new Error(`账单字段 ${field} 无效`);
  return value;
}

export function invoiceId(value: unknown) {
  if (typeof value !== 'string' || !/^[1-9]\d*$/.test(value)) throw new Error('账单关联标识无效');
  return value;
}

function integer(value: unknown, field: string, min = 0) {
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < min)
    throw new Error(`账单字段 ${field} 无效`);
  return value;
}

function isStatus(value: unknown): value is InvoiceStatus {
  return typeof value === 'string' && Object.prototype.hasOwnProperty.call(invoiceStatusLabels, value);
}

export function readInvoice(raw: unknown): Invoice {
  if (!record(raw) || 'data' in raw || 'meta' in raw) throw new Error('账单格式无效');
  if (raw.currency !== 'CNY' || !isStatus(raw.status)) throw new Error('账单币种或状态无效');
  const paidCents = integer(raw.paid_cents, 'paid_cents');
  const payableCents = integer(raw.payable_cents, 'payable_cents');
  if (paidCents > payableCents) throw new Error('账单已付金额超过应付金额');
  return {
    id: invoiceId(raw.id),
    invoiceNo: text(raw.invoice_no, 'invoice_no'),
    orderId: raw.order_id === null ? null : invoiceId(raw.order_id),
    status: raw.status,
    currency: raw.currency,
    amountCents: integer(raw.amount_cents, 'amount_cents'),
    paidCents,
    payableCents,
    refundCents: integer(raw.refund_cents, 'refund_cents'),
    type: text(raw.type, 'type'),
    createdAt: text(raw.created_at, 'created_at'),
    dueAt: raw.due_at === null ? null : text(raw.due_at, 'due_at'),
    paidAt: raw.paid_at === null ? null : text(raw.paid_at, 'paid_at'),
  };
}

export function readInvoicePage(raw: unknown) {
  if (!record(raw) || !Array.isArray(raw.data) || !record(raw.meta)) throw new Error('账单列表格式无效');
  const page = integer(raw.meta.page, 'page', 1);
  const pageSize = integer(raw.meta.page_size, 'page_size', 1);
  const total = integer(raw.meta.total, 'total');
  if (raw.meta.total_pages !== Math.ceil(total / pageSize)) throw new Error('账单分页信息不一致');
  return { items: raw.data.map(readInvoice), page, pageSize, total };
}
