<template>
  <page-container>
    <a-card :bordered="false" class="sms-template-tabs">
      <a-tabs v-model:active-key="activeTab" @change="onTabChange">
        <a-tab-pane key="tenant" title="租户模板审核" />
        <a-tab-pane key="platform" title="免审核模板" />
      </a-tabs>
    </a-card>

    <list-page-layout
      :loading="skeletonLoading"
      :empty="skeletonEmpty"
      :empty-text="skeletonEmptyText"
      @retry="reloadActive"
    >
      <template #filter>
        <a-form-item v-if="isTenantTab" field="status" label="状态">
          <a-select v-model="filters.status" class="sms-filter__select" placeholder="全部状态" allow-clear>
            <a-option value="pending">审核中</a-option>
            <a-option value="approved">已通过</a-option>
            <a-option value="rejected">已驳回</a-option>
            <a-option value="offline">已下线</a-option>
          </a-select>
        </a-form-item>
        <a-form-item v-if="isTenantTab" field="keyword" label="关键字">
          <a-input
            v-model="filters.keyword"
            class="sms-filter__keyword"
            placeholder="模板名称 / 正文"
            allow-clear
            @press-enter="search"
          />
        </a-form-item>
        <a-form-item v-if="isTenantTab" field="user_id" label="用户 ID">
          <a-input v-model="filters.user_id" class="sms-filter__id" placeholder="精确匹配" allow-clear />
        </a-form-item>
        <a-form-item v-if="!isTenantTab" field="platform_keyword" label="关键字">
          <a-input
            v-model="platformKeyword"
            class="sms-filter__keyword"
            placeholder="模板名称 / 正文"
            allow-clear
            @press-enter="reloadActive"
          />
        </a-form-item>
      </template>

      <template #filter-actions>
        <template v-if="isTenantTab">
          <a-button type="primary" @click="search">查询</a-button>
          <a-button @click="reset">重置</a-button>
        </template>
        <a-button v-else @click="loadPlatform">刷新</a-button>
      </template>

      <template #toolbar>
        <div v-if="isTenantTab" class="sms-summary">
          <button
            type="button"
            class="sms-summary__item"
            :class="{ 'sms-summary__item--active': filters.status === 'pending' }"
            @click="applyStatus('pending')"
          >
            审核中 <strong>{{ summary.pending }}</strong>
          </button>
          <button
            type="button"
            class="sms-summary__item"
            :class="{ 'sms-summary__item--active': filters.status === 'approved' }"
            @click="applyStatus('approved')"
          >
            已通过 <strong>{{ summary.approved }}</strong>
          </button>
          <button
            type="button"
            class="sms-summary__item"
            :class="{ 'sms-summary__item--active': filters.status === 'rejected' }"
            @click="applyStatus('rejected')"
          >
            已驳回 <strong>{{ summary.rejected }}</strong>
          </button>
          <button
            type="button"
            class="sms-summary__item"
            :class="{ 'sms-summary__item--active': filters.status === 'offline' }"
            @click="applyStatus('offline')"
          >
            已下线 <strong>{{ summary.offline }}</strong>
          </button>
        </div>
        <p v-else class="sms-hint">平台模板免审核，创建后所有租户可直接在发送时选用；修改会立即对所有租户生效。</p>
      </template>

      <template #toolbar-right>
        <a-button v-if="isTenantTab" type="outline" :loading="syncingAll" @click="syncAll"> 同步运营商状态 </a-button>
        <a-button v-else type="primary" @click="openPlatformCreate">新增平台模板</a-button>
      </template>

      <a-table
        v-if="isTenantTab"
        row-key="id"
        :data="list"
        :columns="tenantColumns"
        :pagination="pagination"
        :scroll="{ x: 1100 }"
        @page-change="onPageChange"
        @page-size-change="onPageSizeChange"
      >
        <template #template="{ record }">
          <div class="sms-cell">
            <strong class="sms-cell__title">{{ record.name }}</strong>
            <span class="sms-cell__meta">ID {{ record.id }} · {{ record.scene_label }}</span>
          </div>
        </template>
        <template #user="{ record }">
          <div class="sms-cell">
            <strong>{{ record.user?.nickname || `用户 #${record.user_id}` }}</strong>
            <span class="sms-cell__meta">{{ record.user?.email || '--' }}</span>
          </div>
        </template>
        <template #status="{ record }">
          <div class="sms-cell">
            <a-tag :color="statusColor(record.status)" size="small">{{ record.status_label }}</a-tag>
            <span v-if="record.reject_reason" class="sms-cell__danger">{{ record.reject_reason }}</span>
          </div>
        </template>
        <template #providerStatus="{ record }">
          <div class="sms-cell">
            <a-tag :color="providerReviewColor(record)" size="small">{{ record.provider_review_label }}</a-tag>
            <span v-if="record.provider_review_required && record.provider_status_text" class="sms-cell__meta">
              {{ record.provider_status_text }}
            </span>
            <span v-if="record.provider_reason" class="sms-cell__danger">{{ record.provider_reason }}</span>
          </div>
        </template>
        <template #time="{ record }">
          <div class="sms-cell">
            <span class="sms-cell__meta">提交 {{ record.submitted_at || '--' }}</span>
            <span class="sms-cell__meta">审核 {{ record.reviewed_at || '--' }}</span>
          </div>
        </template>
        <template #operations="{ record }">
          <a-space size="mini">
            <a-button type="text" size="mini" @click="openDetail(record)">查看</a-button>
            <a-button
              v-if="canSync(record)"
              type="text"
              size="mini"
              :loading="syncingId === record.id"
              @click="syncRow(record)"
            >
              同步运营商
            </a-button>
            <a-button v-if="record.status === 'pending'" type="text" size="mini" @click="approve(record)">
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

      <a-table
        v-else
        row-key="id"
        :data="filteredPlatformList"
        :columns="platformColumns"
        :pagination="false"
        :scroll="{ x: 1080 }"
      >
        <template #template="{ record }">
          <div class="sms-cell">
            <strong class="sms-cell__title">{{ record.name }}</strong>
            <span class="sms-cell__meta">ID {{ record.id }} · {{ record.scene_label }}</span>
          </div>
        </template>
        <template #variables="{ record }">
          <span class="sms-cell__meta">{{ record.variables.length ? record.variables.join('、') : '无' }}</span>
        </template>
        <template #operations="{ record }">
          <a-space size="mini">
            <a-button type="text" size="mini" @click="openPlatformEdit(record)">编辑</a-button>
            <a-popconfirm content="删除后租户将无法再选用该模板，确认删除？" @ok="removePlatform(record)">
              <a-button type="text" size="mini" status="danger">删除</a-button>
            </a-popconfirm>
          </a-space>
        </template>
      </a-table>

      <template #empty-action>
        <a-button v-if="isTenantTab && hasActiveFilters()" @click="reset">重置筛选条件</a-button>
        <a-button v-else-if="!isTenantTab" type="primary" @click="openPlatformCreate">新增平台模板</a-button>
      </template>
    </list-page-layout>

    <!-- 详情 -->
    <a-modal v-model:visible="detailVisible" title="模板详情" :footer="false" width="640px">
      <a-descriptions v-if="detailRow" :column="1" bordered size="medium">
        <a-descriptions-item label="模板名称">{{ detailRow.name }}</a-descriptions-item>
        <a-descriptions-item label="模板 ID">{{ detailRow.id }}</a-descriptions-item>
        <a-descriptions-item label="场景">{{ detailRow.scene_label }}</a-descriptions-item>
        <a-descriptions-item label="正文">
          <span class="sms-content">{{ detailRow.content }}</span>
        </a-descriptions-item>
        <a-descriptions-item label="变量">
          {{ detailRow.variables.length ? detailRow.variables.join('、') : '无' }}
        </a-descriptions-item>
        <a-descriptions-item label="申请说明">{{ detailRow.remark || '--' }}</a-descriptions-item>
        <a-descriptions-item label="平台审核">
          <a-tag :color="statusColor(detailRow.status)" size="small">{{ detailRow.status_label }}</a-tag>
        </a-descriptions-item>
        <a-descriptions-item label="运营商审核">
          <a-tag :color="providerReviewColor(detailRow)" size="small">{{ detailRow.provider_review_label }}</a-tag>
        </a-descriptions-item>
        <a-descriptions-item label="运营商模板 ID">{{ detailRow.provider_template_id || '--' }}</a-descriptions-item>
        <a-descriptions-item v-if="detailRow.reject_reason" label="驳回原因">
          <span class="sms-cell__danger">{{ detailRow.reject_reason }}</span>
        </a-descriptions-item>
        <a-descriptions-item label="提交时间">{{ detailRow.submitted_at || '--' }}</a-descriptions-item>
        <a-descriptions-item label="审核时间">{{ detailRow.reviewed_at || '--' }}</a-descriptions-item>
      </a-descriptions>
    </a-modal>

    <!-- 驳回 / 下线 -->
    <a-modal
      v-model:visible="reasonVisible"
      :title="reasonMode === 'reject' ? '驳回模板' : '强制下线模板'"
      :ok-loading="submitting"
      :on-before-ok="submitReason"
    >
      <a-form :model="reasonForm" layout="vertical">
        <a-form-item :label="reasonMode === 'reject' ? '驳回原因' : '下线原因'" required>
          <a-textarea v-model="reasonForm.reason" :max-length="500" show-word-limit :auto-size="{ minRows: 3 }" />
        </a-form-item>
      </a-form>
    </a-modal>

    <!-- 平台模板表单 -->
    <a-modal
      v-model:visible="platformFormVisible"
      :title="platformEditing ? '编辑平台模板' : '新增平台模板'"
      :ok-loading="platformSaving"
      :on-before-ok="submitPlatform"
    >
      <a-form :model="platformForm" layout="vertical">
        <a-form-item v-if="platformEditing" label="模板 ID" extra="系统分配，发送时用它引用，不可修改">
          <a-input :model-value="String(platformEditing.id)" disabled />
        </a-form-item>
        <a-form-item label="模板名称" required>
          <a-input v-model="platformForm.name" :maxlength="32" placeholder="例如：付款成功通知" />
        </a-form-item>
        <a-form-item label="使用场景" required>
          <a-select v-model="platformForm.scene" placeholder="请选择">
            <a-option value="verify">验证码</a-option>
            <a-option value="notify">通知</a-option>
            <a-option value="marketing">营销</a-option>
          </a-select>
        </a-form-item>
        <a-form-item label="正文" required extra="变量用 ${变量名}，例如：您的订单 ${no} 已付款成功。">
          <a-textarea v-model="platformForm.content" :max-length="1000" show-word-limit :auto-size="{ minRows: 4 }" />
        </a-form-item>
        <a-form-item label="说明">
          <a-input v-model="platformForm.remark" :maxlength="255" placeholder="选填" />
        </a-form-item>
      </a-form>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { computed, onMounted, reactive, ref } from 'vue';

