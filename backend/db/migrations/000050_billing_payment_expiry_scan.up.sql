-- 支付窗口过期清理的扫描索引。
--
-- # 为什么需要
--
-- 「作废过了支付窗口的 pending 支付单」需要按 `(status, created_at)` 批量扫：
--
--   SELECT id FROM billing_payments
--    WHERE status = 'pending' AND created_at < ?
--    ORDER BY id LIMIT ?
--
-- 现有索引覆盖不到这个组合：
--   - `idx_status_paid_at (status, paid_at)`：pending 单的 paid_at 恒 NULL，
--     第二列无法用于 created_at 的范围过滤；
--   - `idx_created (created_at)`：缺 status 前缀，会把已付/已取消的历史单
--     一起扫进来（量大、且绝大多数与清理无关）。
--
-- 本索引让扫描只走「pending 段 + 时间范围」，LIMIT 批次清理不至于全表扫。
--
-- # 为什么不改 000010
--
-- 迁移只增不改（`docs/standards/database.md`）。已在生产应用的迁移改动语句
-- 不会被重新执行，等于改动无效。
ALTER TABLE billing_payments
  ADD KEY idx_status_created (status, created_at)
  COMMENT '支付窗口过期清理：按状态 + 创建时间扫待支付单';