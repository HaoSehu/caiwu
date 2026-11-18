---
reviewer: 冷启动审查会话（第一道 · 第 4 轮复验，替代第 3 轮）
date: 2026-11-16
batch: P2-JWT-001
verdict: FAIL
---

# P2-JWT-001 第一道审查（设计与正确性）· **第 4 轮**

> 本文件为第 4 轮复验，**替代第 3 轮**（第 3 轮原文已归档为 `review-P2-JWT-001-1-r3.md`，仍可查阅）。
> 我没有采信执行会话的任何摘要：以下每条结论都按**本轮冻结快照**重新读码、重跑门禁、做独立变异验证得出。

## 结论先行

**上一轮 6 条已修项里，5 条真实闭合**（R-3 / M1 / M2 / L-9 / L-7~L-10 记录），我用 `-overlay` 变异逐条确认了「把检查改回缺陷形态，测试确实变红」。
**但本批仍 FAIL**，2 条阻塞：

1. **R-4 复发**：执行会话自述「五份文档统一为 2643 行 / 93.3%」，**实际一处都没改**。全仓 `grep '2643\|93\.3'` 零命中；`LEDGER.md:23`、`QUEUE.md:44`、`ENGINEERING.md:217`、`docs/tasks/P2-JWT-001.md:169` 仍是 **2551 行 / 92.9%**。实测为 **2643 行 / 93.3%**。
2. **B-8 复发（未列在"本轮已修"的 6 项里，但第 1 轮 B-8 明确要求过）**：`codec.go:286` 的 `iat` 超前检查（`API-DESIGN.md:212` 明写的 60s 契约）**仍无任何测试钉住**。变异后全套测试保持绿色；我自写探针证明该检查实现正确，但仓库内没有测试能证明它存在。

另发现 2 条文档滞后（ADR-009 行号、ADR-010 原语名）与 1 条注释算术错误——都是**第 1 轮 B-12 / B-13 的原项**，换了位置仍然错。相加共 5 条打回。

> **不推翻设计**：待修项全部是「改三处数字 / 补一个用例 / 改两行 ADR / 改一行注释」。

---

## 0. 冻结快照（本轮边界）

本轮为**只读审查**，审查期间四个被审文件**未发生任何变化**（两次取样哈希一致）：

```
authz.go        c6f2d464a093b98a…  284 行   mtime 18:22:45
codec.go        d0950d5c184168da…  362 行   mtime 18:23:50
revoke.go       b8f9daf4006c0c8a…  326 行   mtime 17:48:24（与第 3 轮同哈希，未动）
authz_test.go   de9af8ed26cd1186… 1671 行   mtime 18:23:37
合计 284 + 362 + 326 + 1671 = 2643 行
```

- 权威计数：`wc -l` 与 `git diff --numstat` 一致（284/362/326/1671）。**注意**：`Measure-Object -Line` 在无尾换行时会少计一行，不要用它核数。
- 文档 mtime 均早于本轮取证开始（`LEDGER`/`QUEUE` 17:58、`ENGINEERING` 17:55、`RUNLOG` 18:18、`P2-JWT-001.md` 18:24、`ASSUMPTIONS` 18:22），审查期间文档亦未变动。
- **结论对应的快照即上表**；若这四个文件再次变化，本结论作废。

---

## 1. 门禁实跑（cwd `E:\caiwu\reconstruction`，`GOSUMDB` 已设为 `sum.golang.org`）

