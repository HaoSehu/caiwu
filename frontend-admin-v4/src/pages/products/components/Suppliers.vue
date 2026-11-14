<template>
  <a-card :bordered="false">
    <div class="filter-row supplier-filter-row">
      <a-input
        v-model="supplierFilters.keyword"
        class="supplier-filter-keyword"
        allow-clear
        placeholder="搜索接口名称 / 用户名"
        @press-enter="handleSupplierSearch"
        @clear="handleSupplierSearch"
      >
        <template #suffix><icon-search /></template>
      </a-input>
      <a-select
        v-model="supplierFilters.status"
        class="supplier-filter-status"
        allow-clear
        placeholder="接口状态"
        @change="handleSupplierSearch"
      >
        <a-option :value="1" label="启用中" />
        <a-option :value="0" label="已停用" />
      </a-select>
      <div class="supplier-filter-actions">
        <a-button type="primary" @click="handleSupplierSearch">查询</a-button>
        <a-button @click="resetSupplierFilters">重置</a-button>
        <a-button v-if="canManageSuppliers" type="primary" @click="openSupplierDialog()">
          <template #icon><icon-plus /></template>
          新增提供商
        </a-button>
      </div>
    </div>

    <div class="table-scroll" :data-mobile-view="isMobile ? 'scroll' : undefined">
      <a-table
        row-key="id"
        class="supplier-table"
        :data="suppliers"
        :columns="supplierColumns"
        :loading="supplierLoading"
        aria-label="提供商列表"
        :pagination="false"
      >
        <template #empty>
          <a-empty
            :description="
              supplierLoading
                ? '加载中…'
                : supplierFilters.keyword || supplierFilters.status !== ''
                  ? '未找到匹配结果'
                  : '暂无提供商'
            "
          />
        </template>
        <template #name="{ record }">
          <div class="supplier-name">
            <strong>{{ supplierCardTitle(record) }}</strong>
            <span v-if="supplierCardSubtitle(record)">{{ supplierCardSubtitle(record) }}</span>
          </div>
        </template>
        <template #status="{ record }">
          <a-tag
            v-if="supplierCardStatus(record).label"
            :color="arcoTagColor(supplierCardStatus(record).theme)"
            :variant="supplierCardStatus(record).variant"
          >
            {{ supplierCardStatus(record).label }}
          </a-tag>
          <span v-else>--</span>
        </template>
        <template #info="{ record }">
          <div v-if="supplierCardEmptyText(record)" class="supplier-info-empty">
            {{ supplierCardEmptyText(record) }}
          </div>
          <dl v-else class="supplier-info">
            <div v-for="field in supplierCardFields(record)" :key="supplierCardFieldKey(field)">
              <dt>{{ field.label }}</dt>
              <dd :class="supplierCardFieldClass(field)">{{ supplierCardFieldValue(field) }}</dd>
            </div>
          </dl>
        </template>
        <template #operation="{ record }">
          <div class="supplier-actions">
            <a-button size="small" type="primary" @click="openSupplierDialog(record)">{{
              canManageSuppliers ? '编辑' : '查看'
            }}</a-button>
            <a-button
              v-for="action in supplierCardActions(record)"
              :key="action.key"
              size="small"
              :variant="action.variant || 'text'"
              :theme="action.theme || 'default'"
              :loading="supplierCardActionLoading === supplierCardActionLoadingKey(record, action)"
              :disabled="supplierCardActionDisabled(action)"
              @click="handleSupplierCardAction(record, action)"
            >
              {{ action.label }}
            </a-button>
            <a-button
              v-if="canManageSuppliers"
              size="small"
              :loading="supplierActionLoading === record.id"
              type="text"
              @click="handleToggleSupplier(record)"
            >
              {{ Number(record.status) === 1 ? '停用' : '启用' }}
            </a-button>
            <a-button
              v-if="canManageSuppliers"
              size="small"
              status="danger"
              type="text"
              @click="handleDeleteSupplier(record)"
              >删除</a-button
            >
          </div>
        </template>
      </a-table>
    </div>

    <div v-if="supplierTotal > 0" class="pagination-row">
      <a-pagination
        :current="supplierPage"
        :page-size="supplierPageSize"
        :total="supplierTotal"
        :page-size-options="PAGE_SIZE_OPTIONS"
        show-jumper
        @change="
          (page: number) =>
            handleSupplierPageChange({ current: page, pageSize: supplierPageSize, total: supplierTotal })
        "
      />
    </div>
  </a-card>

  <a-modal
    v-model:visible="supplierBatchDialogVisible"
    :title="supplierBatchSupplier?.name ? `批量对接 · ${supplierBatchSupplier.name}` : '批量对接'"
    width="min(1080px, calc(100vw - 32px))"
    :ok-text="canSyncSuppliers ? '执行对接' : undefined"
    :ok-loading="supplierBatchSubmitting"
    :on-before-ok="handleSupplierBatchSubmit"
  >
    <div class="split-dialog-intro">
      <strong>左右穿梭对接商品</strong>
      <p>
        左侧选择当前提供商未对接商品，右侧选择当前系统分类作为导入位置，执行后会创建或更新本地商品并绑定当前提供商商品
        ID。
      </p>
    </div>

    <a-form class="supplier-batch-form" :model="supplierBatchForm" label-align="right">
      <div class="supplier-batch-settings">
        <a-form-item label="默认上架">
          <a-switch v-model="supplierBatchForm.default_status" :checked-value="1" :unchecked-value="0" />
        </a-form-item>
        <a-form-item label="自动开通">
          <a-switch v-model="supplierBatchForm.default_auto_setup" :checked-value="1" :unchecked-value="0" />
        </a-form-item>
        <a-form-item label="同步配置项">
          <a-switch v-model="supplierBatchForm.sync_config_options" :checked-value="1" :unchecked-value="0" />
        </a-form-item>
      </div>
    </a-form>

    <div class="supplier-batch-toolbar">
      <span>
        已选 {{ supplierBatchSelectedKeys.length }} / {{ supplierBatchPendingProducts.length }} 个未对接商品
        <template v-if="supplierBatchTargetGroupLabel">，对接到：{{ supplierBatchTargetGroupLabel }}</template>
      </span>
      <a-space size="small">
        <a-button size="small" :loading="supplierBatchLoading" type="outline" @click="reloadSupplierBatchProducts"
          >刷新商品</a-button
        >
        <a-button
          size="small"
          :disabled="!supplierBatchPendingProducts.length"
          type="text"
          @click="selectPendingSupplierBatchProducts"
        >
          选择未对接
        </a-button>
        <a-button
          size="small"
          :disabled="!supplierBatchSelectedKeys.length"
          type="text"
          @click="supplierBatchSelectedKeys = []"
        >
          清空
        </a-button>
      </a-space>
    </div>

    <div class="supplier-batch-transfer">
      <section class="supplier-batch-panel">
        <div class="supplier-batch-panel__head">
          <div class="supplier-batch-panel__title">
            <strong>未对接</strong>
            <span>上游商品结构（含已对接）</span>
          </div>
          <div class="supplier-batch-panel__actions">
            <a-tag color="orange"
              >未对接 {{ supplierBatchPendingProducts.length }}/{{ supplierBatchProducts.length }}</a-tag
            >
            <a-button
              size="small"
              :disabled="!supplierBatchRemoteRows.length"
              type="text"
              @click="setAllSupplierBatchRemoteExpanded(true)"
            >
              展开
            </a-button>
            <a-button
              size="small"
              :disabled="!supplierBatchRemoteRows.length"
              type="text"
              @click="setAllSupplierBatchRemoteExpanded(false)"
            >
              收起
            </a-button>
          </div>
        </div>
        <div class="supplier-tree" :class="{ 'is-loading': supplierBatchLoading }">
          <template v-if="supplierBatchRemoteRows.length">
            <div
              v-for="row in supplierBatchVisibleRemoteRows"
              :key="row.key"
              class="supplier-tree-node"
              :class="[
                `supplier-tree-node--${row.node_type}`,
                `supplier-tree-node--level-${Math.min(row.level, 3)}`,
                { 'is-disabled': row.node_type === 'product' && row.product?.is_connected },
              ]"
            >
              <span class="supplier-tree-node__indent" :style="{ width: `${row.level * 18}px` }" />
              <button
                v-if="row.node_type === 'group' && row.hasChildren"
                type="button"
                class="supplier-tree-toggle"
                :class="{ 'is-expanded': row.isExpanded }"
                :aria-label="row.isExpanded ? `收起${row.label}` : `展开${row.label}`"
                @click="toggleSupplierBatchRemoteGroup(row.key)"
              >
                <icon-right />
              </button>
              <span v-else class="supplier-tree-toggle supplier-tree-toggle--placeholder" />
              <template v-if="row.node_type === 'group'">
                <div class="supplier-tree-node__content">
                  <span class="supplier-tree-level-badge">L{{ row.level + 1 }}</span>
                  <span class="supplier-tree-node__label">{{ row.label }}</span>
                  <span v-if="row.count !== undefined" class="supplier-tree-node__count">{{ row.count }}</span>
                </div>
              </template>
              <template v-else>
                <div class="supplier-tree-node__content supplier-tree-node__content--product">
                  <a-checkbox
                    :checked="supplierBatchSelectedKeySet.has(row.productId || 0)"
                    :disabled="row.product?.is_connected"
                    @change="
                      (checked: boolean | (string | number | boolean)[]) =>
                        !row.product?.is_connected &&
                        handleSupplierBatchProductCheck(row.productId || 0, Boolean(checked))
                    "
                  />
                  <div class="supplier-tree-product">
                    <strong>{{ row.product?.name || '-' }}</strong>
                    <span>
                      {{ row.product?.type_label || row.product?.remote_group_name || '-' }}
                      <template v-if="row.product?.is_connected"> · 已对接</template>
                    </span>
                  </div>
                </div>
              </template>
            </div>
          </template>
          <a-empty v-else :description="supplierBatchLoading ? '正在加载上游商品' : '暂无上游商品'" />
        </div>
      </section>

      <div class="supplier-batch-transfer__action">
        <a-button
          :disabled="!supplierBatchSelectedKeys.length || !supplierBatchTargetGroupKey"
          :loading="supplierBatchSubmitting"
          type="primary"
          @click="submitSupplierBatchConnect"
        >
          对接
        </a-button>
      </div>

      <section class="supplier-batch-panel">
        <div class="supplier-batch-panel__head">
          <div class="supplier-batch-panel__title">
            <strong>已对接</strong>
            <span>当前系统全部商品结构</span>
          </div>
          <div class="supplier-batch-panel__actions">
            <a-tag color="green">{{ supplierBatchLocalProducts.length }}</a-tag>
            <a-button
              size="small"
              :disabled="!supplierBatchConnectedRows.length"
              type="text"
              @click="setAllSupplierBatchLocalExpanded(true)"
            >
              展开
            </a-button>
            <a-button
              size="small"
              :disabled="!supplierBatchConnectedRows.length"
              type="text"
              @click="setAllSupplierBatchLocalExpanded(false)"
            >
              收起
            </a-button>
          </div>
        </div>
        <div class="supplier-tree supplier-tree--target">
          <template v-if="supplierBatchConnectedRows.length">
            <div
              v-for="row in supplierBatchVisibleConnectedRows"
              :key="row.key"
              class="supplier-tree-node"
              :class="[`supplier-tree-node--${row.node_type}`, `supplier-tree-node--level-${Math.min(row.level, 3)}`]"
            >
              <span class="supplier-tree-node__indent" :style="{ width: `${row.level * 18}px` }" />
              <button
                v-if="row.node_type === 'group' && row.hasChildren"
                type="button"
                class="supplier-tree-toggle"
                :class="{ 'is-expanded': row.isExpanded }"
                :aria-label="row.isExpanded ? `收起${row.label}` : `展开${row.label}`"
                @click="toggleSupplierBatchLocalGroup(row.key)"
              >
                <icon-right />
              </button>
              <span v-else class="supplier-tree-toggle supplier-tree-toggle--placeholder" />
              <template v-if="row.node_type === 'group'">
                <button
                  type="button"
                  class="supplier-tree-node__content"
                  :class="{
                    'is-selected': row.groupKey && row.groupKey === supplierBatchTargetGroupKey,
                    'is-selectable': row.selectable,
                  }"
                  :disabled="!row.selectable"
                  @click="row.selectable && selectSupplierBatchTargetGroup(row.groupKey || '')"
                >
                  <span class="supplier-tree-level-badge">L{{ row.level + 1 }}</span>
                  <span class="supplier-tree-node__label">{{ row.label }}</span>
                  <span v-if="row.count !== undefined" class="supplier-tree-node__count">{{ row.count }}</span>
                </button>
              </template>
              <template v-else>
                <div class="supplier-tree-node__content supplier-tree-node__content--product">
                  <span class="supplier-tree-node__leaf-dot" />
                  <div class="supplier-tree-product">
                    <strong>{{ localProductDisplayName(row.localProduct) }}</strong>
                    <span>{{ localProductSubtitle(row.localProduct) }}</span>
                  </div>
                </div>
              </template>
            </div>
          </template>
          <a-empty v-else description="暂无系统商品分类" />
        </div>
      </section>
    </div>

    <div v-if="supplierBatchResult" class="supplier-batch-result">
      新增 {{ supplierBatchResult.created_count || 0 }}，更新 {{ supplierBatchResult.updated_count || 0 }}，跳过
      {{ supplierBatchResult.skipped_count || 0 }}
      <ul v-if="supplierBatchSkippedSummary.length" class="supplier-batch-skipped">
        <li v-for="item in supplierBatchSkippedSummary" :key="item.reason">{{ item.reason }} × {{ item.count }}</li>
      </ul>
    </div>
  </a-modal>

  <a-modal
    v-model:visible="supplierDialogVisible"
    :title="editingSupplier ? '编辑提供商' : '新增提供商'"
    width="min(620px, calc(100vw - 32px))"
    :ok-text="canManageSuppliers ? '确定' : undefined"
    :ok-loading="supplierSubmitting"
    :on-before-ok="submitSupplier"
  >
    <a-form
      ref="supplierFormRef"
      :model="supplierForm"
      :rules="supplierRules"
      label-align="right"
      :disabled="!canManageSuppliers"
    >
      <a-form-item label="插件提供商" field="provider_key">
        <a-select v-model="supplierForm.provider_key" allow-search @change="handleSupplierProviderChange">
          <a-option v-for="item in providerTypeOptions" :key="item.value" :label="item.label" :value="item.value" />
        </a-select>
      </a-form-item>
      <a-form-item label="接口名称" field="name"><a-input v-model="supplierForm.name" /></a-form-item>
      <div v-if="selectedSupplierFormHelp" class="supplier-form-help">{{ selectedSupplierFormHelp }}</div>
      <a-form-item v-for="field in supplierCredentialFields" :key="field.key" :label="field.label" :name="field.key">
        <a-select
          v-if="field.type === 'select'"
          v-model:model-value="supplierCredentialValues[field.key] as any"
          :placeholder="field.placeholder || `请选择${field.label}`"
          allow-clear
          allow-search
        >
          <a-option
            v-for="option in field.options || []"
            :key="String(option.value)"
            :label="option.label"
            :value="option.value"
          />
        </a-select>
        <a-switch
          v-else-if="field.type === 'switch' || field.type === 'boolean'"
          v-model:model-value="supplierCredentialValues[field.key] as any"
        />
        <a-input-number
          v-else-if="field.type === 'number'"
          v-model:model-value="supplierCredentialValues[field.key] as any"
          :placeholder="field.placeholder || `请输入${field.label}`"
          style="width: 100%"
        />
        <a-textarea
          v-else-if="field.type === 'textarea'"
          v-model:model-value="supplierCredentialValues[field.key] as any"
          :autosize="{ minRows: 3, maxRows: 6 }"
          :placeholder="field.placeholder || `请输入${field.label}`"
        />
        <secret-input
          v-else-if="field.secret"
          :model-value="secretSupplierFieldValue(field)"
          :has-value="hasExistingSupplierSecret(field)"
          :placeholder="supplierFieldPlaceholder(field)"
          :reset-key="supplierSecretResetKey(field)"
          :can-reveal="canRevealSupplierSecrets"
          :reveal="() => revealSupplierSecret(field)"
          @update:model-value="(value: string) => (supplierCredentialValues[field.key] = value)"
          @edited-change="(value: boolean) => (supplierSecretEdited[field.key] = value)"
          @reveal-error="(error: unknown) => Message.error(errorMessage(error, '读取敏感配置失败'))"
        />
        <a-input
          v-else
          v-model:model-value="supplierCredentialValues[field.key] as any"
          :type="field.type === 'password' ? 'password' : 'text'"
          allow-clear
          :placeholder="supplierFieldPlaceholder(field)"
        />
        <p v-if="field.description" class="supplier-field-tip">{{ field.description }}</p>
      </a-form-item>
      <a-form-item label="状态" field="status"
        ><a-switch v-model="supplierForm.status" :checked-value="1" :unchecked-value="0"
      /></a-form-item>
    </a-form>
  </a-modal>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconPlus, IconRight, IconSearch } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';

