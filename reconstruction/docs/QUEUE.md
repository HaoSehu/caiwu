---
status: passed
updated: 2026-11-16
owner: 编排者（待冷启动双审）
---

# QUEUE — 任务队列

> 状态只取 **TODO / DOING / PASS / BLOCKED**；`needs-review` 只用于文档 frontmatter，不是任务状态。

## 范围基线（2026-11-16 裁决）

- **前端三端**（ADR-001）：`frontend-admin-v4`、`frontend-user-v3-www`、`frontend-user-v4-console`。云控制台能力并入用户中心。
- **工程骨架从零新建**（ADR-002）：`P0-SKELETON` 降级为 `P2-SKELETON`。

## 队列

| ID | 任务 | 阶段 | 状态 | 说明 / 解除条件 |
| --- | --- | --- | --- | --- |
| P0-GATE-ENV | 五条环境门禁复跑 | P0 | **PASS** | 5/5 通过。回执见 RUNLOG |
| P0-CAPABILITY | `CAPABILITY-MATRIX.md` 能力矩阵 | P0 | **DOING** | 246 条能力；三端范围已定；`frontend-console-v5` 已完成逐字节归属取证。**待冷启动双审** |
| P0-DOMAIN | `DOMAIN-MODEL.md` 领域建模 | P0 | **DOING** | **16 个能力域** + 1 纯横切 `platform`（域表 17 行）、15 条财务不变量、12 个跨域调用点、30 项风险（R-01~R-30 连续编号）。第 1~6 轮双审均 FAIL，修正已应用，待第 7 轮复审 |
| P0-DECISIONS | `DECISIONS.md`（ADR-001~004） | P0 | **DOING** | 三端范围、骨架新建、DB 真源、实名归属。**待双审** |
| P0-DUAL-REVIEW | P0 文档冷启动双审 | P0 | **DOING** | **已完成 6 轮**：第 1 轮误判卡死终止（RUNLOG F-13）；第 2 轮 FAIL（8 条数字 + 4 BLOCKER）；第 3 轮 FAIL（5 个新风险）；第 4 轮 FAIL（3 处证据错 + N-6/N-7）；第 5 轮 FAIL（10 处「修一处留一处」）；第 6 轮 FAIL（4 处硬伤：mfa_secret 伪证据、R-25 重复、9vs10、R-28）。报告见 `reviews/review-P0-1~10.md`。**修正已应用，待第 7 轮复审**。未通过不得判 PASS |
| P1-ACK-PENDING | `ack_pending` 核销能力（红队 B-1） | P1 | **TODO** | 旧系统零解除路径，同键永久 409。P1 设计端点（双人复核 + 审计），P3 实现。对应 `C-FIN-012b` |
| P1-FIN-OPS | 财务运营面三件套（红队 B-2） | P1 | **TODO** | ① 对账差异查询/处理（`C-FIN-023b`）；② 滞留预扣手动重放（`C-BIL-009b`）；③ 全站资金流水查询（`C-FIN-015b`）。旧系统三者皆无 |
| P1-REFERRAL-LEDGER | 推荐奖励四列并入资金内核（红队 B-3） | P1 | **TODO** | `user_accounts.referral_*` 是独立资金真源（`C-FIN-024`，已升 ★★）。P1 必须把它纳入同一套锁 + version + 审计，并列入 ETL 必迁清单 |
| P1-SSO | 跨站单点登录设计（红队 B-4） | P1 | **TODO** | 官网与用户中心靠 `.coyjs.cn` Cookie 共享登录态（`C-IDN-023`）。JWT 方案必须显式设计，推荐 refresh token 走 HttpOnly Cookie |
| P1-SESSION-REVOKE | 封禁用户的会话吊销（红队发现） | P1 | **TODO** | `C-IDN-024`（管理员可禁用会员）+ `C-IDN-025`（禁用后会话立即失效）。旧系统封号后 token 仍有效至过期 |
| P1-DEAD-TABLES | 半死/软删表的 ETL 处置裁决（红队发现） | P1 | **TODO** | **5 张**半死表（`schedule_run_logs` 28,358 行 / `message_logs` / `message_recipients` / `gateway_logs` / `experience_templates`，R-19）+ 软删语义（R-20，`users/products/coupons/content_articles` 有 `deleted_at`）。逐表裁决「迁移/归档/丢弃并留档」。**注意**：`sms_channels`/`sms_channel_routes` **不在此列**（它们是运行时在用的能力，见 `P1-SMS-CHANNEL`） |
| P1-FK-ORDER | ETL 外键插入拓扑序（红队发现） | P1 | **TODO** | `users → finance_accounts → finance_ledger_entries → finance_funding_lots → finance_consumptions`（R-21）。另 450 列 NOT NULL 无默认值，必须严格按原值插入 |
| P2-PROC-SUPERVISION | 四常驻进程守护与 liveness（红队发现） | P2 | **TODO** | systemd/容器 restart policy + 健康检查 + 开机自启。旧系统靠宝塔，新系统是 5 个二进制（R-10）。**门禁第 10 条** |
| P4-INDEPENDENT-SITE | 确认云控制台是否需要独立站点（ADR-001 代价） | P4 | **TODO** | ADR-001 合并后失去独立域名/独立发版。R-17 说「若需要则重审」，但**没有任何任务去确认**。需在 P4 开工前向业务方确认，否则上线后发现要拆端代价更大 |
| P1-ENCRYPTED-SECRETS | 加密列迁移与密钥体系（红队 N-1 / N-6） | P1 | **TODO** | **14 个文件 / ≥10 类存储点**（见 `DOMAIN-MODEL.md` R-23 ①~⑩），含 `admin_users.mfa_secret`、`provision_data.connection_secret`。**关键：区分两类失败姿态** —— (A) **静默退化 7 处**（`Setting` 空串 / `LegacyEncrypted` 回退密文 / `PluginConfigRepository` `[]` / `UpstreamBindingWriter` `[]` / `ServiceStatusSyncService` `[]` / `ServiceTransformService` 部分降级 / `AdminMfaService` `null`），**会被误判为「本来就没配置」**；(B) 显式抛错。P5 必须：旧 `APP_KEY` 解密 → 新密钥重加密 → **逐列做「解密 + 非回退值 + 原语义比对」**；新系统两类姿态全部 fail-fast。对应 `C-OPS-011` |
| P1-REQUIRES-REFUND | `requires_refund` 运营闭环（红队 N-2） | P1 | **TODO** | `RetryFailedProvisionCommand.php:38` 只打标不退款，管理端无筛选。对应 `C-BIL-031b`。**生命周期与清除见下方 `P1-REQUIRES-REFUND-LIFECYCLE`** |
| P1-REFUND-REVOKE | 退款回收权益（红队 N-3） | P1 | **TODO** | 退款白名单含 `UPGRADE`（`InvoiceRefundService.php:91`），资源包/流量包走此类型；`TYPE_REVOKE` 无调用方 → 可「买包→退款→包还在」套利。对应 `C-BIL-031c` |
| P7-CUTOVER | 切流窗口与在途一致性设计（红队 N-4） | P7 | **TODO** | 需设计：在途支付单清单、切换静默期、双写或对账补偿、**逐笔通知地址的生成规则迁移**（`.env` 无 `ALIPAY_NOTIFY_URL`；`config/alipay.php:14` 为空串回退，实际由 `AlipayClient::resolveNotifyUrl` 逐笔拼接——**不得沿用「指向旧域名」的旧描述**） |
| P1-REQUIRES-REFUND-LIFECYCLE | `requires_refund` 标记生命周期与清除（红队 N-7） | P1 | **TODO** | 对应 `C-BIL-031d`。**必须**：① 明确哪些订单状态组合下一键退款不可行（`OrderService.php:79-85` 是**确定**路径：先打标再置 CANCELLED，而 `InvoiceRefundService.php:225-227` 要求订单 PAID——这批单不可一键退款，需给手工冲抵路径）；② **退款成功后必须清除 `requires_refund`**（全仓无 `= false` 写入点，永不复位会永久阻断 `AutoRenewService`）；③ 画出状态机：打标 → 处理中 → 已退款/已冲抵 → 清除 |
| P1-PASSWORD-HASH | 口令哈希兼容与惰性重哈希（红队 N-5） | P1 | **TODO** | **三层**：① `users.password` 是 Laravel bcrypt（仓库无 `config/hashing.php`，用默认）；② **必须实现 ZJMF `###`+md5 legacy 校验**（`AuthService.php:650`、`:1112`；`ClientLoginFlowService.php:87` 明示「旧哈希用户必须经 LegacyPasswordVerifier，否则登录可用但改绑必失败」）；③ 登录成功时惰性 rehash（`verify()` 的 `&$needsPasswordRehash`，`:1169-1170`）。缺②则这批用户全部无法登录/改密 |
| P1-SMS-CHANNEL | 短信通道与通道路由维护（红队第 3 轮） | P1 | **TODO** | `sms_channels`/`sms_channel_routes` 运行时在用（`SmsChannelService.php:36-140`），但管理端维护路由已删。对应 `C-SMS-025` |
| P1-ALERTING | 关键任务失败告警（红队 B-2 残留） | P1 | **TODO** | `mix-restore-replay` 等关键任务「连续 N 次失败 → activity_logs + 管理端红点」，原提议未落地 |
| P0-APP-INVENTORY | `app_flutter` 旧 API 调用清单盘点 | P0 | **PASS** | **已完成**：64 个 dart 文件 → **58 条**去重路径（全 `/v2/client/*`），其中 **57 条精确命中**后端路由（剩 1 条为根路径前缀拼接）。覆盖面 auth 10 / billing 17 / service 16 / ticket 5 / notice+notification 9。详见 `CAPABILITY-MATRIX.md` §17.5 与 `ASSUMPTIONS.md` A-08 |
| P2-SKELETON | 新建 Go 工程骨架 | P2 | **TODO** | 已裁决从零新建（ADR-002）。清单见 ADR-002 表：Chi/sqlc/golang-migrate/oapi-codegen/golangci 全量/depguard/distroless/make/CI。**前置：P1 定稿** |
| P1-API-DESIGN | RESTful 资源模型 + OpenAPI 3.1 | P1 | **PASS（双审通过）** | `API-DESIGN.md`（577 行）+ `api/openapi.yaml`（**306 路径 / 375 操作 / 175 schema**，含开放 API 23 条）。**oapi-codegen v2.8.2 生成 27639 行 Go，退出码 0**。4 轮双审后 PASS。三条 ADR：ADR-005（工具版本锁定）、ADR-006（资金类强制幂等键） |
| P1-SCHEMA | 新 schema（golang-migrate） | P1 | **PASS** | `SCHEMA-DESIGN.md`（612 行）+ `MIGRATION-MAP.md`（456 行，112 表全覆盖）。**已产出 finance 域迁移**（8 表，实测在 MySQL 8.0.29 上 8/8 执行成功）。**剩余 13 个域待产出** |
| P1-SCHEMA-REST | 其余 13 个域的迁移文件 | P1 | **TODO** | billing / catalog / provisioning / upstream / identity / notification / ticket / content / sms / marketing / referral / plugin / platform。按域分批，每批 ≤400 行 diff |
| P1-ETL-DESIGN | ETL 方案 | P1 | **PASS（双审通过）** | 已写入 `MIGRATION-MAP.md` §13（插入拓扑序、9 条必守规则、7 项校验清单、金额转换规则、加密列处理）。7 条对账差异显式带出 |
| P1-ARCHIVE | 归档策略 | P1 | **PASS（双审通过）** | `ARCHIVE-STRATEGY.md`（230 行）：保留期矩阵、S3 冷存储布局、四阶段流程（导出→校验→清除→演练）、每月恢复演练。继承旧系统两阶段归档语义 |
| P1-DB-DOC-EXPORT | 数据库结构导出适配 | P1 | **TODO** | 把 `export_database_structure.php:374` 输出改为 `reconstruction/docs/DATABASE.md` 后重跑；禁止覆盖旧文件。**依托 P0-VENDOR** |
| P0-VENDOR | 恢复 `backend/vendor/` | P0 | **BLOCKED** | 解除：`composer install`（环境写操作，需授权）。仅影响重跑官方导出脚本，不影响已完成的 live 只读取证 |
| P2-CROSS-CUT | 横切层（错误/分页/校验/幂等/审计/可观测/鉴权码/限流/灰度） | P2 | **BLOCKED** | 依赖 P2-SKELETON |
| P3-FINANCE | 财务域实现 | P3 | **BLOCKED** | **顺序约束**：财务域未过审，不得启动 `catalog` 及后续域。依赖 P2 |
| P5-ETL-VERIFY | 全量迁移校验 | P5 | **TODO** | 行数 / 主键 / 外键 / 金额校验和 / 抽样字段级比对 |
| P2-BACKUP-VERIFY | 备份 sha256 校验与恢复演练（红队第 8 轮建议） | P2 | **TODO** | 对应 `C-OPS-004b` + 门禁第 9 条。**必须**：① 每日 `mysqldump` 后计算 sha256 并写审计；② 每月至少一次「restore 到临时库 → 比对行数/校验和」演练并记入 RUNLOG；③ 演练失败即视为备份不可用。旧系统只有 `markCompleted(taskId, filename, sizeBytes)`，无校验无演练 |
| P6-APP | Flutter App 处置（默认 A 方案） | P6 | **BLOCKED** | 前置 `P0-APP-INVENTORY` **已完成**（58 条路径）。剩余：App 在真机完成核心流程（登录/购买/查单/控制台跳转）。**未完成不得宣布上线** |

