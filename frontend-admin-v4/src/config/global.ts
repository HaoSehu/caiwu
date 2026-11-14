/**
 * 管理端布局前缀。
 *
 * 历史值 `tdesign-starter` 是 TDesign Starter 模板遗留：管理端已迁 Arco Design Pro，
 * 该前缀在语义上指向一个不再使用的框架模板。2026-11-12 重构改为 `admin`，
 * 并同步更新 e2e 选择器（`mobile-responsive.spec.ts`、`tabs-navigation.spec.ts`）。
 *
 * 注意：`tdesign-starter-locale` 是 localStorage 的语言偏好键，**不属于**本前缀，
 * 改名会让老用户语言设置丢失，故保留不动（见 scripts/check-no-tdesign.mjs 的豁免）。
 */
export const prefix = 'admin';

/**
 * 移动端断点。
 * 语义：768 属于 SM，只有 **小于** 768 才是移动端（docs/DESIGN.md §7 xs < 768px）。
 * 因此消费点一律写 `window.innerWidth < MOBILE_BREAKPOINT`，与样式层 `max-width: 767.98px` 等价。
 */
export const MOBILE_BREAKPOINT = 768;

/** 平板断点，与控制台 tablet 上限、官网 isMobile 判定保持 992 口径一致。 */
export const TABLET_BREAKPOINT = 992;

/**
 * Arco Pro 壳层尺寸（对齐官方 arco-design-pro-vite 的 default-layout.vue 与 settings.json）。
 * 这些是壳层唯一尺寸来源，页面与样式层不得再各自写死 64/232/220 等数值。
 */
export const LAYOUT_SIDER_WIDTH = 220;
export const LAYOUT_SIDER_COLLAPSED_WIDTH = 48;
export const LAYOUT_HEADER_HEIGHT = 60;
export const LAYOUT_MENU_LEVEL_INDENT = 34;