| # | 命令 | 退出码 | 关键输出 |
| --- | --- | --- | --- |
| 1 | `go build ./...` | **0** | 无输出 |
| 2 | `go vet ./...` | **0** | 无输出 |
| 3 | `golangci-lint run ./...`（v1.62.2） | **0** | `0 issues` |
| 4 | `go test ./... -race -count=1` | **0** | `cmd/api` ok；`platform/{authz,config,errs,httpx,idempotency,ratelimit,rollout,validate}` 全 ok |
| 5 | `go test ./internal/platform/authz/... -count=1 -cover` | **0** | **`coverage: 93.3% of statements`** |
| 6 | `go tool cover -func` | 0 | `RevokeAllSessions 100.0%`、`validateClaims 94.7%`、`parseAndVerifySignature 91.2%`、`New 100.0%`；仅 `AccessTTL 0.0%`（单行 getter） |
| 7 | `govulncheck ./...` | **0** | **0 reachable**（`go.mod` 已升至 go 1.26.11 / chi 5.5.0 / x/text 0.41.0，与执行卡 `:66-69` 一致） |
| 8 | `gofmt -l internal/platform/authz/` | 0 | 无输出 |
| 9 | `grep -nE "t\.Skip\|SkipNow\|//nolint\|math/rand\|panic\(\|fmt\.Print"` | **1（无匹配）** | 零 skip、零 nolint；仅两处「禁止 math/rand」注释 |
| 10 | `grep -nE "\.Sub\(\|time\.Since"` 全 `authz/` | **1（无匹配）** | 无「本机 now 相减算寿命」 |
| 11 | `git status --porcelain` / `git diff --numstat` | 0 | 见 §0、§5 |

> 说明：`govulncheck` 现为 **exit=0**，与 `ENGINEERING.md:218` 仍写的「exit=3，17 个可达漏洞」不符——但方向是**变好**，且执行卡 `:69` 已写明「由 exit=3 变为 exit=0」。`ENGINEERING.md §11` 未同步，归入 P-4（文档滞后）。

---

## 2. 上轮打回项逐条复核（独立验证，不采信摘要）

### 2.1 本轮已修 6 项

| # | 声称修复 | 我的独立验证 | 判定 |
| --- | --- | --- | --- |
| **R-3** | 新增 `TestManagerRevokeAllSessions`（5 子用例） | 读码：`authz_test.go:1533-1618` 覆盖 `current=nil` / 非 nil（断言 `hasWaterline()` **且** `expireOf(current.ID)` **且** `Verify` 端到端失效）/ 空 ID / 水位失败不写 jti / 入参校验。覆盖 **100.0%**（`go tool cover -func`）。**变异 Z**（`if current != nil && current.ID != ""` → `if false && …`）→ **RED**，`TestManagerRevokeAllSessions` FAIL。 | **PASS** |
| **M1** | `maxTokenLen` 用例改断言 cause | 读码：`authz_test.go:865-881` 断言 `cause` 含「token 长度」。**变异 A**（`parseAndVerifySignature` 内 `len(token) > maxTokenLen` → `false &&`）→ **RED**，`TestVerifyRejectsOversizedToken/总长度超限` FAIL。 | **PASS** |
| **M2** | 新增 `TestVerifyRejectsOversizedSubject` | 读码：`authz_test.go:785-820` 用 `signSegments` 构造签名合法、`sub` 65 字节载荷，断言 cause 含「sub 长度」；**并断言恰好 64 字节通过**（边界不过紧）。**变异 X**（`validateClaims` 内 `len(cl.Subject) > maxSubjectLen` → `false &&`）→ **RED**。 | **PASS** |
| **L-9 实现** | `New` 拒绝 `AccessTTL > 24h` | `authz.go:131-133` + `maxAccessTTL`（`codec.go:74`）。**变异 TTL**（`if cfg.AccessTTL > maxAccessTTL` → `false &&`）→ **RED**（`TestAccessTTLUpperBound`）。测试同时断言「恰好等于上限应通过」。 | **PASS** |
| **L-7/L-8/L-9/L-10 记录** | A-11 新增 4 条已知限制 | `ASSUMPTIONS.md` A-11 限制表含 L-7（Redis 适配层未实现、EXAT 语义未验证）、L-8（过期条目外部不可达，依赖未验证存储语义）、L-9（exp 无上限）、L-10（错 err 语义）。内容据实，无粉饰。 | **PASS** |
| R-3 的「error 语义」注 | `RevokeAllSessions` 注释说明 jti 失败时当前令牌已被水位覆盖 | `authz.go:216-228` 注释与 L-10 一致。 | **PASS** |

