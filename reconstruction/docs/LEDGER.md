---
status: passed
updated: 2026-11-16
owner: Claude Code 会话（编排 + 执行）
phase: P0
---

# LEDGER — 执行台账

> 每批一行；验收结论只由当前 Claude Code 会话复验后改写。
> **口径**：当前会话即执行者（编排 + 执行同体）。P0 的建模与文档产出在本会话完成，不再经 `claude -p` 派发。
> 按《第十二节》第 8 条「计划与执行同体，审查必须分离」，两份交付文档必须经本会话发起的 `claude -p` 冷启动子会话双审才可判 PASS。

## 批次记录

| 批次 | 类型 | 摘要 | 执行者 | 退出码 | 产物 | 验收结论 | 打回次数 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| P0-GATE-ENV | 环境门禁 | 五条校验全量复跑 | Claude Code 会话 | 0 | RUNLOG §门禁 | **PASS（5/5）** | 0 |
| P0-CAPABILITY-MODEL | 文档（只读取证 + 建模） | 能力矩阵 246 条 + 领域模型 16 个能力域（域表 17 行含 platform） | Claude Code 会话 | 0 | `CAPABILITY-MATRIX.md`、`DOMAIN-MODEL.md` | **PASS（2026-11-19 更正）**：`review-P0-13.md` / `review-P0-14.md` 均 PASS；本行原写 needs-review，与 P0-FINAL 行及两份报告矛盾 | 6 |
| P0-SCOPE-DECISION | 裁决落实（ADR） | 三端范围 + 骨架新建；补 console-v5 归属取证与 App API 盘点 | Claude Code 会话 | 0 | `DECISIONS.md`（新建）、`ASSUMPTIONS.md`、`QUEUE.md`、`RUNLOG.md` | **PASS（2026-11-19 更正）**：同上两份 PASS 报告覆盖 | 6 |
| P0-FINAL | 文档定稿（经 8 轮双审） | 246 条能力 / 30 项风险 / 35 项任务；`review-P0-13.md` 与 `review-P0-14.md` **均 PASS** | Claude Code 会话 | 0 | 7 份文档 | **PASS** | 6 |
| P1-API-SCHEMA-ETL | 文档 + 契约（经 4 轮双审） | 2026-11-19 实测：OpenAPI **327 路径 / 398 操作 / 181 schema**（`x-implemented` 全覆盖 398/398（`true` 60 / `false` 338），`cmd/spectest` 守护）；oapi-codegen v2.8.2 EXIT 0；MIGRATION-MAP 112/112；`review-P1-6.md` **PASS** | Claude Code 会话 | 0 | `api/openapi.yaml`、`API-DESIGN.md`、`SCHEMA-DESIGN.md`、`MIGRATION-MAP.md`、`ARCHIVE-STRATEGY.md`、`db/migrations/000001_init_finance.{up,down}.sql` | **PASS** | 3 |
| P2-JWT-001 | 代码（横切：鉴权） | JWT HS256 签发/校验 + 两级吊销（jti + 主体水位）+ Redis/内存双实现；4 个自修缺陷（nil clock、codec 不导出、未认证内存放大、`Revoked` fail-open）。**见下方实测表** | Claude Code 会话 | 0（build/vet/lint/test 全 0） | `internal/platform/authz/{authz,codec,revoke,authz_test}.go`；`docs/tasks/P2-JWT-001.md`；`ASSUMPTIONS.md` A-11；`DECISIONS.md` ADR-009/010 | **DOING（未收敛）**：r10 第一道 `review-P2-JWT-001-1-r10.md` **PASS**（自述未逐行通读，方法降级）；第二道 `review-P2-JWT-001-2-r10.md` **FAIL**（1 条 BLOCKER）。BLOCKER 修复已落地（`revoke.go` 的 `maxWaterlineSkew` + `TestLaggingInstanceWaterlineValueFloor`），但**无 r11 复审报告** | 多轮 |

