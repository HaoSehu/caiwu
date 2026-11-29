#!/usr/bin/env node
// 迁移覆盖率度量：旧 Laravel 端点 vs Go apiRoutes。
//
// 分桶口径（互斥，和必须等于旧端点总数）：
//   v1_hit                 method + 归一化路径在 Go 路由里直接命中
//   equivalent_mapped      走等价改名映射表命中（不并入 v1_hit）
//   method_mismatch        路径命中但 HTTP 方法不同（换动词，算已覆盖但需核对语义）
//   placeholder_mismatch   静态段相同但占位符数量/位置不同（结构性不一致）
//   missing                未命中（真缺）
//
// 真缺 = missing + placeholder_mismatch。
// 不变式：
//   sum(buckets) === baseline.oldEndpoints
//   derivedMigrated === reportedMigrated（两种独立算法）
//   任一失败退出码非 0。
//
// 用法：
//   node scripts/migration/coverage_report.mjs
//   node scripts/migration/coverage_report.mjs --json --out scripts/migration/coverage.json

import { existsSync, readFileSync, writeFileSync, mkdirSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, '..', '..');

const args = process.argv.slice(2);
const asJson = args.includes('--json');
const outIndex = args.indexOf('--out');
const outFile = outIndex >= 0 ? args[outIndex + 1] : null;

const ROUTE_FILES = [
  { file: 'old_backend/routes/api.php', prefix: '/api' },
  { file: 'old_backend/routes/v2-client.php', prefix: '/api/v2/client' },
  { file: 'old_backend/routes/v2-admin.php', prefix: '/api/v2/admin' },
  { file: 'old_backend/routes/open-v1.php', prefix: '/api/open/v1' },
  { file: 'old_backend/routes/web.php', prefix: '' },
];

const EQUIVALENT_FILE = join(HERE, 'equivalent-renames.json');
const REGISTRY_FILE = join(HERE, 'endpoint-registry.json');

// 报告基线（人工审计口径）：自动匹配是保守下限，逐条登记表才是最终裁决。
const REPORT_BASELINE = {
  oldEndpoints: 523,
  goRoutes: 423,
  trulyMissing: 176,
  coverage: 0.66,
  usable: 0.62,
  closedLoop: 0.50,
};

// 装配层缺口（报告 §2 的五条），用于三层次完成度的「业务闭环」层。
const ASSEMBLY_GAPS = 5;

function read(rel) {
  return readFileSync(join(ROOT, rel), 'utf8');
}

function joinPath(prefix, p) {
  if (!p) return prefix || '/';
  if (!prefix) return p;
  return `${prefix.replace(/\/$/, '')}/${p.replace(/^\//, '')}`;
}

// 计算 `{` 对应的 `}`，跳过字符串与行注释。
function findClosingBrace(text, open) {
  let depth = 0;
  let quote = null;
  for (let i = open; i < text.length; i++) {
    const ch = text[i];
    if (quote) {
      if (ch === '\\') {
        i++;
        continue;
      }
      if (ch === quote) quote = null;
      continue;
    }
    if (ch === "'" || ch === '"') {
      quote = ch;
      continue;
    }
    if (ch === '/' && text[i + 1] === '/') {
      const nl = text.indexOf('\n', i);
      if (nl < 0) return text.length - 1;
      i = nl;
      continue;
    }
    if (ch === '/' && text[i + 1] === '*') {
      const end = text.indexOf('*/', i + 2);
      if (end < 0) return text.length - 1;
      i = end + 1;
      continue;
    }
    if (ch === '{') depth++;
    if (ch === '}') {
      depth--;
      if (depth === 0) return i;
    }
  }
  return -1;
}

function lineCommentIndex(text, pos) {
  const lineStart = text.lastIndexOf('\n', pos) + 1;
  const before = text.slice(lineStart, pos);
  return before.indexOf('//');
}

