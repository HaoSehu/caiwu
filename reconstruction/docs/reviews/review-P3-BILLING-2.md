# P3-BILLING 审查 · 第 2 轮（红队）

- **时间**：2026-11-17
- **方式**：`claude -p` 冷启动，4 个红队验证器
- **覆盖**：`stale_prededuction.go` / `refund_workflow.go` / `activate.go` / `place_order.go`

## 结论：**3 FAIL**

红队视角比第 1 轮更狠——找到的都是**跨文件契约矛盾**，单看一个文件看不出来。

| 文件 | 结论 | 缺陷 |
| --- | --- | --- |
| `stale_prededuction.go` | **FAIL** | 无账单锁，与支付路径竞态 |
| `refund_workflow.go` | **FAIL** | 与 `RefundService` 的状态契约矛盾 |
| `activate.go` | **FAIL** | 只看调用方快照，已退款账单仍可履约 |
| `place_order.go` | PASS | — |

## FAIL 1 — 悬挂预扣回补无锁（双重得利）

**审查员原文**：
> `ReleaseStale` checks invoice status outside any invoice lock (the constructor at
> `:74-97` never takes a `LockManager`, unlike the other payment paths), so a concurrent
> locked `PayWithBalance` can mark the invoice paid after the unlocked read and before
> `Restore`, restoring a paid invoice's pre-deduction (double benefit)

**修复**：`NewStalePreDeductionService` 增加 `LockManager` 参数（**nil 即拒**），
把「读状态 → 回补 → 删记录」整段放进 `WithInvoiceLock`。

## FAIL 2 — 退款状态契约矛盾（最隐蔽）

**审查员原文**：
> `RefundWorkflow.Refund` calls `RefundService.Create`, whose record mandates that the
> adapter CAS `requires_refund_state` to `'cleared'` inside the same transaction, and
> then expects an `in_progress→resolved` CAS — so an adapter honoring the first contract
> makes every successful refund return "退款已成功但状态已变" after the money has left

**这是真实的设计矛盾**：两个契约互斥，适配器无论实现哪个，另一个都失败。

**修复**：
- 统一语义：`resolved` = 已退款，`cleared` = 没退款只是撤销标记
- `RefundRequest` 增加 `ClearRequiresRefundState` / `StateFrom` / `MarkInvoiceRefunded`
- `RefundWorkflow.Refund` 把状态推进**交给仓储在同一事务内做**，不再单独调 `TransitionState`

## FAIL 3 — 已退款账单仍可履约（最严重）

**审查员原文**：
> `Activate` gates provisioning only on the caller-supplied `invoice.Status` snapshot
> with no row lock or DB re-read... so an invoice already refunded by `RefundService`
> — which never changes `Invoice.Status` — can still be provisioned for free

**两个子问题**：
1. `Activate` 只看调用方快照 → 竞态窗口内被退款仍会开通
2. **`RefundService` 从不写 `InvoiceRefunded`** → 已退款账单的 status 仍是 paid

**修复**：
- 新增 `InvoiceFreshReader`（`GetForUpdate` 行锁读），`Activate` 改收 `invoiceID` 内部重读
- `RefundRecord` / `RefundRequest` 增加 `MarkInvoiceRefunded`，要求适配器
  **同一事务内**把 status 置 `refunded` 并累加 `refund_cents`
- 履约前额外检查 `requires_refund_state`：`flagged`/`in_progress` 一律拒绝

## 另外修正的一处

审查员还指出：履约失败时 `pending` 保持 true，重试成功后又只清 `pending`，
会留下 `flagged` 残留——**一张真正交付了的账单却还在退款队列里**。

修复：履约成功后，若 state 非 `none` 则一并清零（`cleared`），
flag 保持 1 作为审计痕迹。

## 教训

**第 1 轮逐文件审查 5 PASS / 1 FAIL，第 2 轮红队 3 FAIL。**
差别在于：第 2 轮问的是「**跨文件契约是否自洽**」，而第 1 轮问的是「单文件内部是否正确」。

三类缺陷都只在**契约边界**暴露：
- 锁的契约（谁必须持锁）
- 状态机的契约（谁负责推进状态、推到哪个值）
- 快照 vs 实时的契约（能不能信调用方传进来的数据）

## 变异验证（新增 3 条）

| 保护点 | 变异结果 |
| --- | --- |
| 履约前重读状态 | 已退款账单仍可开通 → 测试变红 |
| 状态推进原子性 | 替身不推进 → `TestRefundAdvancesToResolved` 变红 |
| 回补前必须持锁 | 去掉锁参数 → 构造期拒绝 |
