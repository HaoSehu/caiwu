-- 回滚 catalog 域（按依赖逆序）
-- 顺序依据：service_tracking_records / service_upstream_bindings → catalog_services
--           → catalog_product_upstream_bindings / catalog_product_group_items
--           → catalog_product_releases → catalog_products → third → second → first 分组
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用

DROP TABLE IF EXISTS catalog_experience_templates;
DROP TABLE IF EXISTS catalog_service_tracking_records;
DROP TABLE IF EXISTS catalog_service_upstream_bindings;
DROP TABLE IF EXISTS catalog_services;
DROP TABLE IF EXISTS catalog_product_upstream_bindings;
DROP TABLE IF EXISTS catalog_product_group_items;
DROP TABLE IF EXISTS catalog_product_groups;
DROP TABLE IF EXISTS catalog_product_releases;
DROP TABLE IF EXISTS catalog_products;
DROP TABLE IF EXISTS catalog_third_product_groups;
DROP TABLE IF EXISTS catalog_second_product_groups;
DROP TABLE IF EXISTS catalog_first_product_groups;
DROP TABLE IF EXISTS catalog_attribute_schemas;
DROP TABLE IF EXISTS catalog_product_types;