import type { ProductCategoryRecord, ProductRecord } from '@/api/product';
import { productApi } from '@/api/product';
import type {
  ProviderTypeRecord,
  SupplierCardAction,
  SupplierCardField,
  SupplierCardStatus,
  SupplierFormField,
  SupplierFormSchema,
  SupplierRecord,
  SupplierUpsertPayload,
} from '@/api/supplier';
import { supplierApi } from '@/api/supplier';
import SecretInput from '@/components/secret-input/index.vue';
import { PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { AdminPermissions } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { arcoTagColor } from '@/utils/arcoStatus';
import { hasAdminPermission } from '@/utils/permission';

import type { SupplierBatchProduct, SupplierBatchTreeRow } from '../composables/supplierBatchTree';
import {
  buildLocalProductTreeRows,
  buildRemoteProductTreeRows,
  buildSupplierBatchProducts,
  expandableSupplierBatchTreeKeys,
  localProductDisplayName,
  localProductSubtitle,
  visibleSupplierBatchTreeRows,
} from '../composables/supplierBatchTree';
import {
  errorMessage,
  findProductGroupByKey,
  flattenCategories,
  isSelectableProductGroup,
  mergeProviderTypeOptions,
  normalizeProviderTypeOptions,
  productGroupOptionLabel,
  productGroupPayload,
  toPlainRecord,
} from '../composables/useProductShared';

// --- State ---
const supplierLoading = ref(false);
const supplierSubmitting = ref(false);
const supplierActionLoading = ref<number | string | null>(null);
const supplierCardActionLoading = ref<string | null>(null);
let supplierLoadBatchId = 0;
/** 提供商类型与列表的请求序号，用于丢弃过期响应（docs/FRONTEND.md） */
let supplierTypeRequestVersion = 0;
let supplierListRequestVersion = 0;

const suppliers = ref<SupplierRecord[]>([]);
const supplierTotal = ref(0);
const supplierPage = ref(1);
const supplierPageSize = ref(20);
const providerTypes = ref<ProviderTypeRecord[]>([]);

const supplierColumns: TableColumnData[] = [
  { title: '提供商', dataIndex: 'name', minWidth: 200, slotName: 'name' },
  { title: '状态', dataIndex: 'status', width: 100, slotName: 'status' },
  { title: '关键信息', dataIndex: 'info', minWidth: 240, slotName: 'info' },
  { title: '操作', dataIndex: 'operation', width: 230, slotName: 'operation' },
];

const supplierFilters = reactive({
  keyword: '',
  status: '' as number | string,
});

const supplierDialogVisible = ref(false);
const editingSupplier = ref<SupplierRecord | null>(null);
const supplierFormRef = ref();
const supplierBatchDialogVisible = ref(false);
const supplierBatchLoading = ref(false);
const supplierBatchSubmitting = ref(false);
const supplierBatchSupplier = ref<SupplierRecord | null>(null);
const supplierBatchAction = ref<SupplierCardAction | null>(null);
const supplierBatchProducts = ref<SupplierBatchProduct[]>([]);
const supplierBatchLocalProducts = ref<ProductRecord[]>([]);
const supplierBatchCategories = ref<ProductCategoryRecord[]>([]);
const supplierBatchCategoryTree = ref<ProductCategoryRecord[]>([]);
const supplierBatchSelectedKeys = ref<Array<string | number>>([]);
const supplierBatchTargetGroupKey = ref('');
const supplierBatchResult = ref<Record<string, unknown> | null>(null);
const supplierBatchRemoteExpandedKeys = ref<string[]>([]);
const supplierBatchLocalExpandedKeys = ref<string[]>([]);
const supplierBatchRemoteExpansionInitialized = ref(false);
const supplierBatchLocalExpansionInitialized = ref(false);
const supplierBatchForm = reactive({
  default_status: 1,
  default_auto_setup: 1,
  sync_config_options: 1,
});
const supplierForm = reactive({
  provider_key: '',
  name: '',
  status: 1,
});
const supplierCredentialValues = reactive<Record<string, unknown>>({});
const supplierSecretEdited = reactive<Record<string, boolean>>({});
const canManageSuppliers = computed(() => hasAdminPermission(AdminPermissions.SUPPLIER_MANAGE));
const canSyncSuppliers = computed(() => hasAdminPermission(AdminPermissions.SUPPLIER_SYNC));
const canRevealSupplierSecrets = computed(() => hasAdminPermission(AdminPermissions.SUPPLIER_SECRET_REVEAL));
// 与 responsive.less 的 `max-width: 767.98px` 同源；配置类列表保留表格并横向滚动。
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const supplierRules = {
  provider_key: [{ required: true, message: '请选择插件提供商' }],
  name: [{ required: true, message: '请输入接口名称' }],
};

const fallbackSupplierCredentialFields: SupplierFormField[] = [
  {
    key: 'api_url',
    label: '接口地址',
    type: 'url',
    required: true,
    placeholder: 'https://panel.example.com',
  },
  {
    key: 'api_username',
    label: '接口账号',
    type: 'text',
    required: true,
  },
  {
    key: 'api_key',
    label: '接口密钥',
    type: 'password',
    required: true,
    secret: true,
    placeholder: '编辑时留空则保持原密钥',
  },
];

// --- Computeds ---
const providerTypeOptions = computed(() => {
  return mergeProviderTypeOptions(providerTypes.value);
});

const selectedProviderType = computed(() => {
  return providerTypeOptions.value.find((item) => item.value === supplierForm.provider_key) || null;
});

const selectedSupplierForm = computed<SupplierFormSchema>(() => {
  const schema = toPlainRecord(selectedProviderType.value?.supplier_form);
  const fields = normalizeSupplierFormFields(schema.fields);

  return {
    fields: fields.length > 0 ? fields : fallbackSupplierCredentialFields,
    help: String(schema.help || '').trim(),
  };
});

const selectedSupplierFormHelp = computed(() => selectedSupplierForm.value.help || '');

const supplierCredentialFields = computed(() => selectedSupplierForm.value.fields || []);

const supplierBatchPendingProducts = computed(() => supplierBatchProducts.value.filter((item) => !item.is_connected));
const supplierBatchSelectedKeySet = computed(() => new Set(supplierBatchSelectedKeys.value.map((id) => Number(id))));
const supplierBatchRemoteRows = computed(() => buildRemoteProductTreeRows(supplierBatchProducts.value));
const supplierBatchConnectedRows = computed(() =>
  buildLocalProductTreeRows(supplierBatchCategoryTree.value, supplierBatchLocalProducts.value),
);
const supplierBatchRemoteExpandedKeySet = computed(() => new Set(supplierBatchRemoteExpandedKeys.value));
const supplierBatchLocalExpandedKeySet = computed(() => new Set(supplierBatchLocalExpandedKeys.value));
const supplierBatchVisibleRemoteRows = computed(() =>
  visibleSupplierBatchTreeRows(supplierBatchRemoteRows.value, supplierBatchRemoteExpandedKeySet.value),
);
const supplierBatchVisibleConnectedRows = computed(() =>
  visibleSupplierBatchTreeRows(supplierBatchConnectedRows.value, supplierBatchLocalExpandedKeySet.value),
);
const supplierBatchTargetGroup = computed(() =>
  findProductGroupByKey(supplierBatchCategories.value, supplierBatchTargetGroupKey.value),
);
const supplierBatchTargetGroupLabel = computed(() => {
  return supplierBatchTargetGroup.value ? productGroupOptionLabel(supplierBatchTargetGroup.value) : '';
});
const supplierBatchSkippedSummary = computed(() => {
  const items = supplierBatchResult.value?.skipped_items;
  if (!Array.isArray(items)) return [];
  const counts = new Map<string, number>();
  for (const item of items) {
    const reason = String((item as Record<string, unknown>)?.reason || '未知原因').trim() || '未知原因';
    counts.set(reason, (counts.get(reason) || 0) + 1);
  }
  return Array.from(counts.entries()).map(([reason, count]) => ({ reason, count }));
});

// --- Methods ---
function supplierCard(row: SupplierRecord) {
  return toPlainRecord(row.card);
}

function supplierCardTitle(row: SupplierRecord) {
  return String(supplierCard(row).title || row.name || '-').trim() || '-';
}

function supplierCardSubtitle(row: SupplierRecord) {
  return String(supplierCard(row).subtitle || '').trim();
}

function supplierCardStatus(row: SupplierRecord): Required<SupplierCardStatus> {
  const status = toPlainRecord(supplierCard(row).status);
  return {
    label: String(status.label || '').trim(),
    theme: String(status.theme || 'default').trim(),
    variant: String(status.variant || 'light').trim(),
  };
}

function supplierCardFields(row: SupplierRecord): SupplierCardField[] {
  const fields = supplierCard(row).fields;
  return Array.isArray(fields)
    ? fields
        .map((field) => toPlainRecord(field) as SupplierCardField)
        .filter((field) => String(field.label || '').trim())
    : [];
}

function supplierCardActions(row: SupplierRecord): SupplierCardAction[] {
  const actions = supplierCard(row).actions;
  if (!canSyncSuppliers.value || !Array.isArray(actions)) return [];
  return actions
    .map((action) => {
      const record = toPlainRecord(action);
      return {
        key: String(record.key || '').trim(),
        label: String(record.label || '').trim(),
        action: String(record.action || '').trim(),
        request_action: String(record.request_action || '').trim(),
        theme: String(record.theme || '').trim(),
        variant: String(record.variant || '').trim(),
        disabled: Boolean(record.disabled),
        disabled_reason: String(record.disabled_reason || '').trim(),
      };
    })
    .filter(
      (action) =>
        String(action.key || '').trim() && String(action.action || '').trim() && String(action.label || '').trim(),
    );
}

function supplierCardEmptyText(row: SupplierRecord) {
  const card = supplierCard(row);
  const emptyText = String(card.empty_text || '').trim();
  return supplierCardFields(row).length === 0 && emptyText ? emptyText : '';
}

function supplierCardFieldKey(field: SupplierCardField) {
  return String(field.key || field.label || '').trim();
}

function supplierCardFieldValue(field: SupplierCardField) {
  const value = field.value;
  if (value === null || value === undefined || value === '') return '-';
  if (typeof value === 'boolean') return value ? '是' : '否';
  return String(value);
}

function supplierCardFieldClass(field: SupplierCardField) {
  const theme = String(field.theme || '').trim();
  return theme ? `supplier-info-value--${theme}` : '';
}

function supplierCardActionDisabled(action: SupplierCardAction) {
  return Boolean(action.disabled);
}

function supplierCardActionLoadingKey(row: SupplierRecord, action: SupplierCardAction) {
  return `${row.id}:${action.key}`;
}

function handleSupplierSearch() {
  supplierPage.value = 1;
  void loadSuppliers();
}

/** 重置筛选并重新拉取；提交式筛选必须成对提供「查询/重置」（docs/DESIGN.md §5.1） */
function resetSupplierFilters() {
  supplierFilters.keyword = '';
  supplierFilters.status = '';
  handleSupplierSearch();
}

function handleSupplierPageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  supplierPage.value = pageInfo.current;
  supplierPageSize.value = pageInfo.pageSize;
  void loadSuppliers();
}

