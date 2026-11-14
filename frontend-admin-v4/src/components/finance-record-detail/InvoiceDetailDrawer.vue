<template>
  <!-- embedded 模式：渲染为独立详情页内容（财务账单详情页复用），不套抽屉外壳 -->
  <component :is="shellComponent" v-bind="shellProps">
    <record-detail-page
      :loading="loading"
      :ready="Boolean(invoice.id || invoice.invoice_no)"
      :error="error"
      :error-text="errorText"
      :show-back="embedded"
      eyebrow="账单详情"
      :title="fieldValue(invoice.invoice_no || invoice.id)"
      :description="invoiceTitle(invoice)"
      :status-label="fieldValue(statusLabel)"
      :status-theme="statusTheme"
      :metrics="summaryMetrics"
      :tabs="tabs"
      :active-tab="activeTab"
      empty-text="账单不存在"
      @refresh="emit('refresh')"
      @retry="emit('refresh')"
      @back="handleBack"
      @update:active-tab="(value) => (activeTab = value)"
    >
      <template #toolbar-actions>
        <a-button v-if="canRefundAction" status="warning" type="outline" @click="emit('mark-refund')">退款</a-button>
        <a-button v-if="cancelable" status="danger" type="outline" :loading="cancelLoading" @click="emit('cancel')">
          取消账单
        </a-button>
      </template>

      <template #relations>
        <a-button
          v-if="invoice.order?.id || invoice.order_id"
          type="outline"
          size="small"
          @click="emit('view-order', invoice.order?.id || invoice.order_id)"
        >
          查看订单
        </a-button>
        <a-button
          v-if="invoice.user?.id || invoice.user_id"
          type="outline"
          size="small"
          @click="emit('view-user', invoice.user?.id || invoice.user_id)"
        >
          查看用户
        </a-button>
      </template>

      <template #tab-basic>
        <section class="finance-detail-section">
          <h4>基础信息</h4>
          <div class="detail-kv-grid">
            <div class="detail-kv-item">
              <span class="detail-kv-item__label">账单类型</span>
              <div class="detail-kv-item__value">
                <a-tag color="arcoblue">
                  {{ fieldValue(invoice.type_label || invoiceTypeLabel(invoice.type)) }}
                </a-tag>
              </div>
            </div>
            <div class="detail-kv-item">
              <span class="detail-kv-item__label">归属用户</span>
              <div class="detail-kv-item__value">
                <strong>{{ userName(invoice.user) }}</strong>
                <a-button v-if="invoice.user_id" type="text" size="small" @click="emit('view-user', invoice.user_id)">
                  用户详情 →
                </a-button>
              </div>
            </div>
            <div class="detail-kv-item">
              <span class="detail-kv-item__label">关联订单</span>
              <div class="detail-kv-item__value">
                <a-link v-if="orderId" @click="goToOrder">
                  {{ orderNo }}
                </a-link>
                <strong v-else>{{ fieldValue(invoice.order?.order_no || invoice.order_no) }}</strong>
              </div>
            </div>
            <div class="detail-kv-item">
              <span class="detail-kv-item__label">到期截止日</span>
              <strong class="detail-kv-item__value">{{ fieldValue(invoice.due_date) }}</strong>
            </div>
            <div class="detail-kv-item">
              <span class="detail-kv-item__label">创建时间</span>
              <strong class="detail-kv-item__value">{{ formatDateTime(invoice.created_at) }}</strong>
            </div>
            <div class="detail-kv-item">
              <span class="detail-kv-item__label">支付时间</span>
              <strong class="detail-kv-item__value">{{ formatDateTime(invoice.paid_at) }}</strong>
            </div>
            <div v-if="memberLevelName" class="detail-kv-item">
              <span class="detail-kv-item__label">会员等级</span>
              <div class="detail-kv-item__value">
                <a-tag color="green">{{ memberLevelName }}</a-tag>
              </div>
            </div>
            <div v-if="invoice.trace_id" class="detail-kv-item detail-kv-item--span-2">
              <span class="detail-kv-item__label">链路追踪 (Trace ID)</span>
              <div class="detail-kv-item__value detail-copy-wrap">
                <span class="detail-copy-text">{{ invoice.trace_id }}</span>
                <a-tooltip content="复制 Trace ID" position="top">
                  <a-button type="text" shape="square" size="small" @click="copyText(invoice.trace_id)">
                    <template #icon><icon-copy /></template>
                  </a-button>
                </a-tooltip>
              </div>
            </div>
            <div v-if="invoice.refund_trace_id" class="detail-kv-item detail-kv-item--span-2">
              <span class="detail-kv-item__label">退款追踪号</span>
              <div class="detail-kv-item__value detail-copy-wrap">
                <span class="detail-copy-text">{{ invoice.refund_trace_id }}</span>
                <a-tooltip content="复制退款追踪" position="top">
                  <a-button type="text" shape="square" size="small" @click="copyText(invoice.refund_trace_id)">
                    <template #icon><icon-copy /></template>
                  </a-button>
                </a-tooltip>
              </div>
            </div>
          </div>
        </section>

        <section v-if="hasRefundInfo" class="finance-detail-section">
          <h4>退款信息</h4>
          <div class="detail-kv-grid">
            <div class="detail-kv-item">
              <span class="detail-kv-item__label">退款状态</span>
              <div class="detail-kv-item__value">
                <a-tag :color="refundTagColor">{{ refundStatusLabel }}</a-tag>
              </div>
            </div>
            <div class="detail-kv-item">
              <span class="detail-kv-item__label">累计已退款</span>
              <strong class="detail-kv-item__value">{{ formatMoney(invoice.refund_amount) }}</strong>
            </div>
            <div v-if="canRefund" class="detail-kv-item">
              <span class="detail-kv-item__label">可退余额</span>
              <strong class="detail-kv-item__value">{{ formatMoney(invoice.refundable_amount_for_balance) }}</strong>
            </div>
            <div v-if="invoice.refund_method" class="detail-kv-item">
              <span class="detail-kv-item__label">退款方式</span>
              <strong class="detail-kv-item__value">{{ refundMethodLabel(invoice.refund_method) }}</strong>
            </div>
            <div v-if="invoice.refunded_at" class="detail-kv-item">
              <span class="detail-kv-item__label">最近退款时间</span>
              <strong class="detail-kv-item__value">{{ formatDateTime(invoice.refunded_at) }}</strong>
            </div>
          </div>
        </section>

        <section v-if="refundRecords.length" class="finance-detail-section">
          <h4>退款记录</h4>
          <div class="finance-line-list">
            <div v-for="record in refundRecords" :key="String(record.refund_no || record.id)" class="finance-line-item">
              <div class="finance-line-item__main">
                <span>{{ fieldValue(record.refund_no) }}</span>
                <span class="finance-line-item__meta">
                  {{ fieldValue(record.refund_method_label) }} · {{ fieldValue(record.operator_name) || '--' }} ·
                  {{ formatDateTime(record.refunded_at) }}
                </span>
              </div>
              <strong>{{ formatMoney(record.amount) }}</strong>
            </div>
          </div>
          <p v-if="refundReasonOfLatest" class="finance-detail-section__note">最近原因：{{ refundReasonOfLatest }}</p>
        </section>

        <section v-if="items.length" class="finance-detail-section">
          <h4>账单项目</h4>
          <div class="finance-line-list">
            <div
              v-for="item in items"
              :key="String(item.id || item.description || item.name)"
              class="finance-line-item"
            >
              <span>{{ fieldValue(item.description || item.name || item.title) }}</span>
              <strong>{{ formatMoney(item.amount) }}</strong>
            </div>
          </div>
        </section>
      </template>

      <template #tab-payments>
        <section class="finance-detail-section">
          <h4>支付记录</h4>
          <div class="finance-line-list">
            <div
              v-for="payment in payments"
              :key="String(payment.id || payment.payment_no)"
              class="finance-line-item finance-line-item--stacked"
            >
              <div class="finance-line-item__head">
                <strong>{{ fieldValue(payment.payment_no) }}</strong>
                <a-tag :color="paymentTagColor(payment)">{{ paymentStatusLabel(payment) }}</a-tag>
              </div>
              <span>第三方单号：{{ fieldValue(payment.trade_no) }}</span>
              <span>链路追踪：{{ fieldValue(payment.trace_id) }}</span>
              <span
                >{{ fieldValue(payment.plugin_name) }} /
                {{ fieldValue(payment.channel_name || payment.gateway_label) }} /
                {{ formatMoney(payment.amount) }}</span
              >
              <span>{{ formatDateTime(payment.paid_at || payment.created_at) }}</span>
            </div>
          </div>
        </section>
      </template>

      <template #tab-logs>
        <section class="finance-detail-section">
          <h4>操作日志</h4>
          <div class="finance-line-list">
            <div
              v-for="log in logs"
              :key="String(log.id || log.created_at)"
              class="finance-line-item finance-line-item--stacked"
            >
              <strong>{{ fieldValue(log.summary || log.action || log.message) }}</strong>
              <span>{{ formatDateTime(log.created_at) }}</span>
            </div>
          </div>
        </section>
      </template>
    </record-detail-page>
  </component>
