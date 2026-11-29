import type { QueryParams } from '@/api/http';
import { getEnvelope, postEnvelope, SILENT_ERROR_CONFIG } from '@/api/http';
import { readAvailableCents } from '@/domains/finance/balance';
import type {
  ClientFinanceListParams,
  CouponRecord,
  CouponSummary,
  InvoiceCreatePayload,
  OrderRecord,
  PagedList,
  PaymentRecord,
  RechargeGatewayOptionsPayload,
  RechargeOrderPayload,
  RechargeStatusPayload,
} from '@/types/client';
import request from '@/utils/request';

export async function getAvailableCents() {
  const response = await request.get<unknown>('/client/finance/balance', SILENT_ERROR_CONFIG);
  return readAvailableCents(response.data);
}

export default {
  coupons: (params?: QueryParams) => getEnvelope<PagedList<CouponRecord>>('/client/coupons', { params }),
  // Go 契约无客户端优惠券汇总端点：计数降级为 0，页面可用列表 total 校正。
  couponsSummary: (_params?: QueryParams) =>
    Promise.resolve({
      code: 0,
      message: 'ok',
      data: { total: 0, available: 0, used_up: 0, expired: 0 } as CouponSummary,
    }),
  publicCoupons: (params?: QueryParams) => getEnvelope<PagedList<CouponRecord>>('/client/coupons/public', { params }),
  publicCouponsSummary: (_params?: QueryParams) =>
    Promise.resolve({
      code: 0,
      message: 'ok',
      data: { total: 0, available: 0, used_up: 0, expired: 0 } as CouponSummary,
    }),
  claimCoupon: (couponId: number | string) => postEnvelope<CouponRecord>(`/client/coupons/${couponId}/claim`),

  rechargeGateways: () => getEnvelope<RechargeGatewayOptionsPayload>('/client/recharges/channels'),
  recharge: (data: Record<string, unknown>) => postEnvelope<RechargeOrderPayload>('/client/recharges', data),
  rechargeStatus: (paymentNo: string, params?: QueryParams) =>
    getEnvelope<RechargeStatusPayload>(`/client/recharges/${paymentNo}`, { params }),

  createInvoice: (data: Record<string, unknown>, config?: Record<string, unknown>) =>
    postEnvelope<InvoiceCreatePayload>('/client/billing/invoices', data, config),
  payments: (params?: ClientFinanceListParams) => getEnvelope<PagedList<PaymentRecord>>('/client/payments', { params }),
  paymentDetail: (id: number | string) => getEnvelope<PaymentRecord>(`/client/payments/${id}`),

  orders: (params?: ClientFinanceListParams) =>
    getEnvelope<PagedList<OrderRecord>>('/client/billing/orders', { params }),
  orderDetail: (id: number | string) => getEnvelope<OrderRecord>(`/client/billing/orders/${id}`),
  cancelOrder: (id: number | string) => postEnvelope<Record<string, unknown>>(`/client/billing/orders/${id}/cancel`),
};
