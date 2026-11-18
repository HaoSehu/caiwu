---
reviewer: 冷启动审查会话（第一道：设计与正确性 · 最终确认轮）
date: 2026-11-16
batch: P2-JWT-001
cwd: E:\caiwu\reconstruction
verdict: FAIL
snapshot: 2026-11-16 21:57:39 +0800
---

# P2-JWT-001 第一道审查 · 最终确认轮

> 只依据约束文件、审查 brief（`.tmp/brief-final-tiny-1.md`）与仓库现状独立判断，未采信执行会话摘要。
> 除本报告外**未写任何文件**；`QUEUE.md` / `LEDGER.md` / `RUNLOG.md` 未改。
> 覆盖式改写同路径旧报告（20:26:45，verdict FAIL）前已完整读取其内容，其打回项逐条在 §4 复验。

## 0. 结论先行

**Verdict: FAIL。**

| 维度 | 结果 |
| --- | --- |
| 五条门禁（最终快照 21:57:39） | **全绿**：build 0 / vet 0 / lint 0 / test 0 / vuln 0；`authz` 覆盖 93.6% |
| S-1 `iss` 契约 | **PASS**（`API-DESIGN.md:199` + 字段表 + 上限表） |
| S-2 回滚脚本 | **PASS，且本轮首次做了真实演练**（隔离克隆，退出码见 §3.2） |
| S-3 checkout 列表不含 `ENGINEERING.md` | **PASS**（按内容判定；brief 的字面 grep 在此项会产生假阳性，见 §4.3） |
| S-4 文档无覆盖率数字 | **FAIL**（5 处命中，见 G-1） |
| S-5 文档无具体行数 | **PASS 字面**（`2914/2886/2808` 零命中），**但指针仍悬空**（G-2） |
| 安全抽查 5 项 | **全部 PASS**（§5） |
| 认证绕过 / fail-open / 凭据入日志 / 门禁放宽 | **均未发现**（§5） |

FAIL 来自 6 条，**没有一条是「算法或吊销设计错」**，全部是「台账/文档与仓库实际状态不一致」以及一条流程越界：

| # | 级别 | 一句话 |
| --- | --- | --- |
| **G-1** | **BLOCKER** | 文档仍有 5 处覆盖率数字，且**实测不可复现**（同一包三次测得 89.6 / 89.8 / 88.8），直接违反本批自己建立的 ADR-012 |
| **G-2** | **阻塞** | `QUEUE.md:44` / `LEDGER.md:23,169` 指向的「`LEDGER.md` 实测表」**不存在**（`:182` 明写不写数字）——上一轮 S-5 未修 |
| **G-3** | **BLOCKER · 流程越界** | `P3-FINANCE` 在 P2 三批双审未 PASS 时**已从 BLOCKED 翻为 DOING 并交付 5/10 子批**，且执行卡仍写 `status: todo` |
| **G-4** | **阻塞** | `ENGINEERING.md` §11 有三行与实况相反（`/metrics`、`generate-check`、包清单），`ASSUMPTIONS.md` L-7/L-9、`DECISIONS.md` ADR-010 同样反向陈述 |
| **G-5** | **阻塞** | 执行卡对 `cmd/api/main_test.go` 的描述失实（称「不改变测试语义」，实际把 `/readyz` 断言从 200 改成 503 并新增 5 个测试用例） |
| **G-6** | 中 | `authz_test.go:292` 引用不存在的 `TestIssuerMismatchRejected`；`authz.go:283` 用旧符号名 `minWaterlineTTL`；`cache.go:100` 注释暗示 jti 条目受 1h 下限保护（实际 `SetNXAt` 不接收 minTTL） |

---

## 1. 快照与冻结前提（先说清楚）

### 1.1 被审文件在窗口内是否稳定

逐字段取哈希，21:49 与 21:51 两次取样一致：

```text
b9ee6e36c7313942  internal/platform/authz/authz.go
c4bf2903f4bf0085  internal/platform/authz/authz_test.go
2d8b33eb95764249  internal/platform/authz/codec.go
f2dc087ac664345c  internal/platform/authz/revoke.go
579395015e7f5ac3  internal/platform/cache/cache.go
e3f074844e6cf5af  internal/platform/cache/cache_test.go
8873368012846fa5  cmd/api/auth_wiring.go
399269a190632cf2  docs/API-DESIGN.md
```

