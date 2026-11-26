import { request, unwrapData } from '@/utils/request';

import type {
  InvoiceDetailResponse,
  InvoiceListParams,
  InvoiceRecord,
  NewCustomerDailySummary,
  NewCustomerSummaryParams,
  OrderListParams,
  OrderRecord,
  RechargeListParams,
  RechargeRecord,
} from './types';

function toRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' ? (value as Record<string, unknown>) : {};
}

// ── Go 账单/订单的归一化 ───────────────────────────────────────────────
//
// 旧 /v2 与 Go 有三处系统性差异，全部在这里一次性抹平，页面模板不必感知：
//
//   1. **金额单位**：Go 一律整数分（`*_cents`），页面按元渲染（formatMoney）。
//   2. **状态枚举**：Go 是字符串（unpaid/paid/cancelled/refunded），
//      共享 `INVOICE_STATUS_MAP` / `ORDER_STATUS_MAP` 以数字为键（0/1/4/5）。
//   3. **结构**：旧 /v2 详情是嵌套的 `basic/financial/...`，Go 是扁平 DTO。
//
// 漏掉任何一项都不会报错：金额会差 100 倍、状态标签整列显示异常、
// 详情页大面积空白，而页面看起来「正常加载完成」。

/** 分 → 元（保持两位小数精度）。 */
function centsToYuan(cents: unknown): number {
  const n = Number(cents ?? 0);
  return Number.isFinite(n) ? n / 100 : 0;
}

/** Go 账单/订单状态（字符串）→ 共享映射使用的数字码（0/1/4/5）。 */
const INVOICE_STATUS_FROM_GO: Record<string, number> = {
  unpaid: 0,
  paid: 1,
  cancelled: 4,
  refunded: 5,
};

/** 前端数字状态码 → Go 的筛选参数值。 */
const INVOICE_STATUS_TO_GO: Record<string, string> = {
  '0': 'unpaid',
  '1': 'paid',
  '4': 'cancelled',
  '5': 'refunded',
};

/** Go 账单类型补充：Go 的 `normal` 在共享 INVOICE_TYPE_MAP 里也有，「new」同义。 */

/** 把 Go 的扁平账单 DTO 归一化成页面消费的 InvoiceRecord。 */
function normalizeGoAdminInvoice(raw: unknown): InvoiceRecord {
  const row = toRecord(unwrapData(raw));
  const refunds = Array.isArray(row.refunds) ? (row.refunds as Record<string, unknown>[]) : [];
  const statusRaw = typeof row.status === 'string' ? row.status : '';
  const mappedStatus = INVOICE_STATUS_FROM_GO[statusRaw];

  return {
    id: row.id as InvoiceRecord['id'],
    invoice_no: row.invoice_no as string | undefined,
    user_id: row.user_id as string | undefined,
    order_id: row.order_id as string | undefined,
    product_id: row.product_id as string | undefined,
    type: row.type as string | undefined,
    amount: centsToYuan(row.amount_cents),
    discount: centsToYuan(row.discount_cents),
    member_discount_amount: centsToYuan(row.member_discount_cents),
    paid_amount: centsToYuan(row.paid_cents),
    payable_amount: centsToYuan(row.payable_cents),
    status: mappedStatus ?? (row.status as number | string | undefined),
    billing_cycle: row.billing_cycle as string | undefined,
    quantity: row.quantity as number | undefined,
    due_date: row.due_at as string | null | undefined,
    paid_at: row.paid_at as string | null | undefined,
    finished_at: (row.paid_at || row.cancelled_at || null) as string | null | undefined,
    created_at: row.created_at as string | undefined,
    updated_at: row.updated_at as string | undefined,
    // 退款投影
    refund_amount: centsToYuan(row.refund_cents),
    refunded_at: row.refunded_at as string | null | undefined,
    is_partially_refunded: Boolean(Number(row.paid_cents ?? 0) > 0 && Number(row.refund_cents ?? 0) > 0),
    // 是否可退到余额：账单已支付且有可退余额（与旧 /v2 的 actions.can_refund_to_balance 同义）
    can_refund_to_balance: mappedStatus === 1 && Number(row.paid_cents ?? 0) > Number(row.refund_cents ?? 0),
    refundable_amount_for_balance: centsToYuan(
      Math.max(Number(row.paid_cents ?? 0) - Number(row.refund_cents ?? 0), 0),
    ),
    can_cancel: mappedStatus === 0 && Number(row.paid_cents ?? 0) === 0,
    refunds,
    user: row.user,
    requires_refund: row.requires_refund,
    requires_refund_state: row.requires_refund_state,
    provision_status: row.provision_status,
  } as InvoiceRecord;
}

/**
 * 补查订单的商品名。
 *
 * Go 的 `orderDTO` **不含** product_name / product_full_path（旧 /v2 由后端组装），
 * 因此订单列表的「产品/服务」列会空白。这里按去重后的 product_id 逐条取商品名。
 *
 * 为什么逐条而不是批量：Go 的商品列表不支持按 ID 集合过滤（只有 keyword 搜索），
 * 一页 20 条订单的去重商品通常只有个位数，逐条取比翻页搜索更可预测。
 * 失败时**静默降级**为空映射：商品名只是展示信息，让整页订单加载失败
 * 是更糟的取舍（订单金额、状态、时间都能正常看）。
 */
