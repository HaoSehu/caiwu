// 管理端样式检查（与 frontend-user-v4-console/stylelint.config.js 同源）。
//
// 原 `.stylelintrc.js` 是脚手架遗留的 CommonJS 写法（`module.exports`），而本包 package.json
// 声明了 `"type": "module"`，stylelint 的 cosmiconfig 按 ESM 加载会直接抛
// `ReferenceError: module is not defined in ES module scope` —— 也就是说这条命令此前从未跑通过。
// 另外它 extends 的 stylelint-config-rational-order / -prettier / -recommended-vue 三个包
// 从未安装。这里改为 ESM、只依赖已声明并已安装的 stylelint-config-standard + stylelint-order。
export default {
  defaultSeverity: 'error',
  extends: ['stylelint-config-standard'],
  plugins: ['stylelint-order'],
  rules: {
    'no-descending-specificity': null,
    'import-notation': 'string',
    'no-empty-source': null,
    'custom-property-pattern': null,
    'selector-class-pattern': null,
    'selector-pseudo-class-no-unknown': [
      true,
      {
        ignorePseudoClasses: ['deep', 'global'],
      },
    ],
    // 下面四条按官方说明或 LESS 语义关闭，属误报而非缺陷：
    'media-query-no-invalid': null, // 官方：仅适用于原生 CSS，Less 上误报
    'declaration-property-value-no-unknown': null, // 同上
    // 官方：@import 必须在所有规则之前——但本仓库用 LESS 的 `@import` 做**文件拼接**
    // （src/style/index.less 先写 .general-card 再 import 五个分片），这是 LESS 的正当用法，
    // 且这些 import 会被 less-loader 内联展开，产物里不存在「CSS import 位置非法」的问题。
    'no-invalid-position-at-import-rule': null,
    // 颜色函数保持 legacy 逗号语法：`rgb(0, 0, 0)` 而不是 `rgb(0 0 0 / 50%)`。
    // 后者是 CSS Color 4 的空格分隔语法，要求 Chrome 111 / Safari 15.4；本端未配
    // browserslist、也没装 @vitejs/plugin-legacy，Vite 6 默认 target 为
    // baseline-widely-available（Chrome 87+），在 87~110 上整条声明会被丢弃。
    // 同理 alpha 用小数而不是百分比（百分比 alpha 同属 Color 4）。
    // 注意：下面两条是**保护性**规则——stylelint 默认建议改成新语法，方向正好相反。
    'color-function-notation': 'legacy',
    'alpha-value-notation': 'number',
    // docs/DESIGN.md §7 明令媒体查询只用 min-width / max-width 前缀写法，禁止 Level 4
    // 区间语法（`width <= 991px`）：后者要求 Chrome 104 / Safari 16.4，构建不会降级，
    // 旧浏览器会整条丢规则。这条规则就是该口径的机器化守卫。
    'media-feature-range-notation': 'prefix',
  },
  overrides: [
    {
      files: ['**/*.html', '**/*.vue'],
      customSyntax: 'postcss-html',
    },
    {
      files: ['**/*.less'],
      customSyntax: 'postcss-less',
    },
  ],
};
