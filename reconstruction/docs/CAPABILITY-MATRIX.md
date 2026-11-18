---
status: passed
updated: 2026-11-19
owner: Claude Code 会话（编排 + 执行）
phase: P0
review: 双审 PASS（review-P0-13.md / review-P0-14.md，2026-11-16）
note: |
  frontmatter 的 status 是「文档交付」的状态，不是「文中每条能力都已实现」。
  本文件是 P0 的能力盘点（只盘点、不写代码）。§19 原本写「P0 整体仍不能判
  PASS … 该步骤尚未执行，故状态为 needs-review」，与 frontmatter 的 passed
  直接矛盾（审计 DOC-CAPMATRIX-SELFCONTRADICT）。2026-11-19 已改写 §19。
---

> **⚠️ 本文件状态的两个维度（不要混为一谈）**
>
> 1. **文档交付**：PASS —— 已在 2026-11-16 经两道冷启动审查
>    （`docs/reviews/review-P0-13.md` / `review-P0-14.md`，verdict 均为 PASS）。
>    审查覆盖的是「能力是否被完整、准确地盘点」，不是「能力是否已实现」。
> 2. **能力实现**：**未完成**。§1-16 每条能力的 `实现` 列为 `待实现`（P0 阶段
>    的真实状态）。当前 10 个业务域有服务层代码、9 个域有 HTTP 入口，但相当一部分
>    能力无路由或无实现——逐项见 `QUEUE.md` 与 `AUDIT-2026-11-18.json`。
>
> **因此：「CAPABILITY-MATRIX 是 PASS」不等于「246 条能力已实现」。**
> 把这两件事混起来的写法，正是审计 `DOC-CAPMATRIX-SELFCONTRADICT` 打中的问题。

# CAPABILITY-MATRIX — 业务能力矩阵

> P0 交付物之一。**只盘点能力，不写代码**。
> 能力 = 「用户能感知的一件事」，**不是接口清单、不是类清单**。
> 每条带 `证据 file:line`；取证覆盖旧后端全部路由、服务、调度、插件与四个旧前端。
>
> **列含义**
> - `触发方`：`admin` / `client` / `site` / `open`（开放 API）/ `scheduler` / `system`
> - `上下文`：对应 `DOMAIN-MODEL.md` 的限界上下文
> - `实现`：`待实现`（P0 阶段全部为待实现，这是事实，不是占位）
> - `验收`：`待验收`
> - `门禁`：是否属于《第八节》切换门禁的核心能力（★ = 必须 E2E / ★★ = 必须 golden case + 双审）

---

## 0. 统计口径与取证基线

| 项 | 实测值 | 证据 |
| --- | --- | --- |
| 后端路由定义总数 | **607** | `v2-admin.php` 385 + `v2-client.php` 165 + `open-v1.php` 37 + `api.php` 20 |
| 管理端权限码 | **80 个常量 / 16 分组** | `app/Support/AdminPermissions.php` |
| Service 类 | **341 个 php 文件 / 23 个一级目录** | `app/Services/**` |
| Controller | 87 个 | `app/Http/Controllers/**` |
| Model | 103 个 | `app/Models/**` |
| 迁移文件 | 152 个 | `database/migrations/**` |
| Artisan 命令 | **107 个** | `app/Console/Commands/**` |
| 定时任务 | **19 核心 + 4 旧 Hook + N 插件任务** | `CoreScheduledTaskProvider.php`、`LegacyScheduleHookTaskProvider.php` |
| 插件 | **21 个 / 7 个域** | `plugins/*/*/config.php` |
| 测试文件 | 284 个 | `backend/tests/**` |
| 数据库表 | **112**（live 实测，`docs/DATABASE.md` 记 111） | 见 `DOMAIN-MODEL.md` §0 F3 |
| 管理端路由 | **81 条静态 path**（另有 1 条模板拼接的 integrations 路径） | `frontend-admin-v4/src/router/modules/admin/*.ts`，`grep -c "path: '"` 实测 |
| 管理端页面 | 70 个 .vue | `src/pages/**` |
| 管理端 E2E | **34 spec** | `frontend-admin-v4/e2e/` |
| 用户中心路由 | **57 条 path** | `frontend-user-v4-console/src/router/modules/client.ts` |
| 用户中心页面 | 68 个 .vue | `src/pages/**` |
| 用户中心 E2E | **22 spec** | `e2e/` |
| 官网页数 | 38 个 .vue / 19 条路由 | `frontend-user-v3-www/src/**` |
| 官网 E2E | **7 spec** | `e2e/` |
| 云服务器控制台 | **缺失**（git 孤立提交 `eeb397b1` 有 205 个文件） | 见 `DOMAIN-MODEL.md` §0 F2 |
| App | 64 个 .dart | `app_flutter/**` |

> **能力总条目数：见各域小计，合计 246 条**（另有 §18 的 8 条补充项未计入，见该节说明）。
> 分配：`finance` 31 / `billing` 38 / `catalog` 24 / `provisioning` 9 / `upstream` 8 / `identity` 26 / `notification` 9 / `ticket` 8 / `content` 10 / `serviceconsole` 17 / `plugin` 6 / `sms` 25 / `marketing` 7 / `referral` 7 / `admin-ops` 13 / `automation` 8。
> 合计校验：31+38+24+9+8+26+9+8+10+17+6+25+7+7+13+8 = **246**（已用 `grep -cE "^\| C-XXX-[0-9]{3}[a-z]? \|"` 逐域实测）。
> **其中 10 条是「新系统必须补齐」而非旧系统已有能力**（红队第 3、4 轮指出原写「两项」是低估）：
>
> | ID | 能力 | 缺口性质 |
> | --- | --- | --- |
> | `C-FIN-012b` | ack_pending 核销 | 旧系统零解除路径 |
> | `C-FIN-015b` | 全站资金流水查询 | 管理端零路由 |
> | `C-FIN-023b` | 对账差异查询/处理 | 只有写入方、无处理方 |
> | `C-BIL-009b` | 滞留预扣手动重放 | 无告警、无人工入口 |
> | `C-BIL-031b` | requires_refund 筛选并退款 | 只打标不退款、无法枚举 |
> | `C-BIL-031c` | 退款回收权益 | TYPE_REVOKE 无调用方，可套利 |
> | `C-BIL-031d` | `requires_refund` 标记生命周期（含退款后清除） | 全仓无 `= false` 清除点，标记永不复位会永久阻断自动续费 |
> | `C-OPS-004b` | 备份 sha256 校验与恢复演练 | 旧备份无校验、无 restore 验证 |
> | `C-OPS-010` | 关键定时任务连续失败告警 | 旧系统失败只回写字段，不告警、不升级 |
> | `C-OPS-011` | 加密列迁移可验证（区分静默退化 / 显式报错） | 旧系统 6 处静默退化会被误判为「没配置」 |
>
> 另 `C-IDN-004b`（改密吊销全部会话）是**旧系统已有但矩阵初版漏记**，不属「补齐」类。

---

