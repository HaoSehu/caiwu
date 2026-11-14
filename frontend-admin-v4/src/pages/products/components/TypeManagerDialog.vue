<template>
  <a-modal
    :visible="visible"
    class="type-manager-dialog"
    title="管理一级分类"
    width="min(880px, calc(100vw - 32px))"
    :footer="false"
    @update:visible="emit('update:visible', $event)"
  >
    <div class="type-manager">
      <section class="type-manager-editor" :class="{ 'is-editing': editingTypeValue }">
        <div class="type-manager-editor__head">
          <div>
            <strong>{{ editingTypeValue ? '编辑一级分类' : '新建一级分类' }}</strong>
            <span v-if="editingTypeValue">{{ normalizeBusinessProductType(typeForm.product_type) }}</span>
          </div>
        </div>

        <a-form ref="typeFormRef" :model="typeForm" :rules="typeRules" label-align="right" class="type-form">
          <div class="type-form-grid">
            <a-form-item label="一级分类名称" field="label" required>
              <a-input v-model="typeForm.label" maxlength="40" placeholder="如 云服务器" />
            </a-form-item>
            <a-form-item label="产品类型" field="product_type" required>
              <a-select v-model="typeForm.product_type" :options="businessProductTypeOptions" />
            </a-form-item>
            <a-form-item label="图标" field="icon" class="type-icon-form-item">
              <div class="type-icon-picker" role="radiogroup" aria-label="选择一级分类图标">
                <button
                  v-for="item in productTypeIconOptions"
                  :key="item.value"
                  type="button"
                  class="type-icon-option"
                  :class="{ active: normalizedTypeFormIcon === item.value }"
                  role="radio"
                  :aria-checked="normalizedTypeFormIcon === item.value"
                  @click="selectTypeIcon(item.value)"
                >
                  <component :is="iconComponent(item.value)" class="type-icon" />
                  <span>{{ item.label }}</span>
                </button>
              </div>
            </a-form-item>
            <a-form-item class="type-form-actions">
              <a-button :loading="submitting" type="primary" @click="handleSubmit">
                <template #icon><icon-plus v-if="!editingTypeValue" /><icon-edit v-else /></template>
                {{ editingTypeValue ? '保存' : '新建' }}
              </a-button>
              <a-button type="outline" @click="resetTypeForm">{{ editingTypeValue ? '取消编辑' : '重置' }}</a-button>
            </a-form-item>
          </div>
        </a-form>
      </section>

      <div class="type-manager-list">
        <div class="type-manager-list-head">
          <div>
            <strong>分类列表</strong>
            <span>{{ productTypes.length }} 个分类 · {{ productCount }} 个商品 · {{ hiddenCount }} 个隐藏</span>
          </div>
          <a-button size="small" :loading="loading" type="outline" @click="emit('refresh')">
            <template #icon><icon-refresh /></template>
            刷新
          </a-button>
        </div>

        <div class="type-manager-items">
          <article
            v-for="(item, index) in productTypes"
            :key="item.value"
            class="type-manager-item"
            :class="{ 'is-hidden': item.is_hidden, 'is-editing': editingTypeValue === item.value }"
          >
            <span class="type-manager-item__order">{{ index + 1 }}</span>
            <div class="type-manager-item__main">
              <div class="type-manager-item__title">
                <strong>{{ item.label }}</strong>
                <a-tag v-if="item.is_hidden" color="orange">隐藏</a-tag>
                <a-tag v-if="editingTypeValue === item.value" color="arcoblue">编辑中</a-tag>
              </div>
              <div class="type-manager-item__meta">
                <span>{{ normalizeBusinessProductType(item.product_type) }}</span>
                <span v-if="item.icon" class="type-manager-item__icon-meta">
                  <component :is="iconComponent(resolveProductTypeIconName(item.icon))" class="type-icon" />
                  {{ productTypeIconDisplayLabel(item.icon) }}
                </span>
              </div>
            </div>
            <dl class="type-manager-item__stats">
              <div>
                <dt>商品</dt>
                <dd>{{ item.usage_count || 0 }}</dd>
              </div>
              <div>
                <dt>分组</dt>
                <dd>{{ item.group_count || 0 }}</dd>
              </div>
            </dl>
            <div class="type-manager-actions">
              <div class="type-manager-order-actions">
                <a-tooltip content="上移">
                  <a-button
                    size="small"
                    shape="square"
                    aria-label="上移一级分类"
                    :disabled="index === 0 || submitting"
                    type="outline"
                    @click="moveType(item.value, -1)"
                  >
                    <template #icon><icon-arrow-up /></template>
                  </a-button>
                </a-tooltip>
                <a-tooltip content="下移">
                  <a-button
                    size="small"
                    shape="square"
                    aria-label="下移一级分类"
                    :disabled="index === productTypes.length - 1 || submitting"
                    type="outline"
                    @click="moveType(item.value, 1)"
                  >
                    <template #icon><icon-arrow-down /></template>
                  </a-button>
                </a-tooltip>
              </div>
              <a-tooltip content="编辑">
                <a-button
                  size="small"
                  shape="square"
                  aria-label="编辑一级分类"
                  :disabled="submitting"
                  type="primary"
                  @click="editType(item)"
                >
                  <template #icon><icon-edit /></template>
                </a-button>
              </a-tooltip>
              <a-tooltip :content="item.is_hidden ? '显示' : '隐藏'">
                <a-button
                  size="small"
                  shape="square"
                  aria-label="切换一级分类显示状态"
                  :disabled="submitting"
                  type="text"
                  @click="toggleTypeHidden(item)"
                >
                  <template #icon><icon-eye v-if="item.is_hidden" /><icon-eye-invisible v-else /></template>
                </a-button>
              </a-tooltip>
              <a-tooltip content="删除">
                <a-button
                  size="small"
                  shape="square"
                  aria-label="删除一级分类"
                  :disabled="submitting"
                  status="danger"
                  type="text"
                  @click="deleteType(item, resetTypeForm)"
                >
                  <template #icon><icon-delete /></template>
                </a-button>
              </a-tooltip>
            </div>
          </article>
        </div>
        <a-empty v-if="productTypes.length === 0" description="暂无一级分类" />
      </div>
      <div class="type-manager-footer">
        <a-button type="outline" @click="emit('update:visible', false)">关闭</a-button>
      </div>
    </div>
  </a-modal>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance } from '@arco-design/web-vue';
