<template>
  <page-container>
    <div class="product-edit-page" :data-mobile-view="isMobile ? 'form' : undefined">
      <div class="product-edit-toolbar">
        <a-button type="text" @click="goBack">
          <template #icon><icon-left /></template>
          返回商品目录
        </a-button>
        <h2>{{ isEdit ? '编辑商品' : '新建商品' }}</h2>
      </div>

      <div class="product-edit-card">
        <div class="product-edit-layout">
          <aside class="product-edit-nav">
            <button
              v-for="(section, index) in sections"
              :key="section.key"
              type="button"
              class="product-edit-nav-item"
              :class="[{ 'is-active': activeSection === section.key }]"
              :aria-current="activeSection === section.key ? 'step' : undefined"
              @click="activeSection = section.key"
            >
              <span class="product-edit-nav-index">{{ index + 1 }}</span>
              <span class="product-edit-nav-copy">
                <strong>{{ section.label }}</strong>
                <span>{{ section.description }}</span>
              </span>
            </button>
          </aside>

          <div class="product-edit-main">
            <a-form ref="formRef" class="product-edit-form" :model="form" :rules="rules" layout="vertical">
              <!-- 详情 -->
              <section v-show="activeSection === 'basic'" class="product-edit-section">
                <h3 class="product-edit-section-title">详情</h3>
                <div class="product-edit-grid">
                  <a-form-item label="商品名称" field="display_name">
                    <a-input v-model="form.display_name" />
                  </a-form-item>
                  <a-form-item label="所属分类" field="selected_product_group_key">
                    <a-cascader
                      v-model="form.selected_product_group_key"
                      :options="categoryTree"
                      :field-names="{ value: 'id', label: 'label', children: 'children' }"
                      allow-search
                      allow-clear
                      placeholder="请选择所属分类"
                    />
                  </a-form-item>
                  <a-form-item label="上架状态" field="status">
                    <div class="product-edit-switch-line">
                      <span>下架</span>
                      <a-switch v-model="form.status" :checked-value="1" :unchecked-value="0" />
                      <span>上架</span>
                    </div>
                  </a-form-item>
                  <a-form-item label="控制台面板" field="console_template">
                    <div class="product-edit-console-template-field">
                      <a-select v-model="form.console_template">
                        <a-option
                          v-for="option in consoleTemplateOptions"
                          :key="option.key"
                          :label="option.name"
                          :value="option.key"
                        />
                      </a-select>
                      <span>选项来自后端模板注册表；未注册模板不会出现在这里，也不会被保存。</span>
                    </div>
                  </a-form-item>
                </div>
              </section>

              <!-- 定价 -->
              <section v-show="activeSection === 'pricing'" class="product-edit-section">
                <div class="product-edit-section-head">
                  <h3 class="product-edit-section-title">定价</h3>
                  <div class="product-edit-section-actions">
                    <a-select v-model="pricingPlan" size="small" style="width: 150px" @change="syncPricingCycles">
                      <a-option
                        v-for="item in pricingPlanOptions"
                        :key="item.value"
                        :label="item.label"
                        :value="item.value"
                      />
                    </a-select>
                  </div>
                </div>
                <div class="product-edit-grid">
                  <a-form-item label="月付价格" field="monthly_price">
                    <a-input-number v-model="form.monthly_price" :min="0" :precision="2" style="width: 100%" />
                  </a-form-item>
                  <a-form-item label="季付价格" field="quarterly_price">
                    <a-input-number v-model="form.quarterly_price" :min="0" :precision="2" style="width: 100%" />
                  </a-form-item>
                  <a-form-item label="半年付价格" field="semiannually_price">
                    <a-input-number v-model="form.semiannually_price" :min="0" :precision="2" style="width: 100%" />
                  </a-form-item>
                  <a-form-item label="年付价格" field="annually_price">
                    <a-input-number v-model="form.annually_price" :min="0" :precision="2" style="width: 100%" />
                  </a-form-item>
                </div>
              </section>

              <!-- 接口设置 -->
              <section v-show="activeSection === 'interface'" class="product-edit-section">
                <h3 class="product-edit-section-title">自动开通</h3>
                <div class="product-edit-tip">配置开通模块、支付方式和上架状态。</div>
                <div class="product-edit-interface-panel">
                  <a-form-item label="提供商" field="supplier_id">
                    <a-select
                      v-model="form.supplier_id"
                      allow-search
                      allow-clear
                      placeholder="请选择提供商接口"
                      :loading="supplierLoading"
                      @change="(value: unknown) => handleSupplierChange(value as string | number)"
                    >
                      <a-option
                        v-for="item in supplierOptions"
                        :key="item.id"
                        :label="supplierOptionLabel(item)"
                        :value="item.id"
                      >
                        <div class="product-edit-supplier-option">
                          <span>{{ item.name || item.id }}</span>
                          <span>{{ supplierInterfaceTypeLabel(item) }}</span>
                        </div>
                      </a-option>
                    </a-select>
                  </a-form-item>
                  <a-form-item label="提供商商品" field="upstream_product_id">
                    <div class="product-edit-supplier-product-row">
                      <a-cascader
                        v-model="form.upstream_product_id"
                        :options="supplierProductCascaderOptions"
                        allow-search
                        allow-clear
                        placeholder="请选择提供商商品"
                        :loading="supplierProductLoading"
                        :disabled="!form.supplier_id"
                        :show-all-levels="false"
                        :popup-props="{ overlayClassName: 'product-edit-supplier-product-popup' }"
                      />
                      <a-button
                        :loading="supplierProductLoading"
                        :disabled="!form.supplier_id"
                        type="primary"
                        @click="loadSupplierProducts(form.supplier_id, true)"
                      >
                        同步数据
                      </a-button>
                    </div>
                  </a-form-item>
                  <div class="product-edit-interface-grid">
                    <a-form-item label="自动开通" field="auto_setup">
                      <div class="product-edit-switch-line">
                        <span>手动</span>
                        <a-switch v-model="form.auto_setup" :checked-value="1" :unchecked-value="0" />
                        <span>自动</span>
                      </div>
                    </a-form-item>
                  </div>
                </div>
              </section>

              <!-- 产品配置 -->
              <section v-show="activeSection === 'config'" class="product-edit-section">
                <div class="product-edit-section-head">
                  <h3 class="product-edit-section-title">产品配置</h3>
                  <div v-if="canManage" class="product-edit-section-actions">
                    <a-button size="small" :loading="configTemplateLoading" type="outline" @click="pullConfigTemplate">
                      拉取模板
                    </a-button>
                    <a-button size="small" type="primary" @click="openConfigOptionDialog()">新增配置</a-button>
                  </div>
                </div>
                <div class="product-edit-config-panel">
                  <div class="product-edit-config-count">{{ form.config_options.length }} 项配置，保存商品后生效。</div>
                  <div v-if="form.config_options.length" class="product-edit-config-list">
                    <article v-for="(item, index) in form.config_options" :key="item.uid || item.field || index">
                      <div>
                        <strong>{{ item.name || item.option_name || item.field }}</strong>
                        <span>{{ item.field || '-' }} · {{ item.option_mode || 'select' }}</span>
                      </div>
                      <a-space v-if="canManage" size="small">
                        <a-button size="small" type="primary" @click="openConfigOptionDialog(item, index)"
                          >编辑</a-button
                        >
                        <a-button size="small" status="danger" type="text" @click="removeConfigOption(index)"
                          >删除</a-button
                        >
                      </a-space>
                    </article>
                  </div>
                  <a-empty v-else description="暂无配置项" />
                </div>
              </section>
            </a-form>
          </div>
        </div>

        <a-alert
          v-if="loadFailed"
          class="product-edit-load-error"
          type="error"
          title="商品详情加载失败，为避免覆盖线上数据已禁用保存。请返回列表重试。"
        />
        <div class="product-edit-footer">
          <a-button type="outline" @click="goBack">取消</a-button>
          <a-button :loading="submitting" :disabled="loadFailed || !canManage" type="primary" @click="submit">
            保存更改
          </a-button>
          <span v-if="!canManage" class="product-edit-readonly-hint">当前账号为只读权限，无法保存修改</span>
        </div>
      </div>

      <!-- 配置项编辑弹窗 -->
      <a-modal
        v-model:visible="configOptionDialogVisible"
        class="config-option-edit-dialog"
        :title="configOptionEditingIndex >= 0 ? '编辑配置项' : '新增配置项'"
        width="min(760px, calc(100vw - 32px))"
        ok-text="确定"
        :ok-loading="configOptionSubmitting"
        @ok="submitConfigOption"
      >
        <a-form
          ref="configOptionFormRef"
          class="config-option-edit-form"
          :model="configOptionForm"
          :rules="configOptionRules"
          label-align="right"
        >
          <div class="config-option-basic-grid">
            <a-form-item label="配置项名称" field="name" required>
              <a-input v-model="configOptionForm.name" placeholder="例如 CPU、内存" />
            </a-form-item>
            <a-form-item label="配置项类型" field="option_mode" required>
              <a-select
                v-model="configOptionForm.option_mode"
                @change="(value: unknown) => handleConfigOptionModeChange(value as string | number)"
              >
                <a-option label="单选（固定选项）" value="select" />
                <a-option label="数量范围" value="range" />
              </a-select>
            </a-form-item>
            <a-form-item label="高级设置">
              <a-checkbox v-model="configOptionForm.advanced" />
            </a-form-item>
            <a-form-item label="配置标识" field="field" required>
              <a-input v-model="configOptionForm.field" placeholder="例如 cpu、memory、os" />
            </a-form-item>
            <a-form-item label="选项说明">
              <a-input v-model="configOptionForm.description" placeholder="例如 镜像管理中的操作系统 ID。" />
            </a-form-item>
            <a-form-item label="选项尾部文字">
              <a-input v-model="configOptionForm.suffix_text" placeholder="请输入选项尾部文字" />
            </a-form-item>
          </div>
          <a-form-item v-if="configOptionForm.option_mode !== 'select'" label="参数值" field="parameter">
            <a-input v-model="configOptionForm.parameter" placeholder="例如 1-16 / 1|1核,2|2核" />
          </a-form-item>
          <div v-else class="config-subitem-table">
            <div class="config-subitem-head">
              <strong>子项列表</strong>
              <a-button size="small" type="outline" @click="addConfigSubItemRow">新增子项</a-button>
            </div>
            <div class="config-subitem-grid config-subitem-grid--header">
              <span>子项名称</span>
              <span>传参值</span>
              <span>月付价格</span>
              <span>排序</span>
              <span>操作</span>
            </div>
            <div v-for="(row, index) in configOptionSubItemRows" :key="row.uid" class="config-subitem-grid">
              <a-input v-model="row.name" placeholder="例如 CentOS^CentOS-7.6" />
              <a-input v-model="row.value" placeholder="例如 27" />
              <a-input v-model="row.monthly_price" placeholder="0.00" />
              <a-input-number v-model="row.sort_order" :min="0" theme="column" />
              <a-button
                shape="square"
                :aria-label="`删除第 ${index + 1} 行配置值`"
                :disabled="configOptionSubItemRows.length <= 1"
                type="outline"
                @click="removeConfigSubItemRow(index)"
              >
                <icon-delete />
              </a-button>
            </div>
          </div>
          <div class="config-option-footer-row">
            <a-form-item label="排序" field="sort_order">
              <a-input-number v-model="configOptionForm.sort_order" :min="0" />
            </a-form-item>
            <a-form-item label="开关">
              <a-space>
                <a-checkbox v-model="configOptionForm.required">必选</a-checkbox>
                <a-checkbox v-model="configOptionForm.hidden">隐藏</a-checkbox>
              </a-space>
            </a-form-item>
          </div>
        </a-form>
      </a-modal>
    </div>
  </page-container>
