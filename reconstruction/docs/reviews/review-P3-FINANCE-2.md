# 审查报告 2：P3-FINANCE（财务域）

- **审查方式**：`claude -p` 冷启动独立子会话（无历史上下文、禁 `-c`）
- **模型**：`cn:deepseek-v4.1-flash[1m]`
- **时间**：2026-11-16
- **命令**：
  ```
  CLAUDE_CODE_GIT_BASH_PATH="D:\Program Files\Git\bin\bash.exe" \
  claude -p "<英文 brief，6 文件 / 6 条规则>" --add-dir E:\caiwu --output-format json
  ```
- **原始输出**：`.tmp/reviews/raw-r2c.txt`（4360 字节，`duration_ms: 162954`）
- **审查范围**：`account.go` `ledger.go` `lot.go` `operation.go` `referral.go` `refund.go`

## 结论：**FAIL**（4 条新缺陷，1 HIGH）

## 发现

| # | 位置 | 严重性 | 缺陷 | 核实 |
| --- | --- | --- | --- | --- |
| 1 | `lot.go:183` / `lot.go:71` | **HIGH** | `UpdateRemaining(ctx, id, newRemaining)` **签名无法表达 CAS**，注释却声称「仅当 remaining 未被他人改动时成功」。两次并发 `Allocate` 都读 `remaining=100`，各自写入 → **一次 FIFO 消费被静默丢失**，批次剩余与消费映射不一致 | **成立，已修** |
| 2 | `refund.go:193` | MEDIUM | 退款单与分摊是**分开的语句**，无事务、也未声明「必须在事务内调用」→ 中途失败留下 `completed` 退款但证据缺失 | **成立，进 D-2** |
| 3 | `referral.go:40` | LOW | `Total()` 用裸 `+` 累加四列，可静默回绕 → 对账拿到错误总数 | **成立，已修** |
| 4 | `lot.go:212` | LOW | `SumRemaining` 用无保护 `sum +=` → 账务恒等式可能**假通过**或**假不匹配** | **成立，已修** |
| 5 | `referral.go:137` | LOW | 四列非负兜底在合法路径下不可达，注释自承「删掉不变红」 | **成立，设计债 D-4** |

## 处置

**已修 + 回归测试 + 变异验证**：#1 #3 #4

- `UpdateRemaining` 签名改为 `(ctx, id, expectedRemaining, newRemaining)`，
  实现必须是 `UPDATE … WHERE id = ? AND remaining_cents = ?`
- `ReferralAccount.Total()` 改为返回 `(int64, error)`
- `SumRemaining` 用 `safeAdd`

**并入既有债务**：#2（D-2 已记录「权益回收与退款落库非原子」，本条是同一问题的另一面）
**确认设计债**：#5（D-4）

## ⚠️ 本次审查的过程事故（必须记录）

我第一次读取输出时**判错了**：查 `raw-r2c.txt` 得到 250 字节，误判为「超时无产出」，
并据此写了「审查 2 未能产出」的报告。

**实际**：第三次尝试 `exit=0`，输出 **4360 字节**，163 秒完成全量审查。
我查的是它**尚未写完**的时间点（22:55），而它 22:58 才完成。

**教训**：后台任务的产出判断必须以**任务完成通知的 exit code** 为准，
不能在运行中反复 `wc -c` 然后下结论。这条已写入 STATE.md。

## 第三轮复审（修复后）

三次独立复审（`adjustment.go` / `reconcile.go` / `referral.go` 各一次）**均越界读到其它文件**，
但独立收敛到同一组缺陷，共 4 条（2 HIGH）：

| 位置 | 级别 | 缺陷 | 处置 |
| --- | --- | --- | --- |
| `refund.go:211` | **HIGH** | `Insert` 契约允许「冲突返回既有记录」，`Create` 无法区分 → 重复退款被当成功 | **已修**：契约改为「冲突必须报错」 |
| `lot.go:65` | **HIGH** | `Insert` 无唯一性契约 → 同一 `entry_id` 可写两个批次，Σ剩余 ≠ 余额 | **已修**：契约写明 `entry_id` 唯一 |
| `lot.go:191` | MEDIUM | `Allocate` 先扣批次再判整体成功，无补偿 | **进 D-6**（需事务边界） |
| `reconciliation.go:124` | MEDIUM | `Upsert` 契约未要求保留既有处理状态 | **进 D-7** |

两条 HIGH 均有回归测试 + 变异验证（登记簿 #36、#37）。

**最终逐项确认**（单问短答，各 7–15 秒）：
- `operation.go:203` — `Succeed`/`Fail` 检查 `affected == 0` → **PASS**
- `refund.go:144` — `IdempotencyKey` 必填且早于所有写入 → **PASS**
- `reconciliation.go:163` — `Resolve` 检查 `affected == 0` → **PASS**

## 审查能力边界

1. 覆盖 6 / 12 文件。`query.go` `adjustment.go` `reconciliation.go` `reconcile.go` `api.go` `doc.go` 未审
2. 审查员只读代码未跑测试（R5/R6 为静态判断，作者用变异测试验证）
3. 无法验证真实 MySQL 行锁 / `UPDATE … WHERE remaining = ?` 的真实行为（ADR-011）
