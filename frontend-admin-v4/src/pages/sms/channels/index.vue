<template>
  <page-container>
    <list-page-layout
      :mobile-view="isMobile ? 'card' : undefined"
      :loading="loading"
      :empty="!loading && !error && list.length === 0"
      :error="!loading && Boolean(error)"
      :error-text="error"
      empty-text="暂无短信通道"
      @retry="loadList"
    >
      <template #filter>
        <a-form-item field="provider_key" label="上游">
          <a-input
            v-model="filters.provider_key"
            class="sms-filter__keyword"
            placeholder="provider_key"
            allow-clear
            @press-enter="search"
          />
        </a-form-item>
        <a-form-item field="status" label="状态">
          <a-select v-model="filters.status" class="sms-filter__select" placeholder="全部" allow-clear>
            <a-option value="1">启用</a-option>
            <a-option value="0">停用</a-option>
          </a-select>
        </a-form-item>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="search">查询</a-button>
        <a-button @click="reset">重置</a-button>
      </template>

      <template #toolbar-right>
        <a-button type="primary" @click="openCreate">新增通道</a-button>
      </template>

      <a-table
        row-key="id"
        :data="list"
        :columns="columns"
        :loading="loading"
        :pagination="{
          current: page,
          pageSize,
          total,
          showTotal: true,
          showJumper: true,
          showPageSize: true,
          pageSizeOptions: PAGE_SIZE_OPTIONS,
        }"
        :scroll="{ x: 1100 }"
        @page-change="onPageChange"
        @page-size-change="onPageSizeChange"
      >
        <template #channel="{ record }">
          <div class="sms-cell">
            <strong>{{ record.name }}</strong>
            <span>{{ record.code }}</span>
          </div>
        </template>
        <template #provider="{ record }">
          <div class="sms-cell">
            <strong>{{ record.provider_key }}</strong>
            <span>通道 ID {{ record.provider_channel_id }}</span>
          </div>
        </template>
        <template #cost="{ record }">
          <span class="sms-num">{{ formatCents(record.price_cents_per_segment) }}</span>
          <span class="sms-sub">/ 段</span>
        </template>
        <template #routing="{ record }">
          <div class="sms-cell">
            <span>优先级 {{ record.priority }}</span>
            <span>权重 {{ record.weight }}</span>
            <span>日上限 {{ record.daily_cap || '不限' }}</span>
          </div>
        </template>
        <template #status="{ record }">
          <a-tag :color="record.status ? 'green' : 'gray'" size="small">
            {{ record.status ? '启用' : '停用' }}
          </a-tag>
        </template>
        <template #operations="{ record }">
          <a-space size="mini">
            <a-button type="text" size="mini" @click="openEdit(record)">编辑</a-button>
            <a-button type="text" size="mini" @click="openTest(record)">测试</a-button>
            <a-button v-if="record.status" type="text" size="mini" status="danger" @click="disable(record)">
              停用
            </a-button>
            <a-button v-else type="text" size="mini" @click="enable(record)">启用</a-button>
          </a-space>
        </template>
      </a-table>
    </list-page-layout>

    <a-modal
      v-model:visible="dialogVisible"
      :title="editing ? '编辑通道' : '新增通道'"
      :ok-loading="submitting"
      :on-before-ok="submit"
    >
      <a-form ref="formRef" :model="form" :rules="rules" layout="vertical">
        <a-form-item field="name" label="名称" required>
          <a-input v-model="form.name" placeholder="如：MC云主通道" />
        </a-form-item>
        <a-form-item
          field="provider_key"
          label="上游 provider_key"
          required
          extra="必须能被 SmsUpstreamResolver 解析；填错时保存会被后端拒绝"
        >
          <a-input v-model="form.provider_key" placeholder="如 mcloud" :disabled="Boolean(editing)" />
        </a-form-item>
        <a-form-item field="provider_channel_id" label="上游通道 ID">
          <a-input-number v-model="form.provider_channel_id" :min="0" style="width: 100%" />
        </a-form-item>
        <a-form-item field="price_cents_per_segment" label="成本单价（分/段）">
          <a-input-number v-model="form.price_cents_per_segment" :min="0" style="width: 100%" />
        </a-form-item>
        <a-form-item field="priority" label="优先级" extra="数值越小越优先">
          <a-input-number v-model="form.priority" :min="0" :max="65535" style="width: 100%" />
        </a-form-item>
        <a-form-item field="weight" label="权重" extra="同优先级内按权重分配">
          <a-input-number v-model="form.weight" :min="1" :max="65535" style="width: 100%" />
        </a-form-item>
        <a-form-item field="daily_cap" label="日发送上限" extra="0 表示不限">
          <a-input-number v-model="form.daily_cap" :min="0" style="width: 100%" />
        </a-form-item>
        <a-form-item field="status" label="启用">
          <a-switch v-model="form.status" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal v-model:visible="testVisible" title="通道测试发送" :ok-loading="testing" :on-before-ok="submitTest">
      <a-form :model="{}" layout="vertical">
        <a-form-item label="测试号码" required extra="测试发送不写售卖批次、不计费">
          <a-input v-model="testPhone" placeholder="13800000000" />
        </a-form-item>
        <a-form-item
          label="上游短信签名"
          required
          extra="填写该上游已审核通过的签名名称（不含【】）；插件不保存默认签名"
        >
          <a-input v-model="testSignature" placeholder="创欧云" />
        </a-form-item>
      </a-form>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import type { FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { onMounted, reactive, ref } from 'vue';

import type { SmsChannelRecord } from '@/api/admin/sms';
import { smsApi } from '@/api/admin/sms';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import { PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminSmsChannels' });

const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const list = ref<SmsChannelRecord[]>([]);
const loading = ref(false);
const error = ref('');
const page = ref(1);
const pageSize = ref(20);
const total = ref(0);
const filters = reactive({ provider_key: '', status: '' });

const columns: TableColumnData[] = [
  { title: '通道', slotName: 'channel', width: 200 },
  { title: '上游', slotName: 'provider', width: 180 },
  { title: '成本', slotName: 'cost', width: 120 },
  { title: '路由', slotName: 'routing', width: 200 },
  { title: '状态', slotName: 'status', width: 90 },
  { title: '最后健康检查', dataIndex: 'last_health_at', width: 170 },
  { title: '操作', slotName: 'operations', width: 210, fixed: 'right' },
];

function formatCents(cents: number): string {
  return `¥${((Number(cents) || 0) / 100).toFixed(2)}`;
}

async function loadList(): Promise<void> {
  loading.value = true;
  error.value = '';
  try {
    const params: Record<string, unknown> = { page: page.value, page_size: pageSize.value };
    if (filters.provider_key.trim()) params.provider_key = filters.provider_key.trim();
    if (filters.status !== '') params.status = filters.status === '1';

    const res = await smsApi.channels(params);
    list.value = Array.isArray(res?.list) ? res.list : [];
    total.value = Number(res?.total ?? 0);
  } catch (err) {
    error.value = errorMessage(err, '加载通道列表失败');
    list.value = [];
    total.value = 0;
  } finally {
    loading.value = false;
  }
}

function search(): void {
  page.value = 1;
  void loadList();
}

function reset(): void {
  filters.provider_key = '';
  filters.status = '';
  search();
}

function onPageChange(next: number): void {
  page.value = next;
  void loadList();
}

function onPageSizeChange(next: number): void {
  pageSize.value = next;
  page.value = 1;
  void loadList();
}

const dialogVisible = ref(false);
const submitting = ref(false);
const editing = ref<SmsChannelRecord | null>(null);
const formRef = ref<FormInstance>();
const form = reactive({
  name: '',
  provider_key: '',
  provider_channel_id: 0,
  price_cents_per_segment: 0,
  priority: 100,
  weight: 100,
  daily_cap: 0,
  status: true,
});

const rules = {
  name: [{ required: true, message: '请填写通道名称' }],
  provider_key: [{ required: true, message: '请填写上游 provider_key' }],
};

function openCreate(): void {
  editing.value = null;
  Object.assign(form, {
    name: '',
    provider_key: '',
    provider_channel_id: 0,
    price_cents_per_segment: 0,
    priority: 100,
    weight: 100,
    daily_cap: 0,
    status: true,
  });
  dialogVisible.value = true;
}

function openEdit(record: SmsChannelRecord): void {
  editing.value = record;
  Object.assign(form, {
    name: record.name,
    provider_key: record.provider_key,
    provider_channel_id: record.provider_channel_id,
    price_cents_per_segment: record.price_cents_per_segment,
    priority: record.priority,
    weight: record.weight,
    daily_cap: record.daily_cap,
    status: record.status,
  });
  dialogVisible.value = true;
}

async function submit(): Promise<boolean> {
  const invalid = await formRef.value?.validate();
  if (invalid) return false;

  submitting.value = true;
  try {
    const payload = { ...form };
    if (editing.value) {
      await smsApi.updateChannel(editing.value.id, payload);
      Message.success('通道已更新');
    } else {
      await smsApi.createChannel(payload);
      Message.success('通道已创建');
    }
    await loadList();
    return true;
  } catch (err) {
    Message.error(errorMessage(err, '保存通道失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}

async function disable(record: SmsChannelRecord): Promise<void> {
  try {
    await smsApi.disableChannel(record.id, { reason: '运营手动停用' });
    Message.success('通道已停用');
    await loadList();
  } catch (err) {
    Message.error(errorMessage(err, '停用失败'));
  }
}

async function enable(record: SmsChannelRecord): Promise<void> {
  try {
    await smsApi.enableChannel(record.id);
    Message.success('通道已启用');
    await loadList();
  } catch (err) {
    Message.error(errorMessage(err, '启用失败'));
  }
}

const testVisible = ref(false);
const testing = ref(false);
const testPhone = ref('');
const testSignature = ref('');
const testTarget = ref<SmsChannelRecord | null>(null);

function openTest(record: SmsChannelRecord): void {
  testTarget.value = record;
  testPhone.value = '';
  testSignature.value = '';
  testVisible.value = true;
}

async function submitTest(): Promise<boolean> {
  const target = testTarget.value;

  if (!target) return false;

  if (!testPhone.value.trim()) {
    Message.warning('请填写测试号码');
    return false;
  }

  if (!testSignature.value.trim()) {
    Message.warning('请填写上游已审核通过的短信签名');
    return false;
  }

  testing.value = true;
  try {
    await smsApi.testChannel(target.id, {
      phone: testPhone.value.trim(),
      signature: testSignature.value.trim(),
    });
    Message.success('测试发送已提交');
    return true;
  } catch (err) {
    Message.error(errorMessage(err, '测试发送失败'));
    return false;
  } finally {
    testing.value = false;
  }
}

onMounted(() => {
  void loadList();
});
</script>
<style scoped lang="less">
@import '../styles/filters.less';

.sms-cell {
  display: flex;
  flex-direction: column;
  gap: 2px;

  span {
    color: var(--color-text-3);
    font-size: 12px;
  }
}

.sms-num {
  font-variant-numeric: tabular-nums;
}

.sms-sub {
  margin-left: 2px;
  color: var(--color-text-3);
  font-size: 12px;
}
</style>
