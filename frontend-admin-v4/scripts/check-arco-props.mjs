#!/usr/bin/env node
/**
 * 管理端 Arco 属性守卫（docs/FRONTEND.md §3 的补充守卫）。
 *
 * 背景：`scripts/check-no-tdesign.mjs` 只能拦住「TDesign 包名 / <t- 标签 / .t-* 选择器 / --td-* 变量」，
 * 拦不住「标签已经是 <a-*>、属性名还停留在 TDesign」这一类**静默失效**——构建通过、vue-tsc 通过、
 * e2e 也可能通过，但浏览器里功能是坏的。2026-11-12 盘点实测到 14 类，本脚本负责把其中可静态识别的
 * 几类钉死，防止迁移后的回退。
 *
 * 检查项：
 *   1) `<a-form-item>` 上用 `name=`（Arco 只认 `field=`，否则该字段的校验规则不挂载、validate() 直接放行）
 *   2) `<a-tag>` 上用 `theme=`（Arco Tag 无 theme，应为 `:color`，否则状态标签退化成灰底）
 *   3) `<a-alert>` 上用 `theme=` / `message=`（应为 `type` / `title` 或默认插槽，否则正文不渲染）
 *   4) `<a-switch>` 上用 `custom-value`（应为 `checked-value` + `unchecked-value`）
 *   5) `<a-input-number>` 上用 `decimal-places`（应为 `precision`）
 *   6) `<a-table>` 上用 `:model=`（应为 `data`，否则表格恒空）
 *   7) `<a-table>` 未显式配置 `pagination`（Arco 默认 pageSize=10，会把服务端 20 条截成 10 条）
 *   8) `<a-dropdown>` 上用 `:options=`（Arco 用 `#content` + `a-doption`，否则菜单为空）
 *   9) kebab 图标标签 `<xxx-icon>`（项目未开 resolveIcons，会渲染成空），且名字必须在 Arco 图标库真实存在
 *  10) 管理端源码 import `@caiwu/shared/user-v3`（该目录是 TDesign 组件，在 Arco 端渲染成未解析元素）
 *
 * 用法：node ./scripts/check-arco-props.mjs [--verbose]
 */
