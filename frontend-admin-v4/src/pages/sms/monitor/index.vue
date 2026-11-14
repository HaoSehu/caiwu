<template>
  <page-container>
    <a-card :bordered="false" class="sms-monitor">
      <template #title>
        <a-space size="medium">
          <span>短信监控</span>
          <a-radio-group v-model="range" type="button" size="small" @change="loadAll">
            <a-radio value="7">近 7 天</a-radio>
            <a-radio value="30">近 30 天</a-radio>
            <a-radio value="90">近 90 天</a-radio>
          </a-radio-group>
        </a-space>
      </template>
      <template #extra>
        <a-button size="small" :loading="loading" @click="loadAll">刷新</a-button>
      </template>

      <a-spin :loading="loading">
        <data-state v-if="!loading && error" :loading="false" :error="true" :error-text="error" @retry="loadAll" />
        <template v-else-if="overview">
          <dl class="sms-metrics">
            <div>
              <dt>发送总量</dt>
              <dd>{{ overview.totals.sent }}</dd>
            </div>
            <div>
              <dt>成功率</dt>
              <dd class="is-good">{{ percent(overview.rates.success_rate) }}</dd>
            </div>
            <div>
              <dt>失败率</dt>
              <dd>{{ percent(overview.rates.failure_rate) }}</dd>
            </div>
            <div>
              <dt>拦截率</dt>
              <dd :class="overview.rates.block_rate > 0.1 ? 'is-warn' : ''">
                {{ percent(overview.rates.block_rate) }}
              </dd>
            </div>
            <div>
              <dt>活跃租户</dt>
              <dd>{{ overview.active_tenants }}</dd>
            </div>
            <div>
              <dt>异常事件</dt>
              <dd :class="overview.anomaly_events > 0 ? 'is-warn' : ''">{{ overview.anomaly_events }}</dd>
            </div>
          </dl>

          <h3 class="sms-subtitle">发送趋势</h3>
          <a-table
            row-key="bucket"
            size="small"
            :data="trends"
            :columns="trendColumns"
            :pagination="false"
            :scroll="{ x: 720 }"
          />

          <h3 class="sms-subtitle">跨租户发送记录</h3>
          <a-table
            row-key="message_id"
            size="small"
            :data="messages"
            :columns="messageColumns"
            :loading="messagesLoading"
            :pagination="{ current: page, pageSize: 20, total: messageTotal, showTotal: true }"
            :scroll="{ x: 1100 }"
            @page-change="onPageChange"
          >
            <template #msgStatus="{ record }">
              <a-tag :color="statusColor(record.status)" size="small">{{ record.status_label }}</a-tag>
            </template>
            <template #msgOps="{ record }">
              <a-button type="text" size="mini" @click="openDetail(record.message_id)">详情</a-button>
            </template>
          </a-table>
        </template>
      </a-spin>
    </a-card>

    <a-drawer v-model:visible="detailVisible" :width="isMobile ? '100%' : 640" title="批次详情" :footer="false">
      <a-spin :loading="detailLoading">
        <template v-if="detail">
          <a-descriptions :column="1" bordered size="small">
            <a-descriptions-item label="批次号">{{ detail.message?.message_id }}</a-descriptions-item>
            <a-descriptions-item label="租户">用户 #{{ detail.user_id }}</a-descriptions-item>
            <a-descriptions-item label="状态">{{ detail.message?.status_label }}</a-descriptions-item>
            <a-descriptions-item label="计费条数">{{ detail.billing?.billable_count }}</a-descriptions-item>
            <a-descriptions-item label="扣包条数">{{ detail.billing?.package_consumed }}</a-descriptions-item>
            <a-descriptions-item label="余额成本">{{ detail.message?.balance_cost }}</a-descriptions-item>
            <a-descriptions-item label="结算状态">{{ detail.billing?.settlement_status }}</a-descriptions-item>
            <a-descriptions-item label="上游消息 ID">
              {{ detail.provider?.provider_message_id || '--' }}
            </a-descriptions-item>
          </a-descriptions>

          <h3 class="sms-subtitle">失败与拦截原因</h3>
          <a-table
            row-key="code"
            size="small"
            :data="detail.reasons || []"
            :columns="reasonColumns"
            :pagination="false"
          />
        </template>
      </a-spin>
    </a-drawer>
  </page-container>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { onMounted, ref } from 'vue';

import type { SmsMonitorMessageRecord, SmsMonitorOverview, SmsMonitorTrendRow } from '@/api/admin/sms';
import { smsApi } from '@/api/admin/sms';
import DataState from '@/components/data-state/index.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminSmsMonitor' });

const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const loading = ref(false);
const messagesLoading = ref(false);
const error = ref('');
const range = ref('30');

const overview = ref<SmsMonitorOverview | null>(null);
const trends = ref<SmsMonitorTrendRow[]>([]);
const messages = ref<SmsMonitorMessageRecord[]>([]);
const messageTotal = ref(0);
const page = ref(1);