## 1. `finance` — 账户 / 台账 / 批次 / 对账（★核心，高风险）

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-FIN-001 | 会员拥有一个按币种隔离的现金账户，可查可用余额与冻结余额 | client / admin | `finance_accounts`（420 行，注释「账户余额的唯一真源」）；`FinanceAccountService.php:123-146` | ★★ |
| C-FIN-002 | 账户余额变动受行锁 + version 乐观锁双层保护，CAS 冲突自动有限重试 | system | `FinanceAccountService.php:158-187`、`:246-256`、`:276-298` | ★★ |
| C-FIN-003 | 每笔余额变动写一条不可修改的台账行，带变动后余额与业务来源 | system | `FinanceLedgerService.php:13-24`、`:170-205`；`finance_ledger_entries`（733 行，注释「只插不改」） | ★★ |
| C-FIN-004 | 台账写入必须与余额、批次在同一事务内提交，任一步失败整体回滚 | system | `FinanceLedgerService.php:218-223`；`FinanceAccountService.php:194-238` | ★★ |
| C-FIN-005 | 每笔入账生成一个资金批次，记录可核销金额与来源血缘 | system | `FundingLotAllocator.php:99-135`；`finance_funding_lots`（91 行） | ★★ |
| C-FIN-006 | 出账按 FIFO 从最早批次扣减，并生成逐批次消费映射 | system | `FundingLotAllocator.php:15-20`、`:29-97`；`finance_consumptions`（128 行） | ★★ |
| C-FIN-007 | 批次不足时拒绝出账（409），不允许「说不清资金来源」的支出 | system | `FundingLotAllocator.php:88-94` | ★★ |
| C-FIN-008 | 撤销出账（预扣释放/支付取消）回补原批次，但不重复计余额 | system | `FinanceLedgerService.php:94-148`；`FundingLotAllocator.php:137-207` | ★★ |
| C-FIN-009 | 「这笔钱确实花掉了、事后退回」与「从未花掉」在账上可区分：前者只写证据链不动批次 | system | `FundingLotAllocator.php:210-274`；`finance_refund_allocations`（0 行） | ★★ |
| C-FIN-010 | 批次剩余合计必须等于账户余额，且可被独立脚本校验 | system | `FundingLotAllocator.php:292-302`（`remainingTotalCents`） | ★★ |
| C-FIN-011 | 财务写操作支持幂等：同键同摘要重放首次结果；同键异摘要 409 不覆盖 | client / admin | `FinanceIdempotencyService.php:16-26`；`finance_operations`（2 行） | ★★ |
| C-FIN-012 | 幂等外壳在业务事务之外；资金已提交但终态记录失败时进入 `ack_pending` 待人工核对 | system | `FinanceIdempotencyService.php:22-32` | ★★ |
| C-FIN-012b | **【新系统必须补齐，红队 B-1】管理员可查询并核销 `ack_pending` 幂等记录（双人复核 + 审计）** | admin | **旧系统完全无此能力**：`grep -rn "ack_pending\|ACK_PENDING" routes/ app/Http/Controllers/` → 零命中；`PruneFinanceOperationsCommand.php:17`、`:47` 明确跳过该状态（永久累积）；同键请求**永远 409**。后果：钱已扣、业务未完成、运营无法核销、用户无法解锁 | ★★ |
| C-FIN-013 | 管理员可手工调增/调减余额，必须留操作人、原因与审计 | admin | `FinanceAccountService::credit/debit`；权限码 `finance.manual_reversal`；`routes/v2-admin.php` FINANCE_MANUAL_REVERSAL 组 | ★★ |
| C-FIN-014 | 会员可查看自己的资金流水（分页、按类型/时间筛选） | client | `routes/v2-client.php:194`（`GET /ledger`）；`ClientLedgerV2QueryService.php` | ★ |
| C-FIN-015 | 管理员可查询财务维度报表（**注意：旧系统无管理端「资金流水」查询路由**，只有 `AdminFinanceQueryService` 的内部方法） | admin | `AdminFinanceQueryService.php:144`（`productIncomeSummary`，**仅有 Service 方法，无 Controller/路由**）；权限 `finance.report` | ★ |
| C-FIN-015b | **【新系统必须补齐】管理员可查询全站资金流水（旧系统只有用户端 `GET /ledger`，管理端零路由）** | admin | `grep -n "ledger" routes/v2-admin.php` → **零命中**；旧管理端仅用户详情页可看单用户流水。运营核查 ack_pending / 对账差异必需此能力 | ★★ |
| C-FIN-016 | 管理员可发起退款，退款走唯一入账通道回到余额 | admin | `InvoiceRefundService.php`、`finance_refunds`（3 行，注释「退款到余额的唯一执行通道」）；权限 `finance.refund` | ★★ |
| C-FIN-017 | 退款与原消费的血缘关系可追溯（分摊到具体消费映射） | system | `finance_refund_allocations`；`FundingLotAllocator.php:210-274` | ★★ |
| C-FIN-018 | 退款有交付守卫：防止退款已发生但服务未回收/重复退款 | system | `RefundDeliveryGuard.php` | ★★ |
| C-FIN-019 | 系统可审计「流水与余额是否一致」，不一致时以非零退出码告警 | system | `finance:audit-ledger-consistency --strict`（`AuditLedgerConsistencyCommand.php:31-37`） | ★★ |
| C-FIN-020 | 系统可审计账户快照余额与账户真源的偏差 | system | `reconcile:account-balance`（`ReconcileAccountBalanceCommand.php:36-40`） | ★★ |
| C-FIN-021 | 系统可审计订单/账单绑定关系与支付状态投影是否漂移 | system | `trade:reconcile-invoice-order` | ★★ |
| C-FIN-022 | 支付域结构缺陷可被只读巡检（三元唯一键覆盖、实收投影漂移、冗余列） | system | `finance:audit-payment-structure` | ★★ |
| C-FIN-023 | 系统可写入对账差异（一条对象一条记录） | **system**（原标 admin 是证据错误） | `finance_reconciliation_diffs`（7 行）；`MixPaymentService.php:233`、`RebuildFinanceLedgerCommand.php:390` 写入；**`grep -rni "reconcil" routes/v2-admin.php` → 零命中** | ★★ |
| C-FIN-023b | **【新系统必须补齐，红队 B-2】管理员可查询并处理对账差异** | admin | **旧系统完全没有**：无路由、无页面。存量 7 条 + 未来所有滞留差异**只有写入方、没有处理方** | ★★ |
| C-FIN-024 | 推荐奖励子账户（冻结/可用/待提现/已提现）各有独立余额与流水，**是独立资金真源** | system | `LedgerConsistencyCheck.php:26-32`；`referral_account_logs`（6 行）；**红队 B-3**：`user_accounts.referral_*` 四列由 `ReferralService` 直接写（`:389`、`:705-706`、`:1117`、`:1129`），不走 `FinanceAccountService`，用行锁 + `UserAccount` version | ★★ |
| C-FIN-025 | 系统可在任意时刻用独立脚本重算余额与台账并比对 | system | 门禁第 3 条要求；旧系统由 6 个审计命令承担（见 `DOMAIN-MODEL.md` §2.1.4） | ★★ |
| C-FIN-026 | 旧列 `user_accounts.cash_balance` 为切换期热备，真源始终是 `finance_accounts` | system | `FinanceAccountService.php:300-330`、`:18-23` | ★★ |
| C-FIN-027 | 管理员可查看充值记录与充值渠道分布 | admin | `GET /finance/recharges`；`recharge_records`（130 行） | ★ |
| C-FIN-028 | 管理员可查看新客日报（**旧「商品收入」报表路由不存在**：`GET /finance/product-income` 无后端路由，前端该路由已 `redirect` 到 `/admin/services`） | admin | `GET /finance/new-customer-daily-summary`（`routes/v2-admin.php:132`，`FinanceMenuController::newCustomerDailySummary`）；**`grep -rn "product-income" routes/` 零命中**；前端 `frontend-admin-v4/src/router/modules/admin/finance.ts:139-149` 是 redirect | ★ |

**未确认**：C-FIN-027 的「充值渠道分布」是否被前端实际消费，未在管理端页面中确认。

---

## 2. `billing` — 订单 / 账单 / 支付 / 充值（★核心，高风险）

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-BIL-001 | 订单是购买契约：记录买什么、金额、优惠、履约状态 | client / admin | `orders`（544 行）；`OrderStatus.php`（0/1/4/5） | ★★ |
| C-BIL-002 | 账单是结算凭证与资金域唯一真源，所有购买/续费/充值/扣款/退款都以账单为入口 | client / admin | `invoices`（3150 行）；`InvoiceType.php`（8 种类型） | ★★ |
| C-BIL-003 | 支付只记真实第三方资金流入；余额/免费/手工开服不得进 `payments` | system | `PaymentBoundaryAuditService.php:15-16`；`payments`（442 行，表注释明确） | ★★ |
| C-BIL-004 | 会员可创建账单（下单）并拿到应付金额 | client | `routes/v2-client.php:185`（`POST /invoices`）；`ClientInvoicePaymentWorkflowService.php:61` | ★★ |
| C-BIL-005 | 会员可用余额支付账单，预扣即写台账并递增实收投影 | client | `BalanceInvoicePaymentService.php:44-52`；`routes/v2-client.php:189` | ★★ |
| C-BIL-006 | 会员可用第三方网关（支付宝）支付账单 | client | `routes/v2-client.php:191`；`GatewayInvoicePaymentService.php` | ★★ |
| C-BIL-007 | 会员可混合支付（余额 + 网关），余额部分预扣、网关部分补足 | client | `MixPaymentService.php:58-140`；`routes/v2-client.php:190` | ★★ |
| C-BIL-008 | 同一张账单的支付受账单级锁保护，不允许交叉并发支付 | system | `MixPaymentService.php:67-68`（`lock:pay:invoice:{id}`） | ★★ |
| C-BIL-009 | 混合支付失败时预扣余额必须回补，且回补失败可重放 | system | `MixPaymentService.php:229-256`（`recordPendingMixRestore`）、`:259-313`（`replayPendingMixRestores`） | ★★ |
| C-BIL-009b | **【新系统必须补齐，红队 B-2】管理员可查看并手动重放滞留的预扣回补** | admin | **旧系统没有**：重放依赖心跳任务 `mix-restore-replay`（`CoreScheduledTaskProvider.php:171`），失败只回写 `details.last_replay_error`（`MixPaymentService.php:300-301`），**不告警、无人工入口、矩阵原无条目**。任务挂掉则用户预扣余额永久滞留 | ★★ |
| C-BIL-010 | 同网关不同通道的待支付单不可互相复用 | system | `MixPaymentService.php:140-144` | ★★ |
| C-BIL-011 | 第三方支付回调可被验签，验签失败不落业务 | system | `routes/v2-client.php:48-53`；`VerifyAlipayCallbackSignature.php`、`VerifyPaymentCallbackSignature.php` | ★★ |
| C-BIL-012 | 回调为未认证入口，但限流在验签之前，防高频刷写 | system | `routes/v2-client.php:45-49` | ★★ |
| C-BIL-013 | 非第三方网关编码的回调直接 404，不进未认证处理链路 | system | `routes/v2-client.php:50-52` | ★★ |
| C-BIL-014 | 每次回调（通知/查询/退款）的验签结果落审计可追溯 | system | `payment_callbacks`（484 行）；`PaymentCallbackProjector.php:14-18` | ★★ |
| C-BIL-015 | 会员可主动查询网关支付状态（不依赖回调） | client | `routes/v2-client.php:192`（`GET /invoices/{id}/pay/alipay/status`） | ★★ |
| C-BIL-016 | 会员可取消未支付账单 | client | `routes/v2-client.php:187`（`POST /invoices/{id}/cancellations`） | ★ |
| C-BIL-017 | 会员可取消未支付订单 | client | `routes/v2-client.php:211`；`OrderService::cancel` | ★ |
| C-BIL-018 | 逾期未支付订单会被系统自动取消 | scheduler | `OrderService::cancelExpiredPendingOrder(s)ForUser`（`:144`、`:194`） | ★ |
| C-BIL-019 | 账单支付成功触发统一编排：履约 → 推荐奖励 → 优惠券 → 管理员通知 → 客户通知 | system | `InvoicePaidOrchestrator.php:60-144` | ★★ |
| C-BIL-020 | 账单已付事件可被订阅方各自处理（履约/通知） | system | `app/Events/InvoicePaid.php`；`app/Listeners/SendInvoicePaidClientNotification.php` | ★★ |
| C-BIL-021 | 升级账单与短信资源包账单不发推荐奖励（历史口径保持一致） | system | `InvoicePaidOrchestrator.php:92-98` | ★★ |
| C-BIL-022 | 账单履约状态可标记 pending/清除，防「已付但未履约」静默丢失 | system | `InvoicePaidOrchestrator.php:73-75`、`:88-90` | ★★ |
| C-BIL-023 | 会员可充值：选择渠道、发起充值、查询充值状态 | client | `routes/v2-client.php:202-204`；`RechargePaymentService.php` | ★★ |
| C-BIL-024 | 充值成功后生成充值记录并桥接到账单与支付 | system | `FinanceDocumentService.php:25-57`（`recordThirdPartyPayment`）、`:58-110`（`recordRecharge`）；`recharge_records` | ★★ |
| C-BIL-025 | 会员可查看自己的订单、账单、支付记录列表与详情 | client | `routes/v2-client.php:183-210` | ★ |
| C-BIL-026 | 目录价还原唯一口径：目录价 = 应付价 + 券减免 + 会员折扣减免，只从账单还原 | system | `Money.php:56-69` | ★★ |
| C-BIL-027 | 会员折扣与优惠券可叠加，且续费不能对折后价二次打折 | system | `Money.php:63-67`；`MemberDiscountResolution.php`、`CouponService.php` | ★★ |
| C-BIL-028 | 管理员可查看订单/账单列表与详情，按类型分（普通/续费/升级/充值） | admin | `routes/v2-admin.php` ORDER_LIST/DETAIL 组；`finance.ts` 路由 6 条 | ★ |
| C-BIL-029 | 管理员可手工录单（补单）与手工建账单，必须留审计 | admin | 权限 `order.manual_entry`、`invoice.manual_entry`；`POST /users/{user}/manual-orders`、`/manual-invoices` | ★★ |
| C-BIL-030 | 管理员可对账单做手工冲正 | admin | 权限 `finance.manual_reversal`；`POST /users/{user}/invoices/{invoice}/manual-reversal` | ★★ |
| C-BIL-031 | 管理员可对订单/账单发起退款 | admin | `POST /orders/{order}/refunds`、`POST /invoices/{invoice}/refunds` | ★★ |
| C-BIL-031b | **【新系统必须补齐，红队 N-2】管理员可筛选 `requires_refund` 账单并一键发起退款** | admin | **旧系统没有**：`RetryFailedProvisionCommand.php:38`、`:47`、`:188-199` 对「已付未履约超时」账单打标，注释明示「**只标记不退款**」；管理端账单列表**无此筛选**、前端零引用。后果：钱收了货没发，系统自己写「转人工退款」但运营无法枚举 | ★★ |
| C-BIL-031c | **【新系统必须补齐，红队 N-3】退款必须触发权益回收（资源包/流量包），防「买包→退款→包还在」套利** | system | 退款白名单含 `UPGRADE`（`InvoiceRefundService.php:91`），而短信包/流量包走 upgrade 类账单；`SmsPackTransaction::TYPE_REVOKE`（`SmsPackTransaction.php:39`）**全仓无调用方**（仅 Resource 文案映射） | ★★ |
| C-BIL-031d | **【新系统必须补齐，红队 N-7】`requires_refund` 标记须有完整生命周期：打标 → 处理中 → 已退款/已冲抵 → 清除** | system / admin | `requires_refund` 写入方：`RetryFailedProvisionCommand.php:203`、`OrderService.php:79-85`（**确定路径**：先打标再置 CANCELLED；注释解释「保持 PAID 只打标」以免悬空收款）。**但全仓无 `requires_refund = false` 的清除写入点** → 标记永不复位会**永久阻断 `AutoRenewService`**。且 `InvoiceRefundService.php:225-227` 要求订单 PAID 才可退款，与「订单已 CANCELLED」组合时**一键退款不可实现**，须给替代路径（手工冲抵） | ★★ |
| C-BIL-032 | 管理员可手工确认/驳回提现（独立于自动链路） | admin | 权限 `finance.withdraw`；`referral-withdrawals/{id}/payment-confirmations` | ★★ |
| C-BIL-033 | 账单部分已付为派生状态（不落库），按已付投影计算 | system | `InvoiceStatus.php`（`PARTIAL_PAID` 注释「派生展示，不落库」） | ★★ |
| C-BIL-034 | 会员未支付账单可被系统清理/补偿（充值账单补偿） | scheduler | `compensate-recharge-invoices`（`CoreScheduledTaskProvider.php:368`）；`CompensateRechargeInvoicesCommand` | ★ |