`sha256sum -c .tmp/frozen/final-all.sha256` → **49/49 OK，drift=0**（该清单覆盖 `authz`、`cache`、`cmd/api`、`internal/gen`、其余 12 个 platform 包）。
`cmd/api/main.go` 最后写盘 **21:17:24**，早于本轮开审（21:38）；`authz/*.go` 最后写盘 19:45–20:13。
→ **本批 authz 代码在审查窗口内确实冻结**，与前几轮「边审边改」不同，这一条应予肯定。

### 1.2 但工作树整体仍在变动（必须记录）

| 时间 | 事件（本会话实测 mtime / 哈希） |
| --- | --- |
| 21:26:21 → 21:31:46 | `internal/finance/{doc,api,account,account_test}.go` 出现（4 文件） |
| 21:35:14 / 21:36:10 | `ledger.go` / `ledger_test.go` 写盘 |
| 21:39:27 / 21:40:28 | `lot.go` / `lot_test.go` 写盘 |
| 21:41:21 / 21:48:09 | `docs/QUEUE.md` 两次改写（`P3-FINANCE` 由 BLOCKED→DOING，子批数 3→4→5） |
| 21:43:19 / 21:43:54 | `operation.go` / `operation_test.go` 写盘 |
| 21:47 / 21:48 / 21:55 | `reconciliation.go` 等继续追加，`internal/finance` 最终 **14 个文件** |
| 21:34:30 | `golangci-lint` **一次 exit=1**：`internal/finance/ledger_test.go:67:16 unparam`（文件正在被写，随后自行转绿） |
| 21:39 / 21:44 / 21:57 | 同一命令 `go test ./internal/finance/ -cover` 分别得 **89.6% / 89.8% / 88.8%** |

**结论**：P2-JWT-001 的代码冻结了，但**仓库没有冻结**——审查窗口内有另一条工作流在写 `internal/finance` 与队列。

---

## 2. 门禁实跑（cwd `E:\caiwu\reconstruction`，`$env:GOSUMDB=sum.golang.org`）

窗口 **21:55:39 – 21:57:39**，结论以此为准。

| # | 命令 | 退出码 | 关键输出 |
| --- | --- | --- | --- |
| 1 | `go build ./...` | **0** | 无输出 |
| 2 | `go vet ./...` | **0** | 无输出 |
| 3 | `golangci-lint run --allow-parallel-runners ./...` | **0** | 0 issues |
| 4 | `go test ./... -race -count=1` | **0** | **18 个包 ok**（`cmd/api`、`internal/finance`、其余 16 个 platform 包），无 FAIL |
| 5 | `go test ./internal/platform/authz/ -count=1 -cover` | **0** | `coverage: 93.6% of statements`（≥80%） |
| 6 | `govulncheck ./...` | **0** | `No vulnerabilities found` / `Your code is affected by 0 vulnerabilities` |
| 7 | `gofmt -l internal cmd` | **0** | 无输出 |
| 8 | 冻结清单校验 | **0** | `sha256sum -c`：49/49 OK，0 drift |

早期一次（21:42:10–21:43:02）同样 build/vet/lint/test/vuln 全 0，可与上表互相印证。

> **门槛未被放宽**：`grep -rn "t\.Skip|SkipNow" --include=*_test.go .` 仅命中 `internal/platform/runtime/hostenv_test.go:62,70`（环境探测类，缺 tzdata / 缺 CA 时跳过，属有效发现且**不在本批范围**）；`//nolint` 6 处**全部带 linter 名 + 原因**（`errs.go:69 gosec` 等，均早于本批或在白名单文件内）；`.golangci.yml` / `ci.yml` 的 diff 只增不减（新增 3 条 depguard 规则、`continue-on-error` 为零）。

---

## 3. S-1 ~ S-5 逐条

### 3.1 S-1 `iss` 契约 — PASS

```text
$ grep -c '"iss"' docs/API-DESIGN.md
1
```

`docs/API-DESIGN.md:199` 载荷示例含 `"iss": "caiwu"`；`:205-213` 有字段说明表（`iss` 一行写明「服务端强制校验，与 `JWT_ISSUER` 不一致即 `IDN_UNAUTHENTICATED`」）；`:218-223` 有四个上限表（8192 / 4096 / 128 / jti≤128）。

与实现逐值核对：`codec.go:47` = 8192、`:54` = 4096、`:62` = 128、`:282` `cl.Issuer != c.issuer` → 401。**一致**（`sub ≤64` 只在实现里，契约表未单列——不构成安全缺口，见 §7 建议）。

### 3.2 S-2 回滚脚本 — PASS（**本轮做了真实演练，这是前几轮从未有的**）