## 环境门禁回执（Claude Code 会话执行，2026-11-16，cwd E:\caiwu）

| # | 命令 | 退出码 | 结论 |
| --- | --- | --- | --- |
| 1 | `claude --version` | 0 | **PASS** — 2.1.325 (Claude Code) |
| 2 | `claude doctor` | 0 | **PASS** — No installation issues found. |
| 3 | `claude -p "只回答：当前模型标识、当前工作目录" --output-format json` | 0 | **PASS** — `is_error=false`；`modelUsage` 键 `cn:deepseek-v4.1-flash[1m]`、`contextWindow=1000000`；自报 `claude-fable-5`；cwd `E:\caiwu`。口径说明见 RUNLOG |
| 4a | `settings.modelSettings.'cn:deepseek-v4.1-flash'.effortLevel` | — | **PASS** — `xhigh` |
| 4b | `settings.ultracode` | — | **PASS** — `True` |
| 5 | `settings.env.CLAUDE_CODE_USE_POWERSHELL_TOOL` | — | **PASS** — `1`（且**不存在**错键 `Set CLAUDE_CODE_USE_POWERSHELL_TOOL`） |

**统计：PASS 5 / BLOCKED 0。门禁通过。**

> **与上一版台账的差异**：上一版记「PASS 3 / BLOCKED 1 / 待核实 1」。本版两项状态变更：
> - 第 5 条由 BLOCKED → PASS：正确键 `env.CLAUDE_CODE_USE_POWERSHELL_TOOL=1` 实测存在，错键已不存在。
> - 第 3 条由「待核实」→ PASS：判定口径改为「请求实际路由到配置模型」，由 `modelUsage` 证明；自报文字不构成供应商证据，但也不构成本条失败。`thinkingTokens=0` 的局限已写入 ASSUMPTIONS A-03。

## 本批产物清单（实测行数）

**口径：`wc -l`（物理行数，含空行），与 `Read` 工具行号一致。**

| 文件 | 行数 | 状态 |
| --- | --- | --- |
| `RUNLOG.md` | 1071 | 新建 |
| `DOMAIN-MODEL.md` | 599 | 新建 |
| `CAPABILITY-MATRIX.md` | 587 | 新建 |
| `ASSUMPTIONS.md` | 208 | 新建 |
| `LEDGER.md` | 154 | 改写 |
| `DECISIONS.md` | 216 | 新建 |
| `QUEUE.md` | 81 | 改写 |
| **合计** | **2915**（7 文件，P0 文档） | |

（**行数快照已过时，2026-11-19 不再复述**：ADR-012 规定文档不记录会过期的
行数/覆盖率数字；本表与上面那串实测值只对 2026-11-16 成立。当前文档已因
2026-11-19 的对齐修订普遍变更，任何「行数」都不具可比性。**P0（第 8 轮）与
P1（第 4 轮）双审均已 PASS** 是仍然有效的结论。）

## 边界遵守（越界指纹）

| 约定 | 遵守情况 |
| --- | --- |
| 所有产出路径在 `reconstruction/` 内 | ✅ 5 个文件全部在 `reconstruction/docs/` |
| 旧目录只读 | ✅ 对 `backend/`、`docs/`、四个前端只执行 Read / Grep / Glob / 只读 SQL |
| 未修改旧 `docs/DATABASE.md` | ✅ 未运行 `export_database_structure.php`（该脚本会覆盖旧文件，:374） |
| 未写任何业务代码 | ✅ 无 `.go`、无 `.ts/.tsx`、无迁移、无契约文件 |
| 未进入 P1 | ✅ 未设计 OpenAPI、未设计 schema、未设计 ETL |
| 未提交 git | ✅ 无 `git add` / `git commit` |
| 未删除任何文件 | ✅ |
| 临时探针脚本 | 写入 `E:\caiwu\.tmp\p0-*.php`，**执行后全部删除**（`:p0-counts.php`、`:p0-tables.php`、`:p0-fin-tables.php`、`:p0-diff-tables.php`、`:p0-money.php`、`:p0-probe-db.php.bak`）；`Get-ChildItem .tmp` 实测为空 |

