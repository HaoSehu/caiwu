---
reviewer: 冷启动审查会话（第二道：红队 / 攻击者 + 事故复盘）
date: 2026-11-16
batch: P2-JWT-001
cwd: E:\caiwu\reconstruction
verdict: FAIL
---

# P2-JWT-001 第二道审查（红队）· 独立重审

> 本文件**覆盖同路径上一份**（`review-P2-JWT-001-2.md`，19:31 落盘，verdict FAIL，对应旧快照
> `authz 2883 行 / revoke.go 353 行 / cache.go 200 行 / 存在 iface.go`）。
> 执行会话声称 r9 之后已作多项修复；**我不采信任何摘要**，以下每条结论独立读码、重跑命令、
> 并在**工作树副本**中做变异与回滚演练。**审查窗口内 `docs/API-DESIGN.md` 仍被写入一次**（§0.1），已按最新文件重评 S-1。
>
> 判定口径按本道审查的职责：攻击面、fail-open、凭据红线、门禁是否被放宽、台账是否与仓库一致。
> 核心安全实现本轮**未被攻破**（§3）；FAIL 来自**台账失实**与**回滚脚本不可用**（§6）。

## 0. 快照（本报告结论只对下列哈希有效）

审查开始与结束各采样一次；除下表 §0.1 记录的 `API-DESIGN.md` 一处外，其余被审文件哈希**一致**：

| 文件 | SHA256 前 16 | `wc -l` |
| --- | --- | --- |
| `internal/platform/authz/authz.go` | `B9EE6E36C7313942` | 305 |
| `internal/platform/authz/codec.go` | `2D8B33EB95764249` | 365 |
| `internal/platform/authz/revoke.go` | `F2DC087AC664345C` | 359 |
| `internal/platform/authz/authz_test.go` | `C4BF2903F4BF0085` | 1864 |
| `internal/platform/cache/cache.go` | `579395015E7F5AC3` | 202 |
| `internal/platform/cache/cache_test.go` | `E3F074844E6CF5AF` | 196 |
| `cmd/api/auth_wiring.go` | `8873368012846FA5` | 95 |
| `cmd/api/main.go` | `708A113EFDC75224` | 225 |
| `docs/API-DESIGN.md` | `366AB6863ADAADEF`（审查中）→ `399269A190632CF2`（21:04:42 后） | 576 → 599 |
| `docs/tasks/P2-JWT-001.md` | `048032959B57ECD5` | 267 |

（行数口径：`wc -l`，与 `Read` 工具行号差 1 的少量文件属末尾无换行，不影响结论。）

### 0.1 审查窗口内被审文件被写入（必须记录）

| 时间 | 文件 | 变化 |
| --- | --- | --- |
| 21:04:42 | `docs/API-DESIGN.md` | 新增 `"iss": "caiwu"` + 字段表 + 实现约束表（+24/−1 行），哈希 `366AB686…` → `399269A1…` |

我的结论取样于 `366AB686…` 快照；**§6 的 S-1 已按写入后的最新文件重新评定**（见 S-1 的「本轮复测」段）。
其余被审文件（`authz/*.go`、`cache/*.go`、`cmd/api/*.go`、`QUEUE/LEDGER/RUNLOG/ASSUMPTIONS/ENGINEERING`、
任务卡）在两次取样间哈希一致。

> 流程上这与前几轮同病：brief 默认「审查期间不再变动」，但执行会话仍在审查窗口内改文件。
> 这会让「同一轮里出现相反结论」成为常态；**下一轮请先冻结、后开审**。

`gofmt -l internal cmd` → 无输出（exit 0）。`git status --short` 在两次取样间对本批相关文件的
状态标记（`M`/`AM`/`??`）未变；审查结束时全仓条目数 67（含本批范围外的既有改动）。

---

## 1. 结论先行

**Verdict: FAIL。**

| 维度 | 结果 |
| --- | --- |
| 五条门禁（build/vet/lint/test/vuln） | **全绿**（§2） |
| 攻击面（算法固定、常量时间、随机源、fail-closed、长度上限、凭据红线） | **6/6 未被攻破**（§3） |
| 两项指定变异 | **均按预期变红**（§4） |
| 门禁放宽 | **未发现**（§5） |
| **S-1 台账失实：`iss` 契约补全在审查开始时不存在；审查窗口内才被补上（补上后仍有 1 处悬空引用）** | **部分关闭 → 保留「阻塞」** |
| **S-2 回滚脚本按执行卡 cwd 原样运行＝静默空转并报「构建通过」** | **FAIL（BLOCKER）** |
| **S-3 回滚脚本从仓库根运行，仍被未跟踪文件中止** | **FAIL（BLOCKER）** |
| S-4..S-9 台账/文档与实现相反 | 阻塞（须随本批修正） |

**核心安全实现本轮再次独立确认成立**，攻击者视角没有找到新绕过路径。判 FAIL 的三条 BLOCKER
都不是「算法/吊销设计错」，而是**「声称已做、实际未做」**：
已连续多轮被打回的同一处 `iss` 契约补全，仓库里从未发生。