</template>
<script setup lang="ts">
import { Message } from '@arco-design/web-vue';
import { IconDelete, IconLeft } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import type { ProductCategoryRecord } from '@/api/product';
import { productApi } from '@/api/product';
import type { SupplierRecord } from '@/api/supplier';
import { supplierApi } from '@/api/supplier';
import PageContainer from '@/components/layout/PageContainer.vue';
import { AdminPermissions } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { useUnsavedGuard } from '@/hooks/useUnsavedGuard';
import { hasAdminPermission } from '@/utils/permission';

import {
  errorMessage,
  flattenCategories,
  productGroupPayload,
  providerTypeFallbackLabels,
  toPlainRecord,
} from './composables/useProductShared';

defineOptions({ name: 'AdminProductForm' });

// 与 edit.less 的 `max-width: 767.98px` 同源，用于手机端形态标记。
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

// --- Router ---
const route = useRoute();
const router = useRouter();

const productId = computed(() => {
  const id = route.params.id;
  return id ? Number(id) : 0;
});
const isEdit = computed(() => productId.value > 0);

// --- Section nav ---
const activeSection = ref('basic');
const sections = [
  { key: 'basic', label: '详情', description: '名称、分类、状态' },
  { key: 'pricing', label: '定价', description: '多周期价格' },
  { key: 'interface', label: '接口设置', description: '上游商品绑定' },
  { key: 'config', label: '产品配置', description: '规格与可选项' },
];