import type { SmsTemplateRecord } from '@/api/admin/sms';
import { smsApi } from '@/api/admin/sms';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import { PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminSmsTemplates' });

const activeTab = ref('tenant');
const isTenantTab = computed(() => activeTab.value === 'tenant');

const list = ref<SmsTemplateRecord[]>([]);
const loading = ref(false);
const page = ref(1);
const pageSize = ref(20);
const total = ref(0);
const summary = reactive({ pending: 0, approved: 0, rejected: 0, offline: 0 });
const filters = reactive({ status: 'pending', keyword: '', user_id: '' });
const syncingId = ref<number | null>(null);
const syncingAll = ref(false);

const platformList = ref<SmsTemplateRecord[]>([]);
const platformLoading = ref(false);
const platformKeyword = ref('');

const detailVisible = ref(false);
const detailRow = ref<SmsTemplateRecord | null>(null);

const reasonVisible = ref(false);
const reasonMode = ref<'reject' | 'offline'>('reject');
const reasonTarget = ref<SmsTemplateRecord | null>(null);
const reasonForm = reactive({ reason: '' });
const submitting = ref(false);

const platformFormVisible = ref(false);
const platformEditing = ref<SmsTemplateRecord | null>(null);
const platformSaving = ref(false);
const platformForm = reactive({ name: '', scene: 'notify', content: '', remark: '' });

const tenantColumns: TableColumnData[] = [
  { title: '模板', slotName: 'template', width: 230 },
  { title: '租户', slotName: 'user', width: 170 },
  { title: '状态', slotName: 'status', width: 160 },
  { title: '运营商审核', slotName: 'providerStatus', width: 180 },
  { title: '时间', slotName: 'time', width: 170 },
  { title: '操作', slotName: 'operations', width: 190, fixed: 'right' },
];

const platformColumns: TableColumnData[] = [
  { title: '模板', slotName: 'template', width: 230 },
  { title: '正文', dataIndex: 'content', width: 340, ellipsis: true, tooltip: true },
  { title: '变量', slotName: 'variables', width: 130 },
  { title: '使用次数', dataIndex: 'usage_count', width: 90 },
  { title: '创建时间', dataIndex: 'created_at', width: 180 },
  { title: '操作', slotName: 'operations', width: 110, fixed: 'right' },
];

const pagination = computed(() => ({
  current: page.value,
  pageSize: pageSize.value,
  total: total.value,
  showTotal: true,
  showJumper: true,
  showPageSize: true,
  pageSizeOptions: PAGE_SIZE_OPTIONS,
}));

const filteredPlatformList = computed(() => {
  const keyword = platformKeyword.value.trim().toLowerCase();

  if (!keyword) return platformList.value;

  return platformList.value.filter(
    (item) => item.name.toLowerCase().includes(keyword) || item.content.toLowerCase().includes(keyword),
  );
});

/* 骨架三态：两个页签各自的加载/空态互不干扰 */
const skeletonLoading = computed(() => (isTenantTab.value ? loading.value : platformLoading.value));
const skeletonEmpty = computed(() => (isTenantTab.value ? list.value.length === 0 : platformList.value.length === 0));
const skeletonEmptyText = computed(() => {
  if (!isTenantTab.value) return '暂无免审核模板';

  return hasActiveFilters() ? '未找到匹配的模板' : '暂无待审核模板';
});

function hasActiveFilters(): boolean {
  return Boolean(filters.status !== 'pending' || filters.keyword.trim() || filters.user_id.trim());
}

function statusColor(status: string): string {
  if (status === 'approved') return 'green';
  if (status === 'pending') return 'orange';
  if (status === 'rejected') return 'red';

  return 'gray';
}

function providerReviewColor(record: SmsTemplateRecord | undefined): string {
  if (!record) return 'gray';
  if (!record.provider_review_required) return 'gray';
  if (record.provider_status === 'approved') return 'green';
  if (record.provider_status === 'pending' || record.provider_status === 'failed') return 'orange';
  if (record.provider_status === 'rejected' || record.provider_status === 'deleted') return 'red';

  return 'gray';
}

function canSync(record: SmsTemplateRecord): boolean {
  return record.provider_status === 'pending' || record.provider_status === 'failed';
}

async function loadList(): Promise<void> {
  loading.value = true;
  try {
    const params: Record<string, unknown> = {
      scope: 'tenant',
      page: page.value,
      page_size: pageSize.value,
    };
    if (filters.status) params.status = filters.status;
    if (filters.keyword.trim()) params.keyword = filters.keyword.trim();
    if (filters.user_id.trim()) params.user_id = filters.user_id.trim();

    const res = await smsApi.templates(params);
    list.value = Array.isArray(res?.list) ? res.list : [];
    total.value = Number(res?.total ?? 0);

    const stats = await smsApi.templateSummary();
    Object.assign(summary, {
      pending: Number(stats?.pending ?? 0),
      approved: Number(stats?.approved ?? 0),
      rejected: Number(stats?.rejected ?? 0),
      offline: Number(stats?.offline ?? 0),
    });
  } catch (err) {
    Message.error(errorMessage(err, '加载模板列表失败'));
    list.value = [];
    total.value = 0;
  } finally {
    loading.value = false;
  }
}

async function loadPlatform(): Promise<void> {
  platformLoading.value = true;
  try {
    // page_size 上限是后端 Pagination::MAX_PAGE_SIZE（100），传 200 会被 422 拒掉；
    // 平台模板由运营维护、数量可控，单页 100 足够。
    const res = await smsApi.templates({ scope: 'platform', page: 1, page_size: 100 });
    platformList.value = Array.isArray(res?.list) ? res.list : [];
  } catch (err) {
    Message.error(errorMessage(err, '加载平台模板失败'));
    platformList.value = [];
  } finally {
    platformLoading.value = false;
  }
}

function reloadActive(): void {
  if (isTenantTab.value) {
    void loadList();
  } else {
    void loadPlatform();
  }
}

function onTabChange(key: string | number): void {
  if (key === 'platform') {
    void loadPlatform();
  } else {
    void loadList();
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

/** 统计项直接当筛选器用：点「已通过」就切到已通过列表，少一次手动选状态 */
function applyStatus(status: string): void {
  filters.status = status;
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

function openDetail(record: SmsTemplateRecord): void {
  detailRow.value = record;
  detailVisible.value = true;
}

async function approve(record: SmsTemplateRecord): Promise<void> {
  if (record.provider_review_required && record.provider_status === 'pending') {
    Message.warning('该模板仍在运营商审核中，请先点「同步运营商」确认结果');
    return;
  }

  try {
    await smsApi.approveTemplate(record.id, {});
    Message.success('模板已通过审核');
    await loadList();
  } catch (err) {
    Message.error(errorMessage(err, '审核失败'));
  }
}

function openReject(record: SmsTemplateRecord): void {
  reasonTarget.value = record;
  reasonMode.value = 'reject';
  reasonForm.reason = '';
  reasonVisible.value = true;
}

function openOffline(record: SmsTemplateRecord): void {
  reasonTarget.value = record;
  reasonMode.value = 'offline';
  reasonForm.reason = '';
  reasonVisible.value = true;
}

async function submitReason(): Promise<boolean> {
  const target = reasonTarget.value;

  if (!target) return false;

  if (!reasonForm.reason.trim()) {
    Message.warning('请填写原因');
    return false;
  }

  submitting.value = true;
  try {
    if (reasonMode.value === 'reject') {
      await smsApi.rejectTemplate(target.id, { reason: reasonForm.reason.trim() });
      Message.success('模板已驳回');
    } else {
      await smsApi.offlineTemplate(target.id, { reason: reasonForm.reason.trim() });
      Message.success('模板已下线');
    }
    await loadList();
    return true;
  } catch (err) {
    Message.error(errorMessage(err, '操作失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}

async function syncRow(record: SmsTemplateRecord): Promise<void> {
  syncingId.value = record.id;
  try {
    await smsApi.syncTemplate(record.id);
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
    const res = await smsApi.syncAllTemplates();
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

function openPlatformCreate(): void {
  platformEditing.value = null;
  platformForm.name = '';
  platformForm.scene = 'notify';
  platformForm.content = '';
  platformForm.remark = '';
  platformFormVisible.value = true;
}

function openPlatformEdit(record: SmsTemplateRecord): void {
  platformEditing.value = record;
  platformForm.name = record.name;
  platformForm.scene = record.scene;
  platformForm.content = record.content;
  platformForm.remark = record.remark;
  platformFormVisible.value = true;
}

async function submitPlatform(): Promise<boolean> {
  if (platformForm.name.trim().length < 2) {
    Message.warning('模板名称至少 2 个字符');
    return false;
  }

  if (!platformForm.content.trim()) {
    Message.warning('请填写模板正文');
    return false;
  }

  platformSaving.value = true;
  try {
    if (platformEditing.value) {
      await smsApi.updatePlatformTemplate(platformEditing.value.id, {
        name: platformForm.name.trim(),
        scene: platformForm.scene,
        content: platformForm.content.trim(),
        remark: platformForm.remark.trim(),
      });
      Message.success('平台模板已更新');
    } else {
      await smsApi.createPlatformTemplate({
        name: platformForm.name.trim(),
        scene: platformForm.scene,
        content: platformForm.content.trim(),
        remark: platformForm.remark.trim(),
      });
      Message.success('平台模板已创建');
    }
    await loadPlatform();
    return true;
  } catch (err) {
    Message.error(errorMessage(err, '保存失败'));
    return false;
  } finally {
    platformSaving.value = false;
  }
}

async function removePlatform(record: SmsTemplateRecord): Promise<void> {
  try {
    await smsApi.deletePlatformTemplate(record.id);
    Message.success('平台模板已删除');
    await loadPlatform();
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

.sms-template-tabs {
  :deep(.arco-card-body) {
    padding: 0 20px;
  }

  :deep(.arco-tabs-nav::before) {
    display: none;
  }
}

.sms-summary {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.sms-summary__item {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 2px 10px;
  border: 1px solid var(--color-border-2);
  border-radius: 12px;
  background: var(--color-fill-1);
  color: var(--color-text-3);
  font-size: 12px;
  cursor: pointer;
  transition: all 0.2s;

  strong {
    color: var(--color-text-1);
    font-variant-numeric: tabular-nums;
  }

  &:hover {
    border-color: rgb(var(--primary-5));
    color: rgb(var(--primary-6));
  }
}

.sms-summary__item--active {
  border-color: rgb(var(--primary-6));
  background: var(--color-primary-light-1);
  color: rgb(var(--primary-6));

  strong {
    color: rgb(var(--primary-6));
  }
}

.sms-hint {
  margin: 0;
  color: var(--color-text-3);
  font-size: 12px;
  line-height: 22px;
}

.sms-cell {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}

.sms-cell__title {
  color: var(--color-text-1);
  font-weight: 600;
}

.sms-cell__meta {
  color: var(--color-text-3);
  font-size: 12px;
  overflow-wrap: break-word;
}

.sms-cell__danger {
  color: rgb(var(--danger-6));
  font-size: 12px;
  overflow-wrap: break-word;
}

.sms-content {
  white-space: pre-wrap;
  overflow-wrap: break-word;
}

code {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}
</style>
