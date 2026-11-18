---
status: draft-for-review
updated: 2026-11-17
owner: P1-DEAD-TABLES 独立设计者（工作流子会话）
phase: P1
inputs: DOMAIN-MODEL R-19/R-20、QUEUE P1-DEAD-TABLES、MIGRATION-MAP §2/§3/§5/§7/§11/§15、ARCHIVE-STRATEGY
---

# LEGACY-TABLES — 5 张半死表 + 软删语义的 ETL 裁决

> 本文只裁决 **数据去向**，不写迁移脚本、不改 QUEUE/RUNLOG/LEDGER/STATE、不改 000001/000002 迁移。
> 所有结论来自 `backend/` 源码与旧库只读取证；每条形带 `文件:行`。

---

## 0. 结论摘要

| 旧表 | 行数（取证快照） | 真实状态 | 裁决 |
| --- | ---: | --- | --- |
| `schedule_run_logs` | 28,179（docs 28,358） | **已停写、仍在读**（唯一真半死） | **ARCHIVE 全量归档 → 不留在线表**（DROP-WITH-LOG） |
| `message_logs` | 468（docs 394） | **活跃写 + 活跃读**（误标为半死） | **MIGRATE** → `notification_message_logs` |
| `message_recipients` | 97（docs 48） | **活跃写 + 活跃读**；`read_at` 死列（0 行有值） | **MIGRATE 行** → `notification_message_recipients`，**丢列** `read_at` |
| `gateway_logs` | 44（docs 42） | **活跃写 + 活跃读**（支付证据；误标为半死） | **MIGRATE** → `billing_gateway_logs` + 明细文件随迁 |
| `experience_templates` | 5 | **运行时注册表**（误标为半死） | **MIGRATE + 播种** → `catalog_experience_templates` |

**关键更正**：R-19 把「半死」定义为「已停写但仍在读」，实际只有 `schedule_run_logs` 符合。另外 4 张都在**当前写入路径上**（见 §2），若按「半死 → 只归档不建表」处理，新系统会直接丢功能。

**R-20 结论**：4 张软删表全部**迁移并保留 `deleted_at`**，但**放弃旧系统的「删除时改写唯一键」实现**，改用生成列 + 复合唯一键表达「活行唯一 / 删除行不占用键值」，原值零改写（§4）。

---

## 1. 取证方法与证据边界

### 1.1 取证手段

| 手段 | 说明 |
| --- | --- |
| 源码 grep/Read | `backend/app`、`backend/plugins`、`backend/routes`、`backend/config`、`backend/database` |
| 旧库只读 SQL | `PDO` 直连 `.env` 的 `DB_HOST/DB_PORT/DB_DATABASE`，只跑 `SELECT`/`information_schema` |
| 不写生产 | 未对生产库/生产 DNS/真实支付通道执行任何写操作；本机库仅读 |

### 1.2 证据时间戳与限制（必读）

- 行数于 **2026-11-17 00:44–00:52** 对当时 live 的 `idc` 库采集。
- **2026-11-17 00:57 起，本机 `idc` 已被并行批次重建为只有 8 张 `finance_*` 表**（`information_schema.tables` 实测 8 行，CREATE_TIME = 2026-11-17 00:57:56）。因此后续无法复跑同一批 SQL，本文行数属「快照值」，**P5 ETL 必须在切库前重新 COUNT 并以当时值为准**。
- `docs/DATABASE.md`（生成于 2026-11-15 12:47）与快照存在差异：`message_logs` 394→468、`message_recipients` 48→97、`gateway_logs` 42→44、`schedule_run_logs` 28,358→28,179。差异来自 2026-11-10 归档 purge 与 11-11 之后的正常写入。**核对口径：以 ETL 执行时的 `COUNT(*)` + 归档账本为准，不以任何文档数字为准。**
- 本次未改写任何旧代码或旧文档。

---

## 2. 逐表取证

### 2.1 `schedule_run_logs` — 已停写，仍在读

**写入方：0 处（已停写，实证）**

| 证据 | 结论 |
| --- | --- |
| `app/Services/System/ScheduleRunLogService.php:53`「V9-02 收敛（2026-10-10）：schedule_run_logs 已停写」 | 成功路径不再写 |
| `app/Services/System/ScheduleRunLogService.php:102`「失败路径同样只落审计镜像，不再写 schedule_run_logs」 | 失败路径也不写 |
| 全仓只有 `ScheduleRunLog::query()` 读调用，无 `ScheduleRunLog::create`/`insert`（grep `ScheduleRunLog::` 命中 8 处，全部为 query） | **零写入方** |
| 实库 `max(created_at)` = **2026-11-06 02:15:30**，而 `activity_logs(module=cron)` 的 `max(created_at)` = 2026-11-15 16:47:02 | 停写边界与冻结边界一致 |