---

## 3. `catalog` — 商品 / 定价 / 分组 / 发布（支撑）

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-CAT-001 | 管理员可增删改查商品，含分类、定价、库存、上游绑定、开通策略 | admin | `routes/v2-admin.php` PRODUCT_LIST/MANAGE 组；`ProductAdminService.php` | ★ |
| C-CAT-002 | 商品支持一级/二级/三级分组树，可排序、可批量调整 | admin | `first/second/third_product_groups`（6/15/25）；`ProductGroupHierarchyService.php`；`GET /product-groups/tree` | ★ |
| C-CAT-003 | 管理员可维护产品类型（业务类型即能力契约） | admin | `product_types`（8 行）；`ProductTypeService.php`；`GET/POST /product-types` | ★ |
| C-CAT-004 | 商品可按类型做批量分类调整、拆分预览、拆分执行 | admin | `POST /products/category-batches`、`/products/split-previews`、`/products/splits` | ★ |
| C-CAT-005 | 商品可批量生成开通主机名 | admin | `POST /products/provision-hostname-batches`；`ProvisionPlanBuilder.php`、`GeneratesProvisionHostname.php` | ★ |
| C-CAT-006 | 商品可恢复（软删恢复）与强制操作 | admin | `POST /products/{product}/restorations`、`/products/{product}/force` | ★ |
| C-CAT-007 | 商品发布包是不可变配置快照，是发布/灰度/回滚的唯一单元 | admin | `product_releases`（129 行） | ★ |
| C-CAT-008 | 发布流程有审批：编辑与发布分权，决策 append-only | admin | `approval_requests`（0 行）；权限 `release.approve`；`POST /product-approvals/{id}/approvals` | ★ |
| C-CAT-009 | 发布支持灰度：白名单、分群、百分比，稳定哈希命中 | admin | `release_rollouts`（0 行） | ★ |
| C-CAT-010 | 发布/回滚有 append-only 事件账本可举证 | admin | `release_events`（131 行，注释「append-only，无删除入口」） | ★ |
| C-CAT-011 | 管理员可对发布包提交、发布、回滚 | admin | `POST /product-releases/{release}/submissions`、`/publications`、`/rollouts`；`POST /products/{product}/release-rollbacks` | ★ |
| C-CAT-012 | 管理员可维护品类属性 Schema（按产品类型版本化） | admin | `catalog_attribute_schemas`（0 行）；`GET/POST /product-registry/attribute-schemas/{code}` | ★ |
| C-CAT-013 | 管理员可维护控制台模板注册与菜单模板 | admin | `GET/POST /product-registry/templates`、`/product-registry/menu-profiles/{customerType}` | ★ |
| C-CAT-014 | 管理员可维护 CPU 型号目录与实例规格目录 | admin | `GET/POST /cpu-model-catalog`、`/instance-spec-catalog` | ★ |
| C-CAT-015 | 管理员可维护 OS 选项 | admin | `GET /os-options` | ★ |
| C-CAT-016 | 商品可绑定会员等级折扣（保留比例制，90 表示九折） | admin | `member_level_group_discounts`（0 行）；`MemberGroupDiscountService.php` | ★ |
| C-CAT-017 | 管理员可维护营销产品组（为会员折扣等规则提供商品分组） | admin | `marketing_product_groups`、`marketing_product_group_items`（0/0）；`GET/POST /marketing-product-groups` | ★ |
| C-CAT-018 | 商品可快照上游配置与库存（批量拉取） | admin / system | `ProvidesConsoleCatalog::fetchBatch*`；`ProductSyncService.php`；`POST /products/traffic-package-pulls` | ★ |
| C-CAT-019 | 商品详情可展示完整路径与显示名（多级分组拼接） | site | `ProductFullPathResolver.php`、`ProductDisplayNameResolver.php` | ★ |
| C-CAT-020 | 公开站点可浏览商品分组、商品列表、商品详情、实时库存 | site | `routes/api.php:20-31`；权限 `site.view` | ★ |
| C-CAT-021 | 公开站点可对商品询价（含配置项） | site | `POST /v2/site/products/{product}/quote`；`SiteProductQuoteService.php` | ★ |
| C-CAT-022 | 公开站点可获取购买上下文（登录态、限购、配置项） | site | `GET /v2/site/product-purchase-context` | ★ |
| C-CAT-023 | 公开站点可浏览短信资源包货架（未登录可见价格与条数） | site | `GET /v2/site/sms-packages`；`SmsCatalogController` | ★ |
| C-CAT-024 | 商品可绑定上游商品并同步（含配置模板） | admin | `product_upstream_bindings`（134 行）；`GET /suppliers/{supplier}/products`、`/config-template` | ★ |

---

## 4. `provisioning` — 开通 / 续费 / 升降配（支撑）

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-PRV-001 | 账单支付成功后自动开通服务（或对已存服务执行履约） | system | `ProvisionService.php:102-205`；`InvoicePaidOrchestrator.php:83-98` | ★★ |
| C-PRV-002 | 开通有租约机制，防并发重复开通 | system | `ProvisionService.php:680-783`（acquire/renew/release） | ★★ |
| C-PRV-003 | 每次开通尝试留证据（请求应答摘要、错误） | system | `service_provision_attempts`（4180 行） | ★★ |
| C-PRV-004 | 开通失败可重试，且重试不产生重复服务 | system | `ProvisionService::retryFailedProvision`（`:206`） | ★★ |
| C-PRV-005 | 会员可预览续费价格（多计费周期、会员折扣、续费券） | client | `ServiceRenewService::previewForUser`（`:103`）；`GET /services/{id}/renewals` | ★★ |
| C-PRV-006 | 会员可创建续费订单并支付 | client | `POST /services/{id}/renewals`；`ServiceRenewService` | ★★ |
| C-PRV-007 | 会员可开启/关闭自动续费；系统按余额充足度自动续费 | client / scheduler | `PUT /services/{id}/renewals/auto`；`service-auto-renew`（`CoreScheduledTaskProvider.php:39-57`）；`AutoRenewService.php` | ★★ |
| C-PRV-008 | 续费履约状态机（pending/processing/succeeded/failed）防重复履约 | system | `ServiceRenewService.php:48-58` | ★★ |
| C-PRV-009 | 会员可预览与购买升降配（含报价、促销码、建单、履约） | client | `ServiceUpgradeService.php:49-149`、`:337-418`；`POST /services/{id}/upgrades/{quotes,orders}` | ★★ |

