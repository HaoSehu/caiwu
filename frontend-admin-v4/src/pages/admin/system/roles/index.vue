<template>
  <page-container>
    <list-page-layout class="admin-roles-page" :mobile-view="isMobile ? 'card' : undefined">
      <template #filter>
        <a-input
          v-model="filters.keyword"
          allow-clear
          placeholder="搜索角色编码/名称"
          class="roles-filter-keyword"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #suffix><icon-search /></template>
        </a-input>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="handleSearch">查询</a-button>
        <a-button @click="resetFilters">重置</a-button>
        <a-button v-if="canManage" type="outline" @click="openCreateDialog">
          <template #icon><icon-plus /></template>
          新建角色
        </a-button>
      </template>

      <a-table
        v-if="!isMobile"
        row-key="id"
        :data="list"
        :columns="columns"
        :loading="loading"
        :hoverable="true"
        :pagination="false"
        :bordered="false"
        aria-label="角色列表"
      >
        <template #empty>
          <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无角色'" />
        </template>
        <template #role="{ record: row }">
          <div class="role-cell">
            <strong>{{ row.label || row.name || '-' }}</strong>
            <span>{{ row.name || '-' }}</span>
            <a-tag v-if="row.is_builtin" size="small">系统默认</a-tag>
          </div>
        </template>
        <template #permissions="{ record: row }">
          <div class="permission-summary">
            <a-tag>{{ permissionSummary(row) }}</a-tag>
            <a-tag v-if="riskPermissionCount(row) > 0" color="red">高危 {{ riskPermissionCount(row) }}</a-tag>
          </div>
        </template>
        <template #adminCount="{ record: row }">{{ Number(row.admin_count || 0) }} 人</template>
        <template #updatedAt="{ record: row }">{{ formatDateTime(row.updated_at) }}</template>
        <template #actions="{ record: row }">
          <a-space size="small">
            <a-button type="text" @click="openEditDialog(row)">{{ canManage ? '权限' : '查看' }}</a-button>
            <a-button v-if="canManage" type="text" @click="handleCopy(row)">复制</a-button>
            <a-button v-if="canManage && canDeleteRole(row)" type="text" status="danger" @click="handleDelete(row)"
              >删除</a-button
            >
          </a-space>
        </template>
      </a-table>

      <div v-else class="roles-mobile-list" data-mobile-view="card">
        <a-spin :loading="loading">
          <div v-if="list.length" class="roles-mobile-stack">
            <mobile-record-card
              v-for="row in list"
              :key="row.id"
              :title="row.label || row.name || '-'"
              :subtitle="row.name"
              :eyebrow="`管理员 ${Number(row.admin_count || 0)} 人`"
              :rows="[
                { label: '权限', value: permissionSummary(row) },
                { label: '高危', value: riskPermissionCount(row) > 0 ? `${riskPermissionCount(row)} 项` : '无' },
                { label: '更新时间', value: formatDateTime(row.updated_at) },
              ]"
              :action-options="rolesMobileActions(row)"
              @action="(value) => handleRolesMobileAction(value, row)"
            />
          </div>
          <a-empty v-else :description="hasActiveFilters ? '未找到匹配结果' : '暂无角色'" />
        </a-spin>
      </div>
    </list-page-layout>
  </page-container>

  <a-modal
    v-model:visible="dialogVisible"
    :title="form.id ? '编辑角色权限' : '新建角色'"
    :width="960"
    :ok-loading="saving"
    :mask-closable="false"
  >
    <a-form ref="formRef" :model="form" :rules="rules" layout="vertical">
      <div class="role-form-grid">
        <a-form-item field="name" label="角色编码">
          <a-input
            v-model="form.name"
            :disabled="!canManage || currentRoleLocked || isReadonlySuperRole"
            placeholder="例如：operator"
          />
        </a-form-item>
        <a-form-item field="label" label="角色名称">
          <a-input v-model="form.label" :disabled="!canManage || currentRoleLocked" placeholder="例如：运营人员" />
        </a-form-item>
      </div>

      <section class="permission-panel">
        <a-alert
          v-if="currentRoleLocked"
          type="info"
          title="系统默认角色权限由后台固定维护，如需调整请复制后创建自定义角色。"
        />
        <div class="permission-panel__head">
          <div class="permission-panel__title">
            <strong>权限目录</strong>
            <span>已选 {{ selectedPermissionCount }} / {{ permissions.length }}</span>
          </div>
          <a-space size="small">
            <template v-if="canEditCurrentRole">
              <a-button
                v-for="preset in rolePermissionPresets"
                :key="preset.code"
                type="text"
                :status="preset.theme === 'danger' ? 'danger' : undefined"
                @click="applyRolePermissionPreset(preset)"
              >
                {{ preset.label }}
              </a-button>
            </template>
            <a-button v-if="canEditCurrentRole" type="text" @click="clearAllPermissions">清空全部</a-button>
          </a-space>
        </div>

        <div class="permission-toolbar">
          <a-input v-model="permissionKeyword" allow-clear placeholder="搜索权限名称/权限码/模块" />
          <a-checkbox v-model="showDangerousOnly">只看高危</a-checkbox>
          <a-space v-if="canEditCurrentRole" size="small">
            <a-button size="small" @click="selectVisiblePermissions">选中当前结果</a-button>
            <a-button size="small" @click="clearVisiblePermissions">清空当前结果</a-button>
          </a-space>
        </div>

        <a-checkbox-group v-model="form.permissions" class="permission-groups">
          <div v-for="group in permissionGroups" :key="group.key" class="permission-group">
            <div class="permission-group__head">
              <div>
                <h4>{{ group.label }}</h4>
                <span>{{ group.parentLabel }} · {{ group.selectedCount }} / {{ group.items.length }}</span>
              </div>
              <a-space v-if="canEditCurrentRole" size="small">
                <a-button size="small" type="text" @click="selectGroupPermissions(group)">全选</a-button>
                <a-button size="small" type="text" @click="clearGroupPermissions(group)">清空</a-button>
              </a-space>
            </div>
            <div class="permission-grid">
              <a-checkbox
                v-for="item in group.items"
                :key="item.key"
                :value="item.key"
                :disabled="!canEditCurrentRole || (hasAllPermissionSelected && item.key !== AdminPermissions.ALL)"
              >
                <span class="permission-name">
                  {{ item.name || item.key }}
                  <a-tag v-if="item.action_label" size="small">{{ item.action_label }}</a-tag>
                  <a-tag v-if="item.is_dangerous" color="red" size="small">高危</a-tag>
                  <a-tag v-else-if="item.risk_level === 'medium'" color="orange" size="small">敏感</a-tag>
                </span>
                <em>{{ item.key }}</em>
              </a-checkbox>
            </div>
          </div>
          <div v-if="permissionGroups.length === 0" class="permission-empty">暂无匹配权限</div>
        </a-checkbox-group>
      </section>
    </a-form>

    <template #footer>
      <a-space>
        <a-button @click="dialogVisible = false">取消</a-button>
        <a-button v-if="canEditCurrentRole" type="primary" :loading="saving" @click="submitForm">确定</a-button>
      </a-space>
    </template>
  </a-modal>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconPlus, IconSearch } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref, watch } from 'vue';

