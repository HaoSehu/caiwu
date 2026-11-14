import { DEFAULT_COLOR_OPTIONS } from '@/config/color';

/**
 * 图表色板。
 *
 * 管理端迁 Arco 后不再做运行时品牌色阶生成（原 tvision-color 逻辑已移除）：
 * 图表配色取 `@/config/color` 的固定调色板，与 Arco 的 `arcoblue` 主色阶同源。
 *
 * 保持「只算一次」的语义：调用方（看板）在重绘时重复调用本函数会拿到同一份数组引用，
 * 避免饼图/折线图在数据刷新或窗口缩放后整体换色、看起来像数据变了。
 */
const CHART_PALETTE: Array<string> = [...DEFAULT_COLOR_OPTIONS];

export function getChartListColor(): Array<string> {
  return CHART_PALETTE;
}
