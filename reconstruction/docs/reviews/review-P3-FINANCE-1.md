# 审查报告 1：P3-FINANCE（财务域）

- **审查方式**：`claude -p` 冷启动独立子会话（无历史上下文、禁 `-c`）
- **模型**：`cn:deepseek-v4.1-flash[1m]`
- **时间**：2026-11-16
- **命令**：
  ```
  CLAUDE_CODE_GIT_BASH_PATH="D:\Program Files\Git\bin\bash.exe" \
  claude -p "<审查 brief>" --add-dir E:\caiwu --output-format json
  ```
- **原始输出**：`.tmp/reviews/out-fin-en2.jsonl`（34.9KB，含完整 JSON 回执）
- **审查范围**：`internal/finance/` 的 12 个源文件（不含测试）

## 结论：**FAIL**

## 发现（8 条）

| # | 位置 | 严重性 | 缺陷 | 核实结果 |
| --- | --- | --- | --- | --- |
| 1 | `operation.go:138` | **HIGH** | `failed` 记录重新占用返回 `acquired=true`，摘要比对写在 `acquired` 分支**之后** → 同 key 不同内容在失败重试路径上绕过 409，可执行另一笔资金操作 | **成立，已修** |
| 2 | `refund.go:150` | **HIGH** | `allocSum` 累加无溢出保护，`[MaxInt64, MaxInt64, AmountCents+2]` 回绕后恰好等于退款额，绕过「资金来源可说明」闸门 | **成立，已修** |
| 3 | `refund.go:143` | MEDIUM | 分摊未校验是否超过原消费额，同一消费可被重复引用，累计退款可超过实际消费 | **成立，待办** |
| 4 | `refund.go:160` | MEDIUM | 权益回收先于退款单落库，插入失败时无补偿 → 客户权益已被收回但无退款记录 | **成立，已记录（见下）** |
| 5 | `ledger.go:188` | MEDIUM | `validateEntry` 把空 `AccountType` 当 `cash` 但**没写回**，落库为 `""` + 非 nil `account_id`，与迁移文件 CHECK 冲突 | **成立，已修** |
| 6 | `lot.go:71` | MEDIUM | `UpdateRemaining` 只收新值、无期望旧值/version，仓储无法做注释声称的乐观 CAS | **成立，待办** |
| 7 | `referral.go:137` | MEDIUM | 四列非负兜底在变异测试下不产生红测，无测试可达 → 当前动作集下是死防御 | **成立（作者已自行记录）** |
| 8 | `ledger.go:156` | LOW | `prev + e.ChangeCents` 无溢出保护，回绕后使一致性断言比对错误期望值 | **成立，已修** |

## 处置

**已修并加回归测试 + 变异验证**：#1 #2 #5 #8
**已记录待办**：#3 #4 #6 （见 `docs/AUDIT-DEBT.md`）
**已确认可接受**：#7（作者在 RUNLOG 中已如实标注该兜底为「防未来新增动作漏检」而非主测试防线）

## 环境备注（重要）

本次审查经历了 **8 次失败尝试**才成功，根因有两个：

1. **`claude -p` 子进程找不到 Git Bash**（默认在 `D:\Program Files\Git`，但 `CLAUDE_CODE_GIT_BASH_PATH` 未设）
   → SessionStart hook 失败，进程启动即崩。**已通过设置该环境变量解决。**
2. **`--output-format stream-json` 在审查类任务上稳定超时**
   （2045 个 thinking 事件后被杀，40 轮 94670 output tokens 未写完）
   → 改用 `--output-format json` 后 **136 秒完成**。

**结论：`stream-json` 不适合本机的长推理任务，审查一律用 `json`。**

## 审查能力边界（如实标注）

- 审查员**只读了源文件，未执行测试**（brief 明确要求）
- 因此 `R6（注释声称的保护是否真的存在）` 和 `R5（溢出）` 是靠静态阅读判断的，
  作者随后用变异测试逐条验证了修复的有效性
- 审查员**无法验证真实 MySQL 行锁行为**（ADR-011：本机无 Docker）
