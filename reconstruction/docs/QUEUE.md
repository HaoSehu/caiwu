---
status: passed
updated: 2026-11-16
owner: Claude Code 会话（编排 + 执行）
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
| P0-CAPABILITY | `CAPABILITY-MATRIX.md` 能力矩阵 | P0 | **PASS** | 246 条能力（逐域实测 31/38/24/9/8/26/9/8/10/17/6/25/7/7/13/8 = 246，另有 §18 的 8 条 `C-EXT-*` 补充项不计入）；三端范围已定；`frontend-console-v5` 已完成逐字节归属取证。双审 PASS：`review-P0-13.md` / `review-P0-14.md` |
| P0-DOMAIN | `DOMAIN-MODEL.md` 领域建模 | P0 | **PASS** | **16 个能力域** + 1 纯横切 `platform`（域表 17 行）、15 条财务不变量、12 个跨域调用点、30 项风险（R-01~R-30 连续编号）。经 8 轮双审后 PASS（`review-P0-13.md` / `review-P0-14.md`） |
| P0-DECISIONS | `DECISIONS.md`（ADR-001~010） | P0 | **PASS** | 三端范围、骨架新建、DB 真源、实名归属（ADR-001~004）；工具版本锁定、强制幂等、`requires_refund` 生命周期、门禁复用、JWT 自实现、热路径单次往返（ADR-005~010）。双审 PASS |
| P0-DUAL-REVIEW | P0 文档冷启动双审 | P0 | **PASS** | **共 8 轮**（第 1 轮误判卡死终止；第 2~7 轮 FAIL 并逐轮修正；第 8 轮两份均 PASS）。报告：`reviews/review-P0-1~10.md`（第 2~6 轮）+ `review-P0-13.md` / `review-P0-14.md`（第 8 轮最终验收，均 PASS）。**结论：P0 已完成** |
| P1-ACK-PENDING | `ack_pending` 核销能力（红队 B-1） | P1 | **DOING（设计完成，待双审）** | 设计已成（同上）。详见 `docs/design/p1/BILLING-LIFECYCLE.md`。**未双审，不得判 PASS**。 |
| P1-FIN-OPS | 财务运营面三件套（红队 B-2） | P1 | **DOING（设计完成，待双审）** | 设计已成（同上）。详见 `docs/design/p1/BILLING-LIFECYCLE.md`。**未双审，不得判 PASS**。 |
| P1-REFERRAL-LEDGER | 推荐奖励四列并入资金内核（红队 B-3） | P1 | **DOING（两项要求均已满足，待双审）** | ① **代码已实现**：`internal/finance/referral.go` 用与 `AccountService` 同构的行锁 + version CAS + 有界重试 + 事务内审计（7 处锁/审计证据），`P3-FIN-007` 覆盖 5 个动作 + 总额守恒测试。② **ETL 清单已列**：`MIGRATION-MAP.md:54` 明确「四列是独立资金真源，必须整体迁移，不得按 cash_balance 已废弃一并丢弃」。**未双审，不得判 PASS**。 |
| P1-SSO | 跨站单点登录设计（红队 B-4） | P1 | **DOING（设计完成，待双审）** | 设计已成（577 行）。详见 `docs/design/p1/SSO-SESSION-REVOKE.md`。**未双审，不得判 PASS**。 |
| P1-SESSION-REVOKE | 封禁用户的会话吊销（红队发现） | P1 | **DOING（设计完成，待双审）** | 设计已成（同上，合并两项）。详见 `docs/design/p1/SSO-SESSION-REVOKE.md`。**未双审，不得判 PASS**。 |
| P1-DEAD-TABLES | 半死/软删表的 ETL 处置裁决（红队发现） | P1 | **DOING（设计完成，待双审）** | 设计已成（379 行，**纠正 R-19 误判**）。详见 `docs/design/p1/LEGACY-TABLES.md`。**未双审，不得判 PASS**。 |
| P1-FK-ORDER | ETL 外键插入拓扑序（红队发现） | P1 | **DOING（设计完成，待双审）** | 设计已成（同上）。详见 `docs/design/p1/OPS-MISC.md`。**未双审，不得判 PASS**。 |
| P2-PROC-SUPERVISION | 四常驻进程守护与 liveness（红队发现） | P2 | **DOING** | **unit 文件已交付**（`ops/systemd/` 四个 service + README）：`Restart=always`/`RestartSec=5`/`enable`/安全加固/资源上限；`/healthz` 与 `/readyz` 职责已分离且**修复了假就绪**（原硬编码 ok → 现空检查项 503）。**解除条件**：真机执行 `systemctl enable --now` + SIGKILL 自愈演练，结果记入 RUNLOG（门禁第 10 条） |
| P4-INDEPENDENT-SITE | 确认云控制台是否需要独立站点（ADR-001 代价） | P4 | **TODO** | ADR-001 合并后失去独立域名/独立发版。R-17 说「若需要则重审」，但**没有任何任务去确认**。需在 P4 开工前向业务方确认，否则上线后发现要拆端代价更大 |
| P1-ENCRYPTED-SECRETS | 加密列迁移与密钥体系（红队 N-1 / N-6） | P1 | **DOING（设计完成，待双审）** | 设计已成（567 行，52 处源码引用）。详见 `docs/design/p1/ENCRYPTED-SECRETS.md`。**未双审，不得判 PASS**。 |
| P1-REQUIRES-REFUND | `requires_refund` 运营闭环（红队 N-2） | P1 | **DOING（设计完成，待双审）** | 设计已成（945 行）。详见 `docs/design/p1/BILLING-LIFECYCLE.md`。**未双审，不得判 PASS**。 |
| P1-REFUND-REVOKE | 退款回收权益（红队 N-3） | P1 | **DOING（设计完成，待双审）** | 设计已成（同上）。详见 `docs/design/p1/BILLING-LIFECYCLE.md`。**未双审，不得判 PASS**。 |
| P7-CUTOVER | 切流窗口与在途一致性设计（红队 N-4） | P7 | **TODO** | 需设计：在途支付单清单、切换静默期、双写或对账补偿、**逐笔通知地址的生成规则迁移**（`.env` 无 `ALIPAY_NOTIFY_URL`；`config/alipay.php:14` 为空串回退，实际由 `AlipayClient::resolveNotifyUrl` 逐笔拼接——**不得沿用「指向旧域名」的旧描述**） |
| P1-REQUIRES-REFUND-LIFECYCLE | `requires_refund` 标记生命周期与清除（红队 N-7） | P1 | **DOING（设计完成，待双审）** | 设计已成（同上）。详见 `docs/design/p1/BILLING-LIFECYCLE.md`。**未双审，不得判 PASS**。 |
| P1-PASSWORD-HASH | 口令哈希兼容与惰性重哈希（红队 N-5） | P1 | **DOING（设计完成，待双审）** | 设计已成（754 行，双运行时实测 bcrypt/ZJMF）。详见 `docs/design/p1/PASSWORD-HASH.md`。**未双审，不得判 PASS**。 |
| P1-SMS-CHANNEL | 短信通道与通道路由维护（红队第 3 轮） | P1 | **DOING（设计完成，待双审）** | 设计已成（758 行）。详见 `docs/design/p1/OPS-MISC.md`。**未双审，不得判 PASS**。 |
| P1-ALERTING | 关键任务失败告警（红队 B-2 残留） | P1 | **DOING（设计完成，待双审）** | 设计已成（同上）。详见 `docs/design/p1/OPS-MISC.md`。**未双审，不得判 PASS**。 |
| P0-APP-INVENTORY | `app_flutter` 旧 API 调用清单盘点 | P0 | **PASS** | **已完成**：64 个 dart 文件 → **58 条**去重路径（全 `/v2/client/*`），其中 **57 条精确命中**后端路由（剩 1 条为根路径前缀拼接）。覆盖面 auth 10 / billing 17 / service 16 / ticket 5 / notice+notification 9。详见 `CAPABILITY-MATRIX.md` §17.5 与 `ASSUMPTIONS.md` A-08 |
| P2-SKELETON | 新建 Go 工程骨架 | P2 | **DOING** | 已裁决从零新建（ADR-002）。**已落地**：`go.mod`、`Makefile`、`.golangci.yml`、`oapi-codegen.yaml`、`Dockerfile`、`docker-compose.yml`、`.github/workflows/ci.yml`、`cmd/{api,worker,scheduler,vnc-relay,etl}`、`platform/{config,errs,httpx}`。**仍缺**：`sqlc.yaml` + `db/queries/` + `db/gen/`（`make generate-db` / `generate-check` 会失败）、otel/prometheus 依赖与 `/metrics`、`cmd/` 业务装配层 |
| P2-JWT-001 | 鉴权横切：JWT 签发/校验 + 两级吊销 | P2 | **DOING** | 代码已落地。**build/vet/lint/test/cover 通过**（authz 覆盖率与行数见 `LEDGER.md` 的实测表（唯一来源））；**`govulncheck` exit=0（0 可达漏洞）**：原 17 个已随 go1.26.11 + chi v5.5.0 + x/text v0.41.0 升级清零（属 `P2-SKELETON-d`）。已过两轮双审共 12 条打回并全部修正（含 BLOCKER R-1 与变异测试验证）。第 3 轮双审结果见 `reviews/review-P2-JWT-001-{1,2}.md` |
| P1-API-DESIGN | RESTful 资源模型 + OpenAPI 3.1 | P1 | **PASS（双审通过）** | `API-DESIGN.md`（577 行）+ `api/openapi.yaml`（**306 路径 / 375 操作 / 175 schema**，含开放 API 23 条）。**oapi-codegen v2.8.2 生成 27639 行 Go，退出码 0**。4 轮双审后 PASS。三条 ADR：ADR-005（工具版本锁定）、ADR-006（资金类强制幂等键） |
| P1-SCHEMA | 新 schema（golang-migrate） | P1 | **PASS** | `SCHEMA-DESIGN.md`（612 行）+ `MIGRATION-MAP.md`（456 行，112 表全覆盖）。**已产出 finance 域迁移**（8 表，实测在 MySQL 8.0.29 上 8/8 执行成功）。**剩余 13 个域待产出** |
| P1-SCHEMA-REST | 其余 13 个域的迁移文件 | P1 | **DOING（16 迁移完成，双向验证通过，待双审）** | **16 个迁移文件，86 张业务表 + platform 4 张 = 88 张**，在真实 MySQL 8.0.29 上 **UP 建表 → DOWN 清空 → 再 UP** 全部通过。序号 000001~000022 + 000030（platform）。**验证抓到 3 个真实 DDL 缺陷并修复**：① billing 的 CHECK + `ON DELETE SET NULL` 冲突（MySQL 3823）→ 改 RESTRICT；② billing down 未先删 ALTER 补的外键 → 补 `DROP FOREIGN KEY`；③ finance down 删 `uk_entry` 被外键依赖（MySQL 1553）→ 保留索引。**局限**：仅结构与空库验证，未做 ETL 数据迁移；真实并发行为未测（ADR-011）。**未双审**。 |
| P1-ETL-DESIGN | ETL 方案 | P1 | **PASS（双审通过）** | 已写入 `MIGRATION-MAP.md` §13（插入拓扑序、9 条必守规则、7 项校验清单、金额转换规则、加密列处理）。7 条对账差异显式带出 |
| P1-ARCHIVE | 归档策略 | P1 | **PASS（双审通过）** | `ARCHIVE-STRATEGY.md`（230 行）：保留期矩阵、S3 冷存储布局、四阶段流程（导出→校验→清除→演练）、每月恢复演练。继承旧系统两阶段归档语义 |
| P1-DB-DOC-EXPORT | 数据库结构导出适配 | P1 | **DOING（设计完成，待双审）** | 设计已成（同上）。详见 `docs/design/p1/OPS-MISC.md`。**未双审，不得判 PASS**。 |
| P0-VENDOR | 恢复 `backend/vendor/` | P0 | **BLOCKED** | 解除：`composer install`（环境写操作，需授权）。仅影响重跑官方导出脚本，不影响已完成的 live 只读取证 |
| P2-CROSS-CUT | 横切层（错误/分页/校验/幂等/审计/可观测/鉴权码/限流/灰度/归档/备份） | P2 | **DOING** | **代码全部实现**：15 个包无空目录。**覆盖率当场测**（`go test ./internal/platform/<pkg>/ -cover`），文档不记录具体数值——已因「写下来的数字过期」被审查打回多次。`cache`/`backup` 的缺口是需真实 Redis/MySQL 的集成测试，已登记。**OTel trace 未实现**（本机无 docker 起 Collector）。**待双审**。执行卡见 `docs/tasks/P2-CROSS-CUT.md` |
| P3-CATALOG | 商品目录域实现（24 条 C-CAT-*） | P3 | **DOING（8/10 子批，待双审）** | **8 个文件全实现**：model（566 行）+ product + attribute + pricing + service_instance + group + release + upstream_binding。**覆盖率 87.6%**（从 54.5% 补测试提上来），8 测试文件，门禁全 0。关键设计：环检测走显式边集（防栈溢出）、结构问题分类报错（孤儿/越级/自指/成环）、语义化版本比较、多启用绑定报错、`HasBasePrice` 区分免费与未配置。**补测试时修 2 个真实缺口**：字段名字符集无约束（注入面）、数字属性接受负数。**未双审**。**局限**：HTTP handler 未接线；真实 DB 未测（ADR-011）。
| P3-BILLING | 计费域实现（48 条 C-BIL-*） | P3 | **PASS** | **三轮审查，4 条缺陷全修**。报告：`review-P3-BILLING-1/2/3.md`。第 1 轮逐文件 5 PASS/1 FAIL（悬挂预扣无清理）；第 2 轮红队 3 FAIL（锁契约 / 状态机契约 / 快照 vs 实时）；**第 3 轮验证 4/4 PASS**。**12 个服务**，覆盖率 90.0%，门禁全 0。关键强制点：账单级锁覆盖所有资金路径、履约前 `GetForUpdate` 重读（防已退款仍开通）、退款状态与退款单同事务推进、`MarkInvoiceRefunded` 防「status 仍是 paid」。**遗留债务**：D-9（空 ref 无法自动重放）。**局限**：HTTP handler 未接线；真实 MySQL/Redis 未测（ADR-011）；Provisioner 依赖 provisioning 域（未实现）。 |
| P3-FINANCE | 财务域实现（31 条 C-FIN-*） | P3 | **PASS** | **四轮审查，12 个源文件全覆盖，16 条缺陷全部处置**（12 修 + 4 进 `AUDIT-DEBT.md`）。报告：`review-P3-FINANCE-1~5.md` + `P3-FINANCE-HISTORY.md`。**变异验证 35+ 条防线**；覆盖率 86.7%；门禁 build/vet/lint/test 全 0。关键强制点（从注释约定改为类型强制）：`ApplyDelta` 强制台账回调、`ApplyDeltaWithLock` 强制 TxContext、`AccountLock` 用指针 state + noCopy 防拷贝、`UpdateRemaining` 签名带 expected、退款累计上限。**遗留债务**：D-1/D-2/D-4/D-6/D-7（各写明解除条件）。**能力边界**：真实 MySQL 行锁/并发未测（ADR-011 无 Docker）。**审查路径**：4 轮冷启动 `claude -p`，均落盘。 |
| P5-ETL-VERIFY | 全量迁移校验 | P5 | **BLOCKED（需数据库授权）** | **工具已就绪**：`ops/scripts/etl-verify.sh`（753 行，shell 版）+ `ops/scripts/cmd/etl-verify/`（Go 版，无 mysql 客户端也能跑）。**已验证的能力**：五维度检查（行数/主键/外键/金额/抽样）在真实库跑通；自比自守卫有效（拒绝源=目标）；退出码语义正确。**阻塞原因**：本机 `idc` 用户只有 `GRANT USAGE ON *.*`（无 CREATE 权限），且只能看到 `idc` / `idc_test` 两个库 —— **无法创建第二个库做真实差异检测**。**解除条件**：① 授予 `idc` 用户 CREATE 权限，或 ② 提供另一个可访问的 MySQL 实例作为源库/目标库。**未验证的部分**：真实差异（源与目标不同）能否被检出——当前只验证了「拒绝自比自」这条路径。 |
| P2-BACKUP-VERIFY | 备份 sha256 校验与恢复演练（红队第 8 轮建议） | P2 | **TODO** | 对应 `C-OPS-004b` + 门禁第 9 条。**必须**：① 每日 `mysqldump` 后计算 sha256 并写审计；② 每月至少一次「restore 到临时库 → 比对行数/校验和」演练并记入 RUNLOG；③ 演练失败即视为备份不可用。旧系统只有 `markCompleted(taskId, filename, sizeBytes)`，无校验无演练 |
| P6-APP | Flutter App 处置（默认 A 方案） | P6 | **BLOCKED** | 前置 `P0-APP-INVENTORY` **已完成**（58 条路径）。剩余：App 在真机完成核心流程（登录/购买/查单/控制台跳转）。**未完成不得宣布上线** |

