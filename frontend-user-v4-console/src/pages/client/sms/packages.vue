<template>
  <section class="sms-packages">
    <header class="sms-packages__head">
      <div>
        <h1 class="sms-packages__title">短信资源包</h1>
        <p class="sms-packages__desc">资源包按「条数 × 有效期」售卖，先到期的先扣。余额不足时按量计费（需先开启）。</p>
      </div>
      <t-button variant="outline" @click="router.push('/client/sms')">返回概览</t-button>
    </header>

    <!-- 货架 -->
    <section class="sms-section">
      <h2 class="sms-section__title">可购买</h2>
      <data-state
        :loading="catalogLoading"
        :error="!catalogLoading && Boolean(catalogError)"
        :error-text="catalogError"
        :empty="!catalogLoading && !catalogError && catalog.length === 0"
        description="暂无可购买的资源包"
        @retry="loadCatalog"
      >
        <ul class="sms-sku-grid">
          <li v-for="sku in catalog" :key="sku.id" class="sms-sku" :class="{ 'is-selected': selectedSkuId === sku.id }">
            <button type="button" class="sms-sku__body" :disabled="!sku.purchasable" @click="selectSku(sku)">
              <strong class="sms-sku__name">{{ sku.name }}</strong>
              <span class="sms-sku__count">{{ sku.count.toLocaleString() }} 条</span>
              <span class="sms-sku__valid">有效期 {{ sku.valid_days }} 天</span>
              <span class="sms-sku__price">{{ sku.price }}</span>
              <span v-if="!sku.purchasable" class="sms-sku__unavailable">暂不可购买</span>
            </button>
            <p v-if="sku.description" class="sms-sku__desc">{{ sku.description }}</p>
          </li>
        </ul>
      </data-state>
    </section>

    <!-- 购买栏 -->
    <section v-if="selectedSku" class="sms-checkout">
      <div class="sms-checkout__summary">
        <span>{{ selectedSku.name }} × {{ quantity }}</span>
        <strong>{{ totalAmount }}</strong>
      </div>
      <div class="sms-checkout__actions">
        <t-input-number v-model="quantity" :min="1" :max="10" theme="normal" label="份数" />
        <t-button theme="primary" :loading="submitting" :disabled="!selectedSku?.purchasable" @click="submitOrder">
          {{ selectedSku?.purchasable ? '创建账单并支付' : '暂不可购买' }}
        </t-button>
      </div>
      <p class="sms-hint">创建后跳到账单支付页；同一资源包存在待支付账单时会直接复用，不会重复建单。</p>
    </section>

    <div class="sms-tabs">
      <button
        v-for="tab in tabs"
        :key="tab.key"
        type="button"
        class="sms-tabs__item"
        :class="{ 'is-active': activeTab === tab.key }"
        @click="switchTab(tab.key)"
      >
        {{ tab.label }}
      </button>
    </div>

    <!-- 我的资源包 -->
    <section v-if="activeTab === 'packs'" class="sms-section">
      <data-state
        :loading="packsLoading"
        :error="!packsLoading && Boolean(packsError)"
        :error-text="packsError"
        :empty="!packsLoading && !packsError && packs.length === 0"
        description="暂无资源包"
        @retry="() => loadPacks()"
      >
        <table class="sms-table" aria-label="我的资源包">
          <thead>
            <tr>
              <th scope="col">资源包号</th>
              <th scope="col">名称</th>
              <th scope="col">剩余 / 总数</th>
              <th scope="col">来源</th>
              <th scope="col">到期时间</th>
              <th scope="col">状态</th>
              <th scope="col">操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="pack in packs" :key="pack.id">
              <td class="sms-code">{{ pack.package_no }}</td>
              <td>{{ pack.name }}</td>
              <td>{{ pack.remaining_count }} / {{ pack.total_count }}</td>
              <td>{{ sourceLabel(pack.source) }}</td>
              <td>{{ pack.expires_at || '长期有效' }}</td>
              <td>
                <t-tag :theme="pack.usable ? 'success' : 'default'" variant="light" size="small">
                  {{ pack.usable ? '可用' : statusLabel(pack.status) }}
                </t-tag>
              </td>
              <td>
                <t-button variant="text" size="small" @click="openTransactions(pack)">明细</t-button>
              </td>
            </tr>
          </tbody>
        </table>
      </data-state>
    </section>

    <!-- 流水 -->
    <section v-else-if="activeTab === 'transactions'" class="sms-section">
      <div class="sms-section__head">
        <h2 class="sms-section__title">流水{{ activePack ? ` · ${activePack.package_no}` : '' }}</h2>
        <t-button v-if="transactions.length > 0" variant="text" size="small" @click="loadTransactions(1)">
          刷新
        </t-button>
      </div>
      <data-state
        :loading="transactionsLoading"
        :error="!transactionsLoading && Boolean(transactionsError)"
        :error-text="transactionsError"
        :empty="!transactionsLoading && !transactionsError && transactions.length === 0"
        description="暂无流水"
        @retry="() => loadTransactions(1)"
      >
        <table class="sms-table" aria-label="资源包流水">
          <thead>
            <tr>
              <th scope="col">时间</th>
              <th scope="col">类型</th>
              <th scope="col">变动</th>
              <th scope="col">变动后</th>
              <th scope="col">备注</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="tx in transactions" :key="tx.id">
              <td>{{ tx.created_at || '--' }}</td>
              <td>{{ tx.type_label }}</td>
              <td :class="tx.delta_count >= 0 ? 'is-plus' : 'is-minus'">
                {{ tx.delta_count >= 0 ? '+' : '' }}{{ tx.delta_count }}
              </td>
              <td>{{ tx.count_after }}</td>
              <td>{{ tx.remark || '--' }}</td>
            </tr>
          </tbody>
        </table>
        <div class="sms-pager">
          <t-button
            variant="outline"
            size="small"
            :disabled="transactionsPage <= 1"
            @click="loadTransactions(transactionsPage - 1)"
          >
            上一页
          </t-button>
          <span>第 {{ transactionsPage }} 页</span>
          <t-button
            variant="outline"
            size="small"
            :disabled="transactions.length < 20"
            @click="loadTransactions(transactionsPage + 1)"
          >
            下一页
          </t-button>
        </div>
      </data-state>
    </section>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';