---

## 2. 门禁实跑（cwd `E:\caiwu\reconstruction`，`$env:GOSUMDB=sum.golang.org`）

| # | 命令 | 退出码 | 关键输出 |
| --- | --- | --- | --- |
| 1 | `go build ./...` | **0** | 无输出 |
| 2 | `go vet ./...` | **0** | 无输出 |
| 3 | `& "$env:USERPROFILE\go\bin\golangci-lint.exe" run --allow-parallel-runners ./...` | **0** | 无 issues |
| 4 | `go test ./... -race -count=1` | **0** | 16 个包全 ok（`cmd/api 2.567s`、`authz 1.665s`） |
| 5 | `go test ./internal/platform/authz/... -count=1 -cover` | **0** | `coverage: 93.6% of statements`（≥80%） |
| 6 | `& "$env:USERPROFILE\go\bin\govulncheck.exe" ./...` | **0** | `No vulnerabilities found` / `0` 可达 |

补充实测（用于核对 §6 台账）：

| 包 | 实测覆盖率 |
| --- | --- |
| `internal/platform/backup` | **61.8%** |
| `internal/platform/cache` | **84.1%** |
| `internal/platform/obs` | 96.6% |
| `internal/platform/audit` | 89.4% |
| `internal/platform/ratelimit` | 97.4% |
| `cmd/api` | 75.4% |

> `make` 本机不存在（H-4 已登记）；但 `sqlc.exe v1.31.1` 存在。在模块副本中执行
> `sqlc generate` → exit 0，且 `db/gen` 与 `internal/gen/api.gen.go` 与原件 **无任何差异**
> （`diff -rq` exit 0）。即 `make generate-check` 的 db 侧本可执行（见 S-8）。

---

## 3. 攻击面抽查（逐项：结论 + 文件:行 + 命令）

| # | 检查点 | 结论 | 证据 |
| --- | --- | --- | --- |
| A1 | 算法固定 HS256，**不按 token 自述 alg 选路** | **PASS** | `codec.go:29` `algHS256 = "HS256"`；`codec.go:228` `if h.Alg != algHS256 { return 401 }`；全文只有一处 `mac := hmac.New(sha256.New, c.secret)`（`codec.go:324`），密钥固定、无 alg 分支。`grep -n "h.Alg"` 仅 `:228/:229`。 |
| A2 | 签名比较常量时间 | **PASS** | `codec.go:244` `if !hmac.Equal(sig, want)`。无 `==` 比较签名的分支。 |
| A3 | jti 随机源为 `crypto/rand` | **PASS** | `codec.go:9` import `crypto/rand`；`codec.go:340` `rand.Read`；16 字节 ⇒ 128 bit（`:31`）。`grep -n "math/rand"` 仅命中 `:124/:337` 的**注释**，无实引用。 |
| A4 | 吊销故障 **fail-closed**（500，不放行） | **PASS** | `authz.go:192-195` → `errs.New(errs.CodePLTInternal, "").WithCause(err)`；`errs.go:115` `CodePLTInternal: 500`；`auth_wiring.go:75-80` 不改写错误码（401/500 可区分）；`errs/problem.go` 对 `PLT_INTERNAL` 清空 detail，仅 cause 进日志。测试：`authz_test.go:695 TestVerifyFailsClosedOnRevokerError`、`:682 TestRevokePropagatesStoreFailure`。 |
| A5 | 未认证路径长度上限（防内存放大） | **PASS** | `codec.go:210` 总长 8192 在 `strings.Split` **之前**；`codec.go:253` 解码后 4096 在 `json.Unmarshal` **之前**；`codec.go:269/279` subject 64 / scopes 128。测试**断言具体 cause**而非仅错误码：`authz_test.go:936-1008`（「token 长度」「载荷长度」两个 cause 子串），避免「先撞总长」的伪覆盖。 |
| A6 | 凭据不进日志 / 错误 / 访问日志 | **PASS** | `grep -rn "slog\.\|log.Print\|fmt.Print" internal/platform/authz/` → **零命中**（exit 1）。`Errs` cause 只描述结构原因，且有三处显式「不回显来自未认证方字段」（`codec.go:229/273/283`）。`httpx.AccessLog`（`middleware.go:135-158`）只记 method/path/status/bytes/request_id，**不记任何 header**。`authz_test.go:1722 TestIssuedTokenNotInErrors` 断言 token 原文不出现在 `Error()`/`Detail`/`Cause()`。 |
| A7 | 主体级吊销不可被空 subject 绕过 | **PASS** | `revoke.go:63-74` `validateRef` 对 Type/Subject/长度全部校验；Redis 与 Memory 两个实现在 `Revoked` 开头都调用（`revoke.go:166`、`:295`）。`TestRevokedRejectsIncompleteRef`（`authz_test.go:1212`）。 |
| A8 | `Issue` 不会签出 `Verify` 拒绝的 token | **PASS** | 签发侧 `checkTokenSize`（`codec.go:178-188`）用同一个 `maxClaimsBytes`；`TestIssueNeverProducesUnverifiableToken`（`:1031`）覆盖 1/12/26/35/55/200 字符 × 128 条。 |
| A9 | 时钟偏移下「退出登录」不静默失效 | **PASS**（A-11 L-1 ③ 为已登记限制） | 写入传**绝对时刻**（`authz.go:215`、`revoke.go:213`）；Redis 侧 `SetArgs{Mode:"NX", ExpireAt:...}`（`cache.go:102-107`）→ `EXAT`；水位下限由存储侧时钟抬升（`cache.go:172-175` Lua `TIME`；`revoke.go:344` Memory）。`grep -n "time.Now()" cache.go` 仅 `:97` 注释。 |
| A10 | 上游时序风险（新增观察，非本批缺陷） | 记录 | Lua 用 `EXPIRETIME`（`cache.go:183`，Redis ≥7.0），`docker-compose.yml:37` 为 `redis:7-alpine`，一致。但 `MGet` 与 `SetMaxIntAt` 的 Lua 组合在**同一 key 上无事务**：并发「禁用」与「查询」最多读到旧水位（下个请求即失效），属可接受的最终一致窗口，不构成 fail-open。 |