---

## 5. `upstream` — 上游供应商对接（支撑）

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-UPS-001 | 管理员可维护供应商（编码、联系方式、启用状态、优先级） | admin | `suppliers`（2 行）；`GET/POST /suppliers`；权限 `supplier.manage` | ★ |
| C-UPS-002 | 供应商可绑定插件实例与环境/优先级/连通状态 | admin | `supplier_plugin_bindings`（2 行）；`GET /suppliers/{supplier}/tasks` | ★ |
| C-UPS-003 | 可查询供应商余额 | admin | `GET /suppliers/{supplier}/balance` | ★ |
| C-UPS-004 | 服务可批量同步上游状态 | system | `ProvidesStatusSync::syncServiceStatuses`；`ServiceStatusSyncService.php` | ★ |
| C-UPS-005 | 服务可同步运行态快照（状态、资源、指标） | system | `service_runtime_snapshots`（201 行） | ★ |
| C-UPS-006 | 服务连接凭据可加密快照并探测 | system | `service_connection_snapshots`（195 行） | ★ |
| C-UPS-007 | 上游鉴权可定时刷新（API 驱动） | scheduler | `ProvidesScheduledAuthRefresh` | ★ |
| C-UPS-008 | 上游定时任务可注册（商品配置同步、开通重试、状态同步） | scheduler | `UpstreamScheduledTaskProvider.php`；`ProductUpstreamConfigSyncTask`、`ProvisionRetryFailedTask`、`ServiceStatusSyncTask` | ★ |

**未确认**：C-UPS-007 的具体刷新周期与失败退避策略，代码中未找到统一实现（`ProvidesScheduledAuthRefresh` 是空接口声明，实现散落各插件）。

---

## 6. `identity` — 用户 / 会话 / 鉴权 / RBAC（高风险）

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-IDN-001 | 会员可注册、登录、登出 | client | `routes/v2-client.php:33-34`、`:74`；`ClientLoginFlowService.php` | ★ |
| C-IDN-002 | 会员可用手机验证码 / 邮箱验证码登录 | client | `POST /auth/phone-code`、`/auth/email-code`、`/auth/login-by-code` | ★ |
| C-IDN-003 | 会员可重置密码（凭验证码） | client | `POST /auth/reset-password` | ★ |
| C-IDN-004 | 会员可维护资料、密码、手机、邮箱（绑定需二次验证） | client | `PUT /auth/profile`、`/auth/phone`、`/auth/email`、`/auth/phone/verify-bound-code` | ★ |
| C-IDN-004b | **改密码会吊销该用户全部会话 token，并写安全审计 + 可发安全告警** | client / system | `AuthService.php:659`（`$lockedUser->tokens()->delete()`）、`:661-670`（审计 `security.password.update`）、`:673-679`（安全告警） | ★★ |
| C-IDN-005 | 会员可配置通知偏好与支付宝收款账号 | client | `GET/PUT /auth/notification-preferences`、`/auth/alipay-account` | ★ |
| C-IDN-006 | 管理员登录需双因素第二步（TOTP），且各自限流 | admin | `routes/v2-admin.php:55-58`、`:61-70`；`AdminMfaService.php` | ★★ |
| C-IDN-007 | 管理员可绑定/解绑 MFA；解绑被单独限流 | admin | `POST /auth/mfa/{setup,enable,disable}` | ★★ |
| C-IDN-008 | 管理员权限按 80 个权限码校验，16 个业务分组 | admin | `AdminPermissions.php`；`CheckPermission.php:15-33` | ★★ |
| C-IDN-009 | 被禁用的管理员账号被拒绝（403） | admin | `CheckPermission.php:24-26` | ★★ |
| C-IDN-010 | 角色可定义权限集合，可复制角色 | admin | `roles`（4 行）；`GET/POST /roles`、`POST /roles/{role}/copies` | ★★ |
| C-IDN-011 | 管理员账号可增删改、启停、重置密码 | admin | `GET/POST /staff`、`PUT /staff/{staff}/status`、`POST /staff/{staff}/password-resets` | ★★ |
| C-IDN-012 | 权限目录可被查询（分组、风险档、是否高危） | admin | `PermissionCatalogService.php:15-56`；`GET /permissions` | ★★ |
| C-IDN-013 | 管理端每条路由都必须挂权限中间件，否则 CI 失败 | system | `AuditAdminRoutePermissionsCommand.php` | ★★ |
| C-IDN-014 | 管理员可「以用户身份登录」（login-as），凭一次性交换码 | admin | 权限 `user.login_as`；`POST /users/{user}/login-as`、`POST /auth/login-as/exchange` | ★★ |
| C-IDN-015 | 会员自助管理开放 API 密钥（明文只出现一次） | client | `api_keys`（0 行）；`routes/v2-client.php:167-174` | ★★ |
| C-IDN-016 | 开放 API 用 HMAC-SHA256 签名鉴权，9 步判定顺序固定 | open | `AuthenticateOpenApi.php:25-40`（规范串与判定顺序） | ★★ |
| C-IDN-017 | 验签先于 nonce 消费，防错签名抢占 nonce 造成 DoS | open | `AuthenticateOpenApi.php:37-38`（签名先于 nonce） | ★★ |
| C-IDN-018 | 验签失败对外统一错误码，真实原因只进日志 | open | `AuthenticateOpenApi.php:39-40`（统一 40100） | ★★ |
| C-IDN-019 | 开放 API 按 scope 授权（service/network/billing/key/sms 共 8 个） | open | `routes/open-v1.php` 8 个 scope 组 | ★★ |
| C-IDN-020 | 开放 API 调用记录留痕（90 天，每日清理） | open | `api_call_logs`（30 行）；`open-api-call-log-prune` | ★★ |
| C-IDN-021 | 客户类型（个人/企业/渠道）决定控制台菜单下发键 | client | `CustomerMenuProfile.php:24-29`、`:76-99`；`GET /menu` | ★★ |
| C-IDN-022 | 多前端共享登录态（同主域 Cookie，`client_token`；含 idle 超时与活动续期） | client | `shared/runtime/session.ts:3-13`（`cookieDomain` 说明）、`:31-47`（XSS 残余风险与 SameSite 选择依据）；`frontend-user-v4-console/src/app/runtime/session.ts:6`（`tokenKey: 'client_token'`） | ★★ |
| C-IDN-023 | **【红队 B-4】会员在官网与控制台之间保持单一登录态（跨站 SSO）** | client / system | 现状靠同主域 Cookie：`frontend-user-v3-www/.env:5` 与 `frontend-user-v4-console/.env:6` 均为 `VITE_SESSION_COOKIE_DOMAIN=.coyjs.cn`；`shared/runtime/session.ts:60-96`。**原矩阵 21 条 identity 能力一条都未覆盖跨端**。新系统 JWT 方案若 refresh token 只存 localStorage，将丢失该能力 | ★★ |
| C-IDN-024 | **【红队发现】管理员可禁用/启用会员账号** | admin | `PATCH /users/{user}/status`（`routes/v2-admin.php:163`，`UserController::updateStatus`）；权限 `user.manage`。**原矩阵零提及** | ★★ |
| C-IDN-025 | **【红队发现】会员被禁用后，其已签发的会话应在下一次请求即失效** | system | 旧系统**有** token 过期与空闲超时（`config/sanctum.php:6` `expiration=1440` 分钟=24h；`AppServiceProvider.php:144-166` idle 超时自动 `delete()`），但**封禁动作本身不吊销已签发 token**：`EnsureClientAuthenticated.php:26-28` 只在下次请求时拒绝（403），token 本身仍有效。新系统 JWT 若不在禁用时把用户加入吊销列表，最长仍可存活至 refresh token 到期（7d）。**注：不是「Sanctum 无 TTL」——它有 24h 过期与 idle 超时；缺的是「禁用即吊销」** | ★★ |

**未确认**：C-IDN-001 注册是否强制邮箱验证；`EnsureEmailIsVerified` 中间件存在但路由未挂载（`routes/v2-client.php` 中无该中间件）。

---

## 7. `notification` — 消息 / 邮件 / 站内信

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-NTF-001 | 业务事件可发布为消息，按场景目录校验受众与变量 | system | `MessagePublisher.php:16-57` | ★★ |
| C-NTF-002 | 消息投递任务与业务事务同事务落库（事务 Outbox） | system | `MessageRepository.php:19`、`:54-55`；`message_deliveries`（91 行） | ★★ |
| C-NTF-003 | 投递任务有租约状态机：认领、完成、过期回收 | system | `MessageRepository.php:120-280` | ★★ |
| C-NTF-004 | 数据库是待投递队列真源，Redis 只是加速通道 | system | `routes/console.php:58-63`；`messages:dispatch` | ★★ |
| C-NTF-005 | 每条消息可有多渠道（站内/邮件/短信）与多次尝试记录 | system | `message_scene_templates`（100 行）、`message_delivery_attempts`（58 行） | ★★ |
| C-NTF-006 | 会员可查看站内通知、未读数、标记已读 | client | `user_notifications`（548 行）；`routes/v2-client.php:222-226` | ★ |
| C-NTF-007 | 会员可查看消息 Feed 与未读数 | client | `GET /notifications/feed` | ★ |
| C-NTF-008 | 管理员可维护通知模板（按渠道、变量、场景关联） | admin | `notification_templates`（93 行）；`GET/POST /notification-templates` | ★ |
| C-NTF-009 | 管理员可维护消息场景配置（接收组、渠道策略，加密保存） | admin | `message_configurations`（33 行）；`GET/POST /message-scenes`、`/message-scenes/batch` | ★ |

---

