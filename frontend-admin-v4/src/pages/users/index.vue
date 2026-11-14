<template>
  <page-container class="users-page">
    <list-page-layout
      :mobile-view="isMobile ? 'card' : undefined"
      :error="Boolean(error) && !loading"
      :error-text="error || undefined"
      @retry="loadList"
    >
      <template #filter>
        <a-input
          v-model="filters.keyword"
          class="users-filter-keyword"
          allow-clear
          placeholder="搜索用户ID/邮箱/手机号/昵称/真实姓名/QQ/身份证"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #suffix><icon-search /></template>
        </a-input>
        <a-select
          v-model="filters.status"
          class="users-filter-status"
          allow-clear
          placeholder="状态"
          @change="handleSearch"
        >
          <a-option label="正常" :value="1" />
          <a-option label="禁用" :value="0" />
        </a-select>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="handleSearch">查询</a-button>
        <a-button @click="resetFilters">重置</a-button>
        <a-button v-if="canManage" type="outline" @click="openCreateDialog">
          <template #icon><icon-user-add /></template>
          新建用户
        </a-button>
      </template>

      <div class="users-summary">
        <span>共 {{ total }} 位用户</span>
        <span>第 {{ pagination.page }} 页，每页 {{ pagination.page_size }} 条</span>
      </div>

      <a-table
        v-if="!isMobile"
        row-key="id"
        :data="list"
        :columns="columns"
        :loading="loading"
        :hoverable="true"
        :pagination="false"
        :bordered="false"
        aria-label="用户列表"
      >
        <template #empty>
          <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无用户'" />
        </template>
        <template #account="{ record }">
          <button class="users-account" type="button" @click="openDetail(record.id)">
            <span>{{ record.phone || '未绑定手机号' }}</span>
            <em>{{ record.email || '未绑定邮箱' }}</em>
          </button>
        </template>
        <template #nickname="{ record }">
          <span class="users-name">
            <icon-check-circle-fill
              v-if="Number(record.verification_status) === 2 || Number(record.is_verified) === 1"
              class="users-verified"
            />
            <span>{{ record.display_name || record.nickname || '-' }}</span>
          </span>
        </template>
        <template #balance="{ record }">
          <span class="users-balance t-num-strong">{{ formatMoney(record.cash_balance) }}</span>
        </template>
        <template #openedServices="{ record }">
          <span :class="{ 'users-empty-count': !Number(record.opened_product_count || 0) }">
            {{ Number(record.opened_product_count || 0) ? `${record.opened_product_count} 个` : '-' }}
          </span>
        </template>
        <template #status="{ record }">
          <a-tag :color="arcoTagColor(Number(record.status) === 1 ? 'success' : 'danger')">
            {{ Number(record.status) === 1 ? '正常' : '禁用' }}
          </a-tag>
        </template>
        <template #createdAt="{ record }">{{ formatDateTime(record.created_at) }}</template>
      </a-table>

      <div v-if="!isMobile && total > 0" class="users-desktop-pagination">
        <a-pagination
          :current="pagination.page"
          :page-size="pagination.page_size"
          :total="total"
          :page-size-options="pagination.pageSizeOptions"
          show-jumper
          @change="(current: number) => handlePaginationChange({ current, pageSize: pagination.page_size })"
        />
      </div>

      <!-- 手机端形态契约：仅手机断点渲染，桌面端不渲染 data-mobile-view -->
      <div v-if="isMobile" class="users-mobile-list" data-mobile-view="card">
        <a-spin :loading="loading">
          <div v-if="list.length" class="users-mobile-stack">
            <article v-for="row in list" :key="row.id" class="users-mobile-card">
              <div class="users-mobile-card__head">
                <button class="users-mobile-card__account" type="button" @click="openDetail(row.id)">
                  <small class="users-mobile-card__id">ID {{ row.id }}</small>
                  <span>{{ row.phone || '未绑定手机号' }}</span>
                  <em>{{ row.email || '未绑定邮箱' }}</em>
                </button>
                <a-tag :color="arcoTagColor(Number(row.status) === 1 ? 'success' : 'danger')">
                  {{ Number(row.status) === 1 ? '正常' : '禁用' }}
                </a-tag>
              </div>
              <div class="users-mobile-card__name">
                <icon-check-circle-fill
                  v-if="Number(row.verification_status) === 2 || Number(row.is_verified) === 1"
                  class="users-verified"
                />
                <span>{{ row.display_name || row.nickname || '-' }}</span>
              </div>
              <dl class="users-mobile-card__meta">
                <div>
                  <dt>余额</dt>
                  <dd class="users-balance">{{ formatMoney(row.cash_balance) }}</dd>
                </div>
                <div>
                  <dt>服务</dt>
                  <dd>{{ Number(row.opened_product_count || 0) ? `${row.opened_product_count} 个` : '-' }}</dd>
                </div>
                <div>
                  <dt>注册时间</dt>
                  <dd>{{ formatDateTime(row.created_at) }}</dd>
                </div>
              </dl>
            </article>
          </div>
          <a-empty v-else :description="hasActiveFilters ? '未找到匹配结果' : '暂无用户'" />
        </a-spin>
        <a-pagination
          v-if="total > 0"
          v-model:current="pagination.page"
          v-model:page-size="pagination.page_size"
          class="users-mobile-pagination"
          :total="total"
          :page-size-options="pagination.pageSizeOptions"
          @change="(current: number) => handlePaginationChange({ current, pageSize: pagination.page_size })"
        />
      </div>
    </list-page-layout>

    <a-modal
      v-model:visible="createVisible"
      title="新建用户"
      width="min(520px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="submitLoading"
      :on-before-ok="handleCreate"
    >
      <a-form
        ref="createFormRef"
        class="users-dialog-form"
        :model="createForm"
        :rules="createRules"
        label-align="right"
      >
        <a-form-item label="邮箱" field="email" required>
          <a-input v-model="createForm.email" />
        </a-form-item>
        <a-form-item label="昵称" field="nickname">
          <a-input v-model="createForm.nickname" />
        </a-form-item>
        <a-form-item label="手机号" field="phone" required>
          <a-input v-model="createForm.phone" :maxlength="11" placeholder="11 位大陆手机号" />
        </a-form-item>
        <a-form-item label="密码" field="password" required>
          <a-input v-model="createForm.password" type="password" />
        </a-form-item>
      </a-form>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { IconCheckCircleFill, IconSearch, IconUserAdd } from '@arco-design/web-vue/es/icon';