import type { PermissionItem, RolePayload, RoleRecord } from '@/api/admin/roles';
import { adminRoleApi } from '@/api/admin/roles';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import MobileRecordCard from '@/components/mobile-record-card/index.vue';
import {
  ADMIN_DEFAULT_PERMISSION_CODES,
  AdminPermissions,
  BUILTIN_ROLE_LABELS,
  hasPermissionInList,
  VISITOR_PERMISSION_CODES,
} from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { useUserStore } from '@/store';
import { formatDateTime } from '@/utils/format';
import { required } from '@/utils/formRules';
import { errorMessage } from '@/utils/userMessage';

defineOptions({
  name: 'AdminRoles',
});

interface RoleForm {
  id: number | string | null;
  name: string;
  label: string;
  permissions: string[];
}

interface PermissionGroup {
  key: string;
  label: string;
  parentLabel: string;
  items: PermissionItem[];
  selectedCount: number;
}

interface RolePermissionPreset {
  code: 'super_admin' | 'admin' | 'visitor';
  label: string;
  permissions: string[];
  theme: 'primary' | 'default' | 'danger';
}

const userStore = useUserStore();
const saving = ref(false);
const dialogVisible = ref(false);
const formRef = ref<FormInstance>();
const permissionKeyword = ref('');
const showDangerousOnly = ref(false);
const permissions = ref<PermissionItem[]>([]);

