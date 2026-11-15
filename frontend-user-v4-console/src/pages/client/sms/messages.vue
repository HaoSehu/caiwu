<template>
  <section class="sms-messages">
    <header class="sms-messages__head">
      <div>
        <h1 class="sms-messages__title">发送记录</h1>
        <p class="sms-messages__desc">计费条数与扣包条数分开：被防刷拦截的号码不计费，也不扣资源包。</p>
      </div>
      <t-button variant="outline" @click="router.push('/client/sms')">返回概览</t-button>
    </header>

    <div class="sms-filters">
      <t-select
        v-model="filters.status"
        class="sms-filters__status"
        :options="statusOptions"
        placeholder="全部状态"
        clearable
        @change="reload"
      />
      <t-input v-model="filters.message_id" class="sms-filters__batch" placeholder="批次号" clearable @enter="reload" />
      <t-input
        v-model="filters.recipient"
        class="sms-filters__recipient"
        placeholder="号码（支持部分）"
        clearable
        @enter="reload"
      />
      <t-button theme="primary" variant="outline" @click="reload">查询</t-button>
      <t-button v-if="hasActiveFilters" variant="text" @click="resetFilters">重置</t-button>
    </div>

    <data-state
      :loading="loading"
      :error="!loading && Boolean(error)"
      :error-text="error"
      :empty="!loading && !error && rows.length === 0"
      description="暂无发送记录"
      @retry="reload"
    >
      <table class="sms-table" aria-label="短信发送记录">
        <thead>
          <tr>
            <th scope="col">发送时间</th>
            <th scope="col">签名</th>
            <th scope="col">总数</th>
            <th scope="col">成功</th>
            <th scope="col">失败</th>
            <th scope="col">拦截</th>
            <th scope="col">计费条数</th>
            <th scope="col">余额成本</th>
            <th scope="col">状态</th>
            <th scope="col">操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in rows" :key="row.message_id">
            <td>{{ row.created_at || '--' }}</td>
            <td>{{ row.signature_name || '--' }}</td>
            <td>{{ row.total }}</td>
            <td>{{ row.success }}</td>
            <td>{{ row.failed }}</td>
            <td>{{ row.blocked }}</td>
            <td>{{ row.billable_count }}</td>
            <td>{{ row.balance_cost }}</td>
            <td>
              <t-tag :theme="statusTheme(row.status)" variant="light" size="small">{{ row.status_label }}</t-tag>
            </td>
            <td>
              <t-button variant="text" size="small" @click="openDetail(row.message_id)">详情</t-button>
            </td>
          </tr>
        </tbody>
      </table>

      <div class="sms-pager">
        <span>共 {{ total }} 条</span>
        <t-button variant="outline" size="small" :disabled="page <= 1" @click="load(page - 1)">上一页</t-button>
        <span>第 {{ page }} 页</span>
        <t-button variant="outline" size="small" :disabled="rows.length < pageSize" @click="load(page + 1)"
          >下一页</t-button
        >
      </div>
    </data-state>

    <!-- 详情抽屉：号码明细 + 失败原因汇总 -->
    <t-drawer v-model:visible="detailVisible" size="45rem" header="发送详情" :footer="false">
      <data-state
        :loading="detailLoading"
        :error="!detailLoading && Boolean(detailError)"
        :error-text="detailError"
        :empty="!detailLoading && !detailError && !detail"
        description="未找到批次详情"
        @retry="reloadDetail"
      >
        <template v-if="detail">
          <dl class="sms-kv">
            <div>
              <dt>批次号</dt>
              <dd class="sms-code">{{ detail.message.message_id }}</dd>
            </div>
            <div>
              <dt>状态</dt>
              <dd>{{ detail.message.status_label }}</dd>
            </div>
            <div>
              <dt>计费条数</dt>
              <dd>{{ detail.message.billable_count }}</dd>
            </div>
            <div>
              <dt>余额成本</dt>
              <dd>{{ detail.message.balance_cost }}</dd>
            </div>
          </dl>

          <h3 class="sms-subtitle">失败与拦截原因</h3>
          <table v-if="detail.reasons.length > 0" class="sms-table">
            <thead>
              <tr>
                <th scope="col">原因</th>
                <th scope="col">数量</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="(reason, index) in detail.reasons" :key="index">
                <td>{{ reason.label || reason.reason_text || reason.code || '--' }}</td>
                <td>{{ reason.count ?? 0 }}</td>
              </tr>
            </tbody>
          </table>
          <p v-else class="sms-hint">本批次没有失败或被拦截的号码。</p>

          <h3 class="sms-subtitle">号码明细</h3>
          <table class="sms-table">
            <thead>
              <tr>
                <th scope="col">序号</th>
                <th scope="col">号码</th>
                <th scope="col">状态</th>
                <th scope="col">原因</th>
                <th scope="col">计费</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="item in recipients" :key="item.seq">
                <td>{{ item.seq }}</td>
                <td>{{ item.recipient }}</td>
                <td>{{ item.status }}</td>
                <td>{{ item.reason_text || '--' }}</td>
                <td>{{ item.billable_count }}</td>
              </tr>
            </tbody>
          </table>
          <div class="sms-pager">
            <t-button
              variant="outline"
              size="small"
              :disabled="recipientPage <= 1"
              @click="loadRecipients(recipientPage - 1)"
            >
              上一页
            </t-button>
            <span>第 {{ recipientPage }} 页</span>
            <t-button
              variant="outline"
              size="small"
              :disabled="recipients.length < 20"
              @click="loadRecipients(recipientPage + 1)"
            >
              下一页
            </t-button>
          </div>
        </template>
      </data-state>
    </t-drawer>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { computed, onMounted, reactive, ref } from 'vue';