**读取方（5 处，全部是「历史展示 / 回退查询」）**

| 读取方 | 位置 | 用途 |
| --- | --- | --- |
| `ScheduleRunLogService::getScheduleStatus()` | `:315` | 管理端「调度执行日志」分页（`AdminLogV2QueryService.php:133`、`:160` 调用） |
| `AdminLogService` 冻结边界 | `:1030`、`:1034`、`:1111`、`:1169` | 以「最后一条存量行 +60s」切分 run_logs 与 cron 镜像，避免同一次执行重复展示 |
| `ScheduleTaskService::recentLogs()` | `:304`–`:315` | 台账为空时回退旧表 |
| `ScheduleTaskService::latestLegacyLogsForTasks()` | `:391`–`:410` | 任务卡片「最近一次运行」回退 |
| `HandlesAdminLogCleanup` | `:41`（计数）、`:137`（清理目标） | 日志中心概览/清理 |
| `DatabaseStatusService` | `:52` | 库状态页表清单 |

**归档现状**：`config/log_archive.php:39` 已纳入白名单；`archive_audit_logs` 已记录 **87 个批次、累计 203,778 行**，例如批次 `22c0fe2a-…`（2026-11-10 02:31）单批 53,330 行、checksum `14c26a31…`。说明该表长期按 30 天在线 + 归档滚动清退。

**数据形态**：28,179 行全为 `status=success`、`error_msg` 全 NULL、`summary` 全非 NULL；`task_name` 20 种，前 8 种各 2,494 行（每分钟级心跳任务）。信息量已被 `activity_logs(module=cron)` 镜像 **28,179 行同窗口覆盖**（按日对比一致），镜像另含 1,157 行停写后的新执行。

**裁决**：唯一真半死表。**ARCHIVE（一次性全量）→ 新系统不留在线表**。理由：① 零写入方；② 在线读取全部可由 `platform.audit_logs(module=cron)` + `automation.task_runs` 替代；③ 保留一张只读死表会让「哪张才是任务日志真源」永久歧义（旧系统已为此写了 60 秒冻结边界这种补偿逻辑，`AdminLogService.php:971-979`）。

### 2.2 `message_logs` — 活跃写入的审计真源

**写入方（3 条链路，全部在调用栈上）**

| 写入方 | 位置 | 触发 |
| --- | --- | --- |
| `MessageDispatcher::writeAuditLog()` | `:472` → `MessageLog::create` `:509`（唯一键冲突时 `:499` 先 UPDATE） | 同步发送（计费自动化、工单通知、管理员通知） |
| `NotificationService::createEmailLog()` | `:549` → `:574` | 邮件队列任务（含 `delivery_key` 归并重试） |
| `SmsService::createSmsLog()` | `:397` → `:407` | 短信验证码 / 通知 |

**读取方**

| 读取方 | 位置 | 用途 |
| --- | --- | --- |
| `AdminLogService::buildSmsLogQuery/buildEmailLogQuery/buildNotificationSummaryQuery` | `:759`、`:797`、`:834` | 管理端「短信日志 / 邮件日志」列表与汇总 |
| `AdminLogV2QueryService::notificationDetail()` | `:172`–`:206` | 日志详情（`source=message_logs`） |
| `AdminLogV2QueryService::CHANNELS` | `:28-38`（含 `sms`、`email`） | 统一日志中心通道 |
| `routes/v2-admin.php:348-350` → `LogController` | — | `/admin/logs/{channel}` |
| `routes/v2-admin.php:148-149` → `UserController::smsLogs/emailLogs` | — | 会员详情页日志 |
| `HandlesAdminLogCleanup` | `:36`、`:123`、`:127`、`:176` | 清理（父表） |
| 归档 | `config/log_archive.php:36`；账本 87 批 / 2,474 行 | 6 个月在线 + 3 年归档（`ARCHIVE-STRATEGY.md:60`） |

**数据形态**：`email` 437 行 / `sms` 31 行；`origin_type` 仅 `email_send`(437) 与 `sms_verify`(31)；`delivery_key` 97 行有值；正文合计 3.65 MB、单行最大 8,999 字符；状态 440 success / 28 failed。