interface RoleFilter {
  keyword: string;
}

// 角色接口后端无真实分页（RoleController::index 固定 page=1、page_size=条数），
// 接入列表引擎只为统一请求竞态、错误提示与三态空文案。
const { filters, list, loading, loadList, handleSearch, resetFilters, hasActiveFilters } = useListPage<
  RoleFilter,
  RoleRecord
>({
  defaultFilters: { keyword: '' },
  onError: (error) => Message.error(errorMessage(error, '加载角色列表失败')),
  fetch: (params) => adminRoleApi.list({ keyword: params.keyword }),
});
const form = reactive<RoleForm>(createDefaultForm());
const rolePermissionPresets: RolePermissionPreset[] = [
  {
    code: 'super_admin',
    label: BUILTIN_ROLE_LABELS.super_admin,
    permissions: [AdminPermissions.ALL],
    theme: 'danger',
  },
  {
    code: 'admin',
    label: BUILTIN_ROLE_LABELS.admin,
    permissions: [...ADMIN_DEFAULT_PERMISSION_CODES],
    theme: 'primary',
  },
  {
    code: 'visitor',
    label: BUILTIN_ROLE_LABELS.visitor,
    permissions: [...VISITOR_PERMISSION_CODES],
    theme: 'default',
  },
] as const;

const canManage = computed(() => hasPermission(AdminPermissions.ROLE_MANAGE));
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const hasAllPermissionSelected = computed(() => form.permissions.includes(AdminPermissions.ALL));
const isReadonlySuperRole = computed(() => hasAllPermissionSelected.value);
const currentRole = computed(() => list.value.find((item) => String(item.id) === String(form.id)) || null);
const currentRoleLocked = computed(() => Boolean(currentRole.value?.is_locked || currentRole.value?.is_builtin));
const canEditCurrentRole = computed(() => canManage.value && !currentRoleLocked.value);
const selectedPermissionCount = computed(() =>
  hasAllPermissionSelected.value ? permissions.value.length : form.permissions.length,
);
const permissionMap = computed(() => new Map(permissions.value.map((item) => [item.key, item])));
const filteredPermissions = computed(() => {
  const keywordValue = permissionKeyword.value.trim().toLowerCase();

  return permissions.value.filter((item) => {
    if (showDangerousOnly.value && !item.is_dangerous) return false;
    if (!keywordValue) return true;

    return [item.key, item.name, item.module, item.module_label, item.group, item.group_label, item.action_label]
      .filter(Boolean)
      .some((value) => String(value).toLowerCase().includes(keywordValue));
  });
});
const permissionGroups = computed<PermissionGroup[]>(() => {
  const grouped = new Map<string, PermissionItem[]>();
  filteredPermissions.value.forEach((item) => {
    const group = item.group || item.module || 'system';
    grouped.set(group, [...(grouped.get(group) || []), item]);
  });

  return Array.from(grouped.entries()).map(([key, items]) => ({
    key,
    label: items[0]?.group_label || items[0]?.module_label || groupFallbackLabel(key),
    parentLabel: items[0]?.module_label || '系统',
    items,
    selectedCount: items.filter((item) => hasPermissionSelected(item.key)).length,
  }));
});

