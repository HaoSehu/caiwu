---
reviewer: 冷启动审查会话（第二道：红队）
date: 2026-11-16
verdict: FAIL
---

# review-P0-2 — 红队审查（攻击者 + 生产事故复盘者视角）

> 审查对象：`CAPABILITY-MATRIX.md`、`DOMAIN-MODEL.md`、`DECISIONS.md`、`ASSUMPTIONS.md`、`QUEUE.md`
> 判定标准：**只有「文档完全没识别 且 会导致丢钱/丢数据/上不了线」才算 BLOCKER 打回**。
> 文档已识别并给了处置的 → 记为「已覆盖」，不算打回。

**核查完成度：5 / 5 个攻击面已全部核查完毕。** 未遍历全仓，按任务给定的 5 项做定点取证。
**重要观察**：审查期间文档被并发改写（`CAPABILITY-MATRIX.md` 225→226 条，`DOMAIN-MODEL.md` 新增 R-15/R-16，`C-OPS-004c` 新增）。本报告以**落盘时刻（约 01:10）**的文档内容为基线。建议定稿前冻结文档，否则任何审查结论都会追不上改写速度。

---

## 1. 攻击方法与命令

只读。所有取证在 `E:/caiwu/backend` + `E:/caiwu/docs/DATABASE.md` + 三端前端 + 孤立提交 `eeb397b1` 上完成。

| # | 攻击面 | 使用的命令 / 方法 | 覆盖范围 |
| --- | --- | --- | --- |
| 1 | 数据迁移 | `grep -rn "finance_accounts\|finance_ledger_entries\|finance_funding_lots" app/ \| grep -v Models/`；`grep -E "DB::table\('...'\)->(insert\|update\|delete)"`；`awk` 解析 `DATABASE.md` 字段表统计 NOT NULL 无默认值列数；`grep -E "^- 排序规则："` 统计排序规则；逐个 `grep -A4 "^### .* \`table\`"` 读外键；`grep -rln "deleted_at" database/migrations` | 112 表全量表名清单 + 关键财务表结构 + 软删迁移 + 无引用表排查 |
| 2 | 财务不变量 | 全仓 grep 直接写三个财务表；读 `MixPaymentService.php:229-330`、`ReplayMixRestoreCommand.php`、`FinanceIdempotencyService.php`、`PruneFinanceOperationsCommand.php`；grep `ack_pending` 全仓 + 三端前端；grep `reconciliation` 路由与前端 | 唯一写口边界、混合支付回补、ack_pending 运营面 |
| 3 | 能力矩阵遗漏 | 用 `sed` 归一化 `routes/v2-admin.php`(385)/`v2-client.php`(165) 全部 `Route::` 路径，逐条与矩阵 grep 对照；重点核 `transfers`/`custom-hostnames`/`refresh-statuses`/`remote-status`/`tracking-records`/`operation-logs`/`module-status`/`traffic-packages`/`product-registry`/`product-income` | 用户可感知但矩阵未登记的能力 |
| 4 | 常驻进程与运维 | 读 `VncRelayCommand.php`、`VncRelayEnsureCommand.php` 全文注释；`grep -rn "vnc:ensure-relay"` 全仓找调度注册；读 `routes/console.php` 全文、`HeartbeatScheduler.php`、`TickSlot.php`、`ScheduleTickRepository.php`、`EveryTicks.php`、`CronRule.php`、`AutomationScheduleExpression.php`；读 `docs/参考资料/运维/部署与调度指南.md` | 四进程守护、槽位语义、开机自启 |
| 5 | 范围决策副作用 | `git show eeb397b1:frontend-console-v5/src/config/product.ts` + `git grep` 全用法；读 `.env` 的 `VITE_SESSION_COOKIE_DOMAIN` / `CONSOLE_SITE_URL`；读 `shared/runtime/session.ts`；读 `ServiceOverviewService.php` 分组逻辑 | 独立发版、产品类型隔离、跨应用 SSO |

---

## 2. 发现（按严重度）

