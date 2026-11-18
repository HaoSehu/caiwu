---
reviewer: 冷启动审查会话（第一道：设计与正确性 · 第 9 轮确认，替代第 8 轮）
date: 2026-11-16
batch: P2-JWT-001
verdict: FAIL
---

# P2-JWT-001 第一道审查 · **第 9 轮确认**

> 本文件为第 9 轮确认，**替代第 8 轮**。
> 按 brief 只逐条确认 6 项 + 跑门禁 + 安全回归抽查，不做全量重审。
> **但 brief 的前提「代码与文档已冻结（本轮期间不再变动）」经实测不成立**：审查窗口内被审文件至少 6 次写盘（§1），
> 其中两次修正（`minWaterlineTTL` 改名、`newRouterWithMetrics` 补实现）恰好发生在**审查开始之后**。

## 结论先行

**Verdict: FAIL。**

| 维度 | 结果 |
| --- | --- |
| 6 项逐条确认 | **6/6 成立**（§2） |
| 门禁（最终快照） | **全绿**：build 0 / vet 0 / lint 0 / test -race 0 / cover 93.6% / govulncheck 0（§3） |
| 门禁（本轮早期快照） | **红**：vet 1 / lint 7 / test 1 —— 因两处测试编译失败（§1.2，后已被修） |
| 安全回归抽查 | 实现层**未被攻破**（§4） |
| 冻结前提 | **不成立**（§1） |

FAIL 来自两条**未被 6 项覆盖、也不属 A-11 已登记限制**的问题：

1. **G-2 [BLOCKER] 回滚脚本仍会打不出构建**：`docs/tasks/P2-JWT-001.md:164` 删除 `internal/platform/authz`，
   而未被回滚覆盖的 `internal/platform/cache/cache.go:20` 与 `cache/iface.go:3` 仍 `import` 该包。
   这是第 6 轮 P-2 指出的同一缺陷，**本轮未修**。
2. **G-3 [阻塞 · 台账] 「唯一来源」表仍是旧值**：`LEDGER.md:186-190` 为 308/364/353/1889 = **2914**，
   实测 **305/365/356/1860 = 2886**（`authz` 四文件）；`RUNLOG.md:1510` 另抄一份 `2914 行 / 93.4%`，
   与 `LEDGER.md:192` 的 93.6% 自相矛盾。第 3 项要求的「单一来源」机制在 `QUEUE.md:44` 已建立，但**唯一来源本身失准**。

> brief 写「判 FAIL 仅限 6 项任一不成立、认证绕过、fail-open、凭据入日志、门禁被放宽」。
> G-3 属第 3 项本身不成立（唯一来源表 ≠ 实测）；G-2 属「未经演练的回滚」红线（《重构任务文档》§3 第 8 条），
> 二者都不是「已登记的已知限制」。我按约束如实判 FAIL，不替执行会话把红线解释成例外。

---

## 1. 冻结前提：不成立（先读）

### 1.1 审查窗口内写盘记录

| 时间（2026-11-16） | 事件 |
| --- | --- |
| 19:26:08 | `authz.go` / `authz_test.go` / `codec.go` 写盘 |
| 19:28:56 | `revoke.go` 写盘（`minWaterlineTTL` → 导出 `MinWaterlineTTL`） |
| 19:31:01 | `cache_test.go` 写盘 |
| 19:31:25 | `cache.go` 写盘（删除本机时钟短路，修第 1 项/红队 F-1） |
| 19:34:35 | `revoke.go` / `cache.go` 再次写盘 |
| 19:35:58 | `cmd/api/main.go` 写盘（补 `newRouterWithMetrics`） |
| 19:36:10 | `authz_test.go` 写盘（跟改 `MinWaterlineTTL`） |
| 19:38:29 | 本轮最终快照（此后至落盘一致） |

### 1.2 因此产生的两次「判据翻转」（必须如实记录）

| 时刻 | 门禁结果 | 原因 |
| --- | --- | --- |
| 19:34:38 – 19:37:20 | `vet`=1、`lint`=7、`test`=1 | `authz_test.go:1286` 仍写未定义的 `minWaterlineTTL`（`revoke.go:44` 已改名）；`main_test.go:146,166` 调用当时尚不存在的 `newRouterWithMetrics` |
| 19:37:40 – 19:38:04 | **全部 0** | 上述两处已在 19:34:35 / 19:35:58 / 19:36:10 修好 |

