# P3-FINANCE 全量复审 · 第四轮

- **时间**：2026-11-17 14:30
- **方式**：`claude -p` 冷启动，5 个单文件验证器
- **覆盖**：`adjustment.go` / `reconciliation.go` / `reconcile.go` / `query.go` / `referral.go`

## 结论：4 PASS / 1 FAIL

| 文件 | 结论 | 关键证据 |
| --- | --- | --- |
| `adjustment.go` | **PASS** | 自审拦截 `:141-144`；三处 CAS `:151-158` / `:178-185` / `:206-213` |
| `reconciliation.go` | **PASS** | 创建只能 open `:116-120`；核销 CAS `:149-166` |
| `reconcile.go` | **PASS** | 空集拒绝 `:199-203`；所有累加都走 `safeAdd` |
| `query.go` | **PASS** | 客户端强制覆盖 userID `:64-70` |
| `referral.go` | **FAIL** | 现金路径可「只改余额不写台账」 |

## FAIL — 钱动了可以没有台账

**审查员原文**：
> cash money can change with no ledger/audit row in that transaction:
> `AccountService.ApplyDelta` commits its own transaction and neither writes
> a ledger entry nor requires the `AccountLock` to be consumed

**这是真实的架构缺口**：`ApplyDelta` 只改余额，是否写台账完全取决于调用方自愿。
忘写 → 余额变了、台账没变 → `Σ 台账变动 == 余额` 被破坏，且**没有任何检查会发现**。

**修复**：`ApplyDelta` 签名增加 `ledgerFn` 参数，**不允许 nil**；
回调在同一事务内执行，失败则整笔回滚。

```go
func (s *AccountService) ApplyDelta(
    ctx context.Context, userID uint64, currency Currency, delta int64,
    ledgerFn func(ctx context.Context, lock *AccountLock) error,
) (*Account, error)
```

回调收到的是**加锁时刻的余额**（`before`），调用方无需自己反推。

**验证**：
- `TestApplyDeltaRequiresLedger` — nil 回调被拒（变异：去掉 nil 检查变红 ✓）
- `TestApplyDeltaLedgerFailureRollsBack` — 台账失败则余额回滚（变异 ✓）
- `TestApplyDeltaPassesCorrectBeforeBalance` — 凭据余额 = 变动前值

## 累计审查结果

| 轮次 | 覆盖 | 结论 |
| --- | --- | --- |
| 1 | 12 文件 | FAIL（8 条） |
| 2 | 6 文件 | FAIL（5 条） |
| 复审 | 4 文件 | FAIL（2 条） |
| 验证 | 5 项修复 | PASS 5/5 |
| **本轮** | **5 文件** | **4 PASS / 1 FAIL** |

**四轮共发现 16 条缺陷，全部已修**（除 4 条记为债务）。

## 审查能力边界

- 本轮覆盖此前未审的 5 个文件，加上此前已 PASS 的 7 个，**12 个源文件已全部覆盖**
- 但每轮都是「针对性单问」，不是逐行通读
- 真实 MySQL 并发行为仍未测（ADR-011）
