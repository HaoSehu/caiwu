import type { QueryParams } from '@/api/http';
import { dataEnvelope, getEnvelope, postEnvelope, toRecord } from '@/api/http';
import type {
  ClientFinanceListParams,
  CouponRecord,
  CouponSummary,
  FinanceLedgerRecord,
  FinanceLedgerSummary,
  InvoiceAlipayPaymentPayload,
  InvoiceAlipayStatusPayload,
  InvoiceBalancePaymentResult,
  InvoiceCreatePayload,
  InvoiceRecord,
  OrderRecord,
  PagedList,
  PaymentRecord,
  RechargeGatewayOptionsPayload,
  RechargeOrderPayload,
  RechargeStatusPayload,
} from '@/types/client';

interface V2InvoiceDetailPayload {
  invoice?: Record<string, unknown> | null;
}

type V2ClientLedgerPayload = PagedList<FinanceLedgerRecord> & {
  summary?: FinanceLedgerSummary;
};

function normalizeV2InvoiceDetail(payload: V2InvoiceDetailPayload | null | undefined): InvoiceRecord {
  const invoice = toRecord(payload?.invoice);
  const basic = toRecord(invoice.basic);
  const display = toRecord(invoice.display);
  const financial = toRecord(invoice.financial);
  const order = toRecord(invoice.order);
  const product = toRecord(invoice.product);
  const service = toRecord(invoice.service);
  const configuration = toRecord(invoice.configuration);
  const paymentChain = toRecord(invoice.payment_chain);
  const paymentOptions = toRecord(invoice.payment_options);
  const timestamps = toRecord(invoice.timestamps);

  return {
    id: Number(invoice.id || 0),
    invoice_no: String(basic.invoice_no || ''),
    type: String(basic.type || ''),
    type_label: String(basic.type_label || ''),
    status: basic.status as number | string | undefined,
    status_label: basic.status_label as string | undefined,
    billing_cycle: basic.billing_cycle as string | undefined,
    quantity: basic.quantity as number | undefined,
    due_date: basic.due_date as string | undefined,
    product_spec_snapshot: display.product_spec_snapshot as string | undefined,
    product_spec_display: display.product_spec_display as string | undefined,
    product_display_name: display.product_display_name as string | undefined,
    combined_display_name: display.combined_display_name as string | undefined,
    product_full_path: display.product_full_path as string | undefined,
    member_discount_amount: display.member_discount_amount as number | string | undefined,
    member_discount_snapshot: display.member_discount_snapshot as InvoiceRecord['member_discount_snapshot'],
    coupon_code: display.coupon_code as string | undefined,
    coupon_name: display.coupon_name as string | undefined,
    summary: display.summary as InvoiceRecord['summary'],
    amount: financial.amount as number | string | undefined,
    discount: financial.discount as number | string | undefined,
    paid_amount: financial.paid_amount as number | string | undefined,
    payable_amount: financial.payable_amount as number | string | undefined,
    paid_at: financial.paid_at as string | undefined,
    order_id: order.id,
    order: invoice.order as InvoiceRecord['order'],
    product_id: Number(product.id || 0),
    product: invoice.product as InvoiceRecord['product'],
    service_id: Number(paymentOptions.service_id || service.id || 0),
    service: invoice.service as InvoiceRecord['service'],
    scene: invoice.scene,
    config_snapshot: configuration.config_snapshot as Record<string, unknown> | null,
    config_pricing_snapshot: configuration.config_pricing_snapshot as Record<string, unknown> | null,
    coupon: configuration.coupon,
    payment_summary: paymentChain.payment_summary as InvoiceRecord['payment_summary'],
    payments: Array.isArray(paymentChain.payments) ? (paymentChain.payments as PaymentRecord[]) : [],
    pay_methods: Array.isArray(paymentOptions.pay_methods)
      ? (paymentOptions.pay_methods as InvoiceRecord['pay_methods'])
      : [],
    payment_security: (paymentOptions.payment_security as InvoiceRecord['payment_security']) || null,
    can_cancel: paymentOptions.can_cancel,
    items: Array.isArray(invoice.items) ? invoice.items : [],
    logs: Array.isArray(invoice.logs) ? invoice.logs : [],
    created_at: timestamps.created_at as string | undefined,
    updated_at: timestamps.updated_at as string | undefined,
  };
}

