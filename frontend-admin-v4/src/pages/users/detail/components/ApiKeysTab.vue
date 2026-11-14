<template>
  <!-- 页签内列表：结构与 ListPageLayout 同构（筛选 → 分隔线 → 工具栏 → 表格 → 表格内分页）。
       外层白卡由用户详情页的 tabs 卡承担，这里不再套 a-card（禁止卡片套卡片）。 -->
  <div class="user-detail-tab">
    <a-form :model="state.filters" layout="inline" class="user-detail-tab__filter" @submit.prevent>
      <a-form-item>
        <a-input
          v-model="state.filters.keyword"
          class="user-detail-tab__filter-keyword"
          allow-clear
          placeholder="按名称或 API ID 搜索"
          @press-enter="search"
          @clear="search"
        >
          <template #prefix><icon-search /></template>
        </a-input>
      </a-form-item>
      <a-form-item>
        <a-select
          v-model="state.filters.status"
          class="user-detail-tab__filter-control"
          allow-clear
          placeholder="状态"
          @change="search"
        >
          <a-option label="启用中" value="active" />
          <a-option label="已禁用" value="disabled" />
          <a-option label="已过期" value="expired" />
        </a-select>
      </a-form-item>
    </a-form>

    <a-divider class="user-detail-tab__divider" />

    <div class="user-detail-tab__toolbar">
      <a-button :loading="state.loading" @click="load">
        <template #icon><icon-refresh /></template>
        刷新
      </a-button>
    </div>

    <div class="table-scroll">
      <a-table
        row-key="id"
        :data="state.list"
        :columns="columns"
        :loading="state.loading"
        :pagination="pagination"
        :bordered="false"
        :hoverable="true"
        aria-label="用户 API 密钥列表"
        @page-change="(page: number) => handlePageChange({ current: page, pageSize: pagination.pageSize } as any)"
      >
        <template #empty>
          <a-empty :description="hasActiveFilters ? '未找到匹配结果' : '该用户尚未创建 API 密钥'" />
        </template>
        <template #keyName="{ record }">
          <div class="stack-cell">
            <strong>{{ fieldValue(record.name) }}</strong>
            <span class="muted-text">{{ fieldValue(record.api_id) }}</span>
          </div>
        </template>
        <template #keyHint="{ record }">••••{{ fieldValue(record.secret_hint) }}</template>
        <template #keyScopes="{ record }">{{ scopeSummary(record.scopes) }}</template>
        <template #keyStatus="{ record }">
          <a-tag :color="arcoTagColor(statusTheme(record))">{{ statusLabel(record) }}</a-tag>
        </template>
        <template #keyLastUsed="{ record }">
          <div class="stack-cell">
            <span>{{ formatDateTime(record.last_used_at) }}</span>
            <span v-if="record.last_used_ip" class="muted-text">{{ record.last_used_ip }}</span>
          </div>
        </template>
        <template #keyCreated="{ record }">{{ formatDateTime(record.created_at) }}</template>
        <template #keyOperation="{ record }">
          <a-space size="mini">
            <a-button
              v-if="canManage && !isDisabled(record)"
              size="small"
              status="warning"
              type="text"
              @click="toggle(record, true)"
            >
              禁用
            </a-button>
            <a-button v-if="canManage && isDisabled(record)" size="small" type="text" @click="toggle(record, false)">
              启用
            </a-button>
            <a-button v-if="canManage" size="small" status="danger" type="text" @click="remove(record)">删除</a-button>
          </a-space>
        </template>
      </a-table>
    </div>
  </div>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconRefresh, IconSearch } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive } from 'vue';

import { userApi } from '@/api/user';
import { AdminPermissions } from '@/constants/permissions';
import { arcoTagColor } from '@/utils/arcoStatus';
import { fieldValue, formatDateTime } from '@/utils/format';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

/**
 * 管理端用户详情 · API 密钥标签。
 *
 * 只读检索 + 风控处置（禁用/启用/删除），不提供创建：
 * 密钥明文只能在用户本人创建时交付，管理端无法安全转交。
 */
const props = defineProps<{ userId: number | string }>();

const canManage = computed(() => hasAdminPermission(AdminPermissions.USER_MANAGE));

const SCOPE_LABELS: Record<string, string> = {
  'service:read': '实例查询',
  'service:operate': '实例运维',
  'network:read': '网络查询',
  'network:write': '网络变更',
  'billing:read': '账单查询',
  'key:read': '调用记录',
};

const state = reactive({
  loading: false,
  filters: { keyword: '', status: '' } as { keyword: string; status: string },
  page: 1,
  pageSize: 20,
  total: 0,
  list: [] as Record<string, unknown>[],
});

const hasActiveFilters = computed(() => state.filters.keyword !== '' || state.filters.status !== '');

const columns: TableColumnData[] = [
  { dataIndex: 'name', title: '名称 / API ID', slotName: 'keyName', width: 220 },
  { dataIndex: 'secret_hint', title: 'Key', slotName: 'keyHint', width: 110 },
  { dataIndex: 'scopes', title: '权限范围', slotName: 'keyScopes', width: 200 },
  { dataIndex: 'rate_limit_per_minute', title: '限流', width: 90, align: 'right' },
  { dataIndex: 'status', title: '状态', slotName: 'keyStatus', width: 100 },
  { dataIndex: 'last_used_at', title: '最近调用', slotName: 'keyLastUsed', width: 170 },
  { dataIndex: 'created_at', title: '创建时间', slotName: 'keyCreated', width: 170 },
  { dataIndex: 'operation', title: '操作', slotName: 'keyOperation', width: 160, fixed: 'right' },
];

