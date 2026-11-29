<template>
  <page-container>
    <list-page-layout
      :mobile-view="isMobile ? 'card' : undefined"
      :loading="loading"
      :empty="!loading && !error && list.length === 0"
      :error="!loading && Boolean(error)"
      :error-text="error"
      empty-text="暂无待审核签名"
      @retry="loadList"
    >
      <template #filter>
        <a-form-item field="status" label="状态">
          <a-select v-model="filters.status" class="sms-filter__select" placeholder="全部" allow-clear>
            <a-option value="pending">待审核</a-option>
            <a-option value="approved">已通过</a-option>
            <a-option value="rejected">已驳回</a-option>
            <a-option value="offline">已下线</a-option>
          </a-select>
        </a-form-item>
        <a-form-item field="keyword" label="关键字">
          <a-input
            v-model="filters.keyword"
            class="sms-filter__keyword"
            placeholder="签名 / 昵称 / 邮箱"
            allow-clear
            @press-enter="search"
          />
        </a-form-item>
        <a-form-item field="user_id" label="用户 ID">
          <a-input v-model="filters.user_id" class="sms-filter__id" placeholder="精确匹配" allow-clear />
        </a-form-item>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="search">查询</a-button>
        <a-button @click="reset">重置</a-button>
      </template>

      <template #toolbar>
        <a-space size="medium">
          <span class="sms-summary"
            >待审核 <strong>{{ summary.pending }}</strong></span
          >
          <span class="sms-summary"
            >已通过 <strong>{{ summary.approved }}</strong></span
          >
          <span class="sms-summary"
            >已驳回 <strong>{{ summary.rejected }}</strong></span
          >
          <a-button type="outline" size="small" :loading="syncingAll" @click="syncAll"> 同步运营商状态 </a-button>
        </a-space>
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
        :scroll="{ x: 1390 }"
        @page-change="onPageChange"
        @page-size-change="onPageSizeChange"
      >
        <template #signature="{ record }">
          <div class="sms-sign">
            <strong>{{ record.name }}</strong>
            <span v-if="record.is_default">默认</span>
            <span v-if="record.reject_reason" class="sms-sign__reject">驳回：{{ record.reject_reason }}</span>
          </div>
        </template>
        <template #user="{ record }">
          <div class="sms-sign">
            <strong>{{ record.user?.nickname || `用户 #${record.user_id}` }}</strong>
            <span>{{ record.user?.email || '--' }}</span>
          </div>
        </template>
        <template #status="{ record }">
          <a-tag :color="statusColor(record.status)" size="small">{{ statusLabel(record.status) }}</a-tag>
          <a-tag v-if="record.status === 'approved'" :color="record.sendable ? 'green' : 'orange'" size="small">
            {{ record.sendable ? '可发送' : '缺上游 ID' }}
          </a-tag>
        </template>
        <template #provider="{ record }">
          <div class="sms-sign">
            <strong>{{ record.provider_sign_id || '未同步' }}</strong>
            <span>{{ record.provider_sign_name || '--' }}</span>
          </div>
        </template>
        <template #providerStatus="{ record }">
          <div class="sms-sign">
            <a-tag :color="providerReviewColor(record)" size="small">
              {{ record.provider_review_label }}
            </a-tag>
            <span v-if="record.provider_review_required && record.provider_status_text">
              {{ record.provider_status_text }}
            </span>
            <span v-if="record.provider_reason" class="sms-sign__reject">{{ record.provider_reason }}</span>
            <span v-if="record.provider_synced_at">同步于 {{ record.provider_synced_at }}</span>
          </div>
        </template>
        <template #operations="{ record }">
          <a-space size="mini">
            <a-button
              v-if="canSyncProvider(record)"
              type="text"
              size="mini"
              :loading="syncingId === record.id"
              @click="syncRow(record)"
            >
              同步运营商
            </a-button>
            <a-button v-if="record.status === 'pending'" type="text" size="mini" @click="openApprove(record)">
              通过
            </a-button>
            <a-button
              v-if="record.status === 'pending'"
              type="text"
              size="mini"
              status="danger"
              @click="openReject(record)"
            >
              驳回
            </a-button>
            <a-button
              v-if="record.status === 'approved'"
              type="text"
              size="mini"
              status="danger"
              @click="openOffline(record)"
            >
              下线
            </a-button>
          </a-space>
        </template>
      </a-table>
    </list-page-layout>

    <!-- 通过：必须填上游签名 ID，否则签名不可发送 -->
    <a-modal v-model:visible="approveVisible" title="审核通过" :ok-loading="submitting" :on-before-ok="submitApprove">
      <a-form :model="approveForm" layout="vertical">
        <a-form-item label="签名">
          <a-input :model-value="active?.name || ''" disabled />
        </a-form-item>
        <a-form-item label="短信通道 / 签名类型">
          <a-space size="mini">
            <a-tag size="small">{{ active?.channel_type_label || '未填写' }}</a-tag>
            <a-tag size="small">{{ active?.sign_type_label || '未填写' }}</a-tag>
          </a-space>
        </a-form-item>
        <a-form-item label="申请说明" extra="租户填写的签名用途，报备运营商时可参照">
          <span class="sms-text">{{ active?.remark || '未填写' }}</span>
        </a-form-item>
        <a-form-item label="运营商审核">
          <a-space size="mini">
            <a-tag :color="providerReviewColor(active || undefined)" size="small">
              {{ active?.provider_review_label || '未提交运营商' }}
            </a-tag>
            <span v-if="active?.provider_reason" class="sms-text">{{ active?.provider_reason }}</span>
          </a-space>
        </a-form-item>
        <a-form-item
          label="上游签名 ID"
          required
          extra="签名提交时已由上游返回时自动带入；未启用上游插件时，可手工填写在上游后台报备得到的签名 ID。为空则审核通过后仍不可发送"
        >
          <a-input v-model="approveForm.provider_sign_id" placeholder="如 123456" />
        </a-form-item>
        <a-form-item label="备注">
          <a-input v-model="approveForm.remark" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal v-model:visible="rejectVisible" title="驳回签名" :ok-loading="submitting" :on-before-ok="submitReject">
      <a-form :model="reasonForm" layout="vertical">
        <a-form-item label="驳回原因" required extra="会展示给租户，请写明具体不通过的原因">
          <a-textarea v-model="reasonForm.reason" :max-length="500" show-word-limit :auto-size="{ minRows: 3 }" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="offlineVisible"
      title="强制下线签名"
      :ok-loading="submitting"
      :on-before-ok="submitOffline"
    >
      <a-form :model="reasonForm" layout="vertical">
        <a-form-item label="下线原因" required>
          <a-textarea v-model="reasonForm.reason" :max-length="500" show-word-limit :auto-size="{ minRows: 3 }" />
        </a-form-item>
      </a-form>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { onMounted, reactive, ref } from 'vue';