const trendColumns: TableColumnData[] = [
  { title: '时间', dataIndex: 'bucket', width: 180 },
  { title: '发送', dataIndex: 'sent', width: 100 },
  { title: '成功', dataIndex: 'success', width: 100 },
  { title: '失败', dataIndex: 'failed', width: 100 },
  { title: '拦截', dataIndex: 'blocked', width: 100 },
  { title: '成功率', dataIndex: 'success_rate', width: 110 },
  { title: '拦截率', dataIndex: 'block_rate', width: 110 },
];

const messageColumns: TableColumnData[] = [
  { title: '发送时间', dataIndex: 'created_at', width: 170 },
  { title: '批次号', dataIndex: 'message_id', width: 180 },
  { title: '签名', dataIndex: 'signature_name', width: 120 },
  { title: '总数', dataIndex: 'total', width: 80 },
  { title: '成功', dataIndex: 'success', width: 80 },
  { title: '失败', dataIndex: 'failed', width: 80 },
  { title: '拦截', dataIndex: 'blocked', width: 80 },
  { title: '计费条数', dataIndex: 'billable_count', width: 100 },
  { title: '状态', slotName: 'msgStatus', width: 110 },
  { title: '操作', slotName: 'msgOps', width: 90, fixed: 'right' },
];

const reasonColumns: TableColumnData[] = [
  { title: '原因', dataIndex: 'label' },
  { title: '数量', dataIndex: 'count', width: 100 },
];

function percent(rate: number): string {
  return `${(Number(rate || 0) * 100).toFixed(2)}%`;
}

function statusColor(status: string): string {
  if (status === 'success') return 'green';
  if (status === 'failed') return 'red';
  if (status === 'partial' || status === 'blocked') return 'orange';

  return 'gray';
}

function dateRange(): Record<string, string> {
  const days = Number(range.value);
  const end = new Date();
  const start = new Date(end.getTime() - (days - 1) * 86400000);
  const fmt = (d: Date) => d.toISOString().slice(0, 10);

  return { start_date: fmt(start), end_date: fmt(end) };
}

async function loadAll(): Promise<void> {
  loading.value = true;
  error.value = '';
  try {
    const params = dateRange();
    const [ov, tr] = await Promise.all([
      smsApi.monitorOverview(params),
      smsApi.monitorTrends({ ...params, granularity: 'day' }),
    ]);
    overview.value = ov ?? null;
    trends.value = Array.isArray(tr?.list) ? tr.list : [];
    await loadMessages(1);
  } catch (err) {
    error.value = errorMessage(err, '加载短信监控失败');
    overview.value = null;
    trends.value = [];
    messages.value = [];
  } finally {
    loading.value = false;
  }
}

async function loadMessages(next: number): Promise<void> {
  page.value = next;
  messagesLoading.value = true;
  try {
    const res = await smsApi.monitorMessages({ ...dateRange(), page: next, page_size: 20 });
    messages.value = Array.isArray(res?.list) ? res.list : [];
    messageTotal.value = Number(res?.total ?? 0);
  } catch (err) {
    Message.error(errorMessage(err, '加载发送记录失败'));
    messages.value = [];
    messageTotal.value = 0;
  } finally {
    messagesLoading.value = false;
  }
}

function onPageChange(next: number): void {
  void loadMessages(next);
}

const detailVisible = ref(false);
const detailLoading = ref(false);
const detail = ref<Record<string, any> | null>(null);

async function openDetail(messageId: string): Promise<void> {
  detailVisible.value = true;
  detailLoading.value = true;
  detail.value = null;
  try {
    const res = await smsApi.monitorMessageDetail(messageId);
    detail.value = (res ?? null) as Record<string, any> | null;
  } catch (err) {
    Message.error(errorMessage(err, '加载批次详情失败'));
    detailVisible.value = false;
  } finally {
    detailLoading.value = false;
  }
}

onMounted(() => {
  void loadAll();
});
</script>
<style scoped lang="less">
.sms-monitor {
  :deep(.arco-card-header) {
    padding-bottom: 0;
  }
}

.sms-metrics {
  display: grid;
  grid-template-columns: repeat(6, minmax(0, 1fr));
  gap: 1px;
  margin: 0 0 8px;
  padding: 16px 0;
  border-top: 1px solid var(--color-border-2);
  border-bottom: 1px solid var(--color-border-2);
  background: var(--color-border-2);

  div {
    display: flex;
    padding: 0 16px;
    flex-direction: column;
    gap: 6px;
    background: var(--color-bg-2);
  }

  dt {
    color: var(--color-text-3);
    font-size: 12px;
  }

  dd {
    margin: 0;
    font-size: 22px;
    font-weight: 600;
    font-variant-numeric: tabular-nums;
  }

  .is-good {
    color: rgb(var(--success-6));
  }

  .is-warn {
    color: rgb(var(--warning-6));
  }
}

.sms-subtitle {
  margin: 20px 0 10px;
  font-size: 14px;
  font-weight: 600;
}

@media (max-width: 991px) {
  .sms-metrics {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
</style>
