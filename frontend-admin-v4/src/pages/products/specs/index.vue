<template>
  <page-container class="specs-page">
    <a-alert v-if="dirty" type="warning" title="规格目录有未保存的修改，请点「保存目录」后生效。" />

    <list-page-layout :mobile-view="isMobile ? 'scroll' : undefined">
      <!-- 筛选：关键字 + 绑定状态；查询/重置与新增统一放右侧操作组 -->
      <template #filter>
        <a-input
          v-model="filters.keyword"
          class="specs-filter-keyword"
          allow-clear
          placeholder="搜索规格文本 / 别名 / 绑定配置"
          @press-enter="requestReload"
          @clear="requestReload"
        >
          <template #suffix><icon-search /></template>
        </a-input>
        <a-select
          v-model="filters.binding_status"
          class="specs-filter-status"
          allow-clear
          placeholder="绑定状态"
          @change="requestReload"
        >
          <a-option value="bound" label="已绑定" />
          <a-option value="unbound" label="未绑定" />
        </a-select>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="requestReload">查询</a-button>
        <a-button @click="resetFilters">重置</a-button>
        <a-button v-if="canManage" type="outline" @click="openSpecDialog()">
          <template #icon><icon-plus /></template>
          新增规格
        </a-button>
      </template>

      <!-- 页面级动作：整目录写回，放工具栏右侧（Arco Pro list 模板口径）。
           只读角色不提供该动作，条件挂在 template 上，避免渲染一条空工具栏占位。 -->
      <template v-if="canManage" #toolbar-right>
        <a-button :loading="saving" type="primary" @click="handleSave">保存目录</a-button>
      </template>

      <!-- 手机端为横向滚动形态，形态标记由 ListPageLayout 的 mobile-view 透传 -->
      <div class="table-scroll">
        <a-table
          row-key="id"
          :data="specs"
          :columns="columns"
          :loading="loading"
          :hoverable="true"
          :bordered="false"
          :pagination="false"
          aria-label="实例规格列表"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无数据'" />
          </template>
          <template #spec="{ record }">
            <div class="spec-cell">
              <strong>{{ record.text || '-' }}</strong>
              <span>{{ record.alias || '未填写别名' }}</span>
            </div>
          </template>
          <template #status="{ record }">
            <a-tag :color="arcoTagColor(record.status === '隐藏' ? 'default' : 'success')">
              {{ record.status || '展示中' }}
            </a-tag>
          </template>
          <template #bindings="{ record }">
            <product-binding-tree-select
              v-if="canManage"
              v-model="record.binding_ids"
              mode="batch"
              :existing-bindings="record.bindings"
              @change="handleBindingSelectionChange(record, $event)"
            />
            <span v-else class="muted">
              {{ record.bindings.length ? `已绑定 ${record.bindings.length} 项` : '未绑定' }}
            </span>
          </template>
          <template #operation="{ record }">
            <a-space v-if="canManage" size="small">
              <a-button size="small" type="primary" @click="openSpecDialog(record)">编辑</a-button>
              <a-button size="small" status="danger" type="text" @click="handleDeleteSpec(record)">删除</a-button>
            </a-space>
            <span v-else class="muted">只读</span>
          </template>
        </a-table>
      </div>

      <p class="specs-footer">规格目录会统一保存到后台设置中，绑定配置仅保存关联信息。</p>
    </list-page-layout>

    <a-modal
      v-model:visible="specDialogVisible"
      :title="editingSpecId ? '编辑实例规格' : '新建实例规格'"
      width="min(540px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="dialogSubmitting"
      :on-before-ok="handleSubmitSpec"
      @close="handleDialogClosed"
    >
      <a-form ref="specFormRef" :model="specForm" :rules="specRules" label-align="right">
        <a-form-item label="实例规格文本" field="text">
          <a-input v-model="specForm.text" maxlength="80" placeholder="例如：ecs.g9i.2c2g" />
        </a-form-item>
        <a-form-item label="别名" field="alias">
          <a-input v-model="specForm.alias" maxlength="80" placeholder="例如：2 核 2G" />
        </a-form-item>
        <a-form-item label="状态" field="status">
          <a-select v-model="specForm.status">
            <a-option value="展示中" label="展示中" />
            <a-option value="隐藏" label="隐藏" />
          </a-select>
        </a-form-item>
        <!-- 手机端表格不渲染「绑定配置」列，绑定改在这里编辑；桌面仍用表格列，避免两份编辑器同时存在 -->
        <a-form-item v-if="isMobile && canManage" label="绑定配置">
          <product-binding-tree-select
            v-model="specForm.binding_ids"
            mode="batch"
            :existing-bindings="specForm.bindings"
            @change="handleDialogBindingChange"
          />
        </a-form-item>
      </a-form>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconPlus, IconSearch } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';