**已知债务（不属本裁决，但 ETL 必带）**：31 行短信验证码明文（示例 id 4325/4328/4340/4345/4352，模板码 100001）；写库侧已由 `AuditParamRedactor::maskVerifyCodeValues` 掩码（`SmsService.php:403`），历史行待清洗命令（`docs/执行计划/进行中/数据库全域审查与治理-2026-11-15.md:144`）。

**裁决**：**MIGRATE**。R-19 的「半死」标注错误。MIGRATION-MAP `:187` 的 `ARCHIVE` 必须纠正——归档只作用于**超保留期行**（6 个月），表本身必须建。

### 2.3 `message_recipients` — 活跃写入，但 `read_at` 是死列

**写入方**

| 写入方 | 位置 |
| --- | --- |
| `MessageDispatcher::recordTarget()` | `:383` → `MessageRecipient::firstOrCreate` `:387` |
| `MessageRepository::publish()` | `:81`（同一 firstOrCreate 语义） |

**读取方**：`MessageRepository::claim()` `:146`（按 `recipient_id` 取受众与账号），`message_deliveries.recipient_id` 唯一索引依赖它（`2026_11_03_000001_create_message_runtime_tables.php:83`；注意**没有数据库外键**）。

**`read_at` 死列（实证）**：97 行中 `read_at IS NOT NULL` = **0**；全仓 `app/` 无任何 `message_recipients.read_at` 写入点；站内已读的真源是 `user_notifications.read_at`（`UserNotificationService.php:266-279`、`InboxService.php:254-261`）。模型注释（`MessageRecipient.php:10`）所说的「站内已读挂在它上面」已与实现不符。

**数据形态**：97 行；`audience` = admin 49 / customer 48；与 `messages`、`message_deliveries` 各 97 行一一对应，孤儿 0；创建时间 2026-11-06 02:42 – 11-15 14:15（持续写入）。

**裁决**：**MIGRATE 行、DROP 列 `read_at`**。列丢弃属「丢弃并留档」：0 行有值 → 无数据损失，但须在 ETL 报告登记列名与判定依据（校验：迁移后 `COUNT(*)` 相等且 `read_at` 全 NULL）。

### 2.4 `gateway_logs` — 支付证据，活跃写 + 活跃读

**写入方**

| 写入方 | 位置 |
| --- | --- |
| `GatewayLogService::record()` | `:26` → `GatewayLog::create` `:99` |
| `AlipayClient::recordFailure/recordSuccess` | `plugins/gateways/ali_pay/lib/AlipayClient.php:132`、`:160`、`:171` |
| `YiPayClient::recordSuccess/recordFailure` | `plugins/gateways/yi_pay/lib/YiPayClient.php:731`、`:751`（包装方法定义于 `:725`、`:745`，内部调 `GatewayLogService`） |

**读取方**

| 读取方 | 位置 |
| --- | --- |
| `AdminLogService::getGatewayLogs()` | `:1979`（`AdminLogV2QueryService.php:132` 调用） |
| `AdminLogV2QueryService::gatewayDetail()` | `:411`–`:426`（`source=gateway_logs`） |
| `HandlesAdminLogCleanup` | `:42` 仅计数；`:53` 明示「gateway：支付证据，只读预览，不得随普通清理物理删除」 |
| `IntegrationPluginService` | `:29`、`:762`（插件卸载前统计引用） |
| `DatabaseStatusService` | `:51` |
| 归档 | `config/log_archive.php:49`；账本 87 批 / 199 行 |

**数据形态**：44 行，2026-10-11 – 11-11；`gateway`=alipay 33 / yipay 11；`action` 全为 `precreate`；`result_status` 全 success；`invoice_id` 全 NULL、`out_trade_no`/`trace_id` 44/44 有值；`detail_key` 44/44 有值，`request_data`/`response_data` **全 NULL**（已外置到 `gateway-json-*.log`）。

**⚠ 新发现（必须带进 ETL 报告）**：库内 `detail_key` 指向 17 个 `gateway-json-YYYY-MM-DD.log` 文件（如 `gateway-json-2026-11-11.log:01M73AG…`），但本机 `backend/storage/logs/` **只剩 `api-json-*.log` 与 `laravel.log`，一个 `gateway-json-*.log` 都不在**。即 44/44 明细在旧机已不可读，`GatewayDetailFile::read()` 会返回 `detail_unavailable`（`app/Support/GatewayDetailFile.php:76`）。迁移时**不得把「有 detail_key」当作「明细存在」**：须逐行回读，能读到的入归档包，读不到的写 `detail_missing` 标记。

