<template>
  <page-container class="finance-invoices-page">
    <list-page-layout :mobile-view="isMobile ? 'card' : undefined">
      <!-- 筛选区：快捷标签独占一行，其余条件与查询/重置由骨架内联表单排布 -->
      <template #filter>
        <quick-filter-tags v-model="filters.quickFilter" class="filter-quick-tags" @change="applyQuickFilter" />
        <a-input
          v-model="filters.keyword"
          class="filter-keyword"
          allow-clear
          placeholder="搜索账单号 / 订单号 / 用户"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #prefix><icon-search /></template>
        </a-input>
        <a-select v-model="filters.type" class="filter-type" allow-clear placeholder="类型" @change="handleSearch">
          <a-option v-for="item in invoiceTypeOptions" :key="item.value" :label="item.label" :value="item.value" />
        </a-select>
        <a-select v-model="filters.status" class="filter-status" allow-clear placeholder="状态" @change="handleSearch">
          <a-option v-for="item in invoiceStatusOptions" :key="item.value" :label="item.label" :value="item.value" />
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
        <a-button type="primary" @click="handleSearch">查询</a-button>
        <a-button @click="resetFilters">重置</a-button>
      </template>

      <div v-if="!isMobile" class="table-scroll">
        <a-table
          row-key="id"
          :data="invoices"
          :columns="columns"
          :loading="loading"
          :pagination="false"
          aria-label="账单列表"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无账单'" />
          </template>
          <template #user="{ record }">
            <div class="stack-cell">
              <strong>{{ userName(record.user) }}</strong>
              <span>{{ fieldValue(record.user?.email) }}</span>
            </div>
          </template>
          <template #item="{ record }">
            <div class="stack-cell">
              <strong>{{ invoiceTitle(record) }}</strong>
              <span>{{ fieldValue(record.invoice_no) }}</span>
              <span v-if="record.order?.id">
                订单：<a-link @click.stop="goToOrder(record.order.id)">{{
                  record.order.order_no || record.order.id
                }}</a-link>
              </span>
              <span v-else>{{ fieldValue(record.summary?.highlight || record.order_no) }}</span>
            </div>
          </template>
          <template #typeCycle="{ record }">
            <div class="stack-cell">
              <strong>{{ record.type_label || invoiceTypeLabel(record.type) }}</strong>
              <span>{{ billingCycleLabel(record.billing_cycle) }}</span>
            </div>
          </template>
          <!-- 优惠金额展示规范 1.3 / 2.3：账单列表唯一金额列「实付金额」，取 paid_amount，不展开优惠明细 -->
          <template #paid_amount="{ record }"
            ><span class="t-num-strong">{{ formatMoney(record.paid_amount) }}</span></template
          >
          <template #status="{ record }">
            <status-tag :status-map="INVOICE_STATUS_MAP" :status="record.status" />
          </template>
          <template #time="{ record }">
            <div class="stack-cell">
              <strong>{{ formatDateTime(record.created_at) }}</strong>
              <span>{{ record.finished_at ? `结束 ${formatFinishTime(record.finished_at)}` : '未结束' }}</span>
            </div>
          </template>
          <template #operation="{ record }">
            <a-space size="mini">
              <a-button size="mini" type="text" @click="goDetail(record)">详情</a-button>
              <a-button
                v-if="canCancel(record)"
                size="mini"
                type="text"
                status="danger"
                :loading="cancelLoadingId === record.id"
                @click="confirmCancel(record)"
              >
                取消
              </a-button>
            </a-space>
          </template>
        </a-table>
      </div>

      <div v-else class="record-mobile-list" data-mobile-view="card">
        <a-spin :loading="loading" style="width: 100%">
          <div v-if="invoices.length" class="record-mobile-stack">
            <mobile-record-card
              v-for="row in invoices"
              :key="row.id"
              :title="fieldValue(row.invoice_no || row.id)"
              eyebrow="账单管理"
              :subtitle="row.type_label || invoiceTypeLabel(row.type)"
              :description="invoiceTitle(row)"
              highlight-label="实付金额"
              :highlight-value="formatMoney(row.paid_amount)"
              :status-map="INVOICE_STATUS_MAP"
              :status="row.status"
              :rows="invoiceMobileRows(row)"
              :action-options="mobileActionOptions(row)"
              @action="(value) => handleMobileAction(value, row)"
            />
          </div>
          <a-empty v-else :description="hasActiveFilters ? '未找到匹配结果' : '暂无账单'" />
        </a-spin>
      </div>

      <div v-if="total > 0" class="pagination-row">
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
      </div>
    </list-page-layout>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconSearch } from '@arco-design/web-vue/es/icon';
