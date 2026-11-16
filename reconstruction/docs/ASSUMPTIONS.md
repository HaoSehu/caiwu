---
status: passed
updated: 2026-11-16
owner: 编排者（待冷启动双审）
---

# ASSUMPTIONS — 自主拍板的假设

> 按《〇节》要求：技术选型按《第二节决策表》取值；业务规则有旧系统证据时以证据为准，无证据时取最保守且可回滚方案。两类均登记于此。
> 每条含：假设、依据、若不成立的影响面、可回滚性。

---

## A-01 `frontend-console-v5` 的处置 —— **已裁决：不重建（三端范围）**

**裁决（2026-11-16，用户明确指令）**：重构范围为 **三端**，不恢复 `frontend-console-v5`，也不新建替代端。

**裁决依据（编排者补充的取证，证明这不是能力裁剪）**：

逐字节比对 `console-v5/src`（71 文件）与 `frontend-user-v4-console/src`：

| 结果 | 数量 | 说明 |
| --- | --- | --- |
| 字节完全一致 | **29** | 9 个 dialog、5 个 tab、`ConsoleWorkbench`/`ConsoleSidebar`/`ConsoleHeader`/`ConsoleBreadcrumb`/`ConsoleAlerts`/`ConsoleDialogs`、`registry.ts`、`DiceIcon.ts`、`InfoCell.ts`、`useConsoleMonitor.ts`、`useDeviceLayout.ts` 等 |
| 存在但为演进版本 | **37** | `pages/instances/index.vue`→`client/services/index.vue`、`console/entry.vue`→`service-console/entry.vue`、`console/compute`→`service-console/compute`、`console/nat`→`service-console/nat` 等 |
| 确实不存在 | **5** | 逐个定性见下 |

**5 个缺失文件的定性**：

| 文件 | 定性 | 是否能力损失 |
| --- | --- | --- |
| `api/console.ts`（44 行） | 只封装 `GET /v2/client/console/registry`，**该后端端点已删除**（`grep -rn "console/registry\|ConsoleRegistry" routes/ app/` 零命中） | **否** — 已由 `GET /services/grouped-overview` + `allowed_actions` 替代 |
| `config/product.ts`（10 行） | `CONSOLE_PRODUCT_TYPE='cloud_server'`，用于独立前端按产品类型静态隔离 | **是（唯一真实差异）** — 三端合并后不再有「专属于云服务器的独立前端」。属**交互形态变化**，非业务能力丢失：同一用户中心的 `client/services` + `service-console` 提供同等能力 |
| `layout/AppLayout.vue`（12 行） | 套 `console-kit` 的 `ConsoleShell` | **否** — 用户中心已有自身外壳 |
| `shell/NotFound.vue`（32 行） | 404 | **否** — 用户中心有 `result/404/index.vue` |
| `utils/userCenter.ts`（39 行） | 跨 SPA 跳转（`VITE_USER_CENTER_SITE_URL`） | **否** — 合并后同属一个 SPA，跳转不再必要 |

**其它证据**：
- VNC 解码器整体迁移：`console-v5/public/core/`（**42 文件**）→ `user-v4-console/public/vnc/core/`（42/42 逐字节一致；两侧 `public/vnc` 57 文件路径集合相同，`public/vendor/pako` 亦已迁入）。注：115 是整个 `console-v5/public/` 的文件总数，不是 core 子目录。
- VNC 逻辑：`useConsoleVnc.ts` 在 user-v4 中存在。
- E2E：console-v5 的 `service-console`(4) + `vnc-console`(8) + `vnc-viewer`(5) = **17 个用例名与 user-v4 逐条完全一致**。

**裁决带来的必改项（P1 必须落 `DECISIONS.md`）**：
1. 门禁第 6 条「四个前端 build 通过」→ **三端**；
2. 《终止判据》第 4 条「四个前端 build 通过」→ **三端**；
3. 根 `package.json` 的 `build:console-v5` 脚本、`docs/ARCHITECTURE.md:137-160`、`docs/FRONTEND.md:16,161-236` 中关于该端的描述属旧目录只读范围，本次不改，但新系统文档不得再出现「四端」。