// 路由只要求 PRODUCT_LIST，写操作必须另判 PRODUCT_MANAGE，否则只读岗能提交覆盖商品
const canManage = computed(() => hasAdminPermission(AdminPermissions.PRODUCT_MANAGE));

// --- Form ---
const formRef = ref();
const submitting = ref(false);
// 详情拉取失败时禁止保存，避免空表单把线上商品配置整体覆盖（docs/DESIGN.md §4.4）
const loadFailed = ref(false);
const form = reactive({
  display_name: '',
  product_spec_display: '',
  selected_product_group_key: null as string | number | null,
  monthly_price: 0,
  quarterly_price: 0,
  semiannually_price: 0,
  annually_price: 0,
  auto_setup: 1,
  status: 1,
  supplier_id: '' as number | string,
  upstream_product_id: '' as number | string,
  console_template: 'compute' as ConsoleTemplate,
  config_options: [] as ConfigOptionRecord[],
});

const rules = {
  display_name: [{ required: true, message: '请输入商品名称' }],
  selected_product_group_key: [{ required: true, message: '请选择所属分类' }],
};

// 配置项弹窗必填由校验规则驱动（docs/DESIGN.md §4.4），取代只靠 required-mark 的视觉必填
const configOptionFormRef = ref();
const configOptionRules = {
  name: [{ required: true, message: '请输入配置项名称' }],
  field: [{ required: true, message: '请输入配置标识' }],
  option_mode: [{ required: true, message: '请选择配置项类型' }],
};