import { INVOICE_STATUS_MAP, INVOICE_TYPE_MAP, toLabelMap } from '@caiwu/shared/statusConfig';
import { ref } from 'vue';
import { useRouter } from 'vue-router';

import type { InvoiceRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import MobileRecordCard from '@/components/mobile-record-card/index.vue';
import QuickFilterTags from '@/components/quick-filter-tags/index.vue';
import StatusTag from '@/components/status-tag/index.vue';
import { AdminPermissions, hasPermissionInList } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { useUserStore } from '@/store';
import {
  fieldValue,
  formatBillingCycle,
  formatDateTime,
  formatFinishTime,
  formatMoney,
  toRecord,
} from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

defineOptions({
  name: 'AdminFinanceInvoices',
});

interface InvoiceFilter {
  keyword: string;
  type: string;
  status: string;
  start_date: string;
  end_date: string;
  quickFilter: string;
}

const cancelLoadingId = ref<number | string | null>(null);
const userStore = useUserStore();
const router = useRouter();
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const {
  filters,
  list: invoices,
  total,
  loading,
  pagination,
  loadList,
  handleSearch,
  resetFilters,
  handlePaginationChange,
  handlePageSizeChange,
  applyQuickFilter,
  dateRange,
  hasActiveFilters,
} = useListPage<InvoiceFilter, InvoiceRecord>({
  defaultFilters: {
    keyword: '',
    type: '',
    status: '',
    start_date: '',
    end_date: '',
    quickFilter: '',
  },
  defaultPageSize: 20,
  syncUrl: true,
  enableQuickFilter: true,
  onError: (error) => Message.error(errorMessage(error, '加载账单列表失败')),
  fetch: (params) => adminApi.invoices.list(params),
});

const statusLabelMap = toLabelMap(INVOICE_STATUS_MAP);

const invoiceTypeOptions = Object.entries(INVOICE_TYPE_MAP)
  .filter(([value]) => value !== 'normal') // 历史兼容别名，不单独列出
  .map(([value, label]) => ({ value, label }));
const invoiceStatusOptions = Object.entries(statusLabelMap).map(([value, label]) => ({ value, label }));

// a-pagination 的 change 只给 current，pageSize 走单独事件
const handlePageChange = (current: number) => {
  handlePaginationChange({ current, pageSize: pagination.page_size });
};

// 优惠金额展示规范 1.3：账单列表只展示实付金额，金额列唯一且右对齐
const columns: TableColumnData[] = [
  // 列宽按 1440 可用宽度（1138px）收敛：账单号是 21 位定长串，
  // 170px 足以完整显示（等宽数字在 14px 下约 8.4px/字符 → 21×8.4≈176，故取 175 并允许省略号）；
  // 用户列改为单行昵称 + 省略，邮箱进详情页；账单项目 240→200；计费周期文案最长为「一次性」。
  // 账单号并入「账单项目」列（三行堆叠：账单号 / 项目名 / 订单号）。
  // 账单号是 21~28 位定长串，独占 170px 只为显示一个标识；并进来后省 170px，
  // 且「这单买了什么、对应哪张单」在视觉上本就属于同一组信息。
  // 超长（28 位）账单号会省略，全文在账单详情页标题可见。
  { dataIndex: 'item', title: '账单 / 项目', width: 246, slotName: 'item' },
  { dataIndex: 'user', title: '用户', width: 150, ellipsis: true, slotName: 'user' },
  // 类型与计费周期都是短文本（最长「推荐奖励账单」84px / 「三个月」42px），
  // 合并为双行堆叠省 96px；表头保留两个原词，e2e 的 columnheader 断言仍命中。
  { dataIndex: 'typeCycle', title: '类型 / 计费周期', width: 128, slotName: 'typeCycle' },
  // 创建时间与结束时间合并为一列双行堆叠：两者都是 170px 宽的时间列，分开占 340px。
  // 合并后省 170px，且「同一笔账单的起止时间」并排看比隔 5 列更易读。
  { dataIndex: 'time', title: '创建时间 / 结束时间', width: 216, slotName: 'time' },
  { dataIndex: 'paid_amount', title: '实付金额', width: 138, align: 'right', slotName: 'paid_amount' },
  { dataIndex: 'status', title: '状态', width: 96, slotName: 'status' },
  { dataIndex: 'operation', title: '操作', width: 112, fixed: 'right', slotName: 'operation' },
];

function userPermissions() {
  const info = userStore.userInfo as { permissions?: string[] };
  return Array.isArray(info.permissions) ? info.permissions : [];
}

function hasPermission(permission: string) {
  const permissions = userPermissions();
  return hasPermissionInList(permissions, permission);
}

function canCancel(row: InvoiceRecord) {
  const status = Number(row.status ?? -1);
  return hasPermission(AdminPermissions.INVOICE_MANAGE) && [0].includes(status);
}

// ─── 详情：跳转财务账单详情页（与订单列表一致，不在列表页内嵌抽屉） ───
function goDetail(row: InvoiceRecord) {
  const id = Number(row.id ?? 0);
  if (!id) return;
  router.push(`/admin/finance/invoices/${id}`);
}

function confirmCancel(row: InvoiceRecord) {
  Modal.warning({
    title: '取消账单',
    content: `确认取消账单「${row.invoice_no || row.id}」吗？`,
    hideCancel: false,
    okText: '确定',
    cancelText: '取消',
    onOk: async () => {
      await cancelInvoice(row);
    },
  });
}

async function cancelInvoice(row: InvoiceRecord) {
  if (!row.id) return;
  cancelLoadingId.value = row.id;
  try {
    await adminApi.invoices.cancel(row.id);
    Message.success('账单已取消');
    await loadList();
  } catch (error) {
    Message.error(errorMessage(error, '取消账单失败'));
  } finally {
    cancelLoadingId.value = null;
  }
}

function goToOrder(orderId: unknown) {
  if (orderId) {
    router.push(`/admin/finance/orders/${orderId}`);
  }
}

function mobileActionOptions(row: InvoiceRecord) {
  const options = [{ label: '详情', value: 'detail' }];
  if (row.order?.id) {
    options.push({ label: '查看订单', value: 'order' });
  }
  if (canCancel(row)) {
    options.push({ label: '取消', value: 'cancel' });
  }
  return options;
}

function handleMobileAction(action: unknown, row: InvoiceRecord) {
  if (action === 'detail') goDetail(row);
  if (action === 'order' && row.order?.id) goToOrder(row.order.id);
  if (action === 'cancel' && canCancel(row)) confirmCancel(row);
}

function invoiceMobileRows(row: InvoiceRecord) {
  // 实付金额已在卡片 highlight 位展示，行视图不再重复，避免出现第二个金额口径
  return [
    { label: '用户', value: userName(row.user) },
    { label: '计费周期', value: billingCycleLabel(row.billing_cycle) },
    { label: '订单', value: fieldValue(row.order?.order_no || row.order_no) },
    { label: '创建时间', value: formatDateTime(row.created_at) },
    { label: '结束时间', value: formatFinishTime(row.finished_at) },
  ];
}

function invoiceTitle(row: InvoiceRecord) {
  return fieldValue(
    row.product_full_path ||
      row.combined_display_name ||
      row.product_display_name ||
      row.product_spec_display ||
      row.type_label ||
      invoiceTypeLabel(row.type),
  );
}

function invoiceTypeLabel(type: unknown) {
  return INVOICE_TYPE_MAP[String(type || '')] || fieldValue(type);
}

// 计费周期：英文键（monthly / quarterly / semiannually / annually …）翻成 一个月 / 三个月 / 半年 / 一年 / 按量
function billingCycleLabel(cycle: unknown) {
  return formatBillingCycle(cycle);
}

function userName(user: unknown) {
  const record = toRecord(user);
  return fieldValue(record.nickname || record.display_name || record.email);
}
</script>
