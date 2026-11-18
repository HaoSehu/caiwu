# BILLING-LIFECYCLE：`requires_refund` 生命周期、退款撤销与 `ack_pending` 端点

> 阶段：P1 设计（P1-REQUIRES-REFUND / P1-REQUIRES-REFUND-LIFECYCLE / P1-REFUND-REVOKE / P1-ACK-PENDING）
> 关联能力：`C-BIL-031b`、`C-BIL-031c`、`C-BIL-031d`、`C-FIN-012b`
> 关联 ADR：ADR-007（flag 只增不复位、状态由 `requires_refund_state` 表达）、ADR-006（资金类强制幂等键）
> 状态：**设计完成，待双审**。本文不修改既有迁移（000001/000002），不修改状态文件。

---

## 0. 结论摘要（先给裁决，再给依据）

| # | 裁决 | 一句话理由 |
| --- | --- | --- |
| D1 | **「清除」= `requires_refund_state → cleared`，不是把布尔 `requires_refund` 写回 0** | ADR-007 已定；schema 的 CHECK 约束要求 `state='none' ⇔ flag=0`，写 0 而不改 state 会破坏约束 |
| D2 | **退款成功必须在同一事务内把 state 推进到 `cleared`** | 红队 N-7 的根因是「全仓 0 个 `= false` 写入点」→ 永不解除。只靠事后人工调 DELETE 端点会复现同一缺陷 |
| D3 | **续费阻断判据改为 `state IN ('flagged','in_progress') AND invoice.status='PAID'`**，不再看布尔 flag | 旧 `AutoRenewService.php:238` 的 `where('requires_refund', true)` 在方案 B 下会把已处理完的单调出来 |
| D4 | **标记写入收敛为唯一用例**，5 个旧写入点全改为调用它并记录 `reason` 枚举 | 旧系统 5 个写入点各写各的、无来源字段，运营无法判断「为什么标、该找谁」 |
| D5 | **只有 `flagged/in_progress` 阻断业务；`resolved/offset` 不阻断；`cleared` 为终态** | 保证「退款成功即解除阻断」，即使证据补录延迟 |
| D6 | **退款类型白名单移除 `UPGRADE` 的默认放行**，改为「未履约 或 权益已回收」才可退 | `InvoiceRefundService.php:91` 把 UPGRADE 纳入可退白名单，而升级/流量包/短信包全走 upgrade 语义（`InvoicePaidOrchestrator.php:476-510`），`TYPE_REVOKE` 无调用方 → 买包即退即套利 |
| D7 | **权益回收必须发生在动钱之前，回收结果落证据表** | P3 已按「先回收再落退款单」实现（`internal/finance/refund.go:193-199`），且 `revoker==nil` 拒绝构造（`:96-107`）。缺的是「回收了什么」的证据表与按 kind 分派的回收器 |
| D8 | **`ack_pending` 必须按 outcome 三态核销**：`confirmed_success→succeeded`、`confirmed_failure→failed`、`compensated→failed`（补偿证据先落库） | P3 现有 `Resolve` 只能 `→failed`（`operation.go:254-270`），会把「确认成功」也变成可重试，等于允许二次扣款 |
| D9 | **双人复核在 handler 层强制，服务层记录两个身份** | P3 注释明写「双人复核由上层保证」（`operation.go:251-253`），但 `cmd/api` 的 `requireAuth` 校验完 claims 后**丢弃 claims**（`cmd/api/auth_wiring.go:70-89`），handler 拿不到操作人 → 必须先补上下文注入 |
| D10 | **`billing` 迁移编号必须重新指派** | SCHEMA-DESIGN §6.1 规划 `000002_init_billing`，但 000002 已被「退款幂等键 + 批次 entry_id 唯一」占用（`db/migrations/000002_finance_idempotency.up.sql`） |
| D11 | **退款撤销不是"删除退款"**，而是「冲销退款入账 + 作废权益回收 + 状态回退」的独立单据 | 资金台账 append-only（`db/migrations/000001_init_finance.up.sql:208-233` 只允许 Insert），删行等于伪造账 |

---

## 1. 取证（逐条文件:行号，全部为只读取证）

### 1.1 旧系统「只打标不处理」的两条死胡同

| 编号 | 事实 | 证据 |
| --- | --- | --- |
| E-1 | 超时未履约巡检**只打标不退款**，命令注释明示 | `backend/app/Console/Commands/RetryFailedProvisionCommand.php:38-39`：「打标是幂等纯标记写入（无资金动作、无上游调用，只标记不退款）」；参数说明 `:47`；扫描实现 `:193-249`；筛选条件 `:200-209` |
| E-2 | 打标调用 `InvoicePaidOrchestrator::markOrderFulfillmentRequiresRefund` | `RetryFailedProvisionCommand.php:229`；实现 `InvoicePaidOrchestrator.php:645-681`；幂等短路 `:665`；落库 `:675` |
| E-3 | 队列 `failed()` 也会打标（同步驱动与未耗尽时明确不打） | `backend/app/Jobs/ProcessPaidOrderFulfillmentJob.php:99-109`（保护）、`:111-125`（调用） |
| E-4 | 结算侧「取消账单前发现已有入账」→ 打标并保留账单 | `backend/app/Services/Finance/InvoiceSettlementService.php:251-272`；打标 `:267` |
| E-5 | 续费履约失败 → 打标并放行新建账单（防双扣闸随之释放） | `backend/app/Services/Provisioning/ServiceRenewService.php:1372-1378`（放行）、`:1418-1433`（打标，落库 `:1425`） |
| E-6 | 旧续费单被新单取代 → 自动退款；**自动退款失败才打标** | `ServiceRenewService.php:1461-1490`（`refundInvoiceToBalance` 调用 `:1468`；失败打标 `:1488`） |
| E-7 | 补录 PAID 订单纠错取消：**账单保持 PAID 只打标，订单置 CANCELLED** | `backend/app/Services/Order/OrderService.php:60-70`（闸）、`:73-85`（打标 + 取消）、打标 `:79-81` |

> **关键结论 E-7**：这是「同一张单同时满足『订单 CANCELLED』与『账单 PAID + requires_refund』」的**确定路径**，也是 D6 与 §4 的立论基础。

### 1.2 为什么这批单「不可一键退款」

| 编号 | 事实 | 证据 |
| --- | --- | --- |
| E-8 | 退款要求**订单状态必须是 PAID**（订单已 REFUNDED 时幂等短路） | `backend/app/Services/Finance/InvoiceRefundService.php:215-222`（已退款短路）、`:224-227`（`$order->status !== PAID` → 抛「当前订单状态不支持退款」） |
| E-9 | 退款要求**账单状态必须是 PAID** | `InvoiceRefundService.php:175-178` |
| E-10 | 退款类型白名单 = `new / renew / upgrade`（`normal` 归一为 `new`） | `InvoiceRefundService.php:87-94`（含 `:91` 的 UPGRADE） |
| E-11 | 系统外收款闸：账单名下**全部**支付单都是 `manual` 时拒绝退款 | `InvoiceRefundService.php:194-204` |
| E-12 | 交付守卫可 `block` 已交付账单（配置 `finance.refund.delivery_guard`） | `backend/app/Services/Finance/RefundDeliveryGuard.php:36-41`（`mode === 'off'` 才跳过） |
| E-13 | 退款走**余额唯一通道**，写退款单 + 红字账单 + 台账 + 血缘 + 返利回退 | `InvoiceRefundService.php:274-415`；退款入口 `:142`；管理端入口 `backend/app/Http/Controllers/Admin/V2/InvoiceController.php:55-90`、`OrderController.php:51-74` |
| E-14 | 红字冲抵只允许「无订单的补录账单」或「补录订单账单（全部 manual 支付）」 | `backend/app/Services/Admin/V2/AdminManualEntryV2Service.php:250-300`；范围判定 `:285-298` |
| E-15 | 红字冲抵拒绝余额扣款账单，要求改走退款 | 同上 `:272-282` |
| E-16 | 红字冲抵生成负数 `type=refund` 账单并挂 `origin_invoice_id`，不触碰原单 | 同上 `:331-372`；幂等复查 `:303-325` |
| E-17 | 管理端**零筛选入口**：旧 `InvoiceService` 只把 flag 当展示字段 | `backend/app/Services/Finance/InvoiceService.php:397`（输出 `'requires_refund' => (bool)`）；`backend/app/Http/Resources/Admin/V2/AdminInvoiceDetailResource.php:72` |

**由 E-7 + E-8 推出**：订单 CANCELLED + 账单 PAID + flag=1 组合下，`refundInvoiceToBalance` 必抛 `当前订单状态不支持退款` → 该批单**在任何情况下都不能通过退款端点处理**。这是 D6/§4 必须给替代路径的根本原因。

### 1.3 「永不解除」的证明

| 编号 | 事实 | 证据 |
| --- | --- | --- |
| E-18 | 全仓**只有 5 处写 `requires_refund = true`** | `InvoicePaidOrchestrator.php:675`、`InvoiceSettlementService.php:267`、`OrderService.php:80`、`ServiceRenewService.php:1425`、`ServiceRenewService.php:1488` |
| E-19 | 全仓**没有一处写 `requires_refund = false`** | 实测 `grep -rn "requires_refund' => false"` 命中 0 条业务写入；仅命中迁移默认值 `backend/database/migrations/2026_10_21_000017_add_fulfillment_columns_to_invoices_table.php:51` 与读取条件 `RetryFailedProvisionCommand.php:203` |
| E-20 | 旧系统唯一「读取 flag 做业务决策」的点是续费阻断 | `backend/app/Services/Automation/AutoRenewService.php:144-158`（阻断 + `blocked_requires_refund` 日志）、`:227-241`（`where('requires_refund', true)` 的 `hasBlockingRequiresRefundInvoice`，`:238`） |
| E-21 | 该阻断**每个调度周期都会重入**（`AutomationLog::forgetRecord` 让本次认领回滚） | `AutoRenewService.php:157-158`（`forgetRecord` 后 `return true`） |
| E-22 | 新系统 P1 已定终态语义为 `cleared`，并要求续费判据改 state | `docs/DECISIONS.md` ADR-007（`:173-198`，影响项 `:188-194`）；`docs/SCHEMA-DESIGN.md:353-382`（列定义 + CHECK）；`api/openapi.yaml:3950-3969`（筛选参数） |

