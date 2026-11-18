---
reviewer: 冷启动审查会话（第一道：设计与正确性 · 第 3 轮）
date: 2026-11-16
batch: P2-JWT-001
verdict: FAIL
---

# P2-JWT-001 第一道审查（设计与正确性）· **第 3 轮复验，替代第 1 轮**

> **说明**：本文件覆盖第 1 轮报告（`review-P2-JWT-001-1.md`），内容为第 3 轮复验。
> 第 1 轮 6 条（B-1~B-6）与第 2 轮红队 6 条（R-1~R-6）均已由执行会话声称修正。
> **我没有采信任何摘要**：以下每条结论都按当前工作树重新读码 + 重跑命令 + 独立变异验证得出。

> **结论先行**：**R-1（BLOCKER）已真正消除**，且其回归测试在「改回缺陷」时**确实变红**——这是本轮最大的实质进步。
> R-2 / R-5 / R-6 的修复同样经我独立变异验证成立。**FAIL** 来自两条仍未闭合的项与两条新发现：
> ① **R-3 的核心交付物 `Manager.RevokeAllSessions` 覆盖率为 0.0%，三次把它改成空操作的变异全部保持绿色**——
> 「唯一推荐入口」没有任何测试钉住；② **R-4 未修复**：台账里同时存在 2092 / 2205 / 2446 三套行数与
> 92.0% / 92.7% / 91.2% 三套覆盖率，**没有一套等于实测值**；白名单与回滚脚本仍漏 6 个文档 + 2 个前端文件；
> ③ 新发现：`maxTokenLen`（D-1 的内存放大防护）与 `validateClaims` 的 `maxSubjectLen` 均**未被测试钉住**（变异不变红），
> 而这两条正是本批自订 `ENGINEERING.md §4.1` 强制要求变异验证的拒绝路径。

---

## 1. 查了哪些文件

| 文件 | 用途 | 实测行数 |
| --- | --- | --- |
| `internal/platform/authz/authz.go` | Manager、Require*、TokenRef、`RevokeAllSessions` | 273 |
| `internal/platform/authz/codec.go` | 编解码、算法固定、四个上限 | 356 |
| `internal/platform/authz/revoke.go` | Redis / Memory 吊销、水位、`validateSubject` | 326 |
| `internal/platform/authz/authz_test.go` | 全部测试 | 1491 |
| `docs/tasks/P2-JWT-001.md` | 执行卡（白名单、回滚、超预算论证、回执） | — |
| `docs/reviews/review-P2-JWT-001-1.md` / `-2.md` | 第 1 轮 / 第 2 轮报告（复核对象） | — |
| `docs/API-DESIGN.md:183-226`、`:280-295` | §1.7 载荷/上限/吊销；`PUT /client/auth/me/password` | — |
| `docs/ASSUMPTIONS.md:195-232` | A-11 表格与 L-1~L-6 | — |
| `docs/DECISIONS.md:220-268` | ADR-009 / ADR-010 | — |
| `docs/ENGINEERING.md:64-140`、`:205-221` | §4.1 变异测试规则、§6 时钟同步、§11 实测状态 | — |
| `docs/LEDGER.md`、`docs/QUEUE.md`、`docs/RUNLOG.md` | 回执与台账 | — |
| `internal/platform/errs/errs.go`、`config/config.go` | 错误码 / JWTConfig | — |
| `cmd/api/main_test.go`（git diff） | 白名单外改动 | — |

## 2. 跑了哪些命令（含退出码，cwd `E:\caiwu\reconstruction`）

