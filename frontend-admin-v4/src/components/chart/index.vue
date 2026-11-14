<template>
  <div ref="containerRef" :style="{ width, height }" class="chart-container"></div>
</template>
<script lang="ts" setup>
// 按需注册：只需要折线/柱状/饼图与常用组件，避免整包进首屏
import { BarChart, LineChart, PieChart } from 'echarts/charts';
import { GridComponent, LegendComponent, TitleComponent, TooltipComponent } from 'echarts/components';
import * as echarts from 'echarts/core';
import { CanvasRenderer } from 'echarts/renderers';
import { nextTick, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue';

/**
 * 图表包装。脚手架原实现依赖 vue-echarts，而 vue-echarts@7 的 peer 是 echarts@5，
 * 本项目用 echarts@6，故改为直接驱动 echarts 实例（少一个依赖、也更好控生命周期）。
 */
const props = defineProps({
  options: {
    type: Object,
    default() {
      return {};
    },
  },
  autoResize: {
    type: Boolean,
    default: true,
  },
  width: {
    type: String,
    default: '100%',
  },
  height: {
    type: String,
    default: '100%',
  },
});

echarts.use([
  BarChart,
  LineChart,
  PieChart,
  GridComponent,
  LegendComponent,
  TitleComponent,
  TooltipComponent,
  CanvasRenderer,
]);

const containerRef = ref<HTMLDivElement>();
const chart = shallowRef<echarts.ECharts>();
let observer: ResizeObserver | undefined;

const render = () => {
  if (!containerRef.value) return;
  if (!chart.value) {
    chart.value = echarts.init(containerRef.value);
  }
  chart.value.setOption(props.options as never, true);
};

watch(
  () => props.options,
  () => render(),
  { deep: true },
);

onMounted(() => {
  nextTick(() => {
    render();
    if (props.autoResize && containerRef.value) {
      observer = new ResizeObserver(() => chart.value?.resize());
      observer.observe(containerRef.value);
    }
  });
});

onBeforeUnmount(() => {
  observer?.disconnect();
  chart.value?.dispose();
  chart.value = undefined;
});

defineExpose({ resize: () => chart.value?.resize() });
</script>
<style scoped lang="less">
.chart-container {
  min-height: 120px;
}
</style>
