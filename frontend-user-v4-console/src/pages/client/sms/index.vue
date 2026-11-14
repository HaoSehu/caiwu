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
      :loading="overviewLoading && !overview"
      :error="!overviewLoading && Boolean(overviewError)"
      :error-text="overviewError"
      :empty="!overviewLoading && !overviewError && !overview"
      description="暂无短信数据"
      @retry="reload"
    >
      <template v-if="overview">
        <div class="sms-columns">
          <div class="sms-columns__main">
            <!-- 汇总：本月口径。指标行的竖线由格子右边框画出，不再用「容器底色 + gap」造线 -->
            <section class="sms-block">
              <div class="sms-block__head">
                <h2 class="sms-block__title">汇总数据</h2>
                <span class="sms-block__meta">本月</span>
              </div>
              <dl class="sms-metrics">
                <div v-for="item in metricItems" :key="item.label" class="sms-metrics__item">
                  <dt>{{ item.label }}</dt>
                  <dd :class="item.tone">
                    {{ item.value }}<span v-if="item.unit" class="sms-metrics__unit">{{ item.unit }}</span>
                  </dd>
                </div>
              </dl>
            </section>

            <section class="sms-block">
              <div class="sms-block__head">
                <h2 class="sms-block__title">趋势数据</h2>
                <div class="sms-range" role="group" aria-label="趋势时间范围">
                  <t-tag
                    v-for="option in trendRangeOptions"
                    :key="option.value"
                    :theme="trendDays === option.value ? 'primary' : 'default'"
                    variant="light"
                    role="button"
                    tabindex="0"
                    :aria-pressed="trendDays === option.value"
                    @click="selectTrendRange(option.value)"
                    @keydown.enter.prevent="selectTrendRange(option.value)"
                    @keydown.space.prevent="selectTrendRange(option.value)"
                  >
                    {{ option.label }}
                  </t-tag>
                </div>
              </div>
              <t-loading :loading="rangeLoading" size="small">
                <sms-trend-chart :points="trendPoints" />
              </t-loading>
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
                    <th scope="col" class="is-num">条数</th>
                    <th scope="col" class="is-num">计费条数</th>
                    <th scope="col" class="is-num">扣费</th>
                    <th scope="col">状态</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="row in recentRows" :key="row.message_id">
                    <td>{{ row.created_at || '--' }}</td>
                    <td>{{ row.signature_name || '--' }}</td>
                    <td class="is-num">{{ row.total }}</td>
                    <td class="is-num">{{ row.billable_count }}</td>
                    <td class="is-num">{{ row.balance_cost ? `¥${row.balance_cost}` : '--' }}</td>
                    <td>
                      <t-tag :theme="messageStatusTheme(row.status)" variant="light" size="small">
                        {{ row.status_label }}
                      </t-tag>
                    </td>
                  </tr>
                  <tr v-if="recentRows.length === 0">
                    <td colspan="6" class="sms-table__empty">
                      还没有发送记录，<t-button
                        variant="text"
                        theme="primary"
                        size="small"
                        @click="router.push('/client/sms/send')"
                        >去在线发送</t-button
                      >
                    </td>
                  </tr>
                </tbody>
              </table>
            </section>
          </div>

          <aside class="sms-columns__side">
            <section class="sms-block">
              <div class="sms-block__head">
                <h2 class="sms-block__title">资源包剩余</h2>
                <t-tag :theme="availableRemaining > 0 ? 'success' : 'default'" variant="light" size="small">
                  {{ availableRemaining > 0 ? `${activePackCount} 个生效中` : '无可用资源包' }}
                </t-tag>
              </div>
              <p class="sms-figure">
                <span class="sms-figure__value">{{ availableRemaining }}</span>
                <span class="sms-figure__unit">条可用</span>
              </p>
              <dl class="sms-spec">
                <div>
                  <dt>7 天内到期</dt>
                  <dd>{{ packages.expiring_7d_remaining ?? packages.expiring_remaining ?? 0 }} 条</dd>
                </div>
                <div>
                  <dt>生效中资源包</dt>
                  <dd>{{ activePackCount }} 个</dd>
                </div>
                <div>
                  <dt>已失效余量</dt>
                  <dd>{{ packages.expired_remaining ?? 0 }} 条</dd>
                </div>
              </dl>
              <div class="sms-block__actions">
                <t-button variant="outline" size="small" @click="router.push('/client/sms/packages')">
                  查看资源包
                </t-button>
                <t-button theme="primary" size="small" @click="goPurchase">订购资源包</t-button>
              </div>
            </section>

            <section class="sms-block">
              <div class="sms-block__head">
                <h2 class="sms-block__title">按量计费</h2>
                <t-tag :theme="account.payg_enabled ? 'success' : 'default'" variant="light" size="small">
                  {{ account.payg_enabled ? '已开启' : '未开启' }}
                </t-tag>
              </div>
              <dl class="sms-spec">
                <div>
                  <dt>按量单价</dt>
                  <dd>{{ formatCents(account.unit_price_cents) }}/条</dd>
                </div>
                <div>
                  <dt>本月按量条数</dt>
                  <dd>{{ metered.month_count ?? 0 }} 条</dd>
                </div>
                <div>
                  <dt>本月按量金额</dt>
                  <dd>{{ formatCents(metered.month_amount_cents) }}</dd>
                </div>
                <div>
                  <dt>账户余额</dt>
                  <dd>
                    {{ formatCents(account.balance_cents) }}
                    <t-tag v-if="lowBalance" theme="danger" variant="light" size="small">余额不足</t-tag>
                  </dd>
                </div>
              </dl>
              <p class="sms-hint">资源包不足时超出部分按量从余额扣费；被防刷拦截或额度不足未发出的号码不计费。</p>
            </section>
          </aside>
        </div>
      </template>
    </data-state>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { computed, onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';

import { formatCents, formatRate, useSmsCenter } from '@/domains/sms/useSmsCenter';
import { buildPublicSiteUrl } from '@/utils/publicSite';

import SmsTrendChart from './components/SmsTrendChart.vue';

const router = useRouter();
const { overview, overviewLoading, overviewError, loadOverview } = useSmsCenter();

const trendDays = ref(7);
const rangeLoading = ref(false);
const trendRangeOptions = [
  { value: 7, label: '近 7 天' },
  { value: 30, label: '近 30 天' },
];

/** 账户段缺失时给一份零值，模板里就不用到处写可选链 */
const account = computed(
  () =>
    overview.value?.account ?? {
      payg_enabled: false,
      billing_status: '',
      unit_price_cents: 0,
      balance_cents: 0,
    },
);
const packages = computed(() => overview.value?.packages ?? {});
const metered = computed(() => overview.value?.metered ?? {});

const availableRemaining = computed(() => Number(packages.value.available_remaining ?? 0));
const activePackCount = computed(() => Number(packages.value.active_pack_count ?? 0));
const lowBalance = computed(() => account.value.billing_status === 'insufficient');

const metricItems = computed(() => {
  const summary = overview.value?.summary;

  if (!summary) return [];

  // 没有发送量时不给 0.00% 上绿色：那读起来像「一切正常」，而不是「还没有数据」
  const hasData = summary.sent > 0;

  return [
    { label: '本月发送', value: String(summary.sent), unit: '条', tone: '' },
    {
      label: '成功率',
      value: hasData ? formatRate(summary.success_rate) : '--',
      unit: '',
      tone: hasData ? 'is-good' : '',
    },
    {
      label: '拦截率',
      value: hasData ? formatRate(summary.block_rate) : '--',
      unit: '',
      tone: hasData && summary.block_rate > 0.1 ? 'is-warn' : '',
    },
    { label: '计费条数', value: String(summary.billable), unit: '条', tone: '' },
  ];
});

const trendPoints = computed(() =>
  (overview.value?.trend ?? []).map((row) => ({ date: row.date, value: Number(row.sent) || 0 })),
);

/** 概览接口固定回 20 条最近记录，首屏只铺 10 条，其余进「查看全部」 */
const recentRows = computed(() => (overview.value?.recent ?? []).slice(0, 10));

function goPurchase(): void {
  window.location.assign(buildPublicSiteUrl('/products/sms'));
}

function reload(): void {
  void loadOverview({ trend_days: trendDays.value });
}

async function selectTrendRange(days: number): Promise<void> {
  if (days === trendDays.value) return;

  trendDays.value = days;
  rangeLoading.value = true;
  try {
    // 只切趋势区间时保留已有数据，靠 t-loading 盖住图表，避免整页回到骨架
    await loadOverview({ trend_days: days });
  } finally {
    rangeLoading.value = false;
  }
}

function messageStatusTheme(status: string): 'success' | 'warning' | 'danger' | 'default' {
  if (status === 'success') return 'success';
  if (status === 'partial') return 'warning';
  if (status === 'failed') return 'danger';
  if (status === 'blocked') return 'warning';

  return 'default';
}

onMounted(() => {
  reload();
});
</script>
<style scoped lang="less">
.sms-center {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-xl);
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

// 主区 + 侧栏：双栏之间只留一条竖线（平面化规范），不套卡片
.sms-columns {
  display: grid;
  grid-template-columns: minmax(0, 1.8fr) minmax(0, 1fr);
  gap: var(--td-comp-margin-xl);
}

.sms-columns__main,
.sms-columns__side {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-xl);
  min-width: 0;
}

