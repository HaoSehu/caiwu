---
status: passed
updated: 2026-11-16
owner: 编排者
phase: P0
---

# DECISIONS — 架构决策记录（ADR 简版）

> 格式：决策 / 备选 / 依据 / 影响 / 回滚。
> 只登记**改变范围或结构**的决策；技术选型按《第二节决策表》直接执行，不逐条 ADR。

---

## ADR-001 前端范围定为三端，不重建 `frontend-console-v5`

**状态**：已采纳（2026-11-16）

**决策**：重构范围为 `frontend-admin-v4`、`frontend-user-v3-www`、`frontend-user-v4-console` **三端**。云服务器控制台不再作为独立前端存在，其能力由 `frontend-user-v4-console` 的 `client/service-console` 模块承载。

**备选**：
- (a) 从孤立提交 `eeb397b1` 恢复 `frontend-console-v5` + `shared/console-kit`，维持四端；
- (b) 恢复但重写，去掉对已删除端点 `GET /v2/client/console/registry` 的依赖；
- (c) **不重建，能力并入用户中心**（采纳）。

**依据**：
1. **能力未丢失**：逐字节比对 `console-v5/src`（71 文件）→ `user-v4-console/src`：29 文件完全一致、37 文件为演进版本（功能超集）、5 文件不存在但已逐个定性为非能力损失（见 `ASSUMPTIONS.md` A-01 表）。
2. **VNC 已迁移**：`console-v5/public/core/`（**42 文件**解码器，逐字节 42/42 一致）→ `user-v4-console/public/vnc/core/`；`useConsoleVnc.ts` 已存在。（115 是整个 `console-v5/public/` 的文件总数，不是 core 子目录。）
3. **E2E 已继承**：三个 spec 共 17 个用例名与 user-v4 **逐条完全一致**。
4. **该端本已失效**：它依赖的 `/v2/client/console/registry` 在当前后端已被删除，原样恢复也无法运行。
5. **合并后消除跨 SPA 跳转**：`utils/userCenter.ts`（`VITE_USER_CENTER_SITE_URL` 跨站跳转）不再必要。

**⚠ 本决策的适用边界（红队第 3 轮 B-4 要求澄清）**：

本决策**只涉及 `frontend-console-v5` → `frontend-user-v4-console` 的合并**。

**官网 `frontend-user-v3-www` 仍是独立部署站点，本决策不涉及它，也不改变它与用户中心之间的跨站登录态问题。** 现状是官网与用户中心靠 `VITE_SESSION_COOKIE_DOMAIN=.coyjs.cn` 共享 `client_token` Cookie 实现「官网登录 → 进控制台免登录」（见 `CAPABILITY-MATRIX.md` 的 `C-IDN-023`、`DOMAIN-MODEL.md` §3.4.1）。新系统改用 JWT 后该语义**必须单独设计**，不得默认沿用，也不得认为「合并了 SPA 就顺带解决了」。

`utils/userCenter.ts` 的「跨 SPA 跳转」消失，**不等于**「跨站登录态共享」消失——这是两件事。

**影响**：
- 门禁第 6 条与《终止判据》第 4 条由「四端 build 通过」改为「**三端** build 通过」。
- P4 计划按三端编排，工作量减少约一端。
- `C-SVC-*` 12 条能力**一条不减**，验收标准不变。
- 旧文档 `docs/ARCHITECTURE.md:137-160`、`docs/FRONTEND.md:16,161-236` 中的四端描述**不修改**（旧目录只读），但新系统文档不得再出现「四端」。