**未发现**：算法混淆绕过、签名伪造通过、吊销被跳过、Redis 故障放行、token 进日志、未认证路径无界分配。

---

## 4. 两项指定变异（**在副本中做，未动真实工作树**）

副本：`%TEMP%\mut-jwt-001`（`reconstruction` 全量复制；真实文件哈希在变异前后见 §0）。
基线（未变异）：两条定向测试均 exit 0。

### 变异 1 —— 删除 Memory 实现的水位下限保护

- 位置：`internal/platform/authz/revoke.go:344`（副本）
- 改动：`if floor := now.Add(MinWaterlineTTL); expireAt.Before(floor) { expireAt = floor }` → 删除（替换为注释）
- 命令：`go test ./internal/platform/authz/ -run TestLaggingInstanceDoesNotProduceDeadEntry -count=1`
- 结果：**变红，符合预期**

```text
--- FAIL: TestLaggingInstanceDoesNotProduceDeadEntry (0.00s)
    authz_test.go:1862: 落后实例写入的水位条目已消失（出生即死）——禁用完全未生效
FAIL	caiwu/reconstruction/internal/platform/authz	0.787s
mut1_authz=1
```

### 变异 2 —— 在适配层加回本机时钟短路

- 位置：`internal/platform/cache/cache.go`（副本），`SetNXAt` 内 `SetArgs` 之前插入
  `if !expireAt.After(time.Now()) { return false, nil }`
- 命令：`go test ./internal/platform/cache/ -run TestSetNXAtDoesNotJudgeExpiryLocally -count=1`
- 结果：**变红，符合预期**

```text
--- FAIL: TestSetNXAtDoesNotJudgeExpiryLocally (0.00s)
    cache_test.go:137: 必须下发到 Redis（以存储侧判断过期）；本地短路会让时钟偏移时静默漏写
FAIL	caiwu/reconstruction/internal/platform/cache	0.890s
mut2_cache=1
```

副本已删除（`Remove-Item -Recurse -Force` 成功）。**真实工作树未被修改**：§0 哈希在审查结束后复核一致。

---

## 5. 门禁放宽核查

| 检查 | 结果 |
| --- | --- |
| `grep -rn "t\.Skip\|SkipNow" --include=*_test.go internal cmd` | **零命中**（exit 1） |
| `grep -rn "//nolint" --include=*.go internal cmd` | 5 处，**每处均带 linter 名 + 原因**：`backup/mysql.go:96 errcheck`（best-effort 清理）、`errs.go:69 gosec`（G101 误报）、`errs_test.go:125 gosec`、`rollout.go:150 gosec`、`cmd/api/main.go:165 revive`（chi 签名）。其中前 4 处在 `HEAD` 已存在或与本批无关；`main.go:165` 的 `//nolint:revive` 在 `HEAD` 中**同样存在**（`git show HEAD:reconstruction/cmd/api/main.go` → `119:`），非本批新增。 |
| `.golangci.yml` diff | **只增不减**：新增 `domains` / `generated` / `platform-isolation` 三条 depguard 规则；无 `disable` / `exclude` / 放宽阈值。 |
| `.github/workflows/ci.yml` diff | `generate-api` → `make generate-check`（**收紧**）；新增 `SQLC_VERSION`。无 `continue-on-error`。 |
| `Makefile` diff | `check` 由 `fmt`（改写工作树）改为 `fmt-check`（只检查）——**收紧**；无 `|| true` 新增放宽。 |
| `docs/tasks/P2-JWT-001.md` 的 `//nolint` 命中 | 仅出现在「禁止项」正文（`:25/:49/:118`），非代码。 |

---

## 6. 打回项（每条给最小修正 + 验收命令）

### S-1 [BLOCKER · 台账失实 → 审查窗口内被补，仍留 1 处悬空引用] `API-DESIGN.md §1.7` 的 `iss` 契约