import { readFileSync, readdirSync, statSync, existsSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(scriptDir, '..');
const verbose = process.argv.includes('--verbose');

const SCAN_DIRS = ['src', 'e2e'];
const EXTENSIONS = new Set(['.ts', '.vue', '.js', '.mjs']);

// Arco 图标库真实导出清单，用于判定 kebab 图标名是否存在（如 IconAdd / IconBrowse 都不存在）
const ICON_DTS = path.resolve(root, '..', 'node_modules/@arco-design/web-vue/es/icon/index.d.ts');
let iconExports = new Set();
if (existsSync(ICON_DTS)) {
  const src = readFileSync(ICON_DTS, 'utf8');
  iconExports = new Set(src.match(/\bIcon[A-Za-z0-9]+\b/g) || []);
}

/** 在指定标签的开标签内匹配属性（支持属性跨行）。 */
function findTags(source, tagName) {
  const re = new RegExp(`<${tagName}\\b[^>]*?>`, 'gs');
  return [...source.matchAll(re)];
}

const RULES = [
  {
    id: 'form-item-name',
    tag: 'a-form-item',
    test: (tag) => /(^|\s)name\s*=/.test(tag),
    message: '<a-form-item> 用了 name=，Arco 只认 field=；该字段的校验规则不会挂载，validate() 会直接放行',
  },
  {
    id: 'tag-theme',
    tag: 'a-tag',
    test: (tag) => /(^|\s):?theme\s*=/.test(tag),
    message: '<a-tag> 用了 theme=，Arco Tag 只有 color；状态标签会退化成灰底无色',
  },
  {
    id: 'alert-theme-message',
    tag: 'a-alert',
    test: (tag) => /(^|\s):?theme\s*=/.test(tag) || /(^|\s):?message\s*=/.test(tag),
    message: '<a-alert> 用了 theme= / message=，Arco 用 type= / title= 或默认插槽；否则正文不渲染',
  },
  {
    id: 'switch-custom-value',
    tag: 'a-switch',
    test: (tag) => /(^|\s):?custom-value\s*=/.test(tag),
    message: '<a-switch> 用了 custom-value=，Arco 用 checked-value= + unchecked-value=',
  },
  {
    id: 'input-number-decimal-places',
    tag: 'a-input-number',
    test: (tag) => /(^|\s):?decimal-places\s*=/.test(tag),
    message: '<a-input-number> 用了 decimal-places=，Arco 用 precision=',
  },
  {
    id: 'table-model',
    tag: 'a-table',
    test: (tag) => /(^|\s):model\s*=/.test(tag),
    message: '<a-table> 用了 :model=，Arco 用 data=；否则表格恒为空',
  },
  {
    id: 'table-pagination-unset',
    tag: 'a-table',
    test: (tag) => !/(^|\s):?pagination\b/.test(tag),
    message: '<a-table> 未显式配置 pagination，Arco 默认 pageSize=10，会把服务端 20 条截成 10 条；请显式写 :pagination="false" 或传入分页对象',
  },
  {
    id: 'dropdown-options',
    tag: 'a-dropdown',
    test: (tag) => /(^|\s):options\s*=/.test(tag),
    message: '<a-dropdown> 用了 :options=，Arco 用 #content 插槽 + a-doption；否则菜单为空',
  },
  {
    id: 'select-filterable',
    tag: 'a-select',
    test: (tag) => /(^|\s)filterable([\s/>]|$)/.test(tag),
    message: '<a-select> 用了 filterable，Arco 用 allow-search；否则下拉无法搜索',
  },
  {
    id: 'cascader-filterable',
    tag: 'a-cascader',
    test: (tag) => /(^|\s)filterable([\s/>]|$)/.test(tag),
    message: '<a-cascader> 用了 filterable，Arco 用 allow-search',
  },
  {
    id: 'tree-select-filterable',
    tag: 'a-tree-select',
    test: (tag) => /(^|\s)filterable([\s/>]|$)/.test(tag),
    message: '<a-tree-select> 用了 filterable，Arco 用 allow-search',
  },
  {
    id: 'tree-select-legacy',
    tag: 'a-tree-select',
    test: (tag) => /(^|\s):?(min-collapsed-num|collapsed-items|popup-props)\s*=/.test(tag),
    message: '<a-tree-select> 用了 TDesign 的 min-collapsed-num / collapsed-items / popup-props；Arco 用 max-tag-count / trigger-props / dropdown-style',
  },
  {
    id: 'cascader-keys',
    tag: 'a-cascader',
    test: (tag) => /(^|\s):keys\s*=/.test(tag) || /(^|\s)value-mode\s*=/.test(tag),
    message: '<a-cascader> 用了 :keys= / value-mode=；Arco 用 :field-names=，且没有 value-mode',
  },
  {
    id: 'drawer-size',
    tag: 'a-drawer',
    test: (tag) => /(^|\s):?size\s*=/.test(tag),
    message: '<a-drawer> 用了 size=，Arco 用 :width=（否则按默认 250px 打开）',
  },
  {
    id: 'card-header',
    tag: 'a-card',
    test: (tag) => /(^|\s)header\s*=/.test(tag),
    message: '<a-card> 用了 header=，Arco 用 title=（否则卡片标题不渲染）',
  },
  {
    id: 'form-item-required-mark',
    tag: 'a-form-item',
    test: (tag) => /(^|\s)required-mark([\s/>]|$)/.test(tag),
    message: '<a-form-item> 用了 required-mark，Arco 用 required（否则必填星号不显示）',
  },
  {
    id: 'radio-group-variant',
    tag: 'a-radio-group',
    test: (tag) => /(^|\s)variant\s*=/.test(tag),
    message: '<a-radio-group> 用了 variant=，Arco 用 type="button"（分段按钮形态）',
  },
  {
    id: 'drawer-close-on-overlay',
    tag: 'a-drawer',
    test: (tag) => /(^|\s):?close-on-overlay-click\s*=/.test(tag),
    message: '<a-drawer> 用了 close-on-overlay-click=，Arco 用 :mask-closable=',
  },
  {
    id: 'spin-show-overlay',
    tag: 'a-spin',
    test: (tag) => /(^|\s)show-overlay([\s/>]|$)/.test(tag),
    message: '<a-spin> 用了 show-overlay（TDesign 专有）；Arco 的 Spin 默认就是遮罩，删掉即可',
  },
  {
    id: 'skeleton-row-col',
    tag: 'a-skeleton',
    test: (tag) => /(^|\s):?row-col\s*=/.test(tag),
    message: '<a-skeleton> 用了 row-col=，Arco 用 <a-skeleton-line :rows :line-height :widths />',
  },
  {
    id: 'modal-closed',
    tag: 'a-modal',
    test: (tag) => /(^|\s)@closed\s*=/.test(tag),
    message: '<a-modal> 用了 @closed=，Arco 的事件是 @close=',
  },
];

const KEBAB_ICON = /<([a-z][a-z0-9-]*-icon)\b/g;
const SHARED_TDESIGN = /@caiwu\/shared\/user-v3/;

function walk(dir, out = []) {
  if (!existsSync(dir)) return out;
  for (const name of readdirSync(dir)) {
    const full = path.join(dir, name);
    const st = statSync(full);
    if (st.isDirectory()) walk(full, out);
    else if (EXTENSIONS.has(path.extname(name))) out.push(full);
  }
  return out;
}

const violations = [];
const files = SCAN_DIRS.flatMap((d) => walk(path.join(root, d)));

for (const file of files) {
  const source = readFileSync(file, 'utf8');
  const rel = path.relative(root, file).replace(/\\/g, '/');
  const lines = source.split('\n');

  const lineOf = (index) => source.slice(0, index).split('\n').length;

  // 文档注释里描述的「反例写法」不应被当成实际违规：去掉块注释与行注释后再做标签匹配，
  // 但行号仍按原文计算。
  const code = source.replace(/\/\*[\s\S]*?\*\//g, (m) => m.replace(/[^\n]/g, ' '));

  for (const rule of RULES) {
    for (const match of findTags(code, rule.tag)) {
      if (rule.test(match[0])) {
        violations.push({ file: rel, line: lineOf(match.index), rule: rule.id, message: rule.message });
      }
    }
  }

  // kebab 图标：名字必须能映射到 Arco 真实导出（Icon + PascalCase），否则渲染为空
  for (const match of code.matchAll(KEBAB_ICON)) {
    const kebab = match[1];
    const pascal = kebab
      .split('-')
      .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
      .join('')
      .replace(/^Icon/, '');
    const candidates = [`Icon${pascal}`];
    // add → IconPlus、browse → IconEye、chevron-left → IconLeft 这类语义改名无法静态推断，
    // 因此只要该 kebab 名不是「Icon+原名」的真实导出，就要求显式改为 PascalCase 组件写法。
    if (!candidates.some((name) => iconExports.has(name))) {
      violations.push({
        file: rel,
        line: lineOf(match.index),
        rule: 'kebab-icon',
        message: `<${kebab}> 是 kebab 图标标签，项目未开 resolveIcons，会渲染为空；请改为显式 import 的 <${candidates[0]}>（该名在 Arco 图标库${iconExports.has(candidates[0]) ? '存在' : '不存在，需按语义改名为真实图标'}）`,
      });
    }
  }

  // 管理端不得引 shared 的 TDesign 组件目录
  if (SHARED_TDESIGN.test(code)) {
    violations.push({
      file: rel,
      line: lineOf(code.search(SHARED_TDESIGN)),
      rule: 'shared-tdesign',
      message: '管理端引用了 @caiwu/shared/user-v3（TDesign 组件），在 Arco 端会渲染成未解析元素；请改用本地 src/components 实现',
    });
  }

  if (verbose) console.log(`scanned ${rel} (${lines.length} lines)`);
}

if (violations.length === 0) {
  console.log(`✅ check-arco-props: ${files.length} 个文件通过，未发现 Arco 属性误用。`);
  process.exit(0);
}

console.error(`❌ check-arco-props: 发现 ${violations.length} 处 Arco 属性误用（静默失效风险）：\n`);
for (const v of violations) {
  console.error(`  ${v.file}:${v.line}  [${v.rule}]`);
  console.error(`    ${v.message}`);
}
console.error(`\n修复口径见 docs/设计文档/前端/管理端页面ArcoPro重构-2026-11-12.md §2.1 与 §4.4。`);
process.exit(1);