**被放弃的收益（显式记录，不隐瞒）**：
- 原 console-v5 是**独立部署站点**（`console-server.example.com` → `frontend-console-v5/dist`）。合并后云控制台与用户中心同站。若未来业务要求「云控制台独立域名 / 独立发版」，本决策需重审。
- `config/product.ts` 的 `CONSOLE_PRODUCT_TYPE='cloud_server'` 静态隔离语义消失。**注意分组口径**：不能简单按 `product_type` 筛选——用户端「已开通产品」实际按**一级菜单 code**（`first_product_groups.code`）分组，注释明示「两个一级菜单同为 `cloud_server` 时不得被合并」，且只展示前台可见前 5 个一级菜单，第 6 个固定为「其他服务」（`ServiceOverviewService.php:231-250`）。详见 `DOMAIN-MODEL.md` R-16 与 `CAPABILITY-MATRIX.md` 的 `C-SVC-001`。

**回滚**：源码仍在 `eeb397b1`，且 user-v4 的 `service-console` 模块可直接复用为独立端模板。回滚成本中等（约 1 端的前端工作量 + 补 registry 端点）。

---

## ADR-002 `reconstruction/` 工程骨架从零新建

**状态**：已采纳（2026-11-16）

**决策**：从零新建 Go 工程骨架，放弃「复用已就绪骨架」的假设。

**备选**：
- (a) 等待外部提供骨架；
- (b) **从零新建**（采纳）；
- (c) 先做无骨架的最小原型，后补骨架。

**依据**：
- `README.md`、`docs/ENGINEERING.md`、`Makefile`、`go.mod`、`.golangci.yml`、`sqlc.yaml`、`oapi-codegen.yaml`、`Dockerfile`、`docker-compose.yml`、`.github/workflows/ci.yml` **全部不存在**（逐个 `Test-Path` = False）。
- 全盘递归搜索零命中；`git ls-files reconstruction` 为空；git 全历史无骨架提交。
- 《重构任务文档.md:142》「已就绪、必须复用、不得另建」的前提不成立。

**影响**：
- 《第一节》「不得另建一套」的约束**在本项目失效**，改为「按《第二节决策表》与《第一节企业级工程约束》逐项落实」。
- P2 工作量增加（骨架建设本身成为任务包）。
- 任务包 `P0-SKELETON` 降级为 `P2-SKELETON`。

**待落实清单（新建时必须逐项覆盖）**：

| 类别 | 项 |
| --- | --- |
| 构建 | `go 1.26` + `toolchain` 锁 patch；`cmd/{api,worker,scheduler,vnc-relay,etl}` |
| 路由 | Chi + 标准 `net/http`（禁 `gin.Context` 式侵入上下文） |
| 数据 | sqlc + `go-sql-driver/mysql`；**禁 ORM**；golang-migrate |
| 契约 | `api/openapi.yaml` → oapi-codegen（Go）/ openapi-typescript（前端）；生成物入库 + CI 断言无 diff |
| 代码规范 | golangci 全量：errcheck/govet/staticcheck/revive/gosec/gocritic/errorlint/nilerr/bodyclose/sqlclosecheck/contextcheck |
| 依赖规则 | `depguard` 白名单：域间禁 import；`api.go` 唯一导出面 |
| 可观测 | slog JSON + OTel trace + Prometheus + `/healthz` `/readyz` |
| 构建产物 | 多阶段 → distroless，非 root；`-ldflags -X version.{Version,Commit,BuildTime}` |
| 本地 | `docker compose` 起 MySQL/Redis；`make bootstrap && make up && make migrate-up && make run-api` 必须跑通 |
| CI | 全绿才合并；`go vet` / `go build` / `govulncheck` / 契约测试 / 覆盖率门禁 |

**回滚**：新建 ≠ 破坏。若外部骨架后来出现，按「以新建为准 + 差异合并」处理。

---

## ADR-003 数据库结构真源采用 live 库实测值

**状态**：已采纳（2026-11-16）

**决策**：P0/P1 的 schema 基线为 live 库 `idc` 实测 **112 表 / 1544 列 / 508 索引 / 114 外键 / 0 CHECK**。

**依据**：`docs/DATABASE.md` 记录 111/1536/505/114/0；逐表 diff 唯一差异为 `sms_signature_blacklists`，其迁移时间晚于文档生成时间（`2026-11-15 12:47:49`）。属文档过期。