**本轮复测（最终判定）**：审查开始时（快照 `366AB686…`）该契约**不存在**；审查窗口内执行会话把它补上了
（`docs/API-DESIGN.md` 21:04:42 写入，现哈希 `399269A1…`，+24/−1 行）。**补后的内容经复核成立**：

```text
$ grep -n '"iss"\|8192\|4096\|≤128' docs/API-DESIGN.md
199:  "iss": "caiwu",
210:   ... 字符集 `[A-Za-z0-9_-]`，≤128
213:   ... ≤128 项（P0 实测管理端权限码 80 个）
220:| token 总长 | ≤8192 字节 | ...
221:| 载荷解码后 | ≤4096 字节 | ...
222:| `scopes` 条数 | ≤128 | ...
```

与实现核对：`codec.go:47/54/62` = 8192/4096/128，`codec.go:69` = 64；契约表中 `maxSubjectLen` 未单列（表中 `sub`
只写「主体 ID」，未写长度上限 64）——**不影响安全性（实现已强制），但契约仍不完整**。

**仍不成立的 1 处**：`internal/platform/authz/authz_test.go:292` 注释写「（见 `TestIssuerMismatchRejected`）」，
**该测试名不存在**（实际是 `TestIssuerEnforced`，`:899`）。

```text
$ grep -rn "TestIssuerMismatchRejected" internal/ docs/ --include=*.go --include=*.md | grep -v docs/reviews
internal/platform/authz/authz_test.go:292: ... （见 TestIssuerMismatchRejected）
```

**流程问题（本项真正的 BLOCKER，未随内容补全而消失）**：`docs/tasks/P2-JWT-001.md:57`、`docs/LEDGER.md:203-204`、
`docs/RUNLOG.md:1169` 在**文件尚未改动时**就记为「已补 / 契约补全」。也就是台账先于事实。
这正是它连续多轮被标记「已修」而仓库无变化的原因——**台账不可作为完成证据**。

**最小修正**：
1. 把 `authz_test.go:292` 的 `TestIssuerMismatchRejected` 改为 `TestIssuerEnforced`；
2. 在契约的字段表里给 `sub` 补「长度 ≤64（`maxSubjectLen`）」，使四个上限在契约中全部可查；
3. 在 `RUNLOG.md` 记录一次事实：「B-5 的契约补全实际发生于 2026-11-16 21:04，早前台账记为已修属不实」。

**验收**：`grep -rn TestIssuerMismatchRejected docs/ internal/` 零命中；`grep -n "≤64" docs/API-DESIGN.md` 命中；
`git diff --exit-code -- docs/API-DESIGN.md` **exit 1**（确为已修改）且 `grep -n '"iss"'` 命中。

以下为审查开始时的原始证据，保留作证：

```text
$ git diff --exit-code -- docs/API-DESIGN.md
diff_exit=0                          # 与 HEAD 完全一致，文档未被改动
$ git show HEAD:reconstruction/docs/API-DESIGN.md | grep -c '"iss"'
0                                    # HEAD 里也没有
$ sed -n '194,203p' docs/API-DESIGN.md
  "sub": "508",
  "typ": "client",
  "jti": "01JC8X2K...",
  "iat": 1763267400,
  "exp": 1763268300,                 # 载荷 JSON 无 iss；也无四个上限
```

而同一仓库里：

- `internal/platform/authz/codec.go:282` `if cl.Issuer != c.issuer { return 401 }`（**强制校验 iss**）
- `internal/platform/authz/authz_test.go:292` 注释写「（见 `TestIssuerMismatchRejected`）」——**该测试不存在**
  （`grep -n TestIssuerMismatchRejected` 只命中这一条注释；实际测试名是 `TestIssuerEnforced`，`:899`）
- `docs/tasks/P2-JWT-001.md:57` 写「`docs/API-DESIGN.md`｜§1.7 补 `iss` 字段与四个上限表｜第一道 B-5」
- `docs/LEDGER.md:203-204` 写「`API-DESIGN.md`（§1.7 补 `iss` 与上限表）……是**契约补全**」
- `docs/RUNLOG.md:1169`（B-5 处置表）写「在 §1.7 补 `iss` 字段说明 + 强制校验语义 + 四个上限表」

**影响（审查开始时）**：契约（对开放 API 调用方与 P3 identity 域是**对外承诺**）未声明 `iss`，实现却把 `iss` 不匹配判 401。
这是「契约与实现分叉」，而且**同一处打回连续多轮被标记为「已修」而实际未修**——台账的可信度问题比缺陷本身更严重。
内容已在 21:04 补上（见上），**上述「先记后做」的流程缺陷仍须在 RUNLOG 中如实记录**。

**当时的两个可选修正**（执行会话已在 21:04 采用方案 1）：

1. **改契约（推荐，已采用）**：在 `§1.7` 的 JSON 加 `"iss": "caiwu"` + 四个上限表；
2. 或**删字段**：去掉 `Claims.Issuer` 与 `codec.go:282` 校验——会丢掉「同密钥的其它签发方令牌被接受」的防线，不推荐。

