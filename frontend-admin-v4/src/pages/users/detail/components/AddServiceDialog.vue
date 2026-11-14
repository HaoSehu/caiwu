<template>
  <!-- 弹层组件（不是页面）：按契约不包 PageContainer / FormPageLayout，
       弹窗自带 footer 与固定宽度，页面级骨架（底部操作条、页面边距）在此不适用。 -->
  <a-modal
    v-model:visible="visible"
    title="新建实例"
    width="min(760px, calc(100vw - 32px))"
    ok-text="确定"
    :ok-loading="submitting"
    :on-before-ok="submit"
    @cancel="visible = false"
  >
    <a-alert type="info" class="add-service-alert">
      确认后会创建本地服务；可按开关选择自动创建订单、账单和从余额扣款。余额扣款需同时创建账单，余额不足时会回滚本次创建。不会自动发起上游控制，需要时请在服务控制台绑定上游实例。
    </a-alert>
    <a-form ref="formRef" :model="form" :rules="rules" label-align="right" class="dialog-form">
      <a-form-item label="选择商品" field="product_id">
        <product-binding-tree-select v-model="productIdArray" mode="single" @change="handleProductChange" />
      </a-form-item>

      <div class="dialog-grid">
        <a-form-item label="计费周期" field="billing_cycle">
          <a-select v-model="form.billing_cycle" placeholder="请选择计费周期" @change="syncAmountFromCycle">
            <a-option v-for="item in billingOptions" :key="item.value" :label="item.label" :value="item.value" />
          </a-select>
        </a-form-item>
        <a-form-item label="系统类型">
          <a-select v-model="form.os" allow-clear allow-search :loading="osLoading" placeholder="请选择系统">
            <a-option v-for="item in osFlatOptions" :key="item.value" :label="item.label" :value="item.value" />
          </a-select>
        </a-form-item>
        <a-form-item label="服务状态" field="status">
          <a-select v-model="form.status" placeholder="请选择状态">
            <a-option v-for="item in statusOptions" :key="item.value" :label="item.label" :value="item.value" />
          </a-select>
        </a-form-item>
        <a-form-item label="服务金额" field="amount">
          <a-input-number v-model="form.amount" :min="0" :precision="2" style="width: 100%" />
        </a-form-item>
        <a-form-item label="服务名称">
          <a-input v-model="form.name" placeholder="为空时默认使用配置名" />
        </a-form-item>
      </div>

      <!-- 四个开关按 Arco Pro 的表单口径收进 form-item 的 control 区：
           有标签列对齐，不再是无标签的自绘行；容器类名保留（e2e 依赖）。 -->
      <a-form-item label="自动化">
        <div class="add-service-automation-switches">
          <div class="add-service-automation-switch">
            <span>自动续费</span>
            <a-switch v-model="form.auto_renew" :checked-value="1" :unchecked-value="0" />
          </div>
          <div class="add-service-automation-switch">
            <span>自动创建订单</span>
            <a-switch v-model="form.create_order" :checked-value="1" :unchecked-value="0" />
          </div>
          <div class="add-service-automation-switch">
            <span>自动创建账单</span>
            <a-switch
              v-model="form.create_invoice"
              :checked-value="1"
              :unchecked-value="0"
              @change="handleCreateInvoiceChange"
            />
          </div>
          <div class="add-service-automation-switch">
            <span>从余额扣款</span>
            <a-switch
              v-model="form.deduct_balance"
              :checked-value="1"
              :unchecked-value="0"
              :disabled="!form.create_invoice"
            />
          </div>
        </div>
      </a-form-item>

      <a-form-item label="备注">
        <a-textarea v-model="form.remark" :maxlength="200" placeholder="记录手工开通说明或交付信息" />
      </a-form-item>
    </a-form>
  </a-modal>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { SERVICE_STATUS_MAP, toSelectOptions } from '@caiwu/shared/statusConfig';
import { computed, reactive, ref } from 'vue';

import type { ProductBindingRecord } from '@/api/admin';
import type { ProductRecord } from '@/api/product';
import { productApi } from '@/api/product';
import { userApi } from '@/api/user';
import ProductBindingTreeSelect from '@/components/product-binding-tree-select/index.vue';
import { fieldValue, formatMoney } from '@/utils/format';
import { required } from '@/utils/formRules';
import { errorMessage } from '@/utils/userMessage';