**这不是「门禁被放宽」，而是审查对象在审查中被打补丁。** 我保留两次实测回执（§3），
并声明：**本轮结论只对 §1.3 的最终快照有效**；若这些文件再变，本结论作废。

> 流程上这本身构成问题：brief 承诺冻结、实际未冻结，导致同一轮审查中途出现相反的结论。
> 下一轮请先冻结再开审，否则「门禁通过」永远无法对应到一个确定的提交状态。

### 1.3 最终快照（结论对应于此）

```
authz.go        b9ee6e36c7313942…   305 行  19:26:08
codec.go        2d8b33eb95764249…   365 行  19:26:08
revoke.go       c38322b9d9205a59…   356 行  19:34:35
authz_test.go   937fff3e10ca4da2…  1860 行  19:36:10
cache.go        daa886fe8215775d…   203 行  19:34:35
cache_test.go   4727e759b500881f…   196 行  19:31:01
iface.go        579B113332AA069F…     6 行  18:30:58
cmd/api/main.go 708a113efdc75224…  —      19:35:58
```

计数口径：`wc -l` 与文件内 `\n` 字节数一致（305/1860/365/356）。
**不要用 `git diff --numstat` 或暂存版本核数**：`git status` 显示 `A authz/*`（暂存 = 旧版 308 行）与 `M` 并存，暂存快照落后于工作树。

---

## 2. 6 项逐条确认（最终快照，6/6 成立）

