#!/usr/bin/env node
/**
 * 管理端 UI 体系防回退守卫（docs/FRONTEND.md §3）。
 *
 * 管理端已从 TDesign Vue Next 迁到 Arco Design Vue。本脚本拦截三类回退：
 *   1) 依赖或导入里再次出现 TDesign（包名、es 子路径、locale）；
 *   2) 模板里出现 <t-xxx> 标签或 .t-* 选择器；
 *   3) 样式里出现 --td-* 变量（管理端不再引仓库根 theme.css）。
 * 同时断言 @arco-design/web-vue 在依赖中，避免「删干净了但没装新框架」。
 *
 * 用法：node ./scripts/check-no-tdesign.mjs [--verbose]
 */
import { readFileSync, readdirSync, statSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(scriptDir, '..');
const verbose = process.argv.includes('--verbose');

const SCAN_DIRS = ['src', 'e2e', 'scripts'];
const SCAN_ROOT_FILES = ['vite.config.ts', 'package.json', 'index.html'];
const EXTENSIONS = new Set(['.ts', '.js', '.mjs', '.vue', '.less', '.scss', '.css', '.html', '.json']);

const RULES = [
  {
    id: 'tdesign-dependency',
    // 例外：`tdesign-starter-locale` 是 localStorage 的键名（用户已持久化的存量数据键），
    // 改名会让老用户的语言偏好丢失，因此只豁免这一个字面量，不放宽包名匹配。
    pattern: /["']tdesign-(vue-next|icons-vue-next)["']/,
    message: '依赖或导入中出现 tdesign 包',
  },
  {
    id: 'tdesign-import',
    pattern: /from\s+['"]tdesign-(vue-next|icons-vue-next)[/'" ]/,
    message: '从 tdesign 包导入',
  },
  {
    id: 'tdesign-tag',
    pattern: /<t-[a-z][a-z0-9-]*[\s/>]/,
    message: '模板中出现 <t-xxx> 标签',
  },
  {
    id: 'tdesign-class',
    pattern: /\.t-(table|button|card|tag|input|select|form|pagination|tabs|dialog|drawer|menu|layout|empty|loading|tooltip|popconfirm|dropdown|checkbox|radio|switch|date-picker|tree-select|skeleton|breadcrumb)\b/,
    message: '选择器中出现 .t-* 类名',
  },
  {
    id: 'tdesign-var',
    pattern: /--td-[a-z0-9-]+/,
    message: '样式中出现 --td-* 变量',
  },
];

// 仅豁免「描述迁移历史的注释行」这一种情况：注释里提到 TDesign 是为了说明为什么改成 Arco，
// 不构成代码依赖。判定条件收紧为「整行是注释」且「提到迁移/TDesign 字样」，
// 避免把真实违规（如 import 语句后跟行尾注释）也一并放过。
const IGNORE_LINE = /^\s*(?:\/\/|\*|<!--)[\s\S]*?(?:迁移|TDesign|tdesign)/;

function collectFiles(directory) {
  const output = [];
  let entries;
  try {
    entries = readdirSync(directory, { withFileTypes: true });
  } catch {
    return output;
  }

  for (const entry of entries) {
    if (entry.name === 'node_modules' || entry.name === 'dist' || entry.name === 'dist-e2e') continue;
    const full = path.join(directory, entry.name);
    if (entry.isDirectory()) {
      output.push(...collectFiles(full));
    } else if (EXTENSIONS.has(path.extname(entry.name))) {
      // 迁移工具与守卫自身必须提及 TDesign（映射表、规则定义），不参与扫描
      if (entry.name === 'td-to-arco-codemod.mjs' || entry.name === 'check-no-tdesign.mjs') continue;
      if (entry.name === 'fix-invalid-css-vars.cjs' || entry.name === 'migrate-e2e-selectors.cjs') continue;
      output.push(full);
    }
  }
  return output;
}

const files = [];
for (const dir of SCAN_DIRS) {
  files.push(...collectFiles(path.join(root, dir)));
}
for (const name of SCAN_ROOT_FILES) {
  const full = path.join(root, name);
  try {
    if (statSync(full).isFile()) files.push(full);
  } catch {
    // 文件不存在时跳过：根文件是可选扫描项
  }
}

const violations = [];

for (const file of files) {
  const content = readFileSync(file, 'utf8');
  const lines = content.split(/\r?\n/);
  lines.forEach((line, index) => {
    if (IGNORE_LINE.test(line)) return;
    for (const rule of RULES) {
      if (!rule.pattern.test(line)) continue;
      violations.push({
        file: path.relative(root, file).split(path.sep).join('/'),
        line: index + 1,
        rule: rule.id,
        message: rule.message,
        text: line.trim().slice(0, 160),
      });
      break;
    }
  });
}

// 断言新框架在场
const pkg = JSON.parse(readFileSync(path.join(root, 'package.json'), 'utf8'));
const deps = { ...pkg.dependencies, ...pkg.devDependencies };
if (!deps['@arco-design/web-vue']) {
  violations.push({
    file: 'package.json',
    line: 1,
    rule: 'arco-missing',
    message: '缺少 @arco-design/web-vue 依赖',
    text: JSON.stringify(pkg.dependencies || {}),
  });
}

if (verbose) {
  console.log(`扫描 ${files.length} 个文件`);
}

if (violations.length) {
  // 默认按文件汇总，便于按域推进；--verbose 时打印逐行明细
  const byFile = new Map();
  for (const item of violations) {
    byFile.set(item.file, (byFile.get(item.file) || 0) + 1);
  }

  console.error(`管理端 UI 防回退检查失败：${violations.length} 处，涉及 ${byFile.size} 个文件\n`);
  if (verbose) {
    for (const item of violations) {
      console.error(`  ${item.file}:${item.line}  [${item.rule}] ${item.message}`);
      console.error(`    ${item.text}`);
    }
  } else {
    for (const [file, count] of [...byFile.entries()].sort((a, b) => b[1] - a[1])) {
      console.error(`  ${String(count).padStart(4)} 处  ${file}`);
    }
    console.error('\n（加 --verbose 查看逐行明细）');
  }
  console.error('\n管理端必须使用 Arco Design Vue，不得回退到 TDesign（docs/FRONTEND.md §3）。');
  process.exit(1);
}

console.log(`管理端 UI 防回退检查通过（扫描 ${files.length} 个文件，无 TDesign 残留）。`);