**裁决**：**MIGRATE**（误标为半死）。它是支付证据表，不是超期日志：MIGRATION-MAP `:80` 的「ARCHIVE 冷存储」应改为「MIGRATE 全部行 + 明细文件随行归档」，仅超 6 个月的行按 `ARCHIVE-STRATEGY.md:60` 进入归档窗口。

### 2.5 `experience_templates` — 运行时注册表

| 证据 | 内容 |
| --- | --- |
| 建表 + 列注释 | `database/migrations/2026_11_14_000001_create_product_experience_registry_tables.php:46-64` |
| 播种 | `database/migrations/2026_11_14_000004_seed_product_types_and_templates.php:58-83`（5 行，全部 `is_builtin=true`） |
| 读：白名单校验 | `TemplateRegistry::purchase/console` `:26`/`:31`，`assertPurchaseKey/assertConsoleKey` `:39`/`:49`；消费方 `ProductAdminService.php:1687`/`:1700`、`StoreProductRequest.php:16`、`SiteProductDetailResource.php:39`、`ProductController.php:43`、`ConsoleActionPolicy.php:46` |
| 读：缓存 | `TemplateRegistry.php:21` TTL 300s，`flush()` 在写后调用 |
| 写：管理端 CRUD | `ProductRegistryController.php:78`（列表）、`:103`（建）、`:141`（改）；路由 `routes/v2-admin.php:334`、`:341-342`；**无删除端点**（因此不会出现「被删模板仍被商品引用」） |
| 引用 | `product_types.purchase_template_key/console_template_key`（8 行，全 `compute`/`port_mapping`）；`products.console_template`（compute 123 / port_mapping 15） |

**数据形态**：5 行（purchase: compute、package；console: compute、port_mapping、package），全 `is_enabled=1`、`is_builtin=1`，`checksum` 为 schema 的 sha256（id 3 与 id 4 的 schema 相同 → checksum 相同，属正常）。

**裁决**：**MIGRATE + 播种**（误标为半死）。新系统必须在 catalog 迁移里建表并播种同样 5 行；否则 `POST/PUT /admin/products*` 的模板白名单校验会 fail-closed 拒绝所有商品写入（`TemplateRegistry.php:11-14` 明示「未注册 → 返回 null，由调用方 fail-closed」）。

---

## 3. 裁决表（唯一结论表）

| # | 旧表 | 处置 | 新表 | 行数处理 | 强制动作 |
| --- | --- | --- | --- | --- | --- |
| 1 | `schedule_run_logs` | **ARCHIVE → DROP-WITH-LOG** | **不建** | 全量一次性归档（不再按 30 天滚动，因为已停写，集合封闭） | 归档校验通过前禁止 DROP；ETL 报告列 28,179 行 + 20 个 task_name |
| 2 | `message_logs` | **MIGRATE** | `notification_message_logs` | 全量 468 行（含 31 行验证码历史行，**不得过滤**） | 保留 `delivery_key` 唯一键 (channel, delivery_key)；正文不截断（审计红线） |
| 3 | `message_recipients` | **MIGRATE（行）+ DROP COLUMN（`read_at`）** | `notification_message_recipients` | 全量 97 行；`read_at` 0 行有值 → 丢列并留档 | 插入序：`notification_messages` → `notification_message_recipients` → `notification_message_deliveries` |
| 4 | `gateway_logs` | **MIGRATE（含明细回读）** | `billing_gateway_logs` | 全量 44 行 | 逐行回读 `detail_key`；缺失行标 `detail_missing`；不得把 NULL 明细当「无请求」 |
| 5 | `experience_templates` | **MIGRATE + 播种** | `catalog_experience_templates` | 全量 5 行（与播种同值，`updateOrInsert` 幂等） | 表名以 catalog 前缀为准，见 §7 冲突 ① |

**附加丢弃清单（列级，随 ETL 报告留档）**

| 表.列 | 有值行数 | 丢弃理由 |
| --- | ---: | --- |
| `message_recipients.read_at` | 0 | 站内已读真源是 `notification_user_notifications.read_at`；保留死列会制造第二个真相 |
| `gateway_logs.request_data` | 0 | 已外置到 `detail_key` 文件；文件缺失部分另行标记，不重复存 |
| `gateway_logs.response_data` | 0 | 同上 |

---

## 4. 软删新表达（R-20）

### 4.1 旧系统现状（实测定量）

