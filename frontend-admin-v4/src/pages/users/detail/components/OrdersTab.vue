<template>
  <!-- 页签内列表：结构与 ListPageLayout 同构（筛选 → 分隔线 → 工具栏 → 表格）。
       外层白卡由用户详情页的 tabs 卡承担，这里不再套 a-card（禁止卡片套卡片）。 -->
  <div class="user-detail-tab">
    <a-form :model="state.filters" layout="inline" class="user-detail-tab__filter" @submit.prevent>
      <a-form-item>
        <a-select
          v-model="state.filters.status"
          class="user-detail-tab__filter-control"
          allow-clear
          placeholder="状态"
          @change="search"
        >
          <a-option v-for="option in statusOptions" :key="option.value" :label="option.label" :value="option.value" />
        </a-select>
      </a-form-item>
      <a-form-item>
        <a-select
          v-model="state.filters.type"
          class="user-detail-tab__filter-control"
          allow-clear
          placeholder="类型"
          @change="search"
        >
          <a-option v-for="option in typeOptions" :key="option.value" :label="option.label" :value="option.value" />
        </a-select>
      </a-form-item>
    </a-form>

    <a-divider class="user-detail-tab__divider" />

    <div class="user-detail-tab__toolbar">
      <a-button v-if="canManualOrder" type="primary" @click="openManualOrderDialog">
        <template #icon><icon-plus /></template>
        补录订单
      </a-button>
    </div>

    <div class="table-scroll">
      <a-table
        row-key="id"
        :data="state.list"
        :columns="columns"
        :loading="state.loading"
        :pagination="pagination"
        :bordered="false"
        :hoverable="true"
        aria-label="用户订单列表"
        @page-change="(page: number) => handlePageChange({ current: page, pageSize: pagination.pageSize } as any)"
      >
        <template #empty>
          <a-empty :description="hasActiveFilters ? '未找到匹配结果' : '暂无数据'" />
        </template>
        <template #orderProduct="{ record }">
          <strong>{{ fieldValue(record.product_full_path || record.product_name) }}</strong>
        </template>
        <template #orderType="{ record }">{{ typeLabel(record.type) }}</template>
        <template #orderStatus="{ record }">
          <a-tag :color="arcoTagColor(statusTheme(record.status))">{{ statusLabel(record.status) }}</a-tag>
        </template>
        <template #orderAmount="{ record }">{{ formatMoney(record.amount) }}</template>
        <template #orderPeriod="{ record }">
          <div class="stack-cell">
            <strong>{{ record.paid_at ? formatDateTime(record.paid_at) : '未支付' }}</strong>
            <span>创建 {{ formatDateTime(record.created_at) }}</span>
          </div>
        </template>
        <template #orderOperation="{ record }">
          <a-button size="small" status="normal" type="text" @click="goToOrderDetail(record)">详情</a-button>
        </template>
      </a-table>
    </div>

    <a-modal
      v-model:visible="manualOrderVisible"
      title="补录订单"
      width="min(560px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="submitting"
      :on-before-ok="handleManualOrderSubmit"
      @cancel="manualOrderVisible = false"
    >
      <a-alert
        type="info"
        title="补录用于登记系统外收款的新购/续费/附加配置费用，仅生成已支付订单与账单记录，不会变更实例状态与到期时间。"
      />
      <a-form ref="formRef" :model="form" :rules="rules" label-align="right" class="dialog-form">
        <a-form-item label="服务实例" field="service_id">
          <a-select
            v-model="form.service_id"
            allow-search
            :loading="servicesLoading"
            placeholder="请选择该用户名下的服务实例"
          >
            <a-option v-for="service in serviceOptions" :key="service.id" :label="service.label" :value="service.id" />
          </a-select>
        </a-form-item>
        <a-form-item label="订单类型" field="type">
          <a-radio-group v-model="form.type">
            <a-radio value="new">新购</a-radio>
            <a-radio value="renew">续费</a-radio>
            <a-radio value="upgrade">附加配置</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-form-item label="金额" field="amount">
          <a-input-number v-model="form.amount" :min="0.01" :max="999999" :precision="2" style="width: 100%" />
        </a-form-item>
        <a-form-item label="计费周期">
          <a-select v-model="form.billing_cycle" allow-clear placeholder="默认跟随实例当前周期">
            <a-option
              v-for="option in billingOptions"
              :key="option.value"
              :label="option.label"
              :value="option.value"
            />
          </a-select>
        </a-form-item>
        <a-form-item label="支付方式" field="payment_gateway">
          <a-select v-model="form.payment_gateway" placeholder="登记系统外收款渠道">
            <a-option
              v-for="option in paymentMethodOptions"
              :key="option.value"
              :label="option.label"
              :value="option.value"
            />
          </a-select>
        </a-form-item>
        <a-form-item label="交易号">
          <a-input v-model="form.trade_no" allow-clear placeholder="线下收款凭证号（选填，同用户内查重）" />
        </a-form-item>
        <a-form-item label="备注" field="remark">
          <a-textarea v-model="form.remark" :maxlength="200" placeholder="请填写补录原因" />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { IconPlus } from '@arco-design/web-vue/es/icon';
