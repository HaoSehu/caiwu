import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const scriptDirectory = path.dirname(fileURLToPath(import.meta.url));
const repositoryRoot = path.resolve(scriptDirectory, '..', '..');
const buildScript = path.join(scriptDirectory, 'build_frontends.mjs');

function run(args) {
  return spawnSync(process.execPath, [buildScript, ...args], {
    cwd: repositoryRoot,
    encoding: 'utf8',
  });
}

// 默认 dry-run：构建目标为全部三个前端
{
  const result = run(['--dry-run']);
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /构建目标: admin, www, console/);
}

// --target 逐个
for (const target of ['admin', 'www', 'console']) {
  const result = run(['--dry-run', '--target', target]);
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, new RegExp(`构建目标: ${target}`));
}

// 非法 --target 报错
{
  const result = run(['--dry-run', '--target', 'unknown']);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr, /--target 只能是 all、admin、www 或 console/);
}

// 不支持的参数报错（如已废弃的 --env）
{
  const result = run(['--dry-run', '--env', 'production']);
  assert.notEqual(result.status, 0);
  assert.match(result.stderr, /不支持的参数/);
}

// 体积门禁：预算表存在，admin 单桶阈值与 vite.config.ts 注释口径一致，
// console 单桶阈值是以实测基线放宽 15% 的防膨胀哨兵（审查条目 P2-1）。
{
  const budgetModule = await import('./frontend_budget.mjs');
  assert.equal(typeof budgetModule.checkFrontendBudget, 'function', '体积门禁需导出 checkFrontendBudget');
  assert.equal(budgetModule.CHUNK_BUDGETS.admin, 700 * 1000, 'admin 单分片预算应对齐 frontend-admin-v4 的实测基线');
  assert.equal(budgetModule.CHUNK_BUDGETS.console, 1120 * 1000, 'console 单分片预算应是 972,583 B 基线放宽 15% 后的哨兵值');
  assert.ok(
    budgetModule.CHUNK_BUDGETS.console > 972583,
    'console 单分片预算必须高于当前实测 972,583 B，否则门禁会在健康构建上直接误报',
  );
  // 单分片预算：三端都要有。历史上 www 缺这一条，chunkChecks 被 .filter((check) => check.budget)
  // 静默过滤，单分片膨胀只能靠首屏汇总吸收，等于没有闸。
  assert.deepEqual(
    Object.keys(budgetModule.CHUNK_BUDGETS).sort(),
    ['admin', 'console', 'www'],
    '三端都必须配置单分片预算，否则该项检查会被 filter 静默跳过',
  );
  assert.ok(
    budgetModule.CHUNK_BUDGETS.www > 154414,
    'www 单分片预算必须高于当前实测最大分片（应用代码 index-*.js 154,414 B；迁移前该位置是 vendor-vue 153,833 B），否则门禁会在健康构建上误报',
  );
  assert.deepEqual(Object.keys(budgetModule.FIRST_SCREEN_BUDGETS).sort(), ['admin', 'console', 'www']);
  // CSS 分片预算：三端都要有，且必须高于当前实测最大单文件，否则健康构建会误报（审查条目 P3-4）。
  assert.deepEqual(Object.keys(budgetModule.CSS_CHUNK_BUDGETS).sort(), ['admin', 'console', 'www']);
  // admin 基线随 v4 重建更新：实测最大 CSS 分片 180,373 B
  const cssBaselines = { admin: 180373, console: 264090, www: 45961 };
  Object.entries(cssBaselines).forEach(([name, baseline]) => {
    assert.ok(
      budgetModule.CSS_CHUNK_BUDGETS[name] > baseline,
      `${name} 的 CSS 分片预算必须高于当前实测 ${baseline} B，否则门禁会在健康构建上误报`,
    );
  });
  // 预算必须低于优化前基线 605,762 B，否则「优化收益被整体回退」不会被这道闸拦住（审查条目 P2-D）。
  assert.ok(
    budgetModule.FIRST_SCREEN_BUDGETS.admin < 605762,
    'admin 首屏预算必须低于优化前基线 605,762 B，才能真正守住按需引入的收益',
  );
}

// 体积门禁必须真的会拦：用足以超限的假产物验证「超限抛错」与「缺 name 抛错」。
// 没有这两条，P1-A 那类「传参缺失导致静默放行」在测试层永远发现不了（审查条目 P2-E）。
{
  const budgetModule = await import('./frontend_budget.mjs');
  const sandboxRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'caiwu-budget-'));
  const distDirectory = path.join(sandboxRoot, 'frontend-admin-v4', 'dist');
  const assetsDirectory = path.join(distDirectory, 'assets', 'js');
  fs.mkdirSync(assetsDirectory, { recursive: true });

  // 真随机字节：gzip 无法压缩，700,000 B 必然突破 admin 的 560,000 B 预算。
  // 注意不能用取模等伪随机序列——那类序列有明显周期，gzip 会压到几 KB，用例会假绿。
  const body = randomBytes(700 * 1000);
  fs.writeFileSync(path.join(assetsDirectory, 'oversized.js'), body);
  fs.writeFileSync(
    path.join(distDirectory, 'index.html'),
    '<!doctype html><html><head><script type="module" src="/assets/js/oversized.js"></script></head></html>',
  );

  assert.throws(
    () => budgetModule.checkFrontendBudget({ name: 'admin', directory: 'frontend-admin-v4' }, sandboxRoot),
    /首屏 gzip .* 超出预算/,
    '首屏超限时必须抛错，不能静默放行',
  );

  assert.throws(
    () => budgetModule.checkFrontendBudget({ directory: 'frontend-admin-v4' }, sandboxRoot),
    /未收到应用标识 name/,
    '缺少 name 时必须显式失败，避免预算查表落空后静默放行',
  );

  fs.rmSync(sandboxRoot, { recursive: true, force: true });

  // CSS 分片同样要被拦住：只查 assets/js 的实现会漏掉样式回退（审查条目 P3-4）。
  const cssSandboxRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'caiwu-budget-css-'));
  const cssDist = path.join(cssSandboxRoot, 'frontend-admin-v4', 'dist');
  const cssDirectory = path.join(cssDist, 'assets', 'css');
  fs.mkdirSync(cssDirectory, { recursive: true });
  fs.writeFileSync(path.join(cssDirectory, 'oversized.css'), randomBytes(400 * 1000));
  fs.writeFileSync(path.join(cssDist, 'index.html'), '<!doctype html><html><head></head><body></body></html>');
  assert.throws(
    () => budgetModule.checkFrontendBudget({ name: 'admin', directory: 'frontend-admin-v4' }, cssSandboxRoot),
    /样式分片 oversized\.css .* 超出预算/,
    'CSS 分片超限时必须抛错，否则样式回退能被首屏汇总吸收',
  );
  fs.rmSync(cssSandboxRoot, { recursive: true, force: true });
}

// 说明：原「TDesign resolver 目录表覆盖自检」随管理端迁 Arco 与 v3 删除而移除。
// 管理端的等价守卫已下沉到应用内：
//   - frontend-admin-v4/scripts/check-no-tdesign.mjs（禁止 TDesign 回流）
//   - frontend-admin-v4/scripts/check-arco-props.mjs（禁止 Arco 属性误用，静默失效）
// 两者由 `npm run verify:refactor` 串联执行。
// 其余 TDesign 端（frontend-user-v4-console）的 resolver 覆盖仍由该应用自身的
// scripts/check-tdesign-resolver.mjs 在 verify:refactor 中把关。

console.log('frontend build configuration tests passed');
