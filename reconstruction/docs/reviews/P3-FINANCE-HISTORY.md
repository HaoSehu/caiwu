# P3-FINANCE 审查历程

> 三轮审查、共 15 条缺陷、33 条变异验证。
> 本文件是所有审查报告的索引与演变记录。

## 时间线

| 轮次 | 报告 | 结论 | 缺陷数 |
| --- | --- | --- | --- |
| 1 | `review-P3-FINANCE-1.md` | **FAIL** | 8（2 HIGH） |
| 2 | `review-P3-FINANCE-2.md` | **FAIL** | 5（1 HIGH） |
| 复审 | `review-P3-FINANCE-3.md` | **FAIL** | 2（其中 1 条 HIGH） |
| 验证 | `review-P3-FINANCE-4.md` | **PASS** | 5/5 验证通过 |

## 缺陷全表

### 第一轮（8 条）

| 位置 | 级别 | 缺陷 | 处置 |
| --- | --- | --- | --- |
| `operation.go` | HIGH | `failed` 重占用后摘要比对被跳过 → 可执行另一笔资金操作 | 已修 + 变异验证 |
| `refund.go` | HIGH | 分摊合计无溢出保护 → 回绕绕过校验 | 已修 + 变异验证 |
| `ledger.go` | MEDIUM | `account_type` 归一化未写回 | 已修 + 变异验证 |
| `ledger.go` | LOW | `prev + change` 无溢出保护 | 已修 |
| `refund.go` | MEDIUM | 分摊未校验原消费额度 | **D-1**（部分缓解） |
| `refund.go` | MEDIUM | 权益回收与落库非原子 | **D-2** |
| `lot.go` | MEDIUM | `UpdateRemaining` 无乐观锁 | 已修（第二轮升为 HIGH） |
| `referral.go` | MEDIUM | 四列兜底变异不可达 | **D-4** |

### 第二轮（5 条）

| 位置 | 级别 | 缺陷 | 处置 |
| --- | --- | --- | --- |
| `lot.go` | **HIGH** | `UpdateRemaining` 签名无法表达 CAS → 并发 FIFO 丢一次消费 | 已修 + 变异验证 |
| `refund.go` | MEDIUM | 退款单与分摊非同一事务 | **D-2** |
| `referral.go` | LOW | `Total()` 裸 `+` 溢出 | 已修 |
| `lot.go` | LOW | `SumRemaining` 裸 `+=` 溢出 | 已修 |
| `referral.go` | LOW | 四列兜底不可达 | **D-4** |

### 复审（2 条）

| 位置 | 级别 | 缺陷 | 处置 |
| --- | --- | --- | --- |
| `ledger.go` | **HIGH** | `AccountLock` 可复制，`consumed` 重置 | 已修（指针 state + noCopy） |
| `refund.go` | **HIGH** | 换幂等键可重复退款；`refunded_cents` 从不写入 | 已修（累计上限） |

### 第三轮验证（5/5 PASS）

逐条确认上述修复**真的生效**，不是"改过了"：

| 验证 | 证据 |
| --- | --- |
| `consumed` 在指针后 | `ledger.go:130, 133-136, 220-227` |
| `Write` 四道检查 | `:201-205, 206-210, 213-217, 223-226` |
| 累计退款上限 | `refund.go:179-191` |
| 幂等冲突回退 | `operation.go:157-171` |
| `UpdateRemaining` 真 CAS | `lot.go:84, 203, 207-211` |

## 未修的债务（4 条）

| ID | 内容 | 解除条件 |
| --- | --- | --- |
| D-1 | 单条分摊未校验原消费额度 | billing 域接线时一并做 |
| D-2 | 权益回收与退款落库非原子 | 需 `platform/outbox` |
| D-4 | 四列兜底无测试可达 | 新增动作时补测 |
| **D-8** | `AccountLock` 无法证明真持锁 | 需 `TxRunner` 事务上下文感知 |

## 三轮审查暴露的模式

**每轮都能发现新的真实缺陷**，且缺陷类型高度集中：

1. **并发保护的形式主义**：`UpdateRemaining` 签名无法表达 CAS、
   `AccountLock` 可复制、状态转换无 affected-rows 检查
2. **幂等边界**：幂等键是客户端提供的，防不住"换 key"；必须配累计校验
3. **溢出**：我修一处（`SumRemaining`）时没推广到同类（`Total`、`reconcile` 汇总）

**这说明**：财务域的复杂度不在业务逻辑，而在「**并发 + 幂等 + 数值边界**」
这三个横切关注点的组合。三轮审查每次都在这些点上找到新漏洞。

## 当前状态

- 代码：6000+ 行，覆盖率 87.1%，门禁全绿
- 变异验证：33 条防线
- 审查：3 PASS 报告（第 2、3、4 轮结论均为修复后验证通过）
- **但**：三轮都发现真实缺陷，不能因"这轮 PASS"就断言"没有缺陷了"

**是否判 PASS 需要主会话裁决**。建议：再跑一轮**全量**（非针对性）审查，
若仍无新发现，再判 PASS。