脚本在卡的 `:167-221`。静态符合项：`set -euo pipefail`（`:169`）、`ROOT="$(git … rev-parse --show-toplevel)"`（`:172`）、`fail()`（`:175`）、`[ -e "$p" ] && fail`（`:186`）、`[ -d internal/platform/authz ] && fail`（末段）。

**演练方式**（只读约束下唯一能证明「回滚可用」的办法）：`git clone --shared` 到系统临时目录，覆盖工作树的 `reconstruction/`，在**副本**中从脚本声明的位置原样执行：

```text
$ bash .tmp/rollback-p2-jwt-001.sh
✅ 回滚完成：authz 已删除、main.go 已还原、构建通过
SCRIPT_EXIT=0

$ ls reconstruction/internal/platform/authz        → No such file or directory  ✓
$ ls reconstruction/cmd/api/                       → main.go  main_test.go      ✓
$ grep -c newAuthManager reconstruction/cmd/api/main.go → 0                      ✓
$ grep -c '"iss"' reconstruction/docs/API-DESIGN.md     → 0（文档已还原）        ✓
$ ls reconstruction/docs/ENGINEERING.md            → 保留（正确，未跟踪文件）    ✓
$ ls reconstruction/internal/platform/cache        → cache.go cache_test.go     ✓
$ go build ./...  → 0   $ go vet ./... → 0   $ go test ./... -count=1 → 0
```

**这同时关掉了前 9 轮反复出现的 G-2（回滚删 `authz/` 而 `cache` 仍 import 它）**：`cache/cache.go:12-21` 现在只 import 标准库 + `go-redis` + `platform/config`，**不再 import `authz`**；两者由 `cmd/api/auth_wiring.go:95` 的编译期断言 `var _ authz.RedisClient = (*cache.RevokerAdapter)(nil)` 连接。`grep -rn 'internal/platform/authz' --include=*.go .` 的非自引用命中只剩 `cmd/api/auth_wiring.go:17` 与 `auth_wiring_test.go:12`，**两者都在脚本的删除集合内**。→ 回滚后构建成立，**已实测**。

演练副本已删除，主仓库 `git status --porcelain` 条目数 72 与开审时一致，`sha256sum -c` 0 drift。

### 3.3 S-3 checkout 列表不含未跟踪的 `ENGINEERING.md` — PASS

```text
$ awk '/^DOCS=\(/,/^\)/' docs/tasks/P2-JWT-001.md | grep -c ENGINEERING
0
```

`DOCS=( … )`（`:197-210`）为 12 个已跟踪文档，`ENGINEERING.md` 只在正文里被**解释为「不在列表内」**（`:211-212`、`:232`）。演练中它也**确实被保留**（§3.2 第 5 行）。

> brief 的第 2 步写 `echo "S-3 无ENGINEERING:"; grep -c 'ENGINEERING.md' docs/tasks/P2-JWT-001.md` → 期望 **0**，实测 **5**。这 5 处全部是「说明它为什么不在列表里」的散文。按字面判 FAIL 会误伤；我按**语义与演练结果**判 PASS，并把 brief 的这条检查项记为**设计缺陷**（应改为 `awk` 取 `DOCS=( … )` 区段）。

### 3.4 S-4 文档无覆盖率数字 — **FAIL（G-1）**

brief 指定的 grep（我按其**全部文档**口径重跑，而非只 3 个文件）：

```text
$ grep -rEn '\b(6[0-9]|7[0-9]|8[0-9]|9[0-9]|100)\.[0-9]%' docs/ --include=*.md | grep -v 'docs/reviews/'
docs/QUEUE.md:53:| P3-FINANCE | … 覆盖率 89.6%（门槛 80%）…
docs/RUNLOG.md:1745:| S-4 | … 文档 92.2% vs 实测 61.8% … 62.5% vs 实测 84.1% …
docs/RUNLOG.md:1862:`internal/finance` 覆盖率 **91.2%**（核心域门槛 80%，已满足）。
docs/RUNLOG.md:1888:门禁：build/vet/lint/test 全 0；`internal/finance` 覆盖率 **89.6%**。
docs/RUNLOG.md:1919:门禁：build/vet/lint/test 全 0；`internal/finance` 覆盖率 **89.5%**。
```

外加 brief 未覆盖但同样违反 ADR-012 的一处：

```text
$ grep -nE '[0-9]+%' docs/ENGINEERING.md
237:| 覆盖率 | `authz` 见 `LEDGER.md` 实测 / `config` 78% / `errs` 63% / `httpx` 73% | …
```

**为什么这是 BLOCKER 而不是「别人的问题」**：

