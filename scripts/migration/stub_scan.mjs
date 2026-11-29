#!/usr/bin/env node
// 前端降级桩扫描：Promise.resolve / Promise.reject 与旧 /v2 字面量。
//
// 口径：
//   - 只扫 src，排除测试、类型声明、注释（块注释与行注释先剥离）；
//   - 一个 Promise.resolve/reject 调用计 1 个桩；
//   - 旧路径指非注释代码里的 "/v2/"（含模板字符串）；
//   - Flutter 端统计 api/v1 与 v2/client 的文件命中数，输出迁移率。
//
// 退出码：
//   默认始终为 0（W0 阶段只锚定基线）；
//   传 --enforce 时，三端桩不为 0 或 /v2 命中不为 0 则退出 1（W4 门禁用）。

import { existsSync, readFileSync, readdirSync, statSync, writeFileSync, mkdirSync } from 'node:fs';
import { dirname, extname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, '..', '..');

const args = process.argv.slice(2);
const enforce = args.includes('--enforce');
const asJson = args.includes('--json');
const outIndex = args.indexOf('--out');
const outFile = outIndex >= 0 ? args[outIndex + 1] : null;

const REPORT_BASELINE = {
  admin: 136,
  console: 12,
  www: 0,
  flutterV2Only: '100%',
};

const TARGETS = [
  { key: 'admin', label: '管理端', dir: 'frontend-admin-v4/src', exts: ['.ts', '.tsx', '.js', '.jsx', '.vue'] },
  { key: 'console', label: '会员端', dir: 'frontend-user-v4-console/src', exts: ['.ts', '.tsx', '.js', '.jsx', '.vue'] },
  { key: 'www', label: '官网', dir: 'frontend-user-v3-www/src', exts: ['.ts', '.tsx', '.js', '.jsx', '.vue'] },
];

const SKIP_DIRS = new Set(['node_modules', 'dist', 'build', '__tests__', '__mocks__', 'coverage']);
const SKIP_SUFFIX = ['.test.ts', '.test.tsx', '.test.js', '.spec.ts', '.spec.tsx', '.spec.js', '.d.ts'];

function walk(dir, exts, files = []) {
  if (!existsSync(dir)) return files;
  for (const name of readdirSync(dir)) {
    if (SKIP_DIRS.has(name)) continue;
    const abs = join(dir, name);
    const st = statSync(abs);
    if (st.isDirectory()) {
      walk(abs, exts, files);
      continue;
    }
    if (SKIP_SUFFIX.some((s) => name.endsWith(s))) continue;
    if (!exts.includes(extname(name))) continue;
    files.push(abs);
  }
  return files;
}

// 剥离注释，保留字符串内容（避免把字符串里的 // 当注释）；返回可统计文本。
function stripComments(source) {
  let out = '';
  let i = 0;
  let quote = null;
  while (i < source.length) {
    const ch = source[i];
    const next = source[i + 1];
    if (quote) {
      out += ch;
      if (ch === '\\') {
        out += source[i + 1] ?? '';
        i += 2;
        continue;
      }
      if (ch === quote) quote = null;
      i++;
      continue;
    }
    if (ch === "'" || ch === '"' || ch === '`') {
      quote = ch;
      out += ch;
      i++;
      continue;
    }
    if (ch === '/' && next === '/') {
      const nl = source.indexOf('\n', i);
      i = nl < 0 ? source.length : nl;
      continue;
    }
    if (ch === '/' && next === '*') {
      const end = source.indexOf('*/', i + 2);
      i = end < 0 ? source.length : end + 2;
      continue;
    }
    out += ch;
    i++;
  }
  return out;
}

// 从 openParen（指向 '('）取其配对右括号之间的内容，跳过字符串。
function extractCallArgs(text, openParen) {
  let depth = 0;
  let quote = null;
  for (let i = openParen; i < text.length; i++) {
    const ch = text[i];
    if (quote) {
      if (ch === '\\') {
        i++;
        continue;
      }
      if (ch === quote) quote = null;
      continue;
    }
    if (ch === "'" || ch === '"' || ch === '`') {
      quote = ch;
      continue;
    }
    if (ch === '(') depth++;
    if (ch === ')') {
      depth--;
      if (depth === 0) return text.slice(openParen + 1, i);
    }
  }
  return '';
}

const STUB_REJECT_WORDS = /(未提供|未接入|尚未|未实现|未接线|Go 未|已移除|暂不支持|not implemented|not supported)/i;
const STUB_RESOLVE_PATTERNS = [
  /^\{\s*\}/,
  /\blist\s*:\s*\[\s*\]/,
  /\b(?:data|items|rows|groups)\s*:\s*\[\s*\]/,
  /\btotal\s*:\s*0\b/,
  /\bavailable\s*:\s*0\b/,
  /\bupdated\s*:\s*0\b/,
  /\bcount\s*:\s*0\b/,
];

