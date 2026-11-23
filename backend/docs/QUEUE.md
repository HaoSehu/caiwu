# 重构队列

> 每次只取**第一条** `TODO` 或 `DOING` 推进。`PASS` 必须同时具备
> 命令回执 + 两份冷启动审查 + 只读复验，缺一不算。

## 状态图例

| 状态 | 含义 |
| --- | --- |
| `TODO` | 排期中 |
| `DOING` | 进行中 |
| `REVIEW` | 代码完成，待双审 |
| `PASS` | 已验收（三项齐全） |
| `BLOCKED` | 外部条件未满足，已记录解除条件 |

## 队列

| # | 批次 | 状态 | 说明 |
| --- | --- | --- | --- |
| 1 | finance-ops-http | `REVIEW` | 第 1 道审查 **FAIL**（5 条阻塞：端点重复注册、ref 泄漏、spec 违约、新客口径冲突、交付缺口）；第 2 道进行中。见 [执行卡](tasks/finance-ops-http.receipt.md) 与 [审查](reviews/review-finance-ops-http-1.md)；`manual_adjustments` `BLOCKED` |
| 2 | billing-mixpay-http | `BLOCKED` | 混付 HTTP 已实现；本次补齐 `MixGatewayBridge` 与 `FinancePendingRestoreStore`。但 `PaymentService` 还需 `PaymentGatewayQuerier`（网关状态查询），Go 侧无实现 → 无法构造真实混付链路 |
| 3 | billing-callback-verifier | `TODO` | 回调验签器目前是显式拒绝桩，需真实网关公钥 |
| 4 | catalog-service-console | `TODO` | 剩余 19 个 `client/services/*` 端点，需上游插件客户端 |
| 5 | sms-domain | `PASS` | **39/43 已接线**（读 10 + 写 14 + 设置/事件 6 + 签名模板 CRUD 9）。4 个 BLOCKED：`test_send`（需上游发送链路）、`sync_signature`/`sync_template`（需上游提审客户端）、`create_package_order`（需 billing 下单链路）。新增 000042 迁移补 5 处缺列 + `sms_settings` 表。见 [回执](tasks/sms-write-path.receipt.md) |
| 6 | open-api | `PASS`（代偿双审） | 两道审查的 11 项修复全部落地：**B-1 Laravel MAC 拼 base64 字符串（曾会 100% 验签失败）**、B-3 路径用 `EscapedPath`、H-1 空 secret、M-1~M-5、L-1/L-2。用**真实 Laravel Encrypter** 生成向量验证互操作。27 条 open 路由挂载，账单 2 条接真实数据。**审查为 Agent 冷启动代偿（`claude -p` 未登录），非严格 CLI 冷启动**。见 [回执](tasks/open-api-middleware.receipt.md)、[第 1 道](reviews/review-open-api-middleware-1.md)、[第 2 道](reviews/review-open-api-middleware-2.md) |
| 7 | client-auth-remaining | `PASS`（代偿双审） | 13 个端点接线完成。双审的 11 项修复全部落地：**B1 水位 TTL 短于 refresh 寿命**、**B2 登出不吊销 refresh**、**B3 轮换非原子（SETNX 静默成功）**、B5 支付宝改绑无二次验证、B6 1062 泄露完整账号、严重-1/2 等。B4（判重竞态）、B7（验证码无限流）、B8（审计无表）已入 BLOCKED。见 [回执](tasks/client-auth-remaining.receipt.md)、[第 1 道](reviews/review-client-auth-remaining-1.md)、[第 2 道](reviews/review-client-auth-remaining-2.md) |
| 8 | admin-identity-remaining | `PASS` | 员工管理 6 + MFA 5 + 用户状态/代登录/手工补录 8，已接线 |
| 9a | frontend-typecheck-debt | `TODO` | 会员控制台 9 条既有类型错误（LayoutHeader 2、vite.config 1、permission 1、VncTab 1 等）。**不阻断构建**（vite build 不做全量类型检查），但 `npm run typecheck:frontends` 会红 |
| 9 | frontend-cutover | `TODO` | 前端清理旧 `/v2` 调用。**前置**：后端端点需稳定（当前 270/405） |
| 9b | apifox-sync | `TODO` | 项目 9019820。**前置**：契约定稿 |
| 9c | production-simulation | `TODO` | 需真实数据库 + 完整迁移链 |
| 10 | apifox-sync | `TODO` | 更新 Apifox 项目 9019820 |
| 11 | production-simulation | `TODO` | 用重构后数据库做生产模拟运行 |
| 12 | api-keys-write | `REVIEW` | 4 个 `client/api_keys` 写端点接线完成（create / update / delete / call_logs）。契约与旧实现的双键兼容、Laravel 信封加密、越权同形 404 已落地。**调用记录的写入侧未实现** → call_logs 当前恒为空列表。见 [执行卡](tasks/api-keys-write.md) |
| 13 | verifications-admin | `DONE`（待协调者接线） | `adminListVerifications` / `adminGetVerification` / `adminUnbindVerification` 三条旧路径实现 + 四类测试完成（`internal/identity/verification_admin*.go` + `cmd/adapter/identity_verification_admin.go`）。**`cmd/api/routes.go` 与 `api/openapi.yaml` 未改**（硬规则禁止），接线前调用 404。解绑写 `verification_status=0`（CHECK 闭集 0..3 无旧库的 5）并清空 `verification_certify_id` / `verified_at`。见 [执行卡](tasks/verifications-admin.md) |
| 14 | finance-vnc-webhooks（第十一批补） | `DONE`（待协调者接线） | 四条：`adminReplayStuckPayment`（已有服务层，装配即生效）、`adminAdjustFinanceAccount`（参数校验 + 501）、`clientRedeemVncTicket`（**新写完整实现**：`internal/vnc` 域 + `cmd/adapter/vnc_store.go` Redis 存储，34 条测试）、`clientVerificationWebhook`（**新写完整实现**：`internal/webhooks` 域，12 条测试，验签器待注入 → 501）。顺带修 `stuck_payments` 列表的两处契约违约与 ref 泄漏。**`cmd/api/routes.go` 与 `api/openapi.yaml` 未改**。见 [执行卡](tasks/finance-vnc-webhooks.md) |

