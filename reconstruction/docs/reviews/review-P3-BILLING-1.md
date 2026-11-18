# P3-BILLING 审查 · 第 1 轮

- **时间**：2026-11-17
- **方式**：`claude -p` 冷启动，6 个单文件验证器
- **覆盖**：`payment.go` / `callback.go` / `refund.go` / `mix_payment.go` / `invoice_payment.go` / `entitlement.go`

## 结论：5 PASS / 1 FAIL

| 文件 | 结论 | 关键证据 |
| --- | --- | --- |
| `payment.go` | **PASS** | 所有 payments 写入都走 `IsRealGateway()` + `ValidateForInsert()`（`:116-119, 214`）；每条支付路径都在 `WithInvoiceLock` 内 |
| `callback.go` | **PASS** | 非网关通道直接拒（`:156-159`）；验签在任何持久化之前（`:167`）；幂等靠唯一键原子占位 |
| `refund.go` | **PASS** | 累计上限在锁内用**防溢出减法**比对（`:176-197`）；权益回收在 insert 之前且失败即整笔拒绝 |
| `mix_payment.go` | **PASS** | 网关腿失败走 `compensate`（`:336-339`）→ `Restore` → 失败则写 `PendingRestore` 供重放 |
| `invoice_payment.go` | **FAIL** | 见下 |
| `entitlement.go` | **PASS** | 包内**没有任何地方**写 `RequiresRefund=false`，flag 是永久审计痕迹 |

## FAIL — 混合支付的悬挂预扣无清理路径

**审查员原文**：
> `MixPaymentService.Pay` confirms a balance deduction at `mix_payment.go:329` and returns
> success with the invoice deliberately left unpaid (`:222, :357-370`), restoring only
> when gateway creation itself fails (`:337-345`), so an abandoned pre-deduction has
> no expiry or settlement path in this package.

**这是真实的资金风险**：

```
扣余额 → 建网关单 → 返回支付链接 → 【用户不付款就走了】
                                    ↑
                          余额已扣、账单 unpaid、无人知道
```

余额侧没有超时清理，这笔钱就「悬挂」了——用户看着余额少了，
服务没开通，运营也不知道该退。

**为什么不能靠「取消订单」**：账单的 `unpaid` 状态是中性的，
既可能是「刚创建还没付」，也可能是「付了余额但网关部分放弃」——
从账单本身分不出来。

## 修复

新增 `stale_prededuction.go`：

| 能力 | 实现 |
| --- | --- |
| 记录悬挂预扣 | `Record`，**必须与余额扣减同一事务** |
| 扫描超时项 | `ListStale(before, limit)` |
| 释放（回补余额） | `ReleaseStale` |

**三重保护**（缺一不可）：

1. 预扣时间超过 TTL（默认 2 小时——常见扫码/跳转支付 30 分钟内完成）
2. **账单仍是 `unpaid`** —— 若已 `paid`（用户其实付了），回补会造成
   **「既付款又退回余额」的双重得利**
3. 回补失败**保留记录**并计入 Failed，下轮重试

**变异验证**：去掉「账单必须 unpaid」检查 → `TestReleaseStaleSkipsPaidInvoice`
报「已付款账单不应回补」✓

## 其它发现（已记为债务）

`mix_payment.go` 的 PASS 结论里附带指出：`Deduct` 成功但返回空 `ref` 时
（实现违约），PendingRestore 会被记录但重放时永久拒绝。
**这是正确的 fail-closed**（盲目重放可能重复回补），已记为 **D-9**。

## 审查能力边界

- 6 个文件全覆盖，但每轮是「针对性单问」，不是逐行通读
- 审查员只读代码未跑测试；修复有效性由作者的变异测试验证
- 真实 MySQL/Redis 行为未测（ADR-011）