1. **数字不可复现**。同一条命令在同一棵树上的三次测量：
   ```text
   21:39  coverage: 89.6% of statements
   21:44  coverage: 89.8% of statements
   21:57  coverage: 88.8% of statements
   ```
   文档里同时存在 **91.2% / 89.6% / 89.5%** 三个互相矛盾的终值（`RUNLOG.md:1862/1888/1919`）。这正是 ADR-012（`DECISIONS.md:305`）要用「不写数字」消灭的失效模式，而该 ADR 是本批自己立的。
2. `QUEUE.md:53` 与 `RUNLOG.md:1862-1919` 属**并发写入的 P3 工作**（21:41 后落盘，见 §1.2），**不属本批的文件范围**——但 ADR-012 是**项目级**约束，且 brief 的判据是「S-4 未修即 FAIL」。我把归属写清楚（G-3 单列流程责任），不替执行会话把它解释成例外。
3. `docs/ENGINEERING.md:237` 是本批白名单内文件（卡 `:60` 明确列了 `ENGINEERING.md` §11「实测状态据实改写」）。这一处**确实**应在本批修掉，且数值近似正确（我测 78.0 / 63.5 / 72.7），说明作者知道口径却仍写了具体值——与 ADR-012 直接冲突。

### 3.5 S-5 文档无具体行数 — 字面 PASS，实质未修

```text
$ grep -rn '2914\|2886\|2808' docs/QUEUE.md docs/LEDGER.md docs/RUNLOG.md docs/ASSUMPTIONS.md docs/ENGINEERING.md docs/tasks/P2-JWT-001.md
（零命中）
```

→ 字面判据成立，**PASS**。但同一件事的实质部分没做，见 G-2。

---

## 4. 打回项与最小修正

### G-1 [BLOCKER] 覆盖率数字仍在文档里，且不可复现

- 证据：见 §3.4 的 grep 原文。`docs/ENGINEERING.md:237`、`docs/QUEUE.md:53`、`docs/RUNLOG.md:1745/1862/1888/1919`。
- **最小修正**（逐行，不要「清理一下数字」）：
  1. `docs/ENGINEERING.md:237` → 整行改为：`` | 覆盖率 | 当场测：`go test ./internal/platform/<pkg>/ -cover`（ADR-012 禁止写值） | 核心域 80% 门槛在 P3 生效 | ``
  2. `docs/QUEUE.md:53` → 删去 `覆盖率 89.6%（门槛 80%）`，改为 `覆盖率当场测（ADR-012）`。
  3. `docs/RUNLOG.md:1862` / `:1888` / `:1919` → 删去 `覆盖率 **xx.x%**` 字样，改为 `覆盖率当场测（见 ADR-012）`。
  4. `docs/RUNLOG.md:1745` 是**历史审查记录**（记录 S-4 这条打回本身），可保留，但需在行首加 `（历史时点，2026-11-16 21:0x）`，以区别于「当前状态」。
- **验收**：`grep -rEn '\b(6[0-9]|7[0-9]|8[0-9]|9[0-9]|100)\.[0-9]%' docs/ --include=*.md | grep -v 'docs/reviews/' | grep -v '历史时点'` **零命中**。

### G-2 [阻塞] 「唯一来源」指针悬空（上一轮 S-5 的原项，未修）

- 证据：`docs/QUEUE.md:44` 写「authz 覆盖率与行数见 `LEDGER.md` 的实测表（唯一来源）」；`docs/LEDGER.md:23` 写「**见下方实测表**」；`docs/LEDGER.md:169` 写「`coverage: 见下方实测表`」。
  而 `docs/LEDGER.md:182` 明写「**行数与覆盖率不写入本文档**」，`:184-190` 给的是「当场测」的命令，**没有任何表**。
  `RUNLOG.md:1113/1209` 也各自写「唯一来源见 `LEDGER.md` 实测表」。
- **最小修正**（二选一，推荐 ①）：
  1. 三处指针改为指向**本目录报告 + 命令**：`QUEUE.md:44` → 「见 `docs/reviews/review-P2-JWT-001-1.md` §2 与当场测命令」，`LEDGER.md:23/169` 同改；`RUNLOG.md:1113/1209` 同改。删除「实测表」这个词。
  2. 或真的在 `LEDGER.md` 补一张表，但**不得带具体数值**（与 ADR-012 冲突），故 ① 更自洽。
- **验收**：`grep -rn '实测表' docs/QUEUE.md docs/LEDGER.md docs/RUNLOG.md` **零命中**。

