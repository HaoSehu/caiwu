---
reviewer: 冷启动审查会话（第一道：设计与正确性）
date: 2026-11-16
batch: P2-JWT-001
verdict: FAIL
---

# P2-JWT-001 第一道审查（设计与正确性）

> 结论先行：`internal/platform/authz/` 的鉴权核心实现**未发现**认证绕过、算法混淆可利用、吊销绕过、
> fail-open、水位复活/误杀、凭据进日志。FAIL 来自三类问题：
> ① 工作树越出执行卡白名单且回执与事实不符；② 四个资源上限中两个不可达/不自洽，对应测试
> 未打在声称的检查点上；③ 实现与 `API-DESIGN.md §1.7` 的载荷契约不一致（`iss`）。
> 均为小改即可修复，**不需要推翻设计**。

---

## 1. 查了哪些文件

| 文件 | 用途 |
| --- | --- |
| `internal/platform/authz/codec.go`（320 行） | 编解码、算法固定、声明校验、上限 |
| `internal/platform/authz/authz.go`（239 行） | Manager、Require*、TokenRef、typed-nil |
| `internal/platform/authz/revoke.go`（300 行） | Redis/Memory 吊销实现、水位 |
| `internal/platform/authz/authz_test.go`（1233 行） | 全部测试 |
| `docs/tasks/P2-JWT-001.md` | 执行卡（白名单、回执、超预算声明） |
| `docs/API-DESIGN.md:183-205` | §1.7 认证载荷与吊销语义 |
| `docs/ASSUMPTIONS.md:193-227` | A-11 两级吊销裁决与 L-1~L-6 |
| `docs/DECISIONS.md:220-267` | ADR-009 / ADR-010 |
| `docs/ENGINEERING.md:25-93` | 平台层、代码规范、覆盖率与安全 |
| `docs/LEDGER.md:159-209`、`docs/RUNLOG.md:1074-1143`、`docs/QUEUE.md` | 回执与状态 |
| `internal/platform/errs/errs.go` | 错误码与 401/403/500 映射 |
| `internal/platform/config/config.go:68-74,190-196` | `JWTConfig` 与 prod 密钥校验 |
| `.golangci.yml` | 是否全局 disable、`check-blank` |
| `cmd/api/main_test.go`（git diff） | 白名单外改动 |

---

## 2. 跑了哪些命令（含退出码，cwd `E:\caiwu\reconstruction`）

| # | 命令 | 退出码 | 关键输出 |
| --- | --- | --- | --- |
| 1 | `git status --short` / `git diff --stat` / `git diff --numstat -- internal/platform/authz/` | 0 | authz 4 文件 `239/320/300/1233 = 2092` 行，全部为新增 |
| 2 | `go build ./...` | **0** | 无输出 |
| 3 | `go vet ./...` | **0** | 无输出 |
| 4 | `& "$env:USERPROFILE\go\bin\golangci-lint.exe" run ./...` | **0** | 0 issues（v1.62.2，go1.26.5） |
| 5 | `go test ./... -race -count=1` | **0** | `authz` / `config` / `errs` / `httpx` / `cmd/api` 全 ok |
| 6 | `go test ./internal/platform/authz/... -count=1 -cover` | **0** | `coverage: 92.0% of statements` |
| 7 | `Select-String -Path internal\platform\authz\*.go -Pattern '//nolint\|t\.Skip\|SkipNow\|panic\(\|fmt\.Print\|log\.Print'` | 匹配数 **0** | authz 内零 skip、零 nolint、无 `panic`、无 `fmt.Print`/`log.Print`（`math/rand` 仅出现在注释里） |
| 8 | PowerShell 算术核对（见 §3-4b） | 0 | 4KB 总长 ⇒ 载荷解码上限 **3011 字节**（`maxClaimsBytes=3072` 不可达）；257 个 `scope:N` 的 token **4224 字节** |

`govulncheck` 未跑：本机缺该工具（`RUNLOG.md:1142` F-3），且本批无新增依赖；不构成本批门禁回执，但 `ENGINEERING.md:60/88` 要求 CI 必须跑，须在 `P2-CROSS-CUT` 补齐。

---

## 3. 逐项结论

