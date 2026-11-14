<template>
  <section class="sms-packages">
    <header class="sms-packages__head">
      <div>
        <h1 class="sms-packages__title">我的短信资源包</h1>
        <!-- 购买动作只在官网做（官网已提供选包 + 份数 + 直接建单）：
             控制台再摆一套选购等于让用户在两个页面里选两次。 -->
        <p class="sms-packages__desc">
          查看已购资源包的余量与消耗明细。购买或续购请到官网「短信服务」，支付完成后资源包自动发放到本页。
        </p>
      </div>
      <div class="sms-packages__actions">
        <t-button variant="outline" @click="router.push('/client/sms')">返回概览</t-button>
        <t-button theme="primary" @click="goPurchase">去官网购买</t-button>
      </div>
    </header>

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
import { onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';

import smsApi from '@/api/domains/sms';
import { useSmsCenter } from '@/domains/sms/useSmsCenter';
import type { SmsPackTransactionRecord, SmsResourcePackRecord } from '@/types/sms';
import { buildPublicSiteUrl } from '@/utils/publicSite';

const router = useRouter();
const { packs, packsLoading, packsError, loadPacks } = useSmsCenter();

const tabs = [
  { key: 'packs', label: '我的资源包' },
  { key: 'transactions', label: '消耗明细' },
] as const;

const activeTab = ref<'packs' | 'transactions'>('packs');

const activePack = ref<SmsResourcePackRecord | null>(null);
const transactions = ref<SmsPackTransactionRecord[]>([]);
const transactionsLoading = ref(false);
const transactionsError = ref('');
const transactionsPage = ref(1);

// 购买入口统一收到官网：控制台不再重复一遍「选包 + 份数 + 建单」
function goPurchase(): void {
  window.location.assign(buildPublicSiteUrl('/products/sms'));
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

.sms-packages__actions {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-s);
  flex-shrink: 0;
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
  .sms-packages__head {
    flex-direction: column;
  }

  .sms-table {
    display: block;
    overflow-x: auto;
    white-space: nowrap;
  }
}
</style>
