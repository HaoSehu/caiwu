<template>
  <page-container>
    <list-page-layout class="admin-staff-page" :mobile-view="isMobile ? 'card' : undefined">
      <template #filter>
        <a-input
          v-model="filters.keyword"
          allow-clear
          placeholder="搜索账号/昵称/邮箱"
          class="staff-filter-keyword"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #suffix><icon-search /></template>
        </a-input>
        <a-select
          v-model="filters.role_id"
          allow-clear
          placeholder="角色"
          class="staff-filter-select"
          @change="handleSearch"
        >
          <a-option v-for="role in roles" :key="role.id" :label="roleLabel(role)" :value="role.id" />
        </a-select>
        <a-select
          v-model="filters.status"
          allow-clear
          placeholder="状态"
          class="staff-filter-select"
          @change="handleSearch"
        >
          <a-option label="启用" :value="1" />
          <a-option label="停用" :value="0" />
        </a-select>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="handleSearch">查询</a-button>
        <a-button @click="resetFilters">重置</a-button>
        <a-button v-if="canManage" type="outline" @click="openCreateDialog">
          <template #icon><icon-user-add /></template>
          新建员工
        </a-button>
      </template>

      <div class="staff-summary">
        <span>共 {{ total }} 位员工</span>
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
        aria-label="员工列表"
      >
        <template #empty>
          <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无员工'" />
        </template>
        <template #account="{ record: row }">
          <div class="staff-account">
            <strong>{{ fieldValue(row.username) }}</strong>
            <span>{{ fieldValue(row.email) }}</span>
          </div>
        </template>
        <template #name="{ record: row }">{{ fieldValue(row.nickname) }}</template>
        <template #role="{ record: row }">
          <a-tag>{{ fieldValue(row.role_label || row.role?.label || row.role?.name) }}</a-tag>
        </template>
        <template #permissionCount="{ record: row }">
          <span>{{ row.permissions?.includes('*') ? '全部权限' : `${row.permissions?.length || 0} 项` }}</span>
        </template>
        <template #status="{ record: row }">
          <a-tag :color="Number(row.status) === 1 ? 'green' : 'red'">
            {{ Number(row.status) === 1 ? '启用' : '停用' }}
          </a-tag>
        </template>
        <template #lastLogin="{ record: row }">
          <div class="staff-login">
            <span>{{ formatDateTime(row.last_login_at) }}</span>
            <em>{{ fieldValue(row.last_login_ip) }}</em>
          </div>
        </template>
        <template #actions="{ record: row }">
          <!-- 全权限账号有 4 个文字按钮（292px），250px 列下必须允许折行而不是溢出被裁 -->
          <a-space size="small" wrap>
            <a-button v-if="canManage" type="text" @click="openEditDialog(row)">编辑</a-button>
            <a-button v-if="canEditStaffIdentity" type="text" status="warning" @click="openResetDialog(row)"
              >重置密码</a-button
            >
            <a-button
              v-if="canManage"
              type="text"
              :status="Number(row.status) === 1 ? 'danger' : 'success'"
              @click="handleToggleStatus(row)"
            >
              {{ Number(row.status) === 1 ? '停用' : '启用' }}
            </a-button>
            <a-button v-if="canDeleteStaff(row)" type="text" status="danger" @click="handleDelete(row)">删除</a-button>
          </a-space>
        </template>
      </a-table>

      <div v-if="!isMobile && total > 0" class="staff-desktop-pagination">
        <a-pagination
          :current="pagination.page"
          :page-size="pagination.page_size"
          :total="total"
          :page-size-options="pagination.pageSizeOptions"
          show-jumper
          show-total
          @change="(current: number) => handlePaginationChange({ current, pageSize: pagination.page_size })"
        />
      </div>

      <!-- v-if 与表格的 !isMobile 同源：桌面零结果时不能再渲染移动卡片，否则两套空态并存 -->
      <div v-if="isMobile" class="staff-mobile-list" data-mobile-view="card">
        <a-spin :loading="loading">
          <div v-if="list.length" class="staff-mobile-stack">
            <mobile-record-card
              v-for="row in list"
              :key="row.id"
              :title="fieldValue(row.username)"
              :subtitle="fieldValue(row.role_label || row.role?.label || row.role?.name)"
              :description="fieldValue(row.email)"
              :status-label="Number(row.status) === 1 ? '启用' : '停用'"
              :status-theme="Number(row.status) === 1 ? 'success' : 'danger'"
              :rows="[
                { label: '昵称', value: fieldValue(row.nickname) },
                {
                  label: '权限',
                  value: row.permissions?.includes('*') ? '全部权限' : `${row.permissions?.length || 0} 项`,
                },
                { label: '最近登录', value: formatDateTime(row.last_login_at) },
                { label: '登录IP', value: fieldValue(row.last_login_ip) },
              ]"
              :action-options="staffMobileActions(row)"
              @action="(value) => handleStaffMobileAction(value, row)"
            />
          </div>
          <a-empty v-else :description="hasActiveFilters ? '未找到匹配结果' : '暂无员工'" />
        </a-spin>
        <a-pagination
          v-if="total > 0"
          v-model:current="pagination.page"
          v-model:page-size="pagination.page_size"
          class="staff-mobile-pagination"
          :total="total"
          :page-size-options="pagination.pageSizeOptions"
          @change="(current: number) => handlePaginationChange({ current, pageSize: pagination.page_size })"
        />
      </div>
    </list-page-layout>
  </page-container>

  <a-modal
    v-model:visible="formVisible"
    :title="form.id ? '编辑员工' : '新建员工'"
    :width="720"
    ok-text="确定"
    :ok-loading="saving"
    :mask-closable="false"
    :on-before-ok="submitForm"
  >
    <a-form ref="formRef" :model="form" :rules="formRules" layout="vertical">
      <div class="staff-form-grid">
        <a-form-item field="username" label="登录账号">
          <a-input
            v-model="form.username"
            :disabled="form.id ? !canEditStaffIdentity : false"
            placeholder="字母、数字、下划线、点、横线或 @"
          />
        </a-form-item>
        <a-form-item field="nickname" label="昵称">
          <a-input v-model="form.nickname" />
        </a-form-item>
        <a-form-item field="email" label="邮箱">
          <a-input v-model="form.email" :disabled="form.id ? !canEditStaffIdentity : false" />
        </a-form-item>
        <a-form-item field="role_id" label="角色">
          <a-select v-model="form.role_id" placeholder="请选择角色">
            <a-option v-for="role in roles" :key="role.id" :label="roleLabel(role)" :value="role.id" />
          </a-select>
        </a-form-item>
        <a-form-item v-if="!form.id" field="password" label="初始密码">
          <a-input-password v-model="form.password" />
        </a-form-item>
        <a-form-item field="status" label="状态">
          <a-switch v-model="form.status" :checked-value="1" :unchecked-value="0">
            <template #checked>启用</template>
            <template #unchecked>停用</template>
          </a-switch>
        </a-form-item>
      </div>
    </a-form>
  </a-modal>

  <a-modal
    v-model:visible="resetVisible"
    title="重置员工密码"
    :width="520"
    ok-text="确定"
    :ok-loading="resetting"
    :mask-closable="false"
    :ok-button-props="{ status: 'danger' }"
    :on-before-ok="submitResetPassword"
  >
    <a-form ref="resetFormRef" :model="resetForm" :rules="resetRules" layout="vertical">
      <a-form-item field="password" label="新密码">
        <a-input-password v-model="resetForm.password" />
      </a-form-item>
      <a-form-item field="password_confirmation" label="确认密码">
        <a-input-password v-model="resetForm.password_confirmation" />
      </a-form-item>
    </a-form>
  </a-modal>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconSearch, IconUserAdd } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';