/**
 * 新建实例弹层。
 *
 * 从 users/detail/index.vue 抽出（审查条目 P2-6）：表单状态、商品联动、系统类型拉取与扣款二次确认都在组件内，
 * 父级只负责打开弹层，并在创建成功后刷新服务列表、概览与账单。
 */
type Row = Record<string, any>;

const props = defineProps<{ userId: number | string }>();
const emit = defineEmits<{ (event: 'created'): void }>();

const visible = ref(false);
const submitting = ref(false);
const loading = ref(false);
const osLoading = ref(false);
const formRef = ref<FormInstance>();
const form = reactive({
  product_id: undefined as number | undefined,
  billing_cycle: '',
  status: 1,
  name: '',
  amount: 0,
  auto_renew: 1,
  create_order: 1,
  create_invoice: 1,
  deduct_balance: 1,
  os: '',
  remark: '',
});
const productId = ref<number | undefined>();
const productIdArray = computed<(string | number)[]>({
  get: () => (productId.value ? [productId.value] : []),
  set: (val) => {
    const values = normalizeSelectionArray(val);
    productId.value = values.length ? Number(values[0]) : undefined;
  },
});
const productDetail = ref<ProductRecord | null>(null);
const osOptions = ref<Row[]>([]);

const rules: Record<string, FieldRule[]> = {
  product_id: [required('请选择商品')],
  billing_cycle: [required('请选择计费周期')],
  status: [required('请选择服务状态')],
  amount: [required('请输入服务金额')],
};
const statusOptions = toSelectOptions(SERVICE_STATUS_MAP, false);
const billingOptions = computed(() => resolveBillingOptions(productDetail.value));
const osFlatOptions = computed(() => flattenOptionTree(osOptions.value));

function open() {
  resetForm();
  visible.value = true;
}

function resetForm() {
  Object.assign(form, {
    product_id: undefined,
    billing_cycle: '',
    status: 1,
    name: '',
    amount: 0,
    auto_renew: 1,
    create_order: 1,
    create_invoice: 1,
    deduct_balance: 1,
    os: '',
    remark: '',
  });
  productId.value = undefined;
  productDetail.value = null;
  formRef.value?.clearValidate?.();
}

async function handleProductChange(
  payload: { binding_ids?: unknown; bindings?: ProductBindingRecord[] } | string | number | Array<string | number>,
) {
  const bindingIds =
    typeof payload === 'object' && !Array.isArray(payload) && payload !== null && 'binding_ids' in payload
      ? normalizeSelectionArray(payload.binding_ids)
      : normalizeSelectionArray(payload);
  const id = Number(bindingIds[0] || 0);
  form.product_id = id || undefined;
  productDetail.value = null;
  form.billing_cycle = '';
  form.amount = 0;
  form.os = '';
  osOptions.value = [];
  if (!id) return;

  loading.value = true;
  try {
    const detail = await productApi.detail(id);
    productDetail.value = detail;
    form.name = productLabel(detail);
    const firstCycle = billingOptions.value[0];
    form.billing_cycle = firstCycle?.value || '';
    form.amount = firstCycle?.amount || 0;
    await fetchOsOptions();
  } catch (error) {
    Message.error(errorMessage(error, '加载商品详情失败'));
  } finally {
    loading.value = false;
  }
}

async function fetchOsOptions() {
  osLoading.value = true;
  try {
    const response = await userApi.osOptions();
    osOptions.value = Array.isArray(response.groups) ? response.groups : [];
  } catch {
    osOptions.value = [];
  } finally {
    osLoading.value = false;
  }
}

function syncAmountFromCycle() {
  const matched = billingOptions.value.find((item) => item.value === form.billing_cycle);
  form.amount = matched?.amount || 0;
}

function handleCreateInvoiceChange(value: unknown) {
  if (Number(value) !== 1) {
    form.deduct_balance = 0;
  }
}

