<template>
  <!-- 页面边距与面包屑由 PageContainer 统一提供（docs/DESIGN.md §3.3 乙方案）。
       详情页头（返回 + 单号 + 状态 + 指标）与主体由 InvoiceDetailDrawer 的 embedded 模式
       转交 record-detail-page 渲染，再套 DetailPageLayout 会叠出第二条返回栏与概览卡。 -->
  <page-container class="invoice-detail-page">
    <invoice-detail-drawer
      embedded
      :visible="true"
      :loading="loading"
      :error="loadError"
      :error-text="loadErrorText"
      :invoice="invoice"
      :payments="payments"
      :items="items"
      :logs="logs"
      :status-label="statusLabel"
      :status-theme="statusTheme"
      :cancelable="cancelable"
      :cancel-loading="cancelLoading"
      @refresh="load"
      @cancel="handleCancel"
      @mark-refund="openRefundDialog"
      @view-order="(id) => id && router.push(`/admin/finance/orders/${id}`)"
      @view-user="(id) => id && router.push(`/admin/users/${id}`)"
    />

    <refund-dialog
      v-model:visible="refundVisible"
      :target-label="fieldValue(invoice.invoice_no || invoice.id)"
      :paid-amount="Number(invoice.paid_amount || 0)"
      :refunded-amount="Number(invoice.refund_amount || 0)"
      :refundable-amount="Number(invoice.refundable_amount_for_balance || 0)"
      :can-refund="canRefund"
      :submit="submitRefund"
    />
  </page-container>
</template>
<script setup lang="ts">
import { Message, Modal } from '@arco-design/web-vue';
import { INVOICE_STATUS, INVOICE_STATUS_MAP, toLabelMap, toTagTypeMap } from '@caiwu/shared/statusConfig';
import { computed, onMounted, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import type { InvoiceDetailResponse, InvoiceRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import InvoiceDetailDrawer from '@/components/finance-record-detail/InvoiceDetailDrawer.vue';
import RefundDialog from '@/components/finance-record-detail/RefundDialog.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import { AdminPermissions, hasPermissionInList } from '@/constants/permissions';
import { useRefundMark } from '@/hooks/useRefundMark';
import { useUserStore } from '@/store';
import { fieldValue } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

/**
 * 财务账单详情页（/admin/finance/invoices/:id）。
 *
 * 与订单详情页对称的「整页详情」入口：用户详情页账单 tab、财务账单列表页的
 * 「详情」都跳转到此页；渲染复用 InvoiceDetailDrawer 的 embedded 模式，
 * 保证列表抽屉与详情页的字段、退款标记操作完全一致。
 */
defineOptions({
  name: 'AdminFinanceInvoiceDetail',
});

const route = useRoute();
const router = useRouter();
const userStore = useUserStore();

const hasInvoiceManagePermission = computed(() => {
  const permissions = (userStore.userInfo as { permissions?: string[] } | undefined)?.permissions || [];
  return hasPermissionInList(permissions, AdminPermissions.INVOICE_MANAGE);
});

const loading = ref(false);
const loadError = ref(false);
const loadErrorText = ref('');
const cancelLoading = ref(false);
const detail = ref<InvoiceDetailResponse>({} as InvoiceDetailResponse);

const invoice = computed<InvoiceRecord>(() => detail.value.invoice || ({} as InvoiceRecord));
const payments = computed(() => detail.value.payments || []);
const items = computed(() => detail.value.items || []);
const logs = computed(() => detail.value.logs || []);

const statusLabelMap = toLabelMap(INVOICE_STATUS_MAP);
const statusTypeMap = toTagTypeMap(INVOICE_STATUS_MAP);

const statusLabel = computed(
  () => statusLabelMap[String(invoice.value.status ?? '')] || fieldValue(invoice.value.status),
);
const statusTheme = computed(() => {
  const theme = statusTypeMap[String(invoice.value.status ?? '')] || 'default';
  return theme === 'info' ? 'default' : theme;
});

// 取消账单：仅待支付且具备 invoice.manage 权限（与财务账单列表页口径一致）
const cancelable = computed(
  () => hasInvoiceManagePermission.value && Number(invoice.value.status) === INVOICE_STATUS.UNPAID,
);

const refundVisible = ref(false);

// 退款入口 = 本地 finance.refund 权限 ∧ 服务端 can_refund_to_balance，与订单详情页同口径
const { hasRefundPermission } = useRefundMark();
const canRefund = computed(() => hasRefundPermission.value && Boolean(invoice.value.can_refund_to_balance));

async function load(): Promise<void> {
  const id = Number(route.params.id || 0);
  if (!id) {
    Message.error('账单不存在');
    router.replace('/admin/finance/invoices');
    return;
  }
  loading.value = true;
  loadError.value = false;
  loadErrorText.value = '';
  try {
    detail.value = await adminApi.invoices.detail(id);
  } catch (error) {
    // 首次加载失败交给详情组件的失败态呈现（含重新加载），刷新失败仍用 toast 不打断已展示内容
    if (!invoice.value.id) {
      loadError.value = true;
      loadErrorText.value = errorMessage(error, '加载账单详情失败');
    } else {
      Message.error(errorMessage(error, '加载账单详情失败'));
    }
  } finally {
    loading.value = false;
  }
}

function openRefundDialog(): void {
  if (!hasRefundPermission.value) {
    Message.warning('没有退款到余额的操作权限');
    return;
  }
  if (!invoice.value.can_refund_to_balance) {
    Message.warning('该账单当前不支持退款到余额');
    return;
  }
  refundVisible.value = true;
}

async function submitRefund(payload: { amount: number; remark: string; idempotencyKey: string }): Promise<void> {
  if (!invoice.value.id) return;
  await adminApi.invoices.refundToBalance(invoice.value.id, {
    amount: payload.amount,
    remark: payload.remark,
    idempotency_key: payload.idempotencyKey,
  });
  Message.success('已退款至用户余额');
  await load();
}

function handleCancel(): void {
  if (!invoice.value.id) return;
  // DialogPlugin.confirm 返回的是 DialogInstance（不是 Promise<boolean>），
  // 结果必须在 onConfirm 里处理，否则 await 会立刻拿到实例、确认框形同虚设。
  const dialog = Modal.confirm({
    title: '取消账单',
    content: '取消后账单不可继续支付，确认取消？',
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      // 对话框自身的确定按钮也要进入 loading，否则确认后界面无反馈、可被重复点击。
      /* okLoading 由页面状态驱动，见迁移手册 */
      cancelLoading.value = true;
      try {
        await adminApi.invoices.cancel(invoice.value!.id);
        Message.success('账单已取消');
        await load();
        dialog.close();
      } catch (error) {
        Message.error(errorMessage(error, '取消账单失败'));
      } finally {
        cancelLoading.value = false;
        /* okLoading 由页面状态驱动，见迁移手册 */
      }
    },
  });
}

onMounted(load);
</script>
<style lang="less" scoped>
// 页面边距、面包屑与内容区底色均由 PageContainer / 壳层提供（docs/DESIGN.md §3.3 乙方案），
// 这里只保证内容区撑满，避免短内容时右侧滚动条区域出现断层。
.invoice-detail-page {
  min-height: 100%;
}
</style>
