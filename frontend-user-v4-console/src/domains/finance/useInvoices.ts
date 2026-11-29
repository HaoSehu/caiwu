import { computed, onScopeDispose, ref, shallowRef, watch } from 'vue';
import { useRoute } from 'vue-router';

import { getInvoice, listInvoices, payInvoiceFromBalance } from '@/api/domains/invoices';
import { getClientToken } from '@/app/runtime/session';
import { useUserStore } from '@/store/modules/user';
import { getErrorMessage } from '@/utils/error';

import { formatBalanceText } from './balance';
import type { Invoice } from './invoice';
import { amountDueCents } from './invoice';

export function useInvoiceList() {
  const user = useUserStore();
  const page = ref(1);
  const pageSize = 20;
  const total = ref(0);
  const items = shallowRef<Invoice[]>([]);
  const loading = ref(false);
  const errorText = ref('');
  let sequence = 0;

  async function loadList() {
    const current = ++sequence;
    loading.value = true;
    errorText.value = '';
    items.value = [];
    try {
      const result = await listInvoices(page.value, pageSize);
      if (current !== sequence) return;
      items.value = result.items;
      total.value = result.total;
    } catch (error) {
      if (current === sequence) errorText.value = getErrorMessage(error, '账单列表加载失败');
    } finally {
      if (current === sequence) loading.value = false;
    }
  }
  function setPage(next: number) {
    if (Number.isSafeInteger(next) && next > 0) page.value = next;
  }
  watch([page, () => user.token], loadList, { immediate: true });
  onScopeDispose(() => {
    sequence++;
  });
  return { items, page, pageSize, total, loading, errorText, loadList, setPage };
}

// Store before the POST: reloading after a lost response must reuse the original key.
function paymentKey(slot: string) {
  const stored = sessionStorage.getItem(slot);
  if (stored) return stored;
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  const key = Array.from(bytes, (v) => v.toString(16).padStart(2, '0')).join('');
  sessionStorage.setItem(slot, key);
  return key;
}

export function useInvoiceDetail() {
  const route = useRoute();
  const user = useUserStore();
  const id = computed(() => (typeof route.params.id === 'string' ? route.params.id : ''));
  const isPaymentPage = computed(() => route.name === 'ClientInvoicePay');
  const detail = shallowRef<Invoice | null>(null);
  const loading = ref(false);
  const paying = ref(false);
  const errorText = ref('');
  const paymentMessage = ref('');
  const confirmationVisible = ref(false);
  const due = computed(() => (detail.value ? amountDueCents(detail.value) : 0));
  const balanceText = computed(() => user.balanceText);
  const canPay = computed(
    () =>
      isPaymentPage.value &&
      !loading.value &&
      !paying.value &&
      user.profileHydrated &&
      !!user.info.id &&
      detail.value?.id === id.value &&
      due.value > 0 &&
      user.availableCents !== null &&
      user.availableCents >= due.value,
  );
  const paymentHint = computed(() => {
    if (paymentMessage.value) return paymentMessage.value;
    if (detail.value?.status !== 'unpaid') return '';
    if (!user.profileHydrated || user.availableCents === null) return '账户资料或余额暂不可用，请刷新后重试';
    if (user.availableCents < due.value) return '可用余额不足';
    return '';
  });
  const confirmAmountText = computed(() => formatBalanceText(due.value));
  const slot = computed(() => `invoice_balance_${user.info.id}_${id.value}_${detail.value?.paidCents}_${due.value}`);
  let confirmedSlot = '';
  let revision = 0;

  async function readDetail(current: number) {
    loading.value = true;
    detail.value = null;
    errorText.value = '';
    try {
      const [invoice] = await Promise.all([
        getInvoice(id.value),
        isPaymentPage.value && (user.profileHydrated ? user.refreshBalance() : user.ensureUserInfo()),
      ]);
      if (current === revision) detail.value = invoice;
    } catch (error) {
      if (current === revision) errorText.value = getErrorMessage(error, '账单详情加载失败');
    } finally {
      if (current === revision) loading.value = false;
    }
  }
  function loadDetail() {
    if (paying.value) return;
    confirmationVisible.value = false;
    paymentMessage.value = '';
    return readDetail(++revision);
  }
  function openConfirmation() {
    if (!canPay.value) return;
    confirmedSlot = slot.value;
    confirmationVisible.value = true;
  }
  async function confirmPayment() {
    if (!confirmationVisible.value || !canPay.value || confirmedSlot !== slot.value || user.token !== getClientToken())
      return;
    confirmationVisible.value = false;
    const current = ++revision;
    const storageSlot = slot.value;
    paying.value = true;
    paymentMessage.value = '';
    try {
      const invoice = await payInvoiceFromBalance(id.value, paymentKey(storageSlot));
      if (current !== revision) return;
      detail.value = invoice;
      sessionStorage.removeItem(storageSlot);
      await user.refreshBalance();
    } catch (error) {
      if (current !== revision) return;
      // The write may already have committed. Re-read both facts; never auto-submit a payment.
      await readDetail(current);
      if (current === revision && detail.value?.status === 'unpaid') {
        paymentMessage.value = getErrorMessage(error, '未能确认付款，请核对账单后重试');
      }
    } finally {
      if (current === revision) paying.value = false;
    }
  }
  watch(
    [id, isPaymentPage, () => user.token],
    () => {
      paying.value = false;
      void loadDetail();
    },
    { immediate: true, flush: 'sync' },
  );
  onScopeDispose(() => {
    revision++;
  });
  return {
    detail,
    loading,
    errorText,
    isPaymentPage,
    canPay,
    paying,
    balanceText,
    paymentHint,
    confirmationVisible,
    confirmAmountText,
    loadDetail,
    openConfirmation,
    confirmPayment,
  };
}