// 未保存离开保护：以表单快照判定脏状态，保存成功或详情回填后重新取快照
const formSnapshot = ref(JSON.stringify(form));
const formDirty = computed(() => JSON.stringify(form) !== formSnapshot.value);
useUnsavedGuard(() => formDirty.value, {
  message: '商品编辑页存在未保存的修改，离开后这些修改会丢失。',
});

// --- Categories ---
const categoryTree = ref<ProductCategoryRecord[]>([]);
const categoryOptions = ref<ProductCategoryRecord[]>([]);

// --- Pricing ---
const pricingPlan = ref('standard');
const pricingPlanOptions = [
  { value: 'standard', label: '无优惠', ratios: { quarterly: 3, semiannually: 6, annually: 12 } },
  { value: 'annual', label: '年付优惠', ratios: { quarterly: 3, semiannually: 6, annually: 10 } },
  { value: 'bulk', label: '大额优惠', ratios: { quarterly: 2.7, semiannually: 5.1, annually: 8.4 } },
  { value: 'rule1', label: '规则一', ratios: { quarterly: 3, semiannually: 4.8, annually: 9 } },
  { value: 'rule2', label: '规则二', ratios: { quarterly: 2.7, semiannually: 5.1, annually: 9.6 } },
];

// --- Suppliers ---
const supplierOptions = ref<SupplierRecord[]>([]);
const supplierLoading = ref(false);
const supplierProductOptions = ref<SupplierBatchProduct[]>([]);
const supplierProductLoading = ref(false);

interface SupplierBatchProduct {
  id: number;
  name: string;
  type_label: string;
  remote_group_name: string;
  [key: string]: unknown;
}

const supplierProductCascaderOptions = computed(() => {
  const groups = new Map<string, SupplierBatchProduct[]>();
  supplierProductOptions.value.forEach((item) => {
    const groupName = String(item.remote_group_name || item.type_label || '默认分组');
    const list = groups.get(groupName) || [];
    list.push(item);
    groups.set(groupName, list);
  });
  return Array.from(groups.entries()).map(([groupName, items], index) => ({
    label: groupName,
    value: `supplier-product-group-${index}`,
    children: items.map((item) => ({
      label: supplierProductOptionLabel(item),
      value: item.id,
    })),
  }));
});

// --- Config options ---
interface ConfigOptionRecord {
  uid?: string;
  field: string;
  name: string;
  option_name?: string;
  option_mode: string;
  parameter?: string;
  sub?: Array<Record<string, unknown>>;
  sub_items?: Array<Record<string, unknown>>;
  required?: boolean;
  hidden?: boolean;
  sort_order?: number;
  [key: string]: unknown;
}

type ConsoleTemplate = string;

// 控制台模板选项：来自后端注册表，不在前端写死 compute/port_mapping
interface ConsoleTemplateOption {
  key: string;
  name: string;
}

const consoleTemplateOptions = ref<ConsoleTemplateOption[]>([]);

interface ConfigOptionSubItemFormRow {
  uid: string;
  name: string;
  value: string;
  monthly_price: string;
  sort_order: number;
}

const configOptionDialogVisible = ref(false);
const configOptionSubmitting = ref(false);
const configOptionEditingIndex = ref(-1);
const configTemplateLoading = ref(false);
const configOptionForm = reactive({
  name: '',
  field: '',
  option_mode: 'select',
  parameter: '',
  sub_items_text: '',
  description: '',
  suffix_text: '',
  advanced: true,
  required: true,
  hidden: false,
  sort_order: 0,
});
const configOptionSubItemRows = ref<ConfigOptionSubItemFormRow[]>([]);

// --- Lifecycle ---
onMounted(async () => {
  await Promise.all([loadCategories(), loadSuppliers(), loadConsoleTemplates()]);
  if (isEdit.value) {
    await loadProductDetail();
  }
});

// --- Data loading ---
async function loadCategories() {
  try {
    const response = await productApi.categories();
    const tree = response.tree;
    categoryTree.value = tree;
    categoryOptions.value = flattenCategories(tree);
  } catch (error) {
    categoryTree.value = [];
    categoryOptions.value = [];
    Message.error(errorMessage(error, '加载商品分类失败，无法选择分类'));
  }
}

