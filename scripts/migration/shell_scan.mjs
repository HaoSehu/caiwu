#!/usr/bin/env node
// 空壳端点扫描：结合装配点判定「恒失败 / 受理后必失败」，不依赖路由表。
//
// 基线来自 shell-baseline.json（报告 §4.1 / §4.2）：
//   真空壳 7 组；半空壳 11 组（其中 upstream 组含 2 个端点）。
// 每个条目都必须能在当前代码里找到证据；证据消失表示该空壳已被修复。
//
// 退出码：
//   默认：基线结构不合法（组数不符）或证据缺失 → 1；
//   --enforce-zero：还要求所有空壳都已修复（matched = 0），W3 收尾门禁用。

import { existsSync, readFileSync, readdirSync, statSync, writeFileSync, mkdirSync } from 'node:fs';
import { dirname, extname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, '..', '..');
const BASELINE_FILE = join(HERE, 'shell-baseline.json');

const args = process.argv.slice(2);
const enforceZero = args.includes('--enforce-zero');
const asJson = args.includes('--json');
const outIndex = args.indexOf('--out');
const outFile = outIndex >= 0 ? args[outIndex + 1] : null;

const failures = [];

if (!existsSync(BASELINE_FILE)) {
  console.error(`缺少空壳基线：${BASELINE_FILE}`);
  process.exit(2);
}

let baseline;
try {
  baseline = JSON.parse(readFileSync(BASELINE_FILE, 'utf8'));
} catch (err) {
  console.error(`空壳基线解析失败：${err.message}`);
  process.exit(2);
}

const items = Array.isArray(baseline.items) ? baseline.items : [];
const vacuum = items.filter((i) => i.kind === 'vacuum');
const halfShell = items.filter((i) => i.kind === 'halfShell');

if (vacuum.length !== baseline.vacuum) {
  failures.push(`真空壳组数 ${vacuum.length} ≠ 基线 ${baseline.vacuum}`);
}
if (halfShell.length !== baseline.halfShell) {
  failures.push(`半空壳组数 ${halfShell.length} ≠ 基线 ${baseline.halfShell}`);
}

function collectGoFiles(path) {
  if (!existsSync(path)) return [];
  const st = statSync(path);
  if (st.isFile()) return path.endsWith('.go') && !path.endsWith('_test.go') ? [path] : [];
  const out = [];
  for (const name of readdirSync(path)) {
    if (name === 'node_modules' || name === 'vendor') continue;
    out.push(...collectGoFiles(join(path, name)));
  }
  return out;
}

function matchesEvidence(evidence) {
  const abs = join(ROOT, evidence.file);
  const files = collectGoFiles(abs);
  if (files.length === 0) return { matched: false, reason: `文件/目录不存在或无可读 .go：${evidence.file}` };
  const re = new RegExp(evidence.pattern, 'm');
  for (const file of files) {
    const text = readFileSync(file, 'utf8');
    if (re.test(text)) {
      const line = text.split(/\r?\n/).findIndex((l) => re.test(l)) + 1;
      return { matched: true, at: `${file.slice(ROOT.length + 1).replace(/\\/g, '/')}:${line}` };
    }
  }
  return { matched: false, reason: `pattern 未命中：${evidence.file} :: ${evidence.pattern}` };
}

const results = [];
for (const item of items) {
  const evidences = Array.isArray(item.evidence) ? item.evidence : [];
  const hits = [];
  const misses = [];
  for (const ev of evidences) {
    const r = matchesEvidence(ev);
    if (r.matched) hits.push(r.at);
    else misses.push(r.reason);
  }
  results.push({
    id: item.id,
    kind: item.kind,
    endpoint: item.endpoint,
    matched: hits.length > 0,
    evidence: hits,
    missingEvidence: misses,
  });
}

const matched = results.filter((r) => r.matched);
const unmatched = results.filter((r) => !r.matched);

// 候选扫描：装配层的显式未接线/未实现标记，用于发现基线之外的新空壳。
const candidateFiles = [
  ...collectGoFiles(join(ROOT, 'backend', 'cmd', 'api')),
  ...collectGoFiles(join(ROOT, 'backend', 'cmd', 'adapter')),
];
const CANDIDATE_RE = /Unconfigured|UnavailableRemote|NotWired|NOT_IMPLEMENTED|not implemented|未接入|未实现/;
const candidates = [];
for (const file of candidateFiles) {
  const text = readFileSync(file, 'utf8');
  const lines = text.split(/\r?\n/);
  let count = 0;
  for (const line of lines) {
    if (CANDIDATE_RE.test(line)) count++;
  }
  if (count > 0) {
    candidates.push({ file: file.slice(ROOT.length + 1).replace(/\\/g, '/'), hits: count });
  }
}
candidates.sort((a, b) => b.hits - a.hits || a.file.localeCompare(b.file));

if (enforceZero && matched.length !== 0) {
  failures.push(`仍存在 ${matched.length} 组空壳（--enforce-zero 要求 0）`);
}

const endpointCount = items.reduce((n, i) => n + (i.endpoint.includes(' /') && i.endpoint.split(/\s*\+\s*/).length > 1 ? 2 : 1), 0);

const summary = {
  generatedAt: new Date().toISOString(),
  baseline: { vacuum: baseline.vacuum, halfShell: baseline.halfShell, assemblyGaps: baseline.assemblyGaps, groups: items.length },
  current: {
    groups: items.length,
    endpoints: endpointCount,
    matched: matched.length,
    unmatched: unmatched.length,
  },
  failures,
  results,
  candidates: candidates.slice(0, 40),
};

if (outFile) {
  const abs = resolve(ROOT, outFile);
  mkdirSync(dirname(abs), { recursive: true });
  writeFileSync(abs, `${JSON.stringify(summary, null, 2)}\n`, 'utf8');
}

if (asJson) {
  process.stdout.write(`${JSON.stringify(summary, null, 2)}\n`);
} else {
  console.log('空壳端点扫描（装配点证据）');
  console.log(`  基线：真空壳 ${baseline.vacuum} 组 ｜ 半空壳 ${baseline.halfShell} 组 ｜ 合计 ${items.length} 组 / ${endpointCount} 端点`);
  console.log(`  当前：命中 ${matched.length} 组 ｜ 证据消失 ${unmatched.length} 组`);
  console.log('');
  for (const r of results) {
    const mark = r.matched ? '命中' : '已消失';
    console.log(`    [${r.id}] ${mark} ${r.endpoint}`);
    if (r.matched) {
      for (const at of r.evidence) console.log(`         证据：${at}`);
    } else {
      for (const why of r.missingEvidence) console.log(`         ${why}`);
    }
  }
  console.log('');
  console.log(`  装配层未接线/未实现候选（前 ${Math.min(10, candidates.length)} 个文件）：`);
  for (const c of candidates.slice(0, 10)) console.log(`    ${c.hits}  ${c.file}`);
  console.log('');
  if (failures.length === 0) {
    console.log(enforceZero ? '  门禁：通过（空壳已清零）' : '  门禁：基线一致（--enforce-zero 在 W3 收尾启用）');
  } else {
    console.log('  门禁失败：');
    for (const f of failures) console.log(`    - ${f}`);
  }
}

if (failures.length > 0) process.exit(1);