# STATE — 会话状态快照（压缩恢复锚点）

> 本文件是**跨压缩恢复的唯一入口**。每次压缩前后更新。
> 最近更新：2026-11-19（按审计 `DOC-2` / `DOC-QUEUE-STALE` 修正过时的统计与子批状态）

## 一、当前进度

```
当前阶段：P3 完成、进入 HTTP 装配与审计修复
队列状态：PASS 12 / DOING 22 / TODO 8 / BLOCKED 3（共 45，见 QUEUE.md）
能力覆盖：按域不一——10 域有服务层（`internal/` 下 10 个业务包），9 域有 HTTP 入口，
          端到端可用性受权益回收桩、未挂路由与缺表限制
数据校验：未开始（P5）
```

> **本节的旧写法已作废**：「能力覆盖 0 / 246」「P3 财务域进行中」是 P2 阶段快照。
> 现按 ADR-012 不再写单一覆盖率数字；逐域状态见 `QUEUE.md` 与
> `AUDIT-2026-11-18.json`。

## 二、`P3-FINANCE` 子批状态（**服务层 10/10 代码完成；其中 4 项无 HTTP 入口**）

> **2026-11-19 核实**：下表的「DONE」只表示**服务层 + 单测**完成并通过该批审查。
> 涉及运营入口的能力（`P3-FIN-004`/`005`/`007`/`009`）**没有任何 HTTP 路由**，
> 运维无法从 API 触达。审计 `DOC-2` 正是打在这一点上：把「代码写完」写成
> 「能力可用」是误导。逐项缺口见「HTTP 入口」列。

| 子批 | 内容 | 状态 | 关键不变量 | HTTP 入口（2026-11-19） |
| --- | --- | --- | --- | --- |
| `P3-FIN-001` | 账户聚合 | **DONE** | 行锁+乐观锁双层；CAS 重试跨事务；溢出双向检查；允许负余额 | ✓ 余额查询 |
| `P3-FIN-002` | 台账写口 | **DONE** | append-only；13 类事件白名单；`balance_after` 链式断言；流水号 crypto/rand | ✓ 客户端/管理端流水查询 |
| `P3-FIN-003` | 批次 FIFO | **DONE** | 按**主键序**（非时间）；strict/非 strict；校准批次豁免；Σ 剩余 == 余额 | 间接（余额扣款时写消费映射） |
| `P3-FIN-004` | 幂等 + ack_pending | **DONE（服务层）** | 人工核销闭环；摘要含 scope；强制 trace_id + 操作人 | ✗ **无路由**（仓储已实现，端点未挂） |
| `P3-FIN-005` | 对账差异 | **DONE（服务层）** | 运营查询+处理入口；同一对象只一条；`RequireClean` 门禁断言 | ✗ **无路由**（仓储已实现，端点未挂） |
| `P3-FIN-006` | 退款 | **DONE（服务层）** | 先回收权益再落库（防套利）；分摊合计 == 退款额 | 路由已挂，但**权益回收是桩 → 一律 409** |
| `P3-FIN-007` | 推荐奖励账户 | **DONE（服务层）** | 第四资金真源纳入锁+version+审计；总额守恒 | ✗ **无仓储、无表**（`referral_accounts` 未建） |
| `P3-FIN-008` | 流水查询 | **DONE** | 客户端越权防护（强制服务端 userID）；管理端全站入口 | ✓ |
| `P3-FIN-009` | 手工调账 | **DONE（服务层）** | 双人复核（复核人≠申请人）；四态状态机；理由黑名单 | ✗ **无仓储、无迁移表、无路由** |
| `P3-FIN-010` | 对账与重算 | **DONE（服务层）** | 三项恒等式；空集不算通过 | ✗ 仅 `cmd/etl reconcile` 构造，**该子命令仍报「尚未实现」** |

**变异登记簿**：`reconstruction/docs/MUTATION-REGISTER.md`（finance 段逐条可复查）
**审查债务**：`reconstruction/docs/AUDIT-DEBT.md`（D-1/D-2/D-4/D-6/D-7 未修；D-3/D-5/D-8 已修）

