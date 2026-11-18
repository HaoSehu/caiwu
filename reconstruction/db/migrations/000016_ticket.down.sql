-- 回滚 ticket 域（按依赖倒序：回复表引用工单表，先删回复）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用

DROP TABLE IF EXISTS ticket_replies;
DROP TABLE IF EXISTS tickets;
