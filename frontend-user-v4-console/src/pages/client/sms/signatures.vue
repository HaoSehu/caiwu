<template>
  <section class="sms-signatures">
    <header class="sms-signatures__head">
      <div class="sms-signatures__intro">
        <h1 class="sms-signatures__title">签名管理</h1>
        <p class="sms-signatures__desc">
          签名需先通过平台审核；需要运营商报备的签名还要运营商审核通过才能发送。审核中或未同步的签名不会出现在发送表单里。
        </p>
      </div>
      <div class="sms-signatures__toolbar">
        <t-input
          v-model="keyword"
          class="sms-signatures__search"
          placeholder="搜索签名"
          clearable
          @enter="applySearch"
          @clear="applySearch"
        >
          <template #prefix-icon><search-icon /></template>
        </t-input>
        <t-space size="small" break-line>
          <t-button theme="primary" @click="router.push('/client/sms/signatures/create')">
            <template #icon><add-icon /></template>
            新增签名
          </t-button>
          <t-button variant="outline" :loading="signaturesLoading" @click="reload">
            <template #icon><refresh-icon /></template>
            刷新
          </t-button>
        </t-space>
      </div>
    </header>

    <data-state
      :loading="signaturesLoading"
      :error="!signaturesLoading && Boolean(signaturesError)"
      :error-text="signaturesError"
      :empty="!signaturesLoading && !signaturesError && signatures.length === 0"
      :description="hasActiveSearch ? '未找到匹配的签名' : '尚未申请签名'"
      @retry="reload"
    >
      <template #empty-action>
        <t-button v-if="hasActiveSearch" theme="primary" variant="outline" @click="clearSearch">
          清除搜索条件
        </t-button>
        <t-button v-else theme="primary" @click="router.push('/client/sms/signatures/create')">
          申请第一个签名
        </t-button>
      </template>

      <table class="sms-table" aria-label="短信签名列表">
        <thead>
          <tr>
            <th scope="col">签名内容</th>
            <th scope="col">类型</th>
            <th scope="col">通道</th>
            <th scope="col">平台审核</th>
            <th scope="col">运营商审核</th>
            <th scope="col">提交时间</th>
            <th scope="col">驳回原因</th>
            <th scope="col">操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in signatures" :key="row.id">
            <td class="sms-signature-name">{{ signatureText(row) }}</td>
            <td>{{ row.channel_type_label || '--' }}</td>
            <td>{{ channelText(row) }}</td>
            <td>
              <t-tag :theme="signatureTheme(row.status)" variant="light" size="small">
                {{ row.status_label }}
              </t-tag>
              <t-tag v-if="row.is_default" variant="light" size="small" class="sms-tag-gap">默认</t-tag>
            </td>
            <td>
              <t-tag :theme="providerTheme(row)" variant="light" size="small">
                {{ row.provider_review_label }}
              </t-tag>
              <p v-if="row.provider_review_required && row.provider_reason" class="sms-reject">
                {{ row.provider_reason }}
              </p>
            </td>
            <td>{{ row.submitted_at || '--' }}</td>
            <td class="sms-reject">{{ row.reject_reason || '--' }}</td>
            <td class="sms-actions">
              <t-button size="small" theme="primary" @click="openDetail(row)">查看</t-button>
              <t-button v-if="canSubmit(row)" size="small" theme="primary" variant="text" @click="submitSignature(row)">
                提交审核
              </t-button>
              <t-button
                v-if="canSync(row)"
                size="small"
                theme="primary"
                variant="text"
                :loading="syncing === row.id"
                @click="syncSignature(row)"
              >
                刷新状态
              </t-button>
              <t-button
                v-if="canEdit(row)"
                size="small"
                theme="primary"
                variant="outline"
                @click="router.push(`/client/sms/signatures/${row.id}/edit`)"
              >
                编辑
              </t-button>
              <t-button v-if="canOffline(row)" size="small" variant="outline" @click="offlineSignature(row)">
                下线
              </t-button>
              <t-button
                v-if="canDelete(row)"
                size="small"
                theme="danger"
                variant="outline"
                @click="removeSignature(row)"
              >
                删除
              </t-button>
            </td>
          </tr>
        </tbody>
      </table>
    </data-state>

    <t-dialog v-model:visible="detailVisible" header="签名详情" :footer="false" width="40rem">
      <t-descriptions v-if="detailRow" :column="1" bordered size="small">
        <t-descriptions-item label="签名内容">{{ signatureText(detailRow) }}</t-descriptions-item>
        <t-descriptions-item label="类型">{{ detailRow.channel_type_label || '--' }}</t-descriptions-item>
        <t-descriptions-item label="通道">{{ channelText(detailRow) }}</t-descriptions-item>
        <t-descriptions-item label="签名类型">{{ detailRow.sign_type_label || '--' }}</t-descriptions-item>
        <t-descriptions-item label="平台审核">
          <t-tag :theme="signatureTheme(detailRow.status)" variant="light" size="small">
            {{ detailRow.status_label }}
          </t-tag>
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
        <t-descriptions-item
          v-if="detailRow.provider_review_required && detailRow.provider_reason"
          label="运营商驳回/失败原因"
        >
          <span class="sms-reject">{{ detailRow.provider_reason }}</span>
        </t-descriptions-item>
        <t-descriptions-item label="运营商同步时间">
          {{ detailRow.provider_synced_at || '--' }}
        </t-descriptions-item>
        <t-descriptions-item label="申请说明">{{ detailRow.remark || '--' }}</t-descriptions-item>
        <t-descriptions-item label="使用次数">{{ detailRow.usage_count }}</t-descriptions-item>
        <t-descriptions-item label="提交时间">{{ detailRow.submitted_at || '--' }}</t-descriptions-item>
        <t-descriptions-item label="审核时间">{{ detailRow.reviewed_at || '--' }}</t-descriptions-item>
        <t-descriptions-item label="驳回原因">
          <span :class="{ 'sms-reject': Boolean(detailRow.reject_reason) }">
            {{ detailRow.reject_reason || '--' }}
          </span>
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
import { useSmsCenter } from '@/domains/sms/useSmsCenter';
import type { SmsSignatureRecord } from '@/types/sms';