## 8. `ticket` — 工单

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-TKT-001 | 会员可提交工单（含图片上传） | client | `tickets`（83 行）；`routes/v2-client.php:278-279` | ★ |
| C-TKT-002 | 会员可回复工单、召回自己的回复 | client | `POST /tickets/{id}/replies`、`/replies/{reply}/recalls` | ★ |
| C-TKT-003 | 会员可关闭与重开工单 | client | `POST /tickets/{id}/closures`、`/reopen` | ★ |
| C-TKT-004 | 会员可查看工单列表与详情 | client | `GET /tickets`、`GET /tickets/{id}` | ★ |
| C-TKT-005 | 管理员可查看工单列表、详情、回复 | admin | 权限 `ticket.list`、`ticket.reply`；`routes/v2-admin.php` TICKET_REPLY 组 | ★ |
| C-TKT-006 | 管理员可指派工单给客服、关闭/重开、召回回复 | admin | `POST /tickets/{ticket}/assignment`、`/closures`、`/reopen`、`/replies/{replyId}/recalls` | ★ |
| C-TKT-007 | 管理员可查工单统计摘要 | admin | `GET /tickets/summary`；权限 `ticket.list` | ★ |
| C-TKT-008 | 工单长期无响应可被系统自动关闭 | scheduler | `ticket-auto-close`（`CoreScheduledTaskProvider.php:309`） | ★ |

---

## 9. `content` — 内容 / 公告 / 媒体库 / 站点

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-CNT-001 | 管理员可维护文章分类与文章（公告/帮助），含发布状态与置顶 | admin | `content_articles`（14）、`content_categories`（4）；权限 `content.manage/list` | ★ |
| C-CNT-002 | 管理员可维护媒体库（上传、分组、引用查询） | admin | `media_files`（13 行）；`GET/POST /media-files`、`/references` | ★ |
| C-CNT-003 | 媒体库支持本地/远程存储驱动与双向迁移（带进度） | admin | `MediaMigrationService.php`；`GET /media-storage-drivers`、`POST /media-migrations` | ★ |
| C-CNT-004 | 管理员可配置站点首页 Hero | admin | `HomeHeroService.php`；`GET/PUT /site/home-hero` | ★ |
| C-CNT-005 | 公开站点可获取站点配置与首页聚合数据 | site | `GET /v2/site/config`、`/v2/site/home` | ★ |
| C-CNT-006 | 公开站点可浏览公告与帮助文章（列表/详情） | site | `GET /v2/site/notices`、`/help-articles` | ★ |
| C-CNT-007 | 会员可查看公告、未读数、标记已读 | client | `notice_reads`（325 行）；`routes/v2-client.php:215-221` | ★ |
| C-CNT-008 | 公开站点可获取内容概览 | site | `GET /v2/site/content/overview` | ★ |
| C-CNT-009 | 官网强 SEO：sitemap / robots / prerender / 预算校验 | site | `frontend-user-v3-www/package.json:9`（build 链含 generate-sitemap + prerender + check-budget）；`scripts/generate-sitemap.mjs`、`prerender-www.mjs` | ★★ |
| C-CNT-010 | 官网有 SEO 落地页（云服务器/高防/香港/美国/云电脑） | site | `frontend-user-v3-www/src/pages/website/seo-landing/pages/*.vue`（5 个） | ★★ |

---

## 10. `serviceconsole` — 用户服务控制台

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-SVC-001 | 会员可查看服务列表与分组概览（**按一级菜单 code 分组，非 product_type**；前 5 个可见菜单 + 「其他服务」兜底） | client | `GET /services`、`GET /services/grouped-overview`；`ServiceOverviewService.php:231-250`（注释：「两个一级菜单同为 `cloud_server` 时不得被合并」）、`:56`、`:214` | ★ |
| C-SVC-002 | 会员可查看服务详情与配置 | client | `GET /services/{id}`、`/config`；`ServiceDetailService.php` | ★ |
| C-SVC-003 | 会员可修改服务名称与备注 | client | `PUT /services/{id}/name`、`/remark` | ★ |
| C-SVC-004 | 会员可查看电源状态、执行开机/关机/重启 | client | `GET /services/{id}/power-status`、`POST /power-actions`；`ServicePowerService.php` | ★★ |
| C-SVC-005 | 会员可重置服务密码（限流） | client | `POST /services/{id}/password-resets`；`ServicePowerService` | ★★ |
| C-SVC-006 | 会员可查看可重装系统并执行重装 | client | `GET /services/{id}/reinstallations/options`、`POST /reinstallations` | ★★ |
| C-SVC-007 | 会员可通过 VNC 连接服务（一次性 token；**Relay 为独立 WebSocket 常驻进程，守护靠进程管理器而非心跳**） | client / system | `GET /services/{id}/vnc`、`GET /vnc-tokens/{token}`；`ServiceVncService.php`、`VncOriginPolicy.php`；`vnc:relay`（`VncRelayCommand.php:17-21`）；`vnc:ensure-relay` 是**手工**命令、**未注册到心跳**（`VncRelayEnsureCommand.php:14-16`），生产守护靠宝塔/systemd | ★★ |
| C-SVC-008 | 会员可查看监控图表（单点与批量） | client | `GET /services/{id}/monitor`、`/monitor/batch` | ★ |
| C-SVC-009 | 会员可查看服务连接信息与运行态 | client | `GET /services/{id}/connection`、`/runtime` | ★ |
| C-SVC-010 | 会员可管理 NAT 端口转发（增删查） | client | `GET/POST/DELETE /services/{id}/nat-forwardings`；`ServiceNatService.php` | ★★ |
| C-SVC-011 | 会员可管理安全组与规则（建组、应用、加删规则） | client | `/services/{id}/security-groups/**`；`ServiceSecurityGroupService.php` | ★★ |
| C-SVC-012 | 每个服务可计算「允许哪些动作」（fail-closed，未知模板一律不可用） | system | `ConsoleActionPolicy.php:16-33`、`:60-80`；`GET /services/{id}` 返回 `allowed_actions` | ★★ |
| C-SVC-013 | **【红队发现】会员可查看与购买流量包（报价 → 建单 → 履约）** | client | `routes/v2-client.php:240-242`（`GET /traffic-packages`、`POST /quote`、`POST /orders`）；`ServiceTrafficPackageService.php`。**原矩阵 §10 无此条**，但它直接产生账单 | ★★ |
| C-SVC-014 | **【红队发现】会员可查看服务模块状态** | client | `GET /services/{id}/module-status`（`routes/v2-client.php:249`） | ★ |
| C-SVC-015 | **【红队发现】管理员可将服务转移给其他会员（改持有人，重写口）** | admin | `POST /users/{user}/services/{service}/transfers`（`routes/v2-admin.php:171`）；`UserServiceController.php:132`。涉及资金归属与合同主体，**原矩阵缺失** | ★★ |
| C-SVC-016 | **【红队发现】管理员可批量维护服务自定义主机名、批量刷新状态、查远程状态** | admin | `POST /services/custom-hostnames/batch`（`:166`）、`POST /users/{user}/services/refresh-statuses`（`:168`）、`GET .../remote-status`（`:151`） | ★ |
| C-SVC-017 | **【红队发现】管理员可维护服务跟踪备注（含截图）与查服务级操作日志** | admin | `GET/POST .../tracking-records`（`:154`、`:177`）；`GET .../operation-logs`（`:153`）；表 `service_tracking_records` | ★ |

**已确认（原「未确认」已撤销）**：VNC Relay **是**独立常驻进程，见 `vnc:relay`（`app/Console/Commands/VncRelayCommand.php:17-21`）与 `vnc:ensure-relay`（`VncRelayEnsureCommand.php:23-27`）。任务文档的四常驻进程假设成立。

---

## 11. `plugin` — 插件运行时（高风险）

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-PLG-001 | 管理员可查看插件清单、能力、安装/启用状态 | admin | `integration_plugins`（9 行）；`GET /integration-plugins`、`/schema` | ★★ |
| C-PLG-002 | 管理员可配置插件（敏感字段加密，只返回「是否已配置」与脱敏预览） | admin | `integration_plugin_configs`（8 行）；`GET/PUT /integration-plugins/{plugin}/config`、`/secrets/{key}`；权限 `integration_plugin.secret_reveal` | ★★ |
| C-PLG-003 | 管理员可启用/禁用插件、升级、扫描 | admin | `PUT /integration-plugins/{plugin}/status`、`POST /upgrades`、`/integration-plugin-scans` | ★★ |
| C-PLG-004 | 插件清单可被篡改检测（sha256 指纹 + mtime 缓存） | system | `PluginPackageHasher.php`；`integration_plugins.manifest_hash` | ★★ |
| C-PLG-005 | 插件调用留运行日志（入参摘要、耗时、结果） | system | `integration_plugin_runtime_logs`（28405 行） | ★★ |
| C-PLG-006 | 插件可按域绑定到业务对象（供应商/商品/服务/短信驱动等） | admin | `integration_plugin_bindings`（10 行）；`GET /integration-plugins/{plugin}/tasks` | ★★ |

---

