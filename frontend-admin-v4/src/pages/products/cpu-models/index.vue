<template>
  <page-container class="cpu-models-page">
    <a-alert v-if="dirty" type="warning" title="目录有未保存的修改，请点「保存目录」后生效。" />

    <list-page-layout
      :mobile-view="isMobile ? 'scroll' : undefined"
      :error="Boolean(error)"
      :error-text="error || ''"
      @retry="loadCatalog"
    >
      <!-- 整目录写回是页面级动作，按 Arco Pro list 模板口径放工具栏右侧 -->
      <template #toolbar-right>
        <a-button v-if="canManage" :loading="saving" type="primary" @click="handleSave">保存目录</a-button>
      </template>

      <!-- 双栏编辑器直接铺在骨架卡片里：左侧分组选择，右侧当前分组的型号表。
           页面级区块只保留这一层卡片，不再在卡内套卡。 -->
      <div class="cpu-layout">
        <section class="cpu-groups" aria-label="CPU 分组">
          <div class="pane-head">
            <strong class="pane-head__title">CPU 分组</strong>
            <a-button v-if="canManage" type="outline" @click="openGroupDialog()">
              <template #icon><icon-plus /></template>
              新增分组
            </a-button>
          </div>

          <!-- loading 只在首屏/无数据时接管左栏，避免重新拉取时把已展示的分组整块换成 spinner -->
          <data-state :loading="loading && !groups.length" :empty="!groups.length" description="还没有 CPU 分组">
            <template #empty-action>
              <a-button v-if="canManage" type="primary" @click="openGroupDialog()">新增第一个分组</a-button>
            </template>

            <div class="cpu-group-list">
              <article
                v-for="group in groups"
                :key="group.id"
                class="cpu-group-item"
                :class="{ active: activeGroupId === group.id }"
              >
                <button type="button" @click="activeGroupId = group.id">
                  <strong>{{ group.name || '-' }}</strong>
                  <span>{{ group.model_count || group.models.length }} 个型号</span>
                </button>
                <a-space v-if="canManage" size="small">
                  <a-button size="small" type="primary" @click="openGroupDialog(group)">编辑</a-button>
                  <a-button size="small" status="danger" type="text" @click="handleDeleteGroup(group)">删除</a-button>
                </a-space>
              </article>
            </div>
          </data-state>
        </section>

        <section class="cpu-models" aria-label="CPU 型号">
          <div class="pane-head">
            <div class="pane-head__stack">
              <strong class="pane-head__title">CPU 型号</strong>
              <span class="pane-head__hint">{{
                currentGroup ? `当前分组：${currentGroup.name}` : '请先选择左侧 CPU 分组'
              }}</span>
            </div>
            <a-button v-if="canManage" :disabled="!currentGroup" type="outline" @click="openModelDialog()">
              <template #icon><icon-plus /></template>
              新增型号
            </a-button>
          </div>

          <template v-if="currentGroup">
            <div class="table-scroll">
              <a-table
                row-key="id"
                :data="currentGroup.models"
                :columns="columns"
                :loading="loading"
                aria-label="CPU 型号列表"
                :pagination="false"
              >
                <template #empty>
                  <a-empty :description="loading ? '加载中…' : '暂无 CPU 型号'" />
                </template>
                <template #name="{ record }">
                  <div class="stack-cell">
                    <strong :title="String(record.name || '')">{{ record.name || '-' }}</strong>
                    <span>{{ record.value || '-' }}</span>
                  </div>
                </template>
                <template #frequency="{ record }">
                  <div class="frequency-summary">
                    <span>主频 {{ displayFrequency(record.base_frequency) }}</span>
                    <span>睿频 {{ displayFrequency(record.turbo_frequency) }}</span>
                  </div>
                </template>
                <template #bindings="{ record }">
                  <product-binding-tree-select
                    v-if="canManage"
                    v-model="record.binding_ids"
                    mode="batch"
                    :existing-bindings="record.bindings"
                    @change="handleBindingSelectionChange(record, $event)"
                  />
                  <span v-else class="muted">{{
                    record.bindings.length ? `已绑定 ${record.bindings.length} 项` : '未绑定'
                  }}</span>
                </template>
                <template #operation="{ record }">
                  <a-space v-if="canManage" size="small">
                    <a-button size="small" type="primary" @click="openModelDialog(record)">编辑</a-button>
                    <a-button size="small" status="danger" type="text" @click="handleDeleteModel(record)"
                      >删除</a-button
                    >
                  </a-space>
                </template>
              </a-table>
            </div>
            <p class="cpu-footer">
              共 {{ currentGroup.models.length }} 个 CPU 型号。当前页面保存的是目录配置，不会自动改动商品现有配置项。
            </p>
          </template>
          <data-state v-else :loading="loading" :empty="!loading" description="请选择左侧 CPU 分组" />
        </section>
      </div>
    </list-page-layout>

    <a-modal
      v-model:visible="groupDialogVisible"
      :title="editingGroupId ? '编辑 CPU 分组' : '新建 CPU 分组'"
      width="min(520px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="groupSubmitting"
      :on-before-ok="handleSubmitGroup"
    >
      <a-form ref="groupFormRef" :model="groupForm" :rules="groupRules" label-align="right">
        <a-form-item label="分组名称" field="name">
          <a-input v-model="groupForm.name" maxlength="80" placeholder="例如：Intel Xeon E5 / AMD EPYC" />
        </a-form-item>
        <a-form-item label="内部标识" field="value">
          <a-input v-model="groupForm.value" maxlength="60" placeholder="可选，留空将自动生成" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="modelDialogVisible"
      :title="editingModelId ? '编辑 CPU 型号' : '新建 CPU 型号'"
      width="min(520px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="modelSubmitting"
      :on-before-ok="handleSubmitModel"
    >
      <a-form ref="modelFormRef" :model="modelForm" :rules="modelRules" label-align="right">
        <a-form-item label="型号名称" field="name">
          <a-input v-model="modelForm.name" maxlength="80" placeholder="例如：Intel Xeon Gold 6133" />
        </a-form-item>
        <a-form-item label="内部标识" field="value">
          <a-input v-model="modelForm.value" maxlength="60" placeholder="可选，留空将自动生成" />
        </a-form-item>
        <a-form-item label="主频" field="base_frequency">
          <a-input v-model="modelForm.base_frequency" maxlength="40" placeholder="例如：2.50">
            <template #suffix>{{ FREQUENCY_UNIT }}</template>
          </a-input>
        </a-form-item>
        <a-form-item label="睿频" field="turbo_frequency">
          <a-input v-model="modelForm.turbo_frequency" maxlength="40" placeholder="例如：3.20">
            <template #suffix>{{ FREQUENCY_UNIT }}</template>
          </a-input>
        </a-form-item>
      </a-form>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconPlus } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';