const pagination = computed(() => ({
  current: state.page,
  pageSize: state.pageSize,
  total: state.total,
  showJumper: true,
}));

function isDisabled(row: Record<string, unknown>) {
  return Boolean(row.disabled_at);
}

function isExpired(row: Record<string, unknown>) {
  const expiresAt = String(row.expires_at || '');
  return expiresAt !== '' && new Date(expiresAt.replace(/-/g, '/')).getTime() < Date.now();
}

function statusLabel(row: Record<string, unknown>) {
  if (isDisabled(row)) return '已禁用';
  if (isExpired(row)) return '已过期';
  return '启用中';
}

function statusTheme(row: Record<string, unknown>) {
  if (isDisabled(row)) return 'default';
  if (isExpired(row)) return 'warning';
  return 'success';
}

function scopeSummary(scopes: unknown) {
  if (!Array.isArray(scopes) || scopes.length === 0) return '--';
  return scopes.map((scope) => SCOPE_LABELS[String(scope)] || String(scope)).join('、');
}

function requestSeq() {
  // 防竞态：只接受最后一次请求的结果。
  return ++seq;
}
let seq = 0;

async function load() {
  const current = requestSeq();
  state.loading = true;
  try {
    const res = await userApi.apiKeys(props.userId, {
      page: state.page,
      page_size: state.pageSize,
      keyword: state.filters.keyword || undefined,
      status: state.filters.status || undefined,
    });
    if (current !== seq) return;
    state.list = Array.isArray(res?.list) ? res.list : [];
    state.total = Number(res?.total || 0);
  } catch (error) {
    if (current === seq) Message.error(errorMessage(error, 'API 密钥加载失败'));
  } finally {
    if (current === seq) state.loading = false;
  }
}

function search() {
  state.page = 1;
  void load();
}

function handlePageChange(pageInfo: { current: number; pageSize: number }) {
  state.page = pageInfo.current;
  state.pageSize = pageInfo.pageSize;
  void load();
}

async function toggle(row: Record<string, unknown>, disable: boolean) {
  const id = Number(row.id || 0);
  if (!id) return;

  if (!disable) {
    await runAction(() => userApi.enableApiKey(props.userId, id), 'API 密钥已启用');
    return;
  }

  const dialog = Modal.confirm({
    title: '禁用 API 密钥',
    content: `确定禁用「${fieldValue(row.name)}」吗？禁用后使用该密钥的所有请求都会立即失败，可在需要时重新启用。`,
    okText: '禁用',
    cancelText: '取消',
    onOk: async () => {
      /* okLoading 由页面状态驱动，见迁移手册 */
      const ok = await runAction(() => userApi.disableApiKey(props.userId, id), 'API 密钥已禁用', true);
      /* okLoading 由页面状态驱动，见迁移手册 */
      if (ok) dialog.close();
    },
  });
}

async function remove(row: Record<string, unknown>) {
  const id = Number(row.id || 0);
  if (!id) return;

  const dialog = Modal.confirm({
    title: '删除 API 密钥',
    content: `确定删除「${fieldValue(row.name)}」吗？删除后不可恢复，用户只能重新创建新的密钥。`,
    okText: '删除',
    cancelText: '取消',
    onOk: async () => {
      /* okLoading 由页面状态驱动，见迁移手册 */
      const ok = await runAction(() => userApi.deleteApiKey(props.userId, id), 'API 密钥已删除', true);
      /* okLoading 由页面状态驱动，见迁移手册 */
      if (ok) dialog.close();
    },
  });
}

async function runAction(action: () => Promise<unknown>, successMessage: string, silent = false) {
  try {
    await action();
    if (!silent) Message.success(successMessage);
    await load();
    if (silent) Message.success(successMessage);
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '操作失败'));
    return false;
  }
}

onMounted(() => {
  void load();
});

defineExpose({ reload: load });
</script>
<style lang="less" scoped>
/* 页签内列表的区块节奏对齐 ListPageLayout：筛选 12px 间距 → 16px 分隔线 → 工具栏 → 表格。
   外层白卡与内边距由父级详情页的 tabs 卡提供，这里只负责纵向排布。 */
.user-detail-tab {
  display: flex;
  min-width: 0;
  flex-direction: column;
}

.user-detail-tab__filter {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  align-items: center;

  /* Arco 的 inline 表单自带右/下外边距，与骨架一致地清零，改由 gap 控制 */
  :deep(.arco-form-item) {
    margin-right: 0;
    margin-bottom: 0;
  }
}

.user-detail-tab__filter-keyword {
  width: 16rem;
}

.user-detail-tab__filter-control {
  width: 9rem;
}

.user-detail-tab__divider {
  margin: 16px 0;
}

/* 工具栏右区（与 ListPageLayout 的 toolbar-right 插槽同侧）：刷新类操作靠右 */
.user-detail-tab__toolbar {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: center;
  justify-content: flex-end;
  margin-bottom: 16px;
}

@media (max-width: 767.98px) {
  .user-detail-tab__filter {
    flex-direction: column;
    align-items: stretch;
  }

  .user-detail-tab__filter-keyword,
  .user-detail-tab__filter-control {
    width: 100%;
  }
}
</style>