| 表 | `deleted_at` 行数 | 唯一键 | 旧实现 |
| --- | ---: | --- | --- |
| `users` | **0**（508 行） | `users_email_unique`、`users_phone_unique`、`users_referral_code_unique` | `SoftDeletes`（`User.php:26`）+ `ReleasesUniqueKeysOnDelete`（`User.php:74` 释放 email/phone/referral_code，改写成 `del-<id>`，不可逆） |
| `products` | **7**（id 62/63/64/103/104/105/106，138 行） | **无唯一键**（仅 PRIMARY） | `SoftDeletes`（`Product.php:23`）；`deleteProduct:715` 只拦「有服务实例」；`restoreProduct:723` 存在；`forceDeleteProduct:733` 先删上游绑定再物理删 |
| `coupons` | **0**（3 行） | `coupons_code_unique` | `SoftDeletes`（`Coupon.php:21`）+ 释放 `code`（`:28`）；删除前把未使用领取记录置 `REVOKED`（`CouponService.php:229-265`） |
| `content_articles` | **0**（14 行） | `content_articles_slug_unique` | `SoftDeletes`（`ContentArticle.php:12`）；删除时把 slug 改成 `{slug}_deleted_{id}`、`restoring` 时改回（`ContentArticle.php:91-122`） |

**7 行软删商品的引用实测**：`services` 0、`orders` 0、`referral_rewards` 0、`marketing_product_group_items` 0、`product_releases` 0、`product_upstream_bindings` **7**（`products` 上 `fk_services_product_id`/`fk_invoices_product_id`/`fk_stage2_orders_product_id`/`product_upstream_bindings_product_id_foreign` 均 `RESTRICT`）。
**这 7 行 `status` 全为 1（在售状态）**——只按 `status` 迁移会**复活已删商品**，这是 R-20 的实锤场景。

### 4.2 新表达（统一规则）

1. **列**：`deleted_at DATETIME(3) NULL`（保留，不删列）。索引 `(status, deleted_at)` 或单列 `deleted_at`（旧系统 `2026_10_27_100000_add_deleted_at_index_to_soft_delete_tables.php:31-35` 已验证单列够用）。
2. **查询**：所有列表/统计默认 `deleted_at IS NULL`；管理端可显式 `deleted_at IS NOT NULL`（等价旧 `onlyTrashed`，`ProductAdminService.php:855-857`）。
3. **唯一键：生成列 + 复合唯一**，替代「删除时改写原值」：

```sql
-- identity_users / marketing_coupons / content_articles 统一模式
alive_marker BIGINT UNSIGNED
  GENERATED ALWAYS AS (IF(deleted_at IS NULL, 0, id)) STORED
  COMMENT '活行为0、删除行为自身id；与业务键组成唯一索引',

UNIQUE KEY uk_account_alive (account, alive_marker),
UNIQUE KEY uk_email_alive   (email,   alive_marker),
UNIQUE KEY uk_phone_alive   (phone,   alive_marker),
UNIQUE KEY uk_referral_alive(referral_code, alive_marker)
```

- 活行：`(key, 0)` → 同一 key 最多一条活行，语义不变。
- 删除行：`(key, id)` → 键值原样保留、可无限条、**不再占用 key**（允许同 email/phone/slug/code 重新注册）。
- 可空唯一列（`email`/`phone`/`referral_code`）在 MySQL 下多 NULL 本就合法，`NULL` 与 marker 组合不产生冲突。
- **原值零改写**：不再需要 `ReleasesUniqueKeysOnDelete`、不再需要 slug 后缀、也不再依赖「restore 时改回」的对称钩子（旧钩子一旦漏改就会 1406 溢出，`数据库全域审查与治理-2026-11-15.md:73` 已记录该类缺陷）。

4. **恢复 vs 彻底删除**：

| 表 | 恢复 | 彻底删除 | 依据 |
| --- | --- | --- | --- |
| `catalog_products` | **保留** `POST /admin/products/{id}/restorations` | 仅当无服务/无绑定引用；先删绑定再物理删 | 旧 `routes/v2-admin.php:293`、`ProductAdminService.php:733-747` |
| `identity_users` / `marketing_coupons` / `content_articles` | **不提供恢复端点**（旧系统同样没有） | 不提供物理删除；到期由归档后 purge 处理 | 旧代码零 restore 入口 |
| 交易四表（`billing_*`） | 不适用 | **不使用软删**（旧系统已 2026-10-25 移除） | `2026_10_25_110100_remove_soft_deletes_from_trade_tables.php`、`SCHEMA-DESIGN.md:27` |