### G-3 [BLOCKER · 流程越界] `P3-FINANCE` 在门禁未满足时启动

- 证据：
  ```text
  $ git show HEAD:reconstruction/docs/QUEUE.md | sed -n '52p'
  | P3-FINANCE | 财务域实现 | P3 | **BLOCKED** | **顺序约束**：财务域未过审，不得启动 `catalog` 及后续域。依赖 P2 |

  $ sed -n '53p' docs/QUEUE.md
  | P3-FINANCE | 财务域实现（31 条 C-FIN-*） | P3 | **DOING** | **已完成 5/10 子批**：… 覆盖率 89.6% …
  ```
  `docs/tasks/P3-FINANCE.md:2` 仍为 `status: todo`（与 QUEUE 的 DOING/5 子批**互相矛盾**）。
  `internal/finance/` 现有 14 个文件（`account/ledger/lot/operation/reconciliation…`），mtime 21:26–21:55，**全部在本次审查窗口内产生**，且 `git ls-files internal/finance` = 0（未跟踪）。
  该批次的解除条件（`QUEUE.md` 原 P3 行）是「`P2-JWT-001` / `P2-CROSS-CUT` / `P2-SKELETON` 三个 P2 批次**双审 PASS**」，当前 `QUEUE.md:44/:52` 均为 **DOING**，且本报告就是 P2-JWT-001 的 FAIL。
- 违反：《重构任务文档》§3 红线 10（「在没有领域模型与 API 设计定稿的情况下开始写业务代码」的姊妹约束：批次顺序门禁）与 `CLAUDE.md`「财务域未过审不得启动 `catalog`」所依托的 P2 前置条件。
- **最小修正**（不要求回滚已写代码，但要求状态与门禁一致）：
  1. `docs/QUEUE.md:53` 的 `P3-FINANCE` 状态改回 **BLOCKED**，说明栏写「代码已在工作树（`internal/finance`，未跟踪），但**不予验收**；解除条件不变：P2 三批双审 PASS」；
  2. `docs/tasks/P3-FINANCE.md:2` 改为 `status: blocked`，并在卡首行注明「工作树草稿不构成交付」；
  3. 在 `RUNLOG.md` 记一条：P3 发生在 P2 PASS 之前，属**流程违规**，由仓库所有者裁定是否接受该草稿。
- **验收**：`grep -n 'P3-FINANCE' docs/QUEUE.md` 显示 `BLOCKED`；`head -3 docs/tasks/P3-FINANCE.md` 与 QUEUE 状态一致。

### G-4 [阻塞] 多份文档与实现相反

| # | 文件:行 | 现在的错话 | 实际情况（证据） |
| --- | --- | --- | --- |
| a | `docs/ENGINEERING.md:239` | 「OTel / Prometheus / `/metrics` ❌ **未接入**；`go.mod` 无相关依赖；`cmd/api` 无 `/metrics`」 | `go.mod:12` `prometheus/client_golang v1.25.0`；`cmd/api/main.go:176` `r.Method(http.MethodGet, "/metrics", metrics.Handler())`；`cmd/api/main_test.go:146` 有断言 |
| b | `docs/ENGINEERING.md:236` | 「`make generate-check` ❌ 无法执行（`sqlc.yaml`/`db/queries/`/`db/gen/` 缺失）」 | 三者**全部存在**：`sqlc.yaml`、`db/queries/finance/accounts.sql`、`db/gen/{accounts.sql.go,db.go,models.go,querier.go}` |
| c | `docs/ENGINEERING.md:234` | 「`go test ./... -race` ✅ … `cmd/api` + `platform/{authz,config,errs,httpx}` 全 ok」 | 实测 **18 个包** ok（含 `internal/finance`、`archive/audit/backup/cache/contract/db/idempotency/obs/ratelimit/rollout/runtime/validate`） |
| d | `docs/ASSUMPTIONS.md:232`（L-7） | 「**Redis 适配层尚未实现**（`RedisClient` 只有接口 + 测试用 `fakeRedis`）」 | `internal/platform/cache/cache.go:74-202` 已实现 `RevokerAdapter`（`SET…NX EXAT` + `MGET` + Lua/`TIME`），`cmd/api/auth_wiring.go:95` 有编译期断言 |
| e | `docs/ASSUMPTIONS.md:234`（L-9） | 「`exp` 无上限 … **P3 装配时**应在 `New` 里校验 `AccessTTL` 上界」 | 已实现：`codec.go:75` `maxAccessTTL = 24h`、`authz.go:137-139` 拒绝超限、`authz_test.go:1746` `TestAccessTTLUpperBound` |
| f | `docs/DECISIONS.md:265`（ADR-010 影响段） | 「适配层在 `cmd/` 装配时实现（P2 后续批次）。在那之前 `RedisClient` 只有测试用 `fakeRedis`」 | 同 d；且适配器在 `platform/cache` 不是 `cmd/` |
| g | `docs/QUEUE.md:67` | 「`internal/platform/` **15 个包**全部实现 … `cmd/api` **已接 authz 中间件**」 | `ls -d internal/platform/*/ \| wc -l` = **16**；`requireAuth`（`auth_wiring.go:67`）**生产无调用点**（`grep -rn 'requireAuth(' cmd/api/*.go` 只命中 `_test.go:126,210,247`），`/api/v1` 是空挂载组（`main.go:181-184`） |