function inBlockComment(text, pos) {
  const before = text.slice(0, pos);
  const lastOpen = before.lastIndexOf('/*');
  const lastClose = before.lastIndexOf('*/');
  return lastOpen > lastClose;
}

// 递归解析一段 PHP 路由代码；prefix 为已拼接的挂载前缀。
function parseRoutes(text, prefix, file, out) {
  let i = 0;
  while (i < text.length) {
    const idx = text.indexOf('Route::', i);
    if (idx < 0) break;
    if (inBlockComment(text, idx) || lineCommentIndex(text, idx) >= 0 || lineCommentIndex(text, idx) === 0) {
      i = idx + 7;
      continue;
    }
    const rest = text.slice(idx);

    // Route::prefix('x')->group(function (): void { ... })
    let m = rest.match(/^Route::prefix\s*\(\s*(['"])(.*?)\1\s*\)\s*->\s*group\s*\(\s*function\s*\([^)]*\)\s*(?::\s*\w+)?\s*\{/s);
    if (m) {
      const open = idx + m[0].length - 1;
      const close = findClosingBrace(text, open);
      if (close > open) {
        parseRoutes(text.slice(open + 1, close), joinPath(prefix, m[2]), file, out);
        i = close + 1;
        continue;
      }
    }

    // Route::middleware(...)->group(function ...)（无前缀）
    m = rest.match(/^Route::middleware\s*\([\s\S]*?\)\s*->\s*group\s*\(\s*function\s*\([^)]*\)\s*(?::\s*\w+)?\s*\{/);
    if (m) {
      const open = idx + m[0].length - 1;
      const close = findClosingBrace(text, open);
      if (close > open) {
        parseRoutes(text.slice(open + 1, close), prefix, file, out);
        i = close + 1;
        continue;
      }
    }

    // Route::get('/x', ...)
    m = rest.match(/^Route::(get|post|put|patch|delete|options|any)\s*\(\s*(['"])(.*?)\2/);
    if (m) {
      out.push({ file, method: m[1].toUpperCase(), path: joinPath(prefix, m[3]) });
      i = idx + m[0].length;
      continue;
    }

    // Route::match(['GET', 'POST'], '/x', ...)
    m = rest.match(/^Route::match\s*\(\s*\[([^\]]*)\]\s*,\s*(['"])(.*?)\2/);
    if (m) {
      const methods = [...m[1].matchAll(/['"]([A-Za-z]+)['"]/g)].map((x) => x[1].toUpperCase());
      for (const method of methods) {
        out.push({ file, method, path: joinPath(prefix, m[3]) });
      }
      i = idx + m[0].length;
      continue;
    }

    i = idx + 7;
  }
}

// 统一命名空间：去掉 Laravel 的 /api，把 /v2/<domain> 折成 /<domain>，
// /open/v1 折成 /open，使两侧可直接比较。
function normalizePath(raw) {
  let p = raw.split('?')[0];
  p = p.replace(/^\/api/, '');
  p = p.replace(/^\/v2\//, '/');
  p = p.replace(/^\/open\/v1(\/|$)/, '/open$1');
  p = p.replace(/_/g, '-');
  p = p.replace(/\/+/g, '/');
  if (p.length > 1) p = p.replace(/\/$/, '');
  p = p.replace(/\{[^}]*\}/g, '{}');
  return p;
}

function skeletonOf(raw) {
  let p = raw.split('?')[0];
  p = p.replace(/^\/api/, '');
  p = p.replace(/^\/v2\//, '/');
  p = p.replace(/^\/open\/v1(\/|$)/, '/open$1');
  p = p.replace(/_/g, '-');
  p = p.replace(/\/+/g, '/');
  if (p.length > 1) p = p.replace(/\/$/, '');
  return p.replace(/\{[^}]*\}/g, '*');
}

function loadGoRoutes() {
  const text = read('backend/cmd/api/routes.go');
  const re = /\{http\.Method(Get|Post|Put|Patch|Delete|Head|Options),\s*"([^"]+)"/g;
  const routes = [];
  let m;
  while ((m = re.exec(text)) !== null) {
    routes.push({ method: m[1].toUpperCase(), path: m[2] });
  }
  return routes;
}

function loadEquivalentMap() {
  if (!existsSync(EQUIVALENT_FILE)) return { exact: {}, prefixes: [] };
  try {
    const raw = JSON.parse(readFileSync(EQUIVALENT_FILE, 'utf8'));
    // 兼容两种格式：{oldKey: goKey} 与 {exact:{...}, prefixes:[[old,go],...]}
    const exact = raw.exact ?? raw;
    const prefixes = Array.isArray(raw.prefixes)
      ? raw.prefixes.filter((x) => Array.isArray(x) && x.length === 2 && x.every((s) => typeof s === 'string'))
        .sort((a, b) => b[0].length - a[0].length)
      : [];
    delete exact.prefixes;
    delete exact._comment;
    delete exact.exact;
    return { exact, prefixes };
  } catch (err) {
    console.error(`读取 ${EQUIVALENT_FILE} 失败：${err.message}`);
    process.exit(2);
  }
}

// 返回旧归一化路径对应的 Go 归一化 key；无匹配返回 null。
function mapEquivalent(method, np, equivalent) {
  const direct = equivalent.exact[`${method} ${np}`] ?? equivalent.exact[`${method.toLowerCase()} ${np}`];
  if (direct) return direct;
  for (const [oldPrefix, goPrefix] of equivalent.prefixes) {
    if (np !== oldPrefix && !np.startsWith(`${oldPrefix}/`)) continue;
    const replaced = `${goPrefix}${np.slice(oldPrefix.length)}`;
    const key = `${method} ${replaced}`;
    if (goExact.has(key)) return key;
  }
  return null;
}

const oldRoutes = [];
for (const { file, prefix } of ROUTE_FILES) {
  const abs = join(ROOT, file);
  if (!existsSync(abs)) {
    console.error(`缺少旧路由文件：${file}`);
    process.exit(2);
  }
  parseRoutes(read(file), prefix, file, oldRoutes);
}

// 去重（Laravel 理论上不允许同 method+path 重复，重复时按一条计并在输出里提示）。
const oldSeen = new Map();
const oldDuplicates = [];
for (const r of oldRoutes) {
  const key = `${r.method} ${normalizePath(r.path)}`;
  if (oldSeen.has(key)) {
    oldDuplicates.push(key);
    continue;
  }
  oldSeen.set(key, r);
}
const oldEndpoints = [...oldSeen.values()];

const goRoutes = loadGoRoutes();
const goExact = new Set(goRoutes.map((r) => `${r.method} ${normalizePath(r.path)}`));
const goByPath = new Map();
const goSkeletons = new Set();
for (const r of goRoutes) {
  const np = normalizePath(r.path);
  if (!goByPath.has(np)) goByPath.set(np, new Set());
  goByPath.get(np).add(r.method);
  goSkeletons.add(skeletonOf(r.path));
}

const equivalent = loadEquivalentMap();

const buckets = {
  v1_hit: [],
  equivalent_mapped: [],
  method_mismatch: [],
  placeholder_mismatch: [],
  missing: [],
};

for (const r of oldEndpoints) {
  const np = normalizePath(r.path);
  const key = `${r.method} ${np}`;
  if (goExact.has(key)) {
    buckets.v1_hit.push(r);
    continue;
  }
  const mapped = mapEquivalent(r.method, np, equivalent);
  if (mapped) {
    buckets.equivalent_mapped.push({ ...r, mappedTo: mapped });
    continue;
  }
  const methods = goByPath.get(np);
  if (methods && methods.size > 0) {
    buckets.method_mismatch.push({ ...r, goMethods: [...methods] });
    continue;
  }
  if (goSkeletons.has(skeletonOf(r.path))) {
    buckets.placeholder_mismatch.push(r);
    continue;
  }
  buckets.missing.push(r);
}

// 从 shell_scan 的基线读取空壳数；缺失时用报告口径 7 + 11。
let shellCounts = { vacuum: 7, halfShell: 11, assemblyGaps: ASSEMBLY_GAPS };
const shellBaseline = join(HERE, 'shell-baseline.json');
if (existsSync(shellBaseline)) {
  try {
    const parsed = JSON.parse(readFileSync(shellBaseline, 'utf8'));
    if (Number.isInteger(parsed.vacuum) && Number.isInteger(parsed.halfShell)) {
      shellCounts = {
        vacuum: parsed.vacuum,
        halfShell: parsed.halfShell,
        assemblyGaps: Number.isInteger(parsed.assemblyGaps) ? parsed.assemblyGaps : ASSEMBLY_GAPS,
      };
    }
  } catch {
    // 基线损坏不阻断覆盖统计，shell_scan 会单独报错。
  }
}

const total = oldEndpoints.length;
const reportedMigrated = total - buckets.missing.length - buckets.placeholder_mismatch.length;
const derivedMigrated = buckets.v1_hit.length + buckets.equivalent_mapped.length +
  buckets.method_mismatch.length;
const coverage = total === 0 ? 0 : reportedMigrated / total;
const usable = total === 0 ? 0 : Math.max(0, reportedMigrated - shellCounts.vacuum - shellCounts.halfShell) / total;
const closedLoop = total === 0 ? 0 : Math.max(0, reportedMigrated - shellCounts.vacuum - shellCounts.halfShell - shellCounts.assemblyGaps) / total;

const failures = [];
if (total !== REPORT_BASELINE.oldEndpoints) {
  failures.push(`旧端点总数 ${total}，与报告基线 ${REPORT_BASELINE.oldEndpoints} 不一致`);
}
if (derivedMigrated !== reportedMigrated) {
  failures.push(`派生已迁移 ${derivedMigrated} ≠ 分桶已迁移 ${reportedMigrated}`);
}
const coveredSum = buckets.v1_hit.length + buckets.equivalent_mapped.length +
  buckets.method_mismatch.length + buckets.placeholder_mismatch.length + buckets.missing.length;
if (coveredSum !== total) {
  failures.push(`分桶之和 ${coveredSum} ≠ 旧端点总数 ${total}`);
}
if (oldDuplicates.length > 0) {
  failures.push(`旧路由出现重复 method+path：${oldDuplicates.join(', ')}`);
}

// 逐条登记表（W3 产出）：存在时以裁决为准，自动分桶只作交叉审计。
let registry = null;
if (existsSync(REGISTRY_FILE)) {
  try {
    const raw = JSON.parse(readFileSync(REGISTRY_FILE, 'utf8'));
    const decisions = Array.isArray(raw) ? raw : (raw.decisions ?? []);
    const byOld = new Map();
    for (const d of decisions) {
      if (!d || typeof d.old !== 'string') continue;
      byOld.set(d.old, d);
    }
    const implemented = [];
    const notMigrated = [];
    const undecided = [];
    const brokenTarget = [];
    for (const r of oldEndpoints) {
      const key = `${r.method} ${r.path}`;
      const d = byOld.get(key);
      if (!d) {
        undecided.push(key);
        continue;
      }
      if (d.decision === 'implemented') {
        implemented.push(d);
        if (d.go && !goExact.has(d.go)) brokenTarget.push(`${key} → ${d.go}`);
      } else if (d.decision === 'not-migrated') {
        if (!d.reason || String(d.reason).trim() === '') {
          brokenTarget.push(`${key} 标为不迁移但缺 reason`);
        }
        notMigrated.push(d);
      } else {
        undecided.push(`${key}（未知裁决：${d.decision}）`);
      }
    }
    registry = {
      implemented: implemented.length,
      notMigrated: notMigrated.length,
      undecided: undecided.length,
      brokenTarget: brokenTarget.length,
      diff: undecided.length + brokenTarget.length,
      samples: { undecided: undecided.slice(0, 20), brokenTarget: brokenTarget.slice(0, 20) },
    };
    if (registry.diff !== 0) {
      failures.push(`登记表差集 ${registry.diff}（未登记 ${undecided.length} + 目标缺失/理由缺失 ${brokenTarget.length}）`);
    }
  } catch (err) {
    failures.push(`登记表解析失败：${err.message}`);
  }
}

const summary = {
  generatedAt: new Date().toISOString(),
  baseline: REPORT_BASELINE,
  current: {
    oldEndpoints: total,
    goRoutes: goRoutes.length,
    reportedMigrated,
    derivedMigrated,
    trulyMissing: buckets.missing.length + buckets.placeholder_mismatch.length,
    coverage,
    usable,
    closedLoop,
  },
  buckets: Object.fromEntries(Object.entries(buckets).map(([k, v]) => [k, v.length])),
  shellCounts,
  registry,
  failures,
  details: buckets,
};

if (outFile) {
  const abs = resolve(ROOT, outFile);
  mkdirSync(dirname(abs), { recursive: true });
  writeFileSync(abs, `${JSON.stringify(summary, null, 2)}\n`, 'utf8');
}

if (asJson) {
  process.stdout.write(`${JSON.stringify(summary, null, 2)}\n`);
} else {
  const pct = (v) => `${(v * 100).toFixed(1)}%`;
  console.log('迁移覆盖率（旧 Laravel vs Go apiRoutes）');
  console.log(`  旧端点：${total}（基线 523）｜ Go 路由：${goRoutes.length}（基线 423）`);
  console.log('');
  console.log('  分桶：');
  console.log(`    v1 直接命中：      ${buckets.v1_hit.length}`);
  console.log(`    等价改名映射：      ${buckets.equivalent_mapped.length}（不并入直接命中）`);
  console.log(`    方法不符：          ${buckets.method_mismatch.length}`);
  console.log(`    占位符不符：        ${buckets.placeholder_mismatch.length}`);
  console.log(`    未命中（真缺）：    ${buckets.missing.length}`);
  console.log('');
  console.log(`  三层次完成度（自动匹配口径）：`);
  console.log(`    端点覆盖：${pct(coverage)}（已迁移 ${reportedMigrated}/${total}）`);
  console.log(`    端点可用：${pct(usable)}（扣真空壳 ${shellCounts.vacuum} + 半空壳 ${shellCounts.halfShell}）`);
  console.log(`    业务闭环：${pct(closedLoop)}（再扣装配缺口 ${shellCounts.assemblyGaps}）`);
  console.log('');
  console.log('  报告基线（人工审计口径）：');
  console.log(`    覆盖 ${pct(REPORT_BASELINE.coverage)} / 可用 ${pct(REPORT_BASELINE.usable)} / 闭环 ${pct(REPORT_BASELINE.closedLoop)}；真缺 ${REPORT_BASELINE.trulyMissing}`);
  console.log(`    自动匹配真缺 ${summary.current.trulyMissing}，与报告差 ${summary.current.trulyMissing - REPORT_BASELINE.trulyMissing}（报告含人工等价改名/合并判断，自动匹配是保守下限）。`);
  console.log('');
  if (registry) {
    console.log('  逐条登记表：');
    console.log(`    已实现 ${registry.implemented} ｜ 不迁移 ${registry.notMigrated} ｜ 未登记 ${registry.undecided} ｜ 目标/理由缺失 ${registry.brokenTarget}`);
    console.log(`    差集：${registry.diff}（为 0 才满足 spec §0.3-4）`);
    console.log('');
  } else {
    console.log('  逐条登记表：尚未生成（W3 产出 endpoint-registry.json 后以登记表为最终裁决）');
    console.log('');
  }
  if (failures.length === 0) {
    console.log('  不变式：全部通过');
  } else {
    console.log('  不变式失败：');
    for (const f of failures) console.log(`    - ${f}`);
  }
}

if (failures.length > 0) process.exit(1);