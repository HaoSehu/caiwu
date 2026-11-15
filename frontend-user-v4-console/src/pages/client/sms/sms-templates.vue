<template>
  <section class="sms-templates">
    <header class="sms-templates__head">
      <div class="sms-templates__intro">
        <h1 class="sms-templates__title">模板管理</h1>
        <p class="sms-templates__desc">
          模板提交后需通过平台审核；需要运营商报备的模板还要运营商审核通过才能发送。平台预置模板无需审核，可直接使用。
        </p>
      </div>
    </header>

    <t-tabs v-model="activeTab" class="sms-templates__tabs">
      <t-tab-panel value="tenant" label="租户模板">
        <div class="sms-templates__panel">
          <div class="sms-templates__toolbar">
            <t-input
              v-model="keyword"
              class="sms-templates__search"
              placeholder="搜索模板名称 / 正文"
              clearable
              @enter="applySearch"
              @clear="applySearch"
            >
              <template #prefix-icon><search-icon /></template>
            </t-input>
            <t-space size="small" break-line>
              <t-tooltip :content="submitEnabled ? '' : '平台未开放模板提交，请联系客服开通'" :disabled="submitEnabled">
                <t-button
                  theme="primary"
                  :disabled="!submitEnabled"
                  @click="router.push('/client/sms/templates/create')"
                >
                  <template #icon><add-icon /></template>
                  新增模板
                </t-button>
              </t-tooltip>
              <t-button variant="outline" :loading="loading" @click="reload">
                <template #icon><refresh-icon /></template>
                刷新
              </t-button>
            </t-space>
          </div>

          <data-state
            :loading="loading"
            :error="!loading && Boolean(loadError)"
            :error-text="loadError"
            :empty="!loading && !loadError && list.length === 0"
            :description="hasActiveSearch ? '未找到匹配的模板' : '尚未创建模板'"
            @retry="reload"
          >
            <template #empty-action>
              <t-button v-if="hasActiveSearch" theme="primary" variant="outline" @click="clearSearch">
                清除搜索条件
              </t-button>
              <t-button v-else-if="submitEnabled" theme="primary" @click="router.push('/client/sms/templates/create')">
                创建第一个模板
              </t-button>
            </template>

            <table class="sms-table" aria-label="短信模板列表">
              <thead>
                <tr>
                  <th scope="col">模板</th>
                  <th scope="col">场景</th>
                  <th scope="col">平台审核</th>
                  <th scope="col">运营商审核</th>
                  <th scope="col">提交时间</th>
                  <th scope="col">驳回原因</th>
                  <th scope="col">操作</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="row in list" :key="row.id">
                  <td>
                    <div class="sms-template-name">{{ row.name }}</div>
                    <span class="sms-template-id">ID {{ row.id }}</span>
                  </td>
                  <td class="sms-scene">{{ row.scene_label }}</td>
                  <td>
                    <t-tag :theme="statusTheme(row.status)" variant="light" size="small">{{ row.status_label }}</t-tag>
                  </td>
                  <td>
                    <t-tag :theme="providerTheme(row)" variant="light" size="small">{{
                      row.provider_review_label
                    }}</t-tag>
                    <p v-if="row.provider_review_required && row.provider_reason" class="sms-reject">
                      {{ row.provider_reason }}
                    </p>
                  </td>
                  <td>{{ row.submitted_at || '--' }}</td>
                  <td class="sms-reject">{{ row.reject_reason || '--' }}</td>
                  <td class="sms-actions">
                    <t-button size="small" theme="primary" @click="openDetail(row)">查看</t-button>
                    <t-button
                      v-if="canSubmit(row)"
                      size="small"
                      theme="primary"
                      variant="text"
                      :disabled="!submitEnabled"
                      @click="submitTemplate(row)"
                    >
                      提交审核
                    </t-button>
                    <t-button
                      v-if="canSync(row)"
                      size="small"
                      theme="primary"
                      variant="text"
                      :loading="syncing === row.id"
                      @click="syncTemplate(row)"
                    >
                      刷新状态
                    </t-button>
                    <t-button
                      v-if="canEdit(row)"
                      size="small"
                      theme="primary"
                      variant="outline"
                      @click="router.push(`/client/sms/templates/${row.id}/edit`)"
                    >
                      编辑
                    </t-button>
                    <t-button
                      v-if="canDelete(row)"
                      size="small"
                      theme="danger"
                      variant="outline"
                      @click="removeTemplate(row)"
                    >
                      删除
                    </t-button>
                  </td>
                </tr>
              </tbody>
            </table>
          </data-state>
        </div>
      </t-tab-panel>

      <t-tab-panel value="platform" label="平台预置模板">
        <div class="sms-templates__panel">
          <div class="sms-templates__toolbar">
            <p class="sms-templates__hint">由平台统一维护，可直接在发送时选择，无需提交审核。</p>
            <t-button variant="outline" :loading="platformLoading" @click="loadPlatform">
              <template #icon><refresh-icon /></template>
              刷新
            </t-button>
          </div>

          <data-state
            :loading="platformLoading"
            :error="!platformLoading && Boolean(platformError)"
            :error-text="platformError"
            :empty="!platformLoading && !platformError && platformTemplates.length === 0"
            description="暂无平台预置模板"
            @retry="loadPlatform"
          >
            <table class="sms-table" aria-label="平台预置模板">
              <thead>
                <tr>
                  <th scope="col">模板</th>
                  <th scope="col">场景</th>
                  <th scope="col">正文</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="row in platformTemplates" :key="row.id">
                  <td>
                    <div class="sms-template-name">{{ row.name }}</div>
                    <span class="sms-template-id">ID {{ row.id }}</span>
                  </td>
                  <td class="sms-scene">{{ row.scene_label }}</td>
                  <td class="sms-content">{{ row.content }}</td>
                </tr>
              </tbody>
            </table>
          </data-state>
        </div>
      </t-tab-panel>
    </t-tabs>

    <t-dialog v-model:visible="detailVisible" header="模板详情" :footer="false" width="40rem">
      <t-descriptions v-if="detailRow" :column="1" bordered size="small">
        <t-descriptions-item label="模板名称">{{ detailRow.name }}</t-descriptions-item>
        <t-descriptions-item label="模板 ID">{{ detailRow.id }}</t-descriptions-item>
        <t-descriptions-item label="场景">{{ detailRow.scene_label }}</t-descriptions-item>
        <t-descriptions-item label="正文">
          <span class="sms-content">{{ detailRow.content }}</span>
        </t-descriptions-item>
        <t-descriptions-item label="变量">{{
          detailRow.variables.length ? detailRow.variables.join('、') : '无'
        }}</t-descriptions-item>
        <t-descriptions-item label="平台审核">
          <t-tag :theme="statusTheme(detailRow.status)" variant="light" size="small">{{
            detailRow.status_label
          }}</t-tag>
        </t-descriptions-item>
        <t-descriptions-item label="运营商审核">
          <t-tag :theme="providerTheme(detailRow)" variant="light" size="small">
            {{ detailRow.provider_review_label }}
          </t-tag>
        </t-descriptions-item>
        <t-descriptions-item
          v-if="detailRow.provider_review_required && detailRow.provider_status_text"
          label="运营商状态原文"
        >
          {{ detailRow.provider_status_text }}
        </t-descriptions-item>
        <t-descriptions-item label="申请说明">{{ detailRow.remark || '--' }}</t-descriptions-item>
        <t-descriptions-item label="使用次数">{{ detailRow.usage_count }}</t-descriptions-item>
        <t-descriptions-item label="提交时间">{{ detailRow.submitted_at || '--' }}</t-descriptions-item>
        <t-descriptions-item label="审核时间">{{ detailRow.reviewed_at || '--' }}</t-descriptions-item>
        <t-descriptions-item label="驳回原因">
          <span :class="{ 'sms-reject': Boolean(detailRow.reject_reason) }">{{ detailRow.reject_reason || '--' }}</span>
        </t-descriptions-item>
      </t-descriptions>
    </t-dialog>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { AddIcon, RefreshIcon, SearchIcon } from 'tdesign-icons-vue-next';