**推论**：旧系统里 flag 一旦置 1 永不归零 → `hasBlockingRequiresRefundInvoice` 对该服务该周期永久成立 → 自动续费永久跳过该服务。**这正是红队 N-7 描述的丢单风险，不是理论问题**。

### 1.4 套利链（`C-BIL-031c`）

| 编号 | 事实 | 证据 |
| --- | --- | --- |
| E-23 | 退款白名单含 `UPGRADE` | `InvoiceRefundService.php:87-94` |
| E-24 | 所有加购类业务共用 `type=upgrade`，差异在 `config_pricing_snapshot.meta.kind` | `InvoicePaidOrchestrator.php:43-49`（三个 kind 常量）、`:460-470`（分派键说明）、`:474-512`（三分支） |
| E-25 | 短信资源包**曾经是 upgrade、现在是 new**，履约只认 snapshot 的 kind | `backend/app/Services/Sms/SmsPackageGrantService.php:226-240`（注释 + 只按 kind 过滤） |
| E-26 | 短信包发放是「建包 + 记 `grant` 流水」，包内 `used_count=0` 才叫可退 | `SmsPackageGrantService.php:40-146`（发放，流水写入）、`backend/app/Services/Sms/SmsPackageService.php:188-196`（`isRefundable`） |
| E-27 | `TYPE_REVOKE` 常量存在但**全仓无写入方**，仅 Resource 文案映射 | `backend/app/Models/SmsPackTransaction.php:39`；`backend/app/Http/Resources/Client/V2/Sms/SmsPackTransactionResource.php:25`；实测 `grep -rn "TYPE_REVOKE"` 仅这两处 |
| E-28 | 可写「收回」流水的方法存在但**无调用方** | `SmsPackageService.php:99-138`（`adjust`，注释明说「管理端发放、补偿、收回共用」）；实测无调用 |
| E-29 | 流量包履约是**直接在上游购买**，无本地降配/回滚实现 | `backend/app/Services/ClientServiceConsole/ServiceTrafficPackageService.php:377-460`；实测 `grep -rn "downgrade|降配|revoke"` 在该文件与 `ServiceUpgradeService.php` 命中 0 条 |
| E-30 | 主机升级同理由上游完成，无本地回滚路径 | `ServiceUpgradeService.php:337-430`；同样 0 条降配实现 |
| E-31 | P3 新系统已内建「退款前必须回收权益」 | `internal/finance/refund.go:75-83`（接口）、`:92-107`（`revoker==nil` 拒绝构造）、`:193-199`（回收先于落库） |

> **推论**：只有短信包存在可用的回收原语（`adjust(-N, 'revoke')`）。流量包与主机升级**没有**回滚能力，只能拒绝退款或走人工补偿。这决定 §5 的回收策略必须按 kind 分派且 fail-closed。

### 1.5 `ack_pending` 的旧缺陷与 P3 现状

| 编号 | 事实 | 证据 |
| --- | --- | --- |
| E-32 | 进入 `ack_pending` 的条件：资金已提交但成功终态写入重试耗尽 | `backend/app/Services/Finance/Core/FinanceIdempotencyService.php:20-32`（语义注释）、`:262-320`（`markAckPending`，`:281` 定义） |
| E-33 | 同键再请求被 409 拒绝，**既不可重放也不可重试** | 同上 `:121-124`；模型常量 `backend/app/Models/FinanceOperation.php:24` |
| E-34 | 旧系统清理命令**故意排除** `ack_pending`（永久保留） | `backend/app/Console/Commands/PruneFinanceOperationsCommand.php:17-19`（注释）、`:45-47`（排除条件） |
| E-35 | **旧系统没有任何核销/解除入口** | 实测 `grep -rni "resolve.*ack|ack.*resolve|核销"` 在 `backend/app`、`backend/routes` 的业务代码中 0 命中；仅清理命令提到「必须保留到人工处理」 |
| E-36 | P3 服务层已实现并测试 | `internal/finance/operation.go`：状态 `:14-38`、仓库契约 `:56-92`、`Begin` `:143-193`、`AckPending` `:235-249`、`Resolve` `:254-270`、`ListAckPending` `:273-278`；测试 `internal/finance/operation_test.go:267-340`、`:313-340` |
| E-37 | 表结构与 CHECK 已就绪 | `db/migrations/000001_init_finance.up.sql:129-152`（`ck_ack_pending_has_trace`） |
| E-38 | API 契约已生成（服务端桩已存在） | `api/openapi.yaml:481-508`（列表）、`:509-553`（核销）、schema `:10527-10553`；生成物 `internal/gen/api.gen.go:11641`（`AdminListAckPendingOperations`）、`:11647`（`AdminResolveAckPending`）、`:7683-7695`（body/params） |
| E-39 | **P3 `Resolve` 只能核销到 `failed`**（`memOps` 与注释一致） | `operation.go:84-89`（契约「仅 ack_pending → failed」）、`:254-270`；测试替身 `operation_test.go:112-130`（`op.Status = OpFailed`） |
| E-40 | `requireAuth` 校验完 claims 后**不注入 context** | `cmd/api/auth_wiring.go:70-89`（`claims` 取出后仅用于 `RequireType`，未写回 `r.Context()`） |
| E-41 | 错误码 `FIN_ACK_PENDING` 已登记 409 | `internal/platform/errs/errs.go:53`、`:98`、`:134`；使用点 `operation.go:180-184` |

> **推论 E-39/E-40**：API 契约要求 `outcome` 三态（`confirmed_success`/`confirmed_failure`/`compensated`）与 `reviewer_id`，但 P3 服务层只能表达一个「failed」；且 handler 层拿不到操作人身份。二者都是本文必须指出的「契约与实现缺口」，不是可选优化。

### 1.6 新系统既有资产（避免重复设计）

| 编号 | 事实 | 证据 |
| --- | --- | --- |
| E-42 | 账单与标记列已在 SCHEMA-DESIGN 定稿（含 CHECK、索引） | `docs/SCHEMA-DESIGN.md:331-400`（`requires_refund*` 列 `:353-363`；索引 `:375`；CHECK `:376-382`） |
| E-43 | 筛选参数与清除端点已进 OpenAPI（含语义注释） | `api/openapi.yaml:3950-3969`、`:10014-10060` |
| E-44 | 红字冲抵端点已进 OpenAPI | `api/openapi.yaml:9703-9755` |
| E-45 | 退款端点已声明「须回收权益」，并带 `revoke_entitlements` / `no_revoke_justification` / `reviewer_id` | `api/openapi.yaml:4009-4050`（描述 `:4016-4023`）；`CreateRefundRequest` `:10881-10902` |
| E-46 | `Refund` 输出含 `entitlements_revoked` | `api/openapi.yaml:10904-10927`（`:10917-10921`） |
| E-47 | `RefundStatus` 对外只有 `pending/succeeded/failed` | `api/openapi.yaml:10914-10916`；生成物 `internal/gen/api.gen.go:1778-1793`、`Refund` 结构 `:6298-6314` |
| E-48 | P3 退款域状态只有 `completed/processing/failed` | `internal/finance/refund.go:16-38` |
| E-49 | 迁移编号：000001 finance、000002 idempotency 已被占用 | `db/migrations/` 实际文件；与 SCHEMA-DESIGN §6.1 的 `000002_init_billing` 冲突（`:564-583`） |
| E-50 | 台账/批次/消费映射的约束 | `db/migrations/000001_init_finance.up.sql:28-102`（台账）、`:104-126`（消费映射，`ck_cons_amounts` 在 `:125`）；P3 服务 `internal/finance/ledger.go:160-206`、`lot.go:174-225`、`account.go:155-200` |

---

## 2. 状态机

### 2.1 `requires_refund` 六态（与 ADR-007 / SCHEMA-DESIGN 完全一致）

```
                     ┌──────────────────────────────────────────────┐
                     │                                              │
  (bill PAID,        │  flag()                                      │
   履约/续费/结算判定) ├──► none ──────────► flagged ──────────► in_progress
                     │     │                  │                   │
                     │     │                  │ 退款/冲抵开始       │
                     │     │                  ▼                   ▼
                     │     │               in_progress ──► resolved（已退款到余额）
                     │     │                  │              │
                     │     │                  │              ├──► offset（已红字冲抵）
                     │     │                  │              │
                     │     └──────────────────┴──────────────┴──► cleared（终态）
                     │
                     └─ 允许的写入点：只有 §3 的 flag()/startProcessing()/resolve() 三个用例
```

**转移表**（唯一真源；实现时逐行写测试）：

| from | to | 触发 | 允许的主体 | 前置条件 | 必写字段 |
| --- | --- | --- | --- | --- | --- |
| `none` | `flagged` | 履约放弃 / 续费失败 / 结算悬空 / 补录取消 / 自动退款失败 | system | `invoice.status='PAID'` 且本次判定成立（见 §3.1） | flag=1, `requires_refund_at=now()`, `requires_refund_reason=<枚举>`, `note=''` |
| `flagged` | `in_progress` | 运营发起退款或冲抵 | admin | 幂等键已占用；`invoice.status='PAID'` | `note='refund:{refund_id}'` 或 `'credit_note:{invoice_id}'` |
| `in_progress` | `resolved` | 退款成功（余额入账完成） | system（退款用例内） | 退款单 `status=completed` 且金额已入账 | `note='refund:{refund_id}'` |
| `in_progress` | `offset` | 红字冲抵成功 | system（冲抵用例内） | 红字账单已 created 且 `origin_invoice_id` 指向原单 | `note='credit_note:{reversal_invoice_id}'` |
| `flagged` / `in_progress` / `resolved` / `offset` | `cleared` | 证据确认完成（含「退款成功后补证据」） | admin（DELETE 端点）或 system（同事务自动推进） | `resolution ∈ {refunded, offset_by_credit_note, written_off}` 且 `evidence` ≥10 字符 | `requires_refund_cleared_at=now()`, `note=<evidence 摘要>` |
| `cleared` | — | 终态，不可回退 | — | — | — |
| `none` | `none` | 无标记 | — | — | — |