（原验收条目中「四个值全命中」一条**已不适用**：契约用的是「≤8192 / ≤4096 / ≤128」的中文表述，
而非 Go 常量名。以数值与 `codec.go:47/54/62` 逐一相等为准。）

### S-2 [BLOCKER · 回滚不可用] 按执行卡 cwd 原样运行回滚脚本 = **静默空转 + 假「构建通过」**

执行卡 `docs/tasks/P2-JWT-001.md:144` 指定 `cd E:\caiwu\reconstruction`，但回滚脚本 `:168-188` 全部使用
`reconstruction/...` 前缀。我在**副本**（`%TEMP%\rb-rehearsal`，按批次产物/跟踪状态复刻）中从模块根原样执行：

```text
authz_files_after_step1=4          # rm -rf 目标不存在 → 退出 0 → 一个都没删
wiring_after=3                     # 同上
error: pathspec 'reconstruction/cmd/api/main.go' did not match any file(s) known to git
checkout_go_exit=1
error: pathspec 'reconstruction/docs/API-DESIGN.md' did not match any file(s) known to git
...（13 条全部 pathspec 报错）
checkout_docs_exit=1
回滚后构建通过                      # ← 什么都没回滚，却输出「通过」
build_exit=0
probe_remaining=1                  # 探针仍在：文档未被还原
main_go_still_batch_version=1       # main.go 仍是引用 authz 的版本
authz_present=4                    # authz 仍在
```

操作者看到「回滚后构建通过」会认为回滚成功，实际**代码与文档原样保留**。这正面违反红线 8
（《重构任务文档》§3「未经演练就声称备份或回滚可用」）。

**最小修正**：把脚本路径基准与 `:144` 统一（推荐加 `cd "$(git rev-parse --show-toplevel)"` 并保留 `reconstruction/` 前缀，
或去掉前缀、明确写「在 `reconstruction/` 下执行」）；并在 `rm` 之后加断言
（`test ! -e internal/platform/authz || { echo 'authz 未删除'; exit 1; }`），避免 `rm -rf` 对不存在路径静默成功。

**验收**：在副本中从脚本声明的 cwd 原样执行 → `authz/`、`auth_wiring*.go`、`health.go` 的 `ls` 为空；
`git status --short` 中 `main.go`/`main_test.go` 恢复原状；**`go build ./...` = 0 且 `main.go` 不含 `newAuthManager`**。

### S-3 [BLOCKER · 回滚不可用] 从仓库根执行时，**未被跟踪的 `docs/ENGINEERING.md` 仍会中止整条 `git checkout`**

`git ls-files --error-unmatch docs/ENGINEERING.md` → `error: pathspec ... did not match`（exit 1）。
执行卡 `:181` 仍把它列在 `git checkout` 列表里。副本复现（从仓库根、路径前缀正确）：

```text
$ git checkout -- reconstruction/docs/API-DESIGN.md ... reconstruction/docs/ENGINEERING.md ...
error: pathspec 'reconstruction/docs/ENGINEERING.md' did not match any file(s) known to git
s3=1
probe3_remaining=1        # API-DESIGN.md 的探针仍在：整条 checkout 被中止，其余 12 份也没还原
```

去掉该路径后同一条命令 exit 0、探针清零（对照组）。说明「未跟踪文件会让整条命令中止」这条
脚本自己 `:197` 写的教训**在 step 3 上又犯了一次**。

**最小修正**：把 `reconstruction/docs/ENGINEERING.md` 从 `git checkout` 列表移出，改为在 step 1 与
`auth_wiring.go` 等一并 `rm -f`（它是本批新建、未跟踪）；或改为 `git checkout -- <12 个已跟踪文档>` 并把
未跟踪项单独处理。同时把 `:190-193` 的「✅ 本脚本已实测」改为**实际演练过的命令与回执**（当前那句与 S-2 冲突）。

**验收**：`git checkout -- <12 个已跟踪文档>` exit 0；`grep -n ENGINEERING.md docs/tasks/P2-JWT-001.md` 在 checkout 列表中零命中；
按最终脚本完整演练后 `git status --short` 只剩本批范围外的既有改动（`frontend-user-v4-console/*`）。

### S-4 [阻塞 · 台账数字失真] `backup` 覆盖率被高估 30.4 个百分点

```text
$ go test ./internal/platform/backup/ -count=1 -cover
ok  .../backup  0.668s  coverage: 61.8% of statements
```

`docs/QUEUE.md:52` 写 **`backup 92.2%`**，`docs/RUNLOG.md:1415` 同样是 `92.2%`。
`cache` 同段写 **62.5%**，实测 **84.1%**（`docs/RUNLOG.md:1416`），而同一份 RUNLOG 的 `:1565` 又写 `63% → 84.1%`——自相矛盾。

**最小修正**：`QUEUE.md:52` 与 `RUNLOG.md:1409-1420` 覆盖率表**只保留本轮可复现的值**（或按既定口径改为
「覆盖率当场测，见 `LEDGER.md`」并删除具体数字）；`RUNLOG.md:1414-1416` 三行与 `:1665` 一并按同一口径处理。

