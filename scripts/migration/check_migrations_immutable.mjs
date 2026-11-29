#!/usr/bin/env node
// 迁移不可变性检查：000001–000049 已应用，永不修改/删除/改名；新增从 000050 起。
//
// 判据是内容哈希清单（frozen-migrations.json），不依赖 git 基线：
//   - 冻结区间文件缺失 → 删除；
//   - 冻结区间文件哈希变化 → 修改；
//   - 冻结区间出现清单外文件 → 把新迁移塞进历史编号。
// 编号 >= 000050 的新增文件允许，不在此脚本登记（由 sqlc/迁移评审覆盖）。
//
// 用法：
//   node scripts/migration/check_migrations_immutable.mjs           # 校验
//   node scripts/migration/check_migrations_immutable.mjs --freeze  # 重新生成清单（仅在明确批准时）

import { createHash } from 'node:crypto';
import { existsSync, readFileSync, readdirSync, writeFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, '..', '..');
const MIGRATIONS_DIR = join(ROOT, 'backend', 'db', 'migrations');
const FROZEN_FILE = join(HERE, 'frozen-migrations.json');
const FROZEN_MAX = 49;

const freeze = process.argv.includes('--freeze');
const MIGRATION_RE = /^(\d{6})_.*\.(up|down)\.sql$/;

function sha256(abs) {
  return createHash('sha256').update(readFileSync(abs)).digest('hex');
}

function scan() {
  const files = [];
  for (const name of readdirSync(MIGRATIONS_DIR)) {
    const m = name.match(MIGRATION_RE);
    if (!m) continue;
    files.push({ name, num: Number(m[1]), hash: sha256(join(MIGRATIONS_DIR, name)) });
  }
  return files;
}

const files = scan();
const frozen = files.filter((f) => f.num <= FROZEN_MAX);
const future = files.filter((f) => f.num > FROZEN_MAX);

if (freeze) {
  const map = Object.fromEntries(frozen.map((f) => [f.name, f.hash]));
  writeFileSync(FROZEN_FILE, `${JSON.stringify(map, Object.keys(map).sort(), 2)}\n`, 'utf8');
  console.log(`已生成冻结清单：${Object.keys(map).length} 个文件（000001–${String(FROZEN_MAX).padStart(6, '0')}）`);
  process.exit(0);
}

if (!existsSync(FROZEN_FILE)) {
  console.error(`缺少冻结清单 ${FROZEN_FILE}；先运行 --freeze（需明确批准）`);
  process.exit(2);
}

const expected = JSON.parse(readFileSync(FROZEN_FILE, 'utf8'));
const failures = [];

for (const [name, hash] of Object.entries(expected)) {
  const actual = frozen.find((f) => f.name === name);
  if (!actual) {
    failures.push(`已应用迁移被删除：${name}`);
    continue;
  }
  if (actual.hash !== hash) {
    failures.push(`已应用迁移被修改：${name}`);
  }
}
for (const f of frozen) {
  if (!(f.name in expected)) {
    failures.push(`新增迁移使用了冻结编号：${f.name}（必须从 000050 起）`);
  }
}

if (failures.length > 0) {
  console.error('迁移不可变性检查失败：');
  for (const f of failures) console.error(`  - ${f}`);
  process.exit(1);
}

console.log(`迁移不可变性检查通过：冻结区间 ${Object.keys(expected).length} 个文件未变；000050+ 新迁移 ${future.length} 个`);
for (const f of future) console.log(`  + ${f.name}`);