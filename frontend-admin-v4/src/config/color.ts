export type TColorToken = Record<string, string>;
export type TColorSeries = Record<string, TColorToken>;

// 图表与色板使用的固定色序。管理端迁 Arco 后不再运行时生成品牌色阶，
// 这里的取值与 Arco 的 arcoblue / green / orange / red 系列语义一致。
export const LIGHT_CHART_COLORS = {
  textColor: 'rgba(0, 0, 0, 0.9)',
  placeholderColor: 'rgba(0, 0, 0, 0.35)',
  borderColor: '#dcdcdc',
  containerColor: '#fff',
};

export type TChartColor = typeof LIGHT_CHART_COLORS;

export const DEFAULT_COLOR_OPTIONS = [
  '#165DFF',
  '#14C9C9',
  '#00B42A',
  '#FF7D00',
  '#F53F3F',
  '#722ED1',
  '#F5319D',
  '#86909C',
];