| # | 命令 | 退出码 | 关键输出 |
| --- | --- | --- | --- |
| 1 | `git status --short` / `git diff --stat` | 0 | 19 个已跟踪改动 + 7 个未跟踪（详见 §3-R4） |
| 2 | `go build ./...` | **0** | 无输出 |
| 3 | `go vet ./...` | **0** | 无输出 |
| 4 | `& "$env:USERPROFILE\go\bin\golangci-lint.exe" run ./...` | **0** | 无输出（0 issues） |
| 5 | `go test ./... -race -count=1` | **0** | `cmd/api` / `platform/{authz,config,errs,httpx}` 全 ok |
| 6 | `go test ./internal/platform/authz/... -count=1 -cover` | **0** | **`coverage: 91.2% of statements`** |
| 7 | `go tool cover -func` | 0 | **`RevokeAllSessions 0.0%`**、`AccessTTL 0.0%`，其余 72.7%~100% |
| 8 | `wc -l internal/platform/authz/*.go` | 0 | 273 / 1491 / 356 / 326 = **2446** |
| 9 | `grep -nE "nolint\|t\.Skip\|SkipNow\|panic\(\|fmt\.Print\|log\.Print" internal/platform/authz/*.go` | **1**（无匹配） | 零豁免 |
| 10 | `grep -nE "nolint\|Skip" cmd/api/main_test.go` | **1**（无匹配） | 第 1 轮 B-1 的 `//nolint` 确已移除 |
| 11 | `gofmt -l internal/platform/authz/` | 0 | 无输出（格式干净） |
| 12 | `govulncheck ./...` | **3** | 17 个可达漏洞（stdlib 13 + chi 3 + x/text 2），与 `RUNLOG.md:1215-1230` 一致 |
| 13 | `git status --short .golangci.yml` | 0 | 无输出（配置未改） |
| 14 | 变异测试 ×11（`go test -overlay=...`，见 §3.5） | 见矩阵 | **不落盘仓库**，用 `-overlay` 注入临时副本 |
| 15 | 快照复核：`md5sum internal/platform/authz/*.go` | 0 | 与首次取证一致（见 §7 快照段） |
| 16 | **重跑** #2~#6、#11 于 17:53（快照被触碰后） | 全 **0** | build/vet/lint/test=0，cover **91.2%**，gofmt 干净 |

> **取证卫生**：变异测试全部通过 `-overlay` 指向 `%TEMP%` 下的副本，仓库工作树未被写入。
> 过程中我一条 `-coverprofile=/tmp/...` 在 Windows 下被展开为相对路径，意外生成了未跟踪的
> `.tmp_cover.out`；已确认其 md5 与我临时 profile 相同、无任何引用后删除，`git status` 无残留。

> **快照稳定性（R-4 的活证据）**：审查期间观察到工作树仍在变动——`docs/reviews/` 在 **17:51**
> 新增了 `review-P2-JWT-001-1-round1.md`（第 1 轮报告的另存副本），而 `internal/platform/authz/*.go`
> 的 mtime 在 **17:47–17:48** 被重写（**内容 md5 未变**，我逐文件复核过）。代码内容在本轮取证前后一致，
> 因此本报告结论有效；但「冻结」这一前提在本轮**仍不成立**，已并入 R-4 打回项。

## 3. 上一轮 6 条打回的逐步复核

