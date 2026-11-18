-- 回滚 serviceconsole 域（按依赖倒序）
-- 本域只有一张表且无同域外键依赖，故单条 DROP。
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用。

DROP TABLE IF EXISTS serviceconsole_customer_menu_profiles;
