---
status: current
updated: 2026-11-22
owner: docs-governance
---

# 代码审查规范

本文件定义"一次改动会被怎么审"。**可执行版本**在 [.github/REVIEW.md](../../.github/REVIEW.md)（审查者直接读那份），本文解释为什么这么定。

## 为什么要有这一层

迁移期的真实风险不在"代码写得漂不漂亮"，而在：

- 金额口径改错一分，事后无法回滚；
- 生成物被手改，下次 `sqlc generate` 静默覆盖；
- `old_backend/` 被当作实现目录写新代码；
- 用跳过测试、删断言让 CI 转绿。

所以审查的门槛按**后果**分级，不按改动大小分级。

## 一次改动经过的检查层

| 层 | 机制 | 何时触发 | 是否阻断 |
| --- | --- | --- | --- |
| 1 | 提交前自检（[standards/README.md](README.md) 清单） | 本地 commit 前 | 本地 |
| 2 | `pre-commit`：lint-staged + `docs:check` | 本地 `git commit` | **阻断** |
| 3 | `commit-msg`：commitlint | 本地 `git commit` | **阻断** |
| 4 | CI 门禁：`backend.yml`、`reconstruction-ci.yml`、`frontend.yml`、`docs.yml` | PR 与 push main | **阻断** |
| 5 | PR 描述门禁：[`pr-gate.yml`](../../.github/workflows/pr-gate.yml) | PR 正文变化 | **阻断** |
| 6 | 人工批准：CODEOWNERS + 分支保护（含"讨论串必须解决"） | 合并前 | **阻断** |
| 7 | 合并后：回滚（`git revert`）+ 故障复盘 | 出问题后 | — |

第 7 层不是"事后补救"，是审查体系的闭环：每次漏过的问题，要追问"哪一层本该拦住它"，然后修正那一层（改 `REVIEW.md`、加 lint 规则、补测试）。

## 当前没有的东西（不要假设存在）

- **没有**自动 AI 审查 PR 的 GitHub Action。AI 审查通过 `.claude/workflows/diff-audit.js` 与 `/goal` 的 `claude -p` 冷启动双审完成，产物进 `backend/docs/reviews/`。
- **没有**自动合并、灰度发布、功能开关基础设施。合并后回滚靠 `git revert` 且**必须重新部署**，见 [deployment/rollback.md](../deployment/rollback.md)。这与 Anthropic 团队"开关一关就停"的条件不同，所以本仓库的审查门槛只能更严，不能更松。
- **没有**故障评估集。这是有意留下的缺口——先积累几次真实故障，再决定样本集怎么建，不要提前造框架。
- **没有**自动判断"审查是否已解决"的脚本。这条由 GitHub 原生分支保护的 **Require conversation resolution before merging** 承担，无需自研。

## 审查收敛

这是一条硬规则，不是建议：

1. **首轮之后只审新增 diff。** 第 2 轮起审查范围是上次 review 的 commit 到当前 HEAD。
2. **三轮后必须停。** 第 3 轮仍有 Important 问题，作者重评方案，不准继续打补丁。
3. **同一问题不重复报。** 后续轮次只确认是否已修。
4. **同类问题一次报全。** 发现一个模式错了，把仓库内同类位置一次列完。
5. **Pre-existing 不进 PR 门槛。** 遗留问题单独定期扫描。

依据：Anthropic 团队统计，被反复标记的代码约 59% 在第一轮审查时就已存在；后续轮次很少发现新引入的 bug。不收敛的审查只是在翻旧账，且会让作者 Agent 与审查 Agent 无限拉锯（他们遇到过一晚循环五十多次的 PR）。

## 分级

| 级别 | 含义 | 处理 |
| --- | --- | --- |
| **Important** | 错误结果、资金差错、安全问题、数据损坏、破坏硬约束 | 必须修复 |
| **Nit** | 风格、命名、可读性 | 可修可拒，拒绝需一句理由 |
| **Pre-existing** | 改动之前就存在 | 不得要求本 PR 修 |

## 必报项与不报项

完整清单见 [.github/REVIEW.md](../../.github/REVIEW.md) 的「必报项」与「不报项」两节。要点：

- 必报：浮点金额、资金写缺锁、回调不幂等、`_` 吞 error、handler 写 SQL、手改生成物、改 `old_backend/`、质量豁免、空壳测试、重复造轮子、破坏契约兼容、并发缺陷。
- 不报：`docs/` 下被 gitignore 的缺失文件、格式问题、纯命名偏好、历史遗留、"建议加注释"。

## 人工批准

风险由**改动内容**决定，不由作者身份决定。

| 路径 | 要求 |
| --- | --- |
| [CODEOWNERS](../../.github/CODEOWNERS) 列出的高危路径 | **人工**批准，AI/机器人批准无效 |
| 普通业务代码 | CI 全绿 + 一次审查无 Important |
| 纯文档 | 文档门禁通过 |
| 纯样式微调 | lint + typecheck + 构建通过 |

作者不能批准自己的 PR。批准只对当前 commit 有效，新 commit 推送后需重新批准。

## 启用清单（仓库管理员一次性操作）

以下操作需要仓库管理员在 GitHub 网页上完成，代码提交本身不会生效：

1. Settings → Branches → `main` 保护规则勾选 **Require review from Code Owners**。
2. 同一页面勾选 **Require status checks to pass**，把以下检查加入必需列表：
   - `PR 描述已填写`（来自 `pr-gate.yml`）
   - `后端门禁`、`Build & Test`、`Lint`、`前端门禁`、`文档门禁`
3. 勾选 **Dismiss stale pull request approvals when new commits are pushed**。
4. 勾选 **Require conversation resolution before merging**——这就是"所有审查讨论串必须解决"的落地方式，GitHub 原生支持，不需要自研脚本。
5. 禁止直接 push 到 `main`。

说明：新增的 workflow 需要**先在该仓库跑过一次**（开一个 PR）才会出现在"必需状态检查"的候选列表里。这是 GitHub 的限制，不是配置遗漏。

## 与既有文档的关系

- 提交前自检清单：[standards/README.md](README.md)
- 提交信息与分支：[standards/git.md](git.md)
- 回滚：[deployment/rollback.md](../deployment/rollback.md)
- AI 协作与冷启动双审：[standards/ai-collaboration.md](ai-collaboration.md)、`/goal` 命令

## 维护

- 反复出现的问题 → 写进 `.github/REVIEW.md` 的必报项，而不是每次在 PR 里重复说。
- 某条规则长期零命中 → 从必报项里删掉（严进常删）。
- 本文件与 `.github/REVIEW.md` 冲突时，以 `.github/REVIEW.md` 为准（那是审查者直接执行的那份）。