async function loadProviderTypes() {
  const requestVersion = ++supplierTypeRequestVersion;
  try {
    const response = await supplierApi.providerTypes();
    if (requestVersion !== supplierTypeRequestVersion) return;
    providerTypes.value = normalizeProviderTypeOptions(response);
  } catch {
    if (requestVersion !== supplierTypeRequestVersion) return;
    providerTypes.value = [];
  }
}

async function loadSuppliers() {
  // 请求竞态防护：连续筛选/翻页时只允许最后一次请求回写结果（docs/FRONTEND.md）
  const currentSeq = ++supplierListRequestVersion;
  supplierLoadBatchId += 1;
  supplierLoading.value = true;
  try {
    const response = await supplierApi.list({
      ...supplierFilters,
      page: supplierPage.value,
      page_size: supplierPageSize.value,
    });
    if (currentSeq !== supplierListRequestVersion) return;
    suppliers.value = Array.isArray(response.list) ? response.list : [];
    supplierTotal.value = Number(response.total || 0);
    supplierPage.value = Number(response.page || supplierPage.value);
    supplierPageSize.value = Number(response.page_size || supplierPageSize.value);
  } catch (error) {
    if (currentSeq !== supplierListRequestVersion) return;
    suppliers.value = [];
    supplierTotal.value = 0;
    Message.error(errorMessage(error, '加载提供商失败'));
  } finally {
    if (currentSeq === supplierListRequestVersion) supplierLoading.value = false;
  }
}