</template>
<script setup lang="ts">
// 抽屉模式必须绑 Drawer 组件对象：<component :is> 的字符串值不会被 ArcoResolver 解析，
// 动态绑定时只能显式引入组件；抽屉样式由壳层 setting.vue 中的 <a-drawer> 静态标签随布局加载。
import ArcoDrawer from '@arco-design/web-vue/es/drawer';
import { IconCopy } from '@arco-design/web-vue/es/icon';
import {
  getStatusLabel,
  getStatusTagType,
  INVOICE_TYPE_MAP,
  PAYMENT_STATUS_MAP,
  REFUND_STATUS,
} from '@caiwu/shared/statusConfig';
import { computed, ref } from 'vue';
import { useRouter } from 'vue-router';

import type { InvoiceRecord } from '@/api/admin';
import type { RecordDetailMetric, RecordDetailTab } from '@/components/record-detail-page/index.vue';
import RecordDetailPage from '@/components/record-detail-page/index.vue';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { useRefundMark } from '@/hooks/useRefundMark';
import { copyToClipboard, fieldValue, formatDateTime, formatMoney, toRecord } from '@/utils/format';

const props = withDefaults(
  defineProps<{
    visible: boolean;
    loading?: boolean;
    /** 首次加载失败，交由详情组件的失败态呈现（含重新加载按钮） */
    error?: boolean;
    errorText?: string;
    invoice?: InvoiceRecord;
    payments?: Record<string, unknown>[];
    items?: Record<string, unknown>[];
    logs?: Record<string, unknown>[];
    statusLabel?: string;
    statusTheme?: string;
    cancelable?: boolean;
    cancelLoading?: boolean;
    /** 独立详情页模式：渲染为页面内容而非抽屉外壳 */
    embedded?: boolean;
  }>(),
  {
    loading: false,
    error: false,
    errorText: '',
    invoice: () => ({}),
    payments: () => [],
    items: () => [],
    logs: () => [],
    statusLabel: '',
    statusTheme: 'default',
    cancelable: false,
    cancelLoading: false,
    /** 独立详情页模式：渲染为页面内容而非抽屉外壳 */
    embedded: false,
  },
);