| # | 严重度 | 问题 | 证据 file:line | 上线后果 | 文档是否已识别 |
| --- | --- | --- | --- | --- | --- |
| 1 | **BLOCKER** | **`ack_pending` 是「资金已提交、终态写入失败」的死锁态，全系统无任何解除路径**：无管理端路由、无运营页面、无 CLI 修复命令。`finance_operations` 的 ack_pending 行被 `finance:prune-operations` 明确跳过（永久累积），且**同一幂等键的所有后续请求永远 409** | 状态定义 `app/Services/Finance/Core/FinanceIdempotencyService.php:21`、`:122`、`:296`；清理跳过 `app/Console/Commands/PruneFinanceOperationsCommand.php:17`、`:47`；**全仓 `grep "finance_operations\|ack_pending" routes/ **/*Controller.php` 零命中**；旧管理端 `frontend-admin-v4/src/pages/finance/` 仅有 invoices/orders/recharges/new-customers，无对账/幂等页 | 用户重试被永久 409 拒绝；钱已扣但业务未完成，且**无法人工核销、无法解锁**。007 门禁「财务可被人工接管」直接不成立 | **未识别**。C-FIN-012 只把 ack_pending 描述为「待人工核对」，但矩阵里没有任何「人工核对」的能力条目（无 C-FIN-0xx 对应管理端能力），等于承认一个不存在的运营面 |
| 2 | **BLOCKER** | **`mix-restore-replay` 定时任务挂了没有人工补救能力**：重放依赖心跳任务每 15 分钟跑，失败只写 `details.last_replay_error`，不告警、不升优先级。矩阵里没有「管理员可查看/手动重放滞留预扣」的能力条目 | 重放实现 `app/Services/Finance/MixPaymentService.php:259-313`；失败仅回写 `last_replay_error`（`:305-308`）；命令 `app/Console/Commands/ReplayMixRestoreCommand.php:29`；任务注册 `CoreScheduledTaskProvider.php:171` | 若该任务长期失败（队列堵、DB 异常、代码 bug），用户预扣余额永久滞留在平台账上；`finance_reconciliation_diffs` 的 open 行无人看见（见 #3）。**这就是直接丢钱** | **部分识别**。C-BIL-009 说「回补失败可重放」，R-03 提到 7 条对账差异，但**都没识别「重放机制本身失效时无人工兜底」**，也没登记为能力 |
| 3 | **BLOCKER** | **`finance_reconciliation_diffs` 对账差异台账没有任何运营界面**：该表被当作「无法自动核平、需后续处理」的凭证载体（混合支付滞留、重建差异都写这里），但管理端无路由、无页面；仅 `status` 由代码在重放成功时自动改 resolved | 表定义 `database/migrations/2026_10_20_000014_create_finance_reconciliation_diffs_table.php:24`；写入 `MixPaymentService.php:233`、`RebuildFinanceLedgerCommand.php:390`；**`grep -rni "reconcil" routes/v2-admin.php` 零命中**；前端 `grep "对账\|reconciliation"` 仅命中 api-docs 文案 | 存量 7 条差异 + 未来所有滞留差异**只有写入方、没有处理方**。P5 ETL 声称要「显式带出逐条裁决」，但新系统连裁决界面都没有，等于带出后仍然悬空。门禁「账实一致」无法闭环 | **未识别（且被误认为已具备）**。C-FIN-023 写「admin / system · 可跟踪处理状态」，触发方标了 `admin` —— 但**不存在任何 admin 路由**。这是一个**证据错误**，会让人误以为运营面已存在 |
| 4 | **HIGH** | **`user_accounts` 推荐奖励四列是独立资金真源，且不走 `FinanceAccountService`，矩阵只把它当「子账户」一笔带过**。提现/退款/发奖都直接 `updateAccount()` 写 `user_accounts.referral_*`，用行锁 + `version` 乐观锁（**与现金账户的 CAS 机制不同**）；`C-FIN-024` 只有一条 ★（非高风险），未列入「唯一写口」结构约束，也未列入 ETL 必迁清单 | 写入口 `app/Services/Referral/ReferralService.php:388-390`、`:704-707`、`:1117`、`:1129`；锁 `:2196-2199`；version 乐观锁 `app/Models/UserAccount.php:67-73`；`AccountService` 明确拒绝现金但放行 referral 列 `app/Services/User/AccountService.php:59-61`；矩阵 `CAPABILITY-MATRIX.md:83`；`DOMAIN-MODEL.md:123` 只提 `cash_balance` 热备 | ETL 若按文档「`finance_accounts` 是真源」的叙事漏迁 `user_accounts.referral_*`，**推荐奖励余额直接丢失**（这是可提现的现金等价物）。新系统若只实现现金账户的「唯一写口」，推荐余额会变成又一个无保护的直写路径 | **部分识别**：C-FIN-024 承认存在四列，但归到 ★ 且未标注「独立真源 / 独立写口 / ETL 必迁」。`DOMAIN-MODEL.md:123` 说「新系统不需要」指的是 `cash_balance`，**没有覆盖 referral 四列** |
| 5 | **HIGH** | **矩阵记录了一条不存在的接口**：C-FIN-028 声称 `GET /finance/product-income` 存在，实际后端无此路由、前端该路由是 `redirect: '/admin/services'`（页面已被合并掉），`productIncomeSummary()` 只有 Service 方法没有 Controller/路由。C-FIN-015 声称「管理员可查询财务流水」，实际无 ledger 管理端路由，且证据列把权限码写了两遍（`finance.report`、`finance.report`） | 矩阵 `CAPABILITY-MATRIX.md:87`、`:74`；后端 `grep -rn "product-income\|productIncome" routes/ app/Http` → 仅 `AdminFinanceQueryService.php:144` 一个方法；前端 `frontend-admin-v4/src/router/modules/admin/finance.ts:139-149`（redirect）；`AdminPermissions::FINANCE_REPORT` 组内只有 `new-customer-daily-summary`（`routes/v2-admin.php:131-133`） | 按矩阵建 API 会**凭空虚造端点**；更危险的是 C-FIN-015 会让 P1 以为「财务流水管理端查询」已存在，从而不设计它 —— 但运营实际需要它（见 #1/#3 的核查需求） | **未识别**。两条都是证据错误，不是遗漏 |
| 6 | **HIGH** | **ADR-001 的「独立发版」代价只在 ADR/ASSUMPTIONS 里写了一句，未进入 QUEUE 或任何验收项，也没有触发条件**。原 console-v5 是独立站点（`console-server.coyjs.cn`，`.env:8` 实际在用，且 `VITE_CONSOLE_ASSET_BASE_URL` 独立），合并后该能力消失。R-16 说「P4 若确认需要独立站点，需重审 ADR-001」——但**没有任何 P4 任务负责去确认** | `DECISIONS.md:39-41`；`ASSUMPTIONS.md:48-49`；`DOMAIN-MODEL.md:528`；实际域名 `frontend-user-v4-console/.env:8`（`VITE_CONSOLE_SERVER_SITE_URL=https://console-server.coyjs.cn`）、`frontend-user-v3-www/.env:4`（`console.coyjs.cn`） | 上线后若业务/运维要求「控制台独立发版」（灰度控制台不影响用户中心）、或某次控制台事故需要单独回滚，**三端方案做不到**，只能临时拆端。这是「上不了线/回不了滚」类风险 | **已记录（文档明确）**，但**未落成任务**。按判定标准，「文档已识别并给了处置」→ 算已覆盖；但它给的处置是「若未来要求则重审」，**没有前置确认动作**，属 MEDIUM 级流程漏洞，不单独打回 |
| 7 | **HIGH** | **跨应用单点登录（共享 `client_token`，`.coyjs.cn` 域）在 identity 域完全未覆盖**。官网与用户中心当前靠 `VITE_SESSION_COOKIE_DOMAIN=.coyjs.cn` 共享 cookie 实现「官网登录 → 进控制台免登录」。矩阵 C-IDN-001~021 全是**单应用内**登录/登出/改密，没有任何一条讲跨站点会话共享。新系统改 JWT + Redis 吊销后，cookie 共享语义是否保留、官网与 console 是否仍同属一个登录态，文档未提 | `frontend-user-v3-www/src/app/runtime/session.ts:4-7`；`frontend-user-v4-console/src/app/runtime/session.ts:6-8`；`shared/runtime/session.ts:60-96`（`domain=.coyjs.cn`）；env `frontend-user-v3-www/.env:5`、`frontend-user-v4-console/.env:6`；`DOMAIN-MODEL.md:317`（JWT 方案）；矩阵 §6 全节 | 上线后用户在官网点「购买/登录」，跳控制台仍需**二次登录**（或反之），转化率直接掉。这是用户可感知的能力丢失，且矩阵按「三端」盘点却**没有一条跨端能力** | **未识别**。ADR-001 只说了「合并后跨 SPA 跳转不再必要」（`DECISIONS.md:31`），**混淆了「跳转」与「登录态共享」** —— 合并的是 console-v5 与 user-v4，**官网 www 仍是独立站点**，跨站登录态问题原封不动存在 |
| 8 | **MEDIUM** | **`product_type` 静态隔离消失后，靠什么字段区分云服务器/虚拟主机，文档给了正确方向但没定字段**。R-15 已识别「不能只用 `product_type`，要按一级菜单 code 分组」——这是正确的。但 ADR-001 仍写「同一 SPA 内服务列表按类型筛选」（`DECISIONS.md:41`），与 R-15 冲突；且 R-15 未进入矩阵，C-SVC-001 只在矩阵里被追补了括号说明 | `DECISIONS.md:41` vs `DOMAIN-MODEL.md:527`（R-15）；`ServiceOverviewService.php:110-111`（`catalog_type` 同时匹配 `first_product_groups.code` / `service_type_code` / `product_type` 三处）；`:232` 注释；矩阵 `CAPABILITY-MATRIX.md:281`（C-SVC-001 已补口径） | 若 P4 按 ADR-001 的字面「按类型筛选」实现，两个同为 `cloud_server` 的一级菜单会被合并，**用户看到的产品分组与原控制台不一致** | **部分识别**：R-15 给了正确处置且 C-SVC-001 已补；但 ADR-001 正文未同步修订，**文档内部矛盾**。属 LOW-MEDIUM，不打回 |
| 9 | **MEDIUM** | **`sms_channels` / `sms_channel_routes` 表存在且被 `SmsChannelService` 用作运行时通道解析，但管理端「短信通道维护」路由已被删除（本次工作区 `D` 状态），矩阵无对应能力**。`sms_channels` live 0 行，但 `SmsChannelService.php:53` 有 `SchemaMetadataCache::hasTable` 守卫、`:73-130` 完整解析链（显式选择 → 租户路由 → 全局路由 → 驱动默认）。若上游要新增/切换通道，**运营只能改库** | 工作区删除 `backend/app/Http/Controllers/Admin/V2/Sms/SmsChannelController.php`（git status `D`）；`app/Services/Sms/SmsChannelService.php:36-140`；表 `docs/DATABASE.md` §2.87 `sms_channels`（0 行）、`sms_channel_routes`；矩阵 §12 无通道维护条目 | 「功能已移除但仍有代码与数据模型」的典型：P1 若按矩阵建 schema，`sms_channel_routes` 会被漏掉，`sms` 按量计费的通道选择逻辑无从落地 | **未识别**。矩阵 C-SMS-001~024 无「通道维护」，DOMAIN-MODEL §3.6 也未提通道表 |
| 10 | **MEDIUM** | **无引用/历史遗留表未登记进 ETL 范围**：`schedule_run_logs`（28,358 行，`ScheduleRunLogService.php:53` 明示「V9-02 已停写」但仍在读）、`message_logs`（394 行）、`message_recipients`（48 行）、`gateway_logs`（42 行）、`experience_templates`（5 行，产品体验模板注册表，`ProductRegistryController` 在用）、`config_snapshot` 是**列名不是表**（文档易误读）。112 表中至少 6 张「半死」表在矩阵与 DOMAIN-MODEL 中零提及 | `app/Services/System/ScheduleRunLogService.php:53`、`:312`（停写但读）；`docs/DATABASE.md` 各表估算行数；`experience_templates` 用法 `app/Http/Controllers/Admin/V2/ProductRegistryController.php:82-150`；矩阵 grep 上述表名 → **全部 0 命中** | 「功能已移除但仍有数据」的红线场景。P5 ETL 要么静默丢数据，要么漏建表导致 `ProductRegistryController`（C-CAT-013 依赖）编译失败 | **未识别**。R-11 只识别了 `refunds` 一张，其余同类未扫 |
| 11 | **MEDIUM** | **服务管理端的 6 组能力完全不在矩阵里**：服务归属转移（transfer，改持有人 = 重写口，有独立限流）、自定义主机名批量、批量刷新状态、远程状态、历史跟踪备注（含截图）、服务级操作日志。这些是**管理员日常运维的核心动作**，且 transfer 被代码注释标为「会改变实例持有人，属重写口」 | `routes/v2-admin.php:166`（custom-hostnames）、`:168`（refresh-statuses）、`:171`（transfers）、`:153-155`（operation-logs / tracking-records / remote-status）；实现 `app/Http/Controllers/Admin/V2/UserServiceController.php:132`；表 `service_tracking_records`；矩阵 grep `transfers`/`tracking`/`operation-logs`/`remote-status` → **全部 0** | P1 按矩阵建 API 会漏掉这些端点，P4 管理端页面「服务详情」直接缺块。transfer 尤其危险：**改持有人涉及资金归属与合同主体**，漏实现会导致退款/续费错人 | **未识别**。矩阵 §17.1 管理端路由映射里 `services` 一项只挂了 C-SVC-*（客户端能力），**管理端的服务运维能力整体缺失** |
| 12 | **MEDIUM** | **VNC Relay 的守护方式被文档写反**：文档反复说 `vnc:ensure-relay` 是「健康检查与自动拉起」，但该命令的类注释明确「**不再注册到心跳任务，仅保留为手工健康检查/故障修复命令**」，且全仓 `grep "vnc:ensure-relay"` 除命令自身外**零注册**。真正的守护是宝塔「进程守护」（`部署与调度指南.md:66`） | `app/Console/Commands/VncRelayEnsureCommand.php:16`（「不再注册到心跳任务，仅保留为手工」）、`:27`；`grep -rn "vnc:ensure-relay" app/ routes/ config/` 除自身外零命中；宝塔守护 `docs/参考资料/运维/部署与调度指南.md:32`、`:66`；文档表述 `CAPABILITY-MATRIX.md:287`、`:294`、`DOMAIN-MODEL.md:521` | P2 若按文档只实现「心跳里调 ensure-relay」就会**误以为已有自愈**，实际没有进程守护 → VNC 进程崩溃后**永久不可用，且无人知道**（没有 liveness 探针覆盖 relay）。这是「上不了线」类 | **未识别（且写反了）**。文档把手工命令说成自愈机制，属**证据误读** |
| 13 | **MEDIUM** | **调度语义里「活动配置的 cron 表达式」在 15 分钟槽位上会漂移**：`AutomationScheduleExpression::resolve` 生成 `HOURLY → '{minute} * * * *'`、`DAILY → '{minute} {hour} * * *'`，而 `CronRule::isDue` 用 `$tick->slotStartedAt`（**已被 floor 到 15 分钟**）去匹配。若运营配置 `billing_maintenance_schedule_time = '00:07:00'`，`normalizeTime` 会因 `minute % 15 !== 0` **静默回退到默认值**，运营以为改了实际没改 | `app/Support/AutomationScheduleExpression.php:58-67`（`sprintf('%d * * * *', $minute)`）、`:91-103`（`isHeartbeatAlignedTime` 要求 `minute % 15 === 0`）、`:104-110`（不合规回退默认）；`CronRule.php:20-25`（用 slotStartedAt）；`TickSlot.php:14-22` | 运营在管理端设「每天 02:07 续费提醒」，系统静默按默认时间跑。不是丢钱，但**账单提醒/催付时点错位**会被用户投诉，且排查极难（无告警） | **未识别**。R-08 只讲了「槽位去重与重启不重置序号」（**这点文档识别正确**，见 §3.4），没提「非 15 分钟对齐配置被静默吞掉」 |
| 14 | **LOW** | **备份能力路由与实现不完全一致**：C-OPS-004 写 `GET /backups/{taskId}/download`，实际是 `GET /database/backups/{taskId}/download`；另 C-OPS-004b 说「旧系统无 restore 验证」，但 C-OPS-004c 又补了 `--restore-dry-run` 覆盖归档物 —— 两条并存容易让人误判覆盖范围 | 矩阵 `CAPABILITY-MATRIX.md:377`、`:378`、`:379`；实际路由 `routes/v2-admin.php:519-522`；`DatabaseArchiveLogsV2Command.php:17` | 低：证据瑕疵，不直接导致事故 | 部分识别（004c 已澄清边界） |
| 15 | **LOW** | **NOT NULL 无默认值列 450 个 / 全库单一排序规则 `utf8mb4_unicode_ci`（112 表无一例外）**：迁移风险中「字符集/排序规则差异」**实际不存在**（好消息），但 450 个 NOT NULL 无默认值列要求 ETL **严格按原值插入、不得省略字段**，文档未提 | `awk` 统计 `docs/DATABASE.md` 字段表：450 列 `可空=否 且 默认值=—`；`grep "^- 排序规则："` → 111/111 均为 `utf8mb4_unicode_ci`（+ 新增 1 张同规则） | 若 ETL 用「只填业务字段」的写法，**任一 NOT NULL 无默认值列都会让整行插入失败**；批量 ETL 会大面积失败。属实现约束，不属数据丢失 | 未识别，但风险等级低（P5 一定会撞上并修） |
| 16 | **LOW** | `docs/DATABASE.md` 自身记录 `1344` 处非空无默认值列是对的，但 **`finance_accounts` 只有一个 FK（users）**，`finance_ledger_entries.account_id → finance_accounts.id RESTRICT`：ETL 必须**先迁 accounts 再迁 entries**，`finance_funding_lots` 同时依赖 accounts + entries，存在**三级插入顺序约束**。文档 R-13 只讲「哪张是真源」，未讲**外键插入拓扑序** | `docs/DATABASE.md` finance_ledger_entries / finance_funding_lots 外键章节；`FinanceLedgerService.php:218-223`（同事务） | ETL 若按「表名字母序」迁移会直接 FK 失败。属实现细节 | 未识别，低风险 |