async function loadSuppliers() {
  supplierLoading.value = true;
  try {
    const response = await supplierApi.list({ status: 1, page: 1, page_size: 100 });
    supplierOptions.value = Array.isArray(response.list) ? response.list : [];
  } catch (error) {
    supplierOptions.value = [];
    Message.error(errorMessage(error, '加载供应商列表失败，无法绑定上游'));
  } finally {
    supplierLoading.value = false;
  }
}

// 竞态防护：并发或重入时只认最后一次请求的结果（docs/FRONTEND.md:27）
let detailRequestSeq = 0;

async function loadProductDetail() {
  const currentSeq = ++detailRequestSeq;
  try {
    const detail = await productApi.detail(productId.value);
    if (currentSeq !== detailRequestSeq) return;
    const upstreamBinding = toPlainRecord(detail.upstream_binding);
    Object.assign(form, {
      display_name: resolveDisplayName(detail),
      product_spec_display: detail.product_spec_display || detail.cpu_memory_display || '',
      selected_product_group_key: (detail.effective_product_group_id ||
        detail.third_product_group_id ||
        detail.second_product_group_id ||
        null) as string | number | null,
      monthly_price: pricingValue(detail, 'monthly', detail.monthly_price),
      quarterly_price: pricingValue(detail, 'quarterly'),
      semiannually_price: pricingValue(detail, 'semiannually'),
      annually_price: pricingValue(detail, 'annually'),
      auto_setup: Number(detail.auto_setup ?? 1),
      status: Number(detail.status ?? 1),
      supplier_id: upstreamBinding.supplier_id || '',
      upstream_product_id: Number(upstreamBinding.upstream_product_id) || upstreamBinding.upstream_product_id || '',
      console_template: normalizeConsoleTemplate(detail.console_template),
      config_options: normalizeConfigOptions(detail.config_options),
    });
    formSnapshot.value = JSON.stringify(form);
    if (form.supplier_id) {
      loadSupplierProducts(form.supplier_id);
    }
  } catch (error) {
    if (currentSeq !== detailRequestSeq) return;
    loadFailed.value = true;
    Message.error(errorMessage(error, '加载商品详情失败，暂不可保存'));
  }
}

// --- Supplier helpers ---
function supplierOptionLabel(row: SupplierRecord) {
  const typeLabel = supplierInterfaceTypeLabel(row);
  return typeLabel ? `${row.name || row.id} / ${typeLabel}` : String(row.name || row.id || '-');
}

function supplierInterfaceTypeLabel(row: SupplierRecord) {
  const upstreamBinding = toPlainRecord(row.upstream_binding);
  const rawType = String(upstreamBinding.provider_key || row.provider_key || '').trim();
  if (rawType && providerTypeFallbackLabels[rawType]) return providerTypeFallbackLabels[rawType];
  return row.provider_label || '';
}

function supplierProductOptionLabel(row: SupplierBatchProduct) {
  const typeLabel = row.type_label || row.remote_group_name || '';
  const productLabel = `#${row.id} · ${row.name || '-'}`;
  return typeLabel ? `${productLabel} · ${typeLabel}` : productLabel;
}

function handleSupplierChange(value: string | number) {
  form.supplier_id = value || '';
  form.upstream_product_id = '';
  supplierProductOptions.value = [];
  if (value) {
    loadSupplierProducts(value, true);
  }
}

// 竞态防护：快速切换供应商时只保留最后一次同步的结果（docs/FRONTEND.md:27）
let supplierProductRequestSeq = 0;

async function loadSupplierProducts(supplierId: string | number, notify = false) {
  if (!supplierId) return;
  const currentSeq = ++supplierProductRequestSeq;
  supplierProductLoading.value = true;
  try {
    const response = await supplierApi.products(supplierId, { silent: true });
    if (currentSeq !== supplierProductRequestSeq) return;
    supplierProductOptions.value = buildSupplierBatchProducts(response);
    // 如果已绑定的上游商品不在同步列表中，补一个占位条目确保 cascader 能展示
    if (form.upstream_product_id) {
      const hasCurrent = supplierProductOptions.value.some(
        (item) => String(item.id) === String(form.upstream_product_id),
      );
      if (!hasCurrent) {
        supplierProductOptions.value.unshift({
          id: Number(form.upstream_product_id),
          name: `已绑定商品 #${form.upstream_product_id}`,
          type_label: '当前绑定',
          remote_group_name: '',
        });
      }
    }
  } catch (error) {
    if (currentSeq !== supplierProductRequestSeq) return;
    if (notify) Message.error(errorMessage(error, '同步上游商品失败'));
  } finally {
    if (currentSeq === supplierProductRequestSeq) supplierProductLoading.value = false;
  }
}