**验收**：文档中每个覆盖率数字都能用**一条本轮命令**复现；`grep -n "92.2" docs/` 零命中（审查报告除外）。

### S-5 [阻塞 · 台账数字失真] 「唯一来源」仍是旧值，且与 `wc -l` 不符

`QUEUE.md:44` 已改成「见 `LEDGER.md` 的实测表（唯一来源）」，但 `LEDGER.md` 的 P2-JWT-001 小节
（`:181-193`）**没有任何实测表**，只有一句「行数与覆盖率不写入本文档」。同时 `LEDGER.md:55-57` 仍保留
P0/P1 的行数表并写「…合计 2915…」，与 `:182` 的声明自相矛盾。

实测（`wc -l`，本报告 §0）：`authz` 四文件 = 305+365+359+1864 = **2893**。
任务卡 `:211` 说「约 400 行预算的 7 倍」，与 2893 相符（7.2×），但 `:214` 又写「约 2900」——数值一致、
**但所指的「唯一来源」并不存在**。另：`docs/tasks/P2-JWT-001.md:259` 写「测试占 **1745 行**中 64%」，
与实测 1864 行不符（旧值）。

**最小修正**：`LEDGER.md` 的 P2-JWT-001 小节**要么补一张本轮实测表**（四文件行数 + 覆盖率 + 命令），
要么把 `QUEUE.md:44` 的「见 LEDGER 实测表」改为「见审查报告与本轮命令回执」；`:55-57` 的 P0/P1 行数表
加限定「仅历史批次」。任务卡 `:259` 的 1745 改为「见 LEDGER/本轮回执」或实测值，`:214` 删去与 `:211` 的重复口径。

**验收**：`grep -rn "见 .*LEDGER.*实测表" docs/` 的每处指向的目标**确实存在一张表**；`grep -n "1745" docs/tasks/P2-JWT-001.md` 零命中。

### S-6 [阻塞 · 已知限制陈述与实现相反] `ASSUMPTIONS.md` L-7 / L-9 仍写「未实现 / 待校验」

- `ASSUMPTIONS.md:232`（L-7）：「**Redis 适配层尚未实现**（`RedisClient` 只有接口 + 测试用 `fakeRedis`）」——
  实际 `internal/platform/cache/cache.go:74-202` 已实现 `RevokerAdapter`（`SetNXAt`/`MGet`/`SetMaxIntAt` + Lua + `TIME`），
  覆盖率 84.1%，且 `cmd/api/auth_wiring.go:95` 有编译期断言。
- `ASSUMPTIONS.md:234`（L-9）：「`exp` 无上限……**P3 装配时**应在 `New` 里校验 `AccessTTL` 上界」——
  实际 `codec.go:75 maxAccessTTL = 24h` + `authz.go:137-139` 已实现，`TestAccessTTLUpperBound`（`:1746`）锁定。

**最小修正**：L-7 改为「适配层已实现（`platform/cache`）；真实 Redis 的 EXAT 语义（过去时刻/当前秒/极远未来）
仍未用 testcontainers 验证」；L-9 改为「已由上界 24h 关闭；P3 按环境收紧到 15min」。

**验收**：`grep -n "尚未实现" docs/ASSUMPTIONS.md` 不命中 L-7；`grep -n "未限制 exp - iat" docs/ASSUMPTIONS.md` 零命中。

### S-7 [阻塞 · `QUEUE.md` 与实现不符] 「`cmd/api` 已接 authz 中间件」不成立

`QUEUE.md:67` 写「`cmd/api` 已接 authz 中间件 + `/metrics` + 真实 `/readyz`」。

```text
$ grep -rn "requireAuth" --include=*.go .
cmd/api/auth_wiring.go:59:（注释）
cmd/api/auth_wiring.go:67:func requireAuth(...)          # 定义
cmd/api/auth_wiring_test.go:126 / :210 / :247            # 仅测试调用
```

生产代码**没有任何调用点**；`main.go:165-168` 的 `/api/v1` 仍是空挂载组。且 `main.go:56`
生产路径传 `nil` → `newAuthManager`（`auth_wiring.go:29-31`）在 `prod` 下必返回错误 → **进程拒绝启动**
（fail-closed，属 P2 的**预期**状态，但必须写清楚，否则会被误读为「已可用」）。

**最小修正**：`QUEUE.md:67` 改为「`cmd/api` 已装配 `Manager` 与 `/metrics`、真实 `/readyz`；受保护路由与 Redis 注入待 P3；
`APP_ENV=prod` 当前**拒绝启动**（fail-closed，预期中的 P2 状态）」。

**验收**：`grep -rn "requireAuth(" --include=*.go cmd internal | grep -v _test.go` 只有定义；
`QUEUE.md:67` 不再出现「已接 authz 中间件」该措辞。

### S-8 [中] `ENGINEERING.md §11` 两条状态与事实相反

- `docs/ENGINEERING.md:236`：「`make generate-check` ❌ **无法执行**，`sqlc.yaml`/`db/queries/`/`db/gen/` 缺失」——
  三者**均已存在**（`ls sqlc.yaml db/queries/finance/ db/gen/` 有输出）；在副本中 `sqlc generate` exit 0 且无 diff。
  真实限制只是**本机无 `make`**（H-4），不是生成物缺失。