**影响**：P1 的 `MIGRATION-MAP.md` 必须覆盖 **112** 张表。若生产库结构与 local 不同，需在生产库重导后再定稿。

**回滚**：口径声明，不改数据。

---

## ADR-004 实名认证与验证码归入 `identity` 域

**状态**：草案（P0 提出，P1 定稿）

**决策**：不新开第 17 个限界上下文（口径：16 个有业务能力的域 + 1 个纯横切 `platform`）；`verification` 作为 `identity` 的子聚合，`captcha` 归 `plugin`（能力提供方）。

**依据**：`app/Services/Verification/` 仅 1 个管理类 + 2 个契约接口；两者都服务「证明你是谁」，且强关联 `users`；《第一节》域清单未列 `verification`。

**影响**：实名收费（`verification_fee` 台账事件）通过 `identity` 定义接口、`finance` 实现、`cmd/` 注入。

**回滚**：P1 若发现实名有独立状态机与运营面（它确有审核状态与 `ProvidesVerificationFeeConfig`），可升为独立域。

---

## ADR-005 OpenAPI 3.1 + oapi-codegen 版本锁定 v2.8.2

**状态**：已采纳（2026-11-16，P1）

**决策**：`api/openapi.yaml` 使用 OpenAPI **3.1.0**；代码生成工具锁定 **oapi-codegen v2.8.2**（`go.mod` 用 `tool` 指令或 `make` 中固定版本）。

**背景与实测**：

| 版本 | 对 3.1 的支持 | 实测结果 |
| --- | --- | --- |
| oapi-codegen **v2.4.1** | **不支持** | 生成失败：`error resolving primitive type: unhandled Schema type: &[string null]`（3.1 的 `type: ['string','null']` 语法） |
| oapi-codegen **v2.8.2** | 支持 | `-generate types,chi-server` **成功**，产出 1788 行 Go（14 路径 / 18 schema） |

**依据**：
- 《重构任务文档》第二节明确「契约：**OpenAPI 3.1 为唯一真源**；Go 侧 `oapi-codegen`」。
- 实测只有 ≥ v2.8.x 才支持 3.1 的可空语法。用 3.0.x 会丢失 3.1 的 JSON Schema 2020-12 语义（`type` 数组、`const`、`examples` 等）。

**影响**：
1. **必须**在 `Makefile` / CI 中固定 `oapi-codegen` 版本为 `v2.8.2`，禁止浮动 `@latest`（网络环境差异会导致不同人装到不同版本）。
2. `oapi-codegen.yaml` 需显式写 `package` / `generate` 段，且 CI 断言「重新生成后无 diff」。
3. 若未来升级到更高版本，需重跑生成并对比 diff 确认无破坏性变化。
4. 安装该工具需要 `GOSUMDB=off GOPROXY=...`（本机 `sum.golang.org` 不可达），CI 需配置可用代理。**该环境依赖须写入 README 的「环境准备」**。

**回滚**：若 v2.8.2 出现阻塞问题，可降到 3.0.3 规范 + `oapi-codegen v2.4.1`，代价是丢失 3.1 特性（需重写所有 `type: ['x','null']` 为 `nullable: true`）。

---

## ADR-006 资金类写操作强制 `Idempotency-Key`

**状态**：已采纳（2026-11-16，P1）

**决策**：所有资金类写接口（建账单、支付、退款、调账、核销）**必须**携带 `Idempotency-Key` 请求头；缺失直接 `422 PLT_IDEMPOTENCY_KEY_INVALID`，不进入业务逻辑。

**备选**：
- (a) 客户端可选，无键时按业务唯一键自动生成；
- (b) **强制要求**（采纳）。

