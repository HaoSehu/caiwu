<template>
  <page-container class="finance-recharges-page">
    <list-page-layout :mobile-view="isMobile ? 'card' : undefined">
      <template #filter>
        <div class="recharge-filter-head">
          <quick-filter-tags v-model="filters.quickFilter" @change="applyQuickFilter" />
        </div>
        <a-input
          v-model="filters.keyword"
          class="filter-keyword"
          allow-clear
          placeholder="搜索支付号 / 第三方单号 / 用户"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #prefix><icon-search /></template>
        </a-input>
        <a-select v-model="filters.status" class="filter-status" allow-clear placeholder="状态" @change="handleSearch">
          <a-option v-for="item in paymentStatusOptions" :key="item.value" :label="item.label" :value="item.value" />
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
          :data="recharges"
          :columns="columns"
          :loading="loading"
          :pagination="false"
          aria-label="充值记录列表"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无充值记录'" />
          </template>
          <template #user="{ record }">
            <div class="stack-cell">
              <strong>{{ userName(record.user) }}</strong>
              <span>{{ fieldValue(record.user?.email) }}</span>
            </div>
          </template>
          <template #channel="{ record }">
            <div class="stack-cell">
              <strong>{{ fieldValue(rechargePluginName(record)) }}</strong>
              <span>渠道：{{ fieldValue(rechargeChannelName(record)) }}</span>
              <span>{{ fieldValue(record.trade_no || toRecord(record.payment).trade_no) }}</span>
            </div>
          </template>
          <template #invoice="{ record }">
            <div v-if="record.invoice_no || toRecord(record.invoice).invoice_no" class="stack-cell">
              <a-link @click="openDetail(record)">
                {{ fieldValue(record.invoice_no || toRecord(record.invoice).invoice_no) }}
              </a-link>
              <span v-if="toRecord(record.order).order_no">订单：{{ toRecord(record.order).order_no }}</span>
            </div>
            <span v-else>--</span>
          </template>
          <template #amount="{ record }">
            <div class="stack-cell amount-stack">
              <strong>{{ formatMoney(record.amount) }}</strong>
              <span>到账 {{ formatMoney(record.paid_amount) }}</span>
            </div>
          </template>
          <template #status="{ record }">
            <status-tag :status-map="PAYMENT_STATUS_MAP" :status="record.status" />
          </template>
          <template #time="{ record }">
            <div class="stack-cell">
              <strong>{{ formatDateTime(record.created_at) }}</strong>
              <span>{{ record.finished_at ? `结束 ${formatFinishTime(record.finished_at)}` : '未完成' }}</span>
            </div>
          </template>
          <template #operation="{ record }">
            <a-button size="mini" type="text" @click="openDetail(record)">详情</a-button>
          </template>
        </a-table>
      </div>

      <div v-else class="record-mobile-list" data-mobile-view="card">
        <a-spin :loading="loading" style="width: 100%">
          <div v-if="recharges.length" class="record-mobile-stack">
            <mobile-record-card
              v-for="row in recharges"
              :key="row.id"
              :title="fieldValue(row.payment_no)"
              eyebrow="充值管理"
              :subtitle="fieldValue(rechargeChannelName(row) || '第三方支付')"
              :description="paymentSummary(row.payment || paymentRecord(row))"
              highlight-label="充值金额"
              :highlight-value="formatMoney(row.amount)"
              :status-map="PAYMENT_STATUS_MAP"
              :status="row.status"
              :rows="rechargeMobileRows(row)"
              :action-options="mobileActionOptions()"
              @action="(value) => handleMobileAction(value, row)"
            />
          </div>
          <a-empty v-else :description="hasActiveFilters ? '未找到匹配结果' : '暂无充值记录'" />
        </a-spin>
      </div>

      <template #pagination>
        <a-pagination
          v-if="total > 0"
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

    <invoice-detail-drawer
      v-model:visible="detailState.visible"
      :loading="detailState.loading"
      :error="detailState.error"
      :error-text="detailState.errorText"
      :invoice="currentInvoice"
      :payments="invoicePayments"
      :items="invoiceItems"
      :logs="invoiceLogs"
      :status-label="invoiceStatusLabel(currentInvoice.status)"
      :status-theme="invoiceStatusTheme(currentInvoice.status)"
      @close="closeDetail"
      @refresh="reloadDetail"
      @view-order="(id) => id && router.push(`/admin/finance/orders/${id}`)"
      @view-user="(id) => id && router.push(`/admin/users/${id}`)"
    />
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { IconSearch } from '@arco-design/web-vue/es/icon';
import { PAYMENT_STATUS_MAP, toLabelMap, toTagTypeMap } from '@caiwu/shared/statusConfig';
import { computed } from 'vue';
import { useRouter } from 'vue-router';

