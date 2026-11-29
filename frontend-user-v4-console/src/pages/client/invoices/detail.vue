<template>
  <section class="invoice" aria-labelledby="invoice-title">
    <router-link :to="{ name: 'ClientInvoices' }">返回账单列表</router-link>
    <h1 id="invoice-title">{{ isPaymentPage ? '账单支付' : '账单详情' }}</h1>
    <p v-if="loading" role="status">正在读取账单…</p>
    <div v-else-if="errorText" role="alert">
      {{ errorText }} <t-button variant="text" @click="loadDetail">重试</t-button>
    </div>
    <template v-else-if="detail">
      <header>
        <strong>{{ detail.invoiceNo }}</strong
        ><t-tag variant="light">{{ invoiceStatusLabels[detail.status] }}</t-tag>
      </header>
      <dl>
        <dt>应付金额</dt>
        <dd>{{ formatBalanceText(detail.payableCents) }}</dd>
        <dt>已付金额</dt>
        <dd>{{ formatBalanceText(detail.paidCents) }}</dd>
        <dt>待付金额</dt>
        <dd>
          <strong>{{ formatBalanceText(amountDueCents(detail)) }}</strong>
        </dd>
        <template v-if="detail.refundCents"
          ><dt>已退金额</dt>
          <dd>{{ formatBalanceText(detail.refundCents) }}</dd></template
        >
        <template v-if="detail.orderId"
          ><dt>关联订单</dt>
          <dd>{{ detail.orderId }}</dd></template
        >
        <dt>创建时间</dt>
        <dd>{{ formatDateTime(detail.createdAt) }}</dd>
        <template v-if="detail.dueAt"
          ><dt>到期时间</dt>
          <dd>{{ formatDateTime(detail.dueAt) }}</dd></template
        >
        <template v-if="detail.paidAt"
          ><dt>支付时间</dt>
          <dd>{{ formatDateTime(detail.paidAt) }}</dd></template
        >
        <template v-if="isPaymentPage"
          ><dt>可用余额</dt>
          <dd>{{ balanceText }}</dd></template
        >
      </dl>
      <p v-if="paymentHint && isPaymentPage" role="status">{{ paymentHint }}</p>
      <t-space v-if="isPaymentPage">
        <t-button
          v-if="amountDueCents(detail) > 0"
          theme="primary"
          :disabled="!canPay"
          :loading="paying"
          @click="openConfirmation"
          >余额支付</t-button
        >
        <t-button variant="outline" :disabled="paying" @click="loadDetail">刷新</t-button>
      </t-space>
      <router-link v-else-if="amountDueCents(detail) > 0" :to="{ name: 'ClientInvoicePay', params: { id: detail.id } }"
        >去支付</router-link
      >
    </template>
    <t-dialog
      v-model:visible="confirmationVisible"
      header="确认支付"
      :confirm-btn="{ content: '确认支付', disabled: !canPay }"
      cancel-btn="取消"
      @confirm="confirmPayment"
    >
      本次从可用余额扣款 <strong>{{ confirmAmountText }}</strong
      >。
    </t-dialog>
  </section>
</template>
<script setup lang="ts">
import { formatBalanceText } from '@/domains/finance/balance';
import { amountDueCents, invoiceStatusLabels } from '@/domains/finance/invoice';
import { useInvoiceDetail } from '@/domains/finance/useInvoices';
import { formatDateTime } from '@/utils/format';

const {
  detail,
  loading,
  errorText,
  isPaymentPage,
  canPay,
  paying,
  balanceText,
  paymentHint,
  confirmationVisible,
  confirmAmountText,
  loadDetail,
  openConfirmation,
  confirmPayment,
} = useInvoiceDetail();
</script>
<style scoped>
.invoice {
  max-width: 44rem;
  color: var(--td-text-color-primary);
}

header {
  display: flex;
  gap: 1rem;
  align-items: center;
  flex-wrap: wrap;
  overflow-wrap: anywhere;
}

dl {
  display: grid;
  grid-template-columns: auto minmax(0, 1fr);
  gap: 0.8rem 1rem;
  padding-block: 1rem;
  border-block: 1px solid var(--td-component-border);
}

dt {
  color: var(--td-text-color-secondary);
}

dd {
  margin: 0;
  text-align: right;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}
</style>
