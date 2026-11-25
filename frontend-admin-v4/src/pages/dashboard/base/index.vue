<template>
  <!-- 首屏加载只保留「骨架」一种表达：原先外层 loading 遮罩与 TopPanel 内部骨架并存，
       同一屏同时出现整页遮罩和灰条骨架（审查条目 P2-12）。刷新由各区块自己的骨架承担。 -->
  <page-container>
    <div class="dashboard-page" :data-mobile-view="isMobile ? 'detail' : undefined">
      <top-panel :stats="dashboardStats" :loading="loading" />

      <todo-panel :todos="dashboardStats.todos" :loading="loading" />

      <section class="chart-grid">
        <a-card :bordered="false" title="商品收入占比">
          <template #extra
            ><span class="chart-subtitle">{{ monthLabel || '本月' }}</span></template
          >
          <div
            v-if="positiveChartData.length"
            ref="productChartRef"
            class="chart-box"
            role="img"
            :aria-label="`商品收入占比环形图，${monthLabel || '本月'}共 ${positiveChartData.length} 个商品分类`"
          />
          <div v-else-if="loading" class="chart-skeleton">
            <a-skeleton :animation="true">
              <a-skeleton-line :rows="1" :line-height="chartSkeletonHeight" :widths="['100%']" />
            </a-skeleton>
          </div>
          <a-empty
            v-else
            class="chart-empty"
            title="本月暂无正向收入"
            description="整月退款冲抵或暂无已付收入时不生成占比图。"
          />
          <div v-if="positiveChartData.length" class="chart-summary">
            <span class="chart-summary__item">
              <em>正向收入合计</em>
              <strong>{{ formatMoney(positiveTotal) }}</strong>
            </span>
            <span v-if="refundAdjustment > 0" class="chart-summary__item">
              <em>含退款冲抵</em>
              <strong>{{ formatMoney(refundAdjustment) }}</strong>
            </span>
          </div>
        </a-card>
        <a-card :bordered="false" title="每日收入与新增用户">
          <template #extra
            ><span class="chart-subtitle">{{ monthLabel || '本月' }}</span></template
          >
          <div
            v-if="dailyRevenue.length"
            ref="dailyChartRef"
            class="chart-box"
            role="img"
            :aria-label="`每日收入与新增用户组合图，${monthLabel || '本月'}共 ${dailyRevenue.length} 天`"
          />
          <div v-else-if="loading" class="chart-skeleton">
            <a-skeleton :animation="true">
              <a-skeleton-line :rows="1" :line-height="chartSkeletonHeight" :widths="['100%']" />
            </a-skeleton>
          </div>
          <a-empty
            v-else
            class="chart-empty"
            title="暂无收入趋势"
            description="本月尚未产生已付账单，或收入数据加载失败。"
          />
        </a-card>
      </section>

      <section class="side-grid">
        <quick-actions />
        <service-overview :counts="dashboardStats.counts" :services="dashboardStats.services" :loading="loading" />
      </section>
    </div>
  </page-container>
</template>
<script setup lang="ts">
import { Message } from '@arco-design/web-vue';
import {
  computed,
  nextTick,
  onActivated,
  onBeforeUnmount,
  onDeactivated,
  onMounted,
  ref,
  shallowRef,
  watch,
} from 'vue';

import type { DashboardStats, MonthlyRevenue } from '@/api/admin';
import { adminApi } from '@/api/admin';
import PageContainer from '@/components/layout/PageContainer.vue';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { getChartListColor } from '@/utils/color';
import echarts from '@/utils/echarts';
import { formatMoney } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

import QuickActions from './components/QuickActions.vue';
import ServiceOverview from './components/ServiceOverview.vue';
import TodoPanel from './components/TodoPanel.vue';
import TopPanel from './components/TopPanel.vue';

defineOptions({
  name: 'DashboardBase',
});