import type { InvoiceRecord, RechargeRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import InvoiceDetailDrawer from '@/components/finance-record-detail/InvoiceDetailDrawer.vue';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import MobileRecordCard from '@/components/mobile-record-card/index.vue';
import QuickFilterTags from '@/components/quick-filter-tags/index.vue';
import StatusTag from '@/components/status-tag/index.vue';
import type { InvoiceDetailPayload } from '@/hooks/useFinanceDetailDrawer';
import { useFinanceDetailDrawer } from '@/hooks/useFinanceDetailDrawer';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { fieldValue, formatDateTime, formatFinishTime, formatMoney, toRecord } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

defineOptions({
  name: 'AdminFinanceRecharges',
});

interface RechargeFilter {
  keyword: string;
  status: string;
  start_date: string;
  end_date: string;
  quickFilter: string;
}

const router = useRouter();
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const {
  filters,
  list: recharges,
  total,
  loading,
  pagination,
  handleSearch,
  resetFilters,
  handlePaginationChange,
  applyQuickFilter,
  dateRange,
  hasActiveFilters,
} = useListPage<RechargeFilter, RechargeRecord>({
  defaultFilters: {
    keyword: '',
    status: '',
    start_date: '',
    end_date: '',
    quickFilter: '',
  },
  defaultPageSize: 20,
  syncUrl: true,
  enableQuickFilter: true,
  onError: (error) => Message.error(errorMessage(error, '加载充值记录失败')),
  fetch: (params) => adminApi.financeMenu.recharges(params),
});

// 详情归一化：type 兜底为 recharge，payments 失败时保留抽屉已展示的支付记录
function normalizeRechargeDetail(
  payload: Record<string, unknown> = {},
  fallback: InvoiceRecord = {},
): InvoiceDetailPayload {
  const invoice =
    payload.invoice && typeof payload.invoice === 'object'
      ? (payload.invoice as InvoiceRecord)
      : (payload as InvoiceRecord);
  return {
    invoice: {
      ...fallback,
      ...invoice,
      type: invoice.type || fallback.type || 'recharge',
      payment_summary: { ...(fallback.payment_summary || {}), ...(invoice.payment_summary || {}) },
      order: invoice.order || fallback.order || null,
      product: invoice.product || fallback.product || null,
      scene: invoice.scene || fallback.scene || {},
    },
    payments: Array.isArray(payload.payments)
      ? (payload.payments as Record<string, unknown>[])
      : detailState.detail.payments,
    items: Array.isArray(payload.items) ? (payload.items as Record<string, unknown>[]) : [],
    logs: Array.isArray(payload.logs) ? (payload.logs as Record<string, unknown>[]) : [],
  };
}

const { detailState, reloadDetail, closeDetail } = useFinanceDetailDrawer({
  fetchDetail: (id) => adminApi.invoices.detail(id),
  errorFallback: '加载充值详情失败',
  normalize: normalizeRechargeDetail,
});

const statusLabelMap = toLabelMap(PAYMENT_STATUS_MAP);
const statusTypeMap = toTagTypeMap(PAYMENT_STATUS_MAP);
const paymentStatusOptions = computed(() => Object.entries(statusLabelMap).map(([value, label]) => ({ value, label })));

// a-pagination 的 change 只给 current，pageSize 走 show-page-size 的单独事件
const handlePageChange = (current: number) => {
  handlePaginationChange({ current, pageSize: pagination.page_size });
};

const handlePageSizeChange = (pageSize: number) => {
  handlePaginationChange({ current: 1, pageSize });
};

const columns: TableColumnData[] = [
  // 支付单号是 28 位定长串，加省略号 + tooltip 兜底（详情抽屉「支付记录」也完整展示）
  { dataIndex: 'payment_no', title: '支付单号', width: 170, ellipsis: true, tooltip: true },
  { dataIndex: 'user', title: '用户', width: 140, ellipsis: true, slotName: 'user' },
  { dataIndex: 'channel', title: '渠道 / 三方单号', width: 150, slotName: 'channel' },
  { dataIndex: 'invoice', title: '关联账单', width: 140, slotName: 'invoice' },
  // 金额与到账合并为一列双行：多数充值是「下单=到账」，分开占 260px 只为显示两个相同的数；
  // 不一致时（部分到账）双行对比反而更直观。表头保留「金额」「到账」两个词。
  { dataIndex: 'amount', title: '金额 / 到账', width: 132, align: 'right', slotName: 'amount' },
  { dataIndex: 'status', title: '状态', width: 88, slotName: 'status' },
  // 创建/结束时间合并为双行堆叠（同账单页）：两列各 170px 共占 340px，
  // 合并后省 170px，且「发起→完成」在视觉上属于同一笔充值的起止。
  { dataIndex: 'time', title: '创建时间 / 结束时间', width: 200, slotName: 'time' },
  { dataIndex: 'operation', title: '操作', width: 72, fixed: 'right', slotName: 'operation' },
];

const currentInvoice = computed(() => detailState.detail.invoice || ({} as InvoiceRecord));
const invoicePayments = computed(() => detailState.detail.payments || []);
const invoiceItems = computed(() => {
  const sceneItems = currentInvoice.value.scene?.items;
  if (Array.isArray(sceneItems)) return sceneItems as Record<string, unknown>[];
  return detailState.detail.items || [];
});
const invoiceLogs = computed(() => detailState.detail.logs || []);

async function openDetail(row: RechargeRecord) {
  const invoiceId = row.invoice_id;
  detailState.visible = true;
  detailState.currentId = Number(invoiceId || 0);
  detailState.detail = {
    invoice: normalizeRechargeInvoice(row),
    payments: [row.payment || paymentRecord(row)],
    items: [],
    logs: [],
  };
  if (invoiceId) await reloadDetail();
}

function normalizeRechargeInvoice(row: RechargeRecord): InvoiceRecord {
  const invoice = toRecord(row.invoice);
  return {
    ...(invoice as InvoiceRecord),
    id: row.invoice_id as string | number | undefined,
    invoice_no: row.invoice_no,
    type: String(invoice.type || 'recharge'),
    user: row.user,
    amount: row.amount,
    paid_amount: row.paid_amount,
    status: row.status,
    paid_at: row.paid_at,
    created_at: row.created_at,
  };
}

function paymentRecord(row: RechargeRecord): Record<string, unknown> {
  return {
    id: row.id,
    payment_no: row.payment_no,
    gateway: row.gateway,
    gateway_label: row.gateway_label,
    plugin_name: row.plugin_name,
    channel_name: row.channel_name,
    trade_no: row.trade_no,
    amount: row.amount,
    status: row.status,
    paid_at: row.paid_at,
    created_at: row.created_at,
    invoice_id: row.invoice_id,
    invoice_no: row.invoice_no,
  };
}

function handleMobileAction(value: unknown, row: RechargeRecord) {
  if (value === 'detail') openDetail(row);
}

function mobileActionOptions() {
  return [{ label: '详情', value: 'detail' }];
}

function rechargePluginName(row: RechargeRecord) {
  return row.plugin_name || toRecord(row.payment).plugin_name || '';
}

function rechargeChannelName(row: RechargeRecord) {
  return (
    row.channel_name ||
    toRecord(row.payment).channel_name ||
    row.gateway_label ||
    toRecord(row.payment).gateway_label ||
    row.gateway ||
    toRecord(row.payment).gateway ||
    ''
  );
}

function rechargeMobileRows(row: RechargeRecord) {
  const invoiceNo = row.invoice_no || toRecord(row.invoice).invoice_no;
  return [
    { label: '用户', value: userName(row.user) },
    { label: '插件名称', value: fieldValue(rechargePluginName(row)) },
    { label: '支付渠道', value: fieldValue(rechargeChannelName(row)) },
    { label: '到账', value: formatMoney(row.paid_amount), strong: true },
    { label: '账单', value: fieldValue(invoiceNo), show: Boolean(invoiceNo) },
    { label: '三方单', value: fieldValue(row.trade_no), show: Boolean(row.trade_no) },
    { label: '创建时间', value: formatDateTime(row.created_at) },
    { label: '结束时间', value: formatFinishTime(row.finished_at) },
  ];
}

function userName(user: unknown) {
  const record = toRecord(user);
  return fieldValue(record.nickname || record.display_name || record.email);
}

function paymentSummary(payment: unknown) {
  const record = toRecord(payment);
  const pluginName = record.plugin_name;
  const channelName = record.channel_name || record.gateway_label || record.gateway;
  return fieldValue([pluginName, channelName, record.trade_no].filter(Boolean).join(' '));
}

function invoiceStatusLabel(status: unknown) {
  return statusLabelMap[String(status ?? '')] || fieldValue(status);
}

function invoiceStatusTheme(status: unknown) {
  const value = statusTypeMap[String(status ?? '')] || 'default';
  return value === 'info' ? 'default' : value;
}
</script>