function buildSupplierBatchProducts(response: unknown): SupplierBatchProduct[] {
  const raw = toPlainRecord(response);
  const list = Array.isArray(raw.products)
    ? raw.products
    : Array.isArray(raw.list)
      ? raw.list
      : Array.isArray(response)
        ? response
        : [];
  return list
    .map((item: Record<string, unknown>) => ({
      id: Number(item.id || item.product_id || 0),
      name: String(item.name || item.product_name || item.display_name || '-'),
      type_label: String(item.type_label || item.type_name || item.type || item.billingcycle || ''),
      remote_group_name: String(item.remote_group_name || item.group_name || item.second_group_name || ''),
    }))
    .filter((item) => item.id > 0);
}

// --- Pricing helpers ---
function pricingValue(source: Record<string, unknown> | null, cycle: string, fallback?: unknown) {
  if (!source) return fallback ?? 0;
  const pricing = toPlainRecord(source.pricing);
  const value = pricing[cycle] ?? fallback;
  if (value === null || value === undefined || value === '') return 0;
  return Number(value) || 0;
}

function syncPricingCycles() {
  const plan = pricingPlanOptions.find((item) => item.value === pricingPlan.value) || pricingPlanOptions[0];
  const monthly = Number(form.monthly_price || 0);
  if (monthly <= 0) {
    Message.warning('请先填写月付价格');
    return;
  }
  form.quarterly_price = roundPrice(monthly * plan.ratios.quarterly);
  form.semiannually_price = roundPrice(monthly * plan.ratios.semiannually);
  form.annually_price = roundPrice(monthly * plan.ratios.annually);
  Message.success('已同步其他计费周期价格');
}

function roundPrice(value: number) {
  return Number(value.toFixed(2));
}

function hasPositivePrice() {
  return [form.monthly_price, form.quarterly_price, form.semiannually_price, form.annually_price].some(
    (value) => Number(value || 0) > 0,
  );
}

// --- Config option helpers ---
// 破坏性重构：不再把未知模板归一为 compute。注册表白名单由后端兜底，
// 前端只保留原值；空值由后端按产品类型默认模板补齐。
function normalizeConsoleTemplate(value: unknown): ConsoleTemplate {
  return String(value || '').trim();
}

async function loadConsoleTemplates() {
  try {
    const res = await productApi.registryTemplates('console');
    const list = Array.isArray(res?.list) ? res.list : [];
    consoleTemplateOptions.value = list
      .map((item) => ({
        key: String((item as Record<string, unknown>).key || '').trim(),
        name: String((item as Record<string, unknown>).name || '').trim(),
      }))
      .filter((item) => item.key !== '');
  } catch {
    // 拉取失败时保留空列表：保存会被后端拒绝，而不是静默写成一个前端猜的值
    consoleTemplateOptions.value = [];
  }
}

function normalizeConfigOptions(value: unknown): ConfigOptionRecord[] {
  const items = Array.isArray(value) ? value : [];
  return items.map((itemValue, index) => {
    const item = toPlainRecord(itemValue);
    const field = String(item.field || item.spec_key || `option_${index + 1}`).trim();
    const name = String(item.name || item.option_name || field).trim();
    return {
      ...item,
      uid: String(item.uid || `${field}-${index}`),
      field,
      name,
      option_name: name,
      option_mode: String(item.option_mode || (item.option_type === 'quantity' ? 'range' : 'select')),
      parameter: String(item.parameter || ''),
      sub: Array.isArray(item.sub) ? (item.sub as Array<Record<string, unknown>>) : [],
      sub_items: Array.isArray(item.sub_items)
        ? (item.sub_items as Array<Record<string, unknown>>)
        : Array.isArray(item.sub)
          ? (item.sub as Array<Record<string, unknown>>)
          : [],
      required: Boolean(item.required ?? true),
      hidden: Boolean(item.hidden ?? false),
      sort_order: Number(item.sort_order || index + 1),
    };
  });
}

function serializeConfigOptions(options: ConfigOptionRecord[]) {
  return options.map((item, index) => ({
    ...item,
    name: String(item.name || item.option_name || item.field || '').trim(),
    option_name: String(item.option_name || item.name || item.field || '').trim(),
    field: String(item.field || '').trim(),
    option_mode: String(item.option_mode || 'select'),
    parameter: String(item.parameter || '').trim(),
    required: Boolean(item.required),
    hidden: Boolean(item.hidden),
    sort_order: Number(item.sort_order || index + 1),
  }));
}

function resetConfigOptionForm() {
  Object.assign(configOptionForm, {
    name: '',
    field: '',
    option_mode: 'select',
    parameter: '',
    sub_items_text: '',
    description: '',
    suffix_text: '',
    advanced: true,
    required: true,
    hidden: false,
    sort_order: form.config_options.length + 1,
  });
  configOptionSubItemRows.value = [createConfigSubItemRow({}, 0)];
}