---

## 3. 五个攻击面结果

### 3.1 数据迁移会炸的地方

**已覆盖（不算打回）**
- `finance_reconciliation_diffs` 7 条存量差异 → R-03、C-FIN-023、QUEUE `P1-ETL-DESIGN` 均明确「必须显式带出、逐条裁决」。✅
- 台账双表并存 733 / 708 → R-13 明确「P1 必须先裁决以哪张为真源」。✅
- `account_type` 归一表 1054 行不记原值 → `DOMAIN-MODEL.md:108` 写得非常清楚（含 down() 不可精确回退、live 分布 cash 722/696）。**这是本轮文档质量最高的一条**。✅
- `refunds` 旧表 3 行 → R-11 给了完整迁移语义（`funds_moved=0` + `data_origin=legacy_manual_mark`）。✅
- 迁移工具绕过唯一写口 → R-10 已识别并要求独立 `cmd/etl`。✅
- 热备列漂移 → R-04 + R-14，处置明确。✅

**未覆盖（新发现）**
1. **`user_accounts.referral_*` 四列 = 独立资金真源，未列入 ETL 必迁清单**（见发现 #4）。这是**最可能丢钱**的遗漏：文档反复强调「`finance_accounts` 是唯一真源」，但推荐奖励余额根本不在那张表里。
2. **6 张「功能半死/已移除但仍有数据」的表未登记**（见发现 #10）：`schedule_run_logs`(28,358)、`message_logs`(394)、`message_recipients`(48)、`gateway_logs`(42)、`experience_templates`(5)、`sms_channels`/`sms_channel_routes`。
3. **外键插入拓扑序**（见发现 #16）：`users → finance_accounts → finance_ledger_entries → finance_funding_lots`，`finance_consumptions` 依赖 lots + entries。R-13 未提。
4. **软删表**：`users`、`products`、`coupons`、`content_articles` 有 `deleted_at`；交易四表（`services`/`invoices`/`orders`/`payments`）的软删**已于 2026-10-25 移除**（`2026_10_25_110100_remove_soft_deletes_from_trade_tables.php:10-18`）。**文档未提「哪些表有软删、软删行是否迁」** —— ETL 若按「全量迁移」会把软删用户/商品也迁过去，新系统若无软删语义就等于**复活已删数据**。
5. **孤儿外键**：本轮**未发现**结构性孤儿（0 CHECK，114 FK 全 RESTRICT/SET NULL，无 CASCADE 删除例外），但**未做逐表 `LEFT JOIN ... WHERE IS NULL` 实测**（需连库，超出只读范围）。标注为「未取证」。
6. **字符集/排序规则差异**：**实际不存在**（112 表全部 `utf8mb4_unicode_ci`），可放心。这是好消息，但文档也没写，建议补一句以绝后患。