import {
  MANUAL_PAYMENT_METHOD_MAP,
  ORDER_STATUS_MAP,
  toLabelMap,
  toSelectOptions,
  toTagTypeMap,
} from '@caiwu/shared/statusConfig';
import { computed, onMounted, reactive, ref } from 'vue';
import { useRouter } from 'vue-router';

import type { ManualPaymentGateway, PageParams } from '@/api/user';
import { userApi } from '@/api/user';
import { COMPACT_PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { AdminPermissions } from '@/constants/permissions';
import { arcoTagColor } from '@/utils/arcoStatus';
import { fieldValue, formatDateTime, formatMoney } from '@/utils/format';
import { required } from '@/utils/formRules';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

type Row = Record<string, any>;

interface TabPageState {
  loading: boolean;
  list: Row[];
  total: number;
  page: number;
  pageSize: number;
  filters: Record<string, string | number>;
}

const props = defineProps<{ userId: number | string }>();
const emit = defineEmits<{ (event: 'changed'): void }>();

const canManualOrder = computed(() => hasAdminPermission(AdminPermissions.ORDER_MANUAL_ENTRY));
const statusOptions = toSelectOptions(ORDER_STATUS_MAP, false);
const statusLabelMap = toLabelMap(ORDER_STATUS_MAP);
const statusTypeMap = toTagTypeMap(ORDER_STATUS_MAP);
const typeOptions = [
  { label: '新购', value: 'new' },
  { label: '续费', value: 'renew' },
  { label: '附加配置', value: 'upgrade' },
];
const billingOptions = [
  { label: '月付', value: 'monthly' },
  { label: '季付', value: 'quarterly' },
  { label: '半年付', value: 'semiannually' },
  { label: '年付', value: 'annually' },
];
const paymentMethodOptions = toSelectOptions(MANUAL_PAYMENT_METHOD_MAP, false);

const state = reactive<TabPageState>({
  loading: false,
  list: [],
  total: 0,
  page: 1,
  pageSize: 10,
  filters: { status: '', type: '' },
});

// 空态文案区分「未筛选但无数据」与「筛选后无匹配」（docs/DESIGN.md 术语表）
const hasActiveFilters = computed(() => Boolean(state.filters.status) || Boolean(state.filters.type));

const router = useRouter();

/** 列表请求序号，用于丢弃过期响应 */
let requestSeq = 0;

/** 跳转财务订单详情页（订单↔账单联动详情，支持退款标记等操作入口）。 */
function goToOrderDetail(row: Record<string, unknown>) {
  const id = Number(row?.id ?? 0);
  if (!id) return;
  router.push(`/admin/finance/orders/${id}`);
}

// 列宽收敛：支付/创建时间合并双行（省 190px）；金额 120→130（不得截断）；
// 产品名是长文本，允许 ellipsis，「详情」可进订单页看全文。
const columns: TableColumnData[] = [
  { title: '订单号', dataIndex: 'order_no', width: 200 },
  { title: '产品', dataIndex: 'orderProduct', width: 200, ellipsis: true, tooltip: true, slotName: 'orderProduct' },
  { title: '类型', dataIndex: 'orderType', width: 96, slotName: 'orderType' },
  { title: '金额', dataIndex: 'orderAmount', width: 130, align: 'right', slotName: 'orderAmount' },
  { title: '状态', dataIndex: 'orderStatus', width: 96, slotName: 'orderStatus' },
  { title: '支付 / 创建', dataIndex: 'orderPeriod', width: 170, slotName: 'orderPeriod' },
  { title: '操作', dataIndex: 'orderOperation', width: 100, slotName: 'orderOperation' },
];

const pagination = computed(() => ({
  current: state.page,
  pageSize: state.pageSize,
  total: state.total,
  pageSizeOptions: COMPACT_PAGE_SIZE_OPTIONS,
  showJumper: true,
}));

const manualOrderVisible = ref(false);
const submitting = ref(false);
const servicesLoading = ref(false);
const serviceOptions = ref<Array<{ id: number; label: string }>>([]);
const formRef = ref<FormInstance>();
const form = reactive({
  service_id: undefined as number | undefined,
  type: 'renew' as 'new' | 'renew' | 'upgrade',
  amount: 0,
  billing_cycle: '',
  payment_gateway: 'bank_transfer' as ManualPaymentGateway,
  trade_no: '',
  remark: '',
});
const rules: Record<string, FieldRule[]> = {
  service_id: [required('请选择服务实例')],
  type: [required('请选择订单类型')],
  amount: [required('请输入补录金额')],
  payment_gateway: [required('请选择支付方式')],
  remark: [required('请填写补录原因')],
};

function typeLabel(value: unknown) {
  return (typeOptions.find((option) => option.value === String(value)) || { label: String(value ?? '-') }).label;
}
function statusLabel(value: unknown) {
  return String(statusLabelMap[Number(value)] ?? value ?? '-');
}
function statusTheme(value: unknown): 'default' | 'success' | 'warning' | 'danger' {
  return (statusTypeMap[Number(value)] as 'default' | 'success' | 'warning' | 'danger') || 'default';
}

async function load() {
  // 请求竞态防护：连续筛选/翻页时只允许最后一次请求回写结果（docs/FRONTEND.md）
  const currentSeq = ++requestSeq;
  state.loading = true;
  try {
    const params: PageParams = { ...state.filters, page: state.page, page_size: state.pageSize };
    const response = await userApi.orders(props.userId, params);
    if (currentSeq !== requestSeq) return;
    state.list = Array.isArray(response.list) ? response.list : [];
    state.total = Number(response.total || 0);
    state.page = Number(response.page || state.page);
    state.pageSize = Number(response.page_size || state.pageSize);
  } catch (error) {
    if (currentSeq !== requestSeq) return;
    Message.error(errorMessage(error, '加载订单列表失败'));
  } finally {
    if (currentSeq === requestSeq) state.loading = false;
  }
}

function search() {
  state.page = 1;
  load();
}

function handlePageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  state.page = pageInfo.current;
  state.pageSize = pageInfo.pageSize;
  load();
}