function v2InvoiceDetail(id: number | string) {
  return getEnvelope<V2InvoiceDetailPayload>(`/v2/client/invoices/${id}`).then((response) =>
    dataEnvelope(response, normalizeV2InvoiceDetail(response.data)),
  );
}

function v2FinanceLedger(params?: QueryParams) {
  return getEnvelope<V2ClientLedgerPayload>('/v2/client/ledger', { params }).then((response) =>
    dataEnvelope(response, {
      list: response.data?.list || [],
      total: Number(response.data?.total || 0),
      page: Number(response.data?.page || 1),
      page_size: Number(response.data?.page_size || 15),
    }),
  );
}

function v2FinanceLedgerSummary(params?: QueryParams) {
  return getEnvelope<V2ClientLedgerPayload>('/v2/client/ledger', {
    params: {
      ...(params || {}),
      page: 1,
      page_size: 1,
    },
  }).then((response) => dataEnvelope(response, response.data?.summary || {}));
}

export default {
  financeLedger: (params?: QueryParams) => v2FinanceLedger(params),
  financeLedgerSummary: (params?: QueryParams) => v2FinanceLedgerSummary(params),
  coupons: (params?: QueryParams) => getEnvelope<PagedList<CouponRecord>>('/v2/client/coupons', { params }),
  couponsSummary: (params?: QueryParams) => getEnvelope<CouponSummary>('/v2/client/coupons/summary', { params }),
  publicCoupons: (params?: QueryParams) =>
    getEnvelope<PagedList<CouponRecord>>('/v2/client/coupons/public', { params }),
  publicCouponsSummary: (params?: QueryParams) =>
    getEnvelope<CouponSummary>('/v2/client/coupons/public/summary', { params }),
  claimCoupon: (couponId: number | string) => postEnvelope<CouponRecord>(`/v2/client/coupons/${couponId}/claim`),

  rechargeGateways: () => getEnvelope<RechargeGatewayOptionsPayload>('/v2/client/recharge/gateways'),
  recharge: (data: Record<string, unknown>) => postEnvelope<RechargeOrderPayload>('/v2/client/recharge', data),
  rechargeStatus: (paymentNo: string, params?: QueryParams) =>
    getEnvelope<RechargeStatusPayload>(`/v2/client/recharge/${paymentNo}/status`, { params }),

  invoices: (params?: ClientFinanceListParams) =>
    getEnvelope<PagedList<InvoiceRecord>>('/v2/client/invoices', { params }),
  createInvoice: (data: Record<string, unknown>, config?: Record<string, unknown>) =>
    postEnvelope<InvoiceCreatePayload>('/v2/client/invoices', data, config),
  invoiceDetail: (id: number | string) => v2InvoiceDetail(id),
  cancelInvoice: (id: number | string) =>
    postEnvelope<Record<string, unknown>>(`/v2/client/invoices/${id}/cancellations`),
  payInvoiceByBalance: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<InvoiceBalancePaymentResult>(`/v2/client/invoices/${id}/pay/balance`, data),
  payInvoiceByBalanceAndAlipay: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<InvoiceAlipayPaymentPayload>(`/v2/client/invoices/${id}/pay/mix`, data),
  payInvoiceByAlipay: (id: number | string, data: Record<string, unknown>) =>
    postEnvelope<InvoiceAlipayPaymentPayload>(`/v2/client/invoices/${id}/pay/alipay`, data),
  queryInvoiceAlipayStatus: (id: number | string, params?: QueryParams) =>
    getEnvelope<InvoiceAlipayStatusPayload>(`/v2/client/invoices/${id}/pay/alipay/status`, { params }),

  payments: (params?: ClientFinanceListParams) =>
    getEnvelope<PagedList<PaymentRecord>>('/v2/client/payments', { params }),
  paymentDetail: (id: number | string) => getEnvelope<PaymentRecord>(`/v2/client/payments/${id}`),

  orders: (params?: ClientFinanceListParams) => getEnvelope<PagedList<OrderRecord>>('/v2/client/orders', { params }),
  orderDetail: (id: number | string) => getEnvelope<OrderRecord>(`/v2/client/orders/${id}`),
  cancelOrder: (id: number | string) => postEnvelope<Record<string, unknown>>(`/v2/client/orders/${id}/cancellations`),
};