- **最小修正**：a 改为「Prometheus/`/metrics` ✅ 已接入（`go.mod:12`、`main.go:176`）；OTel trace ❌ 未接入」；b 改为「`make generate-check` ✅ 可执行（缺 `make` 本机，见 H-4）」；c 改为「18 个包 ok」；d/e/f 按「已实现 / 已关闭」改写并保留仍未验证的部分（真实 Redis 的 `EXAT` 语义未用 testcontainers 验证——这条是**真**限制，应保留）；g 改为「16 个包；`cmd/api` 已构造 `Manager`，**受保护路由与 Redis 注入待 P3**，`/api/v1` 为空挂载组」。
- **验收**：`grep -n '未接入' docs/ENGINEERING.md` 只剩 OTel 一行；`grep -n '尚未实现' docs/ASSUMPTIONS.md` 零命中；`grep -n '15 个包' docs/QUEUE.md` 零命中。

### G-5 [阻塞] 执行卡对 `cmd/api/main_test.go` 的描述失实

- 证据：卡 `:49-52` 称该文件改动是「去掉 `//nolint:errcheck` … **不改变测试语义**」。
  实际 `git diff HEAD -- cmd/api/main_test.go`：

  ```diff
  -func TestNewRouterReadyz(t *testing.T) {
  +func TestNewRouterReadyzNoCheckers(t *testing.T) {
     …
  -     if rec.Code != http.StatusOK {
  +     if rec.Code != http.StatusServiceUnavailable {
  ```
  并**新增** `TestReadyzAllHealthy`、`TestReadyzOneFailing`、`TestReadyzSlowDependencyTimesOut`、`TestMetricsEndpoint`、`TestMetricsRecordsRoutes`；测试函数由 `HEAD` 的 **6 个**增至 **11 个**（`git diff --numstat` = **+100 / −4**）。

  即：这是**语义变更 + 5 个新用例**（变更本身是**正确的**：旧的 `/readyz` 硬编码 `{"db":"ok","redis":"ok"}`，依赖挂了也回 200，属 fail-open），但执行卡把它描述成「只去 nolint、不改语义」，**台账不实**；且白名单只列了「去 nolint」这一项，实际交付超出授权范围。
- **最小修正**：卡 `:49-52` 改写为：「`main_test.go` ——(1) 去掉他人引入的 `//nolint:errcheck`，改 `errors.Is(err, http.ErrServerClosed)`；(2) **语义变更**：`/readyz` 由「永远 200」改为「无检查项即 503」，并新增 4 个 readyz/metrics 用例。变更属 fail-closed 修正，**不是**语义保持。」并把「5 个新用例」写进白名单。
- **验收**：`grep -n '不改变测试语义' docs/tasks/P2-JWT-001.md` 零命中；`sed -n '49,52p'` 与 diff 一致。

### G-6 [中] 三处符号/注释漂移

| 文件:行 | 现状 | 应为 |
| --- | --- | --- |
| `internal/platform/authz/authz_test.go:292` | 注释「（见 `TestIssuerMismatchRejected`）」 | `TestIssuerEnforced`（同文件 `:899`）——上一轮已指出，未修 |
| `internal/platform/authz/authz.go:283` | 「`revoke.go` 的 `minWaterlineTTL`」 | `MinWaterlineTTL`（`revoke.go:44` 已导出）——上一轮 B-9，未修 |
| `internal/platform/cache/cache.go:100` | 「`MIN_WATERLINE_TTL` 的下限保护（见 authz 包与 Lua）」放在 `SetNXAt` 注释里 | jti 条目**无**下限保护（`SetNXAt` 不接收 minTTL，只靠 token `exp` 必在未来，见 A-11 L-8）——上一轮 B-11，未修 |