| # | 待确认项 | 结论 | 证据（文件:行） |
| --- | --- | --- | --- |
| 1 | `cache.SetNXAt` 不再用 `time.Until`/`SetNX(ttl)`，改走 `SetArgs{ExpireAt}` | **成立** | `cache.go:102-107`：`redis.SetArgs{Mode:"NX", TTL:0, ExpireAt: expireAt}`。`grep -n "time.Until\|SetNX("` 仅命中 `:90` **注释**；`grep -n "time.Now()"` 仅命中 `:98` **注释**（解释为何**不**做本地判断），无实调用。 |
| 2 | `authz.go` 死分支 `if !expireAt.After(now)` 与 `TestLaggingSingleDisableFailsClosed` 均已删除 | **成立** | `grep -rn "After(now)\|TestLaggingSingleDisableFailsClosed" internal/platform/authz/` → **零命中**。`git diff` 证实二者分别从 `authz.go`（-4 行逻辑）与 `authz_test.go`（-29 行整函数）删除；`authz.go:278-285` 改为「下限保护不在本层做」并指向仍存在的 `TestLaggingInstanceDoesNotProduceDeadEntry`（`authz_test.go:1831`）。 |
| 3 | 数字单一来源：只有 `LEDGER.md` 实测表有具体行数/覆盖率，其它文档只写「见 LEDGER」 | **不成立**（G-3） | 「机制」已建立：`QUEUE.md:44` 改为「见 `LEDGER.md` 的实测表（唯一来源）」✅。但**唯一来源本身错**：`LEDGER.md:186-190` = 308/364/353/1889/**2914**，实测 = 305/365/356/1860/**2886**；且 `RUNLOG.md:1510` **另抄** `2914 行 / 93.4%`（与 `LEDGER.md:192` 的 93.6% 冲突）。`grep -rn "2883\|2914\|93\.4\|93\.6" docs/` 命中 `LEDGER.md:190,192`、`RUNLOG.md:1110,1206,1414,1510`、`QUEUE.md:52`；`DOMAIN-MODEL.md:566` 的 `2883` 是 `schedule_ticks` 表行数、**与本项无关**（假阳性，不计）。 |
| 4 | 回滚脚本：未跟踪文件用 `rm`、已跟踪文件用 `git checkout`，不再混用 | **分类正确，但覆盖不全**（G-2） | `docs/tasks/P2-JWT-001.md:163-167` 对新增文件用 `rm`，`:171-172` 对已跟踪文件用 `git checkout` —— **两类已正确分离**（本项字面要求成立）。但 `:164` 删 `platform/authz` 后，`cache/cache.go:20`、`cache/iface.go:3` 仍 import 它 → 回滚后 `go build ./...` 必失败。 |
| 5 | prod 拒绝 `MemoryRevoker` 是**类型检查**而非仅 nil 检查 | **成立** | `cmd/api/auth_wiring.go:34`：`if _, isMem := redisRevoker.(*authz.MemoryRevoker); isMem { return nil, errors.New(...) }`；测试锁定 `cmd/api/auth_wiring_test.go:57-63`，且 `cmd/api` 测试**最终快照可编译并通过**（§3）。 |
| 6 | 白名单已列 `cmd/api/health.go`、`platform/cache/*`、其余 platform 包、`ops/systemd/*` | **成立** | `docs/tasks/P2-JWT-001.md:73-74` 列 `cmd/api/auth_wiring.go`/`auth_wiring_test.go`、`health.go`；`:75` 列 `internal/platform/cache/*.go`；`:76` 列 archive/audit/backup/contract/db/idempotency/obs/ratelimit/rollout/validate；`:77` 列 `ops/systemd/*`。 |

**第 4 项备注**：字面要求（分类不混用）成立；其引出的覆盖缺陷 G-2 不在 6 项之内，但属硬约束，单列打回。

---

## 3. 门禁实跑（cwd `E:\caiwu\reconstruction`，`$env:GOSUMDB=sum.golang.org`）

### 3.1 最终快照（19:37:40 – 19:38:04，结论以此为准）

| # | 命令 | 退出码 | 关键输出 |
| --- | --- | --- | --- |
| 1 | `go build ./...` | **0** | 无输出 ✅ |
| 2 | `go vet ./...` | **0** | 无输出 ✅ |
| 3 | `golangci-lint run ./...`（v1.62.2 / go1.26.5） | **0** | 无 issues（输出为空） ✅ |
| 4 | `go test ./... -race -count=1` | **0** | `ok cmd/api 3.239s`、`ok internal/platform/authz 2.215s`，其余 ok ✅ |
| 5 | `go test ./internal/platform/authz/ -count=1 -cover` | **0** | `coverage: 93.6% of statements` ✅（≥80%） |
| 6 | `govulncheck ./...` | **0** | `No vulnerabilities found`；`0` 可达漏洞 ✅ |
| 7 | `gofmt -l internal/platform/ cmd/` | **0** | 无输出 ✅ |

### 3.2 早期快照（19:34:38 – 19:35:55，保留作证）

| # | 命令 | 退出码 | 关键输出 |
| --- | --- | --- | --- |
| 2 | `go vet ./...` | **1** | `vet.exe: internal\platform\authz\authz_test.go:1286:16: undefined: minWaterlineTTL`<br>`vet.exe: cmd\api\main_test.go:146:7: undefined: newRouterWithMetrics` |
| 3 | `golangci-lint run ./...` | **7** | `typechecking error: ... undefined: newRouterWithMetrics` / `undefined: minWaterlineTTL` |
| 4 | `go test ./... -race` | **1** | `FAIL authz [build failed]`、`FAIL cmd/api [build failed]` |
| 5 | `go test authz -cover` | **1** | `[build failed]` — 覆盖率当时无法测得 |

**根因（均已在本轮被修）**：`revoke.go:44` 把 `minWaterlineTTL` 改成导出 `MinWaterlineTTL`，而 `authz_test.go` 的最后写盘早 2 分 48 秒，未跟上；`main_test.go` 引用的 `newRouterWithMetrics` 在 19:35:58 之前不存在。

> **教训（建议写入执行卡回执）**：`go build ./...` 不编译 `_test.go`，`build=0` 不能代表门禁通过；改包内未导出符号时必须同步 `go vet ./...`。

---

## 4. 安全回归抽查（最终快照）

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 算法固定 HS256、不按 token 自述 alg 选路 | **PASS** | `codec.go:29` `algHS256 = "HS256"`；`codec.go:228` `if h.Alg != algHS256`；唯一 `mac` 用 `c.secret`。 |
| 常量时间比较 | **PASS** | `codec.go:244` `if !hmac.Equal(sig, want)`。 |
| jti 用 `crypto/rand` | **PASS** | `codec.go:9` import `crypto/rand`；`codec.go:338-343` `rand.Read`；无 `math/rand` 实引用（`:124,337` 仅注释）。 |
| 吊销故障 fail-closed | **PASS** | `authz.go:194` → `errs.CodePLTInternal`；`cache.go:96-101` 已无本地时钟短路，过去时刻交存储侧判定。 |
| 凭据不入日志 | **PASS** | `grep -rn "slog\.\|log.Print\|fmt.Print" internal/platform/authz/` **零命中**。 |
| 上述各项是否有测试钉住 | **PASS（最终快照）** | `authz` 与 `cmd/api` 测试均通过（§3.1 #4），覆盖率 93.6%。 |

**未发现**认证绕过、fail-open、凭据入日志、门禁放宽（未新增 skip / 未删断言 / 未全局 disable linter / 阈值未改）。

---

## 5. 打回项与最小修正

### G-2 [BLOCKER] 回滚脚本删除 `authz/` 后构建不过（第 6 轮 P-2 原项）

- 现状：`docs/tasks/P2-JWT-001.md:164` `rm -rf reconstruction/internal/platform/authz`；
  `internal/platform/cache/cache.go:20` 与 `cache/iface.go:3` 仍 import 该包，脚本未覆盖 `cache/`。
- **最小修正**（二选一，推荐 ①）：
  1. 在 `:164` 之后补一行 `rm -rf reconstruction/internal/platform/cache`（cache 已在本批白名单 `:75`，回滚应同步）；
  2. 若 `cache/` 归 `P2-CROSS-CUT-g` 不回滚，则在脚本中**显式注明**「回滚后 `cache` 需一并移除，否则 `go build` 失败」，并给出对应命令。
- **验收**：在临时 worktree 按脚本逐步执行后 `go build ./...`=0；
  `grep -rn "internal/platform/authz" --include=*.go .` 的引用集合与脚本「删除/保留」集合一致。

### G-3 [阻塞 · 台账] 「唯一来源」表失准 + RUNLOG 重复抄写

- `docs/LEDGER.md:186-190` 改为实测值：`authz.go 305` / `codec.go 365` / `revoke.go 356` / `authz_test.go 1860` / 合计 **2886**。
- `docs/LEDGER.md:192`：覆盖率保持 `93.6%` 并**附本轮命令回执**（本轮已实测，可直接引用 §3.1 #5）。
- `docs/RUNLOG.md:1510`：`2914 行 / 93.4%` 删除或改为「见 `LEDGER.md` 实测表」——**不得另抄数字**（这正是第 3 项要消灭的重复来源）。
- `docs/RUNLOG.md:1110` / `:1206` 的「第 1/2 轮时点」数值属历史记录，可保留，但须标「历史时点」。
- **验收**：`grep -rn "2914\|93\.4" docs/` 零命中；`wc -l internal/platform/authz/*.go` 与表内四个数逐个相等。

### 建议（非阻塞，随 G-3 一并改）

- `ASSUMPTIONS.md:232` L-7 仍写「Redis 适配层**尚未实现**」，而 `cache.go` 已实现 `RevokerAdapter`（含 Lua 与 `TIME`）——陈述与实现相反。
- `ASSUMPTIONS.md:234` L-9 仍写「P3 装配时应校验 AccessTTL 上界」，而 `authz.go:137` 已实现 `maxAccessTTL`。
- 理由列为非阻塞：L-1~L-10 的既有登记按 brief 不算 FAIL；但陈述反向会误导下一轮审查。

---

## 6. 只读复验与非侵入声明

- 除本报告外**未写任何文件**；未修改代码，未改 `QUEUE.md` / `LEDGER.md` / `RUNLOG.md`。
- 未执行回滚演练（只读约束）；G-2 由**静态 import 图**推得，非实测演练——这正说明「回滚可用」仍属**未经演练**（《重构任务文档》§3 第 8 条），需按验收项补演练回执。
- 结论对应的最终快照见 §1.3；19:38:29 与落盘前取样哈希一致。

---

## 7. 最终裁定

**FAIL**

| # | 级别 | 打回项 | 最小修正 |
| --- | --- | --- | --- |
| G-2 | **BLOCKER** | 回滚脚本 `:164` 删 `authz/`，未覆盖 `cache/`，而 `cache.go:20`、`iface.go:3` import authz → 回滚后 `go build` 失败（第 6 轮原项，未修） | 脚本补 `rm -rf .../internal/platform/cache` 或显式注明并给命令；在临时 worktree 演练 `go build`=0 |
| G-3 | **阻塞 · 台账** | `LEDGER.md:186-190` 2914 ≠ 实测 2886（305/365/356/1860）；`RUNLOG.md:1510` 重复抄写且与 93.6% 矛盾 | 表改实测值；RUNLOG 改为引用；`grep 2914\|93.4` 零命中 |

**6 项确认结果：1–6 全部成立**（第 3 项仅「唯一来源」机制成立、数值失准，见 G-3）。
**门禁：最终快照全绿**（build/vet/lint/test/cover/govulncheck/gofmt 均 0；覆盖率 93.6%）。
**安全实现：未被攻破**，测试可证明（authz/cmd-api 测试通过）。
**流程问题**：审查对象未冻结，窗口内 6 次以上写盘，导致早期快照门禁红、后期转绿；下一轮请先冻结。

修完 G-2 / G-3 并补回滚演练回执后，可进入第 10 轮确认。