const emit = defineEmits<{
  (event: 'update:visible', value: boolean): void;
  (event: 'close'): void;
  (event: 'back'): void;
  (event: 'refresh'): void;
  (event: 'cancel'): void;
  (event: 'mark-refund'): void;
  (event: 'view-order', id: unknown): void;
  (event: 'view-user', id: unknown): void;
}>();

const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const drawerWidth = computed(() => (isMobile.value ? '100%' : 780));

// 外壳切换：抽屉模式套 Arco Drawer；embedded 模式渲染为页面内容（复用同一套详情 UI）
const shellComponent = computed(() => (props.embedded ? 'div' : ArcoDrawer));
const shellProps = computed(() =>
  props.embedded
    ? { class: 'invoice-detail-embedded' }
    : {
        visible: props.visible,
        width: drawerWidth.value,
        title: '账单详情',
        footer: false,
        'onUpdate:visible': (value: boolean) => emit('update:visible', value),
        // TDesign 的 close 对应用户关闭动作；Arco 在关闭按钮/遮罩/ESC 时发 cancel
        onCancel: () => emit('close'),
      },
);
const activeTab = ref('basic');

/** embedded（独立详情页）模式下返回走路由回退；抽屉模式由父组件处理。 */
function handleBack(): void {
  if (props.embedded) {
    router.back();
    return;
  }
  emit('back');
}
const invoice = computed(() => props.invoice || {});
const payments = computed(() => props.payments || []);
const logs = computed(() => props.logs || []);
const items = computed(() => {
  const sceneItems = invoice.value.scene?.items;
  if (Array.isArray(sceneItems)) return sceneItems as Record<string, unknown>[];
  return props.items || [];
});

