<template>
  <figure class="sms-trend">
    <figcaption class="sms-trend__caption">
      <span class="sms-trend__total">合计 {{ total }} 条</span>
      <span v-if="peak">峰值 {{ peak.value }} 条 · {{ peak.label }}</span>
    </figcaption>

    <div class="sms-trend__plot" role="img" :aria-label="ariaLabel">
      <svg :viewBox="`0 0 ${VIEW_WIDTH} ${VIEW_HEIGHT}`" preserveAspectRatio="none" aria-hidden="true">
        <line
          v-for="line in gridLines"
          :key="line"
          class="sms-trend__grid"
          x1="0"
          :y1="line"
          :x2="VIEW_WIDTH"
          :y2="line"
          vector-effect="non-scaling-stroke"
        />
        <path v-if="hasLine" class="sms-trend__area" :d="areaPath" />
        <path v-if="hasLine" class="sms-trend__line" :d="linePath" vector-effect="non-scaling-stroke" />
      </svg>
      <p v-if="isEmpty" class="sms-trend__empty">区间内没有发送记录</p>
    </div>

    <div class="sms-trend__axis" aria-hidden="true">
      <span
        v-for="tick in ticks"
        :key="tick.key"
        class="sms-trend__tick"
        :style="{ left: `${tick.ratio * 100}%`, transform: `translateX(${tick.anchor})` }"
      >
        {{ tick.label }}
      </span>
    </div>
  </figure>
</template>
<script setup lang="ts">
import { computed } from 'vue';

/**
 * 短信趋势折线（纯 SVG，不引图表库）。
 *
 * 只用 viewBox + preserveAspectRatio="none" 拉伸到容器宽度：坐标轴文案放在 HTML 里，
 * 因此拉伸不会让文字变形；线宽用 non-scaling-stroke 保持视觉上的 1px，不随容器缩放。
 */
const props = withDefaults(
  defineProps<{
    points: Array<{ date: string; value: number }>;
    /** 横轴最多显示几个日期刻度 */
    maxLabels?: number;
  }>(),
  { maxLabels: 5 },
);

const VIEW_WIDTH = 1000;
const VIEW_HEIGHT = 160;
/** 顶部留白：峰值贴边时描边不会被裁掉 */
const TOP_PADDING = 12;

const values = computed(() => props.points.map((point) => Number(point.value) || 0));
const total = computed(() => values.value.reduce((sum, value) => sum + value, 0));
const isEmpty = computed(() => total.value === 0);
const maxValue = computed(() => Math.max(...values.value, 0));

const peak = computed(() => {
  if (values.value.length === 0 || isEmpty.value) return null;

  let best = 0;
  values.value.forEach((value, index) => {
    if (value > values.value[best]) best = index;
  });

  return { value: values.value[best], label: formatDate(props.points[best].date) };
});

const coords = computed(() =>
  props.points.map((point, index) => {
    const ratio = props.points.length > 1 ? index / (props.points.length - 1) : 0.5;
    const value = Number(point.value) || 0;
    const scale = maxValue.value > 0 ? value / maxValue.value : 0;

    return {
      x: ratio * VIEW_WIDTH,
      y: TOP_PADDING + (1 - scale) * (VIEW_HEIGHT - TOP_PADDING),
    };
  }),
);

const hasLine = computed(() => coords.value.length > 1);

const linePath = computed(() =>
  coords.value.map((point, index) => `${index === 0 ? 'M' : 'L'}${round(point.x)} ${round(point.y)}`).join(' '),
);

const areaPath = computed(() => {
  if (!hasLine.value) return '';

  const first = coords.value[0];
  const last = coords.value[coords.value.length - 1];
  const rest = coords.value.map((point) => `L${round(point.x)} ${round(point.y)}`).join(' ');

  return `M${round(first.x)} ${VIEW_HEIGHT} ${rest} L${round(last.x)} ${VIEW_HEIGHT} Z`;
});

const gridLines = computed(() => [VIEW_HEIGHT, TOP_PADDING + (VIEW_HEIGHT - TOP_PADDING) / 2, TOP_PADDING]);

const ticks = computed(() => {
  const list = props.points;
  if (list.length === 0) return [];

  const count = Math.min(props.maxLabels, list.length);
  const indexes = new Set<number>();
  for (let i = 0; i < count; i += 1) {
    indexes.add(Math.round((i * (list.length - 1)) / Math.max(1, count - 1)));
  }

  // 刻度按数据点的真实位置百分比定位，而不是靠 space-between 均分：
  // 7 个点取 5 个刻度时，两者位置并不重合。首/末刻度贴边不居中，避免溢出容器。
  return [...indexes]
    .sort((a, b) => a - b)
    .map((index) => {
      const ratio = list.length > 1 ? index / (list.length - 1) : 0.5;

      return {
        key: `${list[index].date}-${index}`,
        label: formatDate(list[index].date),
        ratio,
        anchor: ratio === 0 ? '0' : ratio === 1 ? '-100%' : '-50%',
      };
    });
});

const ariaLabel = computed(() => {
  const list = props.points;
  if (list.length === 0) return '发送趋势：暂无数据';

  const range = `${formatDate(list[0].date)} 至 ${formatDate(list[list.length - 1].date)}`;
  const peakText = peak.value ? `，峰值 ${peak.value.value} 条` : '';

  return `发送趋势：${range}，合计 ${total.value} 条${peakText}`;
});

function formatDate(date: string): string {
  return date.length >= 10 ? date.slice(5) : date;
}

function round(value: number): number {
  return Math.round(value * 100) / 100;
}
</script>
<style scoped lang="less">
.sms-trend {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-s);
  margin: 0;
}

.sms-trend__caption {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: var(--td-comp-margin-l);
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  font-variant-numeric: tabular-nums;
}

.sms-trend__total {
  color: var(--td-text-color-primary);
  font-weight: 600;
}

.sms-trend__plot {
  position: relative;
  height: 10rem;

  svg {
    display: block;
    width: 100%;
    height: 100%;
  }
}

.sms-trend__grid {
  stroke: var(--td-component-stroke);
  stroke-width: 1;
}

.sms-trend__area {
  fill: var(--td-brand-color-light);
}

.sms-trend__line {
  fill: none;
  stroke: var(--td-brand-color);
  stroke-linejoin: round;
  stroke-width: 2;
}

.sms-trend__empty {
  position: absolute;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

.sms-trend__axis {
  position: relative;
  height: 1.25rem;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  font-variant-numeric: tabular-nums;
}

.sms-trend__tick {
  position: absolute;
  top: 0;
  white-space: nowrap;
}
</style>