**依据**：
- P0 `DOMAIN-MODEL.md` §2.1.3：旧系统 `FinanceIdempotencyService` 的语义要求「同键同 hash 重放，同键异 hash 409」。若客户端不提供键，服务端按业务键生成时无法区分「同一操作的两次提交」与「两次真实但内容相同的操作」。
- 旧系统混合支付 `MixPaymentService` 已强制要求幂等键（`throw_if($idempotencyKey === '', ...)`，`CheckoutService.php:168`）。
- 「宁可让客户端多传一个头，也不要让钱重复扣」。

**影响**：
- 前端（3 个 SPA + App）的请求层需统一注入幂等键（`crypto.randomUUID()` 或 ULID）。
- 非资金类写操作**不强制**（如改昵称），避免过度约束。

**回滚**：若客户端适配成本过高，可退到 (a) 并在 `DECISIONS.md` 记录理由与退出条件。

---

## ADR-007 `requires_refund` 生命周期：flag 只增不复位，状态由 state 表达

**状态**：已采纳（2026-11-16，P1 第 4 轮审查 M2）

**决策**：`billing_invoices.requires_refund`（布尔）**一旦置 1 永不复位为 0**，作为「曾被标记」的审计痕迹；当前处理阶段由 `requires_refund_state` 六态枚举表达：

```
none → flagged → in_progress → resolved / offset → cleared
```

**备选**：
- (a) 清除时把 `requires_refund` 置回 0，state 置 `none`；
- (b) **flag 保留、state 设终态**（采纳）。

**依据**：
- 旧系统缺陷：全仓**无** `requires_refund = false` 的写入点（P0 R-30 实测），标记永不复位 → `AutoRenewService` 的 `where('requires_refund', true)` 判据使续费**永久阻断**。
- 方案 (a) 会丢失「这条单曾被标记过」的审计信息——对已退款/已冲抵的单，事后无法区分「从未标记」与「标记后已处理」。
- 方案 (b) 保留审计痕迹，且与已有索引 `idx_requires_refund (requires_refund_state, created_at)` 一致。

**影响（P3 必读）**：
1. **续费判定必须改为** `where('requires_refund_state', 'flagged')`，**不得**沿用 `where('requires_refund', true)`。后者在方案 (b) 下会把所有已处理完的单也判进去，等于缺陷换个形式复现。
2. 运营筛选 `GET /admin/invoices?requires_refund_state=flagged`（已从布尔参数改为枚举参数）。
3. `DELETE /admin/invoices/{id}/refund-requirement` 的语义是「把 state 推进到 `cleared`」，不是「把 flag 置 0」。

**回滚**：若 P3 实现时发现「flag 永不置 0」与某个下游查询冲突，可改为方案 (a)，但**必须在变更前**确认没有依赖「曾标记」信息的审计需求。

---

## ADR-008 门禁 3 复用 `finance:hot-standby-drift`，不另写脚本

**状态**：已采纳（2026-11-16，P1 第 4 轮审查 M3）

**决策**：P5 的「Σ 批次剩余 = Σ 账户余额」校验**直接复用**旧系统的 `finance:hot-standby-drift` 命令，不另写独立脚本。

**依据**：
- 该命令已是**三方比对**：`finance_accounts.available_amount` == `Σ finance_funding_lots.remaining_amount` == `user_accounts.cash_balance`（`FinanceHotStandbyDriftCommand.php:14-35`）。
- 支持 `--json` / `--repair`，退出码非零即存在未解决漂移——正好满足门禁的机器判定需求。
- 我在 P1 初期曾误以为该检查不存在（`LedgerConsistencyCheck` 里确实没有，但**在另一个命令里**），MIGRATION-MAP 初版写「必须新建独立校验脚本」是错的。

**影响**：
- P5 的门禁脚本只需调用该命令并检查退出码。
- 「§ 台账 = § 账户余额」这一项仍由 `finance:audit-ledger-consistency --strict` 覆盖（两者互补，不是替代）。

**回滚**：无需回滚（复用既有能力，风险低）。