### 3.2 财务不变量被绕过的路径

**三个「唯一写口」的全仓核查结果：基本成立，但有例外。**
- 业务路径直写 `finance_accounts` / `finance_ledger_entries` / `finance_funding_lots`：**零命中**（除 Models 与只读查询）。✅ 三个写口的声明与代码一致。
- 唯一例外是 `RebuildFinanceLedgerCommand.php:251/307/520/705-709`（delete + insert 全表）——**文档 R-10 已明确识别并给了处置**。✅
- `user_accounts` 的 referral 四列**不在三个写口内**，是并行的第四条资金写路径（见发现 #4）。文档未把「唯一写口」边界说全。

**混合支付预扣后网关失败 + replay 任务挂了** → **BLOCKER**（发现 #2）：无人工补救能力、无告警、矩阵无条目。

**`ack_pending` 有运营界面吗** → **没有，且是 BLOCKER**（发现 #1）：全仓无任何 UI / 路由 / CLI 能解除该状态，且同幂等键永久 409。

**对账差异台账有运营界面吗** → **没有，且是 BLOCKER**（发现 #3）：C-FIN-023 标了 `admin` 触发方，但**零路由**，属证据错误。

### 3.3 能力矩阵遗漏

**已覆盖**：VNC（C-SVC-007）、数据导出/下载（C-OPS-004 备份下载）、服务到期暂停/续费恢复（C-BIL-018、C-PRV-005~008、`service-lifecycle-maintenance` 在 19 任务清单里）。

