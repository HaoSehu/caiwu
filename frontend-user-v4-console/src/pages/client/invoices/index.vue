<template>
  <section class="record-page" aria-labelledby="invoice-list-title">
    <h1 id="invoice-list-title">账单记录</h1>
    <data-state
      :loading="loading"
      :error="!!errorText"
      :error-text="errorText"
      :empty="!items.length"
      description="暂无账单记录"
      @retry="loadList"
    >
      <ul class="invoices">
        <li v-for="invoice in items" :key="invoice.id" class="invoice-row">
          <div>
            <strong>{{ invoice.invoiceNo }}</strong
            ><small>{{ formatDateTime(invoice.createdAt) }}</small>
          </div>
          <span>{{ invoiceStatusLabels[invoice.status] }}</span>
          <div>
            已付 {{ formatBalanceText(invoice.paidCents)
            }}<small>待付 {{ formatBalanceText(amountDueCents(invoice)) }}</small>
          </div>
          <nav aria-label="账单操作">
            <router-link :to="{ name: 'ClientInvoiceDetail', params: { id: invoice.id } }">查看</router-link>
            <router-link
              v-if="amountDueCents(invoice) > 0"
              :to="{ name: 'ClientInvoicePay', params: { id: invoice.id } }"
              >去支付</router-link
            >
          </nav>
        </li>
      </ul>
    </data-state>
    <t-pagination
      v-if="total > pageSize"
      :current="page"
      :total="total"
      :page-size="pageSize"
      :page-size-options="[]"
      @current-change="setPage"
    />
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';

import { formatBalanceText } from '@/domains/finance/balance';
import { amountDueCents, invoiceStatusLabels } from '@/domains/finance/invoice';
import { useInvoiceList } from '@/domains/finance/useInvoices';
import { formatDateTime } from '@/utils/format';

const { items, page, pageSize, total, loading, errorText, loadList, setPage } = useInvoiceList();
</script>
<style scoped>
.invoices {
  padding: 0;
  margin: 0;
  list-style: none;
}

.invoice-row {
  display: grid;
  grid-template-columns: minmax(12rem, 2fr) 1fr minmax(10rem, 1fr) auto;
  align-items: center;
  gap: 1rem;
  padding: 1rem 0;
  border-bottom: 1px solid var(--td-component-border);
  overflow-wrap: anywhere;
  font-variant-numeric: tabular-nums;
}

small {
  display: block;
  margin-top: 0.25rem;
  color: var(--td-text-color-secondary);
}

nav {
  display: flex;
  gap: 1rem;
}

@media (max-width: 720px) {
  .invoice-row {
    grid-template-columns: minmax(0, 1fr) auto;
  }
}
</style>
