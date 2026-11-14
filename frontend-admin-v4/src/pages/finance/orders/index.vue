<template>
  <page-container class="finance-orders-page">
    <list-page-layout :mobile-view="isMobile ? 'card' : undefined">
      <!-- 筛选区：快捷标签独占一行，其余条件与查询/重置由骨架内联表单排布 -->
      <template #filter>
        <quick-filter-tags v-model="filters.quickFilter" class="filter-quick-tags" @change="applyQuickFilter" />
        <a-input
          v-model="filters.keyword"
          class="filter-keyword"
          allow-clear
          placeholder="搜索订单号 / 账单号 / 用户 / 服务"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #prefix><icon-search /></template>
        </a-input>
        <a-select
          v-if="mode === 'orders' || mode === 'all'"
          v-model="filters.type"
          class="filter-type"
          allow-clear
          placeholder="类型"
          @change="handleSearch"
        >
          <a-option v-for="item in orderTypeOptions" :key="item.value" :label="item.label" :value="item.value" />
        </a-select>
        <a-select
          v-if="mode === 'upgrade'"
          v-model="filters.upgrade_kind"
          class="filter-type"
          allow-clear
          placeholder="配置类型"
          @change="handleSearch"
        >
          <a-option label="全部" value="all" />
          <a-option label="流量包" value="traffic_package" />
        </a-select>
        <a-select v-model="filters.status" class="filter-status" allow-clear placeholder="状态" @change="handleSearch">
          <a-option v-for="item in orderStatusOptions" :key="item.value" :label="item.label" :value="item.value" />
        </a-select>
        <a-range-picker
          v-model="dateRange"
          class="filter-date"
          allow-clear
          format="YYYY-MM-DD"
          value-format="YYYY-MM-DD"
          :placeholder="['开始日期', '结束日期']"
        />
      </template>
      <template #filter-actions>
        <div class="filter-actions">
          <a-button type="primary" @click="handleSearch">查询</a-button>
          <a-button @click="resetFilters">重置</a-button>
        </div>
      </template>

      <div v-if="!isMobile" class="table-scroll">
        <a-table
          row-key="id"
          :data="orders"
          :columns="columns"
          :loading="loading"
          :pagination="false"
          aria-label="订单列表"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无订单'" />
          </template>
          <template #user="{ record }">
            <div class="stack-cell">
              <strong>{{ userName(record) }}</strong>
              <span>{{ fieldValue(record.user?.email) }}</span>
            </div>
          </template>
          <template #product="{ record }">
            <div class="stack-cell">
              <strong>{{ fieldValue(record.product_full_path || record.product_name) }}</strong>
              <span>{{ serviceIdLabel(record.service) }}</span>
            </div>
          </template>
          <template #type="{ record }">{{ record.type_label || orderTypeLabel(record.type) }}</template>
          <template #upgrade="{ record }">
            <div class="stack-cell">
              <strong>{{ record.upgrade_kind_label || '附加配置' }}</strong>
              <span>{{ fieldValue(record.upgrade_target_label || record.upgrade_mode) }}</span>
            </div>
          </template>
          <!-- 优惠金额展示规范 1.1 / 3.2：订单列表只展示实付金额，取 paid_amount 且不拆优惠 -->
          <template #paid_amount="{ record }"
            ><span class="t-num-strong">{{ formatMoney(record.paid_amount) }}</span></template
          >
          <template #billing_cycle="{ record }">{{ billingCycleLabel(record.billing_cycle) }}</template>
          <template #quantity="{ record }">{{ record.quantity || 1 }}</template>
          <template #status="{ record }">
            <status-tag :status-map="ORDER_STATUS_MAP" :status="record.status" />
          </template>
          <template #invoice="{ record }">
            <div v-if="record.invoice?.invoice_no" class="stack-cell">
              <a-link @click="goInvoiceDetail(record)">{{ record.invoice.invoice_no }}</a-link>
              <span v-if="record.invoice?.paid_at">支付：{{ formatDateTime(record.invoice.paid_at) }}</span>
            </div>
            <span v-else>--</span>
          </template>
          <template #createdAt="{ record }">{{ formatDateTime(record.created_at) }}</template>
          <template #finishedAt="{ record }">{{ formatFinishTime(record.finished_at) }}</template>
          <template #operation="{ record }">
            <a-button size="mini" type="text" @click="goDetail(record)">详情</a-button>
          </template>
        </a-table>
      </div>

      <div v-else class="order-mobile-list">
        <a-spin :loading="loading" style="width: 100%">
          <div v-if="orders.length" class="order-mobile-stack">
            <mobile-record-card
              v-for="row in orders"
              :key="row.id"
              :title="fieldValue(row.order_no || row.id)"
              :eyebrow="mobileEyebrow"
              :subtitle="row.type_label || orderTypeLabel(row.type)"
              :description="fieldValue(row.product_full_path || row.product_name)"
              highlight-label="实付金额"
              :highlight-value="formatMoney(row.paid_amount)"
              :status-map="ORDER_STATUS_MAP"
              :status="row.status"
              :rows="orderMobileRows(row)"
              :action-options="mobileActionOptions(row)"
              @action="(value) => handleMobileAction(value, row)"
            />
          </div>
          <a-empty v-else :description="hasActiveFilters ? '未找到匹配结果' : '暂无订单'" />
        </a-spin>
      </div>

      <template v-if="total > 0" #pagination>
        <a-pagination
          :current="pagination.page"
          :page-size="pagination.page_size"
          :total="total"
          :page-size-options="pagination.pageSizeOptions"
          show-jumper
          show-total
          show-page-size
          @change="(page: number) => handlePageChange({ current: page, pageSize: pagination.page_size } as any)"
          @page-size-change="handlePageSizeChange"
        />
      </template>
    </list-page-layout>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { IconSearch } from '@arco-design/web-vue/es/icon';
