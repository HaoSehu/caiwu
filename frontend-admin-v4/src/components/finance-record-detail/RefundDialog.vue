<template>
  <a-modal
    :visible="visible"
    :title="`退款到余额 · ${targetLabel}`"
    width="min(600px, calc(100vw - 32px))"
    ok-text="确定"
    :ok-loading="submitting"
    :ok-button-props="{ status: 'danger', disabled: !canRefund }"
    :on-before-ok="handleSubmit"
    @cancel="handleCancel"
  >
    <div class="refund-dialog">
      <a-alert type="warning">
        退款将真实增加用户余额（同时写入资金台账与红字账单）；仅全额退款时账单与订单才收口为「已退款」。
      </a-alert>

      <!-- 三列 → 单列的分界点跟原手机断点一致（768px）：Arco 的 xs/sm 分界在 576px，会让 576–767px 的窄弹窗仍挤三列 -->
      <a-descriptions class="refund-dialog__summary" :column="{ xs: 1, md: 3 }" layout="vertical" size="small">
        <a-descriptions-item label="实收金额">{{ formatMoney(paidAmount) }}</a-descriptions-item>
        <a-descriptions-item label="已退款">{{ formatMoney(refundedAmount) }}</a-descriptions-item>
        <a-descriptions-item label="本次可退上限">
          <strong class="refund-dialog__limit">{{ formatMoney(refundableAmount) }}</strong>
        </a-descriptions-item>
      </a-descriptions>

      <a-form ref="formRef" :model="form" :rules="rules" label-align="right">
        <a-form-item label="退款金额" field="amount">
          <a-input-number
            v-model="form.amount"
            :min="0.01"
            :max="refundableAmount > 0 ? refundableAmount : 999999"
            :precision="2"
          />
          <template #extra>
            <a-button
              v-if="refundableAmount > 0"
              type="text"
              size="small"
              class="refund-dialog__full-btn"
              @click="refundFull"
            >
              全部可退 {{ formatMoney(refundableAmount) }}
            </a-button>
          </template>
        </a-form-item>
        <a-form-item label="退款原因" field="remark">
          <a-textarea
            v-model="form.remark"
            :max-length="200"
            show-word-limit
            placeholder="请填写退款原因（如用户在渠道侧确认、已改为余额退回的说明）"
          />
        </a-form-item>
      </a-form>
    </div>
  </a-modal>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { computed, reactive, ref, watch } from 'vue';

import { formatMoney } from '@/utils/format';
import { required } from '@/utils/formRules';
import { errorMessage } from '@/utils/userMessage';

/**
 * 退款到余额弹窗（唯一退款通道，2026-10-20 裁决）。
 * manual_mark 纯标记通道已移除；金额与能力判定一律以服务端下发的
 * `can_refund_to_balance` / `refundable_amount_for_balance` 为准。
 */
const props = defineProps<{
  visible: boolean;
  targetLabel: string;
  paidAmount: number;
  refundedAmount: number;
  /** 可退上限（服务端累计口径的轻量近似，提交以服务端守卫为准） */
  refundableAmount: number;
  canRefund: boolean;
  /**
   * 提交动作（由父组件实现 API 调用与刷新；抛错即弹窗保持打开）。
   * idempotencyKey 由弹窗在打开时生成、重试中复用，父组件必须原样透传给服务端，
   * 否则网络重试/双击会变成两笔独立退款。
   */
  submit: (payload: { amount: number; remark: string; idempotencyKey: string }) => Promise<void>;
}>();

const emit = defineEmits<{
  (e: 'update:visible', value: boolean): void;
}>();

/** a-form validate() 结果判定（undefined 通过，对象为失败明细）。 */
function isValidationPass(result: unknown): boolean {
  return result === undefined;
}

const formRef = ref<FormInstance>();
const submitting = ref(false);
const form = reactive({ amount: 0, remark: '' });

/**
 * 幂等键生命周期：每次打开弹窗生成一次，重试/双击复用同一个键，成功后清空。
 * 服务端同键同体重放返回既有结果，同键异体返回 409。
 */
const idempotencyKey = ref('');

