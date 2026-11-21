-- catalog 域：产品类型新建写路径
--
-- # 对应端点
--
--   POST /api/v1/admin/product_types → adminCreateProductType
--
-- # 对应 Go 实现
--
-- `cmd/adapter/catalog_product_type_write.go`（`CatalogProductTypeWriteRepo`）。该文件目前
-- **手写 SQL**（与 `catalog_write.go` / `catalog_release_write.go` / `catalog_group_write.go`
-- 同一先例：本批硬约束不允许执行 `sqlc generate`，适配器引用未生成的函数会直接失败）。
-- 本文件登记语句供协调者统一生成；生成后适配器可逐条迁到生成函数，
-- 迁移时**列集与参数顺序不得变化**。
--
-- # 为什么不复用 `catalog.sql` 的 `GetProductTypeByID`
--
-- 那条是**读**语句（已生成，`q.GetProductTypeByID`），本文件只需要它的
-- 列集作为回读口径。SQL 常量在适配器里与它**逐字相同**（见
-- `catalogProductTypeColumns`），但两者职责不同：读路径可能为列表优化列集，
-- 写路径要保证「写入的每个字段都能读回」。合并成一个常量会让改动互相牵连。
--
-- # 不变量
--
--   · code 是跨域逻辑外键（attribute_schemas / products / first_product_groups 都以字符串
--     引用它），因此**只 trim + 校验字符集**，不做大小写折叠：折叠会让两个「看起来不同」
--     的 code 静默合并成一个类型；
--   · 唯一性由 `uk_code` 保证，本文件**不预查**（预查在并发下恒为 TOCTOU），
--     适配器把 1062 翻成 `catalog.ErrProductTypeCodeConflict`；
--   · description 在库里没有列，写路径不碰它（见 domain 文件头）；
--   · is_enabled 由调用方的 enabled 决定，未提交时落 1（与列默认一致）。

-- name: InsertProductType :execresult
-- 新建产品类型。参数顺序必须与适配器的 ExecContext 一致。
-- capabilities_json 由适配器序列化成 JSON（空清单传 NULL）。
INSERT INTO catalog_product_types (
  code, label, icon, purchase_template_key, console_template_key,
  capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
  sort_order, is_enabled
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetProductTypeByIDForWrite :one
-- 写入后回读：列集与 `catalog.sql` 的 `GetProductTypeByID` 逐字相同。
-- **不要**改成「只回读 id/code」——新建响应是完整 ProductType，缺字段会让
-- 客户端拿到零值（如 billing_mode 空串），而它看起来像一条合法的空值。
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at
FROM catalog_product_types
WHERE id = ?;