- `docs/ENGINEERING.md:239`：「OTel / Prometheus / `/metrics` ❌ **未接入**，`go.mod` 无相关依赖；`cmd/api` 无 `/metrics`」——
  `go.mod:12` 有 `github.com/prometheus/client_golang v1.25.0`，`main.go:159-161` 已挂 `/metrics`，
  `main_test.go` 有 `TestMetricsEndpoint`/`TestMetricsRecordsRoutes` 且通过。**OTel 确实未接入**，这半句可保留。

**最小修正**：`:236` 改为「本机无 `make`（H-4）；`sqlc generate` 直接执行 exit 0 无 diff」；
`:239` 改为「Prometheus/`/metrics` 已接入；OTel trace 未接入」。

**验收**：两行与 `go.mod`/`main.go` 事实一致；`grep -n "go.mod 无相关依赖" docs/ENGINEERING.md` 零命中。

### S-9 [低] 三处内部引用/注释不一致

| 位置 | 现状 | 改为 |
| --- | --- | --- |
| `internal/platform/authz/authz.go:283` | 注释引用 `revoke.go` 的 `minWaterlineTTL`（未导出旧名） | `MinWaterlineTTL`（`revoke.go:44`） |
| `internal/platform/cache/cache.go:100` | 注释引用 `MIN_WATERLINE_TTL`（该符号在代码中不存在；且 `SetNXAt` 不接收 `minTTL`，jti 条目**无**下限保护） | 「jti 条目无下限保护，依赖 `Verify` 只对未过期 token 返回 claims（A-11 L-8）」 |
| `cmd/api/main.go:62` 与 `:65` | 注释编号都是「3.」（`:55` 已插入「2. 鉴权装配」） | 顺序重编号为 2/3/4/5（`:65` 与 `:73`） |

**验收**：`grep -rn "minWaterlineTTL\|MIN_WATERLINE_TTL" internal/ --include=*.go` 零命中；`main.go` 的步骤编号单调递增。

### S-10 [低 · 预算口径] 超预算裁定：**接受 `authz` 2893 行**，但要求执行卡口径自洽

独立判断**成立**：先写/验/吊销任一项孤立合入都会留下「测试绿但线上炸」的中间态——
`Verify` 不查吊销即 fail-open（`authz.go:186-195`）；`Issue` 不与 `Verify` 共用上限即「登录成功、每请求 401」
（`codec.go:161-166`/`178-188`）；无主体水位则 `C-IDN-025` 不满足（`authz.go:255-287`）。
测试占 1864/2893 = **64.4%**，压到 400 行必然砍拒绝路径覆盖。

**但**：`cache`（398 行）与 `cmd/api` 装配（约 470 行）**不计入本批 diff**——执行卡 `:73-75` 自身已把它们
挂在 `P2-SKELETON-f` / `P2-CROSS-CUT-g`，且 `cache` 已与 `authz` 解耦（`grep -rn "platform/authz" internal/platform/cache/`
零命中），可独立回滚。执行卡 `:209-214` 的「约 7 倍 / 约 2900」需与 `LEDGER.md` 采用**同一口径**（见 S-5）。

---

## 7. 越界与范围核对（供执行会话复验）

- 白名单内、确有改动：`authz/*.go`（新）、`cmd/api/{auth_wiring,auth_wiring_test,health}.go`（新）、
  `cmd/api/{main,main_test}.go`（改）、`docs/{API-DESIGN,ASSUMPTIONS,DECISIONS,ENGINEERING,QUEUE,LEDGER,RUNLOG}.md`、
  6 份「仅动 `owner:` 行」的文档（逐行核对：`git diff -U0` 过滤掉含 `owner:` 的增删行后，六份均为 **0 行**，
  即除 owner 行外无任何内容变化；`DEPENDENCIES.md` 的那 1 行是**新增** owner 行）、`sqlc.yaml`/`db/**`/`go.mod`/`go.sum`/
  `Makefile`/`.golangci.yml`/`.github/workflows/ci.yml`/`internal/platform/{cache,archive,audit,backup,contract,db,idempotency,obs,ratelimit,rollout,validate}`/`ops/systemd/*`。
- **白名单未列、但工作树有改动**（判定：**gofmt 产物，无语义变化**，不判越界，但应在任务卡补一行说明）：
  `internal/platform/config/config.go`、`internal/platform/errs/errs.go`、`internal/platform/httpx/middleware.go`、
  `internal/platform/httpx/middleware_test.go`、`cmd/{etl,scheduler,worker,vnc-relay}/main.go`。
  证据：`git diff -w --ignore-blank-lines --quiet` 对 `config.go`/`errs.go`/`middleware_test.go` **为真**
  （纯空白）；`middleware.go` 与四个 `cmd/*/main.go` 的差异为 import 排序与 **doc 注释缩进**（gofmt 1.19+ 格式），
  逐行阅读无逻辑变化。任务卡 `:78` 已列 `cmd/{etl,scheduler,vnc-relay,worker}/main.go`（「gofmt 注释缩进，无语义变化」），
  但**未列** `config.go`/`errs.go`/`httpx/*`，请补列，避免下一轮审查把这 4 个文件当越界。
