-- 回滚 000030：platform 横切层表
--
-- 注意：回滚会**丢失全部加密机密的索引**。
-- 密文本身在旧系统仍在（platform_secrets 只是索引与信封载体），
-- 但「无行=未配置 / 有行=配过」的区分能力会消失，静默退化风险回来。

DROP TABLE IF EXISTS platform_archive_audit_logs;
DROP TABLE IF EXISTS platform_archive_items;
DROP TABLE IF EXISTS platform_archive_batches;
DROP TABLE IF EXISTS platform_secrets;