import { reactive, ref } from 'vue';
import { useRouter } from 'vue-router';

import type { AdminUser, UserListParams } from '@/api/user';
import { userApi } from '@/api/user';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import { AdminPermissions, hasPermissionInList } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { useUserStore } from '@/store';
import { arcoTagColor } from '@/utils/arcoStatus';
import { formatDateTime, formatMoney } from '@/utils/format';
import { phoneRule, required } from '@/utils/formRules';
import { errorMessage } from '@/utils/userMessage';

defineOptions({
  name: 'AdminUsers',
});

const router = useRouter();
// 手机端形态契约：桌面端不渲染 data-mobile-view
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const userStore = useUserStore();

function userPermissions() {
  const info = userStore.userInfo as { permissions?: string[] };
  return Array.isArray(info.permissions) ? info.permissions : [];
}

const canManage = hasPermissionInList(userPermissions(), AdminPermissions.USER_MANAGE);

const submitLoading = ref(false);

const {
  filters,
  list,
  total,
  loading,
  error,
  pagination,
  loadList,
  handleSearch,
  resetFilters,
  handlePaginationChange,
  hasActiveFilters,
} = useListPage<UserFilter, AdminUser>({
  defaultFilters: { keyword: '', status: '' },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载用户列表失败')),
  fetch: (params) => userApi.list(params as UserListParams),
});

interface UserFilter {
  keyword: string;
  status: number | '';
}

const columns: TableColumnData[] = [
  { title: 'ID', dataIndex: 'id', width: 80 },
  { title: '手机号 / 邮箱', dataIndex: 'account', width: 220, slotName: 'account' },
  { title: '昵称', dataIndex: 'nickname', width: 180, slotName: 'nickname' },
  { title: '余额', dataIndex: 'balance', width: 120, align: 'right', slotName: 'balance' },
  { title: '已开通服务', dataIndex: 'openedServices', width: 130, align: 'right', slotName: 'openedServices' },
  { title: '状态', dataIndex: 'status', width: 100, slotName: 'status' },
  { title: '注册时间', dataIndex: 'createdAt', width: 180, slotName: 'createdAt' },
];

const createVisible = ref(false);
const createFormRef = ref<FormInstance>();
const createForm = reactive({ email: '', nickname: '', phone: '', password: '' });
const createRules: Record<string, FieldRule[]> = {
  // 保持原有校验规则内容不变（模板层重写不改校验）
  // eslint-disable-next-line regexp/no-super-linear-backtracking
  email: [required('请输入有效邮箱'), { match: /^[^s@]+@[^s@]+.[^s@]+$/, message: '请输入有效邮箱' }],
  // 后端 StoreUserRequest 对邮箱/手机号/密码均为 required，前端必填标记与规则对齐
  phone: [required('请输入手机号'), phoneRule()],
  password: [required('请输入密码')],
};

function openCreateDialog() {
  Object.assign(createForm, { email: '', nickname: '', phone: '', password: '' });
  createVisible.value = true;
}

