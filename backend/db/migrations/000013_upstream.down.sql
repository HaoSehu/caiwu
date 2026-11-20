-- 回滚 upstream 域（按依赖逆序）
-- 顺序依据：upstream_supplier_plugin_bindings 持有 supplier_id 域内外键，
--           必须先于 upstream_suppliers 删除。
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用。
-- 跨域逻辑外键（plugin_id → plugin_integration_plugins.id）无 DB 约束，无需处理。

DROP TABLE IF EXISTS upstream_supplier_plugin_bindings;
DROP TABLE IF EXISTS upstream_suppliers;