**不变式（DB CHECK 已强制，应用层必须额外保证）**：

1. `state='none' ⇔ flag=0`；`state<>'none' ⇒ flag=1`（`SCHEMA-DESIGN.md:376-382`）。
2. `flag` **只增不减**：任何用例都不得写 `requires_refund=false`（ADR-007）。清除只改 state。
3. `cleared` 必须先有 `resolved`/`offset` **或** `resolution='written_off'` 的审批证据；不得从 `flagged` 直接 `cleared` 而不带 resolution。
4. 状态只能**单向前进**（`none→flagged→in_progress→resolved|offset→cleared`）；唯一允许的「跳过」是 `flagged→cleared`（仅 `written_off` 且带审批单号）。
5. 所有写入必须 `WHERE id=? AND requires_refund_state=<expected>` 条件更新（CAS），受影响行数 0 → 409。

### 2.2 与账单/订单状态的耦合（必须显式，否则会造出悬空收款）

| 账单状态 | 订单状态 | 允许标记？ | 允许退款？ | 允许冲抵？ | 处置 |
| --- | --- | --- | --- | --- | --- |
| `paid` | `paid` | ✅ | ✅（白名单 + 未交付/可回收） | ✅（仅补录语义） | 正常一键退款 |
| `paid` | `cancelled` | ✅（E-7 路径） | ❌（E-8 闸） | ❌（非补录） | **手工补偿单**（§4.3） |
| `paid` | `refunded` | ❌（幂等短路语义） | 幂等返回 already_refunded | ❌ | 走 §6 的清除 |
| `unpaid` | 任意 | ❌（标记只对已收款有意义） | ❌ | ❌ | 直接取消/作废 |
| `cancelled` | 任意 | ❌ | ❌ | ❌ | 若 `paid_cents>0` 属数据异常 → 对账差异 |
| `refunded` | `refunded` | ❌ | 幂等 | ❌ | 已是终态；只需保证 state 收敛到 `cleared` |

> **新增不变式**：标记用例必须**同时**校验 `invoice.status='PAID'` 与 `paid_cents>0`。旧 `InvoiceSettlementService.php:251-272` 的语义是「未取消但已有入账」，该判断必须落地为 `paid_cents > 0`，不能只判 status。

### 2.3 状态与 `fulfillment_pending` 的关系（正交，不可合并）

- `fulfillment_pending`：履约**是否还在自动重试窗口内**（`InvoicePaidOrchestrator.php:614-631` 写，`:688-699` 清）。
- `requires_refund_state`：**放弃自动履约后**的人工处置进度。
- 规则：`flagged` 只能在 `fulfillment_pending=false` 或停留超时后写入（旧实现 `markOrderFulfillmentRequiresRefund:668-673` 已有此复查，新系统必须保留）。
- 规则：`resolved/cleared` 不自动清 `fulfillment_pending`；两者由各自用例清理，避免一个事务里改两个语义不同的标志。

---

## 3. 写入面：收敛为唯一用例

### 3.1 五个旧写入点与新理由枚举

旧系统 5 处直接 `forceFill(['requires_refund' => true])->save()`（E-18），无来源字段。新系统定义 `requires_refund_reason` 枚举，每处映射如下：

| # | 旧写入点 | 新 reason | 语义 | 额外前置 |
| --- | --- | --- | --- | --- |
| W1 | `InvoicePaidOrchestrator.php:675`（队列 `failed()` 耗尽） | `fulfillment_abandoned_queue` | 异步队列重试耗尽 | 连接非 sync 且 `attempts >= maxAttempts`（保留 `ProcessPaidOrderFulfillmentJob.php:99-109` 的保护） |
| W2 | `RetryFailedProvisionCommand.php:229` → 同函数 | `fulfillment_abandoned_stale` | 同步/afterResponse 模式下 `fulfillment_pending_at` 超时 | `fulfillment_pending_at <= now()-staleMinutes`（旧值 60 分钟，`:47`） |
| W3 | `InvoiceSettlementService.php:267` | `captured_after_cancel` | 支付窗口过期后捕获款，账单不可取消（已有入账） | `paid_cents > 0` 且 `invoice.status='UNPAID'` |
| W4 | `ServiceRenewService.php:1425` | `renew_fulfillment_failed` | 续费履约明确失败（`renew_fulfillment_status='failed'`） | 该状态来源 `ServiceRenewService.php:1006` |
| W5 | `ServiceRenewService.php:1488` | `renew_superseded_refund_failed` | 被取代的旧续费单**自动退款失败** | 退款异常分支（保留原 try/catch） |
| W6 | `OrderService.php:80` | `manual_order_cancelled` | 补录 PAID 订单纠错取消（订单 CANCELLED、账单保持 PAID） | `admin_manual` 且全 manual 支付（`OrderService.php:229-268`） |

> W6 是**唯一会产出「订单已 CANCELLED」标记单**的路径，因此它是 §4 的主要输入。

### 3.2 用例签名（新代码，`internal/billing/refund_requirement.go`）

```go
// RequireRefundReason 是标记来源枚举（写入 requires_refund_reason）。
// 冻结口径：新增必须同时更新数据库列注释与本文 §3.1。
type RequireRefundReason string

const (
    ReasonFulfillmentAbandonedQueue   RequireRefundReason = "fulfillment_abandoned_queue"
    ReasonFulfillmentAbandonedStale   RequireRefundReason = "fulfillment_abandoned_stale"
    ReasonCapturedAfterCancel         RequireRefundReason = "captured_after_cancel"
    ReasonRenewFulfillmentFailed      RequireRefundReason = "renew_fulfillment_failed"
    ReasonRenewSupersededRefundFailed RequireRefundReason = "renew_superseded_refund_failed"
    ReasonManualOrderCancelled        RequireRefundReason = "manual_order_cancelled"
)

// MarkRequiresRefund 给已付账单打标（唯一写入点）。
//
// 约束：
//  1. 账单必须 PAID 且 paid_cents > 0（否则标记没有资金意义）
//  2. 幂等：state <> 'none' 时直接返回 (false, nil)，不覆盖既有 reason
//  3. CAS：UPDATE ... SET state='flagged', flag=1, ... WHERE id=? AND state='none'
//     受影响 0 行 = 并发已打标 → 视为幂等成功
//  4. 必须在调用方事务内执行（与业务状态变更同提交）
func (s *RefundRequirementService) MarkRequiresRefund(
    ctx context.Context, invoiceID uint64, reason RequireRefundReason,
) (bool, error)

// StartProcessing 运营开始处置：flagged → in_progress。
// 记录处置凭证（refund id / credit-note id），供后续 resolve 校验一致性。
func (s *RefundRequirementService) StartProcessing(
    ctx context.Context, invoiceID uint64, evidence RefundEvidence,
) error

// ResolveInTx 在退款/冲抵用例的事务内推进到 resolved/offset。
// 若 state 仍为 flagged（运营未手工置 in_progress），允许直接 flagged → resolved。
func (s *RefundRequirementService) ResolveInTx(
    ctx context.Context, invoiceID uint64,
    to RequireRefundState, evidence RefundEvidence,
) error

// Clear 终态：→ cleared。手工端点与退款用例尾段共用。
func (s *RefundRequirementService) Clear(
    ctx context.Context, invoiceID uint64, resolution ClearResolution, evidence string,
) error
```

**设计取舍**：

- **不合并 `StartProcessing`**：退款用例可能因交付守卫失败而中断，此时必须先置 `in_progress` 再动钱，让运营能看到「有人在处理」。否则运营看到 `flagged` 会重复发起。
- **`ResolveInTx` 允许跳过 `in_progress`**：兼容「一键退款」路径（运营直接点退款，没有单独的"认领"动作）。跳过时在同一事务里补写 `in_progress` 痕迹到审计，不写 state 中间值（减少两次 CAS）。
- **`Clear` 允许幂等**：`state='cleared'` 时返回 nil，不报错（DELETE 端点可重复调用）。

### 3.3 续费阻断的精确判据（替换 `AutoRenewService.php:238`）

```sql
-- 新：只看会阻断业务的两态，且必须账单仍在 PAID
SELECT 1 FROM billing_invoices
 WHERE service_id = ?
   AND type = 'renew'
   AND billing_cycle = ?
   AND status = 'paid'
   AND requires_refund_state IN ('flagged','in_progress')
 LIMIT 1
```

命中索引：`idx_requires_refund (requires_refund_state, created_at)` 前缀可用，但 `service_id` 优先，实际应新增 `idx_service_cycle_refund (service_id, type, billing_cycle, requires_refund_state)`（见 §9.2）。

**必须同时保留的两个保护**（否则改判据会引入新缺陷）：

1. `fulfillment_pending=true` 的续费单仍阻断（`ServiceRenewService.php:1380-1381` 的防双扣闸：未明确失败/未履约成功时复用既有已付账单），判据为「同服务同周期存在 `status='paid' AND fulfillment_pending=true` 的续费单」。
2. `admin_manual` 补录续费单不阻断（`ServiceRenewService.php:1360-1365` 的豁免）。

> 也就是说：阻断判据 = `(state ∈ {flagged,in_progress}) OR (fulfillment_pending)`，且都不含补录单。

### 3.4 与旧系统的行为差异（必须让运营知道）

| 场景 | 旧行为 | 新行为 |
| --- | --- | --- |
| 标记后运营退款成功 | state 不存在，flag 仍=1 | 同事务置 `cleared`，`cleared_at` 可查 |
| 标记后运营只做了红字冲抵 | flag 仍=1，无痕迹 | `offset` → `cleared`，`note` 记红字单号 |
| 标记后确认是误标（如补录错误已线下处理） | 无任何解除手段 | `DELETE /refund-requirement` with `resolution=written_off` + evidence |
| 自动续费 | 该服务该周期永久阻断 | 解除后下一调度周期自动恢复 |

---

## 4. 不可一键退款的订单组合与手工冲抵

### 4.1 组合矩阵（由 E-7/E-8/E-10/E-11/E-14 推出）