**未覆盖（新发现）**
1. **会话踢下线/强制登出**：全仓 `grep "logout\|tokens()->delete\|kick"` 仅 `POST /auth/logout`（自己登出）与改密吊销（C-IDN-004b）。**管理员无「强制某用户下线」能力** —— 旧系统也没有，但这是**封禁账号后的必要配套**：`EnsureClientAuthenticated.php:26-28` 只拦「禁用用户」，已登录 token 仍有效直到过期（Sanctum 无 TTL）。新系统 JWT 15min 访问 + 7d refresh，**若无吊销列表覆盖禁用用户，封号后用户可继续刷新 7 天**。矩阵 C-IDN-009 只覆盖管理员被禁用，**未覆盖会员被禁用后的会话失效** → 建议列为 HIGH。
2. **用户封禁/启用的运营能力**：`routes/v2-admin.php` 有 `PATCH /users/{user}/status`，矩阵 **零提及**（grep `禁用会员`/`用户状态` 全 0）。与上一条叠加：**能封号、但封了不生效**。
3. **管理端服务运维 6 组**（transfer / custom-hostnames / refresh-statuses / remote-status / tracking-records / operation-logs）—— 见发现 #11。
4. **流量包购买**（`/services/{id}/traffic-packages*`，client 端 3 条）—— 矩阵 §10 `C-SVC-001~012` **无流量包条目**；`DOMAIN-MODEL.md:273` 提了 `ServiceTrafficPackageService`，但矩阵漏登。用户可在控制台买流量包，这是**直接产生账单的用户可感知能力**。
5. **`GET /services/{id}/module-status`**（客户端）—— 矩阵无。
6. **产品注册表维护**（`/product-registry/types|templates|attribute-schemas|menu-profiles`，admin 端 9 条）—— C-CAT-012/013 只写了「可维护」，但**未覆盖 product-types 的 PUT、menu-profiles 的 PUT、attribute-schemas 的写入**，且 `experience_templates` 表零提及。
7. **商品归属查询**（`GET /products/{product}/owners`）—— 矩阵无。
8. **App 只用端点**：58 条全部命中 `/v2/client/*`，**未发现「只有 App 用」的端点**。反过来 `app_flutter` 未覆盖 SMS/Coupon/Referral/NAT/安全组 —— **文档 §17.5 已准确识别并标注为「不在 App 范围」**。✅ 这一点文档做对了。