import { ORDER_STATUS_FILTER_OPTIONS, ORDER_STATUS_MAP, ORDER_TYPE_MAP } from '@caiwu/shared/statusConfig';
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import type { OrderRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import MobileRecordCard from '@/components/mobile-record-card/index.vue';
import QuickFilterTags from '@/components/quick-filter-tags/index.vue';
import StatusTag from '@/components/status-tag/index.vue';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { fieldValue, formatBillingCycle, formatDateTime, formatFinishTime, formatMoney } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

defineOptions({
  name: 'AdminFinanceOrders',
});

type FinanceOrderMode = 'all' | 'orders' | 'renewals' | 'upgrade';

const ORDER_TAB_OPTIONS = [
  { value: 'all', label: '全部订单' },
  { value: 'orders', label: '普通订单' },
  { value: 'renewals', label: '续费订单' },
  { value: 'upgrade', label: '附加配置' },
];

const route = useRoute();
const router = useRouter();
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

function normalizeMode(value: unknown): FinanceOrderMode | null {
  return ORDER_TAB_OPTIONS.some((o) => o.value === value) ? (value as FinanceOrderMode) : null;
}

function resolveTabFromRoute(): FinanceOrderMode {
  const q = route.query.tab as string;
  return normalizeMode(q) || normalizeMode(route.meta.orderTab) || 'all';
}
const activeTab = ref<FinanceOrderMode>(resolveTabFromRoute());

function syncTabFromRoute() {
  activeTab.value = resolveTabFromRoute();
}

onMounted(syncTabFromRoute);
// 本页被 keep-alive 缓存后 watch 仍然生效，必须限定在本页路由组内，
// 否则离开后会按其它页面的 meta 反复改写 activeTab（触发 resetFilters → 重新拉列表）。
// 用 meta.keepAliveName 判断而非路由名前缀：同组含 AdminFinanceOrders / NormalOrders /
// RenewalOrders / UpgradeOrders 与旧入口 AdminOrdersRedirect，按名称前缀写会漏掉多数分支。
watch(
  () => [route.path, route.query.tab, route.meta.orderTab],
  () => {
    if (route.meta?.keepAliveName !== 'AdminFinanceOrders') return;
    syncTabFromRoute();
  },
);

const orderTypeOptions = Object.entries(ORDER_TYPE_MAP).map(([value, label]) => ({ value, label }));
const mode = computed<FinanceOrderMode>(() => activeTab.value);
const orderStatusOptions = ORDER_STATUS_FILTER_OPTIONS;
const mobileEyebrow = computed(() => {
  const found = ORDER_TAB_OPTIONS.find((o) => o.value === mode.value);
  return found?.label || '订单管理';
});

const {
  filters,
  list: orders,
  total,
  loading,
  pagination,
  handleSearch,
  resetFilters,
  handlePaginationChange,
  handlePageSizeChange,
  applyQuickFilter,
  dateRange,
  hasActiveFilters,
} = useListPage<Record<string, any>, OrderRecord>({
  defaultFilters: {
    keyword: '',
    type: '',
    upgrade_kind: 'all',
    status: '',
    start_date: '',
    end_date: '',
    quickFilter: '',
  },
  defaultPageSize: 20,
  syncUrl: true,
  enableQuickFilter: true,
  onError: (error) => Message.error(errorMessage(error, '加载订单列表失败')),
  fetch: async () => {
    const params = buildParams();
    const type = mode.value === 'renewals' ? 'renew' : mode.value === 'upgrade' ? 'upgrade' : undefined;
    const response = await adminApi.orders.list(type ? { ...params, type } : params);
    return response;
  },
});

// a-pagination 的 change 只给 current，pageSize 走单独事件
const handlePageChange = (current: number) => {
  handlePaginationChange({ current, pageSize: pagination.page_size });
};

const columns = computed<TableColumnData[]>(() => {
  const base: TableColumnData[] = [
    { dataIndex: 'order_no', title: '订单号', width: 170 },
    { dataIndex: 'user', title: '用户', width: 180, slotName: 'user' },
    { dataIndex: 'product', title: '产品/服务', width: 240, slotName: 'product' },
    { dataIndex: 'type', title: '类型', width: 110, slotName: 'type' },
  ];
  if (mode.value === 'upgrade') {
    base.push({ dataIndex: 'upgrade', title: '配置', width: 140, slotName: 'upgrade' });
  }
  base.push(
    { dataIndex: 'billing_cycle', title: '计费周期', width: 110, slotName: 'billing_cycle' },
    { dataIndex: 'paid_amount', title: '实付金额', width: 130, align: 'right', slotName: 'paid_amount' },
    { dataIndex: 'quantity', title: '数量', width: 80, align: 'right', slotName: 'quantity' },
    { dataIndex: 'status', title: '状态', width: 110, slotName: 'status' },
    { dataIndex: 'invoice', title: '关联账单', width: 170, slotName: 'invoice' },
    { dataIndex: 'createdAt', title: '创建时间', width: 170, slotName: 'createdAt' },
    { dataIndex: 'finishedAt', title: '结束时间', width: 170, slotName: 'finishedAt' },
    { dataIndex: 'operation', title: '操作', width: 80, fixed: 'right', slotName: 'operation' },
  );
  return base;
});

function buildParams() {
  const params: Record<string, unknown> = {
    page: pagination.page,
    page_size: pagination.page_size,
  };
  if (filters.keyword) params.keyword = filters.keyword;
  if (filters.status !== '') params.status = filters.status;
  if ((mode.value === 'orders' || mode.value === 'all') && filters.type) params.type = filters.type;
  if (mode.value === 'upgrade') params.upgrade_kind = filters.upgrade_kind || 'all';
  if (filters.start_date) params.start_date = filters.start_date;
  if (filters.end_date) params.end_date = filters.end_date;
  return params;
}

function goDetail(row: OrderRecord) {
  router.push(`/admin/finance/orders/${row.id}`);
}

function mobileActionOptions(row: OrderRecord) {
  const options = [{ label: '详情', value: 'detail' }];
  if (row.invoice?.id) {
    options.push({ label: '查看账单', value: 'invoice' });
  }
  return options;
}

function handleMobileAction(value: unknown, row: OrderRecord) {
  if (value === 'detail') goDetail(row);
  if (value === 'invoice') goInvoiceDetail(row);
}

/** 查看关联账单：跳转财务账单详情页（与账单列表「详情」入口一致）。 */
function goInvoiceDetail(row: OrderRecord) {
  const invoiceId = Number(row.invoice?.id ?? 0);
  if (!invoiceId) return;
  router.push(`/admin/finance/invoices/${invoiceId}`);
}

function orderMobileRows(row: OrderRecord) {
  return [
    { label: '用户', value: userName(row) },
    { label: '数量', value: String(row.quantity || 1) },
    { label: '服务', value: serviceIdLabel(row.service) },
    { label: '计费周期', value: billingCycleLabel(row.billing_cycle) },
    { label: '账单', value: fieldValue(row.invoice?.invoice_no) },
    { label: '创建时间', value: formatDateTime(row.created_at) },
    { label: '结束时间', value: formatFinishTime(row.finished_at) },
  ];
}

// Tab 切换时重置筛选并重新加载
watch(activeTab, () => resetFilters());

function userName(row: OrderRecord) {
  const user = toRecord(row.user);
  return fieldValue(user.nickname || user.display_name || user.email || (row.user_id ? `用户 #${row.user_id}` : ''));
}

function serviceIdLabel(service: unknown) {
  const record = toRecord(service);
  return fieldValue(record.service_id || record.id);
}

function orderTypeLabel(type: unknown) {
  return ORDER_TYPE_MAP[String(type || '')] || fieldValue(type);
}

// 计费周期：英文键（monthly / quarterly / semiannually / annually …）翻成 一个月 / 三个月 / 半年 / 一年 / 按量
function billingCycleLabel(cycle: unknown) {
  return formatBillingCycle(cycle);
}

// 列表页只用这一个取对象的工具函数，本地实现即可，不依赖 @/utils/format 的额外导出
function toRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' ? (value as Record<string, unknown>) : {};
}
</script>