// 初值为 true：首帧直接出骨架，否则 <a-empty> 会先闪一帧「暂无数据」再被骨架替换
const loading = ref(true);
// 手机端形态标记只在手机断点渲染（计划「统一判定口径」第 9 条）
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const monthlyRevenue = shallowRef<MonthlyRevenue>({});
const dashboardStats = shallowRef<DashboardStats>({});
const productChartRef = ref<HTMLDivElement>();
const dailyChartRef = ref<HTMLDivElement>();
let resizeFrame = 0;
let productChart: echarts.ECharts | null = null;
let dailyChart: echarts.ECharts | null = null;

const monthLabel = computed(() => monthlyRevenue.value.month_label || '');
const revenueByProduct = computed(() => monthlyRevenue.value.revenue_by_product || []);
const dailyRevenue = computed(() => monthlyRevenue.value.daily_revenue || []);

const productChartData = computed(() => {
  const grouped = new Map<string, number>();

  // amount_cents 是整数分。图表统一以「元」绘制（tooltip / 轴标签 / 汇总都走
  // formatMoney，它按元格式化）——在这里一次性换算，避免每个展示点各除一次、
  // 漏掉一个就出现 100 倍差。
  revenueByProduct.value.forEach((item) => {
    const name = String(item.label || '未知产品').trim() || '未知产品';
    const value = Number(item.amount_cents ?? 0) / 100;

    grouped.set(name, (grouped.get(name) || 0) + value);
  });

  return Array.from(grouped, ([name, value]) => ({ name, value }));
});

// 饼图只绘制正向收入；退款冲抵单独提示，避免整月净退款时图表空白无解释
const positiveChartData = computed(() => productChartData.value.filter((item) => item.value > 0));
const positiveTotal = computed(() => positiveChartData.value.reduce((sum, item) => sum + item.value, 0));
const refundAdjustment = computed(() =>
  productChartData.value.filter((item) => item.value < 0).reduce((sum, item) => sum - item.value, 0),
);

/**
 * 图表布局常量。
 * ECharts 的 grid / series / legend 只接受数值像素，无法直接消费 CSS 令牌，
 * 故把图中魔法值集中到本处以单点维护；数值取 8px 网格整数倍（docs/DESIGN.md §3.3）。
 */
const CHART_GRID = { left: 64, right: 56, top: 32, bottom: 52 };
const LEGEND_ITEM_SIZE = { itemWidth: 10, itemHeight: 10 };
// 环形图竖直空间预算：半径上限 60%（相对画布短边的一半），圆心居中，
// 标签折线收到 10+10。这样顶部标签文字距画布顶端仍有约 16px，
// 原来的 70% + 42% 会把顶部标签顶到容器外，被卡片上沿裁掉。
const PIE_RADIUS: string[] = ['40%', '60%'];
const PIE_CENTER: string[] = ['50%', '50%'];
const PIE_LABEL_LINE = { length: 10, length2: 10 };
const PIE_BORDER_WIDTH = 2;
const PIE_EMPHASIS_SCALE = 6;
const DAILY_BAR_MAX_WIDTH = 14;
const DAILY_BAR_RADIUS: number[] = [3, 3, 0, 0];
const DAILY_BAR_OPACITY = 0.9;
const DAILY_AREA_OPACITY = 0.12;

/** 图表首屏骨架：撑满 .chart-skeleton（桌面 320 / 手机 260），避免加载完成时页面跳动 */
const chartSkeletonHeight = 100;

/** 读取 Arco 主题令牌，保证图表配色与浅色主题一致 */
function themeToken(name: string, fallback: string): string {
  const value = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  return value || fallback;
}

// canvas 动画不受 CSS 的 prefers-reduced-motion 约束，需在 ECharts 侧显式关闭入场动画。
const prefersReducedMotion =
  typeof window !== 'undefined' && window.matchMedia('(prefers-reduced-motion: reduce)').matches;