### R-1 [BLOCKER] 用本机时钟算 TTL → **已真正消除**，回归测试真实有效

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| `Revoker` 接口是否完全不接收时长 | **PASS** | `authz.go:80-84`：`Revoke(ctx, jti, expireAt time.Time)` / `RevokeSubject(..., expireAt time.Time)`，无 `time.Duration` |
| 是否还有「本机 now 相减」算寿命 | **PASS（零处）** | grep `time.Since` / `.Sub(` 在三个源文件中**无匹配**；`m.clock()` 只剩 `Issue`（`authz.go:157`）与 `RevokeAllForSubject` 的水位数值（`:245`） |
| `Revoke` 在 claims 已过期时是否仍写入 | **PASS** | `authz.go:198-207`：只拒绝 `nil` / 非法 jti / `exp<=0`，**无「已过期则跳过」分支**；`revoke.go:111-122` / `:248-259` 两实现同样只拒零值 |
| 条目寿命由什么决定 | **PASS** | `expireAt = time.Unix(c.ExpiresAt,0).UTC()`（`authz.go:202`）→ 存储侧 `SET … EXAT`（`revoke.go:72`）；与处理实例时钟无关 |
| 水位过期时刻是否合理 | **PASS** | `authz.go:253`：`now + accessTTL + clockSkew`，不短于 accessTTL，水位不会先于令牌消失 |
| 时钟偏移下失效判定是否仍正确 | **PASS（并有据实记录）** | jti 路径完全由存储侧时钟决定；水位数值仍需本机 `now`，已作为 L-1/L-3 据实改写（`ASSUMPTIONS.md:226,228`），不再声称「最多漏吊销 clockSkew」 |
| L-1 改写是否如实 | **PASS** | `ASSUMPTIONS.md:226`：窗口 ≤ δ、与 accessTTL 无关、条目寿命不受影响；`ENGINEERING.md:135-139` 新增 NTP 强制 + 告警；`QUEUE.md:29` 第 ④ 项登记 |
| **回归测试是否钉住缺陷** | **PASS（实测变红）** | 变异 M1（把旧缺陷「本机认为过期 → `return nil`」加回 `authz.go:202` 之前）：`TestRevokeExpiresAtTokenExp`、`TestRevokeNotSkippedUnderClockSkew/{20m0s,2h0m0s}` **FAIL**，`go test` exit=1 |

**裁定**：R-1 已消除，不是「换个写法继续依赖本机时钟」。水位数值这一残余风险已降级为文档化的已知限制，并有强制运维要求承接——**可接受**。

### R-2 [HIGH] `Issue` 能签出 `Verify` 拒绝的 token → **已消除，测试真实**

- 实现：`codec.go:157-159` 在 `issue` 返回前调用 `c.checkTokenSize(token, claims)`；`checkTokenSize`（`:167-182`）用与 `Verify` **同一组常量**（`maxTokenLen=8192` @ `:46`、`maxClaimsBytes=4096` @ `:53`），校验点在 `parseAndVerifySignature:204` 与 `:246`。
- 变异验证：
  - **M2** 删除 `checkTokenSize` 调用 → `TestIssueNeverProducesUnverifiableToken{35,55,200}` **FAIL**（"Issue 成功（token 6744 字节）但 Verify 拒绝"），exit=1。
  - **M2b** 把签发侧改成 `maxClaimsBytes*2`（人为制造两侧分叉）→ 子用例 `35` **FAIL**，exit=1。
- **裁定**：PASS。测试对「两侧上限分叉」这个具体缺陷形态有区分力。

### R-3 [HIGH] 改密码/禁用的调用契约 → **代码与文档到位，但新增入口零覆盖、无测试钉住**

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| `RevokeAllSessions` 是否同时做 jti + 水位 | **PASS（代码）** | `authz.go:218-226`：先 `RevokeAllForSubject`，再在 `current != nil && current.ID != ""` 时 `Revoke(ctx, current)` |
| A-11 表格与 `API-DESIGN.md:288` 是否仍矛盾 | **PASS（已一致）** | `ASSUMPTIONS.md:203` 把「改密码」列在**主体水位**行；`:206-209` 明写「不能用单令牌」并给出统一入口；`API-DESIGN.md:288`「改密码（吊销全部会话）」同向 |
| P3 义务是否登记 | **PASS** | `QUEUE.md:29` 四项：禁用→`RevokeAllSessions(...,nil)`、改密码→`RevokeAllSessions(...,currentClaims)`、prod 拒绝 `MemoryRevoker`、NTP 对时 |
| **该入口是否被测试** | **FAIL** | `go tool cover -func`：**`authz.go:218 RevokeAllSessions 0.0%`**。测试文件里只有 `RevokeAllForSubject` 的直接用例（`authz_test.go:1406,1461`），**没有一处调用 `RevokeAllSessions`** |
| **变异是否可检出** | **FAIL（三次全绿）** | M5（删掉 `Revoke(ctx,current)` 分支）→ `ok` exit=0；M5b（条件恒假）→ `ok` exit=0；M6（整个函数改为直接 `return nil`，**即改密码什么也不做**）→ `ok` exit=0 |