### 3.4 常驻进程与运维

**已覆盖（正确）**
- VNC Relay 是独立 WebSocket 进程 → **实证成立**（`VncRelayCommand.php:17-21`；宝塔「常驻 `php artisan vnc:relay`」，`部署与调度指南.md:32`）。✅
- **进程重启后 tick 序号是否重置 → 文档识别正确**：`TileSlot::globalNumber()` = `intdiv(ts, 900) + 1`，**纯时间戳推导，不依赖进程内状态**，重启不重置。R-08 明确写了这一点。✅ 这是本任务要我攻击的点，**文档答对了**。
- 15 分钟槽位去重靠 `schedule_ticks` 唯一索引持久化（`ScheduleTickRepository::firstOrCreateSlot`），跨进程/跨重启有效。✅
- 备份缺 sha256 与恢复演练 → C-OPS-004b + C-OPS-004c 双条，边界清晰（004b 全量备份必须补，004c 归档物已有 dry-run）。✅

**未覆盖（新发现）**
1. **VNC Relay 的「自动拉起」写反了**（发现 #12）：`vnc:ensure-relay` 是**手工命令**，不在心跳里；真正守护靠宝塔进程守护。P2 若照文档实现会做出一个「没有守护的守护」。
2. **四进程守护 / 开机自启 / systemd 单元**：矩阵与 DECISIONS **零提及**。旧系统靠宝塔面板（计划任务 + 进程守护），新系统是 `cmd/{api,worker,scheduler,vnc-relay,etl}` 五个二进制 —— **谁来拉起、谁来做 liveness、重启后谁来自愈**，文档无一处交代。这是「上不了线」级运维缺口。
3. **调度配置时点漂移**（发现 #13）：非 15 分钟对齐的 `hour`/`minute` 被 `normalizeTime` 静默吞掉。R-08 只讲了去重，没讲配置语义。
4. **`SchemaMetadataCache` 进程内缓存的迁移陷阱**：`部署与调度指南.md:129-131` 明确记录了「新增列后常驻 worker 不重启 → 租约静默失效」这个**真实生产事故**。新系统迁 Go 用 sqlc 编译期生成，该问题自然消失，但**文档未提「旧系统此坑在新架构下自动消解」**，也就没把它作为「Go 化收益」登记。属正向遗漏，非风险。