async function executeSupplierCardAction(row: SupplierRecord, action: SupplierCardAction) {
  const requestAction = String(action.request_action || '').trim();
  if (!requestAction) {
    Message.warning('插件动作未配置执行入口');
    return;
  }

  const currentBatchId = supplierLoadBatchId;
  const loadingKey = supplierCardActionLoadingKey(row, action);
  supplierCardActionLoading.value = loadingKey;
  try {
    const response = await supplierApi.executeAction(row.id, requestAction);
    if (currentBatchId !== supplierLoadBatchId) return;
    const card = toPlainRecord(response).card;
    if (card) {
      patchSupplierCard(row.id, card);
    }
  } catch (error) {
    Message.error(errorMessage(error, '执行插件动作失败'));
  } finally {
    if (supplierCardActionLoading.value === loadingKey) {
      supplierCardActionLoading.value = null;
    }
  }
}

function patchSupplierCard(supplierId: SupplierRecord['id'], card: unknown) {
  const index = suppliers.value.findIndex((item) => String(item.id) === String(supplierId));
  if (index === -1) return;
  suppliers.value[index] = {
    ...suppliers.value[index],
    card: toPlainRecord(card),
  };
}

function handleSupplierCardAction(row: SupplierRecord, action: SupplierCardAction) {
  if (supplierCardActionDisabled(action)) {
    Message.warning(action.disabled_reason || '插件动作暂不可用');
    return;
  }

  if (action.action === 'supplier.batch_connect') {
    void openSupplierBatchDialog(row, action);
    return;
  }

  void executeSupplierCardAction(row, action);
}