import { useRouter } from 'vue-router';

import smsApi from '@/api/domains/sms';
import type { SmsMessageDetailPayload, SmsMessageRecipientRecord, SmsMessageRecord } from '@/types/sms';

const router = useRouter();

const statusOptions = [
  { label: '全部状态', value: '' },
  { label: '发送中', value: 'pending' },
  { label: '部分成功', value: 'partial' },
  { label: '成功', value: 'success' },
  { label: '失败', value: 'failed' },
  { label: '已拦截', value: 'blocked' },
  { label: '未知', value: 'unknown' },
];

const filters = reactive({ status: '', message_id: '', recipient: '' });
const hasActiveFilters = computed(
  () => Boolean(filters.status) || Boolean(filters.message_id.trim()) || Boolean(filters.recipient.trim()),
);
const rows = ref<SmsMessageRecord[]>([]);
const total = ref(0);
const page = ref(1);
const pageSize = 20;
const loading = ref(false);
const error = ref('');

function queryParams(): Record<string, unknown> {
  const params: Record<string, unknown> = { page: page.value, page_size: pageSize };

  if (filters.status) params.status = filters.status;
  if (filters.message_id.trim()) params.message_id = filters.message_id.trim();
  if (filters.recipient.trim()) params.recipient = filters.recipient.trim();

  return params;
}

async function load(nextPage = 1): Promise<void> {
  page.value = nextPage;
  loading.value = true;
  error.value = '';
  try {
    const res = await smsApi.messages(queryParams());
    rows.value = Array.isArray(res.data?.list) ? res.data.list : [];
    total.value = Number(res.data?.total ?? 0);
  } catch (err) {
    error.value = String((err as Error)?.message || '加载发送记录失败');
    rows.value = [];
    total.value = 0;
  } finally {
    loading.value = false;
  }
}

function reload(): void {
  void load(1);
}

function resetFilters(): void {
  filters.status = '';
  filters.message_id = '';
  filters.recipient = '';
  reload();
}

const detailVisible = ref(false);
const detailLoading = ref(false);
const detailError = ref('');
const detail = ref<SmsMessageDetailPayload | null>(null);
const recipients = ref<SmsMessageRecipientRecord[]>([]);
const recipientPage = ref(1);
const currentMessageId = ref('');

async function openDetail(messageId: string): Promise<void> {
  currentMessageId.value = messageId;
  detailVisible.value = true;
  await reloadDetail();
}

async function reloadDetail(): Promise<void> {
  if (!currentMessageId.value) return;

  detailLoading.value = true;
  detailError.value = '';
  try {
    const res = await smsApi.messageDetail(currentMessageId.value);
    detail.value = res.data ?? null;
    await loadRecipients(1);
  } catch (err) {
    detailError.value = String((err as Error)?.message || '加载批次详情失败');
    detail.value = null;
    recipients.value = [];
  } finally {
    detailLoading.value = false;
  }
}

async function loadRecipients(nextPage: number): Promise<void> {
  if (!currentMessageId.value) return;

  recipientPage.value = nextPage;
  try {
    const res = await smsApi.messageRecipients(currentMessageId.value, { page: nextPage, page_size: 20 });
    recipients.value = Array.isArray(res.data?.list) ? res.data.list : [];
  } catch {
    recipients.value = [];
  }
}

function statusTheme(status: string): 'success' | 'warning' | 'danger' | 'default' {
  if (status === 'success') return 'success';
  if (status === 'partial' || status === 'blocked') return 'warning';
  if (status === 'failed') return 'danger';

  return 'default';
}

onMounted(() => {
  void load(1);
});
</script>
<style scoped lang="less">
.sms-messages {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
}

.sms-messages__head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--td-comp-margin-m) var(--td-comp-margin-l);
}

.sms-messages__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-messages__desc {
  margin: var(--td-comp-margin-xxs) 0 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

.sms-filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--td-comp-margin-s);

  // TDesign 把 class 挂在 .t-select__wrap / .t-input__wrap 这种根节点上，
  // 写 .t-select / .t-input 只会命中内层节点，宽度不生效（整行铺满的根因）。
  &__status {
    width: 10rem;
  }

  &__batch {
    width: 15rem;
  }

  &__recipient {
    width: 12rem;
  }
}

.sms-table {
  width: 100%;
  border-collapse: collapse;
  font-size: var(--td-font-size-body-small);

  th,
  td {
    padding: var(--td-comp-margin-s) var(--td-comp-margin-s);
    border-bottom: thin solid var(--td-component-stroke);
    text-align: left;
  }

  th {
    color: var(--td-text-color-secondary);
    font-weight: 500;
  }

  td {
    font-variant-numeric: tabular-nums;
  }
}

.sms-code {
  font-family: var(--td-font-family-monospace, monospace);
  font-size: var(--td-font-size-body-small);
}

.sms-kv {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: var(--td-comp-margin-m) var(--td-comp-margin-l);
  margin: 0 0 var(--td-comp-margin-l);

  dt {
    color: var(--td-text-color-secondary);
    font-size: var(--td-font-size-body-small);
  }

  dd {
    margin: 0.25rem 0 0;
    font-weight: 600;
  }
}

.sms-subtitle {
  margin: var(--td-comp-margin-l) 0 0.5rem;
  font-size: var(--td-font-size-body-medium);
  font-weight: 600;
}

.sms-hint {
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

.sms-pager {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-m);
  justify-content: flex-end;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

@media (max-width: @screen-mobile-max) {
  .sms-filters {
    &__status,
    &__batch,
    &__recipient {
      width: 100%;
    }
  }

  .sms-table {
    display: block;
    overflow-x: auto;
    white-space: nowrap;
  }
}
</style>