async function fetchProductNames(productIDs: Array<string | undefined>): Promise<Map<string, string>> {
  const ids = Array.from(new Set(productIDs.filter((id): id is string => Boolean(id))));
  const out = new Map<string, string>();
  await Promise.all(
    ids.map(async (id) => {
      try {
        const row = unwrapData<Record<string, unknown>>(
          await request.get({ url: `/admin/catalog/products/${id}`, silent: true }),
        );
        const name = typeof row?.name === 'string' ? row.name : '';
        if (name) out.set(id, name);
      } catch {
        // 单条失败不影响其它商品，也不阻断列表渲染。
      }
    }),
  );
  return out;
}

/** 把补查到的商品名写回订单记录。 */
function attachProductNames(rows: OrderRecord[], names: Map<string, string>): OrderRecord[] {
  return rows.map((row) => {
    const id = row.product_id ? String(row.product_id) : '';
    const name = id ? names.get(id) : undefined;
    return name ? { ...row, product_name: name } : row;
  });
}

/** 明细行：Go 的 `item_name/line_amount_cents` → 组件消费的 `name/amount`。 */
function normalizeGoInvoiceItem(raw: Record<string, unknown>): Record<string, unknown> {
  return {
    id: raw.id,
    // 组件读 item.name（回退 description/title），Go 的列名是 item_name。
    name: raw.item_name,
    item_type: raw.item_type,
    quantity: raw.quantity,
    unit_price: centsToYuan(raw.unit_price_cents),
    discount_amount: centsToYuan(raw.discount_amount_cents),
    // 组件读 item.amount 作为行小计。
    amount: centsToYuan(raw.line_amount_cents),
  };
}

/** Go 支付状态（字符串）→ 共享 PAYMENT_STATUS_MAP 的数字码。 */
const PAYMENT_STATUS_FROM_GO: Record<string, number> = {
  pending: 0,
  succeeded: 1,
  cancelled: 4,
  refunded: 5,
};

/** 支付记录：Go 的 `gateway_key/amount_cents` → 组件消费的 `gateway_label/amount`。 */
function normalizeGoInvoicePayment(raw: Record<string, unknown>): Record<string, unknown> {
  const statusRaw = typeof raw.status === 'string' ? raw.status : '';
  return {
    id: raw.id,
    payment_no: raw.payment_no,
    // 组件读 payment.gateway_label / channel_name；Go 只有 gateway_key 与插件名。
    gateway_label: raw.gateway_key || raw.plugin_name || '',
    channel_name: raw.option_name || raw.payment_type || '',
    plugin_name: raw.plugin_name,
    amount: centsToYuan(raw.amount_cents),
    // 组件按数字码查 PAYMENT_STATUS_MAP；不转会让状态列显示「未知」。
    status: PAYMENT_STATUS_FROM_GO[statusRaw] ?? raw.status,
    // 组件读 payment.trade_no；Go 的列名是 gateway_trade_no。
    trade_no: raw.gateway_trade_no,
    paid_at: raw.paid_at,
    created_at: raw.created_at,
  };
}

/** 把 Go 的扁平订单 DTO 归一化成页面消费的 OrderRecord。 */
function normalizeGoAdminOrder(raw: unknown): OrderRecord {
  const row = toRecord(unwrapData(raw));
  const statusRaw = typeof row.status === 'string' ? row.status : '';
  const mappedStatus = INVOICE_STATUS_FROM_GO[statusRaw];

  return {
    id: row.id as OrderRecord['id'],
    order_no: row.order_no as string | undefined,
    user_id: row.user_id as string | undefined,
    type: row.type as string | undefined,
    status: mappedStatus ?? (row.status as number | string | undefined),
    amount: centsToYuan(row.amount_cents),
    discount: centsToYuan(row.discount_cents),
    member_discount_amount: centsToYuan(row.member_discount_cents),
    paid_amount: centsToYuan(row.paid_cents),
    refund_amount: centsToYuan(row.refund_cents),
    refunded_at: row.refunded_at as string | null | undefined,
    billing_cycle: row.billing_cycle as string | undefined,
    quantity: row.quantity as number | undefined,
    service_id: row.service_id as string | undefined,
    paid_at: row.paid_at as string | null | undefined,
    finished_at: (row.paid_at || row.cancelled_at || null) as string | null | undefined,
    created_at: row.created_at as string | undefined,
    remark: row.remark as string | null | undefined,
    product_id: row.product_id as string | undefined,
    user: row.user,
  } as OrderRecord;
}