import type { CreateStaffPayload, StaffPayload, StaffRecord, StaffRoleOption } from '@/api/admin/staff';
import { adminStaffApi } from '@/api/admin/staff';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import MobileRecordCard from '@/components/mobile-record-card/index.vue';
import { AdminPermissions, hasPermissionInList } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { useUserStore } from '@/store';
import { formatDateTime } from '@/utils/format';
import { required } from '@/utils/formRules';
import { errorMessage } from '@/utils/userMessage';

defineOptions({
  name: 'AdminStaff',
});

interface StaffForm {
  id: number | string | null;
  username: string;
  nickname: string;
  email: string;
  role_id: number | string | '';
  password: string;
  status: number;
}

const userStore = useUserStore();
const saving = ref(false);
const resetting = ref(false);
const formVisible = ref(false);
const resetVisible = ref(false);
const formRef = ref<FormInstance>();
const resetFormRef = ref<FormInstance>();
const roles = ref<StaffRoleOption[]>([]);
const currentResetStaff = ref<StaffRecord | null>(null);

interface StaffFilter {
  keyword: string;
  status: number | '';
  role_id: number | string | '';
}

const {
  filters,
  list,
  total,
  loading,
  pagination,
  loadList,
  handleSearch,
  resetFilters,
  handlePaginationChange,
  hasActiveFilters,
} = useListPage<StaffFilter, StaffRecord>({
  defaultFilters: { keyword: '', status: '', role_id: '' },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载员工列表失败')),
  fetch: (params) => adminStaffApi.list(params),
});

