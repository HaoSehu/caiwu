<template>
  <div class="verification-panel">
    <template v-if="activePane === 'list'">
      <list-page-layout
        class="verification-list-layout"
        :mobile-view="isMobile ? 'card' : undefined"
        :loading="listLoading"
        :empty="!listLoading && !list.length"
        :empty-text="hasActiveFilters ? '未找到匹配结果' : '暂无实名认证记录'"
        :error="Boolean(error)"
        :error-text="error || undefined"
        @retry="loadList"
      >
        <template #filter>
          <a-input
            v-model="filters.keyword"
            class="verification-filter-keyword"
            allow-clear
            placeholder="搜索用户名 / 真实姓名 / 手机号 / 身份证"
            @press-enter="handleSearch"
            @clear="handleSearch"
          >
            <template #suffix><icon-search /></template>
          </a-input>
          <a-select
            v-model="quickStatus"
            class="verification-filter-status"
            placeholder="状态筛选"
            @change="(value: unknown) => handleQuickStatusChange(value as string)"
          >
            <a-option label="全部" value="all" />
            <a-option label="待认证" value="pending" />
            <a-option label="成功" value="success" />
            <a-option label="失败" value="failed" />
          </a-select>
        </template>
        <template #filter-actions>
          <a-button type="primary" @click="handleSearch">查询</a-button>
          <a-button @click="handleReset">重置</a-button>
        </template>

        <!-- 桌面端表格 / 手机端卡片两套形态（三态与手机形态标记由骨架统一提供） -->
        <a-table
          v-if="!isMobile"
          class="verification-table"
          row-key="id"
          :data="list"
          :columns="columns"
          :hoverable="true"
          :bordered="false"
          aria-label="实名认证列表"
          :pagination="false"
        >
          <template #displayName="{ record }">{{ record.display_name || '-' }}</template>
          <template #realName="{ record }">
            <div class="stack-cell">
              <strong>{{ record.real_name || '-' }}</strong>
              <span>{{ record.id_card || record.id_card_masked || '-' }}</span>
            </div>
          </template>
          <template #method="{ record }">
            <div class="stack-cell">
              <strong>{{ verificationMethodLabel(record) }}</strong>
              <span>{{ record.verification_type_label || '-' }}</span>
            </div>
          </template>
          <template #status="{ record }">
            <div class="stack-cell">
              <a-tag :color="arcoTagColor(verificationStatusTheme(record))">{{
                verificationStatusLabel(record)
              }}</a-tag>
              <span class="verification-reason" :title="String(record.reason || '')">
                {{ record.reason || '-' }}
              </span>
            </div>
          </template>
          <template #createdAt="{ record }">{{ formatDateTime(record.created_at) }}</template>
          <template #operation="{ record }">
            <a-space size="small" wrap>
              <a-button size="small" type="primary" @click="openDetail(record)">查看</a-button>
              <a-button size="small" type="outline" @click="openHistory(record)">历史记录</a-button>
              <a-button
                v-if="canReject(record)"
                size="small"
                :loading="actionLoadingId === record.id"
                status="danger"
                type="text"
                @click="openReject(record)"
              >
                驳回
              </a-button>
            </a-space>
          </template>
        </a-table>

        <div v-else class="verification-mobile-list">
          <div v-if="list.length" class="verification-mobile-stack">
            <article v-for="row in list" :key="row.id" class="verification-mobile-card">
              <div class="verification-mobile-card__head">
                <strong>{{ row.display_name || row.real_name || '-' }}</strong>
                <a-tag :color="arcoTagColor(verificationStatusTheme(row))">{{ verificationStatusLabel(row) }}</a-tag>
              </div>
              <dl class="verification-mobile-card__meta">
                <div>
                  <dt>实名名称</dt>
                  <dd>{{ row.real_name || '-' }}</dd>
                </div>
                <div>
                  <dt>身份证号码</dt>
                  <dd>{{ row.id_card || row.id_card_masked || '-' }}</dd>
                </div>
                <div>
                  <dt>认证方式</dt>
                  <dd>{{ verificationMethodLabel(row) }}</dd>
                </div>
                <div>
                  <dt>提交时间</dt>
                  <dd>{{ formatDateTime(row.created_at) }}</dd>
                </div>
              </dl>
              <div class="verification-mobile-card__actions">
                <a-button size="small" type="primary" @click="openDetail(row)">查看</a-button>
                <a-button size="small" type="outline" @click="openHistory(row)">历史记录</a-button>
                <a-button v-if="canReject(row)" size="small" status="danger" type="outline" @click="openReject(row)">
                  驳回
                </a-button>
              </div>
            </article>
          </div>
        </div>

        <template #pagination>
          <a-pagination
            v-if="total > 0"
            :current="pagination.page"
            :page-size="pagination.page_size"
            :total="total"
            :page-size-options="pagination.pageSizeOptions"
            :show-jumper="!isMobile"
            @change="(current: number) => handlePaginationChange({ current, pageSize: pagination.page_size })"
          />
        </template>
      </list-page-layout>
    </template>

    <form-page-layout
      v-else-if="activePane === 'manage'"
      class="verification-form-layout"
      :mobile-view="isMobile ? 'form' : undefined"
    >
      <a-card :bordered="false" class="general-card verification-form-card" title="费用设置">
        <!-- 页面自持 a-form ref：费用保存前需 validate()，骨架未暴露内部 form 实例 -->
        <a-form ref="feeFormRef" :model="feeForm" :rules="feeRules" layout="vertical">
          <a-form-item label="免费认证次数" field="free_attempts">
            <a-input-number v-model="feeForm.free_attempts" :min="0" :max="10" />
            <template #extra>每个用户可免费进行实名认证的次数。</template>
          </a-form-item>
          <a-form-item label="失败后再次认证费用" field="retry_fee">
            <a-input-number v-model="feeForm.retry_fee" :min="0" :precision="2" :step="0.5" />
            <template #extra>超过免费次数后，每次再次认证收取的费用。</template>
          </a-form-item>
        </a-form>
      </a-card>

      <template #actions>
        <a-button :loading="feeLoading" type="primary" @click="saveFeeSettings">保存费用设置</a-button>
      </template>
    </form-page-layout>

    <a-drawer
      v-model:visible="detailVisible"
      width="min(560px, calc(100vw - 32px))"
      title="实名认证详情"
      :footer="false"
      @close="closeVerificationDetail"
    >
      <a-spin :loading="detailLoading">
        <a-descriptions :column="1" bordered>
          <a-descriptions-item label="用户名称">{{ formatDetailValue(detail.display_name) }}</a-descriptions-item>
          <a-descriptions-item label="真实姓名">{{ formatDetailValue(detail.real_name) }}</a-descriptions-item>
          <a-descriptions-item label="认证方式">{{
            formatDetailValue(detail.verification_method_label)
          }}</a-descriptions-item>
          <a-descriptions-item label="认证类型">{{
            formatDetailValue(detail.verification_type_label)
          }}</a-descriptions-item>
          <a-descriptions-item label="证件类型">{{
            formatDetailValue(detail.document_type_label)
          }}</a-descriptions-item>
          <a-descriptions-item label="身份地区">{{
            formatDetailValue(detail.identity_region_label)
          }}</a-descriptions-item>
          <a-descriptions-item label="证件号码">{{
            formatDetailValue(detail.id_card || detail.id_card_masked)
          }}</a-descriptions-item>
          <a-descriptions-item label="接口单号">{{
            formatDetailValue(detail.verification_certify_id)
          }}</a-descriptions-item>
          <a-descriptions-item label="状态说明">{{
            formatDetailValue(detail.verification_message)
          }}</a-descriptions-item>
        </a-descriptions>
        <div class="verification-drawer-actions">
          <a-button type="outline" @click="closeVerificationDetail">
            <template #icon><icon-left /></template>
            返回
          </a-button>
        </div>
      </a-spin>
    </a-drawer>

    <a-drawer
      v-model:visible="historyVisible"
      width="min(620px, calc(100vw - 32px))"
      :title="historyTitle"
      :footer="false"
      @close="closeVerificationHistory"
    >
      <a-spin :loading="historyLoading">
        <a-table
          row-key="id"
          :data="historyList"
          :columns="historyColumns"
          :loading="historyLoading"
          aria-label="认证历史列表"
          :pagination="false"
        >
          <template #empty>
            <a-empty description="暂无认证历史" />
          </template>
          <template #id_card="{ record }">{{ record.id_card || record.id_card_masked || '-' }}</template>
          <template #historyStatus="{ record }">
            <a-tag :color="arcoTagColor(verificationStatusTheme(record))">{{ verificationStatusLabel(record) }}</a-tag>
          </template>
          <template #submittedAt="{ record }">{{ formatDateTime(record.submitted_at || record.created_at) }}</template>
        </a-table>
        <div class="verification-drawer-actions">
          <a-button type="outline" @click="closeVerificationHistory">
            <template #icon><icon-left /></template>
            返回
          </a-button>
        </div>
      </a-spin>
    </a-drawer>

    <a-modal
      v-model:visible="rejectVisible"
      title="驳回实名"
      width="min(460px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="Boolean(actionLoadingId)"
      @ok="handleReject"
    >
      <p class="verification-help">请输入驳回原因，提交后会解除当前实名认证状态。</p>
      <a-textarea v-model="rejectReason" placeholder="请输入驳回原因" :autosize="{ minRows: 3, maxRows: 6 }" />
    </a-modal>
  </div>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { IconLeft, IconSearch } from '@arco-design/web-vue/es/icon';