### 2.2 R-4（台账/白名单）——**未闭合，复发**

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 五份文档数字是否统一为 2643 / 93.3% | **FAIL（一处未改）** | `grep -rn '2643\|93\.3' docs/` → **零命中**。实存值：`LEDGER.md:23`=**2551 行**、`LEDGER.md:169`=**92.9%**、`LEDGER.md:186`=`4 files changed, 2551 insertions(+)`、`QUEUE.md:44`=**2551 / 92.9%**、`ENGINEERING.md:217`=**92.9%**、`docs/tasks/P2-JWT-001.md:169`=**2551 行**且分项 `authz.go 273 + codec.go 356 + revoke.go 326 + authz_test.go 1596`。逐项与实测 284/362/326/1671 对不上。 |
| 执行卡白名单是否补全 | **部分** | `docs/tasks/P2-JWT-001.md:47-61` 仍只列 authz 四文件 + `cmd/api/main_test.go` + 6 份文档。**未列出**已在本轮实测存在的 `cmd/api/auth_wiring.go`、`cmd/api/auth_wiring_test.go`（`auth_wiring.go:17` 直接 `import .../authz`，`requireAuth` 是 authz 的 HTTP 接入层，与本批强耦合）、`go.mod`/`go.sum`、`.golangci.yml`、`.github/workflows/ci.yml`、`Makefile`、`db/gen/*`、`sqlc.yaml`、`internal/platform/{idempotency,ratelimit,rollout,validate,audit,cache,db,obs}`。 |
| 回滚脚本是否覆盖白名单 | **部分** | `docs/tasks/P2-JWT-001.md:145-158` 已补 `QUEUE/LEDGER/RUNLOG` 与 6 份 owner 文档（上轮问题已修），但**未覆盖** `cmd/api/auth_wiring*.go` 与 `cmd/api/main.go`——而 `main.go` 本轮确有改动（`git status` 显示 ` M reconstruction/cmd/api/main.go`），却不在任何白名单/回滚项内。 |
| RUNLOG 前向引用 | **FAIL（悬空）** | `RUNLOG.md:1113` 与 `:1209` 仍写「最终值见本文件末尾『第 3 轮修正』节」，而 `grep '第 3 轮修正'` 无匹配（该节不存在）。 |
| 「全部门禁通过」表述 | **PASS（已改）** | `QUEUE.md:44` 已改为「build/vet/lint/test/cover 通过；govulncheck exit=3…」，不再是笼统的「全部门禁通过」。 |
| 审查对象是否冻结 | **PASS（本轮）** | 见 §0，四个代码文件哈希两次取样一致。 |

**裁定**：R-4 只兑现了「冻结」与「改口径」两项，**数字与白名单/回滚仍未落地**，且执行会话自述的「统一为 2643 / 93.3%」与仓库事实相反。这是**第二次复发**（第 3 轮为第一次），按 brief「打回项未真正修好」判 FAIL。

### 2.3 R-1 是否仍成立（复核项）

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 全仓无「本机 now 相减算吊销寿命」 | **PASS** | `grep -nE '\.Sub\(\|time\.Since'` 在 `authz/*.go` 与 `cmd/api/*.go` **零匹配** |
| `Revoke` 传绝对时刻 | **PASS** | `authz.go:209` `expireAt := time.Unix(c.ExpiresAt,0).UTC()` → `revoke.go:118` `SetNXAt`；`revoke.go:111-122` 只拒零值，无「已过期则跳过」 |
| 水位时刻 = `now+accessTTL+clockSkew` | **PASS** | `authz.go:264`；`authz_test.go:1515` 断言 `callAt.Add(15m+clockSkew)` |
| 时钟偏移回归测试 | **PASS** | `TestRevokeNotSkippedUnderClockSkew`（10m/20m/2h 三档）、`TestRevokeExpiresAtTokenExp`、`TestRevokeExpiredTokenStillWritten` 均在；上轮变异 P 已证实变红 |

