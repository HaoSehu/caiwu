-- 000002：退款幂等键 + 批次来源唯一性
--
-- 来自 P3-FINANCE 三轮审查的 HIGH 发现：
--
--   1. `finance_refunds` 没有幂等键 → 并发提交同一账单的退款会各自落库
--      = **重复退款**。代码层（`RefundService.Create`）要求
--      `(user_id, idempotency_key)` 唯一，但 schema 里没有这个约束，
--      契约悬空。
--
--   2. `finance_funding_lots` 的 `entry_id` 没有唯一约束 → 重试/并发的
--      `CreateLot` 会为同一笔入账写两个批次，导致
--      「Σ 批次剩余 != 账户余额」，且 FIFO 会把同一笔钱消费两次。
--
-- 两项都是「代码契约依赖不存在的 DB 约束」，必须在 schema 层补齐。

-- ── 1. 退款幂等键 ───────────────────────────────────────────────
--
-- 用 NOT NULL DEFAULT '' + 唯一索引会与存量行冲突（多行空串）。
-- 存量数据（旧系统迁移）没有幂等键，因此：
--   - 列可空
--   - 唯一索引只对非空值生效（MySQL 唯一索引允许多个 NULL）
-- 新代码路径强制非空（`RefundService.Create` 校验），存量行不受影响。
ALTER TABLE finance_refunds
  ADD COLUMN idempotency_key VARCHAR(128) NULL
    COMMENT '客户端 Idempotency-Key；存量迁移行为 NULL'
    AFTER refund_no,
  ADD UNIQUE KEY uk_user_idem (user_id, idempotency_key);

-- ── 2. 批次来源唯一 ─────────────────────────────────────────────
--
-- 一个入账台账行只能产生一个批次。存量数据若已有重复，本迁移会失败——
-- 这是**期望行为**：宁可让迁移失败并暴露数据问题，也不要静默去重后
-- 让账务恒等式带着未知偏差上线。
--
-- 上线前须跑：
--   SELECT entry_id, COUNT(*) FROM finance_funding_lots
--   GROUP BY entry_id HAVING COUNT(*) > 1;
-- 若为空才执行本迁移。
ALTER TABLE finance_funding_lots
  ADD UNIQUE KEY uk_entry (entry_id);