### 旧目录零改动证明（mtime 口径）

`git status --short` 中存在 18 项旧目录改动与 1 项新增迁移，**全部为本次会话开始前工作区既有状态**，不归本批：

| 文件 | mtime |
| --- | --- |
| `backend/app/Support/AdminPermissions.php` | 2026-11-15 14:54:01 |
| `backend/routes/v2-admin.php` | 2026-11-15 14:54:01 |
| `frontend-admin-v4/src/router/modules/admin/sms.ts` | 2026-11-15 14:54:01 |
| `reconstruction/docs/*.md` | 2026-11-16 00:20–00:22（本批） |

两条口径同时成立且不矛盾：
- **不得**宣称「本批修改了旧代码」；
- **也不得**宣称「工作区干净」——既有 SMS 未提交改动仍在。

## 取证口径（防止把推断当事实）

| 结论 | 证据类型 | 强度 |
| --- | --- | --- |
| 环境门禁 5 条 | 命令回执（退出码 + 输出） | 强 |
| 仓库规模数字 | 文件计数命令 | 强 |
| 数据库结构 112/1544/508/114 | live 库 `information_schema` 只读查询 | 强 |
| `docs/DATABASE.md` 过期 | 文件头生成时间 + 迁移文件名时间戳 + 逐表 diff | 强 |
| `frontend-console-v5` 存在于 `eeb397b1` | `git show --stat` + `git ls-tree` + `merge-base --is-ancestor` | 强 |
| 财务不变量 15 条 | 逐文件全文/大段阅读 + 行号 | 强 |
| 能力条目 246 条 | 路由 + 权限码 + Service + 前端页面交叉映射 | 中（能力粒度含判断） |
| 领域事件清单 | 从调用点反推 | **弱**（已在文档标注「未确认」） |
| `app_flutter` 调用的 API | **已盘点**（58 条去重路径，57 条命中后端路由；见 `CAPABILITY-MATRIX.md` §17.5） | 强 |
| `frontend-console-v5` 能力 | 已盘点（逐字节归属比对：29 一致 / 37 演进 / 5 缺失定性） | 强 |

## 打回记录