import { DialogPlugin } from 'tdesign-vue-next/es/dialog/plugin';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';

import smsApi from '@/api/domains/sms';
import type { SmsTemplateRecord } from '@/types/sms';

const router = useRouter();

const activeTab = ref<'tenant' | 'platform'>('tenant');
const list = ref<SmsTemplateRecord[]>([]);
const platformTemplates = ref<SmsTemplateRecord[]>([]);
const loading = ref(false);
const loadError = ref('');
const platformLoading = ref(false);
const platformError = ref('');
const submitEnabled = ref(false);
const keyword = ref('');
const hasActiveSearch = ref(false);
const detailVisible = ref(false);
const detailRow = ref<SmsTemplateRecord | null>(null);
const syncing = ref<number | null>(null);

function statusTheme(status: string): 'success' | 'warning' | 'danger' | 'default' {
  if (status === 'approved') return 'success';
  if (status === 'pending') return 'warning';
  if (status === 'rejected') return 'danger';

  return 'default';
}

function providerTheme(row: SmsTemplateRecord): 'success' | 'warning' | 'danger' | 'default' {
  // 无需运营商审核（MC 云代报备）：中性色，避免被读成「已通过」
  if (!row.provider_review_required) return 'default';

  if (row.provider_status === 'approved') return 'success';
  if (row.provider_status === 'pending' || row.provider_status === 'failed') return 'warning';
  if (row.provider_status === 'rejected' || row.provider_status === 'deleted') return 'danger';

  return 'default';
}