**裁定**：**FAIL**。R-3 的文档矛盾确已修好，但本轮用来闭合 R-3 的核心交付物是一个**没有任何测试**的方法；把它的全部行为删空，整套测试仍然是绿的。这正是 brief 中「测试无法在改回缺陷时变红」的判定口径，也与本批自己写进 `ENGINEERING.md §4.1` 的强制规则冲突。

**最小修正要求**（约 30 行测试）：
1. 新增 `TestManagerRevokeAllSessions`：① `current == nil` 时只写水位、不写 jti；② `current != nil` 时**同时**断言 `waterlineOf(...)` 存在且 `expireOf(current.ID)` 存在；③ 水位写入失败时返回 error 且**不**继续写 jti（`rev.failWith` 注入）；④ `current.ID == ""` 的边界。
2. 做完后按 §4.1 对第 ② 条做一次变异（删 `m.Revoke(ctx, current)`），确认变红并写入回执。

### R-4 [MEDIUM] 白名单 / 回执 / 实际工作树不一致 → **未修复（FAIL）**

执行卡确实补了 `cmd/api/main_test.go` 与 4 份文档（`docs/tasks/P2-JWT-001.md:47-61`），这一半做了。但以下三项仍是旧状态：

**(a) 三套数字并存，且没有一套等于实测值**

| 位置 | 声称行数 | 声称覆盖率 |
| --- | --- | --- |
| `LEDGER.md:23` | 2092 行 | — |
| `LEDGER.md:169` | — | 92.0% |
| `LEDGER.md:186` | 2092 insertions | — |
| `QUEUE.md:44` | 2205 行 | 92.7% |
| `RUNLOG.md:1110,1113` | 2092 行 | 92.0% |
| `RUNLOG.md:1206,1209` | 2205 行 | 92.7% |
| `docs/tasks/P2-JWT-001.md:145` | **2446 行** | — |
| `ENGINEERING.md:217` | — | 92.7% |
| **我的实测** | **2446**（273+356+326+1491） | **91.2%** |

同一批次在五份文件里给出三套事实。`ENGINEERING.md §11` 自称「当前实测状态（每轮更新）」，其 92.7% 已失效。

**(b) 白名单仍漏 8 个文件，回滚脚本漏 3 个**

- 白名单外的实际改动：`docs/ARCHIVE-STRATEGY.md`、`CAPABILITY-MATRIX.md`、`DEPENDENCIES.md`、`DOMAIN-MODEL.md`、`MIGRATION-MAP.md`、`SCHEMA-DESIGN.md`（6 个，均只改 `owner:` 行）+ `frontend-user-v4-console/src/api/domains/sms.ts`（-19）、`src/types/sms.ts`（-41）。后两个是**旧前端文件**（只读参考边界），且与本批无关，仍留在本批工作树里。
- 执行卡的 `[回滚方式]`（`:124-139`）只还原 `authz/`、`cmd/api/main_test.go`、`API-DESIGN`、`ASSUMPTIONS`、`DECISIONS`、`ENGINEERING`——**漏掉它自己白名单里写的 `QUEUE.md` / `LEDGER.md` / `RUNLOG.md`**。按该脚本回滚，台账会继续声称本批已交付。

**(c) 「全部门禁通过」的表述与 §11 自相矛盾**
`QUEUE.md:44` 写「全部门禁通过」，而 `ENGINEERING.md:218` 写 `govulncheck ❌ exit=3，17 个可达漏洞`；我复跑确为 **exit=3**。该漏洞属既有依赖（本批 `go.mod` 无新增），但「全部门禁通过」这句话为假。

**(d) 审查期间工作树仍在变动（本轮实时观察）**
- `docs/reviews/review-P2-JWT-001-1-round1.md` 于 **17:51** 出现（第 1 轮报告的另存副本），而本报告在 17:52 写盘。
- `internal/platform/authz/*.go` 的 mtime 在 **17:47–17:48** 被重写；我逐个 `md5sum` 复核，**内容与取证时完全一致**，故结论不受影响。
- 但 `QUEUE.md:66` 声称「代码与文档已冻结」，与上述两次变动不符。**双审的前提是被审对象不动**：请在第 4 轮开始前完成全部修正与台账更新，然后明确冻结并通知审查。