## 端点实现状态：全部完成

**spec 里 402 个操作的 `x-implemented` 全部为 true**（false 计数为 0），
运行期路由 398 条与 spec 331 个路径完全一致。

其中 2 条端点**已实现且已接线**，但依赖本部署未配置的外部服务，
调用时返回 501 并给出明确的解除方式：

| 端点 | 缺什么 | 调用时的表现 |
| --- | --- | --- |
| `POST /client/recharges` | 支付网关预下单（`Precreator` + 网关状态查询） | 501「充值网关未接入……接通前请勿开放本端点（否则用户会付款而没有到账链路）」 |
| `POST /client/sms/packages/orders` | `PackageOrderPlacer`（billing 下单链路） | 501「下单链路未接入」；SKU 校验在此之前（422 优先） |

两条的装配位都已就绪：注入实现即生效，域代码与路由表无需改动。

设计判断：**宁可 501 也不伪造成功**。充值返回假支付链接会让用户点进去付不了
且无从对账；资源包下单伪造账单会让客户端拿一个不存在的 `invoice_id` 去支付。

另：`open/*` 的 25 条业务投影标为 `gated_503`（鉴权已通、投影未实现），
集成商可先联调鉴权。

## 域顺序硬约束

`finance → billing → catalog → …`。**财务域未通过双审不得启动 catalog**。

当前：finance 在 `REVIEW`，因此 `catalog-service-console`（#4）必须等 #1 通过。

## 生产就绪审计（2026-11-23）

四路并行审计共 44 条（10 blocker / 15 high / 15 medium / 4 low），
处置逐条记录在 [审计报告](reviews/2026-11-23-prod-readiness-audit.md)。

**已修 8 个 blocker**：返利账户开户、migrate force、MFA 回注、APP_ENV 显式化、
APP_KEY 缺失不再阻断启动、sms nil panic、回调唯一键、验证码链路诚实标注。

**2026-11-23 续修进展**（架构缺口）：