function renderProductChart() {
  // 数据为空时容器被 v-if 卸载，须释放实例，避免向脱离文档的节点写入
  if (!positiveChartData.value.length || !productChartRef.value) {
    productChart?.dispose();
    productChart = null;
    return;
  }
  if (!productChart) {
    productChart = echarts.init(productChartRef.value);
  }
  productChart.setOption({
    animation: !prefersReducedMotion,
    color: getChartListColor(),
    tooltip: {
      trigger: 'item',
      valueFormatter: (value: unknown) => formatMoney(value),
    },
    legend: { bottom: 0, type: 'scroll', icon: 'circle' },
    series: [
      {
        type: 'pie',
        radius: PIE_RADIUS,
        center: PIE_CENTER,
        itemStyle: {
          borderColor: themeToken('--color-bg-2', '#ffffff'),
          borderWidth: PIE_BORDER_WIDTH,
        },
        labelLine: PIE_LABEL_LINE,
        label: { formatter: '{b}\n{d}%', color: themeToken('--color-text-2', '#5B6B82') },
        emphasis: { scale: true, scaleSize: PIE_EMPHASIS_SCALE },
        data: positiveChartData.value,
      },
    ],
  });
}

function renderDailyChart() {
  if (!dailyRevenue.value.length || !dailyChartRef.value) {
    dailyChart?.dispose();
    dailyChart = null;
    return;
  }
  if (!dailyChart) {
    dailyChart = echarts.init(dailyChartRef.value);
  }
  const axisColor = themeToken('--color-text-3', '#606D80');
  const splitColor = themeToken('--color-border-2', '#E5EAF3');
  // Arco 的色阶变量是「r,g,b」三元组，echarts 需要完整颜色值
  const brandColor = `rgb(${themeToken('--primary-6', '22,93,255')})`;
  const successColor = `rgb(${themeToken('--success-6', '0,180,42')})`;

  dailyChart.setOption({
    animation: !prefersReducedMotion,
    color: [brandColor, successColor],
    tooltip: {
      trigger: 'axis',
    },
    legend: {
      bottom: 0,
      icon: 'roundRect',
      ...LEGEND_ITEM_SIZE,
      textStyle: { color: axisColor },
    },
    grid: CHART_GRID,
    xAxis: {
      type: 'category',
      boundaryGap: true,
      data: dailyRevenue.value.map((item) => item.date || ''),
      axisLabel: {
        color: axisColor,
        formatter: (value: string) => String(value).slice(5),
      },
      axisLine: { lineStyle: { color: splitColor } },
    },
    yAxis: [
      {
        type: 'value',
        name: '收入',
        nameTextStyle: { color: axisColor },
        axisLabel: { color: axisColor, formatter: (value: number) => formatMoney(value) },
        splitLine: { lineStyle: { color: splitColor } },
      },
      {
        type: 'value',
        name: '新增用户',
        minInterval: 1,
        nameTextStyle: { color: axisColor },
        axisLabel: { color: axisColor },
        splitLine: { show: false },
      },
    ],
    series: [
      {
        name: '收入',
        type: 'line',
        smooth: true,
        showSymbol: false,
        yAxisIndex: 0,
        areaStyle: { opacity: DAILY_AREA_OPACITY },
        tooltip: { valueFormatter: (value: unknown) => formatMoney(value) },
        data: dailyRevenue.value.map((item) => Number(item.amount_cents ?? 0) / 100),
      },
      {
        name: '新增用户',
        type: 'bar',
        yAxisIndex: 1,
        barMaxWidth: DAILY_BAR_MAX_WIDTH,
        itemStyle: { borderRadius: DAILY_BAR_RADIUS, opacity: DAILY_BAR_OPACITY },
        tooltip: { valueFormatter: (value: unknown) => `${Number(value ?? 0)} 人` },
        data: dailyRevenue.value.map((item) => Number(item.new_users ?? 0)),
      },
    ],
  });
}