### 3.1 安全正确性

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 密钥只来自 `config.JWT.Secret` | **PASS** | `authz.go:126` 只把 `cfg.Secret` 交给 `newCodec`；`codec.go:90-104` 无默认值/硬编码；grep `SECRET`/`secret =` 无匹配 |
| 密钥/token 不进日志 | **PASS** | 包内零日志调用；错误 cause 只含结构性原因（`codec.go:317-320`）；`TestIssuedTokenNotInErrors`（`authz_test.go:1215-1233`）覆盖 Error/Detail/Cause |
| jti 用 `crypto/rand` | **PASS** | `codec.go:292-299`（128 bit → hex）；`TestIssueJTIUniqueness`（`:305-320`） |
| 拒绝 `alg=none` / 非 HS256 | **PASS** | `codec.go:185-191`；`TestTamperedHeaderRejected`（`:371-384`） |
| 不按 token 自述 alg 选密钥 | **PASS** | 密钥恒为 `c.secret`（`codec.go:197`），无选路分支；`TestAlgorithmConfusionRejected`（`:388-428`）覆盖 none / HS512(真密钥签) / HS256+公钥当密钥 / 真 RS256 |
| 签名比较常量时间 | **PASS** | `hmac.Equal`（`codec.go:201`） |
| 可注入时钟、无 sleep | **PASS** | `WithClock`（`authz.go:108-112`）+ `New` 拒绝 nil（`:141-143`）；测试 `testClock`（`:39-58`） |
| `clockSkew` 只放宽 `iat`、不放宽 `exp` | **PASS** | `codec.go:244`（仅 iat）与 `:247`（`now >= exp` 直接过期）；`TestExpiredTokenRejected`（`:323-335`） |
| 吊销存储故障 fail-closed | **PASS** | `authz.go:168-177` 返回 `PLT_INTERNAL`；`TestVerifyFailsClosedOnRevokerError`（`:595-603`） |
| 错误信息不泄露 token/密钥 | **PASS**（一处建议见 §3.4） | 同上；另 `codec.go:169/211/236` 只回显长度数字 |

### 3.2 吊销设计

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 单令牌 TTL == 剩余有效期 | **PASS** | `authz.go:191-195`；`TestRevokeTTLMatchesRemaining`（`authz_test.go:532-549`，断言 10m） |
| 重复吊销不延长寿命 | **PASS**（Redis）/ 说明（Memory） | Redis `SetNX`（`revoke.go:100-109`）+ 测试 `:1042-1048`；Memory 以「剩余 TTL」覆盖（`revoke.go:231`），条目仍不晚于 `exp`，语义安全 |
| 水位是数值比对（非仅看 key 存在） | **PASS** | `revoke.go:149-154`；`TestRedisRevokerSubjectWaterline`（`:1071-1113`，区分 `waterline-1` 与 `waterline`） |
| 水位可抬高、不可写低 | **PASS** | 接口契约 `authz.go:72-74`；`redis.SetMaxInt` 原子原语（`revoke.go:77-82,177`）；Memory `:288-291`；`TestMemoryRevokerSubjectMonotonic`（`:899-939`）、Redis `:1115-1128` |
| 水位 TTL 覆盖 `accessTTL` | **PASS** | `authz.go:219` 取 `accessTTL + clockSkew`；测试断言 `:1183-1190` |
| 同秒令牌被覆盖 | **PASS** | `authz.go:212-220` 取 `now+1`；测试 `:1172-1174` |
| 单次 Verify 的存储往返 | **PASS（1 次）** | `revoke.go:133-141` 一次 `MGet` 查两键；`TestRedisRevoker` 断言 `mgetCall == 1`（`:1029-1031`）；ADR-010 |
| admin / client 互不干扰 | **PASS（数据层）** | 水位键含 typ（`revoke.go:37-39`）；测试 `:1072-1113` |
| admin / client 互用防护 | **部分（风险）** | `Verify` 本身不校验端，靠调用方 `RequireType`（`authz.go:49-54`）；现无 handler，见 §3.4 建议 |
| `SetMaxInt` 原子性 | **契约级，未实测** | 实现方（Lua 适配层）不在本批（ADR-010:265）；`fakeRedis.SetMaxInt` 自述「模拟原子」（`authz_test.go:994`），**不能证明 Lua 正确**。后续批次必须用真实 Redis 集成测试（`ENGINEERING.md:70`），否则 ADR-010 只是纸面约束 |
| `TokenRef` 设计 | **PASS** | 只取 4 个稳定字段（`authz.go:56-65`），存储层不依赖载荷其余字段；D-2 后 `validateRef` 强制完整 ref（`revoke.go:50-61`），无隐藏耦合 |