.sms-columns__side {
  padding-left: var(--td-comp-margin-xl);
  border-left: thin solid var(--td-component-stroke);
}

.sms-block {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-m);
  min-width: 0;
}

.sms-block__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--td-comp-margin-m);
}

.sms-block__title {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-xs);
  margin: 0;
  font-size: var(--td-font-size-body-medium);
  font-weight: 600;

  &::before {
    content: '';
    width: 0.125rem;
    height: 0.875rem;
    border-radius: var(--td-radius-small);
    background: var(--td-brand-color);
  }
}

.sms-block__meta {
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

.sms-block__actions {
  display: flex;
  flex-wrap: wrap;
  gap: var(--td-comp-margin-s);
}

.sms-range {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-xs);
}

// 指标行：竖线由格子自身的右边框画出，容器不铺底色
// （旧写法用「容器底色 + gap」造线，上下 padding 会漏出两条灰带）
.sms-metrics {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  margin: 0;
  border-top: thin solid var(--td-component-stroke);
  border-bottom: thin solid var(--td-component-stroke);
}

.sms-metrics__item {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-xs);
  padding: var(--td-comp-margin-m) var(--td-comp-margin-l);
  border-right: thin solid var(--td-component-stroke);

  &:first-child {
    padding-left: 0;
  }

  &:last-child {
    padding-right: 0;
    border-right: 0;
  }

  dt {
    color: var(--td-text-color-secondary);
    font-size: var(--td-font-size-body-small);
  }

  dd {
    margin: 0;
    font-size: var(--td-font-size-headline-small);
    font-weight: 600;
    line-height: 1.25;
    font-variant-numeric: tabular-nums;
  }

  .is-good {
    color: var(--td-success-color);
  }

  .is-warn {
    color: var(--td-warning-color);
  }
}

