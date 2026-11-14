import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, onActivated, onMounted, reactive, ref } from 'vue';

import financeApi from '@/api/domains/finance';
import type { ApiEnvelope, CouponRecord, PagedList } from '@/types/client';
import { getErrorMessage } from '@/utils/error';

type CouponTab = 'owned' | 'plaza';
type CouponTabChangeValue = CouponTab | { value?: CouponTab | string } | null | undefined;

function createTabState() {
  return reactive({
    loading: false,
    list: [] as CouponRecord[],
    total: 0,
    page: 1,
    pageSize: 10,
    keyword: '',
    status: '',
    error: '',
  });
}

export function formatCouponAmount(value: unknown) {
  const amount = Number(value || 0);
  if (!Number.isFinite(amount) || amount <= 0) return '0';
  return amount % 1 === 0 ? String(amount) : amount.toFixed(2);
}

export function resolveStatusTheme(statusOrItem: unknown, statusLabel?: unknown) {
  const item = typeof statusOrItem === 'object' && statusOrItem !== null ? (statusOrItem as CouponRecord) : null;
  const status = item?.status ?? statusOrItem;
  const label = item?.status_label ?? statusLabel;

  if (status === 'revoked' || item?.revoked_at) return 'danger';
  if (item?.used_at || label === '已使用') return 'default';
  if (status === 'available') return 'success';
  if (status === 'used_up') return 'warning';
  return 'default';
}

export function resolveDiscountTypeLabel(type: unknown) {
  if (type === 'fixed') return '满减券';
  if (type === 'percentage') return '折扣券';
  if (type === 'override') return '覆盖价券';
  return '优惠券';
}

export function resolveDiscountValue(item: CouponRecord) {
  if (item.discount_type === 'fixed') return `¥${formatCouponAmount(item.discount_value)}`;
  if (item.discount_type === 'override') return `一口价 ¥${formatCouponAmount(item.discount_value)}`;
  if (item.discount_type === 'percentage') {
    const discount = Number(item.discount_value || 0) / 10;
    if (!Number.isFinite(discount) || discount <= 0) return item.discount_label || '--';
    return `${discount % 1 === 0 ? discount.toFixed(0) : discount.toFixed(1)} 折`;
  }
  return item.discount_label || '--';
}

export function resolveThresholdText(item: CouponRecord) {
  const amount = Number(item.min_amount || 0);
  return amount > 0 ? `满 ¥${formatCouponAmount(amount)} 可用` : '无门槛';
}

export function resolveDiscountAmountText(item: CouponRecord) {
  if (item.discount_type === 'fixed') return `减 ¥${formatCouponAmount(item.discount_value)}`;
  if (item.discount_type === 'override') return `一口价 ¥${formatCouponAmount(item.discount_value)}`;
  if (item.discount_type === 'percentage') {
    return item.max_discount_amount
      ? `最高减 ¥${formatCouponAmount(item.max_discount_amount)}`
      : item.discount_label || '--';
  }
  return item.discount_amount ? `减 ¥${formatCouponAmount(item.discount_amount)}` : item.discount_label || '--';
}

function resolveListPayload(response: ApiEnvelope<PagedList<CouponRecord>>) {
  const payload = response.data || { list: [], total: 0 };
  return {
    list: Array.isArray(payload.list) ? payload.list : [],
    total: Number(payload.total || 0),
  };
}