### 3.3 与既有契约的一致性

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 载荷字段与 `API-DESIGN §1.7` 一致 | **FAIL** | §1.7 最小载荷为 `sub/typ/jti/iat/exp/scopes`（`API-DESIGN.md:192-203`），实现**额外签发并强制校验** `iss`（`codec.go:66-74,136,238`）。实现方向合理，但权威契约未同步，等于文档与实现分叉 |
| 错误码复用 `errs.CodeIDN*` | **PASS** | `codec.go:248,319`、`authz.go:43,53,176`；映射见 `errs.go:102-106`；本包未新造字符串码 |
| `iss` 校验超出 §1.7 最小集是否合理 | **合理，但须落文档** | 理由成立（同密钥签发方隔离）；`TestTokenPayloadContract`（`:228-265`）只断言 6 个字段存在，不校验 `iss`，因此测试无法暴露契约分叉 |

### 3.4 Go 惯用法

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| `context` 首参 | **PASS** | `Revoker` 接口与全部实现（`authz.go:75-79`、`revoke.go:101,126,164`） |
| 错误被包装而非吞掉 | **PASS** | `Manager.Verify` 包 `PLT_INTERNAL` + cause（`authz.go:174-177`）；存储层 `%w`（`revoke.go:110,137,178`） |
| typed-nil 判定用 `reflect` | **可接受** | `authz.go:230-239`；Go 无更简替代（`== nil` 对接口内 typed-nil 失效）。Map/Slice/Func/Chan 分支未被测试，但均为 `false` 分支，无风险 |
| `codec` 不导出 | **正确** | `codec.go:5,90-93`：外部只能经 `Manager.Verify`，无法跳过吊销 |
| `Option` 模式是否过度 | **次要** | 只有一个 `WithClock`，且 `New` 先应用 Option 再回查 `clock == nil`（`authz.go:137-143`）。可简化为第三参数；不影响正确性，不阻塞 |
| 未认证输入写入错误 cause | **次要** | `codec.go:187` 回显 `h.Alg` 原值（头部受 4KB 总长约束）。该值来自未认证方，会进日志；建议不回显具体 alg（已知集合固定，无需带值） |

### 3.5 未认证路径的资源上限（4b，本批重点）

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 总长上限在切分/base64/JSON 之前 | **PASS** | `codec.go:168-171`（长度检查先于 `Split`） |
| `maxClaimsBytes` 在解码后、`Unmarshal` 前 | **位置正确但双重不可达（FAIL）** | `codec.go:48,209-212`。① **算术上不可达**：总长 ≤4096 − 头段 36 字符 − 2 个点 − 签名段 43 字符 ⇒ 载荷段 ≤4015 字符 ⇒ 解码 ≤**3011 字节** < `maxClaimsBytes=3072`，`codec.go:211` 永不执行。② **认证顺序上也不承担未认证防护**：载荷解码（`:205-212`）位于签名比较（`:193-203`）之后，未持密钥的攻击者在 `:201` 即被拒，根本到不了载荷解码。`:209` 注释「攻击者可用超长 base64 段绕过总长度检查的切片边界」与时序均不成立（总长检查在 `Split` 之前） |
| `maxScopes` 生效且被测试 | **生效但未被测试（FAIL）** | 检查在 `codec.go:235-237`；`TestVerifyRejectsTooManyScopes`（`authz_test.go:727-746`）用 257 个 `scope:N` ⇒ 载荷 ≈3107 字节、token ≈4224 字节 ⇒ **先被 `maxTokenLen` 拒绝**，`maxScopes` 分支从未执行。删掉该分支测试仍绿 |
| `maxSubjectLen` | **PASS** | 签发侧 `codec.go:114-116`、校验侧 `:226-228`、吊销侧 `revoke.go:57-59`；`TestIssueRejectsOversizedInput`（`:709-723`） |
| 4KB 对「256 个 scope 的合法令牌」是否留足余量 | **FAIL（不自洽）** | 256 个 12 字符权限码（如 `invoice:read`）⇒ 载荷 ≈3.9KB ⇒ token ≈5.3KB > 4096。实际可达上限约 150~190 个；`maxScopes=256` 与 `maxTokenLen=4096` 互相矛盾 |
| 超限返回码与其它认证失败一致、不泄露原因 | **PASS** | 全部经 `unauthenticated()`（`codec.go:169,211,236,318-320`）→ `IDN_UNAUTHENTICATED` |
| 回执「四个上限均在解码前检查」 | **不准确** | `docs/tasks/P2-JWT-001.md:129`；实际只有 `maxTokenLen` 在解码前，`maxClaimsBytes` 在解码后，`maxScopes/maxSubjectLen` 必然在 `Unmarshal` 后 |