**残余风险（须记录，不隐瞒）**：
- 原 console-v5 是**独立部署站点**（`console-server.example.com` → `frontend-console-v5/dist`，见 `docs/参考资料/运维/前端Nginx伪静态配置.md:15,97`），合并后云服务器控制台与用户中心同站部署。若业务上要求「控制台独立域名/独立发版」，三端方案无法满足 —— 该需求本次未被提出，按最保守方案处理。
- `C-SVC-*` 12 条能力一条不减，能力矩阵 §10 无需修改。

**可回滚性**：高。若日后需要恢复独立控制台，源码仍在 `eeb397b1`，且用户中心的 `service-console` 模块已可复用为模板。

---

## A-04 工程骨架 —— **已裁决：新建**

**裁决（2026-11-16，用户明确指令）**：从零新建 `reconstruction/` 工程骨架，不再等待并不存在的「已就绪骨架」。

**依据（实测）**：
- `README.md`、`docs/ENGINEERING.md`、`Makefile`、`go.mod`、`.golangci.yml`、`sqlc.yaml`、`oapi-codegen.yaml`、`Dockerfile`、`docker-compose.yml`、`.github/workflows/ci.yml` —— 逐个 `Test-Path` 全为 `False`。
- 全盘递归搜索零命中；`git ls-files reconstruction` 为空；`git log --all --diff-filter=A` 亦无。

**与文档冲突及处置**：《重构任务文档.md:142》称骨架「必须复用并按需扩展，不得另建一套」。该前提不成立，**该句在新系统语境下失效**；新建骨架时须严格对照《第二节决策表》与《第一节 企业级工程约束》，逐项落实（Chi、sqlc、golang-migrate、oapi-codegen、golangci 全量 linter、多阶段 distroless 镜像、`make` 统一入口、CI 断言生成物无 diff）。

**若不成立的影响面**：若外部确实存在一份骨架（另一台机器/私有分支），新建会与之分叉。**缓解**：新建后若发现外部骨架，按「以新建为准 + 差异合并」处理，不做回滚。

**执行时机**：属 **P2** 范围，P0 不建。`QUEUE.md` 的 `P0-SKELETON` 降级为 `P2-SKELETON`。

**可回滚性**：高（新建 ≠ 破坏）。

## A-02 数据库结构真源口径 —— 采用 live 库实测值

**假设**：P0/P1 的数据库结构基线取 **live 库 `idc` 实测：112 表 / 1544 列 / 508 索引 / 114 外键 / 0 CHECK**，而非 `docs/DATABASE.md` 记载的 111/1536/505/114/0。

**依据**：
- live 实测（只读 `information_schema` 查询，MySQL 8.0.29，`APP_ENV=local`）。
- `docs/DATABASE.md` 文件头记录生成时间 `2026-11-15 12:47:49`，表数量 `111`、字段 `1536`、索引 `505`。
- 逐表 diff：live 比文档多且仅多 **`sms_signature_blacklists`**。
- 该表建表迁移 `database/migrations/2026_11_15_000003_create_sms_signature_blacklists.php`，与文档同日但在其后。
- 结论：**文档过期，不是采样误差**。

**为何不直接重跑官方脚本**：`backend/scripts/export_database_structure.php:374` 硬编码 `$target = dirname($basePath).'/docs/DATABASE.md'`，运行会覆盖旧 `docs/DATABASE.md`，违反「旧目录只读」硬约定。

**若不成立的影响面**：若生产库结构与 local 库不同，则 P1 的 `MIGRATION-MAP.md` 基线错误。**缓解**：P1 必须在指向生产库的环境下重跑一次导出并 diff；本假设只对 local 有效。

**可回滚性**：高（口径声明，不改数据）。

---

## A-03 环境门禁第 3 条的判定口径

