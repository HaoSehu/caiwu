# P3-BILLING 审查 · 第 3 轮：修复验证

- **时间**：2026-11-17
- **目的**：逐条确认第 2 轮红队发现的 3 个 FAIL 是否**真的修好**（不是「改过了」）

## 结论：**4/4 PASS**

| 验证项 | 结论 | 审查员给出的证据 |
| --- | --- | --- |
| `Activate` 是否行锁重读 | **PASS** | `s.fresh.GetForUpdate(txCtx, invoiceID)` 在 `:115/121`；状态拒绝在 `:125-128` |
| 悬挂预扣是否整段持锁 | **PASS** | `s.locks.WithInvoiceLock` 包住 `:157-178`（读状态 `:159-166`、`Restore` `:169-171`、`Delete` `:173-175`） |
| 退款状态是否原子推进 | **PASS** | `ClearRequiresRefundState: true` + `StateFrom: in_progress` + `MarkInvoiceRefunded: true` 一次性传入 `w.refund.Create`（`:143-…`） |
| `RefundRecord` 是否携带 `MarkInvoiceRefunded` | **PASS** | 字段在 `:52-59`，经 `RefundRequest:122` 传到 `:255`，契约要求适配器同事务置 `refunded` |

## 与第 2 轮的关系

第 2 轮红队判 3 个 FAIL，全部已修并经本轮独立确认。

## 累计审查状态

| 轮次 | 结果 |
| --- | --- |
| 1（逐文件） | 5 PASS / 1 FAIL（悬挂预扣无清理） |
| 2（红队） | 3 FAIL（锁契约 / 状态机契约 / 快照 vs 实时） |
| **3（验证）** | **4/4 PASS** |

共 4 条缺陷，全部修复。

## 能力边界

- 本轮是**针对性验证**（4 个单问），不是全量重审
- 审查员只读代码未跑测试
- 真实 MySQL/Redis 行为未测（ADR-011）