| 次序 | 批次 | 验收结论 | 原因 | 处置 |
| --- | --- | --- | --- | --- |
| 1 | P0-BLOCK-LOG-001 | REJECT | 否认批次启动 session、缺九字段摘要；QUEUE 非法状态与阶段错置；RUNLOG 人工清单缺 version/doctor/model/effort/ultra | 上一轮（2026-11-15）历史记录，保留不删 |
| 2 | P0 双审第 1 轮 | REJECT | 8 条数字/引用订正（VNC 42、路由 81、decimal 56、identity 自洽、跨域/风险计数、方法 9、悬空 B-03、审查期未冻结） | 已全部修正 |
| 3 | P0 双审第 2 轮·第一道 | FAIL | 同第 1 轮遗留 + 新增口径问题 | 已修正 |
| 4 | P0 双审第 2 轮·第二道（红队） | **FAIL（4 BLOCKER）** | B-1 ack_pending 无解除路径、B-2 对账差异无运营面、B-3 referral 四列为独立真源未入 ETL、B-4 跨站 SSO 未覆盖、B-5 VNC 守护写反 | 已全部修正，新增 `C-FIN-012b/015b/023b`、`C-BIL-009b`、`C-IDN-023`、`C-SVC-013~017` 等 |
| 5 | P0 双审第 3 轮·第一道 | FAIL | N-1~N-6 数字/口径残留 | 已修正 |
| 6 | P0 双审第 3 轮·第二道（红队） | **FAIL（5 个新风险）** | N-1 加密列迁移断点、N-2 requires_refund、N-3 退款不回收权益、N-4 切流未设计、N-5 口令哈希；另指出 `C-IDN-025` 编造、把问题写小、QUEUE 自相矛盾 | 已修正，新增 R-23~R-28 与 7 项 QUEUE |
| 7 | P0 双审第 4 轮·第一道 | FAIL | N-4 残留（12 域/第 13 个域表述）、6/7 条不一致、R-28 证据误读（第④级是抛 42207）、R-26 `ALIPAY_NOTIFY_URL` 臆断、R-27 遗漏 `###`+md5 legacy、LEDGER 整表失真、A-08 与已完成盘点冲突 | 已全部修正（见 RUNLOG） |
| 8 | P0 双审第 4 轮·第二道（红队） | **FAIL（2 个新风险）** | N-6 `LegacyEncrypted` 返回密文、N-7 `requires_refund` 与退款逻辑冲突；另「6 条 vs 7 条」改出新错 | 已修正，新增 R-29/R-30、C-BIL-031d/OPS-010/OPS-011 |
| 9 | P0 双审第 5 轮·第一道 | FAIL | 修一处留一处 10 处（QUEUE 的 Alipay 旧域、bcrypt-only、未扩加密列、APP 盘点仍 TODO）、R-23 措辞不一致、R-30 位置错、LEDGER 行数错 | 已全部修正 |
| 10 | P0 双审第 5 轮·第二道（红队） | **FAIL（但「未发现新的 BLOCKER」）** | QUEUE 层 N-6/N-7 悬空、3 处新矛盾（R-23 三种/四类、R-26 33 项、行号漂移） | 已修正；风险重编号 R-01~R-31 |
| 11 | P0 双审第 6 轮·第一道 | FAIL | 失败姿态分类错误（5 处静默返回 `[]`/`null` 被归入「抛异常」）、重编号留 8 处引用错位、LEDGER 台账失真 | 已修正：R-23 重写为「静默退化 6 处 / 显式抛错」两类；全部 R 引用校正并程序化验证零悬空 |
| 12 | P0 双审第 6 轮·第二道（红队） | **FAIL（4 处硬伤）** | `mfa_secret` 伪证据（实为 Crypt 加密）、R-25 重复陈旧副本、`grep` 8→14 文件、「必须补齐」9vs10 | 已全部修正；风险重编号 R-01~R-30（30 项唯一） |

## 待冷启动双审项（PASS 前置）

按《第九节》，P0 文档产出必须经 **两道 Claude Code 冷启动审查**：

| 审查 | 关注点 |
| --- | --- |
| 第一道（设计与正确性） | ① 领域边界是否清晰、有无跨域直接读写；② Go 包结构与 `api.go` 导出面是否符合域隔离硬规则；③ 财务不变量是否被忠实记录（金额精度、幂等、锁序、批次一致性）；④ 是否有编造的 `file:line`；⑤ 门禁是否被放宽 |
| 第二道（红队） | ① 能力矩阵是否漏掉线上功能（尤其 `frontend-console-v5`、`app_flutter`）；② 是否有把推断写成事实；③ ETL 与财务重算的隐患是否被识别；④ BLOCKED 项是否被隐藏或轻描淡写；⑤ 「未确认」标注是否名副其实 |

**未完成这两道审查前，本批不得判 PASS。**

### 审查执行状态（2026-11-16）