**最小修正要求**：
1. 把 `LEDGER.md:23,169,186`、`RUNLOG.md:1110,1113,1206,1209`、`QUEUE.md:44`、`ENGINEERING.md:217` 统一为 **2446 行 / 91.2%**（或统一改为「见 LEDGER 回执表，不在此处复制数字」）。
2. 执行卡白名单与回滚脚本补上 6 个 owner 行文档；2 个前端文件**移出本批**（单独提交或还原），并在 `LEDGER.md` 说明来源。
3. `QUEUE.md:44` 改为「build/vet/lint/test/cover 通过；`govulncheck` exit=3，见 `ENGINEERING.md §11`，归 `P2-SKELETON`」。

### R-5 [MEDIUM] `RevokeSubject` 不校验 subject 长度 → **已消除，写/查同源**

- `validateSubject`（`revoke.go:197-205`）被 Redis `RevokeSubject:177`、Memory `RevokeSubject:300`、`Manager.RevokeAllForSubject:242` 三处调用；查询侧 `validateRef:57-59` 用同一 `maxSubjectLen=64`（`codec.go:68`）。
- 变异：M3（Redis 写路径去掉校验）→ `TestRevokeSubjectRejectsOversizedSubject` **FAIL**（"RedisRevoker 应拒绝超长 subject"）；M3b（Memory 写路径去掉）→ **FAIL**（"MemoryRevoker…" + `TestMemoryRevokerSubjectMonotonic` 空 subject）；M7（`validateSubject` 恒假）→ **FAIL**。exit 均 1。
- **裁定**：PASS。

### R-6 [MEDIUM] `ttl<=0` 静默成功不可观测 → **静默分支已不存在**

- `authz.go:203-205`：`expireAt.Unix() <= 0` → **返回错误**；`revoke.go:115-117` / `:183-185` / `:252-254` / `:306-308` 对零值一律报错。
- 全仓 grep 已无 `ttl` 变量、无 `if ttl <= 0 { return nil }`。
- 变异：M4b（Redis 侧删零值守卫）→ `TestRedisRevoker` **FAIL**（"零值过期时刻应报错"）。M4（删 `authz.go:203-205` 的 `exp<=0` 守卫）→ **保持绿色**：该分支是防御性检查（`Issue` 签出的 exp 必为正，伪造需持密钥），未被测试钉住，但**不构成 R-6 的缺陷残留**。
- **裁定**：PASS（附一条 LOW：`authz.go:203-205` 无测试覆盖，建议并入 R-3 的测试补充）。

## 4. 安全正确性回归

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 密钥来源 | **PASS** | 只来自 `cfg.Secret`（`authz.go:131`→`newCodec`）；`codec.go:105-113` 无默认值；`minSecretLen=32` |
| `crypto/rand` 生成 jti | **PASS** | `codec.go:329-335`；失败即返回错误，无降级 |
| 算法固定 HS256、不按 token 自述选路 | **PASS** | `codec.go:222`（`h.Alg != algHS256` 即拒）、`:225`（typ 固定）；密钥恒为 `c.secret`（`:314-321`），无分支 |
| `hmac.Equal` | **PASS** | `codec.go:237` |
| fail-closed | **PASS** | `authz.go:179-182` → `PLT_INTERNAL`；`revoke.go:144-150`（MGet 错误、返回长度不符均 error）；`:158-162`（水位值损坏 error） |
| 凭据不进日志/错误 | **PASS** | 包内零日志调用；错误 cause 只含结构性文案；`authz_test.go:1473-1491` 覆盖 Error/Detail/Cause |
| 四个上限是否**真实可达** | **PASS（我按算术与变异复核）** | 8192 总长 ⇒ 载荷段 8111 字符 ⇒ 解码 6083 > 4096（`codec.go:51-53` 注释成立）；`maxScopes=128` ×12 字符 ≈ 2.9KB < 8192。变异 lim2（`maxClaimsBytes` 恒假）→ **FAIL**；lim3（`maxScopes` 恒假）→ **FAIL**，证明两条拒绝路径都真实执行 |
| **但上限的防护是否被测试钉住** | **部分 FAIL（新发现 N-1/N-2）** | 见下 |
| 跨域隔离 / 依赖 | **PASS** | 只 import 标准库 + `platform/{config,errs}`（`codec.go:7-20`、`authz.go:28-36`、`revoke.go:15-22`） |