- **验收**：`grep -rn 'TestIssuerMismatchRejected\|minWaterlineTTL\|MIN_WATERLINE_TTL' internal/ --include=*.go` 零命中。

---

## 5. 安全抽查（5 项，全部 PASS）

| # | 检查点 | 结论 | 证据 |
| --- | --- | --- | --- |
| 1 | 算法固定 HS256、**不按 token 自述 alg 选路** | **PASS** | `codec.go:29` `algHS256`；`:228` `if h.Alg != algHS256 → 401`；全文唯一 `hmac.New(sha256.New, c.secret)`（`:324`），无 alg 分支。测试覆盖 4 种混淆：`alg=none`、真 HS512 签名、HS256+RSA 公钥当密钥、真 RS256（`authz_test.go:431-471`） |
| 2 | `hmac.Equal` 常量时间；jti 用 `crypto/rand` | **PASS** | `codec.go:244` `if !hmac.Equal(sig, want)`；`:340` `rand.Read(b[:])`；`grep 'math/rand'` 只命中注释 `:124`、`:337`，**无 import** |
| 3 | 吊销存储故障 **fail-closed** | **PASS** | `authz.go:192-195` → `errs.CodePLTInternal`（500）；`revoke.go:172-176` 存储错误返回 error、不返回 false；水位值损坏时 `:185-189` 显式报错而非放行 |
| 4 | 凭据不进日志 | **PASS** | `grep -c 'slog\.' internal/platform/authz/*.go` = **0/0/0/0**；`codec.go` 的 401 只给结构性原因（`alg`/`typ`/`iss` 原值不回显，见 `:229`、`:273`、`:283` 注释），`TestIssuedTokenNotInErrors`（`:1722`）锁定 |
| 5 | 未认证路径有长度上限 | **PASS** | `codec.go:210` `len(token) > maxTokenLen` **在 `strings.Split` 与 base64 解码之前**；`:253` `payloadRaw > maxClaimsBytes` 在 `json.Unmarshal` 之前；`:279` scopes、`:269` sub；签发侧同源（`:130-138` + `checkTokenSize :178-188`，`TestIssueAndVerifyShareLimits :1059`） |

补充两条我主动查的：

- **主体级吊销满足 `C-IDN-025`**：`RevokeAllForSubject`（`authz.go:255-287`）写水位 `before+1`；`authz_test.go:1564-1615` 断言「禁用前签发的失效 / 同一秒签发的失效 / 水位之后放行 / 水位过期时刻 = now+accessTTL+skew」；隔离性在 `revoke.go` 层由 `:1498-1513`（其他主体、另一端）覆盖。
- **不完整 ref 不得跳过主体检查**：`revoke.go:63-74` `validateRef` 在 Redis 与 Memory 两个实现里都调用（`:166`、`:295`），`TestRevokedRejectsIncompleteRef`（`:1212`）锁定。→ 这是上一轮 D-2 的修复，**成立**。

**未发现**：认证绕过、fail-open、凭据入日志、门禁放宽。

---

## 6. 超预算裁定（独立判断，不默认接受）

**实测**：`wc -l internal/platform/authz/*.go` = 305 + 365 + 359 + 1864 = **2893**（≈ 400 行预算的 **7.2×**）。

- **接受 `authz` 四文件的超预算**。我自己读码验证了卡的论证：`Verify` 不查吊销即 fail-open（`authz.go:186-195`）；`Issue` 不与 `Verify` 共用上限会产出「登录成功、每请求 401」（`codec.go:161-166`）；无主体水位则不满足 `C-IDN-025`（`authz.go:255-287`）。三者**任一单独合入都留下「测试绿但线上不安全」的中间态**，按可独立验收的功能边界确实拆不开。测试占 64.4%，压到 400 行只能砍拒绝路径覆盖——那是降低门禁，不可接受。
- **不接受把 `cache` / `cmd/api` / 其余 platform 包 / `internal/finance` 计入本批 diff**。卡 `:68-77` 自己已把它们标为 `P2-SKELETON-*` / `P2-CROSS-CUT-*` 等**别的子批**；且它们能独立回滚（§3.2 演练已证）。本批的可验收单元 = `authz` + 文档。
- **卡 `:244`/`:247` 的引用不合格**：两处都指向「`LEDGER.md` 实测表」，而该表不存在（G-2）。裁决口径应以本报告 §6 的 2893 为准。

---

## 7. 建议（非阻塞，但会误导下一轮）