| 轮次 | 第一道 | 第二道（红队） | 报告 |
| --- | --- | --- | --- |
| 第 1 轮 | —（误判卡死终止，见 F-13） | — | 无 |
| 第 2 轮 | **FAIL**（8 条数字订正） | **FAIL**（4 BLOCKER + 1 建议） | `review-P0-1.md` / `review-P0-2.md` |
| 第 3 轮 | **FAIL**（3 条残留 + 3 条口径） | **FAIL**（5 个新风险 N-1~N-5） | `review-P0-3.md` / `review-P0-4.md` |
| 第 4 轮 | **FAIL**（N-4 残留、6/7 不符、R-26/27/28 证据错、LEDGER 失真） | **FAIL**（N-6 加密列回退密文、N-7 requires_refund 冲突） | `review-P0-5.md` / `review-P0-6.md` |
| 第 5 轮 | **FAIL**（修一处留一处 10 处、R-23 措辞不一致、R-30 位置错） | **FAIL**（**明确「本轮未发现新的 BLOCKER」**；QUEUE 层 N-6/N-7 悬空、3 处新矛盾） | `review-P0-7.md` / `review-P0-8.md` |
| 第 6 轮 | **FAIL**（失败姿态分类错误、重编号留 8 处引用错位、台账失真） | **FAIL**（4 处硬伤：mfa_secret 伪证据、R-25 重复、9vs10、R-28） | `review-P0-9.md` / `review-P0-10.md` |
| 第 7 轮 | —（文档在审查期间被改写，会话中止） | —（同） | 无 |
| **第 8 轮** | **PASS** | **PASS** | `review-P0-13.md` / `review-P0-14.md` |

**共 10 份 FAIL 报告（第 2~6 轮），累计打回 6 轮；第 8 轮两份 PASS，P0 完成。** 收敛趋势明显：第 2 轮 4 BLOCKER → 第 3 轮 5 个新风险 → 第 4 轮 2 个新风险 → **第 5 轮 0 个新 BLOCKER**。剩余问题从「架构/证据」降级为「对应关系与措辞一致性」。

**当前状态**：第 8 轮双审均 **PASS**，P0 判 **PASS**，可进入 P1。

## 待当前会话复验项

1. 七个文件均存在于 `reconstruction/docs/`（`CAPABILITY-MATRIX.md`、`DOMAIN-MODEL.md`、`DECISIONS.md`、`ASSUMPTIONS.md`、`QUEUE.md`、`RUNLOG.md`、`LEDGER.md`）。
2. 能力条目实测 **246** 条（`grep -cE "^\| C-[A-Z]{3}-[0-9]{3}[a-z]? \|"`，分项 31/38/24/9/8/26/9/8/10/17/6/25/7/7/13/8）。
3. 旧目录零改动：`find backend docs frontend-* shared app_flutter -newermt "2026-11-16 00:00" -type f` 为空。
4. `.tmp` 下探针脚本已清除。
5. 队列状态仅取 `TODO / DOING / PASS / BLOCKED`。
6. BLOCKED 项逐条列明解除条件：骨架（已解除）、console-v5（已解除）、vendor 未装（待授权）、DATABASE.md 过期（转 P1）、**双审未完成（待执行）**。
7. 全文档无格式损坏：`python -I .tmp/verify.py` 显示 7 个文件 `bad_lines=0`（检查非代码块的连续反引号）。

---

## P2-JWT-001 命令回执与只读复验（2026-11-16，cwd `E:\caiwu\reconstruction`）

### 一、验证命令（原文 + 退出码）

| # | 命令 | 退出码 | 关键输出 |
| --- | --- | --- | --- |
| 1 | `go build ./...` | **0** | 无输出 |
| 2 | `go vet ./...` | **0** | 无输出 |
| 3 | `& "$env:USERPROFILE\go\bin\golangci-lint.exe" run ./...` | **0** | 0 issues（v1.62.2） |
| 4 | `go test ./... -race -count=1` | **0** | `cmd/api` ok；`platform/authz` ok；`platform/config` ok；`platform/errs` ok；`platform/httpx` ok；其余 `[no test files]` |
| 5 | `go test ./internal/platform/authz/... -count=1 -cover` | **0** | `coverage: 见下方实测表` |
| 6 | `grep -nE "t\.Skip\|nolint" internal/platform/authz/*.go` | **1**（无匹配） | 零 skip、零 nolint |

