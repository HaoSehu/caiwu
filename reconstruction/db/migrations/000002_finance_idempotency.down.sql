-- 回滚 000002。
--
-- 注意：回滚会**重新打开**重复退款与重复批次的窗口。
-- 仅在确认要退回旧行为时执行。
--
-- ── 为什么 uk_entry 不删 ────────────────────────────────────────
-- `finance_funding_lots.uk_entry` 是 `entry_id` 上的唯一索引，
-- 但 `finance_funding_lots.fk_lot_entry` 外键（指向
-- `finance_ledger_entries.id`）在 MySQL 里**依赖它作为索引**。
-- 直接 DROP INDEX 会报 error 1553（Cannot drop index: needed in a
-- foreign key constraint）。
--
-- 真要删它必须先删外键、再删索引、再按原定义重建外键——而「重建外键」
-- 意味着回滚后的 schema 与 000001 建出来的**不一致**，反而更危险。
--
-- 因此：**保留 uk_entry**。多一个唯一索引不会改变业务语义，
-- 但能让 rollback 保持 schema 可预测（可重复 up/down）。

-- 1) 退款幂等键（这个可以安全删除：无外键依赖）
ALTER TABLE finance_refunds
  DROP INDEX uk_user_idem,
  DROP COLUMN idempotency_key;

-- 2) 说明：uk_entry 保留，见上方注释。