5. **ETL 规则（P5 必守）**：
   - 软删行**必须全量迁移**并保留原 `deleted_at` 值；**禁止** `WHERE deleted_at IS NULL` 过滤。
   - 迁移后校验：`COUNT(*)` 相等 + `COUNT(deleted_at IS NOT NULL)` 相等 + 抽 7 个已删商品逐行比对。
   - 迁移**不得**回写 `status`（已删商品 status=1，改 status 会改变语义）。
   - 软删行参与「删除后仍可查」：会员历史订单/账单/台账、`user_coupons`、`notice_reads` 的引用方必须能 join 到被删主体（否则按 `MIGRATION-MAP.md:448-451` 的理由会断链）。
   - `deleted_at` 是**唯一**删除判据：新系统不得再引入「status=终态」的第二套删语义（旧系统交易域已因双语义收敛过一轮，`数据库表结构审查与优化方案-2026-10-25.md:222`）。

6. **旧占位值清理**：本机 4 张表均无 `del-*` / `_deleted_*` 残留（实测 0 行），因此迁移无需反转义；若生产存在残留，ETL 必须先按审计日志还原原值（`ReleasesUniqueKeysOnDelete.php:15-23` 明示原值只在审计日志里）。

---

## 5. 归档表设计（新系统 `platform` 域）

### 5.1 表结构

```sql
CREATE TABLE platform_archive_batches (
  id                 BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  batch_id           CHAR(36)        NOT NULL COMMENT 'UUID，归档与恢复的唯一句柄',
  source_domain      VARCHAR(24)     NOT NULL COMMENT 'ops/billing/notification/...',
  reason             VARCHAR(24)     NOT NULL COMMENT 'retention/table_retire/one_shot',
  status             VARCHAR(16)     NOT NULL DEFAULT 'staged'
                     COMMENT 'staged/verified/published/purging/purged/failed',
  storage_backend    VARCHAR(16)     NOT NULL COMMENT 's3/fs',
  object_key         VARCHAR(512)    NOT NULL COMMENT '数据对象定位（NDJSON.gz）',
  manifest_key       VARCHAR(512)    NOT NULL COMMENT 'manifest.json 定位',
  schema_snapshot    JSON            NOT NULL COMMENT '导出时的列定义快照',
  encrypted_columns  JSON            NULL COMMENT '密文原样导出的列清单',
  row_count          BIGINT UNSIGNED NOT NULL DEFAULT 0,
  file_size          BIGINT UNSIGNED NULL,
  checksum_sha256    CHAR(64)        NULL,
  manifest_sha256    CHAR(64)        NULL COMMENT '与对象分开存储的清单校验值',
  object_lock_until  DATETIME(3)     NULL,
  retention_until    DATETIME(3)     NULL COMMENT '归档物保留到期日',
  min_id             BIGINT UNSIGNED NULL,
  max_id             BIGINT UNSIGNED NULL,
  cutoff_at          DATETIME(3)     NULL COMMENT '归档窗口右界（created_at < cutoff）',
  started_at         DATETIME(3)     NOT NULL,
  verified_at        DATETIME(3)     NULL,
  purged_at          DATETIME(3)     NULL,
  error_message      VARCHAR(1000)   NULL,
  created_at         DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_batch (batch_id),
  KEY idx_table_status (status, started_at),
  KEY idx_retention (retention_until)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='归档批次账本（append-only）：一表一批次，含校验值/保留期/清除时间';

CREATE TABLE platform_archive_items (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  batch_id       CHAR(36)        NOT NULL,
  table_name     VARCHAR(64)     NOT NULL,
  status         VARCHAR(16)     NOT NULL DEFAULT 'staged',
  expected_rows  BIGINT UNSIGNED NOT NULL DEFAULT 0,
  exported_rows  BIGINT UNSIGNED NOT NULL DEFAULT 0,
  verified_rows  BIGINT UNSIGNED NOT NULL DEFAULT 0,
  deleted_rows   BIGINT UNSIGNED NOT NULL DEFAULT 0,
  restore_checked_at DATETIME(3) NULL COMMENT '最近一次只读可恢复性校验',
  PRIMARY KEY (id),
  UNIQUE KEY uk_batch_table (batch_id, table_name),
  CONSTRAINT fk_archive_items_batch FOREIGN KEY (batch_id)
    REFERENCES platform_archive_batches (batch_id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='归档明细：一表一行，承载行数三段校验（导出/校验/清除）';
```

设计要点（对齐旧系统已验证实现，不重造）：