## 12. `sms` — 商品化短信（高风险）

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-SMS-001 | 会员拥有短信账户，承载按量开通、观察期与租户级配置 | client / admin | `sms_accounts`（1 行）；`SmsAccount.php` | ★★ |
| C-SMS-002 | 会员可在线测试发送（服务端硬限 10 个号码） | client | `routes/v2-client.php:102-105`；`SmsSendService::CONSOLE_TEST_MAX_PHONES` | ★★ |
| C-SMS-003 | 会员可提交短信签名，经状态机审核后可用 | client | `sms_signatures`（1 行）；`routes/v2-client.php:108-120`；`SmsSignatureService.php` | ★★ |
| C-SMS-004 | 会员可修改签名，改名/改通道即重置审核态 | client | `SmsSignatureService::updateForUser`（`:179`）；重置块 `:241-268` | ★★ |
| C-SMS-005 | 会员可下线签名 | client | `POST /signatures/{id}/offlinings` | ★★ |
| C-SMS-006 | 会员可手动同步签名上游审核状态 | client | `POST /signatures/{id}/upstream-syncs` | ★★ |
| C-SMS-007 | 会员可提交短信模板，经状态机审核后可用（状态机与签名同构） | client | `sms_templates`（29 行）；`routes/v2-client.php:123-134` | ★★ |
| C-SMS-008 | 会员可使用平台预置模板（免审核） | client | `GET /templates/platform`；`sms_templates.is_platform`（`2026_11_15_000003_create_sms_templates_table.php:33`，注释「是否平台预置免审核模板」）；平台模板 CRUD 迁移 `2026_11_15_000006_seed_platform_sms_templates.php` | ★★ |
| C-SMS-009 | 会员可购买资源包（货架、建单、支付） | client | `sms_package_skus`（1 行）；`routes/v2-client.php:143-147`；`SmsPackageService` | ★★ |
| C-SMS-010 | 资源包按 FEFO 扣减，可用性以过期时间为准不看状态 | system | `SmsPackageService.php:17-25`、`:46-55` | ★★ |
| C-SMS-011 | 资源包流水只增，可任意时刻重算剩余对账 | system | `SmsPackageService.php:24-25`；`sms_pack_transactions`（0 行） | ★★ |
| C-SMS-012 | 会员可查看资源包流水 | client | `GET /packages/{id}/transactions` | ★ |
| C-SMS-013 | 会员可查看发送批次与号码级明细（状态、拦截原因、计费条数） | client | `sms_messages`（0）、`sms_message_recipients`（0）；`GET /messages`、`/messages/{id}/recipients` | ★★ |
| C-SMS-014 | 会员可查发送聚合指标 | client | `GET /messages/aggregates`；`SmsQueryService.php` | ★ |
| C-SMS-015 | 按「受理成功条数」计费；上游 blocked/failed 不计平台费 | system | `SmsSendService.php:35-36` | ★★ |
| C-SMS-016 | 短信按量扣费落独立账，关联台账行，可对账与冲正 | system | `sms_payg_charges`（0 行）；`SmsSendService` 第 ⑧ 步 | ★★ |
| C-SMS-017 | 防刷（逐号拦截）可配置，命中原因可解释 | client | `sms_guard_events`（0 行）；`SmsGuardService.php`；`GET/PUT /settings/anti-abuse` | ★★ |
| C-SMS-018 | 防刷非提供商名单与租户级规则合并 | system | `SmsSignatureBlacklistService.php`；`sms_signature_blacklists` | ★★ |
| C-SMS-019 | 智能检查（只告警不阻断，且不在发送主链路） | system | `SmsAnomalyService.php`；`sms_anomaly_events`（0 行）；`SmsSendService.php:32-34` | ★★ |
| C-SMS-020 | 会员可配置智能检查阈值并查看触发事件 | client | `GET/PUT /settings/smart-check`、`GET /smart-check/events` | ★★ |
| C-SMS-021 | 会员可查接入信息（只读） | client | `GET /access-info` | ★ |
| C-SMS-022 | 管理员可调整租户短信账户（按量开关、计费状态、单价规则、通道选择） | admin | `SmsAccountController::update`；权限 `sms_account.manage` | ★★ |
| C-SMS-023 | 管理员可发放/调整资源包（留审计） | admin | `POST /sms/accounts/{user}/package-grants`；权限 `sms_package.adjust` | ★★ |
| C-SMS-024 | 管理员可审核/驳回/下线签名与模板，可查全局监控与异常 | admin | 权限 `sms_signature.review`、`sms_template.review/manage`、`sms_monitor.view`；`routes/v2-admin.php` 尾部 43 条 sms 路由 | ★★ |
| C-SMS-025 | **【红队第 3 轮】管理员可维护发信通道与通道路由（或在运维手册明确改为配置驱动）** | admin | `sms_channels`（live 0 行）、`sms_channel_routes` 表存在且 `SmsChannelService.php:36-140` 有解析链（① 租户显式选择 → ② 租户路由 → ③ 全局路由 → **④ 抛 42207 硬失败**；注释 `:20-27` 明示「回落到上游默认通道」是**刻意删除**的有害行为）；**但管理端维护路由已删除**（工作区 `D`：`SmsChannelController.php`）。若不补，上游新增/切换通道只能改库，且通道未配时**短信直接发不出** | ★★ |

---

## 13. `marketing` — 优惠券 / 营销

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-MKT-001 | 会员可领取公开优惠券 | client | `user_coupons`（36 行）；`POST /coupons/{couponId}/claim`；`CouponOwnershipService.php` | ★ |
| C-MKT-002 | 会员可查看自己的优惠券（含状态派生） | client | `GET /coupons`、`/coupons/summary`；`ResolvesCouponDisplayStatus.php` | ★ |
| C-MKT-003 | 管理员可创建/编辑/启停优惠券（门槛、面额、范围、领取使用上限） | admin | `coupons`（3 行）；`PUT /coupons/{coupon}/status`；权限 `coupon.manage` | ★ |
| C-MKT-004 | 管理员可配置发券活动（按星期与触发时刻周期发放） | admin | `coupon_campaigns`（0 行）；`coupon:dispatch-due-campaigns`；`CouponCampaignService.php` | ★★ |
| C-MKT-005 | 高价值券发放需额外权限，留审计 | admin | 权限 `coupon.high_value_grant`；`CouponAdminGuardService.php` | ★★ |
| C-MKT-006 | 管理员可维护券的商品分组范围 | admin | `GET/POST /coupon-product-groups`、`/batch-products` | ★ |
| C-MKT-007 | 优惠券在支付后同步使用状态（走队列） | system | `InvoicePaidOrchestrator.php:101-114`；`SyncInvoiceCouponUsageJob` | ★★ |

---

## 14. `referral` — 推荐 / 提现 / 大使

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-REF-001 | 会员可查看推荐概览、奖励、推荐关系 | client | `referral_rewards`（6 行）；`GET /referral/overview`、`/rewards`、`/direct-referrals` | ★ |
| C-REF-002 | 推荐奖励先冻结，过冻结期后释放为可提现 | system | `referral-release-rewards`（`CoreScheduledTaskProvider.php:58-73`）；`ReferralService::releaseMaturedRewards` | ★★ |
| C-REF-003 | 会员可查看推荐账户流水与提现记录 | client | `referral_account_logs`（6 行）；`GET /referral/account-logs`、`/withdrawals` | ★ |
| C-REF-004 | 会员可申请提现（限流） | client | `POST /referral/withdrawals`；`referral_withdrawals`（0 行） | ★★ |
| C-REF-005 | 管理员可审批/驳回提现、确认打款、标记失败 | admin | 权限 `referral_withdrawal.list`、`finance.withdraw`；`POST /referral-withdrawals/{id}/{approvals,rejections,payment-confirmations,payment-failures}` | ★★ |
| C-REF-006 | 管理员可配置推广大使返利比例 | admin | `promotion_ambassadors`（0 行）；权限 `promotion_ambassador.manage` | ★ |
| C-REF-007 | 管理员可查看推荐奖励总览 | admin | `GET /referral/overview`、`/referral/rewards`；权限 `referral.list` | ★ |

---

## 15. `admin-ops` — 系统设置 / 日志 / 数据库 / 归档（横切但用户可感知）

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-OPS-001 | 管理员可按分组维护系统设置，敏感项脱敏展示 | admin | `settings`（114 行）；`GET/PUT /settings`、`/settings/{group}/secrets/{key}`；权限 `settings.secret_reveal` | ★★ |
| C-OPS-002 | 管理员可查看多通道运行日志（activity/runtime/admin-logins/api/sms/email/tasks/gateway/schedules） | admin | `frontend-admin-v4/src/router/modules/admin/system.ts` 10 条 logs 路由；`activity_logs`（32281 行） | ★ |
| C-OPS-003 | 管理员可查看日志摘要与执行清理（含容量守卫） | admin | `GET /log-summaries/{channel}`、`GET/POST /log-cleanups`；`log-capacity-guard` | ★★ |
| C-OPS-004 | 管理员可查看数据库状态、执行优化、发起备份并下载 | admin | `GET /database/status`、`/optimizations`、`POST /database/backups`、`GET /backups/{taskId}/download`；`DatabaseBackupTaskService.php:17`（mysqldump 子进程，异步） | ★★ |
| C-OPS-004b | **【新系统必须补齐】全量备份的 sha256 校验与恢复演练** | system | 旧全量备份只有 `markCompleted(taskId, filename, sizeBytes)`（`DatabaseBackupTaskService.php:121`），**无 sha256、无 restore 验证**。任务文档第五节要求「导出 → sha256 校验 → 写入审计记录」，门禁第 9 条要求「restore 到临时库并比对」 | ★★ |
| C-OPS-004c | **日志归档物有可恢复性只读校验（旧系统已有，可借鉴到全量备份）** | system / admin | `db:logs:archive-v2 --restore-dry-run --batch-id=<id>`：「按 manifest 只读校验归档物可恢复性，不导入数据」（`DatabaseArchiveLogsV2Command.php:17`、`:40-58`）。**这是旧系统唯一具备「恢复验证」语义的能力**，但只覆盖归档物、不覆盖全量备份 | ★ |
| C-OPS-005 | 日志超保留期可按两阶段归档（暂存导出→校验→发布 manifest→显式清除） | scheduler | `db:logs:archive-v2`（`DatabaseArchiveLogsV2Command.php:14-29`）；`archive_audit_logs`（552 行） | ★★ |
| C-OPS-006 | 归档健康可被巡检，异常记任务失败 | scheduler | `log-archive-health`（`CoreScheduledTaskProvider.php:158`） | ★★ |
| C-OPS-007 | 过期/陈旧记录可被定期清理 | scheduler | `stale-record-prune`（`:295`）；`StaleRecordPruneService.php` | ★★ |
| C-OPS-008 | 管理员需能从数据库版本账本看到当前版本 | admin | `system_installation`（0 行） | ★ |
| C-OPS-009 | 操作审计 append-only，保留 ≥1 年且可查询 | system / admin | `activity_logs`（32281 行）；权限 `log.list` | ★★ |
| C-OPS-010 | **【新系统必须补齐，红队 B-2】关键定时任务连续失败必须告警（审计 + 管理端提示）** | system | **旧系统没有**：`mix-restore-replay` 等关键任务失败只回写 `details.last_replay_error`（`MixPaymentService.php:300-301`），不告警、不升优先级、无管理端红点。任务长期失败时滞留资金无人发现 | ★★ |
| C-OPS-011 | **【新系统必须补齐，红队 N-1/N-6】加密列迁移必须可验证：区分「静默退化」与「显式报错」两类失败姿态** | system | 实测 `grep -rln "Crypt::encryptString" app/ --include=*.php` = **14 个文件**（详见 `DOMAIN-MODEL.md` R-23 的 ①~⑩），含 `admin_users.mfa_secret`。**静默退化类 7 处**（解密失败返回空值，会被误判为「本来没配置」）：`Setting` 空串、`LegacyEncrypted` **回退密文**（最难排查）、`PluginConfigRepository` `[]`、`UpstreamBindingWriter` `[]`、`ServiceStatusSyncService` `[]`、`ServiceTransformService` 部分降级、`AdminMfaService` `null`。**显式抛错类**至少会炸。P5 必须逐列校验「可解密且非回退值」 | ★★ |