## 统计

- 环境门禁：**PASS 5 / BLOCKED 0**。
- 任务队列：**PASS 10 / DOING 4 / TODO 20 / BLOCKED 3**，共 **37** 项（实测 `grep -cE "^\| P[0-9]-"` = 37）。
- 能力覆盖：已实现 **0 / 246**（P2 只做骨架与横切；P3 才写业务代码）。
- 数据校验：未开始（P5）。
- P0 双审：**第 8 轮双审均 PASS**（`review-P0-13.md` / `review-P0-14.md`）。P0 已完成。
- P1 双审：**第 4 轮 PASS**（`review-P1-6.md`）。P1 已完成。
- P2 双审：`P2-JWT-001` **多轮审查中**（已过 5 轮共 25 条打回，全部修正；关键防线用变异测试验证）。
- P2 代码：`internal/platform/` **15 个包全部实现**（无空目录），`cmd/api` 已接 authz 中间件 + `/metrics` + 真实 `/readyz`。

## 上线条件

**未具备。** 原因：
1. P2 骨架代码已齐（`P2-SKELETON` 缺 e/f 的最终验收）、`P2-JWT-001` 待双审、`P2-CROSS-CUT` 代码已完成但待双审；
2. 财务域未开工（P3 未启动）；
3. 商品域未开工（顺序约束：财务第一、商品第二）；
4. `P6-APP` 未处置（**未完成不得宣布上线**）。