const form = reactive<StaffForm>(createDefaultForm());
const resetForm = reactive({ password: '', password_confirmation: '' });

const canManage = computed(() => hasPermission(AdminPermissions.STAFF_MANAGE));
const canEditStaffIdentity = computed(() => hasPermission(AdminPermissions.ALL));
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const formRules = computed<Record<string, FieldRule[]>>(() => ({
  username: [
    required('请输入登录账号'),
    {
      pattern: /^[\w.@-]+$/,
      message: '登录账号仅支持字母、数字、下划线、点、横线和 @',
    },
  ],
  role_id: [required('请选择角色')],
  password: form.id ? [] : [required('请输入初始密码'), { min: 8, message: '初始密码至少 8 位' }],
}));
const resetRules: Record<string, FieldRule[]> = {
  password: [required('请输入新密码'), { min: 8, message: '新密码至少 8 位' }],
  password_confirmation: [required('请再次输入新密码')],
};
// 列宽收敛（1440 可用 1138px，原声明合计 1260px）：
// - 删除 ID 列（员工以 username 为唯一登录标识，无按 ID 检索入口）
// - 昵称/最近登录 由 minWidth 改定宽（固定布局下 minWidth 会被均分，见 utilities.less 注释）
// - 操作列 230→250：全权限账号 4 个文字按钮实测需 292px，这列改为允许折行
// slotName 必须逐列显式声明（Arco 只在列上写了 slotName 时才取同名模板），
// 漏写会用 record[dataIndex] 原始值渲染：账号列显示对象/空、状态列显示数字、操作列整列空白。
const columns: TableColumnData[] = [
  { title: '账号 / 邮箱', dataIndex: 'account', width: 220, slotName: 'account' },
  { title: '昵称', dataIndex: 'name', width: 110, ellipsis: true, slotName: 'name' },
  { title: '角色', dataIndex: 'role', width: 130, slotName: 'role' },
  { title: '权限', dataIndex: 'permissionCount', width: 100, slotName: 'permissionCount' },
  { title: '状态', dataIndex: 'status', width: 90, slotName: 'status' },
  { title: '最近登录', dataIndex: 'lastLogin', width: 190, slotName: 'lastLogin' },
  { title: '操作', dataIndex: 'actions', fixed: 'right', width: 250, slotName: 'actions' },
];

onMounted(async () => {
  // 员工列表由引擎自动加载，此处只补角色选项（筛选与表单共用）
  await loadRoles();
});

function createDefaultForm(): StaffForm {
  return {
    id: null,
    username: '',
    nickname: '',
    email: '',
    role_id: '',
    password: '',
    status: 1,
  };
}

async function loadRoles() {
  try {
    const response = await adminStaffApi.roles();
    roles.value = response.list || [];
  } catch (error) {
    Message.error(errorMessage(error, '加载角色列表失败'));
  }
}

function staffMobileActions(row: StaffRecord) {
  if (!canManage.value) return [];
  const actions = [
    { label: '编辑', value: 'edit' },
    { content: Number(row.status) === 1 ? '停用' : '启用', value: 'toggle' },
  ];
  if (canEditStaffIdentity.value) {
    actions.splice(1, 0, { label: '重置密码', value: 'reset' });
  }
  if (canDeleteStaff(row)) {
    actions.push({ label: '删除', value: 'delete' });
  }
  return actions;
}

function handleStaffMobileAction(value: unknown, row: StaffRecord) {
  if (value === 'edit') openEditDialog(row);
  else if (value === 'reset') openResetDialog(row);
  else if (value === 'toggle') handleToggleStatus(row);
  else if (value === 'delete') handleDelete(row);
}

function openCreateDialog() {
  Object.assign(form, createDefaultForm());
  formVisible.value = true;
}

