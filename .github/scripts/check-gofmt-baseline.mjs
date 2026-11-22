// gofmt 基线一致性校验。
//
// 做两件事：
//   1. 清单外的 Go 文件必须符合 gofmt —— 新代码没有豁免
//   2. 清单内的条目必须仍然"欠着" —— 已经格式化或文件已删除却还留在清单里，失败
//
// 第 2 条是这套机制的关键。没有它，清单只会增长，慢慢变成
// "这些文件可以不遵守格式"的借口。
//
// 为什么不用 golangci-lint 的 gofmt：它的 exclude 是按文件排除的，但无法表达
// "这个条目应该被删掉了"。这里需要的是一致性检查，不是过滤。
//
// 用法：
//   node .github/scripts/check-gofmt-baseline.mjs
//   node .github/scripts/check-gofmt-baseline.mjs --self-test
//
// 退出码：0 = 通过；1 = 有违规；2 = 运行失败。

import { execFileSync, spawnSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import { dirname, join, relative, sep } from "node:path";
import { fileURLToPath } from "node:url";

const REPO_ROOT = join(dirname(fileURLToPath(import.meta.url)), "..", "..");
const BACKEND = join(REPO_ROOT, "backend");
const BASELINE_PATH = join(BACKEND, "gofmt-baseline.json");

/**
 * 列出 backend/ 下所有受版本控制的 .go 文件（相对 backend/，正斜杠）。
 * 用 git 而不是文件系统遍历：生成物、构建产物、临时文件不该进检查范围。
 * @returns {string[]}
 */
function listTrackedGoFiles() {
  const out = execFileSync("git", ["ls-files", "*.go"], {
    cwd: REPO_ROOT,
    encoding: "utf8",
    maxBuffer: 64 * 1024 * 1024,
  });
  return out
    .split("\n")
    .filter((line) => line.startsWith("backend/"))
    .map((line) => line.slice("backend/".length))
    .filter((line) => line.length > 0);
}

/**
 * 判断一个文件是否不符合 gofmt。
 *
 * 关键：从 **git 索引** 读取内容，而不是工作区。仓库声明了 eol=lf，
 * 索引里一律是 LF；Windows 工作区是 CRLF，直接对工作区文件跑 gofmt -l
 * 会把正确格式的文件也判为不合格。
 * @param {string} file 相对 backend/ 的路径
 * @returns {boolean} true 表示需要格式化
 */
function needsFormatting(file) {
  const content = execFileSync("git", ["show", `:backend/${file}`], {
    cwd: REPO_ROOT,
    maxBuffer: 64 * 1024 * 1024,
  });
  const result = spawnSync("gofmt", ["-l"], {
    input: content,
    encoding: "buffer",
  });
  if (result.error) {
    throw new Error(`无法执行 gofmt：${result.error.message}`);
  }
  if (result.status !== 0) {
    throw new Error(`gofmt 失败（${file}）：${result.stderr.toString()}`);
  }
  // gofmt -l 读 stdin 时会输出 "<standard input>"，非空即需要格式化
  return result.stdout.toString().trim().length > 0;
}

function readBaseline() {
  const parsed = JSON.parse(readFileSync(BASELINE_PATH, "utf8"));
  return new Set(parsed["文件"] ?? []);
}

// ---- 自测：用一个临时目录造两个文件，验证判定逻辑 ----
if (process.argv.includes("--self-test")) {
  const os = await import("node:os");
  const fs = await import("node:fs/promises");
  const tmp = await fs.mkdtemp(join(os.tmpdir(), "gofmt-baseline-test-"));
  const unformatted = "package x\n\nvar  A = 1\n";
  const formatted = "package x\n\nvar A = 1\n";
  const cases = [
    { name: "未格式化", src: unformatted, expect: true },
    { name: "已格式化", src: formatted, expect: false },
  ];
  let failed = 0;
  for (const testCase of cases) {
    const file = join(tmp, "x.go");
    await fs.writeFile(file, testCase.src);
    const result = spawnSync("gofmt", ["-l", file], { encoding: "utf8" });
    const actual = result.stdout.trim().length > 0;
    const ok = actual === testCase.expect;
    if (!ok) failed += 1;
    console.log(
      `${ok ? "PASS" : "FAIL"} ${testCase.name}：期望需格式化=${testCase.expect}，实际=${actual}`,
    );
  }
  await fs.rm(tmp, { recursive: true, force: true });
  process.exit(failed === 0 ? 0 : 1);
}

let baseline;
let tracked;
try {
  baseline = readBaseline();
  tracked = listTrackedGoFiles();
} catch (error) {
  console.error(error.message);
  process.exit(2);
}

const trackedSet = new Set(tracked);
const problems = [];

for (const file of tracked) {
  if (baseline.has(file)) continue;
  let dirty;
  try {
    dirty = needsFormatting(file);
  } catch (error) {
    console.error(error.message);
    process.exit(2);
  }
  if (dirty) {
    problems.push({
      kind: "未格式化",
      file,
      hint: `cd backend && gofmt -w ${file}`,
    });
  }
}

// 条目滞留：已格式化或文件已删除，但清单没删
for (const entry of baseline) {
  if (!trackedSet.has(entry)) {
    problems.push({
      kind: "条目滞留（文件已不存在）",
      file: entry,
      hint: `从 backend/gofmt-baseline.json 删除该行`,
    });
    continue;
  }
  let dirty;
  try {
    dirty = needsFormatting(entry);
  } catch (error) {
    console.error(error.message);
    process.exit(2);
  }
  if (!dirty) {
    problems.push({
      kind: "条目滞留（已格式化）",
      file: entry,
      hint: `从 backend/gofmt-baseline.json 删除该行`,
    });
  }
}

if (problems.length === 0) {
  console.log(
    `gofmt 检查通过：${tracked.length} 个文件，${baseline.size} 个已知欠账。`,
  );
  process.exit(0);
}

const fresh = problems.filter((p) => p.kind === "未格式化");
const stale = problems.filter((p) => p.kind !== "未格式化");

if (fresh.length > 0) {
  console.error(`gofmt 失败：${fresh.length} 个文件未格式化（不在基线内）。`);
  for (const item of fresh) {
    console.error(`  - ${item.file}\n    修复：${item.hint}`);
  }
}
if (stale.length > 0) {
  console.error(`gofmt 基线失同步：${stale.length} 个条目应被删除。`);
  for (const item of stale) {
    console.error(`  - ${item.file}（${item.kind}）\n    ${item.hint}`);
  }
}
console.error("说明见 backend/docs/gofmt-baseline.md。");
process.exit(1);
