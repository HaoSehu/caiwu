# 审计债务台账

> 记录**已确认成立但尚未修复**的问题。每条必须写明：来源、影响、为什么暂不修、解除条件。
> 禁止把「已知但不管」写成「已修复」。
>
> **2026-11-19 说明**：本文件只覆盖 P3 财务/计费审查过程中产生的债务（D-1~D-10）。
> 2026-11-18 的全仓审计另有一份结构化清单 `docs/AUDIT-2026-11-18.json`
> （129 条：BLOCKER 3 / HIGH 50 / MEDIUM 57 / LOW 19）。**两份不互相替代**：
> 本文件是「已判定暂不修 + 已知解除条件」的台账，JSON 是「全量条目 + 状态」。
> 一条问题若同时出现在两处，以 JSON 的 `status` 为准（它更新更频繁）。

## D-1 退款分摊未校验原消费额度（`refund.go:143`）

> **2026-11-17 部分缓解**：已加 `RefundableCents` + `SumRefundedForInvoice`，
> 校验「同一账单累计退款不超过可退上限」——这挡住了「换幂等键重复退款」。
> **仍未解决**：单条分摊是否超过对应 `consumption.amount_cents`，
> 以及同一 `consumption` 是否被多次引用。

> 另见审查 2 的 #2（`refund.go:193`：退款单与分摊非同一事务）——同一组问题的两面：
> **退款证据的完整性**既要求「分摊额度受原消费约束」，也要求「分摊与退款单原子提交」。

- **来源**：`review-P3-FINANCE-1` #3
- **现象**：`RefundService.Create` 只校验「分摊合计 == 退款额」，未校验：
  1. 单条分摊是否超过对应 `Consumption.AmountCents`
  2. 同一 `Consumption` 是否已被之前的退款引用过
- **影响**：同一笔消费可被多次引用退款，累计退款额可超过实际消费额 → **超额退款**
- **为什么暂不修**：需要
  - 读 `finance_consumptions.amount_cents / refunded_cents`（当前仓储接口无此方法）
  - 决定「累计退款上限」口径（是否允许部分退款多次叠加）
  - 与 `C-FIN-017`「退款分摊证据」的设计口径对齐
- **解除条件**：`P3-BILLING` 开工时与「退款业务规则」一并实现（退款由 billing 触发）；
  同时补上「退款单 + 分摊」的事务边界（见 D-2 的 outbox/事务方案）
- **风险等级**：HIGH（资金安全）。**「当前无调用方」与「退款入口尚未接线」两句已过时**
  （2026-11-19 核实）：退款路由已挂（`POST /admin/billing/invoices/{id}/refund`），
  `RefundService.Create` 已是生产路径。但它目前被权益回收桩挡在 409，
  所以本条的**利用条件**仍未满足——不是因为没接线，是因为退款根本走不到落库。
  一旦权益回收实现，本条立刻成为线上风险。

## D-2 权益回收与退款单落库非原子（`refund.go:160`）

> **2026-11-17 部分缓解**：退款已强制 `Idempotency-Key`（防重复退款），
> 但「权益回收先于退款落库、落库失败无补偿」仍是未解问题，需要 outbox。

- **来源**：`review-P3-FINANCE-1` #4
- **现象**：`RevokeForInvoice` 是外部副作用（可能跨服务），先于退款单 `Insert`；
  若 `Insert` 失败，客户权益已被收回但没有退款记录
- **影响**：客户付了钱、权益没了、账上没退款记录 → 客诉且难追溯
- **为什么暂不修**：正确解法是 **Saga/补偿**（记录待补偿动作，失败时补偿）或
  **Outbox**（先写本地 outbox，再由 worker 调外部）。两者都需要
  - `platform/outbox`（**2026-11-19 更新：包已实现**，`internal/platform/outbox/` + `cmd/adapter/outbox_store.go` + 迁移 `000031`；但**没有任何业务路径登记事件**，见 `routes.go` 的「事务性发件箱」注释）
  - 权益回收方的幂等 + 反向操作（`RestoreForInvoice`）
- **当前缓解**：错误信息明确写「拒绝退款，防套利」，要求人工介入；不静默失败
- **解除条件**：`platform/outbox` 落地后改造
- **风险等级**：MEDIUM

## ~~D-3 批次剩余更新缺少乐观锁~~ → **已修（2026-11-16）**

- **来源**：`review-P3-FINANCE-1` #6（初判 MEDIUM）、`review-P3-FINANCE-2` #1（**升级为 HIGH**）
- **审查 2 的准确描述**：不只是「绕过行锁时有风险」——两次并发 `Allocate`
  都读到 `remaining=100`，各自算新值写入，**一次 FIFO 消费被静默丢失**，
  批次剩余与消费映射永久不一致。