const rules: Record<string, FieldRule[]> = {
  name: [required('请输入角色编码')],
  label: [required('请输入角色名称')],
};
// 列宽收敛：删 ID 列（角色以 name/label 标识，无按 ID 检索入口），
// 角色/权限/更新时间各收窄；minWidth 改 width（固定布局下 minWidth 会被均分）。
// slotName 必须显式声明：Arco 只在列上写了 slotName 时才取同名模板，
// 否则渲染 record[dataIndex] 原始值（权限列会变成一长串权限码，把行高撑到数百像素）。
const columns: TableColumnData[] = [
  { title: '角色', dataIndex: 'role', width: 220, slotName: 'role' },
  { title: '权限', dataIndex: 'permissions', width: 160, slotName: 'permissions' },
  { title: '员工数', dataIndex: 'adminCount', width: 100, align: 'right', slotName: 'adminCount' },
  { title: '更新时间', dataIndex: 'updatedAt', width: 170, slotName: 'updatedAt' },
  { title: '操作', dataIndex: 'actions', fixed: 'right', width: 180, slotName: 'actions' },
];

watch(
  () => [...form.permissions],
  (values) => {
    if (values.includes(AdminPermissions.ALL) && values.length > 1) {
      form.permissions = [AdminPermissions.ALL];
    }
  },
);

onMounted(async () => {
  // 角色列表由 useListPage 自动加载，这里只补权限目录（筛选与表单共用）
  await loadPermissions();
});

function createDefaultForm(): RoleForm {
  return {
    id: null,
    name: '',
    label: '',
    permissions: [],
  };
}

async function loadPermissions() {
  try {
    const response = await adminRoleApi.permissions();
    permissions.value = response.list || [];
  } catch (error) {
    Message.error(errorMessage(error, '加载权限目录失败'));
  }
}

function openCreateDialog() {
  permissionKeyword.value = '';
  showDangerousOnly.value = false;
  Object.assign(form, createDefaultForm());
  dialogVisible.value = true;
}

function rolesMobileActions(row: RoleRecord) {
  const actions: { content?: string; label?: string; value: string }[] = [
    { content: canManage.value ? '权限' : '查看', value: 'edit' },
  ];
  if (canManage.value) {
    actions.push({ label: '复制', value: 'copy' });
    if (canDeleteRole(row)) {
      actions.push({ label: '删除', value: 'delete' });
    }
  }
  return actions;
}

function handleRolesMobileAction(value: unknown, row: RoleRecord) {
  if (value === 'edit') openEditDialog(row);
  else if (value === 'copy') handleCopy(row);
  else if (value === 'delete') handleDelete(row);
}

function openEditDialog(row: RoleRecord) {
  const selectedPermissions = row.stored_permissions?.length ? row.stored_permissions : row.permissions || [];

  permissionKeyword.value = '';
  showDangerousOnly.value = false;
  Object.assign(form, {
    id: row.id,
    name: String(row.name || ''),
    label: String(row.label || row.name || ''),
    permissions: normalizePermissionSelection(selectedPermissions),
  });
  dialogVisible.value = true;
}

async function submitForm() {
  if (!canManage.value) {
    Message.warning('当前账号无角色管理权限');
    return;
  }
  if (currentRoleLocked.value) {
    Message.warning('系统默认角色不可直接编辑，请复制后自定义');
    return;
  }

  const result = await formRef.value?.validate?.();
  if (result && Object.keys(result).length) return;

  const payload = buildPayload();
  if (payload.permissions.includes(AdminPermissions.ALL) && !(await confirmAllPermission())) {
    return;
  }

  saving.value = true;
  try {
    if (form.id) {
      await adminRoleApi.update(form.id, payload);
      Message.success('角色已更新');
    } else {
      await adminRoleApi.create(payload);
      Message.success('角色已创建');
    }
    dialogVisible.value = false;
    await loadList();
  } catch (error) {
    Message.error(errorMessage(error, '保存角色失败'));
  } finally {
    saving.value = false;
  }
}

function handleCopy(row: RoleRecord) {
  const dialog = Modal.confirm({
    title: '复制角色',
    content: `确认复制角色「${row.label || row.name || row.id}」？`,
    okText: '复制',
    cancelText: '取消',
    onOk: async () => {
      try {
        await adminRoleApi.copy(row.id);
        Message.success('角色已复制');
        await loadList();
        dialog.close();
      } catch (error) {
        Message.error(errorMessage(error, '复制角色失败'));
      }
    },
  });
}