const router = useRouter();

const { signatures, signaturesLoading, signaturesError, loadSignatures } = useSmsCenter();

const keyword = ref('');
const hasActiveSearch = ref(false);
const detailVisible = ref(false);
const detailRow = ref<SmsSignatureRecord | null>(null);
// 正在刷新上游状态的行 id：按钮级 loading，避免整页刷新态
const syncing = ref<number | null>(null);

/**
 * 签名统一带【】展示：后端存的是原文（可能已带括号），normalized_name 已去掉括号，
 * 用它就不会出现【【创欧云】】。
 */
function signatureText(row: SmsSignatureRecord): string {
  return `【${row.normalized_name || row.name}】`;
}

/**
 * 「通道」列：平台当前只区分个人/企业两种通道，申请时选的通道类型即通道。
 */
function channelText(row: SmsSignatureRecord): string {
  return row.channel_type_label ? `${row.channel_type_label}通道` : '--';
}

function signatureTheme(status: string): 'success' | 'warning' | 'danger' | 'default' {
  if (status === 'approved') return 'success';
  if (status === 'pending') return 'warning';
  if (status === 'rejected') return 'danger';

  return 'default';
}

function providerTheme(row: SmsSignatureRecord): 'success' | 'warning' | 'danger' | 'default' {
  // 无需运营商审核（MC 云代报备）：中性色，避免被读成「已通过」
  if (!row.provider_review_required) return 'default';

  const status = row.provider_status;

  if (status === 'approved') return 'success';
  if (status === 'pending' || status === 'failed') return 'warning';
  if (status === 'rejected' || status === 'deleted') return 'danger';

  return 'default';
}

