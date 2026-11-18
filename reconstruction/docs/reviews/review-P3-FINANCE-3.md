# P3-FINANCE 复审（修复后）· 第二轮

- **审查方式**：`claude -p` 冷启动独立子会话
- **时间**：2026-11-17 12:59–13:20
- **冻结前提**：`internal/finance/*.go` 最后修改 11-17 02:51，现在 12:59 —— **已冻结 10 小时**
- **原始输出**：`.tmp/reviews/fin-r4-a.md`
- **覆盖**：`operation.go` / `ledger.go` / `refund.go` / `lot.go`

## 结论

| 文件 | 结论 | 说明 |
| --- | --- | --- |
| `operation.go` | **PASS** | 摘要比对在 `:157-174` 先于所有分支；`failed` 重新占用时回退 `:164-171` |
| `ledger.go` | **FAIL** | `AccountLock` 可复制；无法证明真持锁 |
| `refund.go` | **FAIL** | 换幂等键可重复退款；`refunded_cents` 从不写入 |
| `lot.go` | **PASS** | `UpdateRemaining` 真 CAS（`:84`/`:203-211`）；`uk_entry` 唯一（迁移 `000002:40`） |

## FAIL 1 — `AccountLock` 的一次性保护是纸糊的

**审查员原文**：
> `AccountLock` is an exported, copyable struct whose `consumed` flag resets on
> `l2 := *lock`, and `ApplyDeltaWithLock` never verifies it is inside a transaction
> around `GetForUpdate`, so both "no effective row lock" (stale/autocommit credential)
> and "reused credential" remain reachable.

**两个子问题**：

1. **可复制**：`consumed bool` 放在结构体里，值拷贝就重置了
2. **无法证明持锁**：凭据只是「一个带余额的值」，autocommit 下自造也能通过

**处置**：

| 子问题 | 修复 |
| --- | --- |
| 可复制 | 可变状态移入指针字段 `state *lockState` + `noCopy` 标记。拷贝共享同一状态，`go vet` 的 copylocks 同时拦截值拷贝 |
| 无法证明持锁 | **未修，记为 D-8**（需 `TxRunner` 事务上下文感知，属架构改动） |

**验证**：
- `TestLockStateIsSharedAcrossCopies` — 断言 Write 后 `state.consumed == true`
- `go vet` 通过（说明没有值拷贝残留）

## FAIL 2 — 换幂等键可重复退款

**审查员原文**：
> the only guard is the client-supplied `(user_id, idempotency_key)` contract,
> so two different keys against one invoice both pass, both re-invoke the idempotent
> revoker and both credit; cumulative over-allocation across refunds is unbounded
> because nothing ever writes `refunded_cents`

**修复**：新增 `RefundableCents` 字段 + `SumRefundedForInvoice` 仓储方法，
在 `Create` 里校验「已退累计 + 本次 <= 可退上限」。
有 `InvoiceID` 但未提供 `RefundableCents` 时 **fail-closed 拒绝**。

**为什么由调用方提供上限**：账单原金额属于 billing 域，本域不知道也不该查它。
本域只负责「累计不超过给定上限」这一条。

**验证**：
- `TestCumulativeRefundCap` — 退 600 → 换 key 再退 600 被拒 → 退剩余 400 成功
- `TestRefundRequiresRefundableCents` — 未提供上限即拒
- 变异：去掉上限判断 → 测试变红 ✓

## 遗留（如实记录）

**D-8**：`AccountLock` 无法证明「真的持锁」。当前缓解是无导出字段 + 唯一构造路径，
但 autocommit 下自造凭据仍能通过。需 `TxRunner` 才能根治。

## 审查能力边界

- 4 个文件中 `operation.go`/`lot.go` 各重试一次才产出（首次 `NO_RESULT`）
- 审查员**只读代码未跑测试**；修复的有效性由作者的变异测试验证
- 真实 MySQL 的行锁与 `UPDATE … WHERE` 行为仍未测（ADR-011）