.sms-metrics__unit {
  margin-left: 0.25rem;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  font-weight: 400;
}

.sms-figure {
  display: flex;
  align-items: baseline;
  gap: var(--td-comp-margin-xs);
  margin: 0;
  font-variant-numeric: tabular-nums;
}

.sms-figure__value {
  font-size: var(--td-font-size-headline-medium);
  font-weight: 600;
  line-height: 1.2;
}

.sms-figure__unit {
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

// 侧栏字段表：标签左、值右，行间细线，最后一行不画线
.sms-spec {
  margin: 0;

  > div {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: var(--td-comp-margin-m);
    padding: var(--td-comp-margin-s) 0;
    border-bottom: thin solid var(--td-component-stroke);

    &:last-child {
      border-bottom: 0;
    }
  }

  dt {
    color: var(--td-text-color-secondary);
    font-size: var(--td-font-size-body-small);
  }

  dd {
    display: flex;
    align-items: baseline;
    gap: var(--td-comp-margin-xs);
    margin: 0;
    font-weight: 600;
    font-variant-numeric: tabular-nums;
  }
}

.sms-table {
  width: 100%;
  border-collapse: collapse;
  font-size: var(--td-font-size-body-small);

  th,
  td {
    padding: var(--td-comp-margin-s);
    border-bottom: thin solid var(--td-component-stroke);
    text-align: left;
  }

  th {
    color: var(--td-text-color-secondary);
    font-weight: 500;
  }

  // 表头压一条深一档的分割线，长列表里表头与数据才不糊在一起
  thead th {
    border-bottom-color: var(--td-component-border);
  }

  tbody tr:last-child td {
    border-bottom: 0;
  }

  td {
    font-variant-numeric: tabular-nums;
  }

  // 数值列右对齐，位数不同也不会让小数点漂移
  .is-num {
    text-align: right;
  }

  .sms-table__empty {
    padding: var(--td-comp-margin-xl) var(--td-comp-margin-s);
    color: var(--td-text-color-secondary);
    text-align: center;
  }
}

.sms-hint {
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

@media (max-width: @screen-lg-rem) {
  .sms-columns {
    grid-template-columns: minmax(0, 1fr);
  }

  .sms-columns__side {
    padding-left: 0;
    border-left: 0;
  }

  .sms-metrics {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  .sms-metrics__item {
    padding: var(--td-comp-margin-m) var(--td-comp-margin-l);
    border-right: 0;
    border-bottom: thin solid var(--td-component-stroke);

    &:nth-child(odd) {
      padding-left: 0;
    }

    &:nth-child(even) {
      padding-right: 0;
      border-left: thin solid var(--td-component-stroke);
    }

    &:nth-last-child(-n + 2) {
      border-bottom: 0;
    }
  }

  .sms-table {
    display: block;
    overflow-x: auto;
    white-space: nowrap;
  }
}
</style>