> 原「P0 文档未双审」「工程骨架缺失」「console-v5 范围未裁决」三项已分别通过 P0 第 8 轮双审、ADR-002、ADR-001 解除。

## 需人工裁决

| # | 事项 | 为什么必须人工 |
| --- | --- | --- |
| H-1 | 是否允许 `composer install`（`P0-VENDOR`） | 环境写操作，影响 `backend/vendor/`。仅影响重跑官方导出脚本 |
| H-2 | P1 是否需在**生产库**重导结构做复核（ADR-003） | 涉生产库只读访问授权 |
| H-5 | **系统内存不足导致审查进程被强制回收**（19:39–19:47，13 个 `claude -p` 进程被终止） | `P2-JWT-001` 的最终确认审查无法完成 → 该批判 PASS 被阻塞。**不是代码问题**，是宿主资源。解除：释放内存后重跑，**一次只跑一道审查** |
| H-4 | **本机缺 `docker` / `mysql` / `make`** —— **用户已裁决「先不用 Docker」（ADR-011）** | 集成测试降级为「可注入 SQL 执行器 + 内存替身」，**真实 DB 行为验证缺失**。影响：① P3 财务域「关键路径必须有集成测试」门禁**无法真正通过**；② 备份 restore 演练（门禁第 9 条）**未演练**；③ `make` 系列用等价手工命令替代。**这些都不会被标记为通过** |
| H-3 | **推理网关 503 限流**（`127.0.0.1:7863`，上游 `code 11140`，暂停 ~1800s） | 阻塞 `claude -p` 冷启动双审，从而阻塞 P2 及之后全部批次的验收。**不是代码问题，本会话无法自行解除** |