function createConfigSubItemRow(item: Record<string, unknown> = {}, index = 0): ConfigOptionSubItemFormRow {
  const pricing = toPlainRecord(item.pricing);
  const monthlyPrice = item.monthly_price ?? item.monthly ?? pricing.monthly ?? pricing.month ?? '';
  return {
    uid: String(item.uid || `config-subitem-${Date.now()}-${index}-${Math.random().toString(36).slice(2)}`),
    name: String(item.label || item.option_name || item.name || '').trim(),
    value: String(item.value || item.option_name_first || '').trim(),
    monthly_price:
      monthlyPrice === '' || monthlyPrice === undefined || monthlyPrice === null ? '0.00' : String(monthlyPrice),
    sort_order: Number(item.sort_order || index + 1),
  };
}

function addConfigSubItemRow() {
  configOptionSubItemRows.value.push(createConfigSubItemRow({}, configOptionSubItemRows.value.length));
}

function removeConfigSubItemRow(index: number) {
  if (configOptionSubItemRows.value.length <= 1) return;
  configOptionSubItemRows.value.splice(index, 1);
}

function handleConfigOptionModeChange(value: string | number) {
  configOptionForm.option_mode = String(value || 'select');
  if (configOptionForm.option_mode === 'select' && configOptionSubItemRows.value.length === 0) {
    configOptionSubItemRows.value = [createConfigSubItemRow({}, 0)];
  }
}

function openConfigOptionDialog(row?: ConfigOptionRecord, index = -1) {
  configOptionEditingIndex.value = index;
  if (row) {
    Object.assign(configOptionForm, {
      name: row.name || row.option_name || '',
      field: row.field || '',
      option_mode: row.option_mode || 'select',
      parameter: row.parameter || '',
      sub_items_text: '',
      description: String(row.description || '').trim(),
      suffix_text: String(row.suffix_text || '').trim(),
      advanced: Boolean(row.advanced ?? true),
      required: Boolean(row.required ?? true),
      hidden: Boolean(row.hidden ?? false),
      sort_order: Number(row.sort_order || index + 1),
    });
    const sourceSubItems =
      Array.isArray(row.sub_items) && row.sub_items.length ? row.sub_items : Array.isArray(row.sub) ? row.sub : [];
    const rowSubItems = sourceSubItems.length
      ? sourceSubItems.map((item) => toPlainRecord(item))
      : parseConfigSubItems(String(row.parameter || ''));
    configOptionSubItemRows.value = rowSubItems.length
      ? rowSubItems.map((item, itemIndex) => createConfigSubItemRow(item, itemIndex))
      : [createConfigSubItemRow({}, 0)];
  } else {
    resetConfigOptionForm();
  }
  configOptionDialogVisible.value = true;
}

function parseConfigSubItems(rawValue: string) {
  return rawValue
    .split(',')
    .map((item) => item.trim())
    .filter(Boolean)
    .map((item, index) => {
      const idx = item.indexOf('|');
      const value = idx >= 0 ? item.slice(0, idx).trim() : item.trim();
      const label = idx >= 0 ? item.slice(idx + 1).trim() : '';
      return { value: value || label, label: label || value, sort_order: index + 1 };
    });
}

function buildConfigSubItemsFromRows() {
  const rows = configOptionSubItemRows.value
    .map((row, index) => ({
      ...row,
      name: row.name.trim(),
      value: row.value.trim(),
      sort_order: Number(row.sort_order || index + 1),
      monthly_price: String(row.monthly_price ?? '').trim(),
    }))
    .filter((row) => row.name || row.value);

  const invalidRow = rows.find((row) => !row.name || !row.value);
  if (invalidRow) {
    throw new Error('请完整填写子项名称和传参值');
  }

  return rows.map((row, index) => {
    const monthlyAmount = Number(row.monthly_price || 0);
    return {
      id: row.value || index,
      value: row.value,
      label: row.name,
      option_name: row.name,
      option_name_first: row.value,
      monthly: Number.isFinite(monthlyAmount) ? monthlyAmount.toFixed(2) : '0.00',
      monthly_price: Number.isFinite(monthlyAmount) ? monthlyAmount.toFixed(2) : '0.00',
      pricing: { monthly: Number.isFinite(monthlyAmount) ? monthlyAmount.toFixed(2) : '0.00' },
      sort_order: row.sort_order || index + 1,
      hidden: 0,
    };
  });
}

