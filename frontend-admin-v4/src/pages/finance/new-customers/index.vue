<template>
  <page-container class="finance-new-customers-page">
    <!-- 周期汇总指标卡：与列表卡同级，避免卡片套卡片 -->
    <div v-if="summaryMetrics.length" class="report-metrics-grid">
      <stat-card v-for="metric in summaryMetrics" :key="metric.label" :label="metric.label" :formatted="metric.value" />
    </div>

    <list-page-layout :mobile-view="isMobile ? 'card' : undefined">
      <template #filter>
        <a-range-picker
          v-model="dateRange"
          format="YYYY-MM-DD"
          value-format="YYYY-MM-DD"
          allow-clear
          style="width: 260px"
          @change="loadData"
        />
      </template>
      <template #filter-actions>
        <a-button size="small" @click="resetCurrentMonth">本月</a-button>
        <a-button size="small" @click="resetLastMonth">上月</a-button>
        <a-button size="small" @click="resetLast30Days">近30天</a-button>
      </template>

      <!-- 列表展示：桌面端表格 / 移动端卡片 -->
      <div v-if="!isMobile" class="table-scroll">
        <a-table
          row-key="date"
          :data="dailyList"
          :columns="columns"
          :loading="loading"
          :pagination="false"
          aria-label="每日新增客户列表"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : '暂无数据'" />
          </template>
        </a-table>
      </div>

      <div v-else class="mobile-daily-list">
        <a-spin :loading="loading" style="width: 100%">
          <div v-if="dailyList.length" class="mobile-daily-stack">
            <div v-for="row in dailyList" :key="row.date" class="mobile-daily-item">
              <div class="mobile-daily-item__head">
                <strong>{{ row.date }}</strong>
                <a-tag color="arcoblue">新客：{{ row.new_customers || 0 }}</a-tag>
              </div>
              <div class="mobile-daily-grid">
                <div>
                  <span>新订单</span><strong>{{ row.new_orders || 0 }}</strong>
                </div>
                <div>
                  <span>已支付</span><strong>{{ row.completed_orders || 0 }}</strong>
                </div>
                <div>
                  <span>新工单</span><strong>{{ row.new_tickets || 0 }}</strong>
                </div>
                <div>
                  <span>工单回复</span><strong>{{ row.ticket_replies || 0 }}</strong>
                </div>
                <div>
                  <span>取消请求</span><strong>{{ row.cancel_requests || 0 }}</strong>
                </div>
              </div>
            </div>
          </div>
          <a-empty v-else description="暂无新客户日报数据" />
        </a-spin>
      </div>
    </list-page-layout>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { computed, onMounted, ref } from 'vue';

import type { NewCustomerDailyRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import StatCard from '@/components/layout/StatCard.vue';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { errorMessage } from '@/utils/userMessage';

defineOptions({
  name: 'AdminFinanceNewCustomers',
});

const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const loading = ref(false);
const dailyList = ref<NewCustomerDailyRecord[]>([]);
const summaryData = ref<Record<string, number | string>>({});
const dateRange = ref<string[]>(currentMonthRange());

const columns: TableColumnData[] = [
  { dataIndex: 'date', title: '日期', width: 130 },
  { dataIndex: 'new_customers', title: '新增客户', width: 110, align: 'right' },
  { dataIndex: 'new_orders', title: '新订单', width: 100, align: 'right' },
  { dataIndex: 'completed_orders', title: '已支付', width: 100, align: 'right' },
  { dataIndex: 'new_tickets', title: '新建工单', width: 110, align: 'right' },
  { dataIndex: 'ticket_replies', title: '回复工单', width: 110, align: 'right' },
  { dataIndex: 'cancel_requests', title: '取消请求', width: 110, align: 'right' },
];

const summaryMetrics = computed(() => {
  const sum = summaryData.value;
  if (!sum || Object.keys(sum).length === 0) return [];
  return [
    { label: '新增客户', value: String(sum.new_customers || 0) },
    { label: '新下单', value: String(sum.new_orders || 0) },
    { label: '已完成订单', value: String(sum.completed_orders || 0) },
    { label: '新建工单', value: String(sum.new_tickets || 0) },
    { label: '工单回复', value: String(sum.ticket_replies || 0) },
    { label: '取消请求', value: String(sum.cancel_requests || 0) },
  ];
});

// 请求竞态防护：日期快捷键可连续点击，旧响应不得覆盖新数据
let loadRequestSeq = 0;

async function loadData() {
  if (!dateRange.value || dateRange.value.length !== 2 || !dateRange.value[0] || !dateRange.value[1]) {
    Message.warning('请选择完整的日期范围');
    return;
  }

  const currentSeq = ++loadRequestSeq;
  loading.value = true;
  try {
    const response = await adminApi.financeMenu.newCustomerDailySummary({
      start_date: dateRange.value[0],
      end_date: dateRange.value[1],
    });
    if (currentSeq !== loadRequestSeq) return;
    dailyList.value = response.list || [];
    summaryData.value = (response.summary as Record<string, number | string>) || {};
  } catch (error) {
    if (currentSeq !== loadRequestSeq) return;
    Message.error(errorMessage(error, '加载新客户日报失败'));
  } finally {
    if (currentSeq === loadRequestSeq) loading.value = false;
  }
}

function resetCurrentMonth() {
  dateRange.value = currentMonthRange();
  void loadData();
}

function resetLastMonth() {
  dateRange.value = lastMonthRange();
  void loadData();
}

function resetLast30Days() {
  const end = new Date();
  const start = new Date();
  start.setDate(end.getDate() - 30);
  dateRange.value = [formatDate(start), formatDate(end)];
  void loadData();
}

function currentMonthRange(): [string, string] {
  const now = new Date();
  const start = new Date(now.getFullYear(), now.getMonth(), 1);
  const end = new Date(now.getFullYear(), now.getMonth() + 1, 0);
  return [formatDate(start), formatDate(end)];
}

function lastMonthRange(): [string, string] {
  const now = new Date();
  const start = new Date(now.getFullYear(), now.getMonth() - 1, 1);
  const end = new Date(now.getFullYear(), now.getMonth(), 0);
  return [formatDate(start), formatDate(end)];
}

function formatDate(date: Date): string {
  return `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')}`;
}

onMounted(() => {
  void loadData();
});
</script>