### 3.6 门禁是否被放宽

| 检查点 | 结论 | 证据 |
| --- | --- | --- |
| 白名单外的代码改动 | **FAIL（流程）** | `cmd/api/main_test.go:68-71` 被修改（`_ = srv.ListenAndServe()` → `//nolint:errcheck` + 直接调用），但执行卡写「仅新增，不修改任何既有文件…越界即打回」（`docs/tasks/P2-JWT-001.md:44,49`），`LEDGER.md:189` 却声称「未修改 `cmd/`」。工作树共 19 个改动文件：4 个本批新增 + 上述 1 个 + 2 个前端遗留（与本批无关）+ 12 个文档（其中 7 个仅改 `owner:` 行），回执只承认「另有 3 处」 |
| 新增 `//nolint` | **1 处（见 B-1）** | `cmd/api/main_test.go:70`，带具体 linter 与原因，形式合规；问题是**位置越界**。authz 包内为 0（§2-7） |
| 测试是否断言真实行为 | **两处 FAIL** | `authz_test.go:692-698`「载荷解码后超限」：payload 3073 字节 ⇒ 段长 4098、token 4139 > 4096，先撞总长；且 3073 % 4 == 1，本身不是合法 base64url。`:727-746` 同上。两条都**没有覆盖其声称的上限** |
| 覆盖率 | **PASS（92.0%）** | §2-6 |
| 全局豁免 | **无** | `.golangci.yml:13-39` 无全局 disable；仅测试/生成物 `exclude-rules`（`:127-133`），沿用既有配置未改动（`git status` 未列出 `.golangci.yml`） |

---

## 4. 打回项（最小修正要求）

### B-1 工作树越界 + 回执不实（流程，阻塞）

- 事实：`git diff -- cmd/api/main_test.go` 有 5 行改动；执行卡白名单不含该文件（`docs/tasks/P2-JWT-001.md:44`），且明写「越界即打回」（`:49`）；`LEDGER.md:189` 称「未修改 `cmd/`」，与 `git diff` 矛盾。
- 工作树共 19 个改动文件：4 个本批新增 + `cmd/api/main_test.go` + 2 个前端文件（`frontend-user-v4-console/src/{api/domains,types}/sms.ts`，与本批无关，疑似遗留）+ 12 个文档。12 个文档中，`LEDGER.md:190` 只承认 3 处；实际构成为：7 个仅改 `owner:` 行的文档（`API-DESIGN` / `ARCHIVE-STRATEGY` / `CAPABILITY-MATRIX` / `DEPENDENCIES` / `DOMAIN-MODEL` / `MIGRATION-MAP` / `SCHEMA-DESIGN`，已逐一 `git diff` 确认）+ 2 个本批设计记录（`ASSUMPTIONS.md` A-11、`DECISIONS.md` ADR-009/010）+ 3 个台账（`LEDGER` / `QUEUE` / `RUNLOG`）。
- 最小修正（二选一）：
  1. **回滚** `cmd/api/main_test.go`，先复跑 `golangci-lint run ./...`。注意 `.golangci.yml:44` `check-blank: true`，`_ = srv.ListenAndServe()` 会被 errcheck 报——若回滚后 lint 非 0，则该修复属于**前置清理批次**，单独提交并在 `LEDGER.md` 记明，不得混入 authz 批；
  2. **登记**：在执行卡白名单与 `LEDGER.md` 中列出该文件及原因（`check-blank` 使 `_ =` 报错，改用带原因的 `//nolint:errcheck`，行为不变），并把 7 个 owner 行改动与 2 个前端文件归入「文档维护」「前端回滚遗留」的独立批次登记，不得留在本批工作树里充数。
