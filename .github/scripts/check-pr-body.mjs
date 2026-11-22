// PR 描述门禁：校验 PR 正文里 Testing / Risk / How to revert 三段确实写了自己的内容。
//
// 为什么需要：PR 模板里留空的段落等于没写。Anthropic 团队的实践里，
// 这三段是让作者（或代作者写 PR 的 Agent）在合并前必须回答的问题——
// 怎么验证过、最坏会错成什么样、出事怎么退回。GitHub 原生无法强制，
// 只能挂在 CI 里。
//
// 判定方式：把 PR 正文里该段的"实质内容"与仓库模板里该段的实质内容比对。
// 一样 = 没填（含只勾了模板原有复选框却没补内容的情况）；不一样 = 填了。
// 这样不需要维护"哪些字算占位符"的白名单，模板怎么改都跟着走。
//
// 只依赖标准库与 GITHUB_TOKEN。本地自测：
//   node --check .github/scripts/check-pr-body.mjs
//   node .github/scripts/check-pr-body.mjs --body "..."   （离线校验一段正文）
//   node .github/scripts/check-pr-body.mjs --self-test    （跑内置用例）
//
// 环境变量（CI 模式）：
//   GITHUB_TOKEN / GITHUB_REPOSITORY / PR_NUMBER
//
// 退出码：0 = 通过；1 = 有必填段未填；2 = 运行失败。

import { readFile } from "node:fs/promises";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const SECTIONS = [
  {
    title: "如何测试（Testing）",
    hint: "写出执行过的命令与结果，或说明为什么无法测试",
  },
  {
    title: "风险（Risk）",
    hint: '回答"最坏会错成什么样"与"爆炸半径多大"',
  },
  {
    title: "如何回滚（How to revert）",
    hint: "说明回滚方式，以及回滚后数据是否自洽",
  },
];

const MIN_CHARS = 10;
const COMMENT = /<!--[\s\S]*?-->/g;
const TEMPLATE_PATH = join(
  dirname(fileURLToPath(import.meta.url)),
  "..",
  "PULL_REQUEST_TEMPLATE.md",
);

/**
 * 从正文中截取指定二级标题下的内容（到下一个二级标题为止）。
 * @param {string} body 正文
 * @param {string} title 标题文本（不含 `## `）
 * @returns {string} 该段原文；找不到标题时返回空串
 */
function sectionOf(body, title) {
  const escaped = title.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const pattern = new RegExp(
    `^##\\s*${escaped}\\s*$([\\s\\S]*?)(?=^##\\s|$(?![\\s\\S]))`,
    "m",
  );
  const matched = body.match(pattern);
  return matched ? matched[1] : "";
}

/**
 * 归一化：去掉注释、代码围栏标记、表格分隔行与所有空白。
 * 刻意保留复选框的 `[ ]` / `[x]` 差异——勾选是作者的明确表态，
 * 而模板原样未勾的 `[ ]` 与模板一致，会被判为"没填"。
 * @param {string} content 段落原文
 * @returns {string}
 */
function normalize(content) {
  return content
    .replace(COMMENT, "")
    .replace(/^\s*```.*$/gm, "")
    .replace(/^\s*\|?[\s:|-]+\|?\s*$/gm, "")
    .replace(/\s+/g, "");
}

/**
 * @param {string} body PR 正文
 * @param {string} template 模板正文
 * @returns {{title: string, hint: string}[]} 未填写的段落
 */
function findMissing(body, template) {
  return SECTIONS.filter((section) => {
    const actual = normalize(sectionOf(body, section.title));
    if (actual.length < MIN_CHARS) return true;
    const baseline = normalize(sectionOf(template, section.title));
    return actual === baseline;
  });
}

// ---- 自测模式（不联网，供本地与 CI 的脚本自检使用）----
if (process.argv.includes("--self-test")) {
  const template = await readFile(TEMPLATE_PATH, "utf8");
  const filled = [
    "## 如何测试（Testing）",
    "执行了 npm run build:api 与 npm run test:api，全部通过。",
    "## 风险（Risk）",
    "最坏会把金额算错，影响单用户账单，爆炸半径单租户。",
    "## 如何回滚（How to revert）",
    "git revert 即可，无数据副作用。",
  ].join("\n");
  const onlyTicked = [
    "## 如何测试（Testing）",
    "- [x] Go：`npm run build:api && npm run test:api`",
    "## 风险（Risk）",
    "## 如何回滚（How to revert）",
  ].join("\n");

  const cases = [
    { name: "原样模板（含说明文字）", body: template, expectMissing: 3 },
    { name: "三段都写了内容", body: filled, expectMissing: 0 },
    { name: "只勾模板原有复选框", body: onlyTicked, expectMissing: 2 },
    { name: "空正文", body: "", expectMissing: 3 },
  ];

  let failed = 0;
  for (const testCase of cases) {
    const actual = findMissing(testCase.body, template).length;
    const ok = actual === testCase.expectMissing;
    if (!ok) failed += 1;
    console.log(
      `${ok ? "PASS" : "FAIL"} ${testCase.name}：未填 ${actual} 段，期望 ${testCase.expectMissing} 段`,
    );
  }
  process.exit(failed === 0 ? 0 : 1);
}

// ---- 离线校验单个正文 ----
const bodyFlag = process.argv.indexOf("--body");
if (bodyFlag !== -1) {
  const template = await readFile(TEMPLATE_PATH, "utf8").catch(() => "");
  const missing = findMissing(process.argv[bodyFlag + 1] ?? "", template);
  if (missing.length === 0) {
    console.log("离线校验通过：三段必填内容都在。");
    process.exit(0);
  }
  console.error(
    `离线校验失败：${missing.map((s) => s.title).join("、")} 未填写。`,
  );
  process.exit(1);
}

// ---- CI 模式 ----
const token = process.env.GITHUB_TOKEN;
const repo = process.env.GITHUB_REPOSITORY;
const prNumber = process.env.PR_NUMBER;

if (!token || !repo || !prNumber) {
  console.error(
    "缺少 GITHUB_TOKEN / GITHUB_REPOSITORY / PR_NUMBER，无法执行 PR 描述门禁。",
  );
  process.exit(2);
}

const [owner, name] = repo.split("/");

let body;
try {
  const response = await fetch(
    `https://api.github.com/repos/${owner}/${name}/pulls/${prNumber}`,
    {
      headers: {
        authorization: `Bearer ${token}`,
        accept: "application/vnd.github+json",
        "user-agent": "caiwu-pr-body-gate",
      },
    },
  );
  if (!response.ok) {
    throw new Error(
      `拉取 PR 失败：${response.status} ${await response.text()}`,
    );
  }
  body = (await response.json()).body ?? "";
} catch (error) {
  console.error(error.message);
  process.exit(2);
}

const template = await readFile(TEMPLATE_PATH, "utf8").catch(() => "");
const missing = findMissing(body, template);
if (missing.length === 0) {
  console.log("PR 描述门禁通过：Testing / Risk / How to revert 均已填写。");
  process.exit(0);
}

console.error("PR 描述门禁失败：以下段落未填写，或只有模板自带的说明文字。");
for (const section of missing) {
  console.error(`  - ${section.title}：${section.hint}`);
}
console.error(
  "模板见 .github/PULL_REQUEST_TEMPLATE.md；规则见 .github/REVIEW.md。",
);
process.exit(1);