| 组合 | 判定依据 | 一键退款 | 替代路径 | 备注 |
| --- | --- | --- | --- | --- |
| **A. 订单 CANCELLED + 账单 PAID + 真实网关支付** | `OrderService.php:60-85`（W6） | ❌ `BIL_ORDER_STATUS_INVALID` | **手工补偿**（§4.3）：余额调增 + 审批单 + `written_off` | 最典型的「不可退」组合 |
| **B. 订单 CANCELLED + 账单 PAID + 全 manual 支付** | 同上但支付全 manual | ❌ 订单闸 | **红字冲抵**（§4.2） | 补录语义成立 |
| C. 订单 PAID + 账单 PAID + 已交付服务实例 | `RefundDeliveryGuard.php:36-41` block | ❌ `BIL_REFUND_REQUIRES_ENTITLEMENT` | 先回收权益（§5）；不可回收则补偿 | 主机升级/流量包无回滚能力 |
| D. 订单 PAID + 账单 PAID + 短信包且 `used_count=0` | `SmsPackageService.php:188-196` | ✅ | 需 `revoke` 流水 | 唯一可完整回收的 kind |
| E. 订单 PAID + 账单 PAID + 短信包且已消耗 | 同上 | ❌ | 按剩余未消耗部分退 + `written_off` 记录差额 | 旧口径「一条没用才可退」 |
| F. 订单 PAID + 账单 UNPAID（部分入账） | `InvoiceSettlementService.php:265-267`（W3） | ❌ 账单闸 | 先补齐或取消（受 `paid_cents>0` 限制）→ 实际走补偿 | 悬空收款 |
| G. 无订单 + 账单 PAID（invoice-only 续费/短信） | `InvoicePaidOrchestrator.php:84-95` | ✅（订单闸不触发） | 正常退款 | 注意 `type=new` 的短信单也走这里 |
| H. 账单 REFUNDED | `InvoiceRefundService.php:215-222` | 幂等返回 | 只补 `cleared` | 不得重复入账 |
| I. 账单名下全部支付为 manual（`type=new` 的补录单） | `InvoiceRefundService.php:194-204` | ❌ `系统外收款` | 红字冲抵 | 与 B 重叠 |

### 4.2 红字冲抵（`offset`）的适用与边界

**适用**：组合 B / I ——「补录语义」的账单。

判定必须**逐条复刻**旧实现，不得放宽（`AdminManualEntryV2Service.php:285-298`）：

1. 无订单的补录账单（`type='manual' AND order_id IS NULL`），或
2. 补录订单账单：`admin_manual` 标记（账单或订单快照任一）+ 名下支付**全部 manual 且至少一笔成功**（`:439-467`）。

**拒绝**（`AdminManualEntryV2Service.php:272-282`、`:293-298`）：

- 余额扣款开通的账单（`config_snapshot.paid_from_balance=true`）→ 必须走退款到余额。
- 任何存在非 manual 支付单的账单 → 资金在第三方，必须走退款。

**红字单口径**（`:331-372`）：

- `type='refund'`，`amount_cents = -reversal`，`paid_cents = -reversal`，`origin_invoice_id` = 原单。
- **继承** `service_id`，**不继承** `order_id`（原注释 `:338-341`）。
- 同原单至多一张有效红字（`(origin_invoice_id, type='refund')` 唯一 + 命名锁 + 事务内复查 `:303-325`）。

**新增要求（本设计）**：

1. 冲抵成功后**必须**在同一事务内调用 `ResolveInTx(..., RSStateOffset, evidence{creditNoteID})`，否则状态机断链。
2. 冲抵金额 < 原单实收时，`state` 仍置 `offset`，但 `note` 必须写明「部分冲抵，差额 X 分由审批单 Y 核销」；差额必须另有 `written_off` 证据，不得留空。
3. 禁止对 `requires_refund_state='in_progress'` 且 `note` 指向退款单的账单做冲抵（防「同一笔既退又冲」）。

### 4.3 手工补偿（`written_off`）——组合 A 的唯一出路

**为什么不能"改单"**：把订单改回 PAID 再退款会破坏审计链（订单状态变更无来源单据），且 `ck_invoice_amounts` 与订单投影会出现不可解释的回退。**记账必须新增行，不得改历史行**。

**方案：余额调增 + 审批单**（复用 P3 `ManualAdjustmentService`，`internal/finance/adjustment.go:102-186`）：

1. 运营提交调账申请：`user_id`、`amount_cents = invoice.paid_cents`、`reason = "账单 {invoice_no} 补偿（订单 {order_no} 已取消，退款闸不可用）"`、`requested_by`。
2. 第二位管理员复核 `Approve`（`:130`，CAS `status='pending'`）。
3. 执行时走 `AccountService.ApplyDeltaInTx(+cents)` + `LedgerService.Write(EventManualCredit)`（`internal/finance/ledger.go:160`），**同一事务**写补偿单。
4. 完成后调用 `Clear(invoiceID, resolution=written_off, evidence="adjustment:{adjustment_id};approval:{ticket_no}")`。
5. 审计：`audit.Record{Action:"invoice.refund_requirement.written_off", Detail:"adj=..., approval=..., amount_cents=..."}`，PII 脱敏由 `platform/audit.Redact` 完成（`internal/platform/audit/audit.go:144`）。

**约束**：

- 单笔上限沿用 `MaxManualAdjustmentCents`（`adjustment.go:93`，1000 万元）；超限必须拆单或走上层审批。
- 调账理由不得为占位文本（`placeholderReasons`，`adjustment.go:96-99`）。
- **不得**用 `written_off` 处理「其实可退款」的单：端点必须先校验「一键退款确实不可行」，否则拒绝（见 §7.3 的 `precondition_check`）。
- `written_off` 必须带 `approval_ref`（工单号/审批单号），长度 ≥10；无审批单的 `written_off` 一律 422。

### 4.4 三种处置的决策树（服务端必须实现为可执行判定，不得只写文档）

```
invoice.state == 'none' ?  → 404（无标记可处理）
invoice.status != 'paid' ? → 409（账单状态不支持，先修状态）
order == null || order.status == 'paid' ?
    ├─ 是 → 白名单 type ∈ {new, renew, upgrade} ?
    │        ├─ 是 → 交付守卫与权益可回收？ → 是：退款(refunded) / 否：补偿(written_off)
    │        └─ 否（recharge/deduction/manual...） → 仅 manual 语义可冲抵，否则补偿
    └─ 否（order.status == 'cancelled'）
             ├─ 全 manual 支付 → 红字冲抵(offset)
             └─ 否则 → 手工补偿(written_off)
```

该判定必须以 `GET /admin/invoices/{id}/refund-requirement`（新增只读端点，见 §7.1）暴露为 `allowed_actions: [refund, offset, write_off]`，前端据此置灰按钮——**不得让前端自行推断**（对齐 `ServiceAllowedActions` 的 fail-closed 原则）。

---

## 5. 防套利方案（`C-BIL-031c`）

### 5.1 威胁模型（具体到可执行的攻击步骤）

| 攻击 | 步骤 | 旧系统为何失败 | 后果 |
| --- | --- | --- | --- |
| A1 短信包套利 | 买 SMS 包（账单 `type=new` 或历史 `upgrade`）→ 立刻申请退款到余额 → 包仍在 | 退款只校验类型白名单（`InvoiceRefundService.php:91` 含 UPGRADE；`type=new` 直接命中），**从不调用任何 revoke**；`TYPE_REVOKE` 无写入方（E-27） | 白拿包（实打实丢钱） |
| A2 流量包套利 | 买流量包（`upgrade` + `meta.kind='traffic_package'`）→ 退款 | 同上；且流量包是上游直接购买，本地无扣回实现（E-29） | 白拿流量 |
| A3 主机升级套利 | 升级主机配置（`upgrade` + `kind='host_upgrade'`）→ 退款 | 同上；无降配实现（E-30） | 白拿配置 |
| A4 交付后套利 | 服务已 ACTIVE 后仍退款 | 交付守卫可配置为 `warn`/`off`（`RefundDeliveryGuard.php:38-41`），线上若为 warn 则只记录不阻断 | 退款后继续用服务 |
| A5 部分退款套利 | 先退 90%，再用剩余可退额叠加 | 退款额计算已扣已退累计（`InvoiceRefundService.php:569-574`），此路径**旧系统正确**；但权益回收未按比例处理 | 权益与退款金额不匹配 |
| A6 返利叠加套利 | 拿全额返佣 → 退款 90% | 旧系统已按比例回退（`:385-395`），**正确**；但 `UPGRADE` 账单不退返利（`InvoicePaidOrchestrator.php:93-95`），不构成此攻击 | — |

> A5/A6 在旧系统已被正确处理，本文只要求**不得回退**这两条防线。

### 5.2 方案：回收计划（revocation plan）先于动钱

**核心原则**：退款是「撤销交易」，必须先确定「撤销什么」并把结果落库，再动钱。顺序反了（先退款后回收）就必然有窗口。

```
① 解析账单 → 得到权益清单（EntitlementPlan）
② 逐项校验可回收性（fail-closed：任一项不可回收 → 整个退款拒绝）
③ 在同一事务内执行回收（每项幂等）
④ 写 revocation_evidence（回收了什么、批量结果）
⑤ 才允许 AccountService 入账 + RefundService.Create + 状态推进
```

P3 已有 ③④ 的骨架（`refund.go:193-199`），但缺 ①② 的「清单」概念与 ⑤ 的原子边界。本设计补齐：

```go
// Entitlement 是被账单授予的一项权益（回收的最小单位）。
type Entitlement struct {
    Kind string   // "sms_package" | "traffic_package" | "host_upgrade" | "service"
    RefID uint64  // 资源包 ID / 服务 ID
    // Revocable 为 false 时，退款必须被拒绝（不得静默跳过）
    Revocable bool
    // Reason 说明不可回收原因（如 "流量包已在上游购买，无扣回接口"）
    Reason string
}

// EntitlementPlanner 由 cmd/ 注入（各域实现，finance/billing 不 import 业务域）。
// 必须在**只读**阶段完成，不得有副作用。
type EntitlementPlanner interface {
    PlanForInvoice(ctx context.Context, invoiceID uint64) ([]Entitlement, error)
}

// EntitlementRevoker 逐项回收；必须幂等（重复调用无副作用）。
type EntitlementRevoker interface {
    Revoke(ctx context.Context, e Entitlement, reason string) (RevocationResult, error)
}
```