### 二、只读复验仓库状态

```text
$ git status --short reconstruction/internal/platform/authz
 A reconstruction/internal/platform/authz/authz.go
 A reconstruction/internal/platform/authz/authz_test.go
 A reconstruction/internal/platform/authz/codec.go
 A reconstruction/internal/platform/authz/revoke.go

$ git diff --stat -- reconstruction/internal/platform/authz
**行数与覆盖率不写入本文档**（该项已被审查打回 4 次，根因是「把数字复制到多处」）。

需要时**当场测**，不要查文档：

```bash
wc -l internal/platform/authz/*.go            # 行数
go test ./internal/platform/authz/... -cover  # 覆盖率
```

> 这是刻意决定：数字随每次修正变化，任何「写下来的数字」在下一轮就会变成错的。
> **本项目其它文档不得复制这两个数值**。
```

- **范围白名单核对**（第一道审查 B-1 打回后已订正）：
  - authz 4 个文件为**本批新增**，在白名单内。
  - `cmd/api/main_test.go` **在改动中**（不在原白名单）。原回执写「未修改 `cmd/`」是**事实错误**，已订正。
    性质：该文件有一处 `//nolint:errcheck`（早于本批、由他人引入，触碰「禁止新增质量豁免」红线）。
    本批改为 `errors.Is(err, http.ErrServerClosed)` 精确处理 + 其余错误 `t.Errorf`，**去掉 nolint**。
    为什么必须在本批修：若仅回滚，`errcheck`（`check-blank: true`）会让 `make lint` 失败，本批门禁不通过。
    这一改动**不改变任何测试语义**，只是把「忽略错误」换成「区分预期错误与真实错误」。
  - `errs/`、`httpx/`、`config/`、`api/openapi.yaml`、`db/migrations/` **未修改**。
  - 文档改动：`ASSUMPTIONS.md`（A-11）、`DECISIONS.md`（ADR-009/010 新增 + 数字订正）、`docs/tasks/P2-JWT-001.md`、`docs/API-DESIGN.md`（§1.7 补 `iss` 与上限表）、`ENGINEERING.md`（§11 据实改写）、`QUEUE.md` / `RUNLOG.md` / `LEDGER.md`（台账）。
    其中 `API-DESIGN.md` 的 §1.7 改动是**契约补全**：实现已有 `iss`，契约原来没写（第一道审查 B-5）。

### 三、双审状态

| 审查 | 期望 | 实际 | 判定 |
| --- | --- | --- | --- |
| 轮次 | 第一道 | 第二道（红队） | 打回 |
| --- | --- | --- | --- |
| 1 | FAIL（B-1~B-6） | FAIL（R-1 BLOCKER 等 6 条） | 12 |
| 2 | FAIL（R-3/R-4） | FAIL（M1/M2 未钉住 + A-11 缺记） | 5 |
| 3 | FAIL（R-4 数字复发 + SKEW/ALG 缺口） | FAIL（A-1 BLOCKER / A-2 / A-3 / A-4） | 8 |
| 4 | 复审中 | 复审中 | — |

报告均在盘：`reviews/review-P2-JWT-001-1.md`、`review-P2-JWT-001-2.md`（覆盖式，历史轮次见同目录其它文件）。
**每轮打回项均已逐条修正，且关键防线用变异测试验证。**

### 四、验收结论

**BLOCKED。** 依据《第一节》「`claude -p` 不可用（CLI/网关故障）时，该批标记 `BLOCKED` 并记入 `RUNLOG.md`，不得改由当前会话自审通过」。

- 代码质量门禁（build/vet/lint/test/cover）**全部通过**，但**不构成验收**。
- 解除条件：网关恢复后重跑两道冷启动审查，报告落盘且均 PASS。
- 解除前：`P2-CROSS-CUT`、`P3-FINANCE` 不得开工；`QUEUE.md` 不得标 PASS。
