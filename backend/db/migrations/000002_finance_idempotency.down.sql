-- 回滚 000002。
--
-- 注意：回滚会**重新打开**重复退款与重复批次的窗口。
-- 仅在确认要退回旧行为时执行。
--
-- ── 为什么不删 uk_entry（代价是不可重复执行）─────
-- `finance_funding_lots.uk_entry` 是 `entry_id` 上的唯一索引，
-- 但 `finance_funding_lots.fk_lot_entry` 外键（指向
-- `finance_ledger_entries.id`）在 MySQL 里**依赖它作为索引**。
-- 直接 DROP INDEX 会报 error 1553（Cannot drop index: needed in a
-- foreign key constraint）。
--
-- 要真删它必须先删外键、再删索引、再按原定义重建外键——而「重建外键」
-- 意味着回滚后的 schema 与 000001 建出来的**不一致**，反而更危险。
--
-- 那么怎么保证「UP → DOWN → UP 可重复」（QUEUE.md 的验收要求）？
-- **把 up 侧的 ADD UNIQUE KEY 也做成幂等**：up 前先查
-- information_schema.statistics，已有 uk_entry 就跳过。这样
-- down 保留索引不再造成第二次 up 报 1061，且两个方向都
-- 与 000001 的 schema 保持一致。MySQL 不支持 ADD UNIQUE KEY IF NOT
-- EXISTS，因此 up 侧用动态 SQL（见 up.sql 第 2 段的注释与实现）。

-- 1) 退款幂等键（这个可以安全删除：无外键依赖）
ALTER TABLE finance_refunds
  DROP INDEX uk_user_idem,
  DROP COLUMN idempotency_key;

-- 2) 说明：uk_entry 保留，见上方注释；重复执行的幂等由 up 侧保证。