export const invoiceApi = {
  list: async (params: InvoiceListParams) => {
    // 状态筛选取前端的数字码（0/1/4/5），Go 要字符串（unpaid/paid/...）。
    const wireParams = { ...params } as Record<string, unknown>;
    if (wireParams.status !== undefined && wireParams.status !== '') {
      const mapped = INVOICE_STATUS_TO_GO[String(wireParams.status)];
      if (mapped) wireParams.status = mapped;
    }
    const page = unwrapData<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>(
      await request.get({ url: '/admin/billing/invoices', params: wireParams }),
    );
    return { ...page, list: (page?.list || []).map(normalizeGoAdminInvoice) };
  },
  detail: async (id: number | string) => {
    const raw = unwrapData<Record<string, unknown>>(await request.get({ url: `/admin/billing/invoices/${id}` }));
    const row = normalizeGoAdminInvoice(raw);
    // 详情页读的是 `detail.invoice`（旧 /v2 的嵌套约定），因此这里保持
    // `{ invoice, items, payments, logs }` 的形状，而不是把账单字段摊平到顶层。
    // 明细与支付由 Go 详情端点直接返回（列表端点恒为空）。
    return {
      invoice: row,
      items: (Array.isArray(raw?.items) ? (raw.items as Record<string, unknown>[]) : []).map(normalizeGoInvoiceItem),
      payments: (Array.isArray(raw?.payments) ? (raw.payments as Record<string, unknown>[]) : []).map(
        normalizeGoInvoicePayment,
      ),
      logs: [],
    } as InvoiceDetailResponse;
  },
  // Go 侧没有独立的「取消账单」端点（取消走账单状态机内部），暂时保留 /v2。
  cancel: (id: number | string) => request.post({ url: `/v2/admin/invoices/${id}/cancellations` }),
  // 退款到余额（唯一退款通道，动资金：加余额 + 台账 + 批次 + 红字账单）。
  // manual_mark 纯标记通道已于 2026-10-20 裁决移除。
  // 幂等键必须由调用方（退款弹窗）在「打开弹窗时」生成并在重试中复用：
  // 每次调用现生成会让网络重试/双击变成两笔独立退款，服务端幂等层形同虚设。
  refundToBalance: (
    id: number | string,
    payload: { amount: number | string; remark: string; idempotency_key: string; request_id?: string },
  ) =>
    request.post({
      url: `/admin/billing/invoices/${id}/refunds`,
      // Go 的契约：金额是整数分（amount_cents），理由字段叫 reason（不是 remark）。
      // 页面传的是元，这里换算；漏换会让退款金额变成 1/100（而且是真实扣款）。
      data: {
        amount_cents: Math.round(Number(payload.amount || 0) * 100),
        reason: payload.remark,
      },
      headers: { 'X-Request-Id': payload.request_id || payload.idempotency_key },
    }),
};

export const orderApi = {
  list: async (params: OrderListParams) => {
    const wireParams = { ...params } as Record<string, unknown>;
    if (wireParams.status !== undefined && wireParams.status !== '') {
      const mapped = INVOICE_STATUS_TO_GO[String(wireParams.status)];
      if (mapped) wireParams.status = mapped;
    }
    const page = unwrapData<{ list?: Record<string, unknown>[]; total?: number; page?: number; page_size?: number }>(
      await request.get({ url: '/admin/billing/orders', params: wireParams }),
    );
    const rows = (page?.list || []).map(normalizeGoAdminOrder);
    // Go 订单 DTO 没有商品名，补查后写回（失败时静默降级为空列）。
    const names = await fetchProductNames(rows.map((row) => (row.product_id ? String(row.product_id) : undefined)));
    return { ...page, list: attachProductNames(rows, names) };
  },
  detail: async (id: number | string) => {
    const row = normalizeGoAdminOrder(await request.get({ url: `/admin/billing/orders/${id}` }));
    const names = await fetchProductNames([row.product_id ? String(row.product_id) : undefined]);
    return attachProductNames([row], names)[0];
  },
  // 订单侧退款到余额：后端解析关联账单后走同一服务（无关联账单直接拒绝）。
  // 幂等键同样由调用方持有，理由见 invoices.refundToBalance。
  refundToBalance: (
    id: number | string,
    payload: { amount: number | string; remark: string; idempotency_key: string; request_id?: string },
  ) =>
    request.post({
      url: `/admin/billing/orders/${id}/refunds`,
      data: {
        amount_cents: Math.round(Number(payload.amount || 0) * 100),
        reason: payload.remark,
      },
      headers: { 'X-Request-Id': payload.request_id || payload.idempotency_key },
    }),
  // 取消订单：Go 侧没有管理端取消端点（订单随关联账单取消而收敛），暂时保留 /v2。
  cancel: (id: number | string) => request.post({ url: `/v2/admin/orders/${id}/cancellations` }),
};

export const financeMenuApi = {
  recharges: (params: RechargeListParams) =>
    request.get<{ list?: RechargeRecord[]; total?: number; page?: number; page_size?: number }>({
      url: '/v2/admin/finance/recharges',
      params,
    }),
  newCustomerDailySummary: (params: NewCustomerSummaryParams) =>
    request.get<NewCustomerDailySummary>({
      url: '/v2/admin/finance/new-customer-daily-summary',
      params,
    }),
};