- 范围外且不属本批：`frontend-user-v4-console/src/{api/domains,types}/sms.ts`（07:26，早于本批）。

---

## 8. 只读复验与非侵入声明

- 除本报告外**未写任何文件**；未修改代码、未改 `QUEUE.md` / `LEDGER.md` / `RUNLOG.md`。
- 变异与回滚演练**全部在 `%TEMP%` 副本**中完成（`mut-jwt-001`、`rb-rehearsal`、`rb-root`、`sqlc-check`），副本已删除；
  真实工作树中被审文件的 SHA256 在审查开始与结束两次取样一致，**唯一例外是 `docs/API-DESIGN.md`
  在 21:04:42 被外部写入**（§0.1 已记录；非本会话所写，我只读）。
- 未执行任何生产库、DNS、支付通道的写操作；未执行 `docker`/`mysql`（本机缺失，H-4）。

---

## 9. 最终裁定

**FAIL**

| # | 级别 | 打回项 | 最小修正（摘要） |
| --- | --- | --- | --- |
| **S-1** | **BLOCKER（内容已补，流程未消）** | 审查开始时 `API-DESIGN.md §1.7` 的 `iss` + 上限**不存在**（`git diff` exit 0），但任务卡 `:57`、`LEDGER.md:203-204`、RUNLOG `:1169` 已记为「已补」；21:04:42 内容被补上（`399269A1…`），**但 `authz_test.go:292` 仍引用不存在的 `TestIssuerMismatchRejected`，且契约未给 `sub` 的 ≤64 上限** | 修注释；补 `sub ≤64`；RUNLOG 如实记录「先记后做」 |
| **S-2** | **BLOCKER** | 回滚脚本 `:168-188` 路径含 `reconstruction/` 前缀，与 `:144` 的 cwd 冲突 → `rm -rf` 静默空转、`git checkout` 全部 pathspec 报错，**末行仍打印「回滚后构建通过」** | 统一 cwd 基准；`rm` 后加存在性断言；重写「已实测」声明为真实演练 |
| **S-3** | **BLOCKER** | 未跟踪的 `docs/ENGINEERING.md` 仍在 `git checkout` 列表中（`:181`），从根执行会**中止整条 checkout**（其余 12 份亦未还原），实测 `probe_remaining=1` | 移到 step 1 的 `rm -f`，或单独处理未跟踪项 |
| **S-4** | **阻塞** | `QUEUE.md:52` / `RUNLOG.md:1415` 的 `backup 92.2%` vs 实测 **61.8%**；`cache 62.5%` vs 实测 **84.1%**；RUNLOG `:1416` 与 `:1565` 互相矛盾 | 删除终值或改为「当场测」；`grep 92.2 docs/` 零命中 |
| **S-5** | **阻塞** | `QUEUE.md:44` 指向的「`LEDGER.md` 实测表」**不存在**（`:182` 明确不写数字）；任务卡 `:259` 的「1745 行」与实测 1864 不符 | 补表或改引用口径；两处数字统一 |
| **S-6** | **阻塞** | `ASSUMPTIONS.md:232/234`（L-7/L-9）陈述与实现**相反** | 据实改写（§6 S-6 给全文） |
| **S-7** | **阻塞** | `QUEUE.md:67`「`cmd/api` 已接 authz 中间件」不成立（`requireAuth` 生产零调用；prod 当前拒绝启动） | 改写并明写 prod fail-closed 状态 |
| **S-8** | 中 | `ENGINEERING.md:236/239` 两条状态与 `go.mod`/`main.go` 事实相反 | 据实改写 |
| **S-9** | 低 | `authz.go:283`、`cache.go:100` 注释符号名过时；`main.go` 步骤编号重复 | 改注释/编号 |
| **S-10** | 低 | 超预算口径：**接受 `authz` 7.2×**；`cache`/`cmd` 不得计入；任务卡 `:209-214` 与 `LEDGER.md` 口径需一致 | 见 §6 S-10 |

**五项门禁：全部 exit 0**（build / vet / lint / test -race / govulncheck），覆盖率 93.6%；
**两项变异：均按预期变红**，回归测试确实钉住了防线。
**攻击面：未被攻破**——算法固定、常量时间、`crypto/rand`、fail-closed、四层长度上限、凭据不进日志。
**冻结前提**：本轮审查窗口内 `docs/API-DESIGN.md` 被写入一次（§0.1），其余被审文件未变；
本结论对 `366AB686…` 快照成立，S-1 已按 `399269A1…` 重新评定。

修完 S-1 的三处小改、S-2/S-3（回滚脚本 + **真实**演练回执）、S-4~S-8（台账归一）后，可进入下一轮确认。
**建议**：下一轮先冻结（写盘停止）再开审，否则同一轮内还会出现结论翻转。