export function useCoupons() {
  const activeTab = ref<CouponTab>('owned');
  const claimingId = ref(0);
  const detailVisible = ref(false);
  const selectedCoupon = ref<CouponRecord | null>(null);
  const ownedState = createTabState();
  const plazaState = createTabState();

  // P-03：默认筛选「可用」优惠券，但下拉框必须把这一默认值显示出来。
  // 原实现筛选生效而 placeholder 仍写「全部状态」，首屏展示与文案互相矛盾。
  // 这里保留默认值，把「全部状态」改成可显式选择的空值选项（见 clearable 的 placeholder 文案）。
  ownedState.status = 'available';

  const currentState = computed(() => (activeTab.value === 'plaza' ? plazaState : ownedState));
  const currentStatusOptions = computed(() =>
    activeTab.value === 'plaza'
      ? [
          { label: '可领取', value: 'available' },
          { label: '已领完', value: 'used_up' },
          { label: '已过期', value: 'expired' },
        ]
      : [
          { label: '可用', value: 'available' },
          { label: '已用完', value: 'used_up' },
          { label: '已过期', value: 'expired' },
        ],
  );

  function getState(tab: CouponTab = activeTab.value) {
    return tab === 'plaza' ? plazaState : ownedState;
  }

  // PR-45：两个 tab 各持一个请求序号。快速切 tab、改分页与领券后并发刷新时，
  // 晚返回的旧响应不得覆盖当前列表（领券成功会同时 loadList('owned') 与 loadList('plaza')）。
  let ownedRequestSeq = 0;
  let plazaRequestSeq = 0;

  async function loadList(tab: CouponTab = activeTab.value) {
    const state = getState(tab);
    const requestMethod = tab === 'plaza' ? financeApi.publicCoupons : financeApi.coupons;
    const requestSeq = tab === 'plaza' ? ++plazaRequestSeq : ++ownedRequestSeq;
    const isLatest = () => requestSeq === (tab === 'plaza' ? plazaRequestSeq : ownedRequestSeq);

    state.loading = true;
    state.error = '';
    try {
      const response = await requestMethod({
        page: state.page,
        page_size: state.pageSize,
        keyword: state.keyword || undefined,
        status: state.status || undefined,
      });
      if (!isLatest()) return;
      const payload = resolveListPayload(response);
      state.list = payload.list;
      state.total = payload.total;
    } catch (error: unknown) {
      if (!isLatest()) return;
      state.error = getErrorMessage(error, tab === 'plaza' ? '优惠券广场加载失败' : '优惠券列表加载失败');
      state.list = [];
      state.total = 0;
      MessagePlugin.error(state.error);
    } finally {
      if (isLatest()) state.loading = false;
    }
  }

  function handleSearch(tab: CouponTab = activeTab.value) {
    getState(tab).page = 1;
    void loadList(tab);
  }

  function handlePageChange(tab: CouponTab = activeTab.value) {
    void loadList(tab);
  }

  // C-26：t-pagination 变更每页条数时同时 emit page-size-change 与 change，只重置页码避免双请求
  function handlePageSizeChange(tab: CouponTab = activeTab.value) {
    getState(tab).page = 1;
  }

  async function switchTab(tabValue: CouponTabChangeValue) {
    const candidate =
      typeof tabValue === 'object' && tabValue !== null && 'value' in tabValue ? tabValue.value : tabValue;
    const tab = String(candidate || activeTab.value || 'owned') === 'plaza' ? 'plaza' : 'owned';
    activeTab.value = tab;
    const state = getState(tab);
    if (state.loading) return;
    // P-05：切回已加载过的 tab 也做一次静默刷新。券的可领取/剩余次数会被别的端改写，
    // 只靠「无数据才加载」会让用户长时间看到过期的可用状态。
    // 不改 loading（静默重拉）：列表已有内容时不闪骨架，失败也不打断当前视图。
    if (!state.list.length) {
      await loadList(tab);
      return;
    }
    void loadListSilently(tab);
  }

  /** 静默重拉：不动 loading，失败时保留旧列表（避免切 tab 顺手把内容清空）。 */
  async function loadListSilently(tab: CouponTab) {
    const state = getState(tab);
    const requestMethod = tab === 'plaza' ? financeApi.publicCoupons : financeApi.coupons;
    const requestSeq = tab === 'plaza' ? ++plazaRequestSeq : ++ownedRequestSeq;
    const isLatest = () => requestSeq === (tab === 'plaza' ? plazaRequestSeq : ownedRequestSeq);
    try {
      const response = await requestMethod({
        page: state.page,
        page_size: state.pageSize,
        status: state.status || undefined,
        keyword: state.keyword || undefined,
      });
      if (!isLatest()) return;
      const payload = response.data || { list: [], total: 0 };
      state.list = Array.isArray(payload.list) ? payload.list : [];
      state.total = Number(payload.total || 0);
    } catch {
      // 静默刷新失败：保留现有列表，下次进入或切 tab 再试
    }
  }

  function openCouponDetail(item: CouponRecord) {
    selectedCoupon.value = item;
    detailVisible.value = true;
  }

  async function claimCoupon(couponId: unknown) {
    const id = Number(couponId || 0);
    if (id <= 0 || claimingId.value) return;
    claimingId.value = id;
    try {
      await financeApi.claimCoupon(id);
      MessagePlugin.success('领取成功');
      await Promise.all([loadList('owned'), loadList('plaza')]);
    } catch (error: unknown) {
      MessagePlugin.error(getErrorMessage(error, '优惠券领取失败'));
    } finally {
      claimingId.value = 0;
    }
  }

  onMounted(() => {
    void loadList('owned');
  });

  // keep-alive 现在真的会缓存页面（Content.vue 按 route.name 做 key），onMounted 一生只跑一次，
  // 从别的页签切回来会看到上次留下的旧数据。这里补一次重新拉取，只在非首次激活时触发，
  // 避免刚挂载完紧跟着又来一次同样的请求。
  let activatedOnce = false;
  onActivated(() => {
    if (!activatedOnce) {
      activatedOnce = true;
      return;
    }
    // 回来时重拉当前页签，不是固定拉「已领取」：用户在广场页切走再回来，应停在广场。
    for (const tab of ['owned', 'plaza'] as const) {
      if (activeTab.value === tab) void loadList(tab);
    }
  });

  return {
    activeTab,
    claimingId,
    detailVisible,
    selectedCoupon,
    ownedState,
    plazaState,
    currentState,
    currentStatusOptions,
    loadList,
    handleSearch,
    handlePageChange,
    handlePageSizeChange,
    switchTab,
    openCouponDetail,
    claimCoupon,
  };
}