**关键裁决**：

- **`PlanForInvoice` 返回空清单 ≠ 无需回收**。空清单只允许两种情况：① 账单类型明确无权益（`recharge`/`deduction`/`referral_credit`）；② 该 kind 在注册表里显式声明「无权益」。其余一律视为规划失败 → 拒绝退款（`BIL_REFUND_REQUIRES_ENTITLEMENT`）。
- **不可回收即拒绝**（fail-closed）。旧系统 `revoke_entitlements=false + no_revoke_justification` 的口子（`api/openapi.yaml:10891-10899`）必须配**独立高危权限码**，且 `no_revoke_justification` 长度 ≥20、需另一管理员复核，审计级别等同手工调账。默认**不提供**该口子（配置关闭）。
- **回收粒度按 kind 分派**：

| kind | 回收动作 | 旧系统可用原语 | 结论 |
| --- | --- | --- | --- |
| `sms_package` | 资源包 `adjust(-remaining, 'revoke')` + 状态置 `revoked` | `SmsPackageService::adjust`（`SmsPackageService.php:99-138`），**当前无调用方** | ✅ 可完整回收（包未曾消耗时） |
| `sms_package`（已部分消耗） | 只能回收剩余量，已消耗部分不可退 | `isRefundable` 要求 `used_count=0`（`:188-196`） | 只退未消耗部分；差额走 `written_off` |
| `traffic_package` | 无本地扣回 → 尝试上游反向购买/降配 | **无**（E-29） | ❌ `Revocable=false` → 拒绝退款，或走人工补偿 |
| `host_upgrade` | 无降配实现 | **无**（E-30） | ❌ `Revocable=false` → 拒绝退款 |
| `service`（新购主机） | 终止服务 + 上游销毁 | 旧系统有服务终止能力（`ServiceStatus::TERMINATED`） | 需要显式确认；销毁不可逆 → 必须 `reviewer_id` |

### 5.3 「已使用即不可退」的硬口径（防止 90% 白用）

旧系统对短信包已有正确口径（`SmsPackageService.php:188-196`），但只用于展示，退款入口并未调用。本设计要求：

```sql
-- 退款前置校验（在同一事务内、加锁读）
-- 1) SMS 资源包：任何已消耗即不可整包退
SELECT used_count, remaining_count, total_count FROM sms_resource_packs
 WHERE invoice_id = ? FOR UPDATE;
-- used_count > 0 → 只允许按 remaining/total 比例退款，其余 writt-off 记录
```

**按比例退款公式**（整数分，禁止 float）：

```
refundable_cents = floor(paid_cents * remaining_count / total_count)
```

- 余数（`paid_cents - refundable_cents`）记录为 `written_off` 的差额，not 退款。
- 该计算必须用整数运算 + 显式舍入说明（`floor` 向下取整，差额归平台，绝不多退）。

### 5.4 防「退款撤销」被滥用（新增风险的闭环）

退款撤销（§6）本身是新引入的攻击面：

| 攻击 | 防护 |
| --- | --- |
| 用户先退款（拿回余额）→ 再撤销（余额被扣回）→ 却仍保留权益 | 撤销时必须**同时**恢复权益或明确记录「权益未恢复」，且 `entitlement_state` 单调：已回收的不得因撤销而静默"复活" |
| 余额已被花掉，撤销时扣成负余额 | 撤销前必须校验 `available_cents >= refund_amount_cents`；不足则**拒绝撤销**（不允许负余额制造） |
| 反复退款/撤销刷流水（虚增交易额、刷返利） | 撤销次数上限（每退款单 ≤1 次）；撤销后再退款需新退款单且受同一上限约束；返利回退/恢复必须与撤销配对，不得重复发放 |

### 5.5 审计与可观测

每个回收动作必须落一条 `audit.Entry`：

```go
audit.Entry{
    ActorType: audit.ActorAdmin,       // 或 system（自动退款路径）
    ActorID:   opID,
    Action:    "invoice.refund.entitlement_revoked",
    TargetType:"invoice",
    TargetID:  invoiceID,
    Result:    audit.ResultSuccess,
    Detail:    "kind=sms_package ref=123 delta=-500 result=revoked",
}
```

**必须打点的指标**（供 P5 告警）：

- `refund_blocked_no_revocable_entitlement` 计数（说明有用户在尝试 A1~A3）。
- `written_off_total_cents` 按原因分组（超阈值告警）。
- `refund_requirement_flagged_total` / `cleared_total` 比值（长期失衡说明处置停滞）。

---

## 6. 退款撤销（refund revocation）

### 6.1 定义与边界

| 项 | 裁决 |
| --- | --- |
| 是什么 | 对**已完成的退款**做冲销：把退回余额扣回、作废/回滚回收证据、退款单状态转 `reversed`、账单状态按规则回退 |
| 不是什么 | **不是**删除退款单；**不是**修改台账历史行；**不是**把 `requires_refund_state` 倒退（状态机单向） |
| 谁可发起 | 仅 admin，**双人复核**（申请人 + 复核人不同）；system 只能在「对账补偿」场景发起，且必须有对账差异单号 |
| 触发场景 | ① 退款金额错误（多退）② 退款对象错误（退错账单）③ 退款后确认商品本应交付（误判未交付）④ 支付网关侧拒付/撤销 |
| 与红字冲抵区别 | 红字冲抵**只平账面、不动余额**（`AdminManualEntryV2Service.php:262-264`）；退款撤销**必须扣回余额**，因为它撤销的是真实的余额入账 |

### 6.2 数据结构

新增表 `billing_refund_reversals`（新迁移，见 §9.1；不改 000001/000002）：

```sql
CREATE TABLE billing_refund_reversals (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  reversal_no       VARCHAR(40)  NOT NULL,
  refund_id         BIGINT UNSIGNED NOT NULL COMMENT 'finance_refunds.id（被冲销的退款）',
  invoice_id        BIGINT UNSIGNED NOT NULL,
  user_id           BIGINT UNSIGNED NOT NULL,
  amount_cents      BIGINT NOT NULL COMMENT '冲销金额（正数；实际扣回 amount_cents）',
  status            VARCHAR(16) NOT NULL DEFAULT 'pending'
                    COMMENT 'pending/succeeded/failed(余额不足被拒)/cancelled',
  reason            VARCHAR(500) NOT NULL DEFAULT '',
  entitlement_state VARCHAR(16) NOT NULL DEFAULT 'unknown'
                    COMMENT 'restored/not_restored/unknown：权益是否恢复',
  requested_by      BIGINT UNSIGNED NOT NULL,
  approved_by       BIGINT UNSIGNED NULL COMMENT '第二位复核人（必须 != requested_by）',
  ledger_entry_id   BIGINT UNSIGNED NULL COMMENT '扣回余额的台账行',
  idempotency_key   VARCHAR(128) NOT NULL,
  trace_id          VARCHAR(64) NULL,
  created_at        DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_reversal_no (reversal_no),
  UNIQUE KEY uk_refund_reversal (refund_id, idempotency_key),
  KEY idx_invoice (invoice_id, id),
  CONSTRAINT ck_reversal_amount CHECK (amount_cents > 0),
  CONSTRAINT ck_reversal_reviewer CHECK (
    status <> 'succeeded' OR (approved_by IS NOT NULL AND approved_by <> requested_by)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='退款撤销单：冲销一次已完成的退款（不动历史行，只新增）';
```

**同时**需要 `finance_refunds.status` 增加 `reversed` 值（E-48：P3 只有 `completed/processing/failed`）。这需要**新迁移**（`ALTER TABLE ... MODIFY status ...`），不属于改既有迁移。

> **对外契约冲突**：OpenAPI `RefundStatus` 只有 `pending/succeeded/failed`（E-47）。裁决：
> - **不复用** `Refund.status` 表达撤销，改为新增字段 `reversal_status: null | pending | succeeded | failed`，与 `Refund.status` 正交。
> - 理由：直接加枚举值会破坏所有已生成的客户端 switch 分支（`internal/gen/api.gen.go:1778-1793`），且历史 `completed` 与对外 `succeeded` 本就不是一一映射。
> - 该决策需要同步修订 `api/openapi.yaml`（不在本文写作范围，登记为 §10 未决项 U-3）。

### 6.3 执行顺序（严格）

```
T0 校验（只读）：refund.status=completed；无既有 succeeded 撤销单；reviewer != requester
T1 事务开始
   T1.1 SELECT ... FOR UPDATE refund (= finance_refunds 行)
   T1.2 SELECT ... FOR UPDATE account（users → finance_accounts 锁序，对齐旧系统）
   T1.3 available_cents >= amount_cents ？不足 → 失败滚动（不制造负余额）
   T1.4 复核人校验（approved_by ≠ requested_by）—— 事务内二次校验，防审批后被改
   T1.5 插入 billing_refund_reversals(status='pending')
   T1.6 ApplyDeltaInTx(-amount_cents) + LedgerService.Write(EventRefundDebit)
        （P3 已登记 EventRefundDebit = "refund_debit"，ledger.go:39 —— 当前**无调用方**，本用例是其首个使用方）
   T1.7 更新 refund.status='reversed'（CAS：WHERE status='completed'）
   T1.8 更新 reversal(status='succeeded', ledger_entry_id=?, entitlement_state=?)
   T1.9 权益处理：已回收则记录 not_restored（默认不恢复，见 6.4）；未回收则记录 restored=不适用
   T1.10 账单状态回退：full reversal → invoice.status 回 'paid'（CAS WHERE status='refunded'）；
        partial reversal → 只回写 refund_amount 投影
   T1.11 requires_refund_state 处理：若因本次退款被置 cleared，撤销后必须重新置
        'flagged'（reason 沿用，note 追加 'reversal:{no}'）——**这是唯一允许的状态"倒退"，
        且必须走独立方法 ReopenForReversal，不得用通用 CAS 绕过审计**
T2 事务提交
T3 提交后（失败只告警不阻断）：审计、通知、指标
```