import {
  IconApps,
  IconArrowDown,
  IconArrowUp,
  IconCloud,
  IconComputer,
  IconDashboard,
  IconDelete,
  IconEdit,
  IconEye,
  IconEyeInvisible,
  IconLink,
  IconLock,
  IconMenu,
  IconPlus,
  IconRefresh,
  IconSettings,
  IconStorage,
} from '@arco-design/web-vue/es/icon';
import { computed, reactive, ref, watch } from 'vue';

import type { ProductTypeRecord } from '@/api/product';

import {
  businessProductTypeOptions,
  normalizeBusinessProductType,
  productTypeIconDisplayLabel,
  productTypeIconOptions,
  resolveProductTypeIconName,
} from '../composables/useProductTypeManager';

/**
 * 一级分类管理对话框。
 * 编辑态表单由组件内部持有；列表数据与增删改请求通过 props 由宿主注入（宿主来自 useProductTypeManager）。
 */
const props = defineProps<{
  visible: boolean;
  productTypes: ProductTypeRecord[];
  loading: boolean;
  submitting: boolean;
  productCount: number;
  hiddenCount: number;
  submitType: (payload: { value: string; label: string; product_type: string; icon: string }) => Promise<boolean>;
  toggleTypeHidden: (type: ProductTypeRecord) => Promise<void>;
  moveType: (value: string, direction: -1 | 1) => Promise<void>;
  deleteType: (type: ProductTypeRecord, onDeleted?: () => void) => void;
}>();

const emit = defineEmits<{
  (event: 'update:visible', value: boolean): void;
  (event: 'refresh'): void;
}>();

const editingTypeValue = ref('');
const typeFormRef = ref<FormInstance>();
const typeForm = reactive({
  label: '',
  product_type: 'cloud_server',
  icon: '',
});
// 必填由校验规则驱动（docs/DESIGN.md §4.4），不再只靠 required-mark 视觉必填
// 一级分类图标：后端存的是语义键（server/cloud/...），Arco 无字符串图标组件，
// 这里映射到具体的图标组件；未命中时退回通用图标，避免出现空白占位。
const PRODUCT_TYPE_ICONS: Record<string, unknown> = {
  server: IconComputer,
  cloud: IconCloud,
  'control-platform': IconDashboard,
  building: IconApps,
  desktop: IconMenu,
  internet: IconCloud,
  'hard-disk-storage': IconStorage,
  'data-base': IconStorage,
  link: IconLink,
  'lock-on': IconLock,
  'component-grid': IconApps,
  tools: IconSettings,
  shop: IconApps,
};

function iconComponent(name: unknown) {
  return PRODUCT_TYPE_ICONS[String(name || '')] || IconApps;
}

const typeRules: Record<string, FieldRule[]> = {
  label: [{ required: true, message: '请输入一级分类名称' }],
  product_type: [{ required: true, message: '请选择产品类型' }],
};
const normalizedTypeFormIcon = computed(() => resolveProductTypeIconName(typeForm.icon));

function selectTypeIcon(value: string) {
  typeForm.icon = value;
}

function resetTypeForm() {
  typeFormRef.value?.clearValidate?.();
  editingTypeValue.value = '';
  typeForm.label = '';
  typeForm.product_type = 'cloud_server';
  typeForm.icon = '';
}

function editType(type: ProductTypeRecord) {
  editingTypeValue.value = type.value;
  typeForm.label = type.label;
  typeForm.product_type = normalizeBusinessProductType(type.product_type);
  typeForm.icon = resolveProductTypeIconName(type.icon);
}

async function handleSubmit() {
  const validateResult = await typeFormRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return;
  const saved = await props.submitType({
    value: editingTypeValue.value,
    label: typeForm.label,
    product_type: typeForm.product_type,
    icon: typeForm.icon,
  });
  if (saved) resetTypeForm();
}

// 打开弹窗时重置编辑表单，等价于原 openTypeManagerDialog() 内的 resetTypeForm()
watch(
  () => props.visible,
  (visible) => {
    if (visible) resetTypeForm();
  },
);
</script>