| 要点 | 旧实现证据 | 新系统要求 |
| --- | --- | --- |
| 两阶段：导出→校验→发布→显式清除 | `LogArchiveV2Service.php:100`（archive）、`:295`（purge）、`:368`（restoreDryRun） | 同序；`purge` 只对 `published` 批次 |
| 行数三段校验 | 旧 `archive_items` 有 `expected_rows/exported_rows/deleted_rows` | 保留并新增 `verified_rows` |
| 校验值与账本分离 | `ARCHIVE-STRATEGY.md:205` 红线 | `checksum_sha256` 与 `manifest_sha256` 分列，且清单另存对象存储之外 |
| 加密列原样导出 | `ARCHIVE-STRATEGY.md:214` | `encrypted_columns` 显式登记，恢复时用当时密钥 |
| 白名单 | `LogArchiveV2Service.php:1995` `resolveTables()` | 新系统同：只处理显式登记表，未知表直接拒绝 |
| 审计 append-only | 旧 `archive_audit_logs` 552 行 / 87 批 | 新表禁止 UPDATE/DELETE（除状态推进字段） |
| 恢复演练失败即停 purge | 旧约束 6（`ARCHIVE-STRATEGY.md:144`）、`ARCHIVE-STRATEGY.md:203` | 同：`restore-check` 失败停止后续 `purge` 并告警 |

### 5.2 各表使用哪个归档通道

| 旧表 | 通道 | 说明 |
| --- | --- | --- |
| `schedule_run_logs` | `reason=table_retire`，**一次性全量** | 无 `created_at < cutoff` 语义（整表退役）；`expected_rows` = 执行时 `COUNT(*)` |
| `gateway_logs` | `reason=retention`，滚动 6 个月 | 与 `ARCHIVE-STRATEGY.md:60` 一致；旧 config 的 90 天窗口见 §7 冲突 ② |
| `message_logs` | `reason=retention`，滚动 6 个月 | 正文不截断；归档物按 3 年保留 |
| `message_recipients` | **不归档**（随 `message_logs` 有外键替代关系需保留在线的行） | 仅在随主表超期时整批处理；`read_at` 已丢列 |
| `experience_templates` | **不归档** | 配置数据，永久在线 |

---

## 6. 丢弃前留档方案（`schedule_run_logs` 唯一适用）

执行顺序（缺一即中止，任一步失败保留原表）：

1. **冻结写入确认**：`SELECT MAX(created_at)` 与代码零写入方复核（本文 §2.1）。仍有新行 → 停，说明 V9-02 回退，改判 MIGRATE。
2. **一次性导出**：按 `id` 升序分块（1,000 行/块）写 NDJSON → gzip，边写边算 sha256；同步产出 `manifest.json`（表名、列定义、行数、`min_id`/`max_id`、导出时刻、`encrypted_columns=[]`）。
3. **两段校验**：① 重新读对象算 sha256 与 manifest 比对；② 行数相等；③ 抽 100 行做 JSON 反序列化 + 20 列字段完整性检查；④ 对 20 个 `task_name` 各抽 1 行做值比对。
4. **可恢复性演练**：`restore --dry-run --batch-id=<id>` 只读校验（`ARCHIVE-STRATEGY.md:22`、`:203`），失败即视为归档不可用，停止后续 purge。
5. **写账本**：`platform_archive_batches` 置 `published`，`platform_archive_items.verified_rows` 落值，`archive_audit_logs` 兼容记录一条（若新系统仍保留该表）。
6. **再校验后 DROP**：DROP 前 5 分钟内重新 `COUNT(*)`，与 `expected_rows` 不等则中止；`DROP TABLE` 后写 `purged_at`。
7. **留档位置**：归档物落 `ARCHIVE_STORAGE_BACKEND` 指定后端；本机演练期落 `reconstruction/artifacts/legacy-tables/`（不进 git，`reconstruction/README.md` 说明忽略规则；**不得**写入旧 `backend/storage/`）。
8. **ETL 报告必列**：表名、行数、时间范围、`task_name` 清单、校验值、批次号、丢弃理由、恢复路径。恢复路径必须可执行（`archive restore --batch-id`）。

对「列级丢弃」（`read_at`、`request_data`、`response_data`）：随所属表的导出包一并落档即可，报告单列「列名 / 有值行数 / 丢弃理由 / 若恢复需从哪一列或哪一批还原」。

---

## 7. 与其他文档的冲突（主会话需同步修正，本文不改）