function renderCharts() {
  renderProductChart();
  renderDailyChart();
}

function resizeCharts() {
  productChart?.resize();
  dailyChart?.resize();
}

function scheduleResizeCharts() {
  if (resizeFrame) return;
  resizeFrame = window.requestAnimationFrame(() => {
    resizeFrame = 0;
    resizeCharts();
  });
}

function disposeCharts() {
  productChart?.dispose();
  productChart = null;
  dailyChart?.dispose();
  dailyChart = null;
}

/**
 * @param options.silent 静默刷新：不触发整页 loading 遮罩与骨架，仅刷新数据与图表
 */
async function loadDashboard(options: { silent?: boolean } = {}) {
  const silent = options.silent === true;
  if (!silent) loading.value = true;
  try {
    const [monthlyRevenueRes, statsRes] = await Promise.all([
      adminApi.dashboardMonthlyRevenue(),
      adminApi.dashboardStats(),
    ]);
    monthlyRevenue.value = monthlyRevenueRes || {};
    dashboardStats.value = statsRes || {};
  } catch (error) {
    monthlyRevenue.value = {};
    dashboardStats.value = {};
    if (!silent) {
      // 静默刷新（keep-alive 复访）失败不打断阅读，但首屏失败必须提示，避免空白图表被当成「无数据」
      Message.error(errorMessage(error, '仪表盘数据加载失败'));
    }
  } finally {
    loading.value = false;
    await nextTick();
    renderCharts();
  }
}

watch(monthlyRevenue, () => {
  nextTick(renderCharts);
});

onMounted(() => {
  loadDashboard();
  window.addEventListener('resize', scheduleResizeCharts);
});

onActivated(() => {
  // keep-alive 命中时(若后续放开保活)重新拉取并渲染，静默避免骨架闪烁
  loadDashboard({ silent: true });
});

onDeactivated(() => {
  // 切走时释放 echarts 实例，避免常驻内存
  disposeCharts();
});

onBeforeUnmount(() => {
  window.removeEventListener('resize', scheduleResizeCharts);
  if (resizeFrame) {
    window.cancelAnimationFrame(resizeFrame);
    resizeFrame = 0;
  }
  disposeCharts();
});
</script>
<style lang="less" scoped>
// 图表容器高度：与 ECharts grid 常量配套的单一真值，避免散落裸 px
@chart-height: 320px;

.dashboard-page {
  display: flex;
  flex-direction: column;
  gap: 20px;
}

.chart-grid {
  display: grid;
  grid-template-columns: minmax(0, 0.9fr) minmax(0, 1.4fr);
  gap: 16px;
}

.side-grid {
  display: grid;
  grid-template-columns: minmax(0, 1.1fr) minmax(0, 1fr);
  gap: 16px;
  align-items: start;
}

.chart-box {
  width: 100%;
  height: @chart-height;
}

.chart-empty {
  padding: 40px 0;
}

.chart-skeleton {
  height: @chart-height;

  :deep(.arco-skeleton-line-row) {
    border-radius: var(--border-radius-small);
  }
}

.chart-subtitle {
  color: var(--color-text-3);
  font-size: 12px;
}

.chart-summary {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 20px;
  margin-top: 8px;
}

.chart-summary__item {
  display: inline-flex;
  align-items: baseline;
  gap: 4px;
  color: var(--color-text-3);
  font-size: 12px;

  em {
    font-style: normal;
  }

  strong {
    color: var(--color-text-1);
    font-variant-numeric: tabular-nums;
  }
}

@media (max-width: 1200px) {
  .chart-grid,
  .side-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}

@media (max-width: 767.98px) {
  // 骨架必须跟着图表盒一起降：只改 .chart-box 会让加载完成瞬间从 320 塌到 260，
  // 正是上面 chartSkeletonHeight 注释要避免的「页面跳动」。
  .chart-box,
  .chart-skeleton {
    height: 260px;
  }
}
</style>
