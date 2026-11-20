-- 回滚 000031：事务性发件箱
--
-- 生产环境不自动执行 down；仅在测试/演练环境使用。
-- 表内若有未投递事件，drop 会静默丢弃它们——这是 down 的固有语义，
-- 演练前应确认 `SELECT status, COUNT(*) FROM platform_outbox GROUP BY status`
-- 没有 pending/failed/dead 残留。
DROP TABLE IF EXISTS platform_outbox;