---

## 3. 安全正确性回归

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 算法固定 HS256、不由 token 自述选路 | **PASS（实现）** | `codec.go:228-233`；密钥恒为 `c.secret`（`codec.go:320-327`，唯一 `mac` 调用无分支）；4 形态混淆用例 `authz_test.go:431-471`（none/HS512 真签/RSA PEM 当密钥/真 RS256） |
| 签名常量时间比较 | **PASS** | `codec.go:243` `hmac.Equal`；变异 I → RED |
| jti 用 `crypto/rand`、失败不降级 | **PASS** | `codec.go:335-341`；`TestIssueJTIUniqueness` 128 次 |
| 吊销故障 fail-closed | **PASS** | `authz.go:186-189` → `PLT_INTERNAL`；`revoke.go:144-163` MGet 错误/长度不符/水位损坏均报错；`TestVerifyFailsClosedOnRevokerError` |
| ref 不完整不跳过主体检查 | **PASS** | `validateRef`（`revoke.go:50-61`）两实现均调用；`TestRevokedRejectsIncompleteRef` |
| 凭据不入日志/错误 | **PASS** | 包内零日志；`TestIssuedTokenNotInErrors`（`authz_test.go:1634-1652`）覆盖 Error/Detail/Cause |
| `codec` 不导出 | **PASS** | 全小写；唯一入口 `Manager.Verify`（`authz.go:175`）内必调 `Revoked` |
| 四个上限真实可达 | **PASS** | 变异 B（`maxClaimsBytes`）/ C（`maxScopes`）/ E（签发侧 `maxSubjectLen`）/ X（校验侧 `maxSubjectLen`）/ A（`maxTokenLen`）**全部 RED**，证明五条拒绝路径都真实执行且被钉住 |
| 签发/校验上限同源 | **PASS** | `codec.go:163` 调 `checkTokenSize`；变异 R2（调用替换为 nil）→ RED（`TestIssueNeverProducesUnverifiableToken/{35,55,200}`） |
| 水位数值比对 / 单调 / 同秒 / TTL | **PASS** | `revoke.go:163,290`；`before+1`（`authz.go:265`）；`SetMaxIntAt` 契约（`revoke.go:83-88`）；`TestMemoryRevokerSubjectMonotonic` / Redis 版 |
| **`iat` 60s 超前契约** | **PASS（实现）/ FAIL（无测试）** | `codec.go:286` 实现正确；**变异 SKEW → GREEN（全套测试仍绿）**。唯一相关用例 `authz_test.go:528` 用 `iat = now+1h`、`exp = iat+60s`，会走到 `:286` 并被拒，但**只断言兜底码** `IDN_UNAUTHENTICATED`，与「被 `exp<=iat` / 过期判定拦下」不可区分。我的探针（`iat=now+30s` 应通过 / `iat=now+61s` 应拒）：干净代码 → **ok**；叠加变异 SKEW → **FAIL**（`iat=now+61s` 被放行）。即检查真实生效，但**仓库内无测试钉住**。 |

### 3.1 独立变异矩阵（本轮核心取证，`-overlay` 注入，仓库未被写入）