**为什么 T1.11 是必要的例外**：撤销退款等于「这笔钱又变成待处理」，若不重新 `flagged`，续费阻断解除而钱尚未真正结清 → 与 D5 的语义矛盾。审计必须显式记录该倒退。

### 6.4 权益恢复政策

| 情形 | 默认 | 理由 |
| --- | --- | --- |
| 退款后**从未被使用**的资源包 | 不自动恢复（`not_restored`），由运营手工补发 | 自动恢复需要包内容快照，且可能已过期；手工补发可留痕 |
| 退款后已被撤销的短信包 | 同上 | — |
| 服务实例（退款后已终止） | **绝不恢复** | 上游已销毁，恢复等于重新开通（要钱） |
| 不存在权益（recharge/deduction） | `restored`(不适用) | — |

> 原则：**撤销退款不自动恢复权益**。这不是遗漏，而是 fail-safe：宁可人工补，不可自动"复活"已被收回的东西。

### 6.5 幂等与并发

- `(refund_id, idempotency_key)` 唯一（DDL 中 `uk_refund_reversal`）。
- 同 `refund_id` 只允许 **一条** `succeeded` 撤销单：`INSERT` 前 CAS 检查 + 唯一索引兜底（可用生成列 `active_refund_id` 或由应用层事务内 `SELECT ... FOR UPDATE` 保证）。
- 与退款并发：撤销必须持有与退款相同的锁序（users → finance_accounts → invoice → refund），否则会出现「边退边撤」的中间态。
- 撤销失败（余额不足）必须**显式落库** `status='failed'` 并保留原因，不得静默回滚——否则运营看不到"为什么撤不了"。

---

## 7. `ack_pending` API 端点（双人复核 + 审计）

### 7.1 端点清单

| 方法 | 路径 | 用途 | 幂等 | 权限 |
| --- | --- | --- | --- | --- |
| GET | `/api/v1/admin/finance/ack-pending-operations` | 列表（分页 + 状态筛选） | — | `finance.ack_pending.read` |
| GET | `/api/v1/admin/finance/ack-pending-operations/{id}` | 详情（含 `result_json` 摘要、trace_id） | — | 同上 |
| POST | `/api/v1/admin/finance/ack-pending-operations/{id}/resolve` | 核销 | **必须** | `finance.ack_pending.resolve` |
| GET | `/api/v1/admin/invoices/{id}/refund-requirement` | 只读：状态 + `allowed_actions` | — | `finance.refund_requirement.read` |
| POST | `/api/v1/admin/invoices/{id}/refund-requirement` | 置 `in_progress`（认领） | 必须 | `finance.refund_requirement.write` |
| DELETE | `/api/v1/admin/invoices/{id}/refund-requirement` | 置 `cleared` | 必须 | 同上 |
| POST | `/api/v1/admin/invoices/{id}/refund-reversals` | 发起退款撤销（申请） | 必须 | `finance.refund.reverse` |
| POST | `/api/v1/admin/invoices/{id}/refund-reversals/{rid}/approve` | 复核执行 | 必须 | `finance.refund.reverse.approve`（**不同角色**） |

> 前三条与第二条已是既有契约（E-38），本文只补「服务层缺什么」与「handler 缺什么」。后五条是新增，需同步 OpenAPI（登记 U-1）。

### 7.2 `resolve` 的请求/响应与状态映射

请求（沿用生成物 `internal/gen/api.gen.go:7683-7690`）：

```json
{
  "outcome": "confirmed_success | confirmed_failure | compensated",
  "evidence": "≥10 字符，核对依据（网关流水号/账单号/对账单号）",
  "reviewer_id": "第二位复核人 ID（不得与当前操作人相同）"
}
```

**状态映射（本设计的核心修正）**：

| outcome | 终态 status | 附加动作 | 是否允许同键重试 |
| --- | --- | --- | --- |
| `confirmed_success` | `succeeded` | 写 `result_json` 的 `manual_resolution` 段（outcome/evidence/reviewer/at） | 否（已成功） |
| `confirmed_failure` | `failed` | 记 `error_message` = `manual: {evidence}` | 是（允许重试原操作） |
| `compensated` | `failed` | **必须**先在同一事务内落补偿单据（调账/红字/退款），把单据号写进 `result_json` | 是 |
| （不允许） | `processing` | — | — |

**为什么不能一律置 `failed`**（E-39 的缺陷）：`confirmed_success` 表示「资金确实已经动了且业务已完成」。置 `failed` 会让同一 Idempotency-Key 的下一次请求**重新执行资金操作** → 二次扣款。必须置 `succeeded` 并让 `Begin` 走重放分支（`operation.go:174-177`）。

### 7.3 双人复核的实现（D9）

**问题**：`cmd/api/auth_wiring.go:70-89` 的 `requireAuth` 取出 `claims` 后只做 `RequireType`，**未写入 context**；handler 无法得知「当前操作人是谁」，更无法校验 `reviewer_id != current_actor`。

**方案**：

1. 在 `platform/authz` 增加只读访问器（不改校验逻辑）：

```go
// WithClaims / ClaimsFrom：把已校验的 claims 放进 context，供 handler 读取。
// 只允许由中间件写入；业务层只读。
func WithClaims(ctx context.Context, c *Claims) context.Context
func ClaimsFrom(ctx context.Context) (*Claims, bool)
```

2. `requireAuth` 在校验成功后 `r = r.WithContext(authz.WithClaims(r.Context(), claims))`（`auth_wiring.go:87` 之前插入一行）。
3. handler 从 `ClaimsFrom` 取 `Subject`（管理员 ID 字符串，`codec.go:82-90`）→ 转 `uint64`；解析失败一律 403，不得 fallback 到 0。
4. `reviewer_id` 必须：① 存在且 ≠ 当前操作人；② 是一个**有效 admin**（查 `admin_users.status=active`）；③ 该管理员**具备** `finance.ack_pending.resolve` 权限（复核人也必须有权限，否则「随便找个 ID」就能过）。
5. 两个身份都写审计：`Detail: "operator=..., reviewer=..., outcome=..., evidence_len=..."`。

**服务层签名扩展**（P3 契约需增量，不改语义）：

```go
// ResolveAckPendingV2：带 outcome 与复核人。
// 现有 Resolve(id, operatorID, note) 保留为「只允许 confirmed_failure」的窄接口，
// 或标记 Deprecated 并移除（推荐后者，避免调用方误用）。
ResolveAckPendingWithOutcome(
    ctx context.Context, id uint64,
    operatorID, reviewerID uint64,
    outcome AckOutcome, evidence string,
) (int64, error)
```

**CAS 约束**：`UPDATE ... SET status=?, ... WHERE id=? AND status='ack_pending'`；受影响 0 行 → 409 `FIN_CONCURRENT_MODIFIED`（对齐 `operation.go:265-268`）。

### 7.4 `ack_pending` 与「财务运营面」的关系

- `ack_pending` 记录**不复用** `requires_refund` 状态机：前者是「幂等记录卡住」，后者是「已付账单待退款」。两者独立，但在运营视野里应并列展示（`DashboardSummary.ack_pending_operations` 已存在，`api/openapi.yaml:13615-13621`）。
- `ack_pending` 记录被核销为 `compensated` 时，若补偿方式是「退款」，则退款本身会推进 `requires_refund_state`——**两个状态机通过"补偿单据号"关联，不互相写字段**。
- 清理：`ack_pending` 永不参与 TTL（旧系统 `PruneFinanceOperationsCommand.php:45-47` 的正确做法必须保留）。

### 7.5 与 P3 已实现代码的对接点（逐文件、逐符号）

| P3 现有 | 行号 | 对接动作 |
| --- | --- | --- |
| `OperationStatus` 四态 | `operation.go:14-38` | **不改**；`succeeded` 已可表达 confirmed_success |
| `OperationRepository` 契约 | `operation.go:56-92` | **新增方法** `ResolveAckPendingWithOutcome(ctx, id, operatorID, reviewerID, status, note) (int64, error)`；现有 `ResolveAckPending` 保留但标注 deprecated |
| `OperationService.Begin` | `operation.go:143-193` | **不改**；`ack_pending` 分支（`:180-184`）已正确返回 `FIN_ACK_PENDING` |
| `OperationService.Resolve` | `operation.go:254-270` | **保留**窄语义（仅 confirmed_failure），并新增 `ResolveWithOutcome` |
| `ListAckPending` | `operation.go:273-278` | **不改**；分页在 handler 层做（当前 limit 上限 200，需改为游标或 offset+total） |
| `validateOperation` | `operation.go:281-310` | **不改** |
| 内存替身 `memOps` | `operation_test.go:92-140` | 需加 `ResolveAckPendingWithOutcome` 实现，并把 `:125` 的硬编码 `OpFailed` 改为按入参 |
| 表 `finance_operations` | `000001_init_finance.up.sql:129-152` | **不改**；但需要新迁移增加 `resolved_by` / `resolved_reviewer_id` / `resolved_at` / `resolution_outcome` 四列（用于审计与查询；当前只能把信息塞进 `error_message`，无法结构化查询） |
| 错误码 `FIN_ACK_PENDING` | `errs.go:53,98,134` | **不改**；新增 `FIN_ACK_OUTCOME_INVALID`（422）与 `FIN_REVIEWER_CONFLICT`（409） |
| `requireAuth` | `cmd/api/auth_wiring.go:70-89` | **必须改**：校验后注入 claims context |
| 生成桩 `AdminResolveAckPending` | `internal/gen/api.gen.go:11647` | 由 `cmd/api` 实现；参数已有 `id` `params` |
| `ApplicationService` 注入 | 尚无 `cmd/api` 业务路由 | 需新建 `internal/billing` 域并在 `cmd/api/main.go:149-177` 挂路由 |

