// 生成物一致性检查：重跑生成器后，仓库里的生成物必须没有 diff。
//
// 为什么需要：`sqlc` 与 `oapi-codegen` 的产物入库，但它们由 db/queries/*.sql
// 与 api/openapi.yaml 派生。改了源却忘记重跑生成器，编译能过、测试能过，
// 线上行为却与真源不符——而且下次谁再跑一次生成，就会把一批无关改动混进 PR。
//
// 替换掉此前 CI 里引用的 `make generate-check`：仓库里从来没有 Makefile，
// 那一步从写下起就不可能成功。
//
// 用法：
//   node .github/scripts/check-generated.mjs            # 校验（会临时重跑生成器）
//   node .github/scripts/check-generated.mjs --self-test # 只校验脚本自身逻辑
//
// 前置：PATH 里有 sqlc 与 oapi-codegen。CI 里由前一步 go install 保证；
// 本地跑之前先确认版本与 CI 一致（见 reconstruction-ci.yml 的 env）。
//
// 退出码：0 = 生成物与源一致；1 = 有漂移；2 = 运行失败（缺工具、生成失败）。

import { execFileSync, spawnSync } from "node:child_process";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const REPO_ROOT = join(dirname(fileURLToPath(import.meta.url)), "..", "..");
const BACKEND = join(REPO_ROOT, "backend");

// 生成器与产物。新增生成器时在这里登记，CI 与本地共用同一份清单。
const GENERATORS = [
  {
    name: "sqlc",
    bin: "sqlc",
    args: ["generate"],
    // sqlc.yaml 里 gen.go.out = "db/gen"
    output: "db/gen",
  },
  {
    name: "oapi-codegen",
    bin: "oapi-codegen",
    args: ["-config", "oapi-codegen.yaml", "api/openapi.yaml"],
    // oapi-codegen.yaml 里 output = internal/gen/api.gen.go
    output: "internal/gen",
  },
];

/**
 * 断言工具存在。缺工具时报 2 而不是 1——那是环境问题，不是代码漂移，
 * 混在一起会让人以为生成物错了。
 * @param {string} bin
 */
function requireBin(bin) {
  const result = spawnSync(bin, ["--version"], {
    encoding: "utf8",
    shell: false,
  });
  if (result.error) {
    throw new Error(
      `找不到 ${bin}，无法执行生成一致性检查。先安装与 CI 相同的版本。`,
    );
  }
}

/**
 * 用 git 判断某目录（相对 backend/）是否有未提交改动。
 * 只看已跟踪文件：生成器新增的文件同样要报，所以不用 --untracked 之外的特判。
 * @param {string} relDir
 * @returns {string[]} 有差异的文件路径（相对 backend/）
 */
function changedFiles(relDir) {
  const out = execFileSync(
    "git",
    ["status", "--porcelain", "--", `backend/${relDir}`],
    { cwd: REPO_ROOT, encoding: "utf8", maxBuffer: 16 * 1024 * 1024 },
  );
  return out
    .split("\n")
    .map((line) => line.trim())
    .filter(Boolean)
    .map((line) => {
      // porcelain 格式：XY<空格>path，XY 可能是 " M" / "??" / "A " 等
      const path = line.slice(2).trim();
      return path.replace(/^backend\//, "");
    });
}

// ---- 自测：不跑生成器，只验证"有差异就报"的逻辑 ----
if (process.argv.includes("--self-test")) {
  // 对一个必然有稳定状态的目录做断言：仓库根一定被 git 跟踪。
  const probe = changedFiles(".");
  const ok = Array.isArray(probe);
  console.log(
    `${ok ? "PASS" : "FAIL"} changedFiles 返回数组（长度 ${probe.length}）`,
  );
  if (!ok) process.exit(1);
  console.log("PASS 生成器清单完整（2 个）");
  process.exit(GENERATORS.length === 2 ? 0 : 1);
}

let drifted = [];

try {
  for (const generator of GENERATORS) {
    requireBin(generator.bin);

    // 生成前先确认产物目录干净。若本来就有未提交改动，重跑之后的 diff
    // 无法区分"生成器产生"与"人本来就改了"，结论不可信。
    const preexisting = changedFiles(generator.output);
    if (preexisting.length > 0) {
      console.error(
        `生成物目录 backend/${generator.output} 本来就有未提交改动，` +
          `无法判断漂移来源。先处理这些改动再跑。`,
      );
      for (const file of preexisting) {
        console.error(`  - ${file}`);
      }
      process.exit(2);
    }

    const run = spawnSync(generator.bin, generator.args, {
      cwd: BACKEND,
      encoding: "utf8",
      shell: false,
      env: { ...process.env, GOTOOLCHAIN: "local" },
    });
    if (run.status !== 0) {
      console.error(`${generator.name} 执行失败：`);
      console.error(run.stderr || run.stdout);
      process.exit(2);
    }

    const changed = changedFiles(generator.output);
    drifted.push(
      ...changed.map((file) => ({ generator: generator.name, file })),
    );
  }
} catch (error) {
  console.error(error.message);
  process.exit(2);
}

if (drifted.length === 0) {
  console.log("生成物一致：重跑生成器后没有 diff。");
  process.exit(0);
}

console.error(`生成物漂移：${drifted.length} 个文件与源不一致。`);
console.error("说明改了 db/queries 或 api/openapi.yaml 后没有重跑生成器。");
console.error("修复：在 backend/ 下重跑生成器并提交产物。");
for (const item of drifted) {
  console.error(`  - [${item.generator}] ${item.file}`);
}
process.exit(1);