import type { CpuModelGroupRecord, CpuModelRecord, ProductBindingRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import DataState from '@/components/data-state/index.vue';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import ProductBindingTreeSelect from '@/components/product-binding-tree-select/index.vue';
import { AdminPermissions } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { normalizeProductBindings as normalizeBindings } from '@/hooks/useProductBindingTree';
import { useUnsavedGuard } from '@/hooks/useUnsavedGuard';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminCpuModels' });

// 与 index.less 的 `max-width: 767.98px` 同源；配置类列表保留表格并横向滚动。
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

// CPU 目录与实例规格一样走 PRODUCT_MANAGE 写权限，只读岗看不到写入口
const canManage = computed(() => hasAdminPermission(AdminPermissions.PRODUCT_MANAGE));

const FREQUENCY_UNIT = 'GHz';

type CpuModel = Omit<
  CpuModelRecord,
  'id' | 'value' | 'name' | 'base_frequency' | 'turbo_frequency' | 'sort_order' | 'bindings' | 'binding_ids'
> & {
  id: string;
  value: string;
  name: string;
  base_frequency: string;
  turbo_frequency: string;
  sort_order: number;
  bindings: ProductBindingRecord[];
  binding_ids: string[];
};

type CpuGroup = Omit<CpuModelGroupRecord, 'id' | 'value' | 'name' | 'sort_order' | 'model_count' | 'models'> & {
  id: string;
  value: string;
  name: string;
  sort_order: number;
  model_count: number;
  models: CpuModel[];
};

const saving = ref(false);
// 分组/型号的增删改只落在本地数组，必须显式「保存目录」才落库，
// 因此用 dirty 标记把「已生效」与「待保存」区分开（docs/DESIGN.md §4.4 状态可感知）。
const dirty = ref(false);
useUnsavedGuard(() => dirty.value, {
  message: 'CPU 型号目录有未保存的修改，离开后这些改动会丢失。',
});
const groupSubmitting = ref(false);
const modelSubmitting = ref(false);
const activeGroupId = ref('');

// CPU 目录是「拉取一次 + 本地编辑 + 显式保存」的双栏编辑器，接列表引擎只取请求竞态、
// 统一错误提示与三态空文案；无筛选、无分页器（后端 CpuModelCatalogController 恒返回 page=1）。
// immediate: false —— 首屏加载统一走 loadCatalog，避免与下方 onMounted 双发。
const {
  list: groups,
  loading,
  error,
  loadList,
} = useListPage<Record<string, never>, CpuGroup>({
  defaultFilters: {},
  immediate: false,
  onError: (error) => Message.error(errorMessage(error, '加载 CPU 型号目录失败')),
  fetch: async () => {
    const response = await adminApi.cpuModelCatalog.list();
    const list = (response.list || []).map((item, index) => normalizeGroup(item, index));
    return { list, total: list.length };
  },
  afterLoad: (list) => {
    syncActiveGroup(list);
    dirty.value = false;
  },
});
const groupDialogVisible = ref(false);
const modelDialogVisible = ref(false);
const editingGroupId = ref('');
const editingModelId = ref('');
const groupFormRef = ref<FormInstance>();
const modelFormRef = ref<FormInstance>();

const groupForm = reactive({ name: '', value: '' });
const modelForm = reactive({ name: '', value: '', base_frequency: '', turbo_frequency: '' });

const groupRules: Record<string, FieldRule[]> = {
  name: [{ required: true, message: '请输入 CPU 分组名称' }],
};
const modelRules: Record<string, FieldRule[]> = {
  name: [{ required: true, message: '请输入 CPU 型号名称' }],
};

// 列宽收敛：型号名与内部标识合并双行（省 220px，型号名可省略、标识是同一对象的别名）；
// 主频双行只需 140；操作列 140→160（编辑+删除实测需 128px + 内边距）。
const columns: TableColumnData[] = [
  { dataIndex: 'name', title: '型号 / 标识', width: 180, slotName: 'name' },
  { dataIndex: 'frequency', title: '主频 / 睿频', width: 140, slotName: 'frequency' },
  { dataIndex: 'sort_order', title: '排序', width: 80 },
  { dataIndex: 'bindings', title: '绑定配置', width: 200, slotName: 'bindings' },
  { dataIndex: 'operation', title: '操作', width: 160, fixed: 'right', slotName: 'operation' },
];

const currentGroup = computed(() => groups.value.find((item) => item.id === activeGroupId.value) || null);

function createLocalId(prefix: string) {
  return `${prefix}_${Date.now()}_${Math.random().toString(36).slice(2, 8)}`;
}

function slugify(value: unknown) {
  return String(value || '')
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9\u4E00-\u9FA5]+/g, '_')
    .replace(/^_+|_+$/g, '')
    .slice(0, 60);
}