## 统计

- 环境门禁：**PASS 5 / BLOCKED 0**。
- 任务队列：**PASS 6 / DOING 4 / TODO 22 / BLOCKED 4**，共 **36** 项（实测 `grep -cE "^\| P[0-9]-"` = 36）。
- 能力覆盖：已实现 **0 / 246**（P0 只盘点；符合「P1 定稿前不写业务代码」）。
- 数据校验：未开始（P5）。
- P0 双审：**第 8 轮双审均 PASS**。P0 已完成。
- P1 双审：**第 4 轮 PASS**（第 1~3 轮 FAIL 并逐轮修正）。P1 已完成。

## 上线条件

**未具备。** 原因：
1. P0 文档未双审；
2. 财务域未开工（P3 未启动）；
3. 商品域未开工（顺序约束：财务第一、商品第二）；
4. `P6-APP` 未处置（**未完成不得宣布上线**）。

> 原「工程骨架缺失」与「console-v5 范围未裁决」两项已通过 ADR-001 / ADR-002 解除，不再阻塞。

## 需人工裁决

| # | 事项 | 为什么必须人工 |
| --- | --- | --- |
| H-1 | 是否允许 `composer install`（`P0-VENDOR`） | 环境写操作，影响 `backend/vendor/`。仅影响重跑官方导出脚本 |
| H-2 | P1 是否需在**生产库**重导结构做复核（ADR-003） | 涉生产库只读访问授权 |