async function submitConfigOption() {
  const validateResult = await configOptionFormRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return;
  const name = configOptionForm.name.trim();
  const field = configOptionForm.field.trim();
  if (!name || !field) {
    Message.warning('请填写配置名称和字段名');
    return;
  }
  let subItems: ReturnType<typeof buildConfigSubItemsFromRows> = [];
  try {
    subItems = configOptionForm.option_mode === 'select' ? buildConfigSubItemsFromRows() : [];
  } catch (error) {
    Message.warning(errorMessage(error, '请检查子项配置'));
    return;
  }
  const parameter = subItems.length
    ? subItems.map((item) => `${item.value}|${item.label}`).join(',')
    : configOptionForm.parameter.trim();
  if (configOptionForm.option_mode === 'select' && !parameter) {
    Message.warning('请填写参数值或子项');
    return;
  }

  configOptionSubmitting.value = true;
  const payload: ConfigOptionRecord = {
    uid: `${field}-${Date.now()}`,
    source: 'manual',
    field,
    name,
    option_name: name,
    option_mode: configOptionForm.option_mode,
    option_type: configOptionForm.option_mode === 'range' ? 'quantity' : 'select',
    parameter,
    sub: subItems,
    sub_items: subItems,
    range_pricing: [],
    description: configOptionForm.description.trim(),
    suffix_text: configOptionForm.suffix_text.trim(),
    advanced: Boolean(configOptionForm.advanced),
    required: Boolean(configOptionForm.required),
    hidden: Boolean(configOptionForm.hidden),
    sort_order: Number(configOptionForm.sort_order || form.config_options.length + 1),
  };
  if (configOptionEditingIndex.value >= 0) {
    form.config_options.splice(configOptionEditingIndex.value, 1, payload);
  } else {
    form.config_options.push(payload);
  }
  configOptionDialogVisible.value = false;
  configOptionSubmitting.value = false;
}

function removeConfigOption(index: number) {
  form.config_options.splice(index, 1);
}

async function pullConfigTemplate() {
  const supplierId = form.supplier_id;
  const upstreamProductId = form.upstream_product_id;
  if (!supplierId || !upstreamProductId) {
    Message.warning('请先绑定提供商和提供商商品 ID');
    return;
  }
  configTemplateLoading.value = true;
  try {
    const response = await supplierApi.productConfigTemplate(supplierId, upstreamProductId);
    const options = Array.isArray(response.config_options) ? response.config_options : [];
    form.config_options = normalizeConfigOptions(options);
    Message.success('配置项模板已拉取');
  } catch (error) {
    Message.error(errorMessage(error, '拉取配置项模板失败'));
  } finally {
    configTemplateLoading.value = false;
  }
}

// --- Submit ---
async function submit() {
  if (!canManage.value) {
    Message.warning('当前账号没有商品管理权限，无法保存修改');
    return;
  }
  if (loadFailed.value) {
    Message.warning('商品详情加载失败，请返回列表重新进入后再保存');
    return;
  }
  const validateResult = await formRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return;
  if (!hasPositivePrice()) {
    activeSection.value = 'pricing';
    Message.warning('请至少填写一个大于 0 的计费周期价格');
    return;
  }
  submitting.value = true;
  try {
    const group = findProductGroupByCascaderValue(categoryOptions.value, form.selected_product_group_key);
    const payload = {
      custom_display_name: resolveCustomDisplayNamePayload(),
      ...productGroupPayload(group),
      pricing: {
        monthly: form.monthly_price,
        quarterly: form.quarterly_price,
        semiannually: form.semiannually_price,
        annually: form.annually_price,
      },
      auto_setup: form.auto_setup,
      status: form.status,
      console_template: form.console_template,
      upstream_binding: {
        supplier_id: form.supplier_id || undefined,
        upstream_product_id: form.upstream_product_id || undefined,
      },
      config_options: serializeConfigOptions(form.config_options),
    };
    if (isEdit.value) {
      await productApi.update(productId.value, payload);
      Message.success('商品已更新');
    } else {
      await productApi.create(payload);
      Message.success('商品已创建');
    }
    formSnapshot.value = JSON.stringify(form);
    goBack();
  } catch (error) {
    Message.error(errorMessage(error, '保存商品失败'));
  } finally {
    submitting.value = false;
  }
}

function resolveDisplayName(source?: Record<string, unknown> | null) {
  return String(
    source?.product_display_name ||
      source?.custom_display_name ||
      source?.product_spec_display ||
      source?.cpu_memory_display ||
      source?.display_name ||
      source?.name ||
      '',
  ).trim();
}

function resolveCustomDisplayNamePayload() {
  const value = String(form.display_name || '').trim();
  if (!value) return null;
  const defaultDisplayName = String(form.product_spec_display || '').trim();
  return defaultDisplayName && value === defaultDisplayName ? null : value;
}

function findProductGroupByCascaderValue(
  options: ProductCategoryRecord[],
  value: string | number | null,
): ProductCategoryRecord | null {
  if (value === null || value === '' || value === undefined) return null;
  const numValue = Number(value);
  if (!Number.isFinite(numValue) || numValue <= 0) return null;
  return (
    options.find((item) => {
      const effectiveId = Number(item.effective_product_group_id || item.id || 0);
      return effectiveId === numValue;
    }) || null
  );
}

function goBack() {
  router.push({ name: 'AdminProductCatalog' });
}
</script>
<style lang="less" scoped>
@import './edit.less';
</style>
