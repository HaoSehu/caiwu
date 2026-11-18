-- 回滚 plugin 域（按依赖逆序：日志 → 绑定 → 配置 → 注册表）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用

DROP TABLE IF EXISTS plugin_integration_plugin_runtime_logs;
DROP TABLE IF EXISTS plugin_integration_plugin_bindings;
DROP TABLE IF EXISTS plugin_integration_plugin_configs;
DROP TABLE IF EXISTS plugin_integration_plugins;