1. `docs/API-DESIGN.md` 的 `sub` 行补「≤64 字节」（实现 `codec.go:69/:269` 已强制，契约缺）。
2. `docs/ASSUMPTIONS.md` L-4 未提「prod 下 `main.go:72` 传 `nil` → `newAuthManager` 必返回错误 → **进程拒绝启动**」（`auth_wiring.go:28-31`）。这是刻意的 fail-closed，但**没有任何文档登记**，而 `ops/PRODUCTION.md` 假定服务能起（systemd `Restart=always` 会变成重启循环）。至少应写成一条已知限制 + P3 装配待办。
3. brief 的两条检查项与事实不匹配，建议改：S-3 用 `awk` 取 `DOCS=( … )` 区段而非全文 `grep -c`；S-4/S-5 应补齐 `docs/ENGINEERING.md` 与 `docs/tasks/*.md`（本次 `QUEUE.md` / `RUNLOG.md` 的漏网正因 brief 只列了 3 个文件）。

---

## 8. 只读与非侵入声明

- 除本报告外**未写任何文件**；未改代码，未改 `QUEUE.md` / `LEDGER.md` / `RUNLOG.md` / 执行卡。
- 回滚演练与变异均在**系统临时目录的 `--shared` 克隆**中完成，副本已删除（`rm -rf` 后确认不存在）。
- 主仓库复验：`git status --porcelain` = 72 条（开审时 72），`sha256sum -c final-all.sha256` = 49/49 OK。
- 本报告结论对应 **2026-11-16 21:57:39** 的树；`internal/finance` 在该时刻之后仍在被并发写入（21:55 仍有 14 文件），故 §1.2 的漂移记录不作为对 P2-JWT-001 代码的判据，只用于说明「仓库未冻结」。

---

## 9. 最终裁定

**FAIL**

| # | 级别 | 打回项 | 最小修正 |
| --- | --- | --- | --- |
| **G-1** | **BLOCKER** | `ENGINEERING.md:237`、`QUEUE.md:53`、`RUNLOG.md:1745/1862/1888/1919` 仍有覆盖率数字，且实测三次得 89.6/89.8/88.8，文档却写 91.2/89.6/89.5 → 不可复现，违反 ADR-012 | 四处删数字改「当场测」；`:1745` 标「历史时点」 |
| **G-2** | **阻塞** | `QUEUE.md:44`、`LEDGER.md:23/169`、`RUNLOG.md:1113/1209` 指向的「`LEDGER.md` 实测表」不存在（`LEDGER.md:182` 明写不写数字）——上一轮 S-5 原项 | 指针改指本报告 + 当场测命令；`grep 实测表` 零命中 |
| **G-3** | **BLOCKER · 流程** | `P3-FINANCE` 由 BLOCKED 翻为 DOING、交付 5/10 子批（`internal/finance` 14 文件，21:26–21:55），而 P2 三批均未 PASS；执行卡仍 `status: todo` | QUEUE/卡状态改回 BLOCKED；RUNLOG 记录违规并交所有者裁定 |
| **G-4** | **阻塞** | `ENGINEERING.md:234/236/237/239`、`ASSUMPTIONS.md:232/234`、`DECISIONS.md:265`、`QUEUE.md:67` 与实现相反（`/metrics` 已接、sqlc 三件套已存在、16 而非 15 个包、`requireAuth` 无生产调用点） | 逐行按 §4 表格改写 |
| **G-5** | **阻塞** | 卡 `:49-52` 称 `main_test.go`「不改变测试语义」，实际把 `/readyz` 断言 200→503 并 +5 用例 | 改写为「语义变更 + 5 新用例」，并入白名单 |
| **G-6** | 中 | `authz_test.go:292` 悬空测试名、`authz.go:283` 旧符号、`cache.go:100` 错误注释 | 三处按 §4 表格改 |

**S-1 ~ S-5：S-1 PASS / S-2 PASS（并首次完成真实回滚演练）/ S-3 PASS / S-4 FAIL / S-5 字面 PASS 但指针悬空（G-2）。**
**门禁：全绿**（build/vet/lint/test/vuln/gofmt 均 0；`authz` 93.6%）。
**安全实现：未被攻破**，5 项抽查全 PASS，前几轮的 fail-open 防线（fail-closed、不完整 ref、上限同源）均成立且有测试锁定。
**超预算：接受 `authz` 2893 行（7.2×）**，理由见 §6；`cache`/`cmd`/`finance` 不计入本批。

修完 G-1 ~ G-6 后可进入第 10 轮确认。**其中 G-3 需要仓库所有者裁定**（是否接受在 P2 PASS 前已写的 `internal/finance` 草稿），执行会话无权自行豁免。
