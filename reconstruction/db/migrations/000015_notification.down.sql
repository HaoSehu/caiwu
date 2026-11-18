-- 回滚 notification 域（按依赖逆序 DROP）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用
--
-- 依赖关系（域内唯一外键）：
--   notification_message_delivery_attempt_logs.delivery_id → notification_message_deliveries.id
-- 故必须先删 attempt_logs 再删 deliveries。
-- 其余表之间无外键（跨域引用只存 ID），删除顺序仅为可读性按「事实表 → 配置表」排列。

DROP TABLE IF EXISTS notification_message_delivery_attempt_logs;
DROP TABLE IF EXISTS notification_message_delivery_attempts;
DROP TABLE IF EXISTS notification_message_deliveries;
DROP TABLE IF EXISTS notification_notice_reads;
DROP TABLE IF EXISTS notification_message_scene_templates;
DROP TABLE IF EXISTS notification_message_configurations;
DROP TABLE IF EXISTS notification_messages;
DROP TABLE IF EXISTS notification_notification_templates;
