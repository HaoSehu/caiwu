/**
 * 语义色 → Arco Tag `color` 的单点映射（管理端唯一来源）。
 *
 * 背景：`@caiwu/shared/statusConfig` 的 `resolveTdTagTheme` 输出的是**框架无关语义名**
 * （success / warning / danger / info / primary / purple），它服务的是 TDesign 三端。
 * 管理端在 Arco 上的 `a-tag` 只接受色名（green / orange / red / gray / arcoblue / purple），
 * 且**没有 `theme` 属性**——历史上 41 处 `<a-tag :theme="...">` 全部静默失效，状态标签退化成灰底。
 *
 * 这里把「语义名 → Arco 色名」收敛成一份，替代此前散落在四处的重复映射：
 *   - src/components/status-tag/index.vue
 *   - src/components/record-detail-page/index.vue
 *   - src/components/mobile-record-card/index.vue
 *   - src/components/finance-record-detail/InvoiceDetailDrawer.vue
 *
 * 用法：
 *   <a-tag :color="arcoTagColor(semantic)">…</a-tag>
 *   <StatusTag :status="row.status" :status-map="MAP" />   ← 优先用组件
 */
const ARCO_TAG_COLOR: Record<string, string> = {
  success: 'green',
  warning: 'orange',
  danger: 'red',
  error: 'red',
  info: 'gray',
  default: 'gray',
  primary: 'arcoblue',
  blue: 'arcoblue',
  purple: 'purple',
  cyan: 'cyan',
};

/**
 * 把框架无关的语义名映射为 Arco Tag 的 color 值。
 * 未命中时返回 undefined —— 此时不传 color，走 Arco 默认灰底标签（与「无状态」语义一致）。
 */
export function arcoTagColor(semantic: unknown): string | undefined {
  if (!semantic) return undefined;
  return ARCO_TAG_COLOR[String(semantic)] ?? undefined;
}

/** 语义名是否属于「需要紫色」的特例（业务上用于特殊标记）。 */
export function isPurpleSemantic(semantic: unknown): boolean {
  return String(semantic ?? '') === 'purple';
}