// ─── 退款处理（2026-10-11）：标记 / 退到余额两种互斥方式 ───
// 「可退余额」等只读信息跟服务端 can_refund_to_balance 走；
// 退款按钮额外要求本地 finance.refund 权限，与订单详情页同口径，
// 只判服务端字段等于把资金写入口暴露给无权限角色（服务端仍会拒绝，但入口不该出现）。
const { hasRefundPermission } = useRefundMark();
const canRefund = computed(() => Boolean(invoice.value.can_refund_to_balance));
const canRefundAction = computed(() => hasRefundPermission.value && canRefund.value);
const refundStatusValue = computed(() => Number(invoice.value.refund_status ?? REFUND_STATUS.NONE));
const refundStatusLabel = computed(() => {
  if (refundStatusValue.value === REFUND_STATUS.FULL) return '已全额退款';
  if (refundStatusValue.value === REFUND_STATUS.PARTIAL) return '部分退款';
  return '未退款';
});
// statusConfig 语义名 → Arco Tag 色名（与 StatusTag / mobile-record-card 同一套映射）
const ARCO_TAG_COLOR: Record<string, string> = {
  success: 'green',
  warning: 'orange',
  danger: 'red',
  info: 'gray',
  primary: 'arcoblue',
  purple: 'purple',
};

const refundTagTheme = computed(() => (refundStatusValue.value === REFUND_STATUS.NONE ? 'default' : 'danger'));
// Arco 的 a-tag 用 color 而非 theme；这里把语义名映射成 Arco 色名，未命中时走默认灰底
const refundTagColor = computed(() => ARCO_TAG_COLOR[refundTagTheme.value] || undefined);
const refundRecords = computed(() => {
  const records = invoice.value.refunds;
  return Array.isArray(records) ? records : [];
});
const refundReasonOfLatest = computed(() => {
  const first = refundRecords.value[0];
  return first ? String(first.reason || '').trim() : '';
});
const hasRefundInfo = computed(() => refundStatusValue.value !== REFUND_STATUS.NONE || refundRecords.value.length > 0);

/**
 * 账单级 refund_method 取值映射：balance=余额退回、manual_mark=线下补标记（历史纯标记通道），
 * 其余（如渠道回调写入的原路退款标记）按原值展示，不能一律显示「退回余额」。
 */
function refundMethodLabel(value: unknown): string {
  const method = String(value ?? '').trim();
  if (method === 'balance') return '退回余额';
  if (method === 'manual_mark') return '线下补标记';
  return fieldValue(method);
}

// 会员等级名仍用于基础信息区块的会员等级标签（账单侧只保留身份信息，不展示折扣金额）
const memberLevelName = computed(() => {
  const snap = invoice.value.member_discount_snapshot as Record<string, unknown> | null | undefined;
  if (!snap || typeof snap !== 'object') return '';
  return String(snap.member_level_name || snap.group_name || '').trim();
});

const router = useRouter();

const orderId = computed(() => {
  const o = invoice.value.order;
  if (o && typeof o === 'object') {
    return (o as Record<string, unknown>).id;
  }
  return invoice.value.order_id;
});

const orderNo = computed(() => {
  const o = invoice.value.order;
  if (o && typeof o === 'object') {
    return String((o as Record<string, unknown>).order_no || '');
  }
  return String(invoice.value.order_no || orderId.value || '');
});

function goToOrder() {
  if (orderId.value) {
    emit('update:visible', false);
    router.push(`/admin/finance/orders/${orderId.value}`);
  }
}

function copyText(text: unknown) {
  void copyToClipboard(String(text || ''));
}

/**
 * 指标区只保留「实际支付金额」一项金额指标（优惠金额展示规范 §1.3 / §1.5）。
 * 账单只回答付了多少钱、怎么付的、关联哪张账单与哪笔支付单；账单侧不做任何金额拆分，
 * 原价与逐项优惠属于订单详情的费用明细区块，故原「账单金额」「已付金额」「优惠券减免」
 * 「会员折扣」等指标一并删除；非金额项保留创建时间。
 */
const summaryMetrics = computed<RecordDetailMetric[]>(() => [
  { label: '实际支付金额', value: formatMoney(invoice.value.paid_amount), primary: true },
  { label: '创建时间', value: formatDateTime(invoice.value.created_at) },
]);

const tabs = computed<RecordDetailTab[]>(() => [
  { value: 'basic', label: '基础信息' },
  { value: 'payments', label: '支付记录', show: payments.value.length > 0 },
  { value: 'logs', label: '操作日志', show: logs.value.length > 0 },
]);

function invoiceTitle(row: InvoiceRecord) {
  return fieldValue(
    row.product_full_path ||
      row.combined_display_name ||
      row.product_display_name ||
      row.product_spec_display ||
      row.type_label ||
      invoiceTypeLabel(row.type),
  );
}