function resetSupplierBatchState() {
  supplierBatchProducts.value = [];
  supplierBatchLocalProducts.value = [];
  supplierBatchCategories.value = [];
  supplierBatchCategoryTree.value = [];
  supplierBatchSelectedKeys.value = [];
  supplierBatchTargetGroupKey.value = '';
  supplierBatchResult.value = null;
  supplierBatchAction.value = null;
  supplierBatchRemoteExpandedKeys.value = [];
  supplierBatchLocalExpandedKeys.value = [];
  supplierBatchRemoteExpansionInitialized.value = false;
  supplierBatchLocalExpansionInitialized.value = false;
  Object.assign(supplierBatchForm, {
    default_status: 1,
    default_auto_setup: 1,
    sync_config_options: 1,
  });
}

async function loadSupplierBatchCategories() {
  const response = await productApi.categories();
  supplierBatchCategoryTree.value = response.tree;
  supplierBatchCategories.value = flattenCategories(response.tree).filter((item) => isSelectableProductGroup(item));
  syncSupplierBatchLocalExpandedKeys();
}

function syncSupplierBatchExpandedKeys(
  expandedKeys: { value: string[] },
  initialized: { value: boolean },
  rows: SupplierBatchTreeRow[],
) {
  const availableKeys = expandableSupplierBatchTreeKeys(rows);
  if (!initialized.value) {
    if (!availableKeys.length) return;
    expandedKeys.value = availableKeys;
    initialized.value = true;
    return;
  }

  const availableKeySet = new Set(availableKeys);
  expandedKeys.value = expandedKeys.value.filter((key) => availableKeySet.has(key));
}

