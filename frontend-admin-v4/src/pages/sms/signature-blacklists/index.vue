<template>
  <page-container>
    <list-page-layout
      :mobile-view="isMobile ? 'card' : undefined"
      :loading="loading"
      :empty="!loading && !error && list.length === 0"
      :error="!loading && Boolean(error)"
      :error-text="error"
      empty-text="暂无黑名单规则"
      @retry="loadList"
    >
      <template #filter>
        <a-form-item field="keyword" label="关键词">
          <a-input
            v-model="filters.keyword"
            class="sms-filter__keyword"
            placeholder="关键词"
            allow-clear
            @press-enter="search"
          />
        </a-form-item>
        <a-form-item field="match_type" label="匹配方式">
          <a-select v-model="filters.match_type" class="sms-filter__select-wide" placeholder="全部" allow-clear>
            <a-option value="contains">包含字段型</a-option>
            <a-option value="exact">精准匹配型</a-option>
          </a-select>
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
        <a-button type="primary" @click="openCreate">新增规则</a-button>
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
        :scroll="{ x: 1070 }"
        @page-change="onPageChange"
        @page-size-change="onPageSizeChange"
      >
        <template #keyword="{ record }">
          <span class="sms-blacklist__keyword">{{ record.keyword }}</span>
        </template>
        <template #matchType="{ record }">
          <a-tag :color="record.match_type === 'exact' ? 'arcoblue' : 'orange'" size="small">
            {{ record.match_type_label || record.match_type }}
          </a-tag>
        </template>
        <template #reason="{ record }">
          <span class="sms-blacklist__reason">{{ record.reason || '--' }}</span>
        </template>
        <template #status="{ record }">
          <a-tag :color="record.status ? 'green' : 'gray'" size="small">
            {{ record.status ? '启用' : '停用' }}
          </a-tag>
        </template>
        <template #createdAt="{ record }">
          {{ record.created_at || '--' }}
        </template>
        <template #operations="{ record }">
          <a-space size="mini">
            <a-button type="text" size="mini" @click="openEdit(record)">编辑</a-button>
            <a-button v-if="record.status" type="text" size="mini" status="danger" @click="toggle(record)">
              停用
            </a-button>
            <a-button v-else type="text" size="mini" @click="toggle(record)">启用</a-button>
            <a-popconfirm content="删除后该关键词立即失效，确定删除？" @ok="remove(record)">
              <a-button type="text" size="mini" status="danger">删除</a-button>
            </a-popconfirm>
          </a-space>
        </template>
      </a-table>
    </list-page-layout>

    <a-modal
      v-model:visible="dialogVisible"
      :title="editing ? '编辑黑名单规则' : '新增黑名单规则'"
      :ok-loading="submitting"
      :on-before-ok="submit"
    >
      <a-form ref="formRef" :model="form" :rules="rules" layout="vertical">
        <a-form-item
          field="keyword"
          label="关键词"
          required
          extra="按签名名称比对，自动忽略【】〖〗与空格；英文不区分大小写"
        >
          <a-input v-model="form.keyword" placeholder="如：银行" :maxlength="32" />
        </a-form-item>
        <a-form-item
          field="match_type"
          label="匹配方式"
          required
          extra="包含字段型：签名名包含关键词即拦截；精准匹配型：签名名与关键词完全一致才拦截"
        >
          <a-radio-group v-model="form.match_type">
            <a-radio value="contains">包含字段型</a-radio>
            <a-radio value="exact">精准匹配型</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-form-item
          field="reason"
          label="拒绝原因"
          extra="会拼在租户看到的报错里，例如「签名名称命中黑名单：银行（金融类主体需报备）」"
        >
          <a-input v-model="form.reason" placeholder="如：金融类主体需报备" :maxlength="255" />
        </a-form-item>
        <a-form-item field="status" label="状态">
          <a-switch v-model="form.status" />
        </a-form-item>
      </a-form>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import type { FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { onMounted, reactive, ref } from 'vue';

import type { SmsSignatureBlacklistRecord } from '@/api/admin/sms';
import { smsApi } from '@/api/admin/sms';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import { PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminSmsSignatureBlacklists' });

const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const list = ref<SmsSignatureBlacklistRecord[]>([]);
const loading = ref(false);
const error = ref('');
const page = ref(1);
const pageSize = ref(20);
const total = ref(0);
const filters = reactive({ keyword: '', match_type: '', status: '' });

const columns: TableColumnData[] = [
  { title: '关键词', slotName: 'keyword', width: 220 },
  { title: '匹配方式', slotName: 'matchType', width: 140 },
  { title: '拒绝原因', slotName: 'reason', width: 260 },
  { title: '状态', slotName: 'status', width: 100 },
  { title: '创建时间', slotName: 'createdAt', width: 170 },
  { title: '操作', slotName: 'operations', width: 180, fixed: 'right' },
];

async function loadList(): Promise<void> {
  loading.value = true;
  error.value = '';
  try {
    const params: Record<string, unknown> = { page: page.value, page_size: pageSize.value };
    if (filters.keyword.trim()) params.keyword = filters.keyword.trim();
    if (filters.match_type) params.match_type = filters.match_type;
    if (filters.status !== '') params.status = filters.status === '1';

    const res = await smsApi.signatureBlacklists(params);
    list.value = Array.isArray(res?.list) ? res.list : [];
    total.value = Number(res?.total ?? 0);
  } catch (err) {
    error.value = errorMessage(err, '加载黑名单失败');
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
  filters.keyword = '';
  filters.match_type = '';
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
const editing = ref<SmsSignatureBlacklistRecord | null>(null);
const formRef = ref<FormInstance>();
const form = reactive({ keyword: '', match_type: 'contains', reason: '', status: true });

const rules = {
  keyword: [{ required: true, message: '请填写关键词' }],
  match_type: [{ required: true, message: '请选择匹配方式' }],
};

function openCreate(): void {
  editing.value = null;
  Object.assign(form, { keyword: '', match_type: 'contains', reason: '', status: true });
  dialogVisible.value = true;
}

function openEdit(record: SmsSignatureBlacklistRecord): void {
  editing.value = record;
  Object.assign(form, {
    keyword: record.keyword,
    match_type: record.match_type || 'contains',
    reason: record.reason,
    status: record.status,
  });
  dialogVisible.value = true;
}

async function submit(): Promise<boolean> {
  const invalid = await formRef.value?.validate();
  if (invalid) return false;

  submitting.value = true;
  try {
    const payload = {
      keyword: form.keyword.trim(),
      match_type: form.match_type,
      reason: form.reason.trim(),
      status: form.status,
    };

    if (editing.value) {
      await smsApi.updateSignatureBlacklist(editing.value.id, payload);
      Message.success('黑名单规则已更新');
    } else {
      await smsApi.createSignatureBlacklist(payload);
      Message.success('黑名单规则已创建');
    }

    await loadList();
    return true;
  } catch (err) {
    Message.error(errorMessage(err, '保存黑名单规则失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}

async function toggle(record: SmsSignatureBlacklistRecord): Promise<void> {
  try {
    await smsApi.updateSignatureBlacklist(record.id, { status: !record.status });
    Message.success(record.status ? '规则已停用' : '规则已启用');
    await loadList();
  } catch (err) {
    Message.error(errorMessage(err, '更新状态失败'));
  }
}

async function remove(record: SmsSignatureBlacklistRecord): Promise<void> {
  try {
    await smsApi.deleteSignatureBlacklist(record.id);
    Message.success('黑名单规则已删除');
    await loadList();
  } catch (err) {
    Message.error(errorMessage(err, '删除失败'));
  }
}

onMounted(() => {
  void loadList();
});
</script>
<style scoped lang="less">
@import '../styles/filters.less';

.sms-blacklist__keyword {
  font-family: var(--font-mono, monospace);
  font-weight: 600;
}

.sms-blacklist__reason {
  color: var(--color-text-3);
  font-size: 12px;
}
</style>