async function reload(): Promise<void> {
  const trimmed = keyword.value.trim();
  await loadSignatures(trimmed ? { keyword: trimmed } : {});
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

function openDetail(row: SmsSignatureRecord): void {
  detailRow.value = row;
  detailVisible.value = true;
}

async function submitSignature(row: SmsSignatureRecord): Promise<void> {
  try {
    await smsApi.submitSignature(row.id);
    MessagePlugin.success('已提交，等待审核');
    await loadSignatures();
  } catch (error) {
    // 上游调用失败时本地已保存为审核中，只是提审没成功：提示后刷新即可看到真实状态
    MessagePlugin.error(String((error as Error)?.message || '提交失败'));
    await loadSignatures();
  }
}

async function syncSignature(row: SmsSignatureRecord): Promise<void> {
  syncing.value = row.id;
  try {
    await smsApi.syncSignature(row.id);
    MessagePlugin.success('已刷新审核状态');
    await loadSignatures();
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '刷新失败'));
  } finally {
    syncing.value = null;
  }
}

function offlineSignature(row: SmsSignatureRecord): void {
  const dialog = DialogPlugin.confirm({
    header: '下线签名',
    body: `确认下线 ${signatureText(row)}？下线后该签名不能继续发送短信，且不能重新提交审核。`,
    theme: 'warning',
    confirmBtn: '确认下线',
    cancelBtn: '取消',
    onConfirm: async () => {
      try {
        await smsApi.offlineSignature(row.id);
        MessagePlugin.success('签名已下线');
        await reload();
      } catch (error) {
        MessagePlugin.error(String((error as Error)?.message || '下线失败'));
      } finally {
        dialog.destroy();
      }
    },
  });
}

function removeSignature(row: SmsSignatureRecord): void {
  const dialog = DialogPlugin.confirm({
    header: '删除签名',
    body: `确认删除 ${signatureText(row)}？删除后不可恢复。`,
    theme: 'warning',
    confirmBtn: '删除',
    cancelBtn: '取消',
    onConfirm: async () => {
      try {
        await smsApi.deleteSignature(row.id);
        MessagePlugin.success('签名已删除');
        await reload();
      } catch (error) {
        MessagePlugin.error(String((error as Error)?.message || '删除失败'));
      } finally {
        dialog.destroy();
      }
    },
  });
}

function canSubmit(row: SmsSignatureRecord): boolean {
  // 提上游失败的待审行允许重提（它实际上没进上游队列，重提不会产生重复签名）
  return (
    row.status === 'draft' ||
    row.status === 'rejected' ||
    (row.status === 'pending' && row.provider_status === 'failed')
  );
}

function canSync(row: SmsSignatureRecord): boolean {
  // 已提上游但还没结论（或提交失败）时才需要刷新；已通过/已下线的没有增量信息
  return (
    row.provider_status === 'pending' ||
    row.provider_status === 'failed' ||
    (row.status === 'pending' && row.provider_status !== '')
  );
}

function canEdit(row: SmsSignatureRecord): boolean {
  return row.status !== 'approved' && row.status !== 'offline';
}

function canOffline(row: SmsSignatureRecord): boolean {
  return row.status === 'approved' || row.status === 'pending';
}

function canDelete(row: SmsSignatureRecord): boolean {
  // 审核中的签名不能删除：删掉会让上游审核结果无处落地。
  // 例外是提上游失败的待审行——它并不在上游队列里。
  return row.status !== 'pending' || row.provider_status === 'failed';
}

onMounted(() => {
  void reload();
});
</script>
<style scoped lang="less">
.sms-signatures {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
}

.sms-signatures__head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  justify-content: space-between;
  gap: var(--td-comp-margin-l);
}

.sms-signatures__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-signatures__desc {
  margin: var(--td-comp-margin-xxs) 0 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-signatures__toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--td-comp-margin-s);
}

.sms-signatures__search {
  width: 13.75rem;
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

.sms-signature-name {
  color: var(--td-text-color-primary);
  font-weight: 600;
  white-space: nowrap;
}

.sms-tag-gap {
  margin-left: var(--td-comp-margin-xxs);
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
  .sms-signatures__search {
    width: 100%;
  }

  .sms-table {
    display: block;
    overflow-x: auto;
    white-space: nowrap;
  }
}
</style>