import smsApi from '@/api/domains/sms';
import { useSmsCenter } from '@/domains/sms/useSmsCenter';
import type { SmsPackageCatalogRecord, SmsPackTransactionRecord, SmsResourcePackRecord } from '@/types/sms';

const router = useRouter();
const { catalog, catalogLoading, catalogError, loadCatalog, packs, packsLoading, packsError, loadPacks } =
  useSmsCenter();

const tabs = [
  { key: 'packs', label: '我的资源包' },
  { key: 'transactions', label: '消耗明细' },
] as const;

const activeTab = ref<'packs' | 'transactions'>('packs');
const selectedSkuId = ref<number | null>(null);
const quantity = ref(1);
const submitting = ref(false);

const selectedSku = computed<SmsPackageCatalogRecord | null>(
  () => catalog.value.find((sku) => sku.id === selectedSkuId.value) ?? null,
);

const totalAmount = computed(() => {
  const sku = selectedSku.value;

  if (!sku) return '¥0.00';

  return `¥${(Number(sku.price) * quantity.value).toFixed(2)}`;
});

const activePack = ref<SmsResourcePackRecord | null>(null);
const transactions = ref<SmsPackTransactionRecord[]>([]);
const transactionsLoading = ref(false);
const transactionsError = ref('');
const transactionsPage = ref(1);

function selectSku(sku: SmsPackageCatalogRecord): void {
  // 未配价的货架项不可选：后端会拒，前端不应把用户送进下单流程
  if (!sku.purchasable) return;

  selectedSkuId.value = sku.id;
  quantity.value = 1;
}

async function submitOrder(): Promise<void> {
  const sku = selectedSku.value;

  if (!sku) return;

  if (!sku.purchasable) {
    MessagePlugin.warning('该资源包暂未开放购买');
    return;
  }

  submitting.value = true;
  try {
    const res = await smsApi.createPackageOrder({ sku_id: sku.id, quantity: quantity.value });
    const payload = res.data;

    MessagePlugin.success(res.message || '账单已创建');
    // 直接进既有账单支付页：短信模块不自建收银台，优惠券/会员折扣/混合支付全部复用
    if (payload?.invoice_id) {
      void router.push(`/client/invoices/${payload.invoice_id}/pay`);
    }
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '创建账单失败'));
  } finally {
    submitting.value = false;
  }
}

function switchTab(tab: 'packs' | 'transactions'): void {
  activeTab.value = tab;

  if (tab === 'packs') {
    void loadPacks();
  }
}

async function openTransactions(pack: SmsResourcePackRecord): Promise<void> {
  activePack.value = pack;
  activeTab.value = 'transactions';
  await loadTransactions(1);
}

async function loadTransactions(page: number): Promise<void> {
  const pack = activePack.value;

  if (!pack) return;

  transactionsPage.value = page;
  transactionsLoading.value = true;
  transactionsError.value = '';
  try {
    const res = await smsApi.packageTransactions(pack.id, { page });
    transactions.value = Array.isArray(res.data?.list) ? (res.data.list as SmsPackTransactionRecord[]) : [];
  } catch (error) {
    transactionsError.value = String((error as Error)?.message || '加载流水失败');
    transactions.value = [];
  } finally {
    transactionsLoading.value = false;
  }
}