**代码位置**：`reconstruction/internal/finance/`（22 个源文件，不含 `_test.go`）
`doc.go` / `api.go` / `account.go` / `ledger.go` / `lot.go` / `operation.go` /
`reconciliation.go` / `refund.go` / `refund_settlement.go` / `referral.go` /
`query.go` / `adjustment.go` / `reconcile.go` / `consumption.go` / `http.go`

## 三、门禁现状（可自证）

> **2026-11-19 重取**：本机系统 `go` 是 **1.26.5**，而 `go.mod` 要求 **1.26.11**。
> `go` 命令走自动 toolchain 下载时因 `GOSUMDB=off`（`~/.config/go/env` 里写死）
> 报错 `verifying module: checksum database disabled by GOSUMDB=off`。
> **实测可用的构建方式**是真接调用已下载的 toolchain：
>
> ```bash
> "$(go env GOPATH)/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.11.windows-amd64/bin/go.exe" build ./...
> # exit 0
> ```
>
> 任务要求的 `GOSUMDB=sum.golang.org go build ./...` 在本机**失败**，原因不是代码，
> 是 `GOSUMDB=off` 与 toolchain 模块校验冲突。此为环境限制，已如实记录。

| 项 | 结果 |
| --- | --- |
| `go build ./...`（toolchain 1.26.11 直调） | **0** |
| `go vet` / `golangci-lint` / `go test -race` | 见 `RUNLOG.md` 当次回执（ADR-012：不在此处抄写数字） |
| `govulncheck` | 0 可达漏洞（工具链升级后） |
| `internal/finance` 覆盖率 | 见 `LEDGER.md` 实测表（唯一来源，ADR-012） |
| 变异验证 | `MUTATION-REGISTER.md`（finance / billing 段，逐条可复查） |

## 四、未完成 / 阻塞

| ID | 内容 | 解除条件 |
| --- | --- | --- |
| `P2-JWT-001` | 鉴权核心，**双审未同时通过且无复审** | r10：第一道 PASS（`review-P2-JWT-001-1-r10.md`，自述未逐行通读）、第二道 **FAIL**（`review-P2-JWT-001-2-r10.md`，1 条 BLOCKER）。**BLOCKER 修复已落地**（`revoke.go` 的 `maxWaterlineSkew`，回归用例 `TestLaggingInstanceWaterlineValueFloor`），但 **r11 报告未落盘** → 不得判 PASS |
| `P3-FINANCE` | 服务层 PASS；**4 项运营能力无 HTTP 入口** | 见 `P5-FIN-OPS-HTTP`：ack_pending 核销 / 对账差异 / 手工调账需补迁移 + 仓储 + 路由 |
| `P3-BILLING` | 服务层 PASS；**退款被权益回收桩挡在 409** | 需实现 `EntitlementRevoker`（依赖 sms 资源包撤销与开通下线），以及混合支付/回调/下单的路由 |
| `P2-CROSS-CUT` | 17 个 platform 包已实现 | 待双审；**OTel trace 未实现**（`OPS-OTEL`） |
| `P2-SKELETON` | a~f 代码完成 | 待双审；`make` 不可用 → 用等价手工命令验证 |
| H-4 | 缺 docker / mysql / make | **用户已裁决「先不用 Docker」（ADR-011）** → 集成测试降级为替身，真实 DB 行为未验证 |
| `P0-VENDOR` | `backend/vendor/` 未安装 | `composer install`（需授权） |
| `P6-APP` | Flutter App | 需真机验证 |

## 五、关键决策（ADR）

| ADR | 内容 |
| --- | --- |
| 001 | 前端三端（不重建 console-v5） |
| 002 | `reconstruction/` 骨架从零新建 |
| 003 | DB 真源用 live 库实测值 |
| 004 | 实名/验证码归 identity |
| 005 | OpenAPI 3.1 + oapi-codegen v2.8.2 锁定 |
| 006 | 资金类强制 `Idempotency-Key` |
| 007 | `requires_refund` flag 只增不复位，状态由 state 表达 |
| 008 | 门禁 3 复用 `finance:hot-standby-drift` |
| 009 | JWT 自实现 HS256，不引入第三方库 |
| 010 | 鉴权热路径吊销查询必须一次 round-trip |
| **011** | **不装 Docker**；集成测试降级为「可注入 SQL 执行器 + 内存替身」，真实 DB 行为未验证 |
| **012** | **文档不记录行数与覆盖率数字**（唯一例外是审查报告，它带时间戳与快照哈希） |

