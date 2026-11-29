-- 回滚 000050：移除过期清理的扫描索引。
--
-- 索引是纯优化，删除不影响数据与业务正确性（查询仍能跑，只是慢）。
ALTER TABLE billing_payments
  DROP KEY idx_status_created;