/** 勾选「从余额扣款」时会真实扣款，提交前确认金额与扣款动作。 */
function confirmDeduct() {
  return new Promise<boolean>((resolve) => {
    const dialog = Modal.confirm({
      title: '确认从余额扣款',
      content: `本次创建实例将从用户余额扣款 ${formatMoney(toNumber(form.amount))}，并同步生成账单。提交后不可撤销。`,
      okText: '确定提交',
      cancelText: '取消',
      onOk() {
        dialog.close();
        resolve(true);
      },
      onCancel() {
        resolve(false);
      },
      onClose() {
        resolve(false);
      },
    });
  });
}

async function submit(): Promise<boolean> {
  const result = await formRef.value?.validate?.();
  if (!isValidationPass(result)) return false;
  if (form.deduct_balance && !(await confirmDeduct())) return false;
  submitting.value = true;
  try {
    await userApi.storeService(props.userId, {
      product_id: Number(form.product_id || 0),
      billing_cycle: form.billing_cycle,
      status: form.status,
      name: form.name,
      amount: toNumber(form.amount),
      auto_renew: Number(form.auto_renew ? 1 : 0),
      create_order: Number(form.create_order ? 1 : 0),
      create_invoice: Number(form.create_invoice ? 1 : 0),
      deduct_balance: Number(form.deduct_balance ? 1 : 0),
      os: form.os,
      remark: form.remark,
    });
    Message.success('实例已创建');
    emit('created');
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '创建实例失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}

function productLabel(product: ProductRecord | null | undefined) {
  if (!product) return '';
  return String(
    product.display_name || product.name || product.product_name || (product.id ? `商品 #${product.id}` : ''),
  ).trim();
}

function resolveBillingOptions(product: ProductRecord | null) {
  const pricing =
    product && product.pricing && typeof product.pricing === 'object' && !Array.isArray(product.pricing)
      ? product.pricing
      : {};
  return Object.entries(pricing)
    .filter(([, amount]) => toNumber(amount) > 0)
    .map(([value, amount]) => ({
      value,
      label: `${billingCycleLabel(value)} · ${formatMoney(amount)}`,
      amount: toNumber(amount),
    }));
}

function billingCycleLabel(value: unknown) {
  return (
    (
      {
        monthly: '月付',
        quarterly: '季付',
        semiannually: '半年付',
        annually: '年付',
        biennially: '两年付',
        triennially: '三年付',
        one_time: '一次性',
      } as Record<string, string>
    )[String(value)] || fieldValue(value)
  );
}

function flattenOptionTree(items: Row[] = []) {
  const result: Array<{ value: string | number; label: string }> = [];
  const walk = (nodes: Row[]) => {
    nodes.forEach((node) => {
      const value = node.value ?? node.id ?? node.name;
      const label = String(node.label || node.name || node.value || '').trim();
      if (value !== undefined && value !== null && label) result.push({ value, label });
      if (Array.isArray(node.children)) walk(node.children);
    });
  };
  walk(items);
  return result;
}

function normalizeSelectionArray(value: unknown): string[] {
  return (Array.isArray(value) ? value : [value]).map((item) => String(item || '').trim()).filter(Boolean);
}

function isValidationPass(result: unknown) {
  return result === true || result === undefined;
}

function toNumber(value: unknown) {
  const number = Number.parseFloat(String(value ?? 0));
  return Number.isFinite(number) ? number : 0;
}

defineExpose({ open });
</script>
<style lang="less" scoped>
// 从 users/detail/index.less 随弹层一起迁出（审查条目 P2-6），父级已无消费方
.add-service-alert {
  margin-bottom: 16px;
}

.dialog-form {
  /* 弹窗内表单固定右对齐（DESIGN §4.4）：跨断点切换对齐方式会让同一表单呈现两套版式。
     行距统一 16px，弹窗内比页面的 20px 更紧凑。 */
  :deep(.arco-form-item) {
    margin-bottom: 16px;
  }
}

/* 两列网格：行距改由 gap 控制，同时清零 form-item 自带的 20px 下边距，
   避免「gap + margin」叠加出两套行距（窄屏降为单列时节奏保持不变）。 */
.dialog-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 0 16px;

  :deep(.arco-form-item) {
    margin-bottom: 16px;
  }
}

.add-service-automation-switches {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
}

.add-service-automation-switch {
  display: flex;
  gap: 4px;
  align-items: center;
  white-space: nowrap;
}

@media (max-width: 767.98px) {
  .dialog-grid {
    grid-template-columns: 1fr;
  }
}
</style>