## 六、生产架构（用户 2026-11-16 确认）

**Go 二进制 + systemd + Nginx，不用 Docker。**

| 交付物 | 路径 |
| --- | --- |
| systemd units ×4 | `reconstruction/ops/systemd/` |
| Nginx 反代 | `reconstruction/ops/nginx/caiwu.conf` |
| 部署脚本 | `reconstruction/ops/scripts/deploy.sh` |
| 生产运维总纲 | `reconstruction/ops/PRODUCTION.md` |
| 宿主依赖检查 | `reconstruction/internal/platform/runtime/hostenv.go` |
| 静态构建 | `make build-prod`（`CGO_ENABLED=0 GOOS=linux -trimpath -s -w`，断言 `statically linked`） |
| tzdata | api / worker / scheduler / etl 四个入口 `import _ "time/tzdata"`（+430KB）；**vnc-relay 没有**，见 `ops/PRODUCTION.md` §5 的说明 |

## 六点五、审查通道（2026-11-16 实测，2026-11-19 修正）

**`claude -p` 冷启动审查的坑（以最新实测为准）：**

1. **必须设 `CLAUDE_CODE_GIT_BASH_PATH` 指向 Git Bash 的 `bash.exe`**
   （本机在 D 盘；未设时 SessionStart hook 失败，进程启动即崩，表现为「无输出」）。
2. **`--output-format` 用 `stream-json`（配 `--verbose`），不要用 `json`**：
   后来实测 `json` 模式在审查类任务上返回**空结果**，而 `stream-json` 能拿到
   完整事件流与最终结论。本文件旧版写的「json 必需、stream-json 稳定超时」
   **已作废**，不要再照抄。
3. 网关 503 是**账号级限流**，不是代码问题——禁止循环重试（见 H-3）。

**中文 brief 会乱码** → brief 一律用英文。

**规模影响**：6–12 文件审查 136–163 秒；单文件约 18 秒。用后台任务时要给足超时。

**⚠️ 判断后台任务成败必须以 exit code 为准**：
我曾因在任务运行中反复 `wc -c` 看到 250 字节，误判「审查无产出」并写错报告；
实际该任务 `exit=0`、输出 4360 字节、163 秒完成（我查的是它写完前的时间点）。

## 七、本会话已修的自身失误（避免重犯）

1. **报告「已修」但实际未生效**：用 Python 批量替换时反引号/转义未命中，未回读验证。
   → **规则：每次编辑后回读目标行确认**。
2. **在主仓库执行回滚脚本片段**，误 `git checkout` 回退了 `main.go`（丢失 metrics/readyz 装配）。
   → **规则：回滚/删除类脚本只在临时目录或临时 git 仓库验证**。
3. **用 Python 基于索引切片删除代码块**，把文件切成两半（1889 → 3796 行）。
   → **规则：删除代码块用 Edit 工具做精确字符串匹配**。
4. **测试用例设计错误导致假通过**：溢出测试 delta 先被入参校验拦下；`ack_pending` 核销测试的仓储自身也校验了 operator，掩盖 service 层缺失。
   → **规则：拒绝路径测试必须做变异验证**（`ENGINEERING.md §4.1`）。

## 七点五、多智能体并行（2026-11-17 启动）

工作流 `.claude-workflow-parallel.js`，33 个 agent 四组并行：

