/**
 * 拆分自 src/pages/client/invoice-detail/index.vue
 * 拆分日期：2026-10-11（纯机械搬移，零行为变化）
 */
import { CreditcardIcon, LogoAlipayFilledIcon, LogoWechatpayFilledIcon, WalletIcon } from 'tdesign-icons-vue-next';
import type { Ref } from 'vue';
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue';

import { formatBillingCycle, pricingSnapshotItems } from '@/domains/finance/useRecords';
import type { InvoicePaymentMethod, InvoiceRecord } from '@/types/client';

export const renewFlowItems = [
  {
    index: '1',
    label: '完成支付',
    description: '余额或支付宝支付成功后，账单状态会自动更新。',
  },
  {
    index: '2',
    label: '执行续费',
    description: '系统按当前续费周期处理服务有效期。',
  },
  {
    index: '3',
    label: '同步服务',
    description: '处理完成后可在服务控制台查看新的到期时间。',
  },
];

export function paymentOptionKey(method: InvoicePaymentMethod) {
  return String(method.option_key || method.key || '').trim();
}

export function paymentMethodIcon(method: InvoicePaymentMethod) {
  const key = String(method.key || '').trim();
  const paymentType = String(method.payment_type || '').trim();
  if (key === 'balance') return WalletIcon;
  if (key === 'alipay' || paymentType === 'alipay') return LogoAlipayFilledIcon;
  if (key === 'wechat' || paymentType === 'wxpay') return LogoWechatpayFilledIcon;
  return CreditcardIcon;
}

export function serviceRecord(row: InvoiceRecord | null | undefined) {
  return row?.service || null;
}

export function isNewPurchaseInvoice(row: InvoiceRecord | null | undefined) {
  const type = String(row?.type || '').toLowerCase();
  return ['new', 'normal'].includes(type);
}

export function isRenewInvoice(row: InvoiceRecord | null | undefined) {
  const type = String(row?.type || '').toLowerCase();
  return type === 'renew';
}

export function productPath(row: InvoiceRecord | null | undefined) {
  return (
    row?.product_full_path ||
    row?.combined_display_name ||
    row?.product_display_name ||
    row?.product_spec_display ||
    '--'
  );
}

/**
 * 短信资源包账单的业务参数（条数 / 有效期）。
 *
 * 数据只存在 `config_pricing_snapshot.meta` 里：META 是调度用的内部字段，
 * 不参与「配置定价」列表展示，但账单信息区需要这两个用户语义字段，
 * 所以单独读一次，而不是把 meta 重新摊到明细里。
 * 非短信账单返回 null，模板据此事不渲染这两格。
 */
export function smsPackageInfo(row: InvoiceRecord | null | undefined) {
  const snapshot = row?.config_pricing_snapshot;
  if (!snapshot || typeof snapshot !== 'object') return null;
  const meta = (snapshot as Record<string, unknown>).meta;
  if (!meta || typeof meta !== 'object') return null;

  const record = meta as Record<string, unknown>;
  if (String(record.kind || '') !== 'sms_package') return null;

  const count = Number(record.message_count || 0);
  const validDays = Number(record.valid_days || 0);
  const quantity = Number(record.quantity || row?.quantity || 1) || 1;
  if (!Number.isFinite(count) || !Number.isFinite(validDays) || (!count && !validDays)) return null;

  return {
    count,
    validDays,
    quantity,
    countText: quantity > 1 ? `${count.toLocaleString()} 条 × ${quantity} 份` : `${count.toLocaleString()} 条`,
    validDaysText: validDays > 0 ? `${validDays} 天` : '--',
  };
}

export function orderBillingCycle(row: InvoiceRecord | null | undefined) {
  // 短信资源包是「一次性购买 + 有效期」，账单里存的 billing_cycle=one_time
  // 在通用映射里会变成「按量」，对资源包是错的（它不按发送条数实时扣费）。
  if (smsPackageInfo(row)) return '一次性';
  return formatBillingCycle(row?.billing_cycle);
}

export function renewServiceId(row: InvoiceRecord | null | undefined) {
  return Number(serviceRecord(row)?.id || row?.service_id || 0);
}

export function renewServiceName(row: InvoiceRecord | null | undefined) {
  const service = serviceRecord(row);
  const serviceId = renewServiceId(row);
  const productName = productPath(row);
  return service?.name || (productName !== '--' ? productName : '') || (serviceId > 0 ? `服务 #${serviceId}` : '--');
}

export function currentExpiresAt(row: InvoiceRecord | null | undefined) {
  const service = serviceRecord(row);
  return service?.expires_at || '--';
}

export function renewedExpiresAt(row: InvoiceRecord | null | undefined) {
  const current = currentExpiresAt(row);
  const currentTime = current === '--' ? 0 : parseSessionExpiresTime(String(current));
  const baseTime = currentTime > Date.now() ? currentTime : Date.now();
  const date = new Date(baseTime);
  const cycle = String(row?.billing_cycle || '')
    .trim()
    .toLowerCase();

  if (cycle === 'monthly') date.setMonth(date.getMonth() + 1);
  else if (cycle === 'quarterly') date.setMonth(date.getMonth() + 3);
  else if (cycle === 'semiannually') date.setMonth(date.getMonth() + 6);
  else if (cycle === 'annually' || cycle === 'yearly') date.setFullYear(date.getFullYear() + 1);
  else if (cycle === 'biennially') date.setFullYear(date.getFullYear() + 2);
  else if (cycle === 'triennially') date.setFullYear(date.getFullYear() + 3);
  else return currentTime ? formatSessionExpiresAt(baseTime, '--') : '--';

  return formatSessionExpiresAt(date.getTime(), '--');
}

