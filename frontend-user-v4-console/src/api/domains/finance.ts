import type { QueryParams } from '@/api/http';
import { getEnvelope, postEnvelope, SILENT_ERROR_CONFIG } from '@/api/http';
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
import { readAvailableCents } from '@/domains/finance/balance';
import request from '@/utils/request';

export async function getAvailableCents() {
  const response = await request.get<unknown>('/client/finance/balance', SILENT_ERROR_CONFIG);
  return readAvailableCents(response.data);
}

export default {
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

  createInvoice: (data: Record<string, unknown>, config?: Record<string, unknown>) =>
    postEnvelope<InvoiceCreatePayload>('/v2/client/invoices', data, config),
  payments: (params?: ClientFinanceListParams) =>
    getEnvelope<PagedList<PaymentRecord>>('/v2/client/payments', { params }),
  paymentDetail: (id: number | string) => getEnvelope<PaymentRecord>(`/v2/client/payments/${id}`),

  orders: (params?: ClientFinanceListParams) => getEnvelope<PagedList<OrderRecord>>('/v2/client/orders', { params }),
  orderDetail: (id: number | string) => getEnvelope<OrderRecord>(`/v2/client/orders/${id}`),
  cancelOrder: (id: number | string) => postEnvelope<Record<string, unknown>>(`/v2/client/orders/${id}/cancellations`),
};