import type { SmsSignatureRecord } from '@/api/admin/sms';
import { smsApi } from '@/api/admin/sms';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import { PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminSmsSignatures' });

const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const list = ref<SmsSignatureRecord[]>([]);
const loading = ref(false);
const error = ref('');
const page = ref(1);
const pageSize = ref(20);
const total = ref(0);
const summary = reactive({ pending: 0, approved: 0, rejected: 0, offline: 0 });

const filters = reactive({ status: 'pending', keyword: '', user_id: '' });

const columns: TableColumnData[] = [
  { title: '签名', slotName: 'signature', width: 220 },
  { title: '租户', slotName: 'user', width: 200 },
  { title: '状态', slotName: 'status', width: 190 },
  { title: '运营商审核', slotName: 'providerStatus', width: 190 },
  { title: '上游签名', slotName: 'provider', width: 180 },
  { title: '提交时间', dataIndex: 'submitted_at', width: 170 },
  { title: '审核时间', dataIndex: 'reviewed_at', width: 170 },
  { title: '操作', slotName: 'operations', width: 210, fixed: 'right' },
];

function statusLabel(status: string): string {
  const map: Record<string, string> = {
    draft: '草稿',
    pending: '待审核',
    approved: '已通过',
    rejected: '已驳回',
    offline: '已下线',
  };

  return map[status] || status;
}

function statusColor(status: string): string {
  if (status === 'approved') return 'green';
  if (status === 'pending') return 'orange';
  if (status === 'rejected') return 'red';

  return 'gray';
}

function providerStatusColor(status: string): string {
  if (status === 'approved') return 'green';
  if (status === 'pending' || status === 'failed') return 'orange';
  if (status === 'rejected' || status === 'deleted') return 'red';

  return 'gray';
}

/**
 * 「运营商审核」标签颜色：上游代报备（MC 云售卖）恒为「无需运营商审核」，用中性色，
 * 避免和平台审核的绿/橙/红混在一起被误读成「已通过」。
 */
function providerReviewColor(record: SmsSignatureRecord | undefined): string {
  if (!record) return 'gray';
  if (!record.provider_review_required) return 'gray';

  return providerStatusColor(record.provider_status);
}

function canSyncProvider(record: SmsSignatureRecord): boolean {
  return (
    record.provider_status === 'pending' ||
    record.provider_status === 'failed' ||
    (record.status === 'pending' && record.provider_key !== '')
  );
}

async function loadList(): Promise<void> {
  loading.value = true;
  error.value = '';
  try {
    const params: Record<string, unknown> = { page: page.value, page_size: pageSize.value };
    if (filters.status) params.status = filters.status;
    if (filters.keyword.trim()) params.keyword = filters.keyword.trim();
    if (filters.user_id.trim()) params.user_id = filters.user_id.trim();

    const res = await smsApi.signatures(params as never);
    list.value = Array.isArray(res?.list) ? res.list : [];
    total.value = Number(res?.total ?? 0);

    const stats = await smsApi.signatureSummary();
    Object.assign(summary, {
      pending: Number(stats?.pending ?? 0),
      approved: Number(stats?.approved ?? 0),
      rejected: Number(stats?.rejected ?? 0),
      offline: Number(stats?.offline ?? 0),
    });
  } catch (err) {
    error.value = errorMessage(err, '加载签名列表失败');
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
  filters.status = 'pending';
  filters.keyword = '';
  filters.user_id = '';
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

const approveVisible = ref(false);
const rejectVisible = ref(false);
const offlineVisible = ref(false);
const submitting = ref(false);
const syncingId = ref<number | null>(null);
const syncingAll = ref(false);
const active = ref<SmsSignatureRecord | null>(null);
const approveForm = reactive({ provider_sign_id: '', remark: '' });
const reasonForm = reactive({ reason: '' });

async function syncRow(row: SmsSignatureRecord): Promise<void> {
  syncingId.value = row.id;
  try {
    await smsApi.syncSignature(row.id);
    Message.success('已同步运营商审核状态');
    await loadList();
  } catch (err) {
    Message.error(errorMessage(err, '同步失败'));
  } finally {
    syncingId.value = null;
  }
}

async function syncAll(): Promise<void> {
  syncingAll.value = true;
  try {
    const res = await smsApi.syncAllSignatures();
    if (res?.configured === false) {
      Message.warning('上游短信插件未启用，当前只能人工审核');
    } else {
      Message.success(`已检查 ${res?.checked ?? 0} 条，更新 ${res?.updated ?? 0} 条`);
    }
    await loadList();
  } catch (err) {
    Message.error(errorMessage(err, '同步失败'));
  } finally {
    syncingAll.value = false;
  }
}

function openApprove(row: SmsSignatureRecord): void {
  // 需要运营商审核的上游：还在审时先别放行，否则租户拿到一条运营商未通过的签名，
  // 发送只会拿到原始错误。MC 云（售卖）无需运营商审核，平台审核即可。
  if (row.provider_review_required && row.provider_status === 'pending') {
    Message.warning('该签名仍在运营商审核中，请先点「同步运营商」确认结果');
    return;
  }

  active.value = row;
  approveForm.provider_sign_id = row.provider_sign_id || '';
  approveForm.remark = '';
  approveVisible.value = true;
}

function openReject(row: SmsSignatureRecord): void {
  active.value = row;
  reasonForm.reason = '';
  rejectVisible.value = true;
}

function openOffline(row: SmsSignatureRecord): void {
  active.value = row;
  reasonForm.reason = '';
  offlineVisible.value = true;
}

async function submitApprove(): Promise<boolean> {
  const row = active.value;

  if (!row) return false;

  if (!approveForm.provider_sign_id.trim()) {
    Message.warning('请填写上游签名 ID，否则审核通过后签名仍不可发送');
    return false;
  }

  submitting.value = true;
  try {
    await smsApi.approveSignature(row.id, {
      provider_sign_id: approveForm.provider_sign_id.trim(),
      remark: approveForm.remark.trim() || undefined,
    });
    Message.success('已审核通过');
    await loadList();
    return true;
  } catch (err) {
    Message.error(errorMessage(err, '审核失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}

async function submitReject(): Promise<boolean> {
  const row = active.value;

  if (!row) return false;

  if (reasonForm.reason.trim().length < 2) {
    Message.warning('请填写驳回原因');
    return false;
  }

  submitting.value = true;
  try {
    await smsApi.rejectSignature(row.id, { reason: reasonForm.reason.trim() });
    Message.success('已驳回');
    await loadList();
    return true;
  } catch (err) {
    Message.error(errorMessage(err, '驳回失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}

async function submitOffline(): Promise<boolean> {
  const row = active.value;

  if (!row) return false;

  if (!reasonForm.reason.trim()) {
    Message.warning('请填写下线原因');
    return false;
  }

  submitting.value = true;
  try {
    await smsApi.offlineSignature(row.id, { reason: reasonForm.reason.trim() });
    Message.success('签名已下线');
    await loadList();
    return true;
  } catch (err) {
    Message.error(errorMessage(err, '下线失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}

onMounted(() => {
  void loadList();
});
</script>
<style scoped lang="less">
@import '../styles/filters.less';

.sms-summary {
  color: var(--color-text-3);
  font-size: 13px;

  strong {
    color: var(--color-text-1);
    font-variant-numeric: tabular-nums;
  }
}

.sms-sign {
  display: flex;
  flex-direction: column;
  gap: 2px;

  span {
    color: var(--color-text-3);
    font-size: 12px;
  }

  &__reject {
    color: rgb(var(--danger-6));
  }
}

/* 审核弹窗里的纯文本展示（申请说明可能较长，用禁用输入框会被截断） */
.sms-text {
  display: block;
  color: var(--color-text-1);
  line-height: 22px;
  white-space: pre-wrap;
  overflow-wrap: break-word;
}
</style>
