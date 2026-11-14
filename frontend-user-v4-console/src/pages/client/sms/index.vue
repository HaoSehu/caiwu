<template>
  <section class="sms-center">
    <header class="sms-center__head">
      <div>
        <h1 class="sms-center__title">短信服务</h1>
        <p class="sms-center__desc">按条计费，先扣资源包、不足部分从余额扣。平台通知短信走另一套通道，不在此处计费。</p>
      </div>
      <div class="sms-center__actions">
        <t-button variant="outline" @click="router.push('/client/sms/packages')">我的资源包</t-button>
        <!-- 购买在官网完成（选包 + 份数 + 建单一步到位），控制台只做管理与查看 -->
        <t-button theme="primary" @click="goPurchase">购买资源包</t-button>
      </div>
    </header>

    <data-state
      :loading="overviewLoading"
      :error="!overviewLoading && Boolean(overviewError)"
      :error-text="overviewError"
      :empty="!overviewLoading && !overviewError && !overview"
      description="暂无短信数据"
      @retry="loadOverview"
    >
      <template v-if="overview">
        <!-- 指标行：本模块数据密度高，用平面数字行而非卡片堆叠 -->
        <dl class="sms-metrics">
          <div v-for="item in metricItems" :key="item.label" class="sms-metrics__item">
            <dt>{{ item.label }}</dt>
            <dd :class="item.tone">{{ item.value }}</dd>
          </div>
        </dl>

        <div class="sms-columns">
          <section class="sms-block">
            <h2 class="sms-block__title">本月趋势</h2>
            <table class="sms-table" aria-label="本月发送趋势">
              <thead>
                <tr>
                  <th scope="col">日期</th>
                  <th scope="col">发送</th>
                  <th scope="col">成功</th>
                  <th scope="col">失败</th>
                  <th scope="col">拦截</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="row in recentTrend" :key="row.date">
                  <td>{{ row.date.slice(5) }}</td>
                  <td>{{ row.sent }}</td>
                  <td>{{ row.success }}</td>
                  <td>{{ row.failed }}</td>
                  <td>{{ row.blocked }}</td>
                </tr>
                <tr v-if="recentTrend.length === 0">
                  <td colspan="5" class="sms-table__empty">暂无趋势数据</td>
                </tr>
              </tbody>
            </table>
          </section>

          <section class="sms-block">
            <h2 class="sms-block__title">资源包剩余</h2>
            <dl class="sms-kv">
              <div>
                <dt>可用条数</dt>
                <dd>{{ packages.available_remaining ?? 0 }}</dd>
              </div>
              <div>
                <dt>7 天内到期</dt>
                <dd>{{ packages.expiring_7d_remaining ?? packages.expiring_remaining ?? 0 }}</dd>
              </div>
              <div>
                <dt>生效中资源包</dt>
                <dd>{{ packages.active_pack_count ?? 0 }}</dd>
              </div>
              <div>
                <dt>已过期余量</dt>
                <dd>{{ packages.expired_remaining ?? 0 }}</dd>
              </div>
            </dl>
            <p class="sms-hint">
              按量单价 {{ formatCents(overview.account.unit_price_cents) }}/条； 按量计费{{
                overview.account.payg_enabled ? '已开启' : '未开启'
              }}； 账户余额 {{ formatCents(overview.account.balance_cents) }}。
            </p>
          </section>
        </div>

        <section class="sms-block">
          <h2 class="sms-block__title">本月按量计费</h2>
          <dl class="sms-kv sms-kv--inline">
            <div>
              <dt>按量条数</dt>
              <dd>{{ metered.month_count ?? 0 }}</dd>
            </div>
            <div>
              <dt>按量金额</dt>
              <dd>{{ metered.month_amount ?? '0.00' }}</dd>
            </div>
          </dl>
          <p class="sms-hint">资源包不足时超出部分按量从余额扣费；被防刷拦截或额度不足未发出的号码不计费。</p>
        </section>

        <section class="sms-block">
          <div class="sms-block__head">
            <h2 class="sms-block__title">最近发送</h2>
            <t-button variant="text" size="small" @click="router.push('/client/sms/messages')"> 查看全部 </t-button>
          </div>
          <table class="sms-table" aria-label="最近发送记录">
            <thead>
              <tr>
                <th scope="col">发送时间</th>
                <th scope="col">签名</th>
                <th scope="col">条数</th>
                <th scope="col">计费条数</th>
                <th scope="col">状态</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="row in overview.recent" :key="row.message_id">
                <td>{{ row.created_at || '--' }}</td>
                <td>{{ row.signature_name || '--' }}</td>
                <td>{{ row.total }}</td>
                <td>{{ row.billable_count }}</td>
                <td>
                  <t-tag :theme="messageStatusTheme(row.status)" variant="light" size="small">
                    {{ row.status_label }}
                  </t-tag>
                </td>
              </tr>
              <tr v-if="overview.recent.length === 0">
                <td colspan="5" class="sms-table__empty">暂无发送记录</td>
              </tr>
            </tbody>
          </table>
        </section>
      </template>
    </data-state>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { computed, onMounted } from 'vue';