function invoiceTypeLabel(type: unknown) {
  return INVOICE_TYPE_MAP[String(type || '')] || fieldValue(type);
}

function userName(user: unknown) {
  const record = toRecord(user);
  return fieldValue(record.nickname || record.display_name || record.email);
}

function paymentStatusLabel(payment: Record<string, unknown>) {
  return getStatusLabel(PAYMENT_STATUS_MAP, Number(payment.status));
}

function paymentTagColor(payment: Record<string, unknown>): string | undefined {
  return ARCO_TAG_COLOR[paymentStatusTheme(payment)] || undefined;
}

function paymentStatusTheme(payment: Record<string, unknown>) {
  const value = getStatusTagType(PAYMENT_STATUS_MAP, Number(payment.status));
  return value === 'info' || value === 'purple' ? 'default' : value;
}

// formatMoney/formatDateTime/fieldValue/toRecord 统一从 @/utils/format 导入（本文件此前本地重写违规，已修正）。
</script>
<style lang="less" scoped>
// embedded 模式（独立账单详情页）：撑满内容区，不出现抽屉遮罩
.invoice-detail-embedded {
  min-height: 100%;
}

.finance-detail-section {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.finance-detail-section + .finance-detail-section {
  margin-top: 20px;
}

.finance-detail-section h4 {
  position: relative;
  margin: 0;
  padding-left: 10px;
  color: var(--color-text-1);
  font-size: 16px;
  font-weight: 600;
  line-height: 22px;

  &::before {
    position: absolute;
    top: 3px;
    bottom: 3px;
    left: 0;
    width: 3px;
    background: rgb(var(--primary-6));
    border-radius: var(--border-radius-small);
    content: '';
  }
}

.detail-kv-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 10px;
}

.detail-kv-item {
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  gap: 6px;
  min-width: 0;
  padding: 10px 12px;
  background: var(--color-fill-2);
  border: 1px solid var(--color-border-2);
  border-radius: var(--border-radius-medium);

  &__label {
    color: var(--color-text-3);
    font-size: 12px;
    line-height: 1.4;
  }

  &__value {
    display: flex;
    align-items: center;
    gap: 6px;
    color: var(--color-text-1);
    font-weight: 600;
    font-size: 14px;
    line-height: 1.5;
    font-variant-numeric: tabular-nums;
    overflow-wrap: anywhere;
  }

  &--span-2 {
    grid-column: span 2;
  }

  &--span-3 {
    grid-column: 1 / -1;
  }
}

.detail-copy-wrap {
  display: flex;
  align-items: center;
  gap: 6px;
}

.detail-copy-text {
  font-family: monospace;
  font-size: 14px;
}

.finance-line-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.finance-line-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 10px 14px;
  background: var(--color-fill-2);
  border: 1px solid var(--color-border-2);
  border-radius: var(--border-radius-medium);

  span {
    color: var(--color-text-2);
    font-size: 12px;
  }

  strong {
    color: var(--color-text-1);
    font-weight: 600;
    font-size: 14px;
    font-variant-numeric: tabular-nums;
  }
}

.finance-line-item--stacked {
  flex-direction: column;
  align-items: stretch;

  /* 原文件末尾另有一份同选择器重复块（gap 5px、后写生效），合并后取实际生效值，避免两份互相覆盖 */
  gap: 5px;

  .finance-line-item__head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    margin-bottom: 2px;
  }
}

@media (max-width: 767.98px) {
  .detail-kv-grid {
    grid-template-columns: 1fr;
  }

  .detail-kv-item--span-2,
  .detail-kv-item--span-3 {
    grid-column: 1;
  }

  .detail-kv-item {
    padding: 12px 8px;
  }

  .finance-detail-section + .finance-detail-section {
    margin-top: 16px;
  }

  /* 账单行：单号与金额在窄屏上下排列，长单号允许换行 */
  .finance-line-item {
    flex-wrap: wrap;
    gap: 4px;
    padding: 12px 8px;

    > span {
      min-width: 0;
      overflow-wrap: anywhere;
    }

    strong {
      margin-left: auto;
    }
  }

  .finance-line-item--stacked {
    gap: 4px;
  }

  .finance-line-item__head {
    flex-wrap: wrap;
  }
}

.finance-line-item__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}

.finance-line-item__head strong {
  min-width: 0;
}
</style>