| # | 冲突 | 现有内容 | 本文结论 | 需修改位置 |
| --- | --- | --- | --- | --- |
| ① | `experience_templates` 归属前缀不一致 | `TABLE-MAP.md:73` 写 `marketing_experience_templates`；`MIGRATION-MAP.md:112` 写 `catalog.experience_templates` | 取 **catalog**（它是商品购买页/控制台模板，被 catalog 的 product_types/products 引用） | `TABLE-MAP.md:73` |
| ② | `gateway_logs` 在线保留期不一致 | `config/log_archive.php:49` 90 天；`ARCHIVE-STRATEGY.md:60` 6 个月 | 取 **6 个月**（与 message_logs 同组），并删掉旧 90 天注释 | `ARCHIVE-STRATEGY.md:60` 与旧 config 注释需对齐 |
| ③ | `message_logs`/`message_recipients`/`gateway_logs` 被标「半死 → ARCHIVE」 | `DOMAIN-MODEL.md:577`、`MIGRATION-MAP.md:80/187/188` | 三者均为**活跃表**，改 **MIGRATE**；只有 `schedule_run_logs` 是 ARCHIVE | `DOMAIN-MODEL.md:577`、`MIGRATION-MAP.md:80/187/188` |
| ④ | 新表名缺失 | `TABLE-MAP.md` 没有 `message_logs`、`message_recipients`、`gateway_logs`、`schedule_run_logs` 的映射行 | 补 4 行：`notification_message_logs`、`notification_message_recipients`、`billing_gateway_logs`、`platform_archive_batches`/`platform_archive_items`（`schedule_run_logs` 无新表，标「不迁移」） | `TABLE-MAP.md` |
| ⑤ | `ARCHIVE-STRATEGY.md:213` 把 4 张表笼统写成「进入归档范围，不丢弃」 | 未区分「整表退役」与「滚动归档」 | 按 §3/§5.2 区分 | `ARCHIVE-STRATEGY.md:213` |
| ⑥ | `SCHEMA-DESIGN.md:27` 只列了 `identity_users/catalog_products/marketing_coupons/content_articles` 保留软删 | 缺少生成列唯一键表达 | 补 §4.2 的 `alive_marker` 设计 | `SCHEMA-DESIGN.md:27`、`:486-493` |

---

## 8. 验收清单（P5 可直接执行）

| # | 检查 | 期望 |
| --- | --- | --- |
| 1 | `schedule_run_logs` 零写入复核 | `grep -rn "ScheduleRunLog::create" app/` 0 命中；`MAX(created_at)` 不再前移 |
| 2 | 归档批次可恢复性 | `archive restore-check --batch-id` 退出码 0 |
| 3 | `message_logs` 行数与正文校验和 | 迁后 `COUNT(*)` 相等；`SUM(LENGTH(content))` 相等（不截断） |
| 4 | `message_recipients` 丢列校验 | 迁后 `COUNT(*)` 相等；新表无 `read_at` 列 |
| 5 | `gateway_logs` 明细回读 | 44 行逐行分类：可读 / `detail_missing`，两类之和 = 44 |
| 6 | `experience_templates` 播种 | 5 行且 `(kind,key)` 集合与旧库一致；`checksum` 逐行相同 |
| 7 | 软删行全量迁移 | 4 表 `COUNT(deleted_at IS NOT NULL)` 前后相等（当前 0/7/0/0） |
| 8 | 唯一键新表达可重注册 | 迁后插入同 email/slug/code 的新活行成功；插入第二条活行失败 |
| 9 | 无非预期写入旧库 | ETL 全程对旧库只有 `SELECT` |
| 10 | 无质量豁免 | 不新增 `skip`、不删断言、不放宽阈值、无理由 `//nolint` |

---

## 9. 未决项与风险

1. **`idc` 本机库已被重建**（2026-11-17 00:57），本文行数不可复跑；P5 必须以生产/切库前快照重新取证，并把差异写进 ETL 报告。
2. **`gateway-json-*.log` 明细文件在本机缺失**：若生产机同样缺失，44 行网关日志将永久失去请求/响应原文；需在 P5 前向运维确认生产 `storage/logs/` 是否保留，否则申报「明细已不可恢复」并留档。
3. **31 行短信验证码明文**：属既有债务，ETL 迁移后仍为明文；清洗命令的 dry-run 必须在切库前完成（不在本裁决范围内，但不能因迁移而遗忘）。
4. **`schedule_run_logs` 与 `activity_logs(module=cron)` 的重复口径**：停写边界（旧 60 秒容忍）只存在于旧系统；新系统不继承该逻辑，因此归档后若运营需要「跨边界查任务历史」，必须通过 `platform_archive_batches` + 抽样接口跨源查询（`ARCHIVE-STRATEGY.md:186-190`）。
5. **生产库复核**：本裁决基于本机 live 库与仓库源码；`ASSUMPTIONS.md` A-02 要求 P1 在生产库复核结构，故 §2 的行数/引用数需在生产重测。
