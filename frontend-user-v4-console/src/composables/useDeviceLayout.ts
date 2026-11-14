import { useBreakpoints, useMediaQuery } from '@vueuse/core';

/**
 * 控制台三档响应式布局
 *
 * 断点与 `src/style/variables.less` 中的 `@screen-sm / @screen-md / @screen-lg` 对齐：
 * - mobile:  < 48rem  (768px)
 * - tablet:  48rem ~ 62rem (768px ~ 991.98px)
 * - desktop: ≥ 62rem (992px)
 * - wide:    ≥ 75rem (1200px)
 *
 * 用法：
 * ```ts
 * const { isMobile, isTablet, isDesktop, isWide } = useDeviceLayout();
 * ```
 *
 * 需要在视口变化时切换 DOM 结构（如 table ↔ card、菜单折叠）的场景应使用本 composable，
 * 纯样式切换仍优先用 CSS `@media` 引用 `@screen-*-rem` 变量。
 */
/**
 * W-03：手机档必须与 CSS 的 @screen-mobile-max（767.98px）逐像素一致。
 *
 * vueuse 的 `smaller(k)` 生成 `(max-width: k - 0.1)`，传 768 得到 767.9，
 * 与 CSS 的 767.98 之间存在 767.91–767.98 的「JS 判桌面、CSS 判手机」错配带。
 * 这里不再借用 smaller 的偏移语义，直接用 media query 写死 767.98；
 * tablet / desktop / wide 仍走 useBreakpoints（它们的原始值本就与 @screen-md/@screen-lg 相等）。
 */
const BREAKPOINTS = {
  mobile: 48 * 16, // 48rem → 768px（仅作为 tablet 区间的下界，不参与 mobile 判定）
  tablet: 62 * 16, // 62rem → 992px（@screen-md / @screen-md-rem 三方对齐）
  wide: 75 * 16, // 75rem → 1200px（@screen-lg）
} as const;

const breakpoints = useBreakpoints(BREAKPOINTS);
// 与 variables.less 的 @screen-mobile-max 同值，避免两侧各算一次边界
const isMobile = useMediaQuery('(max-width: 767.98px)');
const isTablet = breakpoints.between('mobile', 'tablet');
const isDesktop = breakpoints.greaterOrEqual('tablet');
const isWide = breakpoints.greaterOrEqual('wide');

// PR-40：断点探测在模块级只建一次。
// useBreakpoints 内部为每个断点各建一份 matchMedia 监听，原来每个调用方（含后续每个页面）
// 都会再建一整套；同一视口下这些监听器的结论必然相同，共享一个实例即可。
// 当前调用方有 Header、SideNav、payments、recharge、profile、tickets、orders、invoices、
// SecurityTab 共 9 处，共享后 matchMedia 监听数量不再随页面增长。

export function useDeviceLayout() {
  return {
    isMobile,
    isTablet,
    isDesktop,
    isWide,
  };
}