- **修复**：`UpdateRemaining(ctx, id, expectedRemaining, newRemaining)`，
  实现为 `UPDATE … WHERE id = ? AND remaining_cents = ?`；`affected == 0` 即冲突。
- **验证**：`TestAllocateCASDetectsConcurrentChange` + 变异（去掉 expected 比对即变红）✓
- **遗留**：真实 MySQL 上该 `UPDATE … WHERE` 的行为需集成测试（ADR-011）

## D-4 四列非负兜底无测试可达（`referral.go:137`）

- **来源**：`review-P3-FINANCE-1` #7 + 作者自述
- **现象**：`mutate` 里的四列非负检查，在各动作自身的余额检查之后，
  当前动作集下不可达；变异测试删掉它不会让任何用例变红
- **影响**：不是缺陷，是**冗余防御**。风险在于：将来新增一个忘记校验余额的动作时，
  这条兜底会静默生效而**没有测试覆盖它**
- **为什么暂不修**：删除它会让「新增动作漏检」失去最后一道保护；
  保留它则需要一条能触达的测试（当前无法构造，因为前置检查总会先命中）
- **处置**：保留 + 在代码注释中如实标注「变异不可达，价值在防未来遗漏」
- **解除条件**：新增动作时补一条直接调用 `mutate` 的单元测试
- **风险等级**：LOW（设计债，非缺陷）

## ~~D-5 台账 `balance_after` 断言是 TOCTOU~~ → **已修（2026-11-17）**

- **来源**：三轮复审一致指出
- **原问题**：`Write` 读 `LastBalance` → 比较 → `Insert`，三步之间无锁；
  两个并发写者各自读到同一 `prev` 都通过断言，落库后台账链断裂
- **修复方式（类型层面强制，不是靠注释）**：
  - 新增 `AccountLock` 凭据类型：无导出字段，**外部无法构造**
  - 只能通过 `AccountService.ApplyDeltaWithLock` 在持有行锁时取得
  - `LedgerService.Write` **要求**该凭据；cash 行缺凭据直接拒绝
  - 断言改用**加锁时刻的余额**（`lock.BalanceCents()`）而非再查一次数据库
    —— 再查仍会 TOCTOU
- **验证**：`TestWriteCashEntryRequiresLock`（变异：允许 nil lock 即变红）✓
  `TestWriteLockAccountMismatch`、`TestApplyDeltaWithLockReturnsPreBalance`
- **遗留**：`ApplyDeltaWithLock` 与 `AccountService` 必须在**同一事务**内被调用，
  这由调用方（`cmd/` 装配层）保证；真实行锁行为仍需集成测试（ADR-011）

## D-6 `Allocate` 先扣批次再判整体成功（`lot.go:191`）

- **来源**：第三轮复审
- **现象**：逐批次 `UpdateRemaining` 扣减后，若后续批次 CAS 失败或 strict 模式不足，
  直接返回错误，**已扣的批次不回滚**
- **影响**：非事务调用方会让批次被扣而消费映射未写 → Σ剩余 与余额不一致
- **为什么暂不修**：需要调用方提供事务边界（`TxRunner`），与 D-5 同一套机制
- **解除条件**：`LotService.Allocate` 接收 `TxRunner` 并在其中执行；或返回「补偿操作」由调用方回滚
- **风险等级**：MEDIUM（当前无调用方）

## D-7 `ReconciliationDiff.Upsert` 契约未约束状态保留（`reconciliation.go:124`）

- **来源**：第三轮复审
- **现象**：`Record` 强制 `Status=open` 后 `Upsert`，但契约未要求「已 resolved 的记录
  不得被新上报重置为 open」
- **影响**：对账任务重跑会把已处理的差异重新打开，运营看到重复工单
- **为什么暂不修**：需明确业务口径——「差异变化后是否应重新打开」
- **解除条件**：与运营确认口径后在 `Upsert` 契约中写明，并加测试
- **风险等级**：MEDIUM

## ~~D-8 `AccountLock` 无法证明「真的持锁」~~ → **已修（2026-11-17）**

- **来源**：`P3-FINANCE` 复审第二轮
- **原问题**：`AccountLock` 只是「一个带余额的值」，autocommit 下自造凭据也能通过
  `Write` 的全部检查——行锁在语句结束时就释放了，凭据里的余额从产生起即过期。