### 3.5 范围决策副作用（重点）

| 子问题 | 结论 | 证据 |
| --- | --- | --- |
| **独立发版权丢失是否记录** | **已记录，但未落任务**（发现 #6）。ADR-001「被放弃的收益」+ R-16 + A-01「残余风险」三处都写了，措辞准确（`console-server.example.com` → 独立 dist）。但**没有 P4 任务去确认「业务到底要不要独立域名」**，也没有「若需要则拆端」的估算。按判定标准算「已识别」，但它把决策成本推给了未来。 | `DECISIONS.md:39-41`、`DOMAIN-MODEL.md:528`、`ASSUMPTIONS.md:48-49` |
| **`product_type` 静态隔离消失后靠什么区分** | **R-15 给了正确答案**（按一级菜单 `first_product_groups.code` 分组 + 前 5 + 「其他服务」），且 C-SVC-001 已同步补充。但 ADR-001 正文仍写「按类型筛选」，**文档自相矛盾**。该字段（`first_product_groups.code`）**已进入 R-15，但未进入能力矩阵作为独立约束条目**。 | `DOMAIN-MODEL.md:527`、`ServiceOverviewService.php:110-111`、`:232`、`DECISIONS.md:41`、`CAPABILITY-MATRIX.md:281` |
| **跨应用 SSO 是否在 identity 覆盖** | **完全没有**（发现 #7）。合并的是 console-v5 与 user-v4；**官网 www 仍是独立站点**，靠 `VITE_SESSION_COOKIE_DOMAIN=.coyjs.cn` 共享 `client_token`。ADR-001 说「跨 SPA 跳转不再必要」是**偷换概念** —— 跳转没了，但**跨站登录态**还在。新方案 JWT + Redis 吊销，若 refresh token 只存 localStorage（非 cookie），www 与 console 将**不再共享登录态**。矩阵 §6 21 条 identity 能力**没有一条跨端**。 | `shared/runtime/session.ts:60-96`；两个 `.env` 的 `VITE_SESSION_COOKIE_DOMAIN=.coyjs.cn`；`DOMAIN-MODEL.md:317`；`DECISIONS.md:31` |

---

## 4. 打回项（文档未记录的风险才打回）

> 只有「文档完全没识别 且 会导致丢钱/丢数据/上不了线」才打回。