async function reload(): Promise<void> {
  loading.value = true;
  loadError.value = '';
  try {
    const trimmed = keyword.value.trim();
    // 后端客户端分页上限 100：模板是轻量实体，一页拉满避免「超过 15 条就看不到」。
    const res = await smsApi.templates({ ...(trimmed ? { keyword: trimmed } : {}), page_size: 100 });
    list.value = Array.isArray(res.data?.list) ? res.data.list : [];
    submitEnabled.value = Boolean(res.data?.submit_enabled);
  } catch (error) {
    loadError.value = String((error as Error)?.message || '加载模板失败');
    list.value = [];
  } finally {
    loading.value = false;
  }
}

// 平台预置模板与租户列表是两套数据：分开加载，互不牵连失败态。
async function loadPlatform(): Promise<void> {
  platformLoading.value = true;
  platformError.value = '';
  try {
    const res = await smsApi.platformTemplates();
    platformTemplates.value = Array.isArray(res.data?.list) ? res.data.list : [];
  } catch (error) {
    platformError.value = String((error as Error)?.message || '加载平台预置模板失败');
    platformTemplates.value = [];
  } finally {
    platformLoading.value = false;
  }
}

async function applySearch(): Promise<void> {
  hasActiveSearch.value = keyword.value.trim() !== '';
  await reload();
}

async function clearSearch(): Promise<void> {
  keyword.value = '';
  hasActiveSearch.value = false;
  await reload();
}

function openDetail(row: SmsTemplateRecord): void {
  detailRow.value = row;
  detailVisible.value = true;
}

async function submitTemplate(row: SmsTemplateRecord): Promise<void> {
  try {
    await smsApi.submitTemplate(row.id);
    MessagePlugin.success('已提交，等待审核');
    await reload();
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '提交失败'));
    await reload();
  }
}

async function syncTemplate(row: SmsTemplateRecord): Promise<void> {
  syncing.value = row.id;
  try {
    await smsApi.syncTemplate(row.id);
    MessagePlugin.success('已刷新审核状态');
    await reload();
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '刷新失败'));
  } finally {
    syncing.value = null;
  }
}

function removeTemplate(row: SmsTemplateRecord): void {
  const dialog = DialogPlugin.confirm({
    header: '删除模板',
    body: `确认删除模板「${row.name}」？删除后不可恢复。`,
    theme: 'warning',
    confirmBtn: '删除',
    cancelBtn: '取消',
    onConfirm: async () => {
      try {
        await smsApi.deleteTemplate(row.id);
        MessagePlugin.success('模板已删除');
        await reload();
      } catch (error) {
        MessagePlugin.error(String((error as Error)?.message || '删除失败'));
      } finally {
        dialog.destroy();
      }
    },
  });
}

function canSubmit(row: SmsTemplateRecord): boolean {
  return row.status === 'draft' || row.status === 'rejected';
}

function canSync(row: SmsTemplateRecord): boolean {
  // 已提运营商但还没结论（或提交失败）时才需要刷新
  return row.provider_status === 'pending' || row.provider_status === 'failed';
}

function canEdit(row: SmsTemplateRecord): boolean {
  return row.status !== 'approved' && row.status !== 'offline';
}

function canDelete(row: SmsTemplateRecord): boolean {
  return row.status !== 'pending';
}

onMounted(() => {
  void reload();
  void loadPlatform();
});
</script>
<style scoped lang="less">
.sms-templates {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
}

.sms-templates__head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  justify-content: space-between;
  gap: var(--td-comp-margin-l);
}

.sms-templates__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-templates__desc {
  margin: var(--td-comp-margin-xxs) 0 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-templates__toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: var(--td-comp-margin-s);
}

.sms-templates__tabs {
  :deep(.t-tabs__content) {
    padding-top: 0;
  }
}

.sms-templates__panel {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-m);
  padding-top: var(--td-comp-margin-s);
}

.sms-templates__hint {
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

.sms-templates__search {
  width: 15rem;
}

.sms-table {
  width: 100%;
  border-collapse: collapse;
  font-size: var(--td-font-size-body-small);

  th,
  td {
    padding: var(--td-comp-margin-s);
    border-bottom: thin solid var(--td-component-stroke);
    text-align: left;
    vertical-align: middle;
  }

  th {
    color: var(--td-text-color-secondary);
    font-weight: 500;
    background: var(--td-bg-color-container-hover);
    white-space: nowrap;
  }
}

.sms-template-name {
  color: var(--td-text-color-primary);
  font-weight: 600;
  white-space: nowrap;
}

.sms-template-id {
  color: var(--td-text-color-placeholder);
  font-size: var(--td-font-size-body-small);
}

.sms-scene {
  white-space: nowrap;
}

.sms-content {
  white-space: pre-wrap;
  overflow-wrap: break-word;
}

.sms-actions {
  display: flex;
  flex-wrap: wrap;
  gap: var(--td-comp-margin-xs);
  white-space: nowrap;
}

.sms-reject {
  color: var(--td-error-color);
  white-space: pre-wrap;
  overflow-wrap: break-word;
}

@media (max-width: @screen-lg-rem) {
  .sms-templates__search {
    width: 100%;
  }

  .sms-table {
    display: block;
    overflow-x: auto;
    white-space: nowrap;
  }
}
</style>
