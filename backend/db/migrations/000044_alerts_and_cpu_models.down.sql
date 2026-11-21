-- 回滚 000044。
--
-- `platform_alerts` 里可能有**未闭环的告警**——DROP 会永久丢弃
-- 「有条告警还没人处理」这个事实。回滚前先导出 status != 'resolved' 的行。
--
-- `catalog_cpu_models` 若已被商品引用（商品配置里存了型号 id），
-- DROP 会让那些商品失去型号信息。

DROP TABLE IF EXISTS catalog_cpu_models;
DROP TABLE IF EXISTS platform_alerts;