| 变异 | 位置 | 结果 |
| --- | --- | --- |
| A `maxTokenLen`（Verify 侧）→ `false &&` | `codec.go:210` | **RED** `TestVerifyRejectsOversizedToken/总长度超限` ✅ |
| X `validateClaims` 的 `maxSubjectLen` → `false &&` | `codec.go:268` | **RED** `TestVerifyRejectsOversizedSubject` ✅ |
| Z `RevokeAllSessions` 的 jti 分支 → `false &&` | `authz.go:233` | **RED** `TestManagerRevokeAllSessions` ✅ |
| TTL `AccessTTL > maxAccessTTL` → `false &&` | `authz.go:131` | **RED** `TestAccessTTLUpperBound` ✅ |
| SKEW `iat > now+clockSkew` → `false &&` | `codec.go:286` | **GREEN** ❌ 无覆盖 |
| ALG `h.Alg != algHS256` → `false &&` | `codec.go:228` | **GREEN** ❌ 无覆盖（**非阻塞**，见 §6） |
| R2 删 `checkTokenSize` 调用 | `codec.go:163` | **RED** ✅ |
| E 签发侧 `maxSubjectLen` → `false &&` | `codec.go:129` | **RED** ✅ |
| B `maxClaimsBytes` → `false &&` | `codec.go:252` | **RED** ✅ |
| C `maxScopes` → `false &&` | `codec.go:277` | **RED** ✅ |
| H `exp` 过期判定 → `false &&` | `codec.go:289` | **RED** ✅ |
| I `hmac.Equal` → `false &&` | `codec.go:243` | **RED** ✅ |
| G `issuer` 校验 → `false &&` | `codec.go:280` | **RED** ✅ |
| L header `typ` 校验 → `false &&` | `codec.go:231` | **RED** ✅ |
| M `exp <= iat` → `false &&` | `codec.go:283` | **RED** ✅ |

**15 条拒绝路径：13 条有效，2 条缺口（`iat` 超前、`alg` 固定）。**
`ENGINEERING.md:98-99` §4.1 第 2 条原文：「**每条**拒绝路径测试必须做一次变异验证……未变红即视为无覆盖」。据此两条都算无覆盖。

---

## 4. 门禁是否被放宽

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 新增 `t.Skip` / `SkipNow` | **无** | grep 零匹配（§1 #9） |
| `//nolint` | **无** | 同上；`cmd/api/main_test.go` 的 `//nolint:errcheck` 已改为 `errors.Is(err, http.ErrServerClosed)` |
| 删断言 / 放宽阈值 | **未发现** | 反向证据：13 条变异变红 |
| `.golangci.yml` 全局 disable | **无（反向加强）** | `git diff` 只把 depguard 拆成 `domains`/`generated`/`platform-isolation` 三条 **deny** 规则，**新增的 `+` 行里没有一条 `disable`/`enable`/`exclude`/`skip-*`** |
| CI 门禁 | **未放宽** | `ci.yml` 从「只断言 `internal/gen`」改为 `make generate-check`（同时断言 api + db 生成物），是**加严** |
| 覆盖率 | **93.3% ≥ 80%** | §1 #5 |
| 拒绝路径是否断言具体原因 | **1 处缺口** | `iat` 超前（`authz_test.go:528`）只断言兜底码（§3.1 SKEW-GREEN） |

**结论**：未发现本批通过降低门槛换取绿灯。SKEW 是覆盖缺口，不是放宽。

---

## 5. 超预算裁定

**实测 2643 行**（284 + 362 + 326 + 1671），是 400 行预算的 **6.6 倍**。

执行卡 `docs/tasks/P2-JWT-001.md:179-214` 以「安全不变量单元」立论。我独立判断：

1. **按文件拆**（codec / manager / revoke）→ 不成立：`codec`、`revoke` 不导出，去掉 `Manager` 成死代码，批内无验收手段。
2. **按功能拆**（签发校验 / 吊销）→ 不成立：`Manager.Verify` 必须查吊销，去掉即 Redis 故障时放行全部令牌（fail-open）。
3. **按粒度拆**（单令牌 / 主体水位）→ 第 1 批仍 ~1300 行（3 倍超），且第 2 批要回改 `Revoker` 接口，同一安全路径审两遍。本批 R-1 从 `ttl` 改 `expireAt` 的接口变更正是证据。
4. 任何压到 400 行的拆法都必须砍测试（测试占 1671/2643 = 63%），直接违反「禁止删断言/降覆盖」。

