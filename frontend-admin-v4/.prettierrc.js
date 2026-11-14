// 管理端 Prettier 配置（与 frontend-user-v4-console/.prettierrc.js 同源）。
//
// 原文件是脚手架遗留的 CommonJS（`module.exports`），而本包 package.json 声明
// `"type": "module"`：Prettier 3 按 ESM 加载时会抛
// `ReferenceError: module is not defined in ES module scope`，导致
// eslint-plugin-prettier（以及根 package.json 的 `format` 脚本）一直无法工作。
// 同时把 printWidth 从脚手架的 80 对齐到仓库基线 120——本端源码实际就是按 120 排版的。
export default {
  printWidth: 120,
  tabWidth: 2,
  useTabs: false,
  semi: true,
  singleQuote: true,
  quoteProps: 'as-needed',
  jsxSingleQuote: false,
  trailingComma: 'all',
  bracketSpacing: true,
  jsxBracketSameLine: false,
  arrowParens: 'always',
  rangeStart: 0,
  rangeEnd: Infinity,
  requirePragma: false,
  insertPragma: false,
  proseWrap: 'preserve',
  htmlWhitespaceSensitivity: 'css',
  vueIndentScriptAndStyle: false,
  endOfLine: 'lf',
};