> **域归属**：`requires_refund` 状态机与退款撤销属于 **billing** 域（账单状态机），`ack_pending` 核销属于 **finance** 域（幂等/资金）。二者跨域只能经接口：
> - `billing` 定义 `AckPendingResolver` 接口（在自己的包内），由 `cmd/` 注入 `*finance.OperationService` 的适配器。
> - `finance` 定义 `InvoiceRefundStateReader` 接口，由 `cmd/` 注入 `billing` 实现。
> - **禁止** `billing` import `finance` 实现包，反之亦然（《重构任务文档》域隔离规则）。

---

## 8. 与 P3 已实现代码的完整对接清单

### 8.1 直接复用（零改动）

| 符号 | 位置 | 用途 |
| --- | --- | --- |
| `finance.OperationStatus` / `OpAckPending` | `internal/finance/operation.go:14-38` | 状态值 |
| `finance.OperationService.Begin/AckPending/Fail/Succeed` | 同 `:143-249` | 幂等外壳 |
| `finance.Session` 无关；`AccountService.ApplyDeltaInTx` | `internal/finance/account.go:173-200` | 撤销退款扣款 |
| `finance.AccountService.ApplyDeltaWithLock` | `:155-163` | 拿 `AccountLock` 凭据 |
| `finance.LedgerService.Write` | `internal/finance/ledger.go:160-206` | 台账（含 `balance_after` 断言） |
| `finance.LotService.Allocate` | `internal/finance/lot.go:174-225` | 撤销后的批次回补（`strict=false` 用于兼容历史虚高） |
| `finance.EventRefundDebit` | `ledger.go:39` | **首个使用方**（当前无调用方） |
| `finance.RefundService.Create` | `internal/finance/refund.go:141-232` | 退款单 + 分摊证据 |
| `finance.EntitlementRevoker` | `refund.go:75-83` | 回收接口（需扩展为多 kind） |
| `finance.ManualAdjustmentService` | `internal/finance/adjustment.go:102-186` | `written_off` 补偿 |
| `finance.ReconciliationService` | `internal/finance/reconciliation.go:88-190` | 对账差异登记（撤销失败时用） |
| `platform/audit.Recorder.Record` | `internal/platform/audit/audit.go:85-101` | 双人复核审计 |
| `platform/idempotency.Manager.Do` | `internal/platform/idempotency/idempotency.go:138` | HTTP 层幂等 |
| `platform/errs` 错误码 | `internal/platform/errs/errs.go` | 新增码须同时登记 `codeStatus`/`codeTitle` |

### 8.2 需扩展（增量，不破坏既有调用方）

| 目标 | 现有 | 增量 |
| --- | --- | --- |
| `OperationRepository` | 4 个方法（`operation.go:56-92`） | `+ ResolveAckPendingWithOutcome`、`+ GetByID`（详情端点需要） |
| `OperationService` | 6 个方法（`operation.go:143-278`） | `+ ResolveWithOutcome`、`+ Get`；`ListAckPending` 加 offset/total |
| `EntitlementRevoker` | 单一 `RevokeForInvoice`（`refund.go:80-83`） | 改为按 `Entitlement` 逐项回收；旧方法保留为组合调用 |
| `RefundService.Create` | 只写退款单 | 增加 `Plan` 校验参数（可选，nil 表示沿用旧行为，便于灰度） |
| `billing_invoices` | 列已定稿（`SCHEMA-DESIGN.md:353-363`） | 新增索引 `idx_service_cycle_refund`（§9.2） |
| `finance_operations` | 无核销字段 | 新增 4 列（§7.5） |
| `finance_refunds` | 3 态（`refund.go:16-38`） | 新增 `reversed`（新迁移，不改 000002） |
| `cmd/api` 路由 | 仅健康检查（`cmd/api/main.go:166-177`） | 挂 `/api/v1/admin/**` 业务路由 + `authz.WithClaims` |

### 8.3 必须新建

| 文件（建议） | 内容 | 归属 |
| --- | --- | --- |
| `internal/billing/refund_requirement.go` | 六态状态机 + `MarkRequiresRefund` / `StartProcessing` / `ResolveInTx` / `Clear` / `ReopenForReversal` | billing |
| `internal/billing/refund_requirement_repo.go` | 仓储契约（CAS 更新） | billing |
| `internal/billing/refund_reversal.go` | 撤销单服务（§6.3 顺序） | billing |
| `internal/billing/entitlement.go` | `EntitlementPlan` / `EntitlementPlanner` 接口 + kind 注册表 | billing |
| `internal/billing/api.go` | 唯一导出面（对齐 `internal/finance/api.go` 的做法） | billing |
| `internal/billing/handler_admin.go` | 8 个 handler（§7.1） | billing |
| `cmd/api/billing_wiring.go` | 依赖注入 + 权限码校验 | 装配 |
| `platform/authz/context.go` | `WithClaims` / `ClaimsFrom` | platform |
| `db/migrations/0000XX_billing_lifecycle.up.sql` | §9.1 的三张表/两处 ALTER | 迁移 |
| `db/queries/billing/refund_requirement.sql` | sqlc 查询（CAS 更新） | 查询 |

> **sqlc 现状**：`db/queries/` 只有 `finance/accounts.sql`（E：`db/queries/finance/` 实测仅 1 文件），`db/gen/` 只有 `accounts.sql.go` 等 4 个文件。`FinanceOperation` 等模型已有（`db/gen/models.go:96`）但**无对应查询**——因此 `operation.go` 目前没有 sqlc 实现。本批必须先补 `db/queries/finance/operations.sql`，否则 `cmd/` 无法装配。

---

## 9. Schema 变更（新迁移，不改 000001/000002）

### 9.1 迁移编号冲突（D10，必须先裁决）

`db/migrations/` 实际已有：

- `000001_init_finance`
- `000002_finance_idempotency`

而 `SCHEMA-DESIGN.md:564-583` 规划 `000002_init_billing`、`000003_init_catalog`… → **编号已错位**。

**裁决**：本设计的迁移使用 **`000003_billing_lifecycle`**（在既有 000002 之后，且不与计划中的 `000002_init_billing` 冲突——那个编号**已不可用**，billing 建表迁移必须重新指派，建议改为 `000016_init_billing` 并追加在 15 域之后，或直接采用「按时间戳命名」的 golang-migrate 惯例）。

> 该裁决影响 `SCHEMA-DESIGN.md` §6.1 的整个编号表，属于**文档级修正**，列入 §10 U-2，本批不改文档（越界）。

### 9.2 `000003_billing_lifecycle.up.sql` 内容

```sql
-- 前置：billing_invoices 由 0000XX_init_billing 创建（编号待裁决）。
-- 本迁移只做「生命周期所需的增量」，不含建表。

-- 1. 续费阻断判据的覆盖索引（§3.3）
ALTER TABLE billing_invoices
  ADD KEY idx_service_cycle_refund
      (service_id, type, billing_cycle, requires_refund_state);

-- 2. 退款撤销单（§6.2）
CREATE TABLE billing_refund_reversals ( ... );  -- 见 §6.2 DDL

-- 3. finance_refunds 增加 reversed 状态（不改 000002）
--    MySQL 的 CHECK 若已存在需先删再加；000001 的 DDL 无 status CHECK，
--    仅 ck_refund_positive（000001:188），故只需改注释。
ALTER TABLE finance_refunds
  MODIFY COLUMN status VARCHAR(16) NOT NULL DEFAULT 'completed'
    COMMENT 'processing/completed/failed/reversed（reversed 由 000003 引入）';

-- 4. finance_operations 核销字段（§7.5）
ALTER TABLE finance_operations
  ADD COLUMN resolved_by          BIGINT UNSIGNED NULL COMMENT '操作人（handler 注入）' AFTER finished_at,
  ADD COLUMN resolved_reviewer_id BIGINT UNSIGNED NULL COMMENT '第二位复核人' AFTER resolved_by,
  ADD COLUMN resolution_outcome   VARCHAR(24) NULL
      COMMENT 'confirmed_success/confirmed_failure/compensated' AFTER resolved_reviewer_id,
  ADD COLUMN resolved_at          DATETIME(3) NULL AFTER resolution_outcome,
  ADD CONSTRAINT ck_ack_resolution CHECK (
    status <> 'ack_pending' OR resolution_outcome IS NULL
  ),
  ADD CONSTRAINT ck_ack_reviewer_distinct CHECK (
    resolved_reviewer_id IS NULL OR resolved_reviewer_id <> resolved_by
  );
```

**关键点**：

- `ck_ack_resolution` 保证「还在 ack_pending 时不得有 resolution」；写入 resolution 必须同时把 status 推进（不允许出现 `ack_pending + outcome` 的组合）。
- `ck_ack_reviewer_distinct` 在 DB 层兜住「同一人复核」；应用层还要校验权限（§7.3 第 4 点）。
- **不新增** `requires_refund` 相关列——已在 SCHEMA-DESIGN 定稿，billing 建表时一并落。

### 9.3 down 迁移

```sql
ALTER TABLE finance_operations
  DROP CHECK ck_ack_reviewer_distinct,
  DROP CHECK ck_ack_resolution,
  DROP COLUMN resolved_at,
  DROP COLUMN resolution_outcome,
  DROP COLUMN resolved_reviewer_id,
  DROP COLUMN resolved_by;
DROP TABLE IF EXISTS billing_refund_reversals;
ALTER TABLE billing_invoices DROP KEY idx_service_cycle_refund;
-- finance_refunds.status 的注释回退（值域回退需先确认无 reversed 行）
```

**down 必须能执行**（SCHEMA-DESIGN 规则），但**生产不自动执行**。回退前必须 `SELECT COUNT(*) FROM finance_refunds WHERE status='reversed'` = 0，否则拒绝（迁移脚本加守卫）。

---

## 10. 未决项（需人工/审查裁决，不在本批自行决定）