| 组 | 数量 | 产出路径 | 状态（2026-11-19 回填） |
| --- | --- | --- | --- |
| P1 设计 | 6 | `docs/design/p1/*.md` | **已完成**：6 份全部存在（BILLING-LIFECYCLE / ENCRYPTED-SECRETS / LEGACY-TABLES / OPS-MISC / PASSWORD-HASH / SSO-SESSION-REVOKE） |
| Schema 迁移 | 13 | `db/migrations/0001x~0002x_*.sql` | **已完成**：18 个 up 迁移、90 张表（见 `QUEUE.md` 的 `P1-SCHEMA-REST`） |
| 运维脚本 | 3 | `ops/scripts/*.sh` | **已完成**：`deploy.sh` / `etl-verify.sh` / `backup-drill.sh` / `audit-money-ops.sh` / `init-test-db.sh` + `ops/scripts/cmd/`（Go 工具） |
| Finance 终审 | 10 | 只读，回执汇总 | **已完成**：`review-P3-FINANCE-1~5.md` + `P3-FINANCE-HISTORY.md` |

> 上表旧版写「进行中（2/6）」「待启动」，已按实际产出回填。

**文件边界**：每组只写自己的路径；QUEUE/RUNLOG/LEDGER/STATE 由主会话统一更新。

### 已完成的独立交付（不依赖工作流）

| 项 | 路径 | 验证 |
| --- | --- | --- |
| 前端 admin 骨架 | `frontend/admin/` | tsc 0 / lint 0 / build 成功 / E2E 4 例（浏览器待装） |
| 测试库初始化 | `ops/scripts/cmd/init-test-db/` | 实测 DROP→CREATE→迁移→校验全通；两道安全闸验证有效 |
| 迁移文档 | `db/README.md` | 编号规则、执行方式、关键约束、为何不写触发器 |
| 表名映射 | `docs/TABLE-MAP.md` | 76 行旧名→新名（2026-11-19 校：sms 段 13 行表名有错，见该文件「已知偏差」节） |

> **原「77 张表」的说法不准确**：实测 TABLE-MAP 映射表 76 行，且不含
> finance 8 表、platform 5 表（这些表在 `MIGRATION-MAP.md` 里有映射）。

## 七点九、2026-11-17 全量并行（三条工作流）

用户指令「多智能体并行完成所有」。启动三条并行工作流：

| 工作流 | agent | 内容 |
| --- | --- | --- |
| `remaining-6-domains` | 6 | upstream / identity / notification / ticket / serviceconsole / content |
| `http-layer-wiring` | 3 | finance / billing / catalog 的 handler + `cmd/api` 装配 |
| `frontend-remaining-pages` | 4 | console 4 域 + www 2 组页面 |

### 开工前的准备

1. **补齐错误码**：`CodeUPS*` / `CodeNTF*` / `CodeTKT*` / `CodeSVC*` / `CodeCNT*`
   （8 个，含 status + 中文标题；`TestDeclaredListIsComplete` 守护）
2. **建目录**：6 个 `internal/<domain>/`
3. **每个 brief 都写清「为什么」**：
   - identity：「三种密码格式不能用一个校验器试所有」
   - ticket：「已关闭工单不可再回复，否则永远关不掉」
   - content：「分类树与 catalog 分组树同构，同样需要环检测」
   - http：「仓储未接线时返回 503，不要静默返回空数据」

### 已知的依赖缺口（**2026-11-19 已过时，保留作为历史**）

> **本节结论已被后续工作推翻，不要照抄。**
> 当时写「HTTP handler 依赖仓储适配器，尚未实现 → handler 会以 503 响应」。
> 实际上 `cmd/adapter/` 现已有 49 个适配器文件，8 个域（identity / content /
> notification / ticket / serviceconsole / upstream / billing / catalog）的
> handler 全部挂载，`cmd/api/routes.go` 的 56 条路由**全部 `wired=true`**，
> `unwiredGate` 恒直通。当前真正的缺口见 §九「缺口（按依赖顺序）」。

## 八、下一步（按序）

1. **`P2-JWT-001` 补复审**：r10 第二道 FAIL 的 BLOCKER 已修（`maxWaterlineSkew`
   + 回归用例），但**没有 r11 报告**。按「缺审查不算完成」不得判 PASS
2. **`P5-FIN-OPS-HTTP`**：补手工调账迁移表 + 仓储，把 `ack_pending` 核销 /
   对账差异 / 手工调账三条 `openapi` 端点挂进 `routes.go`