function resetIdempotencyKey(): void {
  idempotencyKey.value =
    typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
      ? crypto.randomUUID()
      : `refund-${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

const rules: Record<string, FieldRule[]> = {
  amount: [required('请输入退款金额')],
  remark: [required('请填写退款原因')],
};

const limit = computed(() => Math.max(props.refundableAmount, 0));

watch(
  () => props.visible,
  (visible) => {
    if (visible) {
      form.amount = 0;
      form.remark = '';
      resetIdempotencyKey();
    }
  },
  { immediate: true },
);

function refundFull(): void {
  form.amount = Number(limit.value.toFixed(2));
}

function handleCancel(): void {
  emit('update:visible', false);
}

/**
 * 作为 a-modal 的 on-before-ok：
 * 只有提交成功才返回 true（弹窗关闭）；校验或接口失败返回 false，弹窗保持打开，
 * 与迁移前「确认回调里仅在成功后 emit update:visible=false」的语义一致。
 */
async function handleSubmit(): Promise<boolean> {
  const result = await formRef.value?.validate?.();
  if (!isValidationPass(result)) {
    return false;
  }
  const amount = Number(form.amount);
  if (!(amount > 0)) {
    Message.warning('请输入大于 0 的退款金额');
    return false;
  }
  if (amount - limit.value > 0.00001) {
    Message.error(`退款金额超过可退上限（${formatMoney(limit.value)}）`);
    return false;
  }
  if (limit.value - amount > 0.00001) {
    // 与真退款语义一致：允许部分退款到余额，仅全额时才收口 Payment/账单/订单
    // （部分退款后账单仍显示「部分退款」标签，账单状态保持已支付是正确表现）。
    Message.info('部分退款不会改变账单与订单状态，仅全额退款时才收口为「已退款」');
  }

  if (!idempotencyKey.value) {
    resetIdempotencyKey();
  }

  submitting.value = true;
  try {
    await props.submit({
      amount,
      remark: form.remark.trim(),
      idempotencyKey: idempotencyKey.value,
    });
    // 成功后才作废本键：失败重试继续复用，避免「失败一次换一个键」绕过幂等。
    idempotencyKey.value = '';
    emit('update:visible', false);
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '退款处理失败'));
    return false;
  } finally {
    submitting.value = false;
  }
}
</script>
<style scoped>
/* 弹窗内区块间距统一走这一层（模板里不再写内联 margin），与 Arco Pro 弹窗表单的 16px 节奏一致 */
.refund-dialog {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

/* 金额汇总用 a-descriptions 承载，这里只负责把描述列表压成一条紧凑的汇总带：
   Arco 默认每项 padding-bottom 12px，三列并排时会让弹窗正文多出 12px 空白。 */
.refund-dialog__summary {
  padding: 12px 16px;
  background: var(--color-fill-2);
  border-radius: var(--border-radius-medium);
}

.refund-dialog__summary :deep(.arco-descriptions-item-label-block) {
  padding-right: 12px;
  padding-bottom: 4px;
}

.refund-dialog__summary :deep(.arco-descriptions-item-value-block) {
  padding-right: 12px;
  padding-bottom: 0;
}

/* 列数降到 1（窄屏）时描述项会折成多行，行间补 8px；单行时该选择器不命中，桌面不受影响 */
.refund-dialog__summary :deep(.arco-descriptions-row:not(:last-child) .arco-descriptions-item-value-block) {
  padding-bottom: 8px;
}

.refund-dialog__limit {
  color: rgb(var(--warning-6));
  font-weight: 600;
}

/* 「全部可退」是输入框的辅助操作，挂在 form-item extra（12px 次要文字槽）里要压掉按钮的内边距，
   否则按钮自带 32px 行高会把 extra 撑成一条独立的按钮行。 */
.refund-dialog__full-btn {
  height: auto;
  padding: 0;
  font-size: 12px;
}

/* 手机端：弹窗正文只剩 12px 内边距，汇总带同步收窄左右留白，避免金额列被挤压换行 */
@media (max-width: 767.98px) {
  .refund-dialog__summary {
    padding: 12px 8px;
  }
}
</style>