| # | 未决项 | 影响 | 建议 |
| --- | --- | --- | --- |
| U-1 | 新增 5 个端点（refund-requirement GET/POST、refund-reversals×2、ack detail）需改 `api/openapi.yaml` | 生成物需重新生成，diff 会很大；且会触碰 P1-API-DESIGN 已 PASS 的产物 | 单独立批（P1-API-DESIGN-2），由审查方确认是否允许在 P3 前改 OpenAPI |
| U-2 | 迁移编号表（SCHEMA-DESIGN §6.1）与实测 000001/000002 冲突 | 13 域建表迁移的编号全部要重排 | 建议改为时间戳命名；需审查方裁决 |
| U-3 | `RefundStatus` 对外枚举是否加 `reversed`（§6.2） | 破坏已生成客户端 | 建议新增正交字段 `reversal_status`，不动既有枚举 |
| U-4 | `written_off` 的 `approval_ref` 从哪来（工单系统？人工输入？） | 决定 §4.3 第 4 步的可执行性 | 若暂无用工单，允许人工输入审批单号但必须 ≥10 字符并双人复核 |
| U-5 | 流量包/主机升级「无回收原语」是否接受「一律拒绝退款」 | 直接影响用户体验与客服工单量 | 建议先拒绝 + 走补偿，待上游提供反向接口再开 |
| U-6 | `revoke_entitlements=false` 高危口子是否保留 | 保留即可绕过 A1~A3 防护 | 建议**默认关闭**，仅 `prod` 配置显式开启且需 `no_revoke_justification ≥20` + 双人复核 |
| U-7 | `ReopenForReversal`（§6.3 T1.11）的权限码 | 允许状态倒退是高危动作 | 建议 `finance.refund_requirement.reopen`，仅超管 |
| U-8 | `finance_operations` 的 `resolved_*` 是否该进 `result_json` 而非独立列 | 独立列便于索引查询，JSON 便于扩展 | 建议独立列 + 关键信息同时写 JSON（冗余但可查） |

---

## 11. 验收标准（可机器验证）

### 11.1 单元测试（`go test ./internal/billing/... -race`）

| # | 用例 | 断言 |
| --- | --- | --- |
| T1 | `MarkRequiresRefund` 对 `status='unpaid'` 的账单 | 返回错误，状态仍 `none` |
| T2 | 同一账单连续调用两次 `MarkRequiresRefund` | 第二次返回 `(false, nil)`，`reason` 不被覆盖 |
| T3 | `MarkRequiresRefund` 并发（两个 goroutine + CAS 替身） | 只有一个返回 `true`，DB 中 state 只转移一次 |
| T4 | `StartProcessing` 在 `state='none'` 时 | 返回 409，不写任何列 |
| T5 | `ResolveInTx(to=resolved)` 且 `state='flagged'` | 成功（允许跳过 in_progress），审计记 `skipped_claim` |
| T6 | `Clear` 从 `flagged` 带 `resolution=written_off` 但无 `approval_ref` | 422 |
| T7 | `Clear` 从 `flagged` 带 `resolution=refunded` | 409（必须先 resolved） |
| T8 | `Clear` 幂等（连续两次） | 第二次返回 nil，`cleared_at` 不变 |
| T9 | 状态机全转移：用表驱动跑 §2.1 转移表每一行（允许/拒绝） | 与表逐行一致 |
| T10 | `ReopenForReversal` 只能从 `cleared` → `flagged` | 其它 from 状态一律 409 |
| T11 | 续费阻断判据：`state='resolved'` 的续费单 | **不阻断**（这是 D3 的核心回归） |
| T12 | 续费阻断判据：`state='flagged'` 但 `invoice.status='refunded'` | 不阻断 |
| T13 | `PlanForInvoice` 返回空清单但 kind 非白名单 | 拒绝退款（`BIL_REFUND_REQUIRES_ENTITLEMENT`） |
| T14 | 短信包 `used_count>0` 的按比例退款 | 退款额 = `floor(paid*remaining/total)`，差额入 `written_off` |
| T15 | 退款撤销：余额不足 | `status='failed'`，不写台账，不产生负余额 |
| T16 | 退款撤销：`reviewer == requester` | 403，事务不开始 |
| T17 | 退款撤销：同 `(refund_id, idempotency_key)` 重复 | 返回首次结果，不重复扣款 |
| T18 | `ResolveWithOutcome(confirmed_success)` 后同键 `Begin` | 返回 `Replay`（不重试）——**这是 E-39 缺陷的回归** |
| T19 | `ResolveWithOutcome(compensated)` 但补偿单据未落库 | 事务回滚，状态仍 `ack_pending` |
| T20 | `ResolveWithOutcome` 的 CAS：并发两次 | 一次成功、一次 409 |

### 11.2 集成测试（依赖 ADR-011 的降级方案，须标注局限）

- 真实 MySQL 行锁行为：**本机不可验证**（ADR-011），只用 `txMu` 替身。必须在执行卡中如实标注。
- sqlc 生成的 CAS 语句：可用 `sqlmock` 或内存替身断言 SQL 文本包含 `WHERE ... requires_refund_state = ?`。

### 11.3 静态门禁

```bash
cd E:/caiwu/reconstruction
go build ./...                        # exit 0
go vet ./...                          # exit 0
golangci-lint run --allow-parallel-runners ./...   # exit 0, 0 issues
go test ./... -race -count=1          # exit 0
```

- 新增错误码必须同时进 `codeStatus` 与 `codeTitle`，且 `errs_test.go` 的「未登记码拒绝」用例通过。
- **禁止**新增 `//nolint`（除非附 issue 链接与理由，且审查方批准）。
- 域隔离：`go list -deps ./internal/billing` 不得出现 `internal/finance`（除 `platform`）；反之亦然。

### 11.4 变异测试（沿用 P3 的「删防线必变红」要求）

| 变异 | 期望变红用例 |
| --- | --- |
| 把 `MarkRequiresRefund` 的 `state='none'` CAS 条件删掉 | T3 |
| 把 `ResolveInTx` 里的 `ResolveInTx` 调用从退款事务中移出 | T: 退款成功后 state 仍 flagged |
| 把 `Clear` 的 `resolution=refunded ⇒ 前置 resolved` 校验删掉 | T7 |
| 把续费判据改回 `requires_refund = true` | T11 |
| 把 `ResolveWithOutcome` 的 `confirmed_success` 映射改为 `failed` | T18 |
| 把撤销的余额校验删掉 | T15 |
| 把 `PlanForInvoice` 空清单视为「无需回收」 | T13 |
| 把 `reviewer != requester` 校验删掉 | T16 |

---

## 12. 回滚

| 层 | 回滚方式 |
| --- | --- |
| 代码 | `internal/billing/` 为新增目录 → 删除即可；`cmd/api` 的路由注册为新增块 → revert 该 hunk |
| 迁移 | 执行 §9.3 的 down（先确认无 `reversed` 行） |
| 数据 | `requires_refund_state` 新建列在 billing 建表迁移里；若已上线，回退前必须导出 `state <> 'none'` 的行（否则丢失处置进度） |
| 契约 | OpenAPI 变更为独立批次（U-1），可单独 revert |

**回滚验证要求**（P3 教训）：必须在**临时 git 仓库副本**中验证，禁止在主仓库直接 `git checkout` 回退他人文件。

---

## 13. 实施顺序建议（按可独立验收的功能边界拆批，每批 ≤400 行）

| 批 | 内容 | 依赖 |
| --- | --- | --- |
| B1 | `platform/authz` 的 `WithClaims`/`ClaimsFrom` + `requireAuth` 注入 + 测试 | 无 |
| B2 | `finance_operations` 迁移 + `ResolveAckPendingWithOutcome` 仓储/SQL + 单测 | B1（handler 用） |
| B3 | `ack_pending` 三个 handler + 双人复核 + 审计 + 测试 | B1, B2 |
| B4 | `billing/refund_requirement.go` 状态机（不含 HTTP） + 表驱动测试 | 无 |
| B5 | 五个旧写入点改为调用 `MarkRequiresRefund`（旧系统不动，指新系统接线） | B4 |
| B6 | 只读端点（GET requirement + allowed_actions） | B4 |
| B7 | `Clear` 端点（DELETE）+ 审计 | B4, B1 |
| B8 | `entitlement` 规划器 + 短信包回收器 + 退款前置接入 | B4 |
| B9 | 退款撤销（表 + 服务 + 两个端点 + 双人复核） | B4, B7 |
| B10 | 续费阻断判据切换 + 回归测试（T11/T12） | B4 |

> 每批单独写执行卡、单独跑门禁、单独双审（`claude -p` 冷启动）。**不得**把 B1~B10 合成一个「域级批次」——P3-FINANCE 已有 5446 行超限的教训。

---

## 14. 自查（对照红队条目）

| 红队条目 | 本文对应 | 是否闭环 |
| --- | --- | --- |
| N-2（`C-BIL-031b`）：只打标不退款、不可枚举 | §3.1 reason 枚举、§4.4 `allowed_actions`、§2.1 状态机 | ✅ 端点与枚举已给，OpenAPI 待 U-1 |
| N-3（`C-BIL-031c`）：退款不回收权益、UPGRADE 套利 | §5 全章、§5.2 kind 分派表 | ✅ 方案完整；流量包/主机升级为「拒绝退款」（U-5） |
| N-7（`C-BIL-031d`）：无生命周期、退款后不清除、不可一键退款 | §2 状态机、§3.3 续费判据、§4 组合矩阵、§4.3 补偿 | ✅ |
| B-1（`C-FIN-012b`）：ack_pending 零解除路径 | §7 全章、§8.2 扩展点 | ✅ 服务层需增量（E-39 缺陷已指出） |
| B-4：`orders` 无 `requires_refund` 列 | §9.2 不新增该列，沿用 `billing_invoices` | ✅（与 SCHEMA-DESIGN 一致） |

**本文未覆盖、需另行处理**：

- `ack_pending` 的**告警**（连续 N 条进入 → 管理端红点）属 `P1-ALERTING`，不在本文范围。
- 退款撤销的**上游网关侧**（原路退款撤销）不存在——旧系统本就没有原路退款（`InvoiceRefundService.php:269-271` 明示只有余额通道），故撤销也只作用于余额。
- `requires_refund` 的**历史数据迁移**（旧 `invoices.requires_refund=1` 的 41 行）属 ETL，需在 `MIGRATION-MAP.md` 补一条映射规则：`requires_refund=1 ∧ 无退款记录 → state='flagged'`；`requires_refund=1 ∧ 已有完成退款 → state='cleared'`。

