-- catalog 域：品类属性 Schema 与体验模板（购买页/控制台）的查询与写入
--
-- # 对应端点
--
--   GET  /api/v1/admin/catalog/attribute_schemas → adminListAttributeSchemas
--   POST /api/v1/admin/catalog/attribute_schemas → adminCreateAttributeSchema
--   GET  /api/v1/admin/catalog/console_templates → adminListConsoleTemplates
--   POST /api/v1/admin/catalog/console_templates → adminCreateConsoleTemplate
--
-- # 对应 Go 实现
--
-- `cmd/adapter/catalog_attribute.go`（`CatalogAttributeRepo`）与
-- `cmd/adapter/catalog_template.go`（`CatalogTemplateRepo`）。
-- 两个文件目前**手写 SQL**（与 `catalog_admin_extra.go` 同一先例：本批硬约束
-- 不允许执行 `sqlc generate`）。本文件登记语句供协调者统一生成；生成后适配器
-- 可逐条迁到生成函数，迁移时**列集与参数顺序不得变化**。
--
-- # 两张表的关键约束
--
--   · catalog_attribute_schemas 只有 uk_type_version(product_type_code, version)
--     与 idx_type_active，**没有**「同一 type 至多一行 is_active=1」的唯一约束。
--     切换生效版本必须靠事务内先 `DeactivateAttributeSchemasOfType` 再插入，
--     否则并发两次「新建并激活」会留下两行 is_active=1，读路径无从判断。
--   · catalog_experience_templates 有 uk_kind_key(kind, template_key)：模板重复
--     注册会撞 1062，适配器须翻译成 409 而不是 500。
--
-- # 契约收敛说明（本批的显式裁决，详见 internal/catalog/template.go 文件头）
--
-- spec 的 `ConsoleTemplate{id, code, product_type_code, allowed_actions[]}` 在库里
-- **没有对应表**：真实的「模板 → 产品类型」映射是反向的（catalog_product_types.
-- console_template_key / catalog_products.console_template），而 allowed_actions
-- 在旧库按客户分群存在 serviceconsole_customer_menu_profiles.action_whitelist_json。
-- 本批取「体验模板注册表」语义复用 catalog_experience_templates（kind='console'），
-- 对外 DTO 以真实列集为准（kind / template_key / name / version / schema /
-- component_whitelist / is_builtin / is_enabled），spec 侧同步改写。

-- ─────────────────────────────────────────────────────────────
-- 品类属性 Schema
-- ─────────────────────────────────────────────────────────────

-- name: ListAttributeSchemasByType :many
-- 某产品类型的全部 Schema 版本，**版本倒序**（与旧实现 orderByDesc('version') 一致）。
-- 不过滤 is_active：管理端要看完整版本历史，包括已停用版本。
SELECT id, product_type_code, version, schema_json, checksum, is_active,
       created_at, updated_at
FROM catalog_attribute_schemas
WHERE product_type_code = ?
ORDER BY version DESC, id DESC;

-- name: GetActiveAttributeSchema :one
-- 某产品类型当前生效的版本（is_active = 1）。
-- 调用方注意：无行返回 sql.ErrNoRows——「该类型尚未配置属性」是正常状态，
-- 不是数据异常（下单校验据此跳过属性检查）。
SELECT id, product_type_code, version, schema_json, checksum, is_active,
       created_at, updated_at
FROM catalog_attribute_schemas
WHERE product_type_code = ? AND is_active = 1
ORDER BY version DESC
LIMIT 1;

-- name: MaxAttributeSchemaVersion :one
-- 某产品类型的下一个版本号。**必须**单语句取：先查后加会让并发两次创建撞
-- uk_type_version。
--
-- CAST 成 SIGNED：理由同 product_write.sql 的 MaxProductReleaseVersion
-- （裸 COALESCE(MAX(...),0) 会被 sqlc 推导成 interface{}）。
SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version
FROM catalog_attribute_schemas
WHERE product_type_code = ?;

-- name: DeactivateOtherAttributeSchemas :execresult
-- 把某类型下**除指定行外**的生效行归零。
--
-- 为什么必须带 `id <> ?` 而不是「先全部归零、再把新行置 1」：
-- CreateVersion 的执行顺序是「先 INSERT 后归零」，若归零不排除新行，
-- 刚插入并标记 is_active=1 的新版本会被自己归零——表现为「保存成功但版本没生效」。
-- 「先全部归零再更新时间窗」则会在两条语句之间出现「该类型零生效版本」的瞬间，
-- 那一瞬的下单校验会跳过全部属性检查。
UPDATE catalog_attribute_schemas
SET is_active = 0
WHERE product_type_code = ? AND is_active = 1 AND id <> ?;

-- name: InsertAttributeSchema :execresult
-- 写入一个新版本。is_active 由调用方给出（activate=true 时才为 1，
-- 且调用方必须已在同一事务里执行过 DeactivateAttributeSchemasOfType）。
INSERT INTO catalog_attribute_schemas (
  product_type_code, version, schema_json, checksum, is_active
) VALUES (?, ?, ?, ?, ?);

-- ─────────────────────────────────────────────────────────────
-- 体验模板（kind='console' 即「控制台模板」）
-- ─────────────────────────────────────────────────────────────

-- name: ListExperienceTemplatesByKind :many
-- 某 kind 的全部模板，含停用项：运营必须能看到并重新启用停用模板，
-- 否则停用一个模板后它会在后台消失。排序 (id) 稳定，全表个位数行不分页。
SELECT id, kind, template_key, name, version, schema_json,
       component_whitelist_json, checksum, is_builtin, is_enabled,
       created_at, updated_at
FROM catalog_experience_templates
WHERE kind = ?
ORDER BY id;

-- name: GetExperienceTemplateByKindAndKey :one
-- 冲突判定用：uk_kind_key 的唯一行。
-- 调用方注意：无行返回 sql.ErrNoRows（可注册），有行即 409。
SELECT id, kind, template_key, name, version, schema_json,
       component_whitelist_json, checksum, is_builtin, is_enabled,
       created_at, updated_at
FROM catalog_experience_templates
WHERE kind = ? AND template_key = ?;

-- name: InsertExperienceTemplate :execresult
-- 注册模板。is_builtin 恒为 0（内置模板只能来自迁移种子，管理端不得凭空造
-- 一个「不可删除」的模板）。
INSERT INTO catalog_experience_templates (
  kind, template_key, name, version, schema_json,
  component_whitelist_json, checksum, is_builtin, is_enabled
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?);
