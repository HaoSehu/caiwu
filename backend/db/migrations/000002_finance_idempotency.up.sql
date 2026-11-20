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
-- **必须幂等**：整条迁移要能在同库上重复执行（UP→DOWN→UP 往返）。
-- MySQL 8 不支持 ADD COLUMN IF NOT EXISTS，因此先查 information_schema。
SET @has_idem_col := (
  SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE()
    AND table_name = 'finance_refunds'
    AND column_name = 'idempotency_key'
);
SET @ddl_idem_col := IF(@has_idem_col = 0,
  'ALTER TABLE finance_refunds ADD COLUMN idempotency_key VARCHAR(128) NULL COMMENT ''客户端 Idempotency-Key；存量迁移行为 NULL'' AFTER refund_no',
  'SELECT ''idempotency_key already exists, skipping'' AS note');
PREPARE stmt_idem_col FROM @ddl_idem_col;
EXECUTE stmt_idem_col;
DEALLOCATE PREPARE stmt_idem_col;

SET @has_uk_user_idem := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'finance_refunds'
    AND index_name = 'uk_user_idem'
);
SET @ddl_uk_user_idem := IF(@has_uk_user_idem = 0,
  'ALTER TABLE finance_refunds ADD UNIQUE KEY uk_user_idem (user_id, idempotency_key)',
  'SELECT ''uk_user_idem already exists, skipping'' AS note');
PREPARE stmt_uk_user_idem FROM @ddl_uk_user_idem;
EXECUTE stmt_uk_user_idem;
DEALLOCATE PREPARE stmt_uk_user_idem;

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
-- **必须幂等**：down 保留 uk_entry（它被 fk_lot_entry 依赖，删不掉，见 down.sql），
-- 因此「UP → DOWN → UP」的第二次 up 会撞上已存在的同名索引报 1061。
-- MySQL 8 不支持 `ADD UNIQUE KEY IF NOT EXISTS`，只能先查
-- information_schema.statistics 再动态执行；这样两个方向都可重复执行，
-- 且 down 后 schema 仍与 000001 一致（不重建外键，见 down.sql 的说明）。
SET @has_uk_entry := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'finance_funding_lots'
    AND index_name = 'uk_entry'
);
SET @ddl_uk_entry := IF(@has_uk_entry = 0,
  'ALTER TABLE finance_funding_lots ADD UNIQUE KEY uk_entry (entry_id)',
  'SELECT ''uk_entry already exists, skipping'' AS note');
PREPARE stmt_uk_entry FROM @ddl_uk_entry;
EXECUTE stmt_uk_entry;
DEALLOCATE PREPARE stmt_uk_entry;