import { useRouter } from 'vue-router';

import { formatCents, formatRate, useSmsCenter } from '@/domains/sms/useSmsCenter';
import { buildPublicSiteUrl } from '@/utils/publicSite';

const router = useRouter();
const { overview, overviewLoading, overviewError, loadOverview } = useSmsCenter();

function goPurchase(): void {
  window.location.assign(buildPublicSiteUrl('/products/sms'));
}

const packages = computed(() => overview.value?.packages ?? {});
const metered = computed(() => overview.value?.metered ?? {});
const recentTrend = computed(() => (overview.value?.trend ?? []).slice(-7));

const metricItems = computed(() => {
  const summary = overview.value?.summary;

  if (!summary) return [];

  return [
    { label: '本月发送', value: String(summary.sent), tone: '' },
    { label: '成功率', value: formatRate(summary.success_rate), tone: 'is-good' },
    { label: '拦截率', value: formatRate(summary.block_rate), tone: summary.block_rate > 0.1 ? 'is-warn' : '' },
    { label: '计费条数', value: String(summary.billable), tone: '' },
  ];
});

function messageStatusTheme(status: string): 'success' | 'warning' | 'danger' | 'default' {
  if (status === 'success') return 'success';
  if (status === 'partial') return 'warning';
  if (status === 'failed') return 'danger';
  if (status === 'blocked') return 'warning';

  return 'default';
}

onMounted(() => {
  void loadOverview();
});
</script>
<style scoped lang="less">
.sms-center {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
}

.sms-center__head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--td-comp-margin-l);
}

.sms-center__actions {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  gap: var(--td-comp-margin-s);
}

.sms-center__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-center__desc {
  margin: var(--td-comp-margin-xxs) 0 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-metrics {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: var(--td-comp-margin-xxs);
  margin: 0;
  padding: var(--td-comp-margin-l) 0;
  border-top: thin solid var(--td-component-stroke);
  border-bottom: thin solid var(--td-component-stroke);
  background: var(--td-component-stroke);
}

.sms-metrics__item {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-xxs);
  padding: 0 var(--td-comp-margin-l);
  background: var(--td-bg-color-container);

  dt {
    color: var(--td-text-color-secondary);
    font-size: var(--td-font-size-body-small);
  }

  dd {
    margin: 0;
    font-size: var(--td-font-size-title-large);
    font-weight: 600;
    font-variant-numeric: tabular-nums;
  }

  .is-good {
    color: var(--td-success-color);
  }

  .is-warn {
    color: var(--td-warning-color);
  }
}

.sms-columns {
  display: grid;
  grid-template-columns: minmax(0, 1.4fr) minmax(0, 1fr);
  gap: var(--td-comp-margin-l);
}

.sms-block {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-s);
}

.sms-block__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.sms-block__title {
  margin: 0;
  font-size: var(--td-font-size-body-medium);
  font-weight: 600;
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
}

.sms-table__empty {
  color: var(--td-text-color-placeholder);
  text-align: center;
}

.sms-kv {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: var(--td-comp-margin-m) var(--td-comp-margin-l);
  margin: 0;

  div {
    display: flex;
    flex-direction: column;
    gap: var(--td-comp-margin-xs);
  }

  dt {
    color: var(--td-text-color-secondary);
    font-size: var(--td-font-size-body-small);
  }

  dd {
    margin: 0;
    font-size: var(--td-font-size-title-large);
    font-weight: 600;
    font-variant-numeric: tabular-nums;
  }
}

.sms-kv--inline {
  grid-template-columns: repeat(2, minmax(0, 13.75rem));
}

.sms-hint {
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

@media (max-width: @screen-lg-rem) {
  .sms-metrics {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    row-gap: var(--td-comp-margin-l);
  }

  .sms-columns {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