- 任一方案都需同步修正 `LEDGER.md:189` 的「未修改 `cmd/`」表述。

### B-2 `maxClaimsBytes` 不可达 + 其测试未覆盖该分支（阻塞）

- 事实：`codec.go:48`、`:209-212`；算术与顺序见 §3.5（载荷段解码上限 3011 字节 < 3072，且位于签名校验之后）。
- 最小修正（二选一）：
  1. 删除 `maxClaimsBytes` 常量与 `codec.go:209-212` 检查，并把该处注释改为「载荷大小由 `maxTokenLen` 间接约束（≤3011 字节），且本检查位于签名校验之后，不承担未认证防护」；`docs/tasks/P2-JWT-001.md:129` 的 D-1 表述同步改为「未认证路径的防护由 `maxTokenLen` 单点承担」；
  2. 或把 `maxTokenLen` 提高到 8192，并令 `maxClaimsBytes` 小于「8192 − 头 − 签 − 点」可解码上限，使该检查可达；同时把 `authz_test.go:692-698` 改成「总长合法、仅载荷超限」的用例（当前用例 token 4139 字节，先撞总长）。
- 同时修正 `docs/tasks/P2-JWT-001.md:129` 的「四个上限均在解码前检查」。

### B-3 `TestVerifyRejectsTooManyScopes` 未打到 `maxScopes`（阻塞）

- 事实：`authz_test.go:727-746` 的 257 个 scope 名 `scope:0..256` 使 token 达 4224 字节，先被 `maxTokenLen` 拒绝；`codec.go:235-237` 从未执行。
- 最小修正：把 scope 名改为 1~2 字符（如 `a0..a256`），使 token <4096 且载荷 <3072，再断言 `IDN_UNAUTHENTICATED`；并额外断言「恰好 256 个 scope 的合法令牌可通过」，以锁定边界。

### B-4 `maxScopes=256` 与 `maxTokenLen=4096` 不自洽（阻塞）

- 事实：256 个 12 字符权限码为 256 × 19 字节 ⇒ token ≈5.4KB > 4096；256 个短权限码亦达 3973 字节载荷、5379 字节 token。实测（`invoice:read` 重复）4KB 内最多约 **180 个**，196 个即超（token 4179）。`maxScopes=256` 与 `maxTokenLen=4096` 互相矛盾。
- 最小修正：把 `codec.go:52` 的 `maxScopes` 降到与 4KB 相容的值（建议 **128**：留出 `iss`/更长 subject/中文 scope 的余量，且高于 P0 实测权限码 80 个），并注明依据；或按 B-2 方案 2 提高 `maxTokenLen`；同步更新 `codec.go:50-51` 注释与 `ASSUMPTIONS.md A-11`。并把「恰好 `maxScopes` 个真实长度 scope 的令牌可通过、+1 个被拒」写成边界测试。

### B-5 `iss` 与 `API-DESIGN §1.7` 契约分叉（阻塞）

- 事实：`codec.go:66-74,136,238` 签发并强制校验 `iss`；`API-DESIGN.md:192-203` 的「JWT 载荷（最小）」未列 `iss`。
- 最小修正：在 `API-DESIGN.md §1.7` 载荷示例加入 `"iss": "caiwu"`，并补一句「服务端强制校验 `iss`，不匹配即 `IDN_UNAUTHENTICATED`」；同时让 `TestTokenPayloadContract`（`authz_test.go:228-265`）断言 `iss` 存在且等于签发配置。若决定不加 `iss`，则删除 `codec.go` 的校验与 `Claims.Issuer`。