function stripFrequencyUnit(value: unknown) {
  return String(value || '')
    .trim()
    .replace(/\s*GHz$/i, '');
}

function buildFrequencyPayload(value: unknown) {
  const normalized = stripFrequencyUnit(value);
  if (!normalized) return '';
  return /^[+-]?\d+(?:\.\d+)?$/.test(normalized) ? `${normalized}${FREQUENCY_UNIT}` : normalized;
}

function displayFrequency(value: unknown) {
  const normalized = stripFrequencyUnit(value);
  if (!normalized) return '-';
  return /^[+-]?\d+(?:\.\d+)?$/.test(normalized) ? `${normalized}${FREQUENCY_UNIT}` : normalized;
}

function normalizeModel(modelValue: unknown, index = 0): CpuModel {
  const model = toPlainRecord(modelValue);
  const bindings = normalizeBindings(model.bindings);
  const name = String(model.name || '').trim();
  return {
    ...model,
    id: String(model.id || createLocalId('model')),
    value: String(model.value || slugify(name || `model-${index + 1}`)),
    name,
    base_frequency: stripFrequencyUnit(model.base_frequency),
    turbo_frequency: stripFrequencyUnit(model.turbo_frequency),
    sort_order: Number(model.sort_order || index + 1),
    bindings,
    binding_ids: bindings
      .map((binding) => String(binding.product_id || '').trim())
      .filter((id) => /^\d+$/.test(id) && Number(id) > 0),
  };
}