**裁定：接受超预算。** 论证成立，无需拆分。
但**执行卡 `:169-170` 的论证引用了错误数字**（写 2551，分项 273+356+326+1596），须与 §2.2 一并订正——超预算裁定本身不因数字错而改变，但数字必须是真的。

**该接受不构成先例**：执行卡 `:199` 承诺「后续同类安全原语应在执行前申请一次性预算例外并写入 `DECISIONS.md`」，本轮仍未执行该登记（`DECISIONS.md` 无相应条目）。

---

## 6. 打回项（最小修正要求）

### P-1 [阻塞] R-4 复发：台账数字与实测不符，白名单/回滚仍漏项

- 改 `LEDGER.md:23`：`2551 行` → **`2643 行`**；`LEDGER.md:169`：`92.9%` → **`93.3%`**；
  `LEDGER.md:186`：`4 files changed, 2551 insertions(+)` → **`2643 insertions(+)`**。
- 改 `QUEUE.md:44`：`92.9%`/`2551 行` → **`93.3%`/`2643 行`**。
- 改 `ENGINEERING.md:217`：`92.9%` → **`93.3%`**；同步 `:218` 的 govulncheck（现为 exit=0）。
- 改 `docs/tasks/P2-JWT-001.md:169-170`：`2551` → **`2643`**，分项改为 **`authz.go 284 + codec.go 362 + revoke.go 326 + authz_test.go 1671`**。
- 摘 `RUNLOG.md:1113` 与 `:1209` 的悬空前向引用（改为「第 4 轮复验：2643 行 / 93.3%」，或直接删除「见本文件末尾『第 3 轮修正』节」半句）。
- 执行卡 `[范围白名单]` 补入：`cmd/api/auth_wiring.go`、`cmd/api/auth_wiring_test.go`、`cmd/api/main.go`（本轮实测有改动），并说明它们归 `P2-JWT-001` 的装配层还是 `P2-SKELETON`；回滚脚本同步覆盖这三处。
- **最小验收**：`grep -rn '2643\|93\.3' docs/` 至少命中上述四份文档；`grep '第 3 轮修正' docs/RUNLOG.md` 与被引用节一致。

### P-2 [阻塞] `iat` 60s 超前契约无测试钉住（第 1 轮 B-8 原项）

- `codec.go:286` 实现正确，但变异 SKEW 后全套测试仍绿。`API-DESIGN.md:212` 明写「`iat` 允许最多 60s 超前，`exp` 不放宽」，两侧语义均无有效测试。
- **最小修正**（`authz_test.go` 新增 2 个子用例，置于 `TestVerifyRejectsSemanticViolations` 内或独立）：
  1. `iat = now+30s`、`exp = iat+60`、签名合法 → **断言 `Verify` 成功**；
  2. `iat = now+61s`、`exp = iat+60` → 断言失败且 `Cause()` 含「iat 超前」。
  3. 断言时**不要**复用 `TestVerifyRejectsSemanticViolations` 的 `assertCode` 单断言——它会与 `exp<=iat`/`now>=exp` 混淆。
- 改完重跑变异 SKEW，确认 **RED**，把命令与结果写进执行卡回执（§4.1 第 3 条）。

### P-3 [阻塞] ADR-009 / ADR-010 滞后（第 1 轮 B-12 原项，复发）

- `DECISIONS.md:260`：`SetNX` / `MGet` / `SetMaxInt` → **`SetNXAt` / `MGet` / `SetMaxIntAt`**（与 `revoke.go:77-89` 一致），并补一句「写入接收绝对过期时刻 `time.Time`，寿命由 token `exp` + 存储侧时钟决定（R-1 修复点）」。
- `DECISIONS.md:239`：`authz_test.go:396-436` → **`authz_test.go:431-471`**（实测算法混淆用例位置）。
- **最小验收**：两条引用的行号/符号名 `grep` 可对上源文件。

### P-4 [阻塞] `codec.go:44` 算术注释自相矛盾（第 1 轮 B-13 原项，复发）