export function renewInfoItems(row: InvoiceRecord | null | undefined) {
  const serviceId = renewServiceId(row);
  return [
    { label: '服务 ID', value: serviceId > 0 ? `#${serviceId}` : '--' },
    { label: '当前到期', value: currentExpiresAt(row) },
    { label: '续费周期', value: orderBillingCycle(row) },
    { label: '续费后到期', value: renewedExpiresAt(row) },
    // 优惠金额展示规范 §1.5：账单侧不出现任何金额拆分。续费金额与本次应付在摘要卡已有
    // 唯一金额位，续费信息只描述续费对象与账期，不重复金额。
  ];
}

export function pricingItems(row: InvoiceRecord | null | undefined) {
  const items = pricingSnapshotItems(row?.config_pricing_snapshot);
  const sms = smsPackageInfo(row);
  if (!sms) return items;

  // 短信资源包的条数与有效期是「这件商品买到了什么」的信息，
  // 跟在明细项后面而不是塞进上方的账单信息田字格。
  return [...items, { label: '条数', value: sms.countText }, { label: '有效期', value: sms.validDaysText }];
}

export function parseSessionExpiresTime(value: string) {
  if (!value) return 0;
  const direct = Date.parse(value);
  if (Number.isFinite(direct)) return direct;
  const normalized = value.replace(/-/g, '/').replace('T', ' ');
  const fallback = Date.parse(normalized);
  return Number.isFinite(fallback) ? fallback : 0;
}

export function formatSessionExpiresAt(timestamp: number, fallback: string) {
  if (!timestamp) return fallback || '--';
  const date = new Date(timestamp);
  const pad = (num: number) => String(num).padStart(2, '0');
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(
    date.getMinutes(),
  )}:${pad(date.getSeconds())}`;
}

export function formatCountdown(value: number) {
  const totalSeconds = Math.max(0, Math.floor(value / 1000));
  const days = Math.floor(totalSeconds / 86400);
  const hours = Math.floor((totalSeconds % 86400) / 3600);
  const minutes = Math.floor((totalSeconds % 3600) / 60);
  const seconds = totalSeconds % 60;
  const timeText = [hours, minutes, seconds].map((item) => String(item).padStart(2, '0')).join(':');
  return days > 0 ? `${days}天 ${timeText}` : timeText;
}

export function useInvoiceDetailHelpers(detail: Ref<InvoiceRecord | null | undefined>) {
  const now = ref(Date.now());
  let sessionCountdownTimer: number | null = null;

  const sessionExpiresAt = computed(() => String(detail.value?.payment_security?.expires_at || '').trim());
  const sessionExpiresTime = computed(() => parseSessionExpiresTime(sessionExpiresAt.value));

  // 记忆化模板函数：避免每秒倒计时 tick（now 变更）触发整模板重算这些纯函数
  const isRenewInvoiceView = computed(() => isRenewInvoice(detail.value));
  const renewInfoItemsView = computed(() => renewInfoItems(detail.value));
  const pricingItemsView = computed(() => pricingItems(detail.value));
  const productPathView = computed(() => productPath(detail.value));
  const formattedSessionExpiresAt = computed(() =>
    formatSessionExpiresAt(sessionExpiresTime.value, sessionExpiresAt.value),
  );
  const sessionRemainingMs = computed(() => (sessionExpiresTime.value ? sessionExpiresTime.value - now.value : 0));
  const sessionExpired = computed(() => Boolean(sessionExpiresTime.value) && sessionRemainingMs.value <= 0);
  const sessionCountdownText = computed(() => {
    if (!sessionExpiresTime.value) return '剩余 --';
    if (sessionRemainingMs.value <= 0) return '已过期';
    return `剩余 ${formatCountdown(sessionRemainingMs.value)}`;
  });

  function startSessionCountdown() {
    if (sessionCountdownTimer !== null) return;
    sessionCountdownTimer = window.setInterval(() => {
      now.value = Date.now();
    }, 1000);
  }

  function stopSessionCountdown() {
    if (sessionCountdownTimer === null) return;
    window.clearInterval(sessionCountdownTimer);
    sessionCountdownTimer = null;
  }

  watch(
    sessionExpiresAt,
    (value) => {
      now.value = Date.now();
      if (value) {
        startSessionCountdown();
      } else {
        stopSessionCountdown();
      }
    },
    { immediate: true },
  );

  onMounted(() => {
    if (sessionExpiresAt.value) startSessionCountdown();
  });

  onBeforeUnmount(() => {
    stopSessionCountdown();
  });

  return {
    sessionExpiresAt,
    formattedSessionExpiresAt,
    sessionExpired,
    sessionCountdownText,
    isRenewInvoiceView,
    renewInfoItemsView,
    pricingItemsView,
    productPathView,
  };
}