function syncSupplierBatchRemoteExpandedKeys() {
  syncSupplierBatchExpandedKeys(
    supplierBatchRemoteExpandedKeys,
    supplierBatchRemoteExpansionInitialized,
    supplierBatchRemoteRows.value,
  );
}

function syncSupplierBatchLocalExpandedKeys() {
  syncSupplierBatchExpandedKeys(
    supplierBatchLocalExpandedKeys,
    supplierBatchLocalExpansionInitialized,
    supplierBatchConnectedRows.value,
  );
}

function toggleSupplierBatchExpandedKey(expandedKeys: { value: string[] }, key: string) {
  const keys = new Set(expandedKeys.value);
  if (keys.has(key)) {
    keys.delete(key);
  } else {
    keys.add(key);
  }
  expandedKeys.value = Array.from(keys);
}

function toggleSupplierBatchRemoteGroup(key: string) {
  toggleSupplierBatchExpandedKey(supplierBatchRemoteExpandedKeys, key);
}

function toggleSupplierBatchLocalGroup(key: string) {
  toggleSupplierBatchExpandedKey(supplierBatchLocalExpandedKeys, key);
}

function setAllSupplierBatchRemoteExpanded(expanded: boolean) {
  supplierBatchRemoteExpandedKeys.value = expanded
    ? expandableSupplierBatchTreeKeys(supplierBatchRemoteRows.value)
    : [];
  supplierBatchRemoteExpansionInitialized.value = true;
}

function setAllSupplierBatchLocalExpanded(expanded: boolean) {
  supplierBatchLocalExpandedKeys.value = expanded
    ? expandableSupplierBatchTreeKeys(supplierBatchConnectedRows.value)
    : [];
  supplierBatchLocalExpansionInitialized.value = true;
}

function uniqueLocalProducts(products: ProductRecord[]) {
  const result = new Map<string, ProductRecord>();
  products.forEach((product) => {
    const key = String(product.id || '').trim();
    if (key) result.set(key, product);
  });
  return Array.from(result.values());
}

async function loadSupplierBatchLocalProducts() {
  const pageSize = 100;
  const products: ProductRecord[] = [];
  let page = 1;

  try {
    while (true) {
      const response = await productApi.list({
        lifecycle_status: 'active',
        page,
        page_size: pageSize,
      });
      const list = Array.isArray(response.list) ? response.list : [];
      products.push(...list);

      const total = Number(response.total || products.length);
      if (!list.length || products.length >= total) break;
      page += 1;
    }

    supplierBatchLocalProducts.value = uniqueLocalProducts(products);
    syncSupplierBatchLocalExpandedKeys();
  } catch (error) {
    supplierBatchLocalProducts.value = [];
    Message.error(errorMessage(error, '加载系统商品失败'));
  }
}

async function loadSupplierBatchProducts() {
  if (!supplierBatchSupplier.value?.id) return;
  supplierBatchLoading.value = true;
  try {
    const response = await supplierApi.products(supplierBatchSupplier.value.id, { silent: true });
    supplierBatchProducts.value = buildSupplierBatchProducts(response);
    const selectableIds = new Set(
      supplierBatchProducts.value.filter((item) => !item.is_connected).map((item) => Number(item.id)),
    );
    supplierBatchSelectedKeys.value = supplierBatchSelectedKeys.value.filter((id) => selectableIds.has(Number(id)));
    syncSupplierBatchRemoteExpandedKeys();
    syncSupplierBatchLocalExpandedKeys();
  } catch (error) {
    supplierBatchProducts.value = [];
    Message.error(errorMessage(error, '加载上游商品失败'));
  } finally {
    supplierBatchLoading.value = false;
  }
}

async function openSupplierBatchDialog(row: SupplierRecord, action: SupplierCardAction) {
  if (!canSyncSuppliers.value) return;

  if (supplierCardActionDisabled(action)) {
    Message.warning(action.disabled_reason || '插件动作暂不可用');
    return;
  }

  resetSupplierBatchState();
  supplierBatchSupplier.value = row;
  supplierBatchAction.value = action;
  supplierBatchDialogVisible.value = true;
  try {
    await Promise.all([loadSupplierBatchCategories(), loadSupplierBatchProducts(), loadSupplierBatchLocalProducts()]);
    setAllSupplierBatchRemoteExpanded(true);
    setAllSupplierBatchLocalExpanded(true);
  } catch (error) {
    Message.error(errorMessage(error, '加载批量对接数据失败'));
  }
}