function normalizeGroup(groupValue: unknown, index = 0): CpuGroup {
  const group = toPlainRecord(groupValue);
  const rawModels = Array.isArray(group.models) ? group.models : [];
  const models = rawModels.map((model, modelIndex) => normalizeModel(model, modelIndex));
  const name = String(group.name || '').trim();
  return {
    ...group,
    id: String(group.id || createLocalId('group')),
    value: String(group.value || slugify(name || `group-${index + 1}`)),
    name,
    sort_order: Number(group.sort_order || index + 1),
    model_count: Number(group.model_count || models.length),
    models,
  };
}

/** 选中分组失效时回落到第一个分组，保证右栏始终有内容或明确的空态 */
function syncActiveGroup(list: CpuGroup[]) {
  if (!list.length) {
    activeGroupId.value = '';
    return;
  }
  if (!list.some((item) => item.id === activeGroupId.value)) {
    activeGroupId.value = list[0].id;
  }
}

/** 只在删除分组等本地变更后重建左栏，不走服务端 */
function rebuildCatalogState(list: unknown[]) {
  groups.value = list.map((item, index) => normalizeGroup(item, index));
  syncActiveGroup(groups.value);
}

/** 拉取服务端目录；错误提示与 loading 由列表引擎统一处理 */
function loadCatalog() {
  return loadList();
}

function openGroupDialog(group?: CpuGroup) {
  editingGroupId.value = group?.id || '';
  Object.assign(groupForm, {
    name: group?.name || '',
    value: group?.value || '',
  });
  groupDialogVisible.value = true;
}

function openModelDialog(model?: CpuModel) {
  if (!currentGroup.value) {
    Message.warning('请先选择 CPU 分组');
    return;
  }
  editingModelId.value = model?.id || '';
  Object.assign(modelForm, {
    name: model?.name || '',
    value: model?.value || '',
    base_frequency: stripFrequencyUnit(model?.base_frequency),
    turbo_frequency: stripFrequencyUnit(model?.turbo_frequency),
  });
  modelDialogVisible.value = true;
}

async function handleSubmitGroup(): Promise<boolean> {
  const validateResult = await groupFormRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return false;
  const name = String(groupForm.name || '').trim();
  const duplicated = groups.value.find((item) => item.name === name && item.id !== editingGroupId.value);
  if (duplicated) {
    Message.warning('CPU 分组名称不能重复');
    return false;
  }

  groupSubmitting.value = true;
  try {
    if (editingGroupId.value) {
      groups.value = groups.value.map((item, index) =>
        item.id === editingGroupId.value
          ? {
              ...item,
              name,
              value: String(groupForm.value || '').trim() || slugify(name),
              sort_order: index + 1,
            }
          : item,
      );
    } else {
      const nextGroup = normalizeGroup(
        {
          id: createLocalId('group'),
          name,
          value: String(groupForm.value || '').trim() || slugify(name),
          models: [],
        },
        groups.value.length,
      );
      groups.value = [...groups.value, nextGroup];
      activeGroupId.value = nextGroup.id;
    }
    dirty.value = true;
    Message.success(
      editingGroupId.value ? 'CPU 分组已编辑，请点「保存目录」生效' : 'CPU 分组已新建，请点「保存目录」生效',
    );
    return true;
  } finally {
    groupSubmitting.value = false;
  }
}