async function loadServiceOptions() {
  servicesLoading.value = true;
  try {
    const response = await userApi.services(props.userId, { page: 1, page_size: 100 });
    serviceOptions.value = (response.list || []).map((service: Row) => {
      const name = String(service.name || service.domain || '');
      return {
        id: Number(service.id),
        label: name ? `${name}（#${service.id}）` : `实例 #${service.id}`,
      };
    });
    if (Number(response.total || 0) > serviceOptions.value.length) {
      Message.warning('该用户实例较多，仅展示前 100 个，可通过搜索定位后再补录');
    }
  } catch (error) {
    Message.error(errorMessage(error, '加载服务实例失败'));
  } finally {
    servicesLoading.value = false;
  }
}

function openManualOrderDialog() {
  form.service_id = undefined;
  form.type = 'renew';
  form.amount = 0;
  form.billing_cycle = '';
  form.payment_gateway = 'bank_transfer';
  form.trade_no = '';
  form.remark = '';
  if (!serviceOptions.value.length) loadServiceOptions();
  manualOrderVisible.value = true;
}

async function handleManualOrderSubmit(): Promise<boolean> {
  const result = await formRef.value?.validate?.();
  if (!isValidationPass(result)) return false;
  if (!form.service_id) return false;
  submitting.value = true;
  try {
    await userApi.storeManualOrder(props.userId, {
      service_id: form.service_id,
      type: form.type,
      amount: form.amount,
      ...(form.billing_cycle ? { billing_cycle: form.billing_cycle } : {}),
      ...(form.trade_no.trim() ? { trade_no: form.trade_no.trim() } : {}),
      payment_gateway: form.payment_gateway,
      remark: form.remark,
    });
    Message.success('补录订单成功');
    await load();
    // 订单会派生已支付账单，通知父级联动刷新账单 tab。
    emit('changed');
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '补录订单失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}

function isValidationPass(result: unknown) {
  return result === true || result === undefined;
}

defineExpose({ reload: load });

onMounted(load);
</script>
<style lang="less" scoped>
/* 页签内列表的区块节奏对齐 ListPageLayout：筛选 → 16px 分隔线 → 工具栏 → 表格。
   外层白卡与内边距由父级详情页的 tabs 卡提供，这里只负责纵向排布。 */
.user-detail-tab {
  display: flex;
  min-width: 0;
  flex-direction: column;
}

.user-detail-tab__filter {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  align-items: center;

  /* Arco 的 inline 表单自带右/下外边距，与骨架一致地清零，改由 gap 控制 */
  :deep(.arco-form-item) {
    margin-right: 0;
    margin-bottom: 0;
  }
}

.user-detail-tab__filter-control {
  width: 9rem;
}

.user-detail-tab__divider {
  margin: 16px 0;
}

/* 工具栏左区（与 ListPageLayout 的 toolbar 插槽同侧）：新建类操作靠左 */
.user-detail-tab__toolbar {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: center;
  margin-bottom: 16px;
}

@media (max-width: 767.98px) {
  .user-detail-tab__filter {
    flex-direction: column;
    align-items: stretch;
  }

  .user-detail-tab__filter-control {
    width: 100%;
  }
}
</style>