3. **`P4-REFERRAL-ACCOUNTS`** / **`P4-SMS-BLACKLIST`**：补两张缺失的表迁移
4. **退款可用**：实现 `EntitlementRevoker`（sms 资源包撤销 + 服务下线），
   替换 `financeUnwiredRevoker` / `billingUnwiredRevoker`
5. **支付主链路路由**：下单、混合支付、支付回调、滞留预扣重放
6. **账单锁换 Redis**：`adapter.NewRedisBillingLock` 已实现，`routes.go` 仍用内存锁
7. **`OPS-AUDIT-TRACE`**：台账 `TraceID` 目前全仓无赋值点
8. 如实标注：真实 MySQL 行锁 / FIFO / 对账需 testcontainers，ADR-011 下无法验证

## 九、后端完成度的准确基线（2026-11-19 复核）

> **本节的旧版本（2026-11-17）已作废**：它把 identity / content / notification /
> upstream / ticket / serviceconsole / provisioning 的 HTTP 列标成 ✗，
> 而 `cmd/api/routes.go` 当时与现在都已把这 8 个域的 handler 挂上（56 条路由
> 全 `wired=true`）。旧表还写了具体覆盖率，违反 ADR-012。现改为
> **按可核实的事实重述**，不写覆盖率数字。

### 服务层与 HTTP 入口（2026-11-19 实测）

| 域 | 源文件（不含 `_test.go`） | HTTP 路由条数 | 备注 |
| --- | ---: | ---: | --- |
| finance | 15 | 3 | 运营面（ack_pending / 对账差异 / 手工调账）无路由 |
| billing | 18 | 9 | 退款被权益回收桩挡在 409；下单/回调/混合支付无路由 |
| catalog | 9 | 5 | |
| identity | 6 | 11 | |
| content | 5 | 7 | |
| notification | 5 | 4 | |
| ticket | 3 | 8 | |
| serviceconsole | 3 | 3 | |
| upstream | 4 | 6 | |
| provisioning | 1 | **0** | 只有 `model.go`，无 `http.go` |
| **合计** | **69** | **56** | 与 `cmd/api/routes.go` 的 `apiRoutes` 长度一致 |

### 缺口（按依赖顺序，2026-11-19）

| # | 缺口 | 现状 | 影响 |
| --- | --- | --- | --- |
| 1 | 运营面 HTTP 路由 | 服务层与仓储已就绪，路由未挂 | 运维无法从 API 触达 ack_pending / 对账差异 / 手工调账 |
| 2 | 权益回收实现 | 两侧都是报错桩 | 退款一律 409，退款链路不可用 |
| 3 | 支付主链路路由 | 服务层就绪，路由未挂 | 下单 / 回调 / 混合支付 / 滞留重放不可用 |
| 4 | 缺失迁移表 | `referral_accounts` / `sms_signature_blacklists` / 调账表 | 对应能力无法落库；ETL 会失败 |
| 5 | 账单锁 | 内存实现（多实例双扣） | 单实例可用，多实例不安全 |
| 6 | 跨域导出面 | 8 个域无 `api.go` | 架构一致性偏差，已登记为已知偏差（`P4-API-EXPORT-SURFACE`） |

### **修正一处此前的错误判断**

我在本轮早期说「OpenAPI spec 未产出」——**这是错的**。

实测：`api/openapi.yaml` **327 条路径 / 398 个操作**。
**spec 远超实现**——这是「先定契约后实现」的合理状态，不是缺口；
但未实现的端点必须带 `x-implemented: false`（ADR-013），否则外部接入方
会按契约调用到一个 404。当前是否全覆盖由 `cmd/spectest` 守护。

### 分批计划

| 批次 | 内容 | 依赖 |
| --- | --- | --- |
| 1 | 8 域 sqlc 查询 | — |
| 2 | 10 域仓储适配器 | 批次 1 |
| 3 | 7 域 HTTP handler | 批次 2 |
| 4 | handler 测试 | 批次 3 |
| 5 | 端到端冒烟 | 全部 |