function handleDelete(row: RoleRecord) {
  if (!canDeleteRole(row)) {
    Message.warning('系统默认角色不可删除');
    return;
  }

  const dialog = Modal.confirm({
    title: '删除角色',
    content: `确认删除角色「${row.label || row.name || row.id}」？已分配员工的角色无法删除。`,
    okText: '删除',
    cancelText: '取消',
    onOk: async () => {
      try {
        await adminRoleApi.delete(row.id);
        Message.success('角色已删除');
        await loadList();
        dialog.close();
      } catch (error) {
        Message.error(errorMessage(error, '删除角色失败'));
      }
    },
  });
}

function applyRolePermissionPreset(preset: RolePermissionPreset) {
  if (!canEditCurrentRole.value) return;
  form.permissions = normalizePermissionSelection([...preset.permissions]);
}

function selectGroupPermissions(group: PermissionGroup) {
  mergePermissions(group.items.map((item) => item.key));
}

function clearGroupPermissions(group: PermissionGroup) {
  clearPermissions(group.items.map((item) => item.key));
}

function selectVisiblePermissions() {
  mergePermissions(filteredPermissions.value.map((item) => item.key));
}

function clearVisiblePermissions() {
  clearPermissions(filteredPermissions.value.map((item) => item.key));
}

function clearAllPermissions() {
  form.permissions = [];
}

function mergePermissions(keys: string[]) {
  if (!canEditCurrentRole.value) return;
  form.permissions = normalizePermissionSelection([...form.permissions, ...keys]);
}

function clearPermissions(keys: string[]) {
  if (!canEditCurrentRole.value) return;
  const keySet = new Set(keys);
  form.permissions = form.permissions.filter((key) => !keySet.has(key));
}

function canDeleteRole(row: RoleRecord) {
  return row.can_delete !== false && !row.is_locked && !row.is_builtin;
}

function buildPayload(): RolePayload {
  return {
    name: form.name.trim(),
    label: form.label.trim(),
    permissions: normalizePermissionSelection(form.permissions),
  };
}

function normalizePermissionSelection(values: string[]) {
  const normalized = Array.from(new Set(values.filter(Boolean)));
  if (normalized.includes(AdminPermissions.ALL)) return [AdminPermissions.ALL];
  return normalized;
}

function permissionSummary(row: RoleRecord) {
  const resolved = row.permissions || [];
  if (resolved.includes(AdminPermissions.ALL)) return '全部权限';
  return `${resolved.length} 项权限`;
}

function riskPermissionCount(row: RoleRecord) {
  const resolved = row.permissions || [];
  if (resolved.includes(AdminPermissions.ALL)) return 1;

  return resolved.filter((permission) => permissionMap.value.get(permission)?.is_dangerous).length;
}

function hasPermissionSelected(permission: string) {
  return hasAllPermissionSelected.value || form.permissions.includes(permission);
}

function groupFallbackLabel(group: string) {
  return (
    {
      system_root: '超级权限',
      organization_staff: '员工账号',
      organization_role: '角色授权',
      organization_permission: '权限目录',
      dashboard_workbench: '工作台',
      customer_profile: '客户资料',
      customer_verification: '实名审核',
      finance_order: '订单管理',
      finance_invoice: '账单管理',
      finance_funds: '资金操作',
      finance_report: '财务报表',
      support_ticket: '工单支持',
      product_catalog: '商品配置',
      content_ops: '内容运营',
      marketing_growth: '推广会员',
      system_config: '系统设置',
      system_audit: '日志审计',
    }[group] || group
  );
}

function confirmAllPermission() {
  return new Promise<boolean>((resolve) => {
    let settled = false;
    const settle = (value: boolean) => {
      if (settled) return;
      settled = true;
      resolve(value);
    };
    const dialog = Modal.confirm({
      title: '确认授予全部权限',
      content: '全部权限将允许该角色访问并操作后台所有功能。',
      okText: '确定',
      cancelText: '取消',
      onOk: () => {
        settle(true);
        dialog.close();
      },
      onCancel: () => settle(false),
      onClose: () => settle(false),
    });
  });
}

function hasPermission(permission: string) {
  const userPermissions = userStore.userInfo?.permissions || [];
  return hasPermissionInList(userPermissions, permission);
}
</script>
