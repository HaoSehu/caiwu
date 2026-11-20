<template>
  <section class="console-panel-section">
    <t-card title="财务日志" :bordered="false">
      <template #actions>
        <t-button :loading="financeState.loading" @click="loadFinanceLogs">刷新</t-button>
      </template>

      <t-alert v-if="financeState.error" theme="warning" class="console-inline-alert">{{
        financeState.error
      }}</t-alert>

      <!-- 汇总来自服务端：整个服务口径（不是本页合计），未加载/失败时显示 -- 而不是 ¥0.00 -->
      <div class="log-summary finance-summary">
        <span>共 {{ financeState.total ?? '--' }} 条</span>
        <span>收入 {{ formatBalanceText(financeState.summary.incomeCents) }}</span>
        <span>支出 {{ formatBalanceText(financeState.summary.expenseCents) }}</span>
        <span>退款 {{ formatBalanceText(financeState.summary.refundCents) }}</span>
      </div>
      <div class="console-table-scroll" :data-mobile-view="isMobile ? 'scroll' : undefined">
        <t-table
          row-key="id"
          :data="financeState.list"
          :columns="financeColumns"
          :loading="financeState.loading"
          :pagination="null"
          size="small"
        >
          <template #createdAt="{ row }">{{ formatDateTime(row.createdAt) }}</template>
          <!-- 账单类型列沿用「标签 + 次级单号」两段式；后端新事件类型没有中文名时退化成原始类型 -->
          <template #event_type="{ row }">
            <div class="finance-type-cell">
              <t-tag size="small" :theme="resolveFinanceTagTheme(row)" variant="light">
                {{ resolveFinanceBusinessLabel(row) }}
              </t-tag>
              <span>{{ row.entryNo }}</span>
            </div>
          </template>
          <template #amount="{ row }">
            <span
              class="finance-amount"
              :class="{ 'is-income': row.changeCents > 0, 'is-outcome': row.changeCents < 0 }"
            >
              {{ amountText(row.changeCents) }}
            </span>
          </template>
          <template #summary="{ row }">{{ row.remark || '--' }}</template>
          <template #invoice_no="{ row }">{{ row.invoiceNo || '--' }}</template>
          <template #empty>
            <t-empty :description="financeState.total > 0 ? '未找到匹配结果' : '暂无财务日志'" />
          </template>
        </t-table>
      </div>
      <div v-if="financeState.total > 0" class="console-pagination">
        <t-pagination
          v-model="financeState.page"
          v-model:page-size="financeState.page_size"
          :total="financeState.total"
          :page-size-options="[10, 20, 50]"
          show-total
          @change="loadFinanceLogs"
          @page-size-change="handleFinancePageSizeChange"
        />
      </div>
    </t-card>
  </section>
</template>
<script setup lang="ts">
import { useDeviceLayout } from '@/composables/useDeviceLayout';
import { formatBalanceText } from '@/domains/finance/balance';
import { formatServiceLedgerAmount } from '@/domains/finance/serviceLedger';
import { formatDateTime } from '@/utils/format';

import {
  financeColumns,
  resolveFinanceBusinessLabel,
  resolveFinanceTagTheme,
} from '../../composables/useConsoleTables';
import { useServiceConsoleContext } from '../context';

const { isMobile } = useDeviceLayout();
const { financeState, loadFinanceLogs, handleFinancePageSizeChange } = useServiceConsoleContext();

/** 入账带 +、出账带 -，负号在 ¥ 之前（docs/DESIGN.md §6）。 */
const amountText = formatServiceLedgerAmount;
</script>
