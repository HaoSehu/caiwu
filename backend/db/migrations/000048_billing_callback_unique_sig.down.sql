-- 回滚 000048：把唯一键还原成 (payment_id, callback_type)。
--
-- ⚠️ **回滚前必须清理重复的未通过行**：新键允许「一单多条 signature_ok=0」，
-- 旧键不允许。若库里已存在同一 (payment_id, 'notify') 的多条未通过记录，
-- 直接加回旧唯一键会失败。
--
-- 这里不自动删数据（审计凭证不可丢弃）：先检测，有冲突就报错让人处理。
-- 需要清理时：
--   SELECT payment_id, callback_type, COUNT(*) FROM billing_payment_callbacks
--   WHERE signature_ok = 0 GROUP BY payment_id, callback_type HAVING COUNT(*) > 1;

SET @dup := (
  SELECT COUNT(*) FROM (
    SELECT payment_id, callback_type
    FROM billing_payment_callbacks
    WHERE signature_ok = 0
    GROUP BY payment_id, callback_type
    HAVING COUNT(*) > 1
  ) d
);
-- 有重复时用一个必然失败的语句让迁移中止（而不是静默删数据）。
SET @precheck := IF(@dup = 0,
  'SELECT ''no duplicate rejected callbacks'' AS note',
  'SELECT * FROM `000048_rollback_blocked_duplicate_rejected_callbacks`');
PREPARE stmt_precheck FROM @precheck;
EXECUTE stmt_precheck;
DEALLOCATE PREPARE stmt_precheck;

SET @has_new := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'billing_payment_callbacks'
    AND index_name = 'uk_payment_type_sig'
);
SET @ddl_drop_new := IF(@has_new > 0,
  'ALTER TABLE billing_payment_callbacks DROP INDEX uk_payment_type_sig',
  'SELECT ''uk_payment_type_sig already dropped, skipping'' AS note');
PREPARE stmt_drop_new FROM @ddl_drop_new;
EXECUTE stmt_drop_new;
DEALLOCATE PREPARE stmt_drop_new;

SET @has_old := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'billing_payment_callbacks'
    AND index_name = 'uk_payment_type'
);
SET @ddl_add_old := IF(@has_old = 0,
  'ALTER TABLE billing_payment_callbacks ADD UNIQUE KEY uk_payment_type (payment_id, callback_type)',
  'SELECT ''uk_payment_type already exists, skipping'' AS note');
PREPARE stmt_add_old FROM @ddl_add_old;
EXECUTE stmt_add_old;
DEALLOCATE PREPARE stmt_add_old;

-- 注意：**不删除 `idx_callback_payment`**。
--
-- 它是在 up 阶段为满足 `fk_callback_payment` 而补的功能性索引。
-- down 恢复 `uk_payment_type (payment_id, callback_type)` 后，外键本可
-- 回落到它的首列；但先删 idx 再建 uk 的顺序会撞 1553（外键索引不能中断），
-- 而先建 uk 再删 idx 虽然可行，多留一个单列索引的代价极小（几 MB）。
--
-- 回滚是紧急操作，不值得为省一个索引引入又一次 1553 失败的风险。