function openEditDialog(row: StaffRecord) {
  Object.assign(form, {
    id: row.id,
    username: String(row.username || ''),
    nickname: String(row.nickname || ''),
    email: String(row.email || ''),
    role_id: row.role_id || '',
    password: '',
    status: Number(row.status ?? 1),
  });
  formVisible.value = true;
}

// 作为 a-modal 的 on-before-ok：校验或保存失败返回 false，弹窗保持打开；
// 只有保存成功才返回 true，由弹窗自身关闭。
async function submitForm(): Promise<boolean> {
  const result = await formRef.value?.validate?.();
  if (result && Object.keys(result).length) return false;

  if (!form.role_id) {
    Message.warning('请选择角色');
    return false;
  }

  if (!form.id && form.password.length < 8) {
    Message.warning('初始密码至少 8 位');
    return false;
  }

  saving.value = true;
  try {
    if (form.id) {
      await adminStaffApi.update(form.id, buildUpdatePayload());
      Message.success('员工已更新');
    } else {
      await adminStaffApi.create(buildCreatePayload());
      Message.success('员工已创建');
    }
    await loadList();
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '保存员工失败'));
    return false;
  } finally {
    saving.value = false;
  }
}

function openResetDialog(row: StaffRecord) {
  currentResetStaff.value = row;
  Object.assign(resetForm, { password: '', password_confirmation: '' });
  resetVisible.value = true;
}

// 同上：校验或重置失败返回 false，弹窗保持打开；成功返回 true 后由弹窗关闭。
async function submitResetPassword(): Promise<boolean> {
  const errors = await resetFormRef.value?.validate();
  if (errors || !currentResetStaff.value) return false;

  if (resetForm.password.length < 8) {
    Message.warning('新密码至少 8 位');
    return false;
  }

  if (resetForm.password !== resetForm.password_confirmation) {
    Message.warning('两次输入的密码不一致');
    return false;
  }

  resetting.value = true;
  try {
    await adminStaffApi.resetPassword(currentResetStaff.value.id, { ...resetForm });
    Message.success('员工密码已重置');
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '重置密码失败'));
    return false;
  } finally {
    resetting.value = false;
  }
}

function handleToggleStatus(row: StaffRecord) {
  const enabling = Number(row.status) !== 1;
  const dialog = Modal.confirm({
    title: enabling ? '启用员工' : '停用员工',
    content: `确认${enabling ? '启用' : '停用'}员工「${row.username || row.nickname || row.id}」？`,
    okText: enabling ? '启用' : '停用',
    cancelText: '取消',
    onOk: async () => {
      try {
        await adminStaffApi.toggleStatus(row.id, enabling);
        Message.success('员工状态已更新');
        await loadList();
        dialog.close();
      } catch (error) {
        Message.error(errorMessage(error, '更新员工状态失败'));
      }
    },
  });
}

function handleDelete(row: StaffRecord) {
  const dialog = Modal.confirm({
    title: '删除员工',
    content: `确认删除已停用员工「${row.username || row.nickname || row.id}」？删除后该员工将无法登录。`,
    okText: '删除',
    cancelText: '取消',
    onOk: async () => {
      try {
        await adminStaffApi.delete(row.id);
        Message.success('员工已删除');
        await loadList();
        dialog.close();
      } catch (error) {
        Message.error(errorMessage(error, '删除员工失败'));
      }
    },
  });
}

function buildCreatePayload(): CreateStaffPayload {
  return {
    ...buildUpdatePayload(),
    password: form.password,
  };
}

function buildUpdatePayload(): StaffPayload {
  const payload: StaffPayload = {
    nickname: form.nickname.trim() || null,
    role_id: form.role_id,
    status: Number(form.status),
  };

  if (!form.id || canEditStaffIdentity.value) {
    payload.username = form.username.trim();
    payload.email = form.email.trim() || null;
  }

  return payload;
}

function roleLabel(role: StaffRoleOption) {
  return String(role.label || role.name || role.id);
}

function fieldValue(value: unknown) {
  const text = String(value ?? '').trim();
  return text || '-';
}

function hasPermission(permission: string) {
  const permissions = userStore.userInfo?.permissions || [];
  return hasPermissionInList(permissions, permission);
}

function canDeleteStaff(row: StaffRecord) {
  return canEditStaffIdentity.value && Number(row.status) !== 1 && Number(row.id) !== Number(userStore.userInfo?.id);
}
</script>