### 新发现 N-1 [HIGH] `maxTokenLen`（D-1 的未认证路径防护）未被测试钉住

- 位置：`codec.go:204-206`。测试 `authz_test.go:807-811` 的「总长度超限」注释写「**唯一目的是撞 maxTokenLen：断言长度检查先于一切解码发生**」——但它只断言了 `IDN_UNAUTHENTICATED`。
- 变异 lim1（`if false && len(token) > maxTokenLen`）→ **`ok` exit=0**。原因：8193 个 `A` 解码后是非法 JSON，`json.Unmarshal` 同样返回 401，测试无法区分「被长度检查拦下」与「解码后失败」。
- 这正是 `ENGINEERING.md §4.1` 第 1 条的原文情形（「只断言错误码的测试，在错误码是兜底码时没有区分力」），也是第 1 轮 B-2/B-3 的同一缺陷形态。
- **最小修正**：该子用例改为断言 `errs.As(err).Cause()` 含「token 长度」；并做一次变异（lim1）确认变红，回执写入执行卡。

### 新发现 N-2 [MEDIUM] `validateClaims` 的 `maxSubjectLen` 未被测试钉住

- 位置：`codec.go:262-264`。签发侧有上限（`codec.go:123-125`，由 `TestIssueRejectsOversizedInput:869` 覆盖），但**校验侧**移除后无任何测试失败（变异 lim4 → `ok` exit=0）。R-5 要求的「写路径与查询路径同源」在 `Revoke*` 一侧已钉住，`Verify` 一侧没有。
- **最小修正**：构造一个签名合法、`sub` 长度 65 的载荷（沿用 `signSegments`），断言 401 且 cause 含「sub 长度」。

## 5. 门禁是否被放宽

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| `t.Skip` / `SkipNow` | **无** | grep 无匹配（命令 #9） |
| `//nolint` | **无** | authz 包与 `cmd/api/main_test.go` 均无匹配；第 1 轮 B-1 的 `//nolint:errcheck` 确已改为 `errors.Is(err, http.ErrServerClosed)`（`git diff -- cmd/api/main_test.go`） |
| 删断言 / 放宽容差 | **未发现** | 反向证据：本轮变异中 6 条拒绝路径都能变红，说明断言仍在 |
| 全局 lint disable | **无** | `git status --short .golangci.yml` 无输出 |
| 覆盖率 | **91.2% ≥ 80%** | 命令 #6（注：P3 起的 80% 门槛尚未生效，此处仅记录） |
| `gofmt` | **干净** | 命令 #11 |
| **`govulncheck`** | **exit=3** | 命令 #12；既有依赖问题，不归本批，但不得以「全部门禁通过」表述（→ R-4(c)） |

**结论**：未发现本批通过降低门槛换取绿灯。R-3、N-1、N-2 是**覆盖缺口**，不是放宽。

## 6. 超预算裁定

**实测 2446 行**（273 + 356 + 326 + 1491），为 400 行预算的 **6.1 倍**。执行卡已按第 2 轮要求改用「安全不变量单元」口径论证（`docs/tasks/P2-JWT-001.md:155-193`）。

我的独立判断：