**假设**：第 3 条「`claude -p "只回答：当前模型标识、当前工作目录"`」判 PASS，依据是 `modelUsage` 证明请求实际路由到 `cn:deepseek-v4.1-flash[1m]`（`contextWindow=1000000`），而不是要求模型自报文字与配置键逐字相同。

**依据**：
- 实测 `modelUsage` 键 = `cn:deepseek-v4.1-flash[1m]`，`contextWindow=1000000`，`provider=firstParty`，`is_error=false`。
- 模型自报 `Claude Fable 5（claude-fable-5）`；`thinkingTokens=0`。

**不成立的影响面**：若门禁本意是「必须自报 DeepSeek」，则第 3 条应判 FAIL，据此应停止执行类动作。但《〇节》该条只写「只回答：当前模型标识、当前工作目录」，未规定必须与配置键一致；且经本地网关转发时自报文字本就不可能作为供应商证据。

**已知局限（必须显式声明）**：本次 probe 是一句话问答，`thinkingTokens=0` 属正常，**不能**外推为「xhigh 在长任务上生效」。真实的思考程度生效性，需在 P2 第一个执行类任务包中通过命令回执（耗时、token 消耗、输出质量）侧面验证。

**可回滚性**：高。

---

## A-05 能力矩阵的粒度与计数口径

**假设**：
- 能力 = 「用户可感知的一件事」，不是接口数。同一资源的 CRUD 合并为一条，但状态机不同的操作拆开（如签名「提交」「审核」「驳回」「下线」各算能力的一部分，整体记为一条「签名管理」）。
- 能力条目 246 条是**编排者的判断结果**，不是可从代码机械导出的数字。

**依据**：路由 607 条、Service 341 个、权限码 80 个；若按路由计会得到 607 条「能力」，失去业务语义。

**局限**：粒度含主观判断，不同人可能得出 180～260 条。**已做交叉校验**：每条能力至少映射到 1 条路由或权限码或 Service；高风险域（finance/billing/sms/plugin/identity）逐条对应到具体不变量或状态机。

**可回滚性**：中（需重做分类，但不影响事实）。

---

## A-06 实名认证与验证码的域归属

**假设**：`verification`（实名）与 `captcha`（人机验证）**不**新开第 17 个限界上下文，建议 P1 并入 `identity`；当前在能力矩阵中作为 §18 补充项登记，**不计入 16 个能力域统计**（口径见 `DOMAIN-MODEL.md` §1：16 个有业务能力的域 + 1 个纯横切 `platform`）。

**依据**：
- `app/Services/Verification/` 只有 1 个管理类 + 2 个契约接口 + Data 目录（`VerificationDriverManager.php`、`Contracts/VerificationDriver.php`）。
- `plugins/captcha/*` 2 个插件，能力为 `config/verify/script`。
- 二者都服务于「证明你是谁」这一 identity 目标，且都与 `users` 表强关联（`verification_histories`、`users.customer_type`）。
- 《第一节》域清单未列 `verification`。

**若不成立的影响面**：若实名需要独立的收费、审核、回调、状态机（它确实有 `verification_fee` 台账事件与 `ProvidesVerificationFeeConfig`），可能值得独立成域。**折中方案**：作为 `identity` 的子聚合 `Verification`，收费动作通过 `api.go` 调用 `finance`。

**可回滚性**：中（影响包结构，但 P0 未落代码）。

---

## A-07 旧系统事件目录的不完整性

**假设**：`DOMAIN-MODEL.md` §4 的领域事件清单是**从调用点反推**的草案，不是旧系统的权威目录。

**依据**：
- 旧系统只有 `app/Events/InvoicePaid.php` 一个显式领域事件类。
- 其余事件通过 `event()` 调用、Job 派发、队列消息、调度 Hook 表达，无统一类型目录。
- `app/Listeners/` 只有 2 个监听器。

**若不成立的影响面**：若漏掉关键事件（如支付回调、履约完成），新系统 Outbox 设计会不完整。**缓解**：P1 必须从「所有 `event(`/`dispatch(`/`Job::dispatch` 调用点」穷举一遍再定稿，并由红队审查交叉验证。