// 作为 a-modal 的 on-before-ok：校验不过返回 false，弹窗保持打开、输入不丢
async function handleCreate() {
  const result = await createFormRef.value?.validate?.();
  if (result && Object.keys(result).length) return false;

  submitLoading.value = true;
  try {
    await userApi.create(createForm);
    Message.success('创建成功');
    loadList();
  } catch (error) {
    Message.error(errorMessage(error, '创建失败，请检查手机号/邮箱是否已被占用或格式是否正确'));
    return false;
  } finally {
    submitLoading.value = false;
  }
  return true;
}

function openDetail(id: number | string) {
  router.push(`/admin/users/${id}`);
}
</script>
<style scoped lang="less">
.users-filter-keyword {
  // 行内表单是 flex 容器，关键字输入框吃掉剩余宽度
  flex: 1 1 240px;
  min-width: 200px;
}

.users-filter-status {
  flex: 0 0 140px;
}

.users-summary {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 12px;
  color: var(--color-text-2);
  font-size: 14px;
}

.users-account {
  display: inline-flex;
  max-width: 100%;
  flex-direction: column;
  gap: 3px;
  padding: 0;
  border: 0;
  background: transparent;
  color: rgb(var(--primary-6));
  font: inherit;
  font-weight: 600;
  text-align: left;
  cursor: pointer;
}

.users-account span,
.users-account em {
  display: block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.users-account em {
  color: var(--color-text-2);
  font-size: 12px;
  font-style: normal;
  font-weight: 400;
}

.users-name {
  display: inline-flex;
  align-items: center;
  gap: 8px;
}

.users-verified {
  color: rgb(var(--success-7));
}

.users-balance {
  color: rgb(var(--success-7));
  font-weight: 600;
}

.users-empty-count {
  color: var(--color-text-3);
}

.users-dialog-form {
  padding-top: 8px;
}

.users-desktop-pagination {
  display: flex;
  justify-content: flex-end;
  margin-top: 16px;
}

.users-mobile-stack {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.users-mobile-card {
  overflow: hidden;
  padding: 0;
  border: 1px solid var(--color-border-2);
  border-radius: var(--border-radius-small);
  background: var(--color-bg-2);
}

.users-mobile-card__head {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: center;
  gap: 8px;
  min-height: 50px;
  border-bottom: 1px solid var(--color-border-2);
  padding: 8px 12px;
}

.users-mobile-card__account {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: rgb(var(--primary-6));
  font: inherit;
  font-weight: 600;
  text-align: left;
  overflow-wrap: anywhere;
  cursor: pointer;
}

.users-mobile-card__account span,
.users-mobile-card__account em {
  display: block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* 桌面表格首列是 ID，手机卡片原来缺失，这里以弱化的眉标补回 */
.users-mobile-card__id {
  display: block;
  color: var(--color-text-3);
  font-size: 12px;
  font-variant-numeric: tabular-nums;
  font-weight: 500;
  letter-spacing: 0.02em;
  line-height: 1.3;
}

.users-mobile-card__account em {
  color: var(--color-text-2);
  font-size: 12px;
  font-style: normal;
  font-weight: 400;
}

.users-mobile-card__name {
  display: flex;
  align-items: center;
  gap: 6px;
  border-bottom: 1px solid var(--color-border-2);
  padding: 8px 12px;
  color: var(--color-text-1);
  font-weight: 600;
}

.users-mobile-card__name span {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.users-mobile-card__meta {
  display: grid;
  grid-template-columns: 1fr;
  gap: 0;
  margin: 0;
  padding: 8px 12px;
}

.users-mobile-card__meta div {
  display: grid;
  grid-template-columns: 52px minmax(0, 1fr);
  align-items: center;
  min-width: 0;
  padding: 3px 0;
}

.users-mobile-card__meta dt {
  color: var(--color-text-3);
  font-size: 12px;
  line-height: 20px;
}

.users-mobile-card__meta dd {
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

/* 卡片内状态标签最小 44px 宽，避免「正常 / 禁用」两字标签左右跳动 */
.users-mobile-card :deep(.arco-tag) {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  box-sizing: border-box;
  min-width: 44px;
  padding-right: 8px;
  padding-left: 8px;
}

.users-mobile-pagination {
  margin-top: 16px;
}

@media (max-width: 767.98px) {
  // 布局骨架在手机断点把行内表单切成 column 方向；此时 flex-basis 作用在高度上，
  // 会把输入框/下拉撑成 140px 高，故复位为自动尺寸并撑满整行。
  .users-filter-keyword,
  .users-filter-status {
    width: 100%;
    flex: none;
  }

  .users-summary {
    flex-direction: column;
    gap: 4px;
  }
}
</style>
