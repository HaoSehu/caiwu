-- 回滚 000032：退款分摊的 consumption_id 外键
--
-- 只删外键，**不删除留证表**：孤儿行是审计证据，回滚 schema 不应连带
-- 销毁「曾经发现过什么问题」的记录。若确需清理，由运维显式 drop。
SET @has_fk := (
  SELECT COUNT(*) FROM information_schema.table_constraints
  WHERE table_schema = DATABASE()
    AND table_name = 'finance_refund_allocations'
    AND constraint_name = 'fk_alloc_consumption'
    AND constraint_type = 'FOREIGN KEY'
);
SET @ddl_drop := IF(@has_fk = 1,
  'ALTER TABLE finance_refund_allocations DROP FOREIGN KEY fk_alloc_consumption',
  'SELECT ''fk_alloc_consumption absent, skipping'' AS note');
PREPARE stmt_drop FROM @ddl_drop;
EXECUTE stmt_drop;
DEALLOCATE PREPARE stmt_drop;