import { onMounted, reactive, ref, watch } from 'vue';
import { useRoute } from 'vue-router';

import type { VerificationRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import FormPageLayout from '@/components/layout/FormPageLayout.vue';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { useUserStore } from '@/store';
import { arcoTagColor } from '@/utils/arcoStatus';
import { formatDateTime } from '@/utils/format';
import { required } from '@/utils/formRules';
import { errorMessage } from '@/utils/userMessage';

const userStore = useUserStore();
const route = useRoute();
const validPanes = ['list', 'manage'] as const;
type VerificationPane = (typeof validPanes)[number];
const activePane = ref<VerificationPane>(resolveRoutePane());
// 手机端形态契约：详情/表单类标记只在手机断点渲染，桌面端保持无属性
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const feeLoading = ref(false);
const actionLoadingId = ref<number | string | null>(null);
const quickStatus = ref('all');

interface VerificationFilter {
  keyword: string;
}

// quickStatus 单控件映射多参数（success 双参数）留在页面自定义，引擎只接管 keyword/分页/列表状态
const {
  filters,
  list,
  total,
  loading: listLoading,
  error,
  pagination,
  loadList,
  handleSearch,
  resetFilters: engineResetFilters,
  handlePaginationChange,
  hasActiveFilters,
} = useListPage<VerificationFilter, VerificationRecord>({
  defaultFilters: { keyword: '' },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载实名认证列表失败')),
  fetch: (params) => {
    const requestParams: Record<string, number | string> = {
      page: params.page,
      page_size: params.page_size,
    };
    if (String(params.keyword || '').trim()) requestParams.keyword = String(params.keyword).trim();
    if (quickStatus.value === 'success') {
      requestParams.verification_status = 2;
      requestParams.is_verified = 1;
    } else if (quickStatus.value === 'pending') {
      requestParams.verification_status = 1;
    } else if (quickStatus.value === 'failed') {
      requestParams.verification_status = 3;
    }
    return adminApi.verifications.list(requestParams);
  },
});

const feeFormRef = ref<FormInstance>();
const feeForm = reactive({
  free_attempts: 3,
  retry_fee: 2,
});

const detailVisible = ref(false);
const detailLoading = ref(false);
const detail = ref<Partial<VerificationRecord>>({});
const historyVisible = ref(false);
const historyLoading = ref(false);
const historyTitle = ref('历史记录');
const historyList = ref<VerificationRecord[]>([]);
const rejectVisible = ref(false);
const rejectRow = ref<VerificationRecord | null>(null);
const rejectReason = ref('');
const summaryConfig = reactive<Record<string, unknown>>({});

// 列宽收敛（1440 可用 1138px，原声明合计 1420px）：
// - 删 ID 列（行操作自带 id，列表无按 ID 检索口径）
// - 实名名称 + 证件号合并（同一自然人身份证据，证号 18 位实测 148px 需 180 列）
// - 认证方式 + 认证类型合并双行
// - 状态与原因拆成两行：原实现把 350px 的「认证失败：…」塞进一个 tag，必被截断
const columns: TableColumnData[] = [
  { title: '姓名', dataIndex: 'displayName', width: 120, slotName: 'displayName' },
  { title: '实名 / 证件号', dataIndex: 'realName', width: 180, slotName: 'realName' },
  { title: '认证方式 / 类型', dataIndex: 'method', width: 160, slotName: 'method' },
  { title: '状态 / 原因', dataIndex: 'status', width: 200, slotName: 'status' },
  { title: '提交时间', dataIndex: 'createdAt', width: 170, slotName: 'createdAt' },
  { title: '操作', dataIndex: 'operation', width: 250, slotName: 'operation' },
];

const historyColumns: TableColumnData[] = [
  { title: '真实姓名', dataIndex: 'real_name', width: 150 },
  { title: '身份证号码', dataIndex: 'id_card', width: 180, slotName: 'id_card' },
  { title: '状态', dataIndex: 'historyStatus', width: 150, slotName: 'historyStatus' },
  { title: '提交时间', dataIndex: 'submittedAt', width: 180, slotName: 'submittedAt' },
];

const feeRules: Record<string, FieldRule[]> = {
  free_attempts: [required('请输入免费认证次数')],
  retry_fee: [required('请输入再次认证费用')],
};

function normalizePane(value: unknown): VerificationPane | null {
  const pane = Array.isArray(value) ? value[0] : value;
  return validPanes.includes(pane as VerificationPane) ? (pane as VerificationPane) : null;
}

function resolveRoutePane(): VerificationPane {
  return normalizePane(route.query.tab) || normalizePane(route.meta.verificationPane) || 'list';
}

watch(
  () => [route.path, route.query.tab, route.meta.verificationPane],
  () => {
    activePane.value = resolveRoutePane();
  },
);

async function loadSummary() {
  try {
    const response = await adminApi.verifications.summary();
    const config = response.config || {};
    Object.keys(summaryConfig).forEach((key) => delete summaryConfig[key]);
    Object.assign(summaryConfig, config);
    feeForm.free_attempts = Number(config.free_attempts ?? 0);
    feeForm.retry_fee = Number(config.retry_fee ?? config.amount ?? 0);
  } catch {
    Object.keys(summaryConfig).forEach((key) => delete summaryConfig[key]);
    Object.assign(summaryConfig, {});
  }
}

function handleQuickStatusChange(value: string | number) {
  quickStatus.value = String(value || 'all');
  handleSearch();
}

function handleReset() {
  quickStatus.value = 'all';
  engineResetFilters();
}

function verificationMethodLabel(row: VerificationRecord) {
  if (!hasVerificationRecord(row)) return '-';
  const bizCode = String(summaryConfig.verification_biz_code || 'FACE');
  const labels: Record<string, string> = {
    FACE: '人脸识别',
    CERT_PHOTO: '证照认证',
    CERT_PHOTO_FACE: '证照+人脸',
    SMART_FACE: '快捷认证',
  };
  return row.verification_method_label || labels[bizCode] || '人脸识别';
}

function hasVerificationRecord(row: VerificationRecord) {
  return Number(row.verification_status || 0) > 0 || Boolean(row.real_name) || Boolean(row.id_card_masked);
}

function verificationStatusLabel(row: VerificationRecord) {
  const status = Number(row.verification_status || 0);
  const message = normalizeVerificationMessage(row.verification_message);
  if (status === 2) return '认证成功';
  if (status === 3) return message ? `认证失败：${message}` : '认证失败';
  if (status === 5) return message ? `已驳回：${message}` : '已驳回';
  if (status === 1 || status === 4) return '待认证';
  return message || '未提交认证';
}

function verificationStatusTheme(row: VerificationRecord): 'default' | 'success' | 'primary' | 'warning' | 'danger' {
  const status = Number(row.verification_status || 0);
  if (status === 2) return 'success';
  if (status === 3 || status === 5) return 'danger';
  if (status === 1 || status === 4) return 'warning';
  return 'default';
}

function normalizeVerificationMessage(message?: string) {
  const normalized = String(message || '').trim();
  if (!normalized || normalized === '0' || normalized === '1' || normalized === '等待认证' || normalized === '待认证') {
    return '';
  }
  return normalized.toLowerCase() === 'null' ? '' : normalized;
}

function canReject(row: VerificationRecord) {
  const permissions = userStore.userInfo?.permissions || [];
  return (
    (permissions.includes('*') || permissions.includes('verification.unbind')) &&
    Number(row.verification_status || 0) === 2
  );
}

async function openDetail(row: VerificationRecord) {
  detailVisible.value = true;
  detailLoading.value = true;
  detail.value = { ...row };
  try {
    detail.value = await adminApi.verifications.detail(row.id);
  } catch (error) {
    Message.error(errorMessage(error, '加载实名详情失败'));
  } finally {
    detailLoading.value = false;
  }
}

async function openHistory(row: VerificationRecord) {
  historyVisible.value = true;
  historyLoading.value = true;
  historyTitle.value = row.display_name ? `历史记录(${row.display_name})` : '历史记录';
  historyList.value = [];
  try {
    const response = await adminApi.verifications.history(row.id);
    historyTitle.value = response.user_name ? `历史记录(${response.user_name})` : historyTitle.value;
    historyList.value = response.list?.length ? response.list : [row];
  } catch (error) {
    Message.error(errorMessage(error, '加载历史记录失败'));
  } finally {
    historyLoading.value = false;
  }
}

function closeVerificationDetail() {
  detailVisible.value = false;
}

function closeVerificationHistory() {
  historyVisible.value = false;
}

function openReject(row: VerificationRecord) {
  rejectRow.value = row;
  rejectReason.value = '';
  rejectVisible.value = true;
}

async function handleReject() {
  if (!rejectRow.value) return;
  const reason = rejectReason.value.trim();
  if (!reason) {
    Message.error('请输入驳回原因');
    return;
  }

  actionLoadingId.value = rejectRow.value.id;
  try {
    await adminApi.verifications.unbind(rejectRow.value.id, { reject_reason: reason });
    Message.success('操作成功');
    rejectVisible.value = false;
    // 解绑已写入；刷新失败不得回退成「操作失败」，避免管理员重复操作
    try {
      await Promise.all([loadList(), loadSummary()]);
    } catch {
      Message.warning('操作已成功，但列表刷新失败，请手动刷新查看');
    }
  } catch (error) {
    Message.error(errorMessage(error, '驳回失败，请稍后重试'));
  } finally {
    actionLoadingId.value = null;
  }
}

async function saveFeeSettings() {
  const result = await feeFormRef.value?.validate?.();
  if (result && Object.keys(result).length) return;
  feeLoading.value = true;
  try {
    const plugin = await resolveActiveVerificationPlugin();
    if (!plugin?.id) {
      Message.error('请先在插件管理中安装并启用实名认证插件');
      return;
    }

    const detail = await adminApi.plugins.detail(plugin.id);
    const retryFee = Math.max(0, Number(feeForm.retry_fee || 0));
    await adminApi.plugins.updateConfig(plugin.id, {
      ...(detail.config || {}),
      free_times: Math.max(0, Number(feeForm.free_attempts || 0)),
      amount: retryFee,
      charge_enabled: retryFee > 0,
    });
    Message.success('费用设置已保存');
    // loadSummary 自身已 try/catch 吞错并降级为空态，从不抛出：保存成功不受其影响
    await loadSummary();
  } catch (error) {
    Message.error(errorMessage(error, '费用设置保存失败，请稍后重试'));
  } finally {
    feeLoading.value = false;
  }
}

async function resolveActiveVerificationPlugin() {
  const response = await adminApi.plugins.list({ domain: 'verification' });
  return (response.list || []).find((item) => item.is_enabled && item.id) || null;
}

function formatDetailValue(value?: string | number | null) {
  if (value === undefined || value === null || value === '') return '-';
  return value;
}

onMounted(() => {
  // 列表由引擎自动加载，此处只补费用设置与认证方式兜底配置
  loadSummary();
});
</script>
<style scoped lang="less">
// 状态原因：单行省略，全文由 title 提供（原实现整串塞进 tag，必然截断）
.verification-reason {
  overflow: hidden;
  max-width: 100%;
  color: var(--color-text-3);
  font-size: 12px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.verification-panel {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.verification-filter-keyword {
  flex: 1 1 260px;
  max-width: 420px;
  min-width: 200px;
}

.verification-filter-status {
  flex: 0 0 160px;
}

/* 费用设置：与改造前一致的单列限宽（骨架只负责竖排与底部操作条） */
.verification-form-card {
  max-width: 640px;
}

.verification-help {
  margin: 8px 0 0;
  color: var(--color-text-2);
  font-size: 14px;
}

.verification-mobile-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.verification-mobile-stack {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.verification-mobile-card {
  overflow: hidden;
  border: 1px solid var(--color-border-2);
  border-radius: var(--border-radius-small);
  background: var(--color-bg-2);
}

.verification-mobile-card__head {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: center;
  gap: 8px;
  min-height: 42px;
  border-bottom: 1px solid var(--color-border-2);
  padding: 9px 10px;
}

.verification-mobile-card__head strong {
  overflow: hidden;
  color: var(--color-text-1);
  font-size: 14px;
  font-weight: 600;
  line-height: 20px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.verification-mobile-card__actions {
  display: flex;
  align-items: center;
  gap: 8px;
  border-top: 1px solid var(--color-border-2);
  padding: 8px 10px;
}

.verification-mobile-card__actions .arco-btn {
  flex: 1 1 0;
  min-width: 0;
}

.verification-mobile-card .arco-tag {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  box-sizing: border-box;
  min-width: 44px;
  padding-right: 8px;
  padding-left: 8px;
}

.verification-mobile-card__meta {
  display: grid;
  grid-template-columns: 1fr;
  gap: 0;
  margin: 0;
  padding: 7px 10px 8px;
}

.verification-mobile-card__meta div {
  display: grid;
  grid-template-columns: 72px minmax(0, 1fr);
  align-items: center;
  min-width: 0;
  padding: 3px 0;
}

.verification-mobile-card__meta dt {
  color: var(--color-text-3);
  font-size: 12px;
  line-height: 20px;
}

.verification-mobile-card__meta dd {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  min-width: 0;
  margin: 0;
  overflow: hidden;
  color: var(--color-text-1);
  font-size: 14px;
  line-height: 20px;
  text-align: right;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.verification-drawer-actions {
  position: sticky;
  bottom: 0;
  display: flex;
  justify-content: flex-end;
  margin: 16px -24px -24px;
  padding: 12px 24px;
  border-top: 1px solid var(--color-border-2);
  background: var(--color-bg-2);
}

@media (max-width: 767.98px) {
  .verification-filter-keyword,
  .verification-filter-status {
    width: 100%;
    flex: none;
  }

  .verification-mobile-card__actions {
    flex-wrap: wrap;
    align-items: center;
  }

  .verification-mobile-card__actions .arco-btn {
    width: auto;
    margin-left: 0;
  }

  .verification-drawer-actions {
    margin-right: -16px;
    margin-left: -16px;
    padding-right: 16px;
    padding-left: 16px;
  }

  .verification-drawer-actions .arco-btn {
    width: 100%;
  }
}
</style>