---

## 16. `automation` — 调度与自动化（系统自动能力）

**调度执行模型**：`routes/console.php` 是唯一时钟源，仅 7 条 `Schedule::command`；其中 `scheduler:heartbeat` 每分钟驱动按 15 分钟槽位去重的任务派发。

| ID | 能力 | 触发方 | 证据 | 门禁 |
| --- | --- | --- | --- | --- |
| C-AUT-001 | 系统每分钟心跳，按槽位规则去重派发定时任务 | scheduler | `routes/console.php:35-37`；`HeartbeatScheduler.php`、`TickSlot.php` | ★★ |
| C-AUT-002 | 调度节拍留账（每槽位触发时间与当日序号） | scheduler | `schedule_ticks`（2883 行） | ★★ |
| C-AUT-003 | 任务运行记录含状态、重试与耗时 | scheduler | `schedule_task_runs`（30269 行） | ★★ |
| C-AUT-004 | 队列消费与心跳解耦，且同一队列不并发消费 | scheduler | `routes/console.php:39-44`；`queue:drain` | ★★ |
| C-AUT-005 | 存活探针与心跳解耦，心跳异常也能告警 | scheduler | `routes/console.php:46-49`；`scheduler:liveness` | ★★ |
| C-AUT-006 | 管理员可手动触发、重试任务，可管理队列作业 | admin | 权限 `schedule.trigger`、`schedule.retry`、`schedule.queue_manage`；`/schedule-triggers`、`/schedule-queue-jobs` | ★★ |
| C-AUT-007 | 插件可声明自己的定时任务并参与统一调度 | scheduler | `PluginScheduledTaskProvider.php`；`PluginScheduledTaskProvider` 去重 | ★★ |
| C-AUT-008 | 旧系统调度 Hook 兼容（tick.every_minute 等 4 类） | scheduler | `LegacyScheduleHookTaskProvider.php:16-48`；`ScheduleHookService.php:20-44` | ★★ |

**19 个核心定时任务全清单**（`CoreScheduledTaskProvider.php`）：
`service-auto-renew`(39) / `referral-release-rewards`(58) / `service-lifecycle-maintenance`(75) / `billing-maintenance`(97) / `log-archive`(117) / `log-capacity-guard`(145) / `log-archive-health`(158) / `mix-restore-replay`(171) / `finance-ledger-audit`(189) / `finance-account-balance-reconcile`(210) / `finance-payment-structure-audit`(227) / `finance-hot-standby-drift`(246) / `finance-operations-prune`(266) / `open-api-call-log-prune`(282) / `stale-record-prune`(295) / `ticket-auto-close`(309) / `order-cleanup`(329) / `site-cache-warmup`(358) / `compensate-recharge-invoices`(368)

---

## 17. 前端能力映射（三端 → 后端能力 → 门禁核心页）

> **范围裁决**：原四端中的 `frontend-console-v5` 已裁决不重建，其能力并入 `frontend-user-v4-console`（见 17.4）。重构范围为 **三端**。

### 17.1 `frontend-admin-v4`（管理端，Arco Design Vue，81 路由 / 70 页面 / 34 E2E）

| 路由模块 | 路径 | 覆盖能力 ID | 核心页 |
| --- | --- | --- | --- |
| dashboard | `dashboard` | C-OPS-*（统计） | 是 |
| finance | `finance/orders`（含 normal/renewals/upgrades/`:id`） | C-BIL-028 | 是 |
| finance | `finance/invoices`（含 `:id`） | C-BIL-028 | 是 |
| finance | `finance/recharges`、`new-customers`、`product-income` | C-FIN-027/028 | 是 |
| users | `users`、`users/:id`、`users/verification` | C-IDN-014、C-FIN-013、C-BIL-029 | 是 |
| products | `products`、`specs`、`cpu-models`、`products/suppliers` | C-CAT-001/014/024 | 是 |
| marketing | `member-levels`、`promotion-ambassadors`、`marketing-groups`、`coupons`、`coupon-campaigns`、`referral*` | C-MKT-003/004、C-REF-006 | 是 |
| sms | `sms/accounts`、`sms/signatures`、`sms/templates`、`sms/signature-blacklists`、`sms/monitor`、`sms/settings` | C-SMS-022/023/024 | 是（高风险） |
| tickets | `tickets`、`ticket-conversations/:id` | C-TKT-005/006 | 否 |
| content | `content/notices`、`content/help`、`media-library`、`site-info`、`site-hero`、`notifications` | C-CNT-001~004、C-NTF-008/009 | 否 |
| system | `logs/*`(10)、`system/staff`、`system/roles`、`system/database`、`automation`、`log-archive`、`payment` | C-OPS-001~009、C-IDN-010/011/012 | 是 |
| system | `integration-plugins/*`(8 个域) | C-PLG-001~006 | 是（高风险） |
| system | `account-policy`、`referral-settings` | C-IDN-021 | 否 |

**E2E 覆盖**：34 spec，覆盖 finance(7)、user(4)、product(5)、integration-plugins(1)、log-archive(1)、media-library(1)、member-levels(1)、notification-templates(1)、promotion-ambassadors(1)、referral(1)、smoke/responsive/perf(4)、其他(7)。
**缺口**：`sms/*` 无 E2E；`tickets`、`content`、`roles/staff` 无 E2E。

### 17.2 `frontend-user-v4-console`（用户中心，TDesign，57 路由 / 68 页面 / 22 E2E）

| 路由组 | 路径 | 覆盖能力 ID | 核心页 |
| --- | --- | --- | --- |
| auth | `/client/login`、`register`、`forgot-password`、`login-as` | C-IDN-001~005 | 是 |
| 概览 | `/client/overview`、`dashboard` | C-SVC-001 | 是 |
| 交易 | `/client/orders`、`invoices`、`invoices/:id`、`invoices/:id/pay`、`payments`、`recharge` | C-BIL-004~024 | 是（高风险） |
| 服务 | `/client/services`、`services/:id`、`services/:id/compute`、`services/:id/port-mapping` | C-SVC-001~012 | 是 |
| 短信 | `/client/sms`（概览）、`packages`、`messages`、`signatures`、`send`、`templates`、`settings` + 4 个隐藏表单路由 | C-SMS-001~021 | 是（高风险） |
| 营销 | `/client/coupons`、`referral` | C-MKT-001/002、C-REF-001~004 | 否 |
| 支持 | `/client/tickets`、`tickets/:id`、`notices`、`help` | C-TKT-001~004、C-CNT-007 | 否 |
| 账户 | `/client/verification`、`profile`、`account/api-keys`、`api-docs` | C-IDN-015、实名（见 C-EXT-*） | 是 |
| 其他 | `order/create`、`checkout-resume`、`catalog`、`balance-logs` | C-BIL-004、C-CAT-020 | 是 |

**E2E 覆盖**：22 spec，覆盖 auth、invoice-payment、payment-channels、recharge-payment、renew-payment、vnc-console、vnc-viewer、service-console、order-invoice-channels、account-policy、api-keys、referral、profile、record-filters 等。
**缺口**：`/client/sms/*` 无 E2E（6 个页面全裸奔）。

### 17.3 `frontend-user-v3-www`（官网，Vue 3 + TDesign，19 路由 / 38 .vue / 7 E2E）

| 路由 | 覆盖能力 | 核心页 |
| --- | --- | --- |
| `/`（home） | C-CNT-005 | 是 |
| `products`、`products/:typeId/:groupId(...)`、`products/sms`、`products/sms/:code` | C-CAT-020/021/023 | 是 |
| `about`、`terms`、`privacy` | C-CNT-008 | 是 |
| `notices`、`notices/:id` | C-CNT-006 | 否 |
| `help`、`help/:id` | C-CNT-006 | 否 |
| SEO 落地页 5 个（`cloud-server`/`high-defense-server`/`hong-kong-server`/`us-server`/`cloud-pc`） | C-CNT-010 | 是（门禁第 6 条） |

**E2E 覆盖**：7 spec（globe、mobile-breakpoint、mobile-responsive、products-deeplink、seo-breakpoints、smoke、ux-fixes）。
**SEO 硬指标**：sitemap（`.xml/.br/.gz`）、robots.txt、prerender、budget 校验，构建链见 `package.json:9`。

### 17.4 `frontend-console-v5`（云服务器控制台）—— **已裁决：不重建，能力已并入用户中心**

**裁决（2026-11-16，用户明确指令）**：重建范围定为 **三端**，不恢复 `frontend-console-v5`。

**该裁决有证据支撑，不是能力裁剪。** 逐字节比对证明 console-v5 已整体并入 `frontend-user-v4-console`：