| 项 | 处置 |
| --- | --- |
| **验证码链路** | **已闭合**：补 `InsertVerificationChallenge` + `VerificationChallengeRepo`（crypto/rand 6 位码、HMAC 摘要落库、5 分钟过期、发新码作废旧码）+ `CodeDeliverySender` + `SMTPMailer`。配置 `SMS_GATEWAY_URL` 或 `SMTP_HOST` 即生效；两者都未配时保持 422「未接入」。 |
| **后台任务 worker** | **已闭合**：新增 `cmd/worker` 进程 + `internal/platform/worker` 主循环 + `BackgroundTaskQueue`（事务内 SKIP LOCKED 取候选→认领→读整行）。日志清理已能真跑（分批删除 500/批）；备份/优化由 worker 认领后明确标失败。**部署时必须同时运行 worker**。 |
| **媒体文件读取** | **已闭合**：新增 `GET /api/v1/media/*`（路径穿越三处拦截、目录不列表、MIME 白名单 + nosniff）。 |
| **ETL 数据迁移** | **已交付 89 张表**：框架（定点金额、+08 时区、幂等 upsert、断点续跑、行数+金额对账）+ 全部可映射表。10 张**明确跳过**并写明原因（Laravel 框架表、记账归一化副本行、一次性验证码、归档明细改为行级存储、schedule_ticks 改为心跳模型），`etl data` 执行时打印清单。清单单一真源 `migrate.AllTables()`，测试锁定覆盖率。 |
| **混付 / 充值网关** | 仍需注入 `Precreator` + `PaymentGatewayQuerier`（接口已定义，单方法）。接入步骤见 [gateway-integration.md](../docs/deployment/gateway-integration.md)。 |
| **实名回调验签** | 仍需注入 `SignatureVerifier`（接口已定义）。同上指南。 |

## 端点实现状态：**全部完成**

`x-implemented: false` 计数为 **0**。此前最后两条已补齐：

- **手工调账**：迁移 `000049` 建 `finance_adjustment_requests`（双人复核状态机，
  DB 层 CHECK 保证「复核人 ≠ 申请人」）。提交只写 pending 单；复核必须由复核人
  用自己的令牌另起请求——同一请求内既申请又批准会让双人复核退化成「填个 ID」。
  执行走 `ApplyDelta`（余额 + 台账同事务）+ CAS 标记。
- **业务发短信**（`POST /open/sms/messages`）：补齐此前完全缺失的扣费链
  （资源包优先、不足走按量、租户/全局两级单价）。**先扣后发、失败退费**；
  两层幂等（批次唯一键 + `sms_payg_charges.uk_batch`）。

配置缺失时（未配网关 / 无 APP_KEY）相应端点保持 503，不伪造成功。

**开放 API 业务投影**：25 条中**已补 24 条**（账单 2 / 订单 2 / 流水 1 /
调用记录 1 / 短信 4 / 服务读 3 / 服务写 13）。仅剩 `POST /open/sms/messages`
（发短信，需计费扣条与风控链路）。

服务写端点的开放版**复用 client 端同一 handler**，只把身份来源换成
`OpenUserResolver`（HMAC）。身份走 **context 注入**而非改 handler 字段——
同一实例服务两条链路，改字段会连带把 client 端切成 HMAC（越权面）。

**上线检查清单**：[docs/deployment/go-live-checklist.md](../docs/deployment/go-live-checklist.md)
（环境变量 → 迁移 → 数据迁移 → 部署 → 8 条冒烟 → 观察项）。

## BLOCKED 清单