- **修复方式（类型层面强制）**：
  - 新增 `TxContext` 接口：嵌入 `context.Context` + `InTransaction() bool`
  - `AccountLock` 增加 `tx TxContext` 字段，由 `ApplyDeltaWithLock` 写入
  - `ApplyDeltaWithLock` **签名改为必须接收 `TxContext`**，并校验 `InTransaction()`
  - `Write` 校验：凭据必须绑定 tx，且该 tx **仍在事务内**
- **验证**：
  - `TestWriteRejectsUnboundCredential`（变异：去掉 nil 检查即变红）✓
  - `TestWriteRejectsCredentialFromEndedTx`（变异：去掉 InTransaction 检查即变红）✓
  - `TestApplyDeltaWithLockRequiresTx`（nil tx / 非活跃 tx 都拒绝）
- **遗留（2026-11-19 已解除）**：`TxContext` 的**真实实现**已在装配层落地——
  `cmd/adapter/billing_balance.go` 的 `asFinanceTx()` 经 `txscope.go` 的
  `scopeFrom(ctx)` 判断是否在事务内，`InTransaction()` 返回真实状态而非恒 true。
  旧文本写「尚未实现」，已过时。

## D-9 混合支付：`Deduct` 返回空 `ref` 时无法自动重放（`mix_payment.go`）

- **来源**：`P3-BILLING` 审查第 1 轮（`mix_payment.go` 的 PASS 结论里附带指出）
- **现象**：网关腿失败后调用 `balance.Restore(ctx, userID, amount, ref)`。
  若 `Deduct` 成功但返回**空 ref**（实现违约），PendingRestore 记录会被写入，
  但重放时 `ref` 为空会被校验器**永久拒绝**（`:460`）。
- **影响**：这笔预扣无法自动回补，只能人工处理。
- **为什么这样设计（而非放宽校验）**：空 ref 意味着「无法证明这笔预扣对应哪次扣款」，
  盲目重放可能导致**重复回补**（比不补更糟——多给用户钱）。
  **fail-closed 是正确选择。**
- **当前缓解**：
  - 记录进 PendingRestore 时写入明确原因（`:386-390`）
  - `ReplayPending` 会枚举到它并如实报告拒绝原因
  - 运营能看到「这笔需要人工」而不是「消失」
- **解除条件**：`BalanceOperator.Deduct` 的契约里明确「ref 不得为空」，
  并在 `cmd/` 适配器里对空 ref 直接返回错误（让错误发生在扣款时而非回补时）。
- **风险等级**：LOW（需要实现违约才触发；且不会静默丢钱）

## D-10 `BalanceBridge.refs` 是进程内内存映射（`billing_balance.go:52-66`）

- **来源**：审计 `AUDIT-2026-11-18.json` 的 `BE-BALANCE-IDEM`；`DOC-STALE-1` 顺带指出旧注释谎称「已在 StartupCheck 记录」
- **现象**：`Deduct` 的幂等记忆（`ref → 扣款明细`）存在进程内存里。进程重启后
  全部丢失，`Restore(ref)` 找不到对应扣款，回补失败。
- **影响**：① 重启后无法按 ref 回补（只能人工对账）；② 多实例部署下幂等只在
  单进程内生效，同一 `Idempotency-Key` 打到两台实例会**双扣**；
  ③ `refFor` 的摘要不含 `invoiceID`，同一用户不同账单用同一 key 会互相命中。
- **为什么暂不修**：正确解法是持久化（`finance_deduct_refs` 表）或把幂等
  下沉到 `finance_operations`（迁移 `000001` 已有 `uk_scope_actor_key`，但 Go 侧
  无调用点，见 `FIN-OP-1`）。两条路都需要新表/新接线，属跨批改动。
- **当前缓解**：**没有启动期告警**。`cmd/adapter/billing_balance.go` 的注释说
  「已在 StartupCheck 里记录这个限制」——那是错的，全仓无 `StartupCheck`
  实现（`grep StartupCheck` 只命中该注释本身）。**该注释尚未改**（文件不在
  2026-11-19 文档对齐批的允许路径内），已作为 `DOC-STALE-1` 的未修项记录。
- **解除条件**：`finance_deduct_refs` 表 + 仓储，或接 `finance_operations` 幂等外壳。
- **风险等级**：HIGH（多实例双扣 / 重启丢回补凭据）

> **2026-11-19 后续更新（以 `AUDIT-2026-11-18.json` 为准）**：`Deduct` 的
> check-then-act 竞态（先查 refs 再释放锁、后重入扣款）与 `refFor` 摘要缺
> `invoiceID` 两点，已作为独立审计条目 `BE-BALANCE-IDEM` 登记（HIGH）。
> 本段保留「内存态」这一条债务，竞态细节看 JSON 条目。