import type { InstanceSpecRecord, ProductBindingRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import ProductBindingTreeSelect from '@/components/product-binding-tree-select/index.vue';
import { AdminPermissions } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { normalizeProductBindings } from '@/hooks/useProductBindingTree';
import { useUnsavedGuard } from '@/hooks/useUnsavedGuard';
import { arcoTagColor } from '@/utils/arcoStatus';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminSpecs' });

// 与 index.less 的 `max-width: 767.98px` 同源；配置类列表在手机端保留表格并横向滚动。
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

type SpecRecord = Omit<
  InstanceSpecRecord,
  'id' | 'value' | 'text' | 'alias' | 'status' | 'sort_order' | 'bindings' | 'binding_ids'
> & {
  id: string;
  value: string;
  text: string;
  alias: string;
  status: string;
  sort_order: number;
  bindings: ProductBindingRecord[];
  binding_ids: string[];
};

// 规格目录写入后再保存，缺少按钮级门禁等于让只读角色改商品绑定
const canManage = computed(() => hasAdminPermission(AdminPermissions.PRODUCT_MANAGE));

const saving = ref(false);
const dialogSubmitting = ref(false);
// 新增/编辑/删除只改本地数组，必须显式「保存目录」才落库
const dirty = ref(false);
useUnsavedGuard(() => dirty.value, {
  message: '实例规格目录有未保存的修改，离开后这些改动会丢失。',
});
const specDialogVisible = ref(false);
const editingSpecId = ref('');
const specFormRef = ref<FormInstance>();

interface SpecFilter {
  keyword: string;
  binding_status: string;
}

// 规格目录是「拉取一次 + 本地编辑 + 显式保存」的编辑器，接列表引擎只取请求竞态、
// 统一错误提示与三态空文案；分页器不渲染（后端 InstanceSpecCatalogController 恒返回 page=1）。
// immediate: false —— 首屏加载走下方 loadCatalog，与「有未保存修改时先确认」的入口保持一致。
const {
  filters,
  list: specs,
  loading,
  loadList,
  hasActiveFilters,
} = useListPage<SpecFilter, SpecRecord>({
  defaultFilters: { keyword: '', binding_status: '' },
  immediate: false,
  onError: (error) => Message.error(errorMessage(error, '加载实例规格失败')),
  fetch: async (params) => {
    const response = await adminApi.instanceSpecCatalog.list({
      keyword: String(params.keyword || '').trim() || undefined,
      binding_status: params.binding_status || undefined,
    });
    const list = (response.list || []).map((item, index) => normalizeSpec(item, index));
    return { list, total: list.length };
  },
  afterLoad: () => {
    dirty.value = false;
  },
});

const specForm = reactive({
  text: '',
  value: '',
  alias: '',
  status: '展示中',
  // 手机端没有「绑定配置」列，绑定改在弹窗里编辑；桌面仍走表格列，弹窗不渲染该字段
  binding_ids: [] as string[],
  bindings: [] as ProductBindingRecord[],
});

const specRules: Record<string, FieldRule[]> = {
  text: [{ required: true, message: '请输入实例规格文本' }],
};

/* 手机端只留「规格 / 状态 / 操作」：绑定配置属于详情信息，
   5 列合计 1060px 在 443px 视口下只能看到 3 列，且会被固定操作列压住 */
const columns = computed<TableColumnData[]>(() => {
  if (isMobile.value) {
    return [
      { dataIndex: 'spec', title: '实例规格文本', minWidth: 150, slotName: 'spec' },
      { dataIndex: 'status', title: '状态', width: 84, slotName: 'status' },
      { dataIndex: 'operation', title: '操作', width: 132, fixed: 'right', slotName: 'operation' },
    ];
  }
  return [
    { dataIndex: 'spec', title: '实例规格文本', minWidth: 220, slotName: 'spec' },
    { dataIndex: 'status', title: '状态', width: 110, slotName: 'status' },
    { dataIndex: 'bindings', title: '绑定配置', minWidth: 360, slotName: 'bindings' },
    { dataIndex: 'operation', title: '操作', width: 150, fixed: 'right', slotName: 'operation' },
  ];
});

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

function normalizeSpec(itemValue: unknown, index = 0): SpecRecord {
  const item = toPlainRecord(itemValue);
  const bindings = normalizeProductBindings(item.bindings);
  const text = String(item.text || item.name || '').trim();
  return {
    ...item,
    id: String(item.id || createLocalId('spec')),
    value: String(item.value || slugify(text || item.alias || `spec-${index + 1}`)),
    text,
    alias: String(item.alias || '').trim(),
    status: String(item.status || '展示中').trim() || '展示中',
    sort_order: Number(item.sort_order || index + 1),
    bindings,
    binding_ids: bindings
      .map((binding) => String(binding.product_id || '').trim())
      .filter((id) => /^\d+$/.test(id) && Number(id) > 0),
  };
}

/** 重置筛选并重新拉取；提交式筛选必须成对提供「查询/重置」（docs/DESIGN.md §5.1） */
function resetFilters() {
  filters.keyword = '';
  filters.binding_status = '';
  requestReload();
}

/** 筛选会重拉服务端数据并丢弃本地改动，未保存时先确认（docs/DESIGN.md §4.4 长表单离开保护） */
function requestReload() {
  if (!dirty.value) {
    void loadCatalog();
    return;
  }
  const dialog = Modal.confirm({
    title: '放弃未保存的修改',
    content: '规格目录有未保存的修改，继续会重新从服务端加载并丢弃这些修改。',
    okText: '丢弃并继续',
    cancelText: '取消',
    onOk() {
      dialog.close();
      void loadCatalog();
    },
  });
}

/** 拉取服务端目录；错误提示与 loading 由列表引擎统一处理 */
function loadCatalog() {
  return loadList();
}

function openSpecDialog(spec?: SpecRecord) {
  editingSpecId.value = spec?.id || '';
  Object.assign(specForm, {
    text: spec?.text || '',
    value: spec?.value || '',
    alias: spec?.alias || '',
    status: spec?.status || '展示中',
    binding_ids: [...(spec?.binding_ids || [])],
    bindings: normalizeProductBindings(spec?.bindings),
  });
  specDialogVisible.value = true;
}

function handleDialogClosed() {
  specFormRef.value?.clearValidate?.();
}

async function handleSubmitSpec(): Promise<boolean> {
  const validateResult = await specFormRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return false;

  const text = String(specForm.text || '').trim();
  const duplicated = specs.value.find((item) => item.text === text && item.id !== editingSpecId.value);
  if (duplicated) {
    Message.warning('实例规格文本不能重复');
    return false;
  }

  dialogSubmitting.value = true;
  try {
    const nextValue = String(specForm.value || '').trim() || slugify(text);
    // 手机端在弹窗里改过绑定：以弹窗值为准；桌面未渲染该字段，保持原行绑定不变
    const nextBindings = isMobile.value ? specForm.bindings : undefined;
    const nextBindingIds = isMobile.value ? [...specForm.binding_ids] : undefined;
    if (editingSpecId.value) {
      specs.value = specs.value.map((item, index) =>
        item.id === editingSpecId.value
          ? {
              ...item,
              text,
              value: nextValue,
              alias: String(specForm.alias || '').trim(),
              status: String(specForm.status || '展示中').trim() || '展示中',
              sort_order: index + 1,
              ...(nextBindings ? { bindings: nextBindings, binding_ids: nextBindingIds } : {}),
            }
          : item,
      );
    } else {
      specs.value = [
        ...specs.value,
        normalizeSpec(
          {
            id: createLocalId('spec'),
            text,
            value: nextValue,
            alias: specForm.alias,
            status: specForm.status,
            bindings: nextBindings || [],
          },
          specs.value.length,
        ),
      ];
    }
    dirty.value = true;
    Message.success(
      editingSpecId.value ? '实例规格已编辑，请点「保存目录」生效' : '实例规格已新建，请点「保存目录」生效',
    );
    return true;
  } finally {
    dialogSubmitting.value = false;
  }
}

function handleDeleteSpec(row: SpecRecord) {
  const dialog = Modal.confirm({
    title: '删除实例规格',
    content: `确认删除「${row.text || row.id}」吗？`,
    okText: '确定',
    cancelText: '取消',
    onOk() {
      specs.value = specs.value.filter((item) => item.id !== row.id);
      dirty.value = true;
      Message.success('实例规格已删除，请点「保存目录」生效');
      dialog.close();
    },
  });
}

function handleBindingSelectionChange(
  row: SpecRecord,
  payload: { binding_ids: string[]; bindings: ProductBindingRecord[] },
) {
  row.bindings = payload.bindings;
  row.binding_ids = payload.binding_ids;
  dirty.value = true;
}

/** 弹窗内的绑定选择（手机端）：只更新表单，提交时再写入行 */
function handleDialogBindingChange(payload: { binding_ids: string[]; bindings: ProductBindingRecord[] }) {
  specForm.binding_ids = payload.binding_ids;
  specForm.bindings = payload.bindings;
}

function buildPayload(): InstanceSpecRecord[] {
  return specs.value.map((spec, index) => ({
    id: spec.id,
    value: String(spec.value || '').trim() || slugify(spec.text),
    text: String(spec.text || '').trim(),
    alias: String(spec.alias || '').trim(),
    status: String(spec.status || '展示中').trim() || '展示中',
    sort_order: index + 1,
    bindings: spec.bindings,
  }));
}

async function handleSave() {
  if (!specs.value.length) {
    Message.warning('请至少新建一个实例规格');
    return;
  }
  saving.value = true;
  try {
    const response = await adminApi.instanceSpecCatalog.save({ list: buildPayload() });
    specs.value = (response.list || []).map((item, index) => normalizeSpec(item, index));
    dirty.value = false;
    Message.success('实例规格目录已保存');
  } catch (error) {
    Message.error(errorMessage(error, '保存实例规格失败'));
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