function selectPendingSupplierBatchProducts() {
  supplierBatchSelectedKeys.value = supplierBatchPendingProducts.value.map((item) => item.id);
}

function handleSupplierBatchProductCheck(productId: number, checked: boolean) {
  if (productId <= 0) return;
  if (supplierBatchProducts.value.some((item) => Number(item.id) === productId && item.is_connected)) return;
  const ids = new Set(supplierBatchSelectedKeys.value.map((id) => Number(id)));
  if (checked) {
    ids.add(productId);
  } else {
    ids.delete(productId);
  }
  supplierBatchSelectedKeys.value = Array.from(ids);
}

function selectSupplierBatchTargetGroup(groupKey: string) {
  supplierBatchTargetGroupKey.value = groupKey;
}

async function reloadSupplierBatchProducts() {
  if (!canSyncSuppliers.value) return;

  await Promise.all([loadSupplierBatchProducts(), loadSupplierBatchLocalProducts()]);
  setAllSupplierBatchRemoteExpanded(true);
  setAllSupplierBatchLocalExpanded(true);
}

function resolveSupplierBatchCategoryPayload() {
  return productGroupPayload(supplierBatchTargetGroup.value);
}

function resolveSupplierBatchTargetFirstGroupCode() {
  const group = supplierBatchTargetGroup.value;
  return String(group?.first_product_group_code || '').trim();
}

/**
 * 批量对接弹窗的「执行对接」入口：本弹窗的成功结果（新增/更新/跳过明细）渲染在弹窗内部，
 * 迁移前 TDesign 的 confirm 不会自动关窗。这里始终返回 false，让 Arco 保持弹窗打开以便查看结果；
 * 关闭仍由用户点取消/右上角完成。内嵌的「对接」按钮继续直接复用 submitSupplierBatchConnect。
 */
async function handleSupplierBatchSubmit(): Promise<boolean> {
  await submitSupplierBatchConnect();
  return false;
}

async function submitSupplierBatchConnect(): Promise<boolean> {
  if (!canSyncSuppliers.value) return false;
  if (!supplierBatchSupplier.value?.id) return false;
  const requestAction = String(supplierBatchAction.value?.request_action || '').trim();
  if (!requestAction) {
    Message.warning('插件未提供批量对接执行入口');
    return false;
  }
  const firstGroupCode = resolveSupplierBatchTargetFirstGroupCode();
  if (!supplierBatchTargetGroup.value || !firstGroupCode) {
    Message.warning('请选择右侧当前系统分类');
    return false;
  }
  if (!supplierBatchSelectedKeys.value.length) {
    Message.warning('请选择上游商品');
    return false;
  }

  supplierBatchSubmitting.value = true;
  try {
    const response = await supplierApi.executeAction(supplierBatchSupplier.value.id, requestAction, {
      first_product_group_code: firstGroupCode,
      ...resolveSupplierBatchCategoryPayload(),
      product_ids: selectedProductIdsFromKeys(supplierBatchSelectedKeys.value),
      default_status: Number(supplierBatchForm.default_status || 0),
      default_auto_setup: Number(supplierBatchForm.default_auto_setup || 0),
      sync_config_options: Number(supplierBatchForm.sync_config_options || 0),
    });
    supplierBatchResult.value = toPlainRecord(response);
    const createdCount = Number(response?.created_count || 0);
    const updatedCount = Number(response?.updated_count || 0);
    const skippedCount = Number(response?.skipped_count || 0);
    if (createdCount + updatedCount === 0 && skippedCount > 0) {
      Message.warning(`所选商品均未对接成功：跳过 ${skippedCount} 个，请查看下方跳过明细`);
    } else {
      Message.success(`批量对接完成：新增 ${createdCount}，更新 ${updatedCount}，跳过 ${skippedCount}`);
    }
    await Promise.all([loadSupplierBatchProducts(), loadSupplierBatchLocalProducts(), loadSuppliers()]);
    setAllSupplierBatchRemoteExpanded(true);
    setAllSupplierBatchLocalExpanded(true);
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '批量对接失败'));
    return false;
  } finally {
    supplierBatchSubmitting.value = false;
  }
}

function selectedProductIdsFromKeys(keys: Array<string | number>) {
  return keys.map((id) => Number(id)).filter((id) => Number.isFinite(id) && id > 0);
}

async function openSupplierDialog(row?: SupplierRecord) {
  if (!providerTypeOptions.value.length) {
    await loadProviderTypes();
  }

  const detail = row?.id ? await loadSupplierDetail(row) : null;
  const source = detail || row;
  const upstreamBinding = toPlainRecord(source?.upstream_binding);
  editingSupplier.value = source || null;
  Object.assign(supplierForm, {
    provider_key: upstreamBinding.provider_key || source?.provider_key || providerTypeOptions.value[0]?.value || '',
    name: source?.name || '',
    status: Number(source?.status ?? 1),
  });
  resetSupplierCredentialValues(source || null);
  supplierDialogVisible.value = true;
}

async function loadSupplierDetail(row: SupplierRecord) {
  try {
    return await supplierApi.detail(row.id);
  } catch {
    return row;
  }
}

async function submitSupplier(): Promise<boolean> {
  if (!canManageSuppliers.value) {
    Message.warning('当前账号无供应商管理权限');
    return false;
  }

  const validateResult = await supplierFormRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return false;
  const credentialValidationMessage = validateSupplierCredentialValues();
  if (credentialValidationMessage) {
    Message.warning(credentialValidationMessage);
    return false;
  }

  supplierSubmitting.value = true;
  try {
    const payload = buildSupplierPayload();
    if (editingSupplier.value?.id) {
      await supplierApi.update(editingSupplier.value.id, payload);
      Message.success('提供商已更新');
    } else {
      await supplierApi.create(payload);
      Message.success('提供商已创建');
    }
    await loadSuppliers();
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '保存提供商失败'));
    return false;
  } finally {
    supplierSubmitting.value = false;
  }
}

async function handleToggleSupplier(row: SupplierRecord) {
  if (!canManageSuppliers.value) return;

  supplierActionLoading.value = row.id;
  try {
    await supplierApi.toggleStatus(row.id, Number(row.status) !== 1);
    Message.success('状态已更新');
    await loadSuppliers();
  } catch (error) {
    Message.error(errorMessage(error, '更新状态失败'));
  } finally {
    supplierActionLoading.value = null;
  }
}