### B-6 ADR-009 数字/行号过时（阻塞，随本批一并修正）

- 事实：`DECISIONS.md:231`、`:246` 称 `codec.go` 为 274 行，实测 320 行；`:239` 引 `authz_test.go:353-393`，实际算法混淆测试在 `:388-428`（353 行位于 `TestTamperedPayloadRejected` 内）。
- 最小修正：改为实测值（320 行；测试 `authz_test.go:388-428`），或删去精确计数/行号，避免下一批复核再次对不上。

### 非阻塞建议（不要求本批修，但应在 P3 落 handler 前处理）

1. `codec.go:187` 不回显未认证的 `h.Alg` 原值，改为固定文案。
2. `Verify` 不绑定令牌端：`RequireType` 需每个 handler 自觉调用（`authz.go:49-54`）。P3 前建议提供 `Manager.VerifyAs(ctx, token, wantType)`，或由统一中间件强制，避免漏调导致 client 令牌进入 admin 路由。
3. Redis 适配层的 `SetMaxInt`（Lua）必须用真实 Redis 做集成测试（`ENGINEERING.md:70`），并把任务登记进 `QUEUE.md`。
4. `WithClock` 的 Option 可简化为 `New` 的参数（只有一个选项）。

---

## 5. 超预算裁定

**实测 2092 行**（`git diff --numstat`：239 + 320 + 300 + 1233），为 400 行预算的 5.2 倍。brief 中的 1921 行已过时；执行卡 `:123` 已声明更新为 2092。

**裁定：接受超预算。** 独立判断过程：

1. **按文件拆**（codec / manager / revoke）：违反「不留死代码」——`codec`、`revoke` 不导出，没有 `Manager` 就没有任何调用方与验收手段。不成立。
2. **按功能拆**（签发校验 / 吊销）：`Manager.Verify` 必须查吊销，去掉即 Redis 故障时放行所有令牌的 fail-open。不成立。
3. **按粒度拆**（单令牌 / 主体水位）：这是唯一相对干净的一刀，但拆完后第 1 批仍约 1300 行（仍 3 倍超预算），且第 2 批要改 `Revoker` 接口与 `Manager.Verify`，等于把同一安全不变量路径审查两遍、并在中间态引入一个会被再次修改的接口。执行卡 D-2 的缺陷恰好说明跨批接口契约的风险。**拆分没有解决预算问题，只增加了跨批不一致风险。**
4. 任何能压到 400 行的拆法都必然砍掉测试（测试占 1233 行、59%）或留下未覆盖/死代码，违反门禁。

因此：**接受该批次超预算**，理由是本批是单一安全不变量单元 + 一组不可再分的测试，拆分无法达到预算目标且会降低审查质量。**该接受不构成先例**：后续同类安全原语应在执行前申请一次性预算例外并记入 `DECISIONS.md`，否则仍按 400 行判。

---

## 6. 结论

**FAIL**（打回项 6 条，全部为小改，不需要重新设计）：

| # | 打回项 | 类型 |
| --- | --- | --- |
| B-1 | 白名单外修改 `cmd/api/main_test.go` + `LEDGER.md:189` 回执与事实不符 | 流程/证据 |
| B-2 | `maxClaimsBytes` 不可达，其测试先撞总长 | 上限/测试 |
| B-3 | `TestVerifyRejectsTooManyScopes` 未执行 `maxScopes` 分支 | 测试 |
| B-4 | `maxScopes=256` 与 `maxTokenLen=4096` 不自洽 | 上限设计 |
| B-5 | `iss` 未写入 `API-DESIGN §1.7`，契约分叉 | 契约 |
| B-6 | ADR-009 的 274 行与测试行号过时 | 文档准确性 |

**未被判 FAIL 的关键项**（供第二道参考）：算法固定 HS256 且不接受 token 自述 alg、`hmac.Equal`、`crypto/rand` jti、吊销 fail-closed（`PLT_INTERNAL`）、水位数值比对/单调上升/同秒覆盖/TTL = `accessTTL + clockSkew`、单次 `MGet`、token 不进错误。这些均有测试锁定且我逐条核对了实现。

**超预算**：接受，理由见 §5。