function sourceLabel(source: string): string {
  if (source === 'purchase') return '购买';
  if (source === 'admin_grant') return '后台发放';
  if (source === 'compensation') return '补偿';

  return source || '--';
}

function statusLabel(status: string): string {
  if (status === 'expired') return '已过期';
  if (status === 'depleted') return '已用完';

  return '不可用';
}

onMounted(() => {
  void loadCatalog();
  void loadPacks();
});
</script>
<style scoped lang="less">
.sms-packages {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
}

.sms-packages__head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--td-comp-margin-l);
}

.sms-packages__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-packages__desc {
  margin: var(--td-comp-margin-xxs) 0 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-section {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-m);
}

.sms-section__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.sms-section__title {
  margin: 0;
  font-size: var(--td-font-size-body-medium);
  font-weight: 600;
}

.sms-sku-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(12.5rem, 1fr));
  gap: var(--td-comp-margin-m);
  margin: 0;
  padding: 0;
  list-style: none;
}

.sms-sku {
  border: thin solid var(--td-component-stroke);
  border-radius: var(--td-radius-small);
  transition: border-color 0.15s ease;

  &.is-selected {
    border-color: var(--td-brand-color);
  }
}

.sms-sku__body {
  display: flex;
  width: 100%;
  padding: var(--td-comp-margin-l);
  flex-direction: column;
  gap: var(--td-comp-margin-xxs);
  align-items: flex-start;
  border: 0;
  background: transparent;
  cursor: pointer;
  text-align: left;
}

.sms-sku__name {
  font-size: var(--td-font-size-body-medium);
  font-weight: 600;
}

.sms-sku__count {
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}

.sms-sku__valid,
.sms-sku__desc {
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

.sms-sku__price {
  margin-top: 0.25rem;
  color: var(--td-brand-color);
  font-size: var(--td-font-size-body-large);
  font-weight: 600;
}

.sms-sku__desc {
  margin: 0;
  padding: 0 var(--td-comp-margin-l) var(--td-comp-margin-m);
  line-height: 1.5;
}

.sms-sku__unavailable {
  color: var(--td-warning-color);
  font-size: var(--td-font-size-body-small);
}

.sms-sku__body:disabled {
  cursor: not-allowed;
  opacity: 0.7;
}

.sms-checkout {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--td-comp-margin-m);
  padding: var(--td-comp-margin-m) var(--td-comp-margin-l);
  border: thin solid var(--td-component-stroke);
  border-radius: var(--td-radius-small);
}

.sms-checkout__summary {
  display: flex;
  flex: 1;
  align-items: baseline;
  gap: var(--td-comp-margin-m);

  strong {
    color: var(--td-brand-color);
    font-size: var(--td-font-size-title-large);
    font-variant-numeric: tabular-nums;
  }
}

.sms-checkout__actions {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-m);
}

.sms-hint {
  flex-basis: 100%;
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

.sms-tabs {
  display: flex;
  gap: var(--td-comp-margin-xs);
  border-bottom: thin solid var(--td-component-stroke);
}

.sms-tabs__item {
  padding: var(--td-comp-margin-s) var(--td-comp-margin-m);
  border: 0;
  border-bottom: 0.125rem solid transparent;
  background: transparent;
  color: var(--td-text-color-secondary);
  cursor: pointer;
  font-size: var(--td-font-size-body-small);

  &.is-active {
    border-bottom-color: var(--td-brand-color);
    color: var(--td-text-color-primary);
    font-weight: 600;
  }
}

.sms-table {
  width: 100%;
  border-collapse: collapse;
  font-size: var(--td-font-size-body-small);

  th,
  td {
    padding: var(--td-comp-margin-s) var(--td-comp-margin-s);
    border-bottom: thin solid var(--td-component-stroke);
    text-align: left;
  }

  th {
    color: var(--td-text-color-secondary);
    font-weight: 500;
  }

  td {
    font-variant-numeric: tabular-nums;
  }

  .is-plus {
    color: var(--td-success-color);
  }

  .is-minus {
    color: var(--td-text-color-secondary);
  }
}

.sms-code {
  font-family: var(--td-font-family-monospace, monospace);
  font-size: var(--td-font-size-body-small);
}

.sms-pager {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-m);
  justify-content: flex-end;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

@media (max-width: @screen-lg-rem) {
  .sms-sku-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .sms-checkout {
    align-items: stretch;
    flex-direction: column;
  }

  .sms-table {
    display: block;
    overflow-x: auto;
    white-space: nowrap;
  }
}
</style>