**可回滚性**：高（P1 会重做）。

---

## A-08 `app_flutter` 的 API 调用清单 —— **已完成盘点（原「未取证」已撤销）**

**更新（2026-11-16）**：已完成盘点，原「未取证」结论作废。实测：58 条去重 API 路径（全部 `/v2/client/*`），57 条精确命中后端路由表（剩 1 条为根路径 `/v2/client` 前缀拼接）。覆盖面：auth 10 / billing 17 / service 16 / ticket 5 / notice+notification 9。详见 `CAPABILITY-MATRIX.md` §17.5。

**原假设内容（保留以备追溯）**：P0 曾决定不逐个解析 64 个 `.dart` 文件，把该盘点推给 P6。后因能力矩阵需要「覆盖全部线上功能」而被提前完成。

**对 P1 的约束（已生效）**：`/api/v1/client/*` 必须覆盖上述 57 个端点，否则 App 无法按 A 方案适配。

**仍属 P6 的部分**：App 在真机上的核心流程验证（登录、购买、查单、控制台跳转）未做。

**可回滚性**：高。

---

## A-09 索引计数的口径

**假设**：`508` 索引 = `COUNT(DISTINCT TABLE_NAME, INDEX_NAME)`；若按 `information_schema.STATISTICS` 行数计为 `808`。

**依据**：`docs/DATABASE.md` 记载 505，live 去重计数 508（差 3，与新增表 `sms_signature_blacklists` 的索引数吻合）。行数计 808 会因复合索引多列而放大，与文档口径不可比。

**若不成立的影响面**：P1 若用行数计口径，会与文档差异巨大，造成误判。

**可回滚性**：高。

---

## A-10 调度任务数的口径

**假设**：「19 个核心定时任务」仅指 `CoreScheduledTaskProvider::tasks()` 返回的条目；不含 4 个旧 Hook、不含插件任务、不含 `routes/console.php` 里 7 条 `Schedule::command`（后者是驱动入口，不是业务任务）。

**依据**：
- `CoreScheduledTaskProvider.php` 中 `key:` 出现 19 次。
- `LegacyScheduleHookTaskProvider.php` 4 条。
- `routes/console.php` 7 条 `Schedule::command`（含 heartbeat/liveness/queue-drain 三个基础设施命令）。

**若不成立的影响面**：P2 的 scheduler 若只实现 7 条命令，会丢掉 19 个业务任务。

**可回滚性**：高。

---

## 汇总表

| ID | 主题 | 类型 | 状态 | 需人工裁决 |
| --- | --- | --- | --- | --- |
| A-01 | `frontend-console-v5` 处置 | **已裁决** | **不重建，三端范围**（2026-11-16 用户指令） | 否 |
| A-02 | 数据库结构真源口径 | 技术假设 | 生效 | 否（但 P1 需在生产库复核） |
| A-03 | 第 3 条门禁判定口径 | 判定口径 | 生效 | 否（已在 LEDGER 说明差异） |
| A-04 | 工程骨架 | **已裁决** | **从零新建**（2026-11-16 用户指令），归 P2 | 否 |
| A-05 | 能力粒度与计数 | 方法论 | 生效 | 否 |
| A-06 | 实名/验证码域归属 | 建模假设 | 生效 | 否（P1 可调整） |
| A-07 | 事件目录不完整 | 建模假设 | 生效 | 否（P1 重做） |
| A-08 | `app_flutter` API 盘点 | 范围假设 | **已完成**（58 条路径已盘点，见 §17.5） | 否（P6 仅剩真机验证） |
| A-09 | 索引计数口径 | 技术假设 | 生效 | 否 |
| A-10 | 调度任务数口径 | 技术假设 | 生效 | 否 |

**裁决后仍待人工的项**：仅剩 A-02 的「P1 需在生产库复核结构」与 `QUEUE.md` 中 `P0-VENDOR` 任务的 `composer install` 环境授权。