function handleDeleteSupplier(row: SupplierRecord) {
  if (!canManageSuppliers.value) return;

  const dialog = Modal.confirm({
    title: '删除提供商',
    content: `确认删除「${row.name || row.id}」吗？`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      supplierActionLoading.value = row.id;
      try {
        await supplierApi.delete(row.id);
        Message.success('提供商已删除');
        dialog.close();
        await loadSuppliers();
      } catch (error) {
        Message.error(errorMessage(error, '删除提供商失败'));
      } finally {
        supplierActionLoading.value = null;
      }
    },
  });
}

function handleSupplierProviderChange() {
  resetSupplierCredentialValues(editingSupplier.value);
}

function resetSupplierCredentialValues(source: SupplierRecord | null) {
  Object.keys(supplierCredentialValues).forEach((key) => {
    delete supplierCredentialValues[key];
  });
  Object.keys(supplierSecretEdited).forEach((key) => {
    delete supplierSecretEdited[key];
  });

  const providerConfig = toPlainRecord(source?.provider_config);
  const upstreamBinding = toPlainRecord(source?.upstream_binding);
  supplierCredentialFields.value.forEach((field) => {
    if (field.key === 'api_url') {
      supplierCredentialValues[field.key] = upstreamBinding.base_url || source?.api_url || field.default || '';
      return;
    }
    if (field.key === 'api_username') {
      supplierCredentialValues[field.key] = upstreamBinding.account_name || source?.api_username || field.default || '';
      return;
    }
    if (field.key === 'api_key') {
      supplierCredentialValues[field.key] = '';
      return;
    }
    supplierCredentialValues[field.key] =
      providerConfig[field.key] ?? field.default ?? defaultSupplierFieldValue(field);
  });
}

function defaultSupplierFieldValue(field: SupplierFormField) {
  if (field.type === 'switch' || field.type === 'boolean') return false;
  if (field.type === 'number') return null;
  return '';
}

function supplierFieldPlaceholder(field: SupplierFormField) {
  if (field.placeholder) return field.placeholder;
  if (field.secret && editingSupplier.value) return '留空则保持原值';
  return `请输入${field.label}`;
}

function hasExistingSupplierSecret(field: SupplierFormField) {
  if (!field.secret || !editingSupplier.value) return false;
  if (field.key === 'api_key') return Boolean(editingSupplier.value.has_api_key);
  return Boolean(editingSupplier.value.has_provider_secret_values?.[field.key]);
}

function secretSupplierFieldValue(field: SupplierFormField) {
  const value = supplierCredentialValues[field.key];
  return value === null || value === undefined ? '' : String(value);
}

function supplierSecretResetKey(field: SupplierFormField) {
  return `${editingSupplier.value?.id || 'new'}:${supplierForm.provider_key}:${field.key}`;
}

async function revealSupplierSecret(field: SupplierFormField) {
  if (!canRevealSupplierSecrets.value) return '';
  if (!editingSupplier.value?.id) return '';
  const response = await supplierApi.revealSecret(editingSupplier.value.id, field.key);
  return response.value;
}

function validateSupplierCredentialValues() {
  for (const field of supplierCredentialFields.value) {
    if (!field.required) continue;
    const value = supplierCredentialValues[field.key];
    const hasExistingSecret = hasExistingSupplierSecret(field);
    if (hasExistingSecret && String(value || '').trim() === '') continue;
    if (String(value ?? '').trim() === '') return `请填写${field.label}`;
  }
  return '';
}

function buildSupplierPayload(): SupplierUpsertPayload {
  const providerConfig: SupplierUpsertPayload['provider_config'] = {};
  const providerKey = String(supplierForm.provider_key || '').trim();
  const payload: SupplierUpsertPayload = {
    name: supplierForm.name,
    status: Number(supplierForm.status),
    api_url: '',
    api_username: '',
    api_key: '',
    provider_config: providerConfig,
    upstream_binding: {
      provider_key: providerKey,
      base_url: '',
      account_name: '',
    },
  };

  supplierCredentialFields.value.forEach((field) => {
    const value =
      field.secret && hasExistingSupplierSecret(field) && !supplierSecretEdited[field.key]
        ? ''
        : supplierCredentialValues[field.key];
    if (field.key === 'api_url') {
      payload.api_url = value;
      if (payload.upstream_binding) payload.upstream_binding.base_url = value;
      return;
    }
    if (field.key === 'api_username') {
      payload.api_username = value;
      if (payload.upstream_binding) payload.upstream_binding.account_name = value;
      return;
    }
    if (field.key === 'api_key') {
      payload.api_key = value;
      return;
    }
    providerConfig[field.key] = value;
  });

  return payload;
}

function normalizeSupplierFormFields(value: unknown): SupplierFormField[] {
  if (!Array.isArray(value)) return [];
  return value
    .map((item) => {
      const record = toPlainRecord(item);
      const key = String(record.key || '').trim();
      if (!key) return null;
      const label = String(record.label || record.title || key).trim();
      const type = normalizeSupplierFieldType(record.type);
      const options = Array.isArray(record.options)
        ? record.options.map((option) => {
            const optionRecord = toPlainRecord(option);
            return {
              label: String(optionRecord.label ?? optionRecord.name ?? optionRecord.value ?? '').trim(),
              value: (optionRecord.value ?? optionRecord.key ?? optionRecord.label ?? '') as string | number | boolean,
            };
          })
        : [];

      const field: SupplierFormField = {
        key,
        label,
        type,
        required: Boolean(record.required),
        secret: Boolean(record.secret) || type === 'password',
        placeholder: String(record.placeholder || '').trim(),
        description: String(record.description || '').trim(),
        default: record.default,
        options,
      };

      return field;
    })
    .filter((item): item is SupplierFormField => Boolean(item));
}

function normalizeSupplierFieldType(value: unknown): SupplierFormField['type'] {
  const type = String(value || 'text').trim();
  if (['text', 'url', 'password', 'select', 'switch', 'boolean', 'number', 'textarea'].includes(type)) {
    return type as SupplierFormField['type'];
  }

  return 'text';
}

// --- Init ---
function loadSupplierTab() {
  void loadSuppliers();
}

onMounted(loadSupplierTab);
</script>