// 只认「降级桩」形态：空页/空列表/伪造零汇总，或带明确未实现文案的 reject。
// 正常的 Promise.resolve(cached) / Promise.resolve() 不计。
function countStubs(source) {
  const clean = stripComments(source);
  let stubs = 0;
  let v2 = 0;

  const re = /Promise\.(resolve|reject)\s*(?:<[^>]*>)?\s*\(/g;
  let m;
  while ((m = re.exec(clean)) !== null) {
    const open = clean.indexOf('(', m.index + m[0].length - 1);
    const rawArgs = extractCallArgs(clean, open).trim();
    if (m[1] === 'reject') {
      if (STUB_REJECT_WORDS.test(rawArgs)) stubs++;
      continue;
    }
    if (rawArgs === '[]' || rawArgs === '{}') {
      stubs++;
      continue;
    }
    if (STUB_RESOLVE_PATTERNS.some((p) => p.test(rawArgs))) {
      stubs++;
    }
  }

  const v2Match = clean.match(/["'`]\/v2\//g);
  v2 = v2Match ? v2Match.length : 0;
  return { stubs, v2 };
}

function rel(abs) {
  return abs.slice(ROOT.length + 1).replace(/\\/g, '/');
}

const result = {};
const failures = [];
const details = {};
for (const target of TARGETS) {
  const files = walk(join(ROOT, target.dir), target.exts);
  const perFile = [];
  let stubs = 0;
  let v2 = 0;
  for (const abs of files) {
    const { stubs: s, v2: v } = countStubs(readFileSync(abs, 'utf8'));
    if (s > 0) perFile.push({ file: rel(abs), stubs: s });
    stubs += s;
    v2 += v;
  }
  perFile.sort((a, b) => b.stubs - a.stubs || a.file.localeCompare(b.file));
  result[target.key] = { filesScanned: files.length, stubs, v2 };
  details[target.key] = perFile;
}

// Flutter：只统计，不按 JS 桩口径。
const flutterDir = join(ROOT, 'app_flutter', 'lib');
const flutter = { filesScanned: 0, v2Files: 0, v1Files: 0 };
if (existsSync(flutterDir)) {
  const dartFiles = walk(flutterDir, ['.dart']);
  flutter.filesScanned = dartFiles.length;
  for (const abs of dartFiles) {
    const text = stripComments(readFileSync(abs, 'utf8'));
    if (/\/v2\/client/.test(text)) flutter.v2Files++;
    if (/api\/v1/.test(text)) flutter.v1Files++;
  }
}

const baseline = REPORT_BASELINE;
const deltas = {
  admin: result.admin.stubs - baseline.admin,
  console: result.console.stubs - baseline.console,
  www: result.www.stubs - baseline.www,
};

if (enforce) {
  for (const key of ['admin', 'console', 'www']) {
    if (result[key].stubs !== 0) {
      failures.push(`${key} 端降级桩 ${result[key].stubs} 个（阈值 0）`);
    }
    if (result[key].v2 !== 0) {
      failures.push(`${key} 端 /v2 命中 ${result[key].v2} 处（阈值 0）`);
    }
  }
  if (flutter.v2Files > 0 && flutter.v1Files === 0) {
    failures.push('Flutter 仍 100% 依赖 /v2（见 W4-4 决策 ADR）');
  }
}

const summary = {
  generatedAt: new Date().toISOString(),
  baseline,
  current: { ...result, flutter },
  deltas,
  failures,
  details,
};

if (outFile) {
  const abs = resolve(ROOT, outFile);
  mkdirSync(dirname(abs), { recursive: true });
  writeFileSync(abs, `${JSON.stringify(summary, null, 2)}\n`, 'utf8');
}

if (asJson) {
  process.stdout.write(`${JSON.stringify(summary, null, 2)}\n`);
} else {
  console.log('前端降级桩扫描');
  for (const target of TARGETS) {
    const r = result[target.key];
    const base = baseline[target.key];
    const delta = r.stubs - base;
    const sign = delta > 0 ? '+' : '';
    console.log(`  ${target.label}：桩 ${r.stubs}（基线 ${base}，差 ${sign}${delta}）｜ /v2 ${r.v2}｜ 扫描 ${r.filesScanned} 文件`);
    if (details[target.key].length > 0) {
      for (const row of details[target.key].slice(0, 5)) {
        console.log(`      ${row.stubs}  ${row.file}`);
      }
    }
  }
  console.log(`  Flutter：${flutter.filesScanned} 个 Dart 文件｜/v2/client ${flutter.v2Files}｜api/v1 ${flutter.v1Files}（基线 ${baseline.flutterV2Only} 未迁移）`);
  console.log('');
  if (failures.length === 0) {
    console.log(enforce ? '  阈值：通过' : '  阈值：未启用（--enforce 在 W4 门禁启用）');
  } else {
    console.log('  阈值失败：');
    for (const f of failures) console.log(`    - ${f}`);
  }
}

if (failures.length > 0) process.exit(1);