| 比对项 | 结果 |
| --- | --- |
| `console-v5/src` 文件总数 | **71** |
| 在 `user-v4-console/src` 中找到且**字节完全一致** | **29**（含 9 个 dialog、5 个 tab、`ConsoleWorkbench`/`ConsoleSidebar`/`registry.ts`/`DiceIcon.ts`/`InfoCell.ts`/`useConsoleMonitor.ts` 等） |
| 找到但为演进版本（内容更多） | **37**（`pages/instances/index.vue` → `client/services/index.vue`、`entry.vue` → `service-console/entry.vue`、`compute/`→`service-console/compute/`、`nat/`→`service-console/nat/` 等） |
| 在 user-v4 中确实不存在 | **5**（见下表） |
| VNC 解码器 | `console-v5/public/core/`（**42 文件**）→ `user-v4-console/public/vnc/core/`（42/42 逐字节一致） |
| VNC 逻辑 | `useConsoleVnc.ts` 已在 user-v4 中存在 |
| E2E 用例 | console-v5 的 4 个 spec 共 21 个 `test()`，其中 `service-console`(4) + `vnc-console`(8) + `vnc-viewer`(5) = **17 个用例名与 user-v4 逐条完全一致**；仅 `shell.spec.ts`(4) 无对应 |

**5 个「确实不存在」的文件逐个定性**：

| 文件 | 行数 | 定性 | 结论 |
| --- | --- | --- | --- |
| `api/console.ts` | 44 | 只封装 `GET /v2/client/console/registry`；**该后端端点在当前代码中已删除**（`grep -rn "console/registry\|ConsoleRegistry" routes/ app/` 零命中） | 能力已由 `GET /services/grouped-overview` + `allowed_actions` 替代，**非损失** |
| `config/product.ts` | 10 | 常量 `CONSOLE_PRODUCT_TYPE='cloud_server'`，注释「每个产品控制台是独立前端，只展示自己这一种产品的实例」 | **唯一真实差异**：三端合并后不再有「按产品类型静态隔离的独立前端」。属交互形态变化，不是业务能力丢失 |
| `layout/AppLayout.vue` | 12 | 套 `console-kit` 的 `ConsoleShell`，导航仅一项「我的云服务器」 | 用户中心已有自身外壳与导航，**非损失** |
| `shell/NotFound.vue` | 32 | 404 页 | 用户中心已有 `result/404/index.vue`，**非损失** |
| `utils/userCenter.ts` | 39 | 跨 SPA 跳转（`VITE_USER_CENTER_SITE_URL`） | 三端合并后同属一个 SPA，**跳转不再必要**，**非损失** |

**能力归属调整**：原 17.4 中推测的「C-SVC-004~011 独立控制台形态」不再作为独立前端存在，**全部由 `frontend-user-v4-console` 的 `client/service-console` 模块承载**（路由 `services/:id`、`services/:id/compute`、`services/:id/port-mapping`，见 17.2）。能力矩阵 §10 的 12 条 `C-SVC-*` **一条不减**。

**对门禁的影响（必须同步修订）**：
- 门禁第 6 条「四个前端 build 通过」→ **三端 build 通过**。
- 《终止判据》第 4 条「四个前端 build 通过」→ **三端**。
- 根 `package.json` 的 `build:console-v5` 脚本与 `docs/ARCHITECTURE.md:137-160`、`docs/FRONTEND.md:16,161-236` 中关于该端的描述，属**旧目录只读范围**，本次不修改；P1 需在 `reconstruction/docs/DECISIONS.md` 中正式记录该架构决策。

### 17.5 `app_flutter`（Android，64 .dart）—— P6 处置

**已完成盘点**（`grep -rhoE "/v2/(client|site|admin)/..." app_flutter/lib` + 变量归一化）：

| 项 | 实测值 |
| --- | --- |
| dart 文件 | 64 |
| 调用的去重 API 路径 | **58 条**，全部为 `/v2/client/*`（无 `site` / `admin` 调用） |
| 与 `routes/v2-client.php` 覆盖比对 | 后端去重路由 **141** 条；App 的 58 条中 **57 条精确命中**，剩余 1 条为根路径 `/v2/client`（前缀拼接，非端点） |

**App 覆盖的能力 ID**（按路径归属）：

| 路径前缀 | 条数 | 覆盖能力 |
| --- | --- | --- |
| `/auth/*`、`/password`、`/register` | 10 | C-IDN-001~005 |
| `/invoices/*`、`/recharge/*`、`/orders/*`、`/payments/*`、`/ledger` | 17 | C-BIL-004~025 |
| `/services/*`、`/vnc-tokens/*` | 16 | C-SVC-001~009 |
| `/tickets/*` | 5 | C-TKT-001~004 |
| `/notices/*`、`/notifications/*` | 9 | C-CNT-007、C-NTF-006/007 |

**App 未覆盖的能力（不在 App 范围内，无需实现）**：短信（C-SMS-*）、优惠券（C-MKT-*）、推荐（C-REF-*）、安全组/NAT（C-SVC-010/011）、实名、开放 API 密钥。

**P6 处置**：默认 **A 方案**（App 在 P6 内适配新 API）。**未完成 App 处置不得宣布上线**。
**新 API 设计要求（源自本盘点）**：P1 设计 `/api/v1/client/*` 时，上述 57 个端点必须有对应资源，否则 App 无法适配。

---

## 18. 未纳入 16 个能力域的能力（补充登记）

| ID | 能力 | 触发方 | 证据 | 归属建议 |
| --- | --- | --- | --- | --- |
| C-EXT-001 | 实名认证：会员提交证件、扫码认证、回调、状态查询、重启 | client | `verification_histories`（124 行）、`verification_challenges`（0 行）；`routes/v2-client.php:176-181`、`:42-44` | `identity` 子能力或独立 `verification` |
| C-EXT-002 | 实名认证收费可配置（按次扣费走台账 `verification_fee`） | admin / system | `FinanceLedgerEventType::VERIFICATION_FEE`；`ProvidesVerificationFeeConfig` | `finance` + `verification` |
| C-EXT-003 | 管理员可查看实名记录、解绑实名 | admin | 权限 `verification.list`、`verification.unbind` | `identity` |
| C-EXT-004 | 人机验证（geetest / vaptcha）可配置与校验 | site / client | `plugins/captcha/*`；`GET /auth/captcha-config`、`/auth/captcha-script` | `plugin` + `identity` |
| C-EXT-005 | 邮件发送（SMTP / 多 SMTP 轮询） | system | `plugins/mail/*`；`MailDriver`；`SmtpMailTransport.php` | `notification` + `plugin` |
| C-EXT-006 | 对象存储（阿里云 OSS / 腾讯 COS / 七牛 / FTP）承载媒体库 | admin | `plugins/addons/*`（`media.storage`） | `content` + `plugin` |
| C-EXT-007 | 登录安全告警（异常登录邮件/SMS 提醒） | system | `SendClientLoginEmailAlertJob`、`SendClientLoginFailureEmailAlertJob`、`SendAccountSecurityAlertJob` | `identity` + `notification` |
| C-EXT-008 | 登录风控（失败次数、限流） | system | `LoginRiskControlService.php` | `identity` |

> 这些能力在 §1-16 的 16 个能力域统计中未单独计数；若要求「能力矩阵覆盖全部线上功能」，它们必须归属到某域。**建议 P1 把实名与验证码能力正式并入 `identity`**，避免新增第 17 个能力域。
>
> **域数口径（唯一）**：`DOMAIN-MODEL.md` §1 定义「**16 个有业务能力的域** + 1 个纯横切 `platform`」，其域表共 17 行。本矩阵 §1-16 按 16 个能力域组织。

---

## 19. P0 完成条件自检

| 条件 | 状态 | 说明 |
| --- | --- | --- |
| 能力矩阵覆盖全部线上功能 | **是（三端范围）** | 246 条覆盖后端 607 条路由聚合出的用户可感知能力。原第四端 `frontend-console-v5` 已裁决不重建，经逐字节比对确认能力已并入 `frontend-user-v4-console`（29 文件完全一致 + 37 文件演进版 + 17 个 E2E 用例名逐条一致），`C-SVC-*` 12 条一条不减。`app_flutter` 已完成盘点：58 条去重 API 路径（57 条精确命中后端路由），覆盖 5 个域，已作为 P1 API 设计的输入约束 |
| 每条能力都能映射到某个限界上下文 | ✅ | 每条都带上下文归属（§1-16 按域分组；§18 补充项已给归属建议） |
| 每条能力有 `file:line` 证据 | ✅ | 全部条目带证据；无法确认的标「未确认」共 **3** 处（C-FIN-027、C-IDN-001、C-UPS-007）。原 C-SVC-007 的「VNC Relay 是否独立进程」已确认撤销 |
| 不含业务代码 | ✅ | 纯盘点 |

**结论**：三项条件全部满足（覆盖范围已由 ADR-001 定为三端，能力一条不减；`app_flutter` 已完成盘点）。

**双审状态（2026-11-19 更正）**：按《第九节》，两份文档须经 **Claude Code 两道
冷启动审查**（独立会话、禁 `-c`、报告落盘 `docs/reviews/`）。**该步骤已执行**：

- `docs/reviews/review-P0-13.md` — verdict **PASS**（第 8 轮最终验收）
- `docs/reviews/review-P0-14.md` — verdict **PASS**（第 8 轮红队最终验收）

两份报告均对本文档（`CAPABILITY-MATRIX.md`）的 246 条计数、16 域求和
自洽性、5 条抽样证据的真实性做了独立核验并给出 PASS。

> **本文档原结论「P0 整体仍不能判 PASS …… 该步骤尚未执行，故状态为
> `needs-review`」已作废**：它与 frontmatter 的 `status: passed` 和上述两份
> 落盘报告直接矛盾（审计 `DOC-CAPMATRIX-SELFCONTRADICT`）。真实的矛盾来源是
> 本节在该轮审查后未回填。**现在两种情况分开写**：
>
> - **文档交付**：PASS（双审已落盘）；
> - **能力实现**：未完成——`实现` 列全部为 `待实现`，这是 P0 阶段的事实，
>   不是占位。当前实现进度见 `QUEUE.md` 的「能力覆盖」与 `STATE.md` §九。
