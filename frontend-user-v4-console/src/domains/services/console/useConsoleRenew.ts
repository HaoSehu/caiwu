import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, reactive, ref } from 'vue';
import { useRouter } from 'vue-router';

import servicesApi from '@/api/domains/services';
import type { CouponOption, RenewCouponBindingInfo, RenewCycleOption, ServiceRenewPreview } from '@/types/client';
import { getErrorMessage } from '@/utils/error';
import { formatMoney } from '@/utils/format';

export interface UseConsoleRenewOptions {
  serviceId: { value: number };
}

export function useConsoleRenew(options: UseConsoleRenewOptions) {
  const { serviceId } = options;
  const router = useRouter();

  const renewVisible = ref(false);
  const renewLoading = ref(false);
  const renewSubmitting = ref(false);
  const renewData = ref<ServiceRenewPreview | null>(null);
  const renewForm = reactive({ billing_cycle: '', user_coupon_id: 0 });

  const renewAmount = computed(() => {
    const cycles: RenewCycleOption[] = Array.isArray(renewData.value?.cycles) ? renewData.value.cycles : [];
    const current = cycles.find((item) => item.billing_cycle === renewForm.billing_cycle);
    return formatMoney(current?.amount || 0);
  });

  const renewCoupons = computed<CouponOption[]>(() =>
    Array.isArray(renewData.value?.available_coupons) ? renewData.value.available_coupons : [],
  );

  // 服务绑定持续优惠（新购 recurring 券快照）：续费自动按优惠价，不提供手选券
  const renewCouponBinding = computed<RenewCouponBindingInfo | null>(() => {
    const binding = renewData.value?.renew_coupon_binding;
    return binding && typeof binding === 'object' ? binding : null;
  });

  /**
   * 加载续费预览。
   * applyDefaults 仅用于首次打开弹窗：用服务端默认周期/默认券回填表单。
   * 用户手动切换周期或优惠券时传 false，只刷新金额，否则服务端默认值会把用户的选择弹回。
   */
  async function loadRenewPreview(options: { applyDefaults?: boolean } = {}) {
    const { applyDefaults = true } = options;

    renewLoading.value = true;
    try {
      const res = await servicesApi.serviceRenewPreview(serviceId.value, {
        billing_cycle: renewForm.billing_cycle || undefined,
        user_coupon_id: renewForm.user_coupon_id || undefined,
      });
      renewData.value = res.data || null;
      if (applyDefaults) {
        renewForm.billing_cycle = String(
          res.data?.default_cycle || res.data?.billing_cycle || res.data?.cycles?.[0]?.billing_cycle || '',
        );
        renewForm.user_coupon_id = Number(res.data?.selected_user_coupon_id || 0);
      }
    } catch (error: unknown) {
      MessagePlugin.error(getErrorMessage(error, '加载续费信息失败'));
    } finally {
      renewLoading.value = false;
    }
  }

  async function openRenewDialog() {
    renewVisible.value = true;
    renewData.value = null;
    renewForm.billing_cycle = '';
    renewForm.user_coupon_id = 0;
    await loadRenewPreview();
  }

  async function handleRenewCycleChange(value: unknown) {
    renewForm.billing_cycle = String(value || '');
    await loadRenewPreview({ applyDefaults: false });
  }

  async function handleRenewCouponChange(value: unknown) {
    renewForm.user_coupon_id = Number(value || 0);
    await loadRenewPreview({ applyDefaults: false });
  }

  async function submitRenew() {
    if (!renewForm.billing_cycle) return;
    renewSubmitting.value = true;
    try {
      const res = await servicesApi.createRenewOrder(serviceId.value, {
        billing_cycle: renewForm.billing_cycle,
        user_coupon_id: renewForm.user_coupon_id || undefined,
      });
      const invoiceId = Number(res.data?.id || 0);
      const invoiceStatus = Number(res.data?.status ?? 0);
      renewVisible.value = false;
      if (invoiceId > 0 && invoiceStatus === 0) {
        MessagePlugin.success('续费账单已创建，正在跳转支付');
        router.push(`/client/invoices/${invoiceId}/pay`);
        return;
      }
      // 后端对"已支付处理中"的续费已直接拒绝；这里兜底处理非待支付账单，避免跳进支付页空转。
      MessagePlugin.info(
        invoiceStatus === 1
          ? '该周期已有一笔处理中的续费（已支付），请勿重复支付，可稍后刷新查看'
          : '续费账单已创建，可在账单列表中查看',
      );
      router.push('/client/invoices');
    } catch (error: unknown) {
      MessagePlugin.error(getErrorMessage(error, '创建续费账单失败'));
    } finally {
      renewSubmitting.value = false;
    }
  }

  return {
    renewVisible,
    renewLoading,
    renewSubmitting,
    renewData,
    renewForm,
    renewAmount,
    renewCoupons,
    renewCouponBinding,
    openRenewDialog,
    handleRenewCycleChange,
    handleRenewCouponChange,
    submitRenew,
  };
}