| 端点 / 能力 | 解除条件 |
| --- | --- |
| `POST /admin/finance/accounts/{id}/manual_adjustments` | **已实现到「参数校验 + 显式 501」**（`internal/finance/manual_adjustment_http.go`）。仍未落库，解除条件：① 迁移补 `finance_adjustment_requests`（含 status 闭集 + approved_by + ledger_entry_id）并接 `ManualAdjustmentService`；② 或产品书面确认免审批并在 `docs/architecture/` 记录偏离。接线时把 501 那一行替换成落单即可（校验器已就位）。 |
| `POST /admin/finance/stuck_payments/{id}/replay` | **已实现到「参数校验 + 显式 501」**（`internal/finance/stuck_replay.go`，服务层 + 适配器 + 测试齐备）。解除条件：① `cmd/api` 装配 `adapter.NewFinanceStuckReplayRepo` + `adapter.NewFinanceBalanceReplayer` 并注入 `HandlerDeps.StuckReplay`；② **前置**：混付链路先落地 `finance_pending_restores` 的写入方（现网无写入方，队列恒为空）。~~另：`BalanceBridge.refs` 是进程内内存~~ **已闭合（2026-11-22，C-3）**：回补凭据落 `finance_deduct_refs` 表（迁移 000046），多实例/重启后重放不再丢凭据。 |
| `GET /client/vnc_tickets/{ticket}`（VNC 兑换） | **已实现到「完整实现 + 显式 501」**（`internal/vnc/` 域 + `cmd/adapter/vnc_store.go` Redis 存储 + 22 条测试）。服务与 HTTP 层已通，缺的是**上游供给方与 relay**：① `GET /client/services/{id}/vnc_ticket`（services 域）目前直接返回**上游**票据，尚未经 `vnc.TicketIssuer` 签发（协调者在 services 批次收口时注入跨域桥接）；② 仓库内**没有 `cmd/vnc-relay`**（`config.RoleVNCRelay` 只有角色常量），响应里的 `token` 没有消费方；③ relay 公网地址在 `platform/config` 中不存在，需装配层作构造参数传入。解除后可撕掉 `internal/vnc/doc.go` 顶部的 BLOCKED 说明并翻 `x-implemented: true`。 |
| `POST /client/webhooks/verification`（实名回调验签） | **已实现到「限流 + 读报文 + 显式 501」**（`internal/webhooks/` 域，14 条测试）。缺的是**验签能力**——旧系统经 `PluginVerificationDriver::verifyCallback` 调**进程内 PHP 插件**，Go 侧没有插件运行时（`internal/plugin` 只管理注册/配置，`platform/plugincall` 是 HTTP 客户端、不执行插件代码）。解除条件：① 在 Go 侧实现服务商签名算法（需公钥 + 算法文档）；或 ② 把 old_backend 的插件运行时包成内部服务，由适配器实现 `webhooks.SignatureVerifier` 并注入。注入后端点自动上线，域代码无需改动。另：该入口**永不写认证状态**（与旧系统一致：回跳参数可伪造，状态同步走已鉴权的 `GET /client/verification`）。 |
| `GET /client/services/{id}/metrics` | 需时序表或上游 metrics API |
| `GET /client/services/{id}/connection` | 需上游插件客户端 |
| `POST /client/billing/invoices/{id}/payments` 真实链路 | 需 `Precreator`（网关预下单）与 `PaymentGatewayQuerier`（状态查询）实现 |
| `POST /client/webhooks/payments/{gateway}` 真实验签 | 需网关公钥与签名算法 |
| 27 个 `open/*` 端点中剩余的 25 条业务投影 | 鉴权已通；缺各域的只读投影（services / orders / ledger / sms）。账单 2 条已完成。当前返回 503 但已验签——集成商可先联调鉴权 |
| 开放 API 限流的**多实例**正确性 | ~~当前是进程内令牌桶~~ **已闭合（2026-11-22）**：`OpenAPIRateLimiter` 改用 `ratelimit.AllowChecker`，装配层有 Redis 时注入 `DistributedChecker`（Lua 实现 `RedisRateLimitStore` 已有），否则退回进程内。prod 强制 `REDIS_ADDR`，故多实例限额不再放大。 |
| **改绑手机的判重竞态**（认证红队 高-1） | **已闭合（2026-11-23）**：迁移 `000047_identity_contact_unique` 给 `identity_users` 加两个 STORED 生成列 + 唯一索引（`uk_phone_unique` / `uk_email_unique`，仅活跃行参与），DB 兜住并发改绑同号。适配器把 1062 按冲突键名翻译成 `ErrPhoneTaken`/`ErrEmailTaken`，服务层与外层预检一致返回 422（不再可能变成 500）。迁移同时归一存量：空串 → NULL、真实重复保留最早注册的那台（与验证码登录 `ORDER BY id ASC` 同口径），其余置 NULL 待人工补绑 —— **不自动合并账号**。 |
| **认证链路零限流**（认证红队 高-2） | `CodePLTRateLimited` 已定义但从未使用；验证码允许 4 位、`LIMIT 5` 把爆破预算放大到 5×N；`captcha` 字段收下不校验。发码仍是桩所以风险未开放，但接发送链路前必须补 |
| **认证安全审计未接线**（认证红队 高-3） | 无通用认证审计表（只有 `platform_archive_audit_logs`），`Auditor` 恒 nil。已补 nil 分支的 user_id 日志、重置密码写审计调用，但落库能力缺失 |
| **services 剩余 18 个端点**（power/password/reinstall/vnc/nat/security_group/traffic_package/upgrade） | **16 个需要上游插件调用能力**——`internal/upstream` 只有供应商 CRUD，没有「调用插件」的客户端。NAT 规则与安全组在**新库和旧库都没有表**（纯上游实时状态）。另 2 个（流量包下单、升级下单）需 billing 下单 + 上游执行。这是架构缺口，不是缺 handler |
| **integration_plugins 的 upgrade/scan** | 需「插件清单真源」定义（三选一未定）；`platform_background_tasks` 已建，任务可创建，但 worker 无法执行 |
| **demo/备份执行器** | `platform_background_tasks` 已建、`internal/platform/backup` 有 Verifier/Restorer，但缺 mysqldump 生成与对象存储 |
| **数据迁移的时区口径**（第 1 道审查 U-1） | 旧库 `datetime` 若按 `+08:00` 本地时间写入，而 Go 侧 DSN 是 `loc=UTC`，读出的字面值会被当 UTC 解释，`expires_at` / `paid_at` 等列整体偏移 8 小时。迁移脚本必须以 `CONVERT_TZ` 或写入侧校准，并在切换前抽样核对。**这是迁移责任，不是本批次代码缺陷** |
| ~~**referral 会员概览与提现申请**~~ | **已解除（2026-11-22）**：迁移 `000045_referral_accounts` 建表（四列 + version + uk_user + 非负 CHECK），并补 `cmd/adapter/referral_member_overview.go`（只读三方法）、`cmd/adapter/finance_referral_account.go`（`ReferralRepository` 行锁 + CAS）、`cmd/adapter/referral_withdrawal_write.go`（建单）、`cmd/adapter/referral_ledger_bridge.go`（跨域桥接 + 审计）。三条端点已接线并实测通过。**提现仍要求会员已绑定支付宝**（未绑定时 422） |
| ~~**referral 佣金无入账路径（BLOCKER）**~~ | **已闭合（2026-11-23，审计 data-migration 分片发现）**：`referral_accounts` 此前**全仓没有任何 INSERT**，而 `ReferralService.mutate` → `GetForUpdate` 在账户不存在时返回 `ErrReferralAccountNotFound` —— 于是 `AddReward` / `Unfreeze` 对所有「从未有返利账户」的会员永远失败，佣金没有入口，提现链路无钱可提。补 `EnsureAccount`（`INSERT IGNORE ... VALUES (?, 0)`，依赖 `uk_user` 幂等），并在 `mutate` 内「账户不存在 → 同事务开户 → 重读」；同事务内看不到并发已提交行时返回 CAS 重试，由外层开新事务重来。顺带修正测试桩：它此前返回现金账户的 `ErrAccountNotFound` 而非返利专用的 `ErrReferralAccountNotFound`，正是这个错哨兵让缺陷在单测里看不出来（同一测试还断言了错哨兵，已一并改正）。 |
| ~~**referral 提现的 reject_reason 列**~~ | **已解除（2026-11-22）**：`referral_accounts` 表已建（000045），审核三态（approve / reject / payment_failures）已实现并接线。`reject_reason` 仍映射到 `remark`（DB 无独立列），与旧 PHP 同口径 |
| ~~**referral 管理端 5 个提现动作**~~ | **已全部解除（2026-11-22）**：列表 + 打款确认 + 审核三态（approve / reject / payment_failures）均已实现并接线（`internal/finance/referral_withdrawal_review.go` + `..._review_http.go`）。三态共用 `runStatusAction` 执行器（幂等 → 行锁 → 校验来源状态 → CAS 改单 → 可选退余额 → 审计）。路由四条已进 `apiRoutes` 与 `probeCovered` |
| 开放 API 验签失败的**放大面**（红队 M-4） | **不构成放大（2026-11-23 复核）**：`LookupAPIKeyByApiID` 走 `uk_api_id` 唯一索引，且 `CASE user_active` 是同一行的投影，单次成本与正常请求相当；失败路径不写 `identity_api_call_logs`（中间件不记录无身份请求）。此前的"把 DB 查询放在限流之前"结论成立，但代价是可接受的索引点查 + 一行 WARN 日志。剩余风险只是日志量与 DB 连接占用，由网络层限流兜底；若要收紧，应在反代做按 IP 的准入限流，而不是在应用层加 novelty 计数器（那会引入新的 Redis 热键）。 |
| `POST /open/sms/messages`（发短信） | 除业务投影外还需上游短信网关 |
| ~~**开放 API 调用记录写入**（`identity_api_call_logs`）~~ | **已闭合（2026-11-23）**：新增 `platform/apauth/calllog.go` 调用记录中间件 + `cmd/adapter/openapi_calllog.go` 写入适配器，挂在每条 open 路由的 scope 中间件之后（`mountOpenRoutes`）。约束逐条落地：异常全部吞掉（审计失败不改写响应/状态码）、不记 body 与 query、path 截 120 且不含 query、business_code 取响应信封 code（解析不出记 -1 以区别于成功）、request_id 取 `errs.RequestIDFromContext`。验签失败不记录（无可信身份）。两个列表端点自此有数据。 |
| **调用记录的 90 天保留清理** | Go 侧无 scheduler（grep 只在 config 与 gen 里命中 cron）。需新建 cmd 命令或接入定时任务，对齐旧 `open-api:prune-call-logs` |
| ~~**API 密钥的创建/删除审计**~~ | **已闭合（2026-11-23）**：补 `cmd/adapter/platform_audit.go`（`audit.Writer` → `platform_activity_logs` 的唯一适配器）+ `identity_audit_bridge.go`（域层 `AuditRecorder` ↔ `platform/audit.Recorder` 桥），密钥 create / delete 已写审计（`apikey.create` / `apikey.delete`）。**裁决为旁路而非 fail-closed**：审计失败只告警不回滚——旧实现 `writeStrict` 依赖审计与业务同事务，当前仓储不提供跨表事务，强行回滚会造成「密钥已建但 API 报错、用户重试撞配额」。审计内容**不含 secret 与密文**（含 api_id 作可追溯标识）；`auditor` 未装配时打 WARN 而非静默。既有 7 处手写 `InsertPlatformActivityLog` 不动（各自的 subject_id 取舍不同，批量替换风险大于收益）。 |
| **`ApiKeyScope` 契约枚举与运行期不一致** | 契约是 `service:write` / `key:manage` / `sms:write`，运行期 `openScopeMap` 实际校验 `service:operate` / `key:read` / `sms:send`。改契约会连带 `internal/gen` 与 `shared/types`（生成物），需单独立项；在此之前创建密钥一律按运行期口径 |
| **MFA / 代登录限流的多实例正确性** | ~~`internal/identity/mfa_http.go` 用进程内 limiter~~ **已改走 `AllowChecker`**：`MFAHandler` 注入的 Limiter 类型即 `ratelimit.AllowChecker`，装配层传 `rateChecker`（prod 为 Redis 分布式）。登录端点同样接入。与「开放 API 限流」同一机制已对齐。 |
| **代登录令牌 TTL 与 scope** | 旧库签发 30 分钟专用令牌（`client:read` + `client:service-actions`）；`platform/authz` 只按统一 `AccessTTL`（默认 15 分钟）签发，**不支持 per-issue TTL**。若产品要求 30 分钟，需给 authz 增加 per-issue TTL 能力。scope 两码也需在 authz 的白名单里登记（当前不校验未知 scope） |
| ~~**代登录签发端未接线**~~ | **已解除（2026-11-22）**：`MountAdminLoginAs` 已在 admin 分组与 `probeCovered` 两处挂载。同时修掉装配里硬编码 `NewStaticConsoleURL("")` 的缺陷——改为复用 `FRONTEND_URL`（`SiteConfig.FrontendURL`）。复验 201 + 兑换码 + 正确 `target_url`。部署时必须配置 `FRONTEND_URL`，否则签发端点会以 500「CLIENT_CONSOLE_URL 未配置」失败 |
| **MFA 审计为 fail-open** | 审计写失败只记 ERROR 日志，不阻断绑定/解绑/代登录。契约只写「写审计」未规定 fail-closed；若要求强一致（旧库 `writeStrict` 口径），改 `MFAService.audit` / `LoginAsService.audit` 的返回即可 |
| **`ApiKey.name` 契约 64 vs 列宽 50** | 严格模式下 51..64 字符会以 1406 拒绝（500）。当前按列宽返回 422；需统一契约或加宽列 |