1. **按文件拆**（codec / manager / revoke）→ 不成立：`codec`、`revoke` 不导出，没有 `Manager` 就是无调用方的死代码，批内没有任何验收手段。
2. **按功能拆**（签发校验 / 吊销）→ 不成立：`Manager.Verify` 必须查吊销，去掉即 Redis 故障时放行全部令牌的 fail-open。
3. **按粒度拆**（单令牌 / 主体水位）→ 拆完第 1 批约 1300 行（仍 3 倍超预算），且第 2 批要回改 `Revoker` 接口，把同一安全路径审查两遍。
4. 任何压到 400 行的拆法都必须砍测试（测试占 1491 行、61%），与门禁冲突。

**裁定：接受超预算**。理由是本批构成单一、不可再分的安全不变量单元（签发/校验/吊销/调用契约），与第 2 轮红队结论一致。
**该接受不构成先例**：后续同类安全原语应在执行前申请一次性预算例外并写入 `DECISIONS.md`；执行卡 `:175` 已承诺这一点，请在开工下一批时落实。

## 7. 结论

**FAIL**（4 条打回项，其中 2 条为上一轮未闭合，2 条为本轮新发现；均不需推翻设计）

| # | 级别 | 打回项 | 最小修正 |
| --- | --- | --- | --- |
| 1 | **HIGH** | **R-3 未闭合**：`Manager.RevokeAllSessions`（`authz.go:218-226`）覆盖率 **0.0%**，三次删空它的变异全部保持绿色——「改密码/禁用」的唯一推荐入口无任何测试钉住 | 新增 `TestManagerRevokeAllSessions` 覆盖：只写水位 / 同时写 jti / 水位失败则不写 jti / 空 jti 边界；对「删掉 jti 分支」做一次变异确认变红，回执落卡 |
| 2 | **HIGH** | **N-1**：`maxTokenLen` 的未认证路径保护未被测试钉住（`codec.go:204-206`），变异不变红；`authz_test.go:807-811` 的注释声称断言了它并未断言的时序 | 该子用例改断言 `Cause()` 含「token 长度」，并做变异验证 |
| 3 | **MEDIUM** | **R-4 未闭合**：台账并存 2092 / 2205 / 2446 与 92.0% / 92.7% / 91.2%，**无一套等于实测 2446 / 91.2%**；白名单与回滚脚本漏 6 个 owner 行文档 + 2 个旧前端文件；`QUEUE.md:44`「全部门禁通过」与 `ENGINEERING.md:218` 的 `govulncheck ❌` 矛盾；审查期间（17:47–17:51）工作树仍在变动 | 统一台账数字为 2446 / 91.2%；补白名单与回滚；2 个前端文件移出本批；改写「全部门禁通过」；第 4 轮前显式冻结 |
| 4 | **MEDIUM** | **N-2**：`validateClaims` 的 `maxSubjectLen`（`codec.go:262-264`）未被测试钉住 | 签名合法的 65 字符 `sub` 用例，断言 401 且 cause 含「sub 长度」 |

**已确认真实闭合的项**（我逐条改回缺陷形态验证，均按预期变红）：
**R-1（BLOCKER）**、R-2、R-5、R-6。其中 R-1 的修复不是「换写法」，而是把条目寿命从「本机 now 相减」彻底改为「token 的 exp + 存储侧时钟」，并据实降级了 L-1。这是本轮最有价值的进展，请在该批后续修改中**不要回退这部分设计**。

**其余复核结论**：认证绕过、算法混淆、吊销绕过、fail-open、凭据入日志均未发现；`codec` 不导出、HS256 硬编码、`hmac.Equal`、`crypto/rand`、`TokenRef` 完整性、单次 `MGet` 均成立。

**复核快照**：`authz.go` md5 `e4630600…`（273 行）、`codec.go` `e28c3d29…`（356 行）、`revoke.go` `45b6cd34…`（326 行）、`authz_test.go` `d131da09…`（1491 行）。**若这 4 个文件在修正打回项之前再次变化，本报告作废，须按新快照重审。**

> **给执行会话的一句话**：R-1 已经把最难的部分做对了；剩下的四条里没有一条需要改设计——R-3 只缺一个 30 行的测试，N-1/N-2 是两处「断言具体 cause」的编辑，R-4 是数字对齐。改完再启动第 4 轮。