| # | 打回项 | 为什么是 BLOCKER | 必须补的动作 |
| --- | --- | --- | --- |
| **B-1** | **`ack_pending` 无解除路径** | 资金已提交但业务未完成，用户永久 409，运营无法核销。这是**丢钱 + 服务不可用**双杀。矩阵 C-FIN-012 只描述状态，没有对应能力条目；无路由、无页面、无 CLI。 | 矩阵新增「管理员可查询并核销 ack_pending 幂等记录」能力（admin，★★）；P1 设计相应端点与审计；P3 实现解除命令（需二次确认 + 双人复核） |
| **B-2** | **混合支付预扣回补失效无人工兜底 + 对账差异台账无运营界面**（合并为一条根因） | 重放任务挂掉 → 用户预扣余额滞留；`finance_reconciliation_diffs` 只写不读。两者叠加意味着**滞留资金永远无人发现**。C-FIN-023 的 `admin` 触发方是**证据错误**（零路由），会误导 P1 以为运营面已存在。 | 矩阵 C-FIN-023 拆成两条：`系统可写入差异`（system）+`管理员可查询/处理差异`（admin，★★）；新增「人工重放滞留预扣」能力；补 `mix-restore-replay` 失败告警（连续 N 次失败 → activity_logs + 管理端红点） |
| **B-3** | **`user_accounts.referral_*` 四列是独立资金真源，未进 ETL 必迁清单、未进「唯一写口」约束** | 推荐奖励余额是**可提现的现金等价物**（`createWithdrawal` 直接扣它）。ETL 若按文档「`finance_accounts` 是真源」的叙事迁表，这四列要么被漏、要么被认为可丢弃。这是**直接丢钱**。且它不走 `FinanceAccountService`，与文档宣称的三写口结构不符。 | `DOMAIN-MODEL.md` §2.1.1 增加一行「推荐奖励子账户（`user_accounts.referral_*`）为独立资金真源，四处余额 + `referral_account_logs` 必须整体迁移」；R-13 扩展为「三张台账 + 一张余额表」；C-FIN-024 升为 ★★ 并注明「独立写口，行锁 + version 乐观锁」 |
| **B-4** | **跨应用单点登录（官网 ↔ 用户中心）完全未覆盖** | 官网是独立部署站点，与 console 靠 `.coyjs.cn` 域 cookie 共享 `client_token`。新系统 JWT 方案若不复刻该语义，**用户在官网登录后进控制台仍需二次登录**，直接伤转化。这是三端范围下**用户可感知的能力丢失**，且矩阵按「三端」盘点却无任何跨端能力条目。 | 矩阵 §6 新增「会员在官网与控制台之间保持单一登录态」（client / system，★★）；DOMAIN-MODEL §3.4 明确新方案如何实现（推荐：refresh token 走 `.{domain}` cookie + HttpOnly，或统一身份子域）；ADR-001「影响」补一句「合并仅涉及 console-v5→user-v4，**www 跨站登录态问题不在本次合并范围内，需单独设计**」 |
| **B-5**（建议打回，若从严） | **VNC Relay 守护方式写反** | 文档三处说 `vnc:ensure-relay` 是「健康检查与自动拉起」，实际它是**手工命令、未注册到心跳**。P2 若照此实现，会做出一个**没有守护的守护**，VNC 进程崩溃后永久不可用且无告警。属「上不了线」（VNC 是 ★★ 核心能力）。 | 修正 `CAPABILITY-MATRIX.md:287/294`、`DOMAIN-MODEL.md:521` 三处措辞为「手工健康检查命令；生产守护由进程管理器（宝塔/systemd）负责」；R-09 补「新系统必须提供 `cmd/vnc-relay` 的进程守护与 liveness 探针，`ensure-relay` 等价物不得作为唯一自愈手段」 |

**合计打回 4 条（B-1~B-4），另 1 条建议打回（B-5）。**

---

## 5. 结论

**verdict: FAIL**

P0 文档在**财务内核建模**上质量很高（`DOMAIN-MODEL.md` §2.1 的不变量、金额精度、幂等语义、`account_type` 归一陷阱、`RebuildFinanceLedger` 的三条规则，都是可以直接拿去写代码的水准），**VNC 独立进程、调度 tick 序号不随重启重置、备份缺 sha256** 这三个我奉命攻击的点，文档全部答对。

但红队视角下有 **4 个 BLOCKER**，全部属于「文档完全没识别 + 会丢钱/上不了线」：

1. **B-1 `ack_pending` 死锁态无解除路径** —— 钱已扣、业务未完成、用户永久 409、运营无界面。
2. **B-2 混合支付回补失效无人工兜底 + 对账差异台账无运营界面** —— 滞留资金无人发现。C-FIN-023 标 `admin` 触发方是**证据错误**。
3. **B-3 `user_accounts.referral_*` 是独立资金真源，未进 ETL 必迁清单** —— 推荐奖励余额（可提现）最可能被漏迁。
4. **B-4 官网 ↔ 用户中心跨应用 SSO 完全未覆盖** —— 三端范围下用户可感知的登录态丢失。

另有 1 条建议打回（**B-5 VNC Relay 守护方式写反**：文档把手工命令说成自愈机制）。

**通过但需注意的**（不打回，已在册）：
- 独立发版权丢失（ADR-001 / R-16 / A-01 三处记录，但**缺 P4 前置确认任务** —— 建议补 QUEUE 一行，不算打回）。
- `product_type` 静态隔离消失后的分类口径（R-15 已给正确答案，但 ADR-001 正文与之矛盾，需同步修订）。
- 台账双表、`account_type` 归一、`refunds` 旧表、迁移工具绕写口、热备漂移 —— **全部已覆盖且处置得当**。
- 字符集/排序规则统一（`utf8mb4_unicode_ci` 112/112），**无差异风险**。

**流程问题（必须指出）**：审查期间文档被并发改写（225→226 条、R-15/R-16 在我第一次读完之后才出现、`C-OPS-004c` 中途新增）。本报告的结论对**落盘时刻（约 01:10）**的版本有效。建议：**冻结文档 → 再跑第二道审查 → 定稿**，否则任何审查都会追不上改写。

**报告写入**：`E:\caiwu\reconstruction\docs\reviews\review-P0-2.md`
