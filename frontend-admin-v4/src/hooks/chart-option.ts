import type { EChartsOption } from 'echarts';
import { computed } from 'vue';

import { useSettingStore } from '@/store';

/**
 * 图表配置工厂：随主题（亮/暗）返回 echarts option。
 *
 * 类型放宽说明：echarts 6 把 `EChartsOption` 的联合类型收得比 5 严得多（xAxis/yAxis 必填、
 * series.data 不接受 Ref 包装、formatter 参数类型收紧）。脚手架各演示页大量书写「部分配置」的对象，
 * 在 echarts 6 下无法逐一满足联合类型。这里把入参放宽为 `Record<string, unknown>`，
 * 出参仍是 `EChartsOption`（供组件消费），保证业务页写法不受版本升级牵连。
 * 需要严格提示时，可在具体页面用 `satisfies EChartsOption` 自行约束。
 */
type OptionsSource = (isDark: boolean) => Record<string, unknown>;

export default function useChartOption(sourceOption: OptionsSource) {
  const settingStore = useSettingStore();
  const isDark = computed(() => settingStore.theme === 'dark');

  const chartOption = computed<EChartsOption>(() => sourceOption(isDark.value) as EChartsOption);

  return {
    chartOption,
  };
}