async function handleSubmitModel(): Promise<boolean> {
  const validateResult = await modelFormRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return false;
  if (!currentGroup.value) return false;

  const name = String(modelForm.name || '').trim();
  const duplicated = currentGroup.value.models.find((item) => item.name === name && item.id !== editingModelId.value);
  if (duplicated) {
    Message.warning('同一 CPU 分组下的型号名称不能重复');
    return false;
  }

  modelSubmitting.value = true;
  try {
    const groupId = currentGroup.value.id;
    groups.value = groups.value.map((group) => {
      if (group.id !== groupId) return group;
      const nextModel = {
        id: editingModelId.value || createLocalId('model'),
        value: String(modelForm.value || '').trim() || slugify(name),
        name,
        base_frequency: stripFrequencyUnit(modelForm.base_frequency),
        turbo_frequency: stripFrequencyUnit(modelForm.turbo_frequency),
        sort_order: group.models.length + 1,
        bindings: [] as ProductBindingRecord[],
        binding_ids: [] as string[],
      };
      const models = editingModelId.value
        ? group.models.map((item, index) =>
            item.id === editingModelId.value ? { ...item, ...nextModel, sort_order: index + 1 } : item,
          )
        : [...group.models, nextModel];
      return {
        ...group,
        model_count: models.length,
        models,
      };
    });
    dirty.value = true;
    Message.success(
      editingModelId.value ? 'CPU 型号已编辑，请点「保存目录」生效' : 'CPU 型号已新建，请点「保存目录」生效',
    );
    return true;
  } finally {
    modelSubmitting.value = false;
  }
}

function handleDeleteGroup(group: CpuGroup) {
  const dialog = Modal.confirm({
    title: '删除 CPU 分组',
    content: `确认删除「${group.name || group.id}」吗？`,
    okText: '确定',
    cancelText: '取消',
    onOk() {
      rebuildCatalogState(groups.value.filter((item) => item.id !== group.id));
      dirty.value = true;
      Message.success('CPU 分组已删除，请点「保存目录」生效');
      dialog.close();
    },
  });
}

function handleDeleteModel(model: CpuModel) {
  if (!currentGroup.value) return;
  const groupId = currentGroup.value.id;
  const dialog = Modal.confirm({
    title: '删除 CPU 型号',
    content: `确认删除「${model.name || model.id}」吗？`,
    okText: '确定',
    cancelText: '取消',
    onOk() {
      groups.value = groups.value.map((group) => {
        if (group.id !== groupId) return group;
        const models = group.models
          .filter((item) => item.id !== model.id)
          .map((item, index) => ({ ...item, sort_order: index + 1 }));
        return {
          ...group,
          model_count: models.length,
          models,
        };
      });
      dirty.value = true;
      Message.success('CPU 型号已删除，请点「保存目录」生效');
      dialog.close();
    },
  });
}

function handleBindingSelectionChange(
  row: CpuModel,
  payload: { binding_ids: string[]; bindings: ProductBindingRecord[] },
) {
  row.binding_ids = payload.binding_ids;
  row.bindings = payload.bindings;
  dirty.value = true;
}

function buildPayload(): CpuModelGroupRecord[] {
  return groups.value.map((group, groupIndex) => ({
    id: group.id,
    value: String(group.value || '').trim() || slugify(group.name),
    name: String(group.name || '').trim(),
    sort_order: groupIndex + 1,
    models: group.models.map((model, modelIndex) => ({
      id: model.id,
      value: String(model.value || '').trim() || slugify(model.name),
      name: String(model.name || '').trim(),
      base_frequency: buildFrequencyPayload(model.base_frequency),
      turbo_frequency: buildFrequencyPayload(model.turbo_frequency),
      sort_order: modelIndex + 1,
      bindings: model.bindings,
    })),
  }));
}

async function handleSave() {
  if (!groups.value.length) {
    Message.warning('请至少新建一个 CPU 分组');
    return;
  }
  saving.value = true;
  try {
    const response = await adminApi.cpuModelCatalog.save({ list: buildPayload() });
    rebuildCatalogState(response.list || []);
    dirty.value = false;
    Message.success('CPU 型号目录已保存');
  } catch (error) {
    Message.error(errorMessage(error, '保存 CPU 型号目录失败'));
  } finally {
    saving.value = false;
  }
}

function toPlainRecord(value: unknown) {
  return value && typeof value === 'object' ? (value as Record<string, unknown>) : {};
}

onMounted(() => {
  void loadCatalog();
});
</script>