- 现注释：`8KB = 头段 36 + 2 个点 + 载荷段 ≤5463 + 签名段 43`（36+2+5463+43 = 5544 ≠ 8192）。
- 改为：`8KB = 头段 36 + 2 个点 + 载荷段 ≤8111 + 签名段 43`（36+2+8111+43 = 8192），与同文件 `:51` 的算法一致。

### P-5 [非阻塞，建议随本批] 算法固定测试未独立锁定

- 变异 ALG（`h.Alg != algHS256` → `false &&`）后 `TestAlgorithmConfusionRejected` 仍绿：4 个子用例只断言兜底码 `IDN_UNAUTHENTICATED`，而 `alg=HS512` 用**错误密钥族**真签导致签名必然不匹配、`RS256` 同理，都在签名检查处被拦，与算法检查无关。
- 建议：把 `HS512` 子用例改为**用服务端密钥做真 HS512 签名**（`authz_test.go:451-457` 已如此），再补断言 `Cause()` 含「不允许的算法」；`alg=none` 同理（签名段为空时 `hmac.Equal` 先失败）。
- 不列为阻塞：实现正确，非认证绕过。

---

## 7. 结论

**FAIL**（4 条阻塞 + 1 条建议）

| # | 级别 | 打回项 |
| --- | --- | --- |
| P-1 | **阻塞** | R-4 复发：台账 2551/92.9% ≠ 实测 2643/93.3%；白名单/回滚漏 `cmd/api/auth_wiring*.go`、`cmd/api/main.go`；RUNLOG 前向引用悬空 |
| P-2 | **阻塞** | `iat` 60s 超前检查无测试钉住（变异 SKEW 仍绿）——第 1 轮 B-8 原项 |
| P-3 | **阻塞** | ADR-010 原语名 `SetNX`/`SetMaxInt`（实际 `SetNXAt`/`SetMaxIntAt`）、ADR-009 行号 `:396-436`（实际 `:431-471`）——复发 |
| P-4 | **阻塞** | `codec.go:44` 注释「载荷段 ≤5463」应为 **≤8111**——复发 |
| （P-5） | 建议 | 算法固定测试只断言兜底码，未独立锁定 `h.Alg` 检查 |

**上一轮 6 项的真实闭合情况**（均经独立变异确认）：

| 项 | 结论 | 变异证据 |
| --- | --- | --- |
| R-3 `RevokeAllSessions` | **真实闭合** | 变异 Z → RED；覆盖 100% |
| M1 `maxTokenLen` | **真实闭合** | 变异 A → RED |
| M2 校验侧 `maxSubjectLen` | **真实闭合** | 变异 X → RED |
| L-9 `AccessTTL` 上界 | **真实闭合** | 变异 TTL → RED |
| L-7~L-10 记录 | **闭合** | 读 `ASSUMPTIONS.md` A-11 |
| R-4 台账 | **未闭合（第二次复发）** | 见 P-1 |

**未被攻破的关键项**：HS256 硬编码且不按 token 自述 alg 选路、`hmac.Equal`、`crypto/rand` jti 无降级、吊销 fail-closed（`PLT_INTERNAL`）、吊销寿命 = token `exp` + 存储侧时钟（R-1 真消除）、水位数值比对/单调/同秒/TTL、单次 `MGet`、`TokenRef` 完整性双实现一致、`codec` 不导出、`Issue`/`Verify` 上限同源、token 不进错误与日志、93.3% 覆盖率、零 skip / 零无理由 nolint、CI 与 depguard 反向加强。

**只读复验**：`go build`=0、`go vet`=0、`golangci-lint`=0（0 issues）、`go test ./... -race`=0、`authz` 覆盖率 **93.3%**、`govulncheck`=0（0 reachable）、`gofmt` 干净。
**超预算**：接受（§5），论证成立；但执行卡引用的行数必须订正为 2643。
**冻结**：本轮四个被审文件哈希未变（§0），本轮结论有效。
