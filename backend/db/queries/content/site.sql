-- content 域：站点（site）端点与管理端写端点的 SQL 登记。
--
-- 表真源：db/migrations/000018_content.up.sql（content_articles /
-- content_categories）、000041_platform_and_schedule.up.sql（platform_settings）、
-- 000011_catalog.up.sql（catalog_products / catalog_*_product_groups /
-- catalog_attribute_schemas）。
--
-- 现状：本文件的语句**尚未执行 sqlc generate**（本批硬规则禁止改 db/gen/**）。
-- `cmd/adapter/site.go` 与 `cmd/adapter/content_write.go` 里的手写常量与本文件
-- 逐字等价，两处由 `TestContentSiteSQLSourceGuard` 的源文件守卫比对，
-- 协调者执行 generate 后可按 `TODO(sqlc)` 注释逐条替换。

-- ─────────────────────────────────────────────────────────────
-- 管理端：软删文章
-- ─────────────────────────────────────────────────────────────

-- name: SoftDeleteArticle :execresult
-- 软删文章：只写 deleted_at / updated_by，**不改 slug**。
--
-- 与旧实现（Laravel deleting 钩子把 slug 改成 {slug}_deleted_{id}）的有意差异：
-- 改写 slug 是不可逆的数据变更，且会让历史外链全部失效；新 schema 明确接受
-- 「已删行仍占用 slug」（见 content.sql 的 GetArticleBySlug 注释）。
--
-- `deleted_at IS NULL` 让重复删除变成 0 行受影响，上层据此报 409。
-- 已软删文章不允许重复删除：软删是内容可见性开关，「又删了一次」不能被当成成功。
UPDATE content_articles
SET deleted_at = CURRENT_TIMESTAMP(3),
    updated_by = sqlc.arg('updated_by'),
    updated_at = CURRENT_TIMESTAMP(3)
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL;

-- name: InsertContentCategory :execresult
-- 新建分类。created_at / updated_at 走列默认值；created_by / updated_by 同时写。
--
-- parent_id **不在列清单里**：当前 schema 的 content_categories 是扁平表
-- （迁移 000018 第 24-44 行没有该列），写进去会 1054 Unknown column。
-- 上层对非空 parent_id 一律 422（见 internal/content/admin_write.go 文件头）。
--
-- 唯一键 uk_type_name (content_type, name) 与 uk_type_slug (content_type, slug)
-- 都可能在并发下冲突；适配器按 1062 的键名区分并翻译成对应哨兵。
INSERT INTO content_categories (
  content_type, name, slug, description, status, sort_order, created_by, updated_by
) VALUES (
  sqlc.arg('content_type'), sqlc.arg('name'), sqlc.arg('slug'), sqlc.arg('description'),
  sqlc.arg('status'), sqlc.arg('sort_order'), sqlc.arg('created_by'), sqlc.arg('updated_by')
);

-- name: GetContentCategoryByIDForWrite :one
-- 新建后回读（拿到 DB 生成的时间戳与自增 ID）。不过滤 status：刚建的行必然启用。
SELECT id, content_type, name, slug, description, status, sort_order,
       created_by, updated_by, created_at, updated_at
FROM content_categories
WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 站点：商品投影（跨域只读，catalog 表）
-- ─────────────────────────────────────────────────────────────

-- name: GetSiteProductByID :one
-- 站点商品投影：只取售卖判据需要的列（定价 / 初装费 / 库存 / 状态 / 计费形态）。
--
-- 过滤 `deleted_at IS NULL`：软删商品的定价不可再用（历史订单有快照）。
-- **不过滤 status**：下架商品的详情/库存仍可读（已购买用户要能看到自己的商品），
-- 是否可售由上层按 status + stock 判定（见 internal/content/site.go 的 Sellable）。
--
-- billing_mode 来自产品类型（LEFT JOIN）：未登记的产品类型得到空串，
-- 上层按 recurring（更严格的单次数量上限）处理。
SELECT p.id, p.product_group_id, p.product_type, p.pricing, p.setup_fee_cents,
       p.stock, p.status, COALESCE(t.billing_mode, '') AS billing_mode
FROM catalog_products p
LEFT JOIN catalog_product_types t ON t.code = p.product_type
WHERE p.id = ?
  AND p.deleted_at IS NULL;

-- name: ListVisibleRootProductGroups :many
-- 站点首页的一级分组（只取前台可见）。
-- 排序 (sort_order, id)：与 catalog 域 ListFirstProductGroups 一致。
SELECT id, name, slug, product_type
FROM catalog_first_product_groups
WHERE is_visible = 1
ORDER BY sort_order ASC, id ASC;

-- name: GetActiveAttributeSchemaJSON :one
-- 产品类型当前生效的属性 Schema 原文（config_options 的形状定义）。
-- 无行返回 sql.ErrNoRows：上层按「尚未配置属性」处理（这不是错误）。
SELECT schema_json
FROM catalog_attribute_schemas
WHERE product_type_code = ?
  AND is_active = 1
ORDER BY version DESC
LIMIT 1;

-- name: ListSiteSmsPackageSkusOnSale :many
-- 站点货架的短信资源包规格（`GET /site/sms_packages` → siteListSmsPackages）。
--
-- 表属于 sms 域（迁移 000019_sms.up.sql 的 `sms_package_skus`），content 域
-- 只做只读投影（经 `cmd/adapter` 桥接，域之间不互相 import）。
--
-- 列集只有六个：契约 `SmsPackageSku` 声明 id/name/messages/price_cents，
-- 加可选的 validity_days / enabled（enabled 由 `status = 1` 推出）。
-- **不查** `description` / `sort_order` / `code`：排序在 SQL 里完成，
-- 文案不经本端点下发。**也绝不查** `sms_resource_packs.unit_price_cents`
-- ——按条折算的单价能反推平台毛利，而本端点是 `security: []` 匿名可读。
--
-- `count` 是 MySQL 关键字，必须用反引号；Go 侧字段名是 Messages（条数不是金额）。
SELECT id, name, `count`, price_cents, valid_days, status
FROM sms_package_skus
WHERE status = 1
ORDER BY sort_order ASC, id ASC;

-- ─────────────────────────────────────────────────────────────
-- 站点：平台设置（platform_settings）
-- ─────────────────────────────────────────────────────────────

-- 读分组与 upsert 已有生成物（db/gen/settings.sql.go 的
-- ListPlatformSettingsByGroup / UpsertPlatformSetting），本文件不重复登记。
-- 写 Hero 走事务内的逐键 UpsertPlatformSetting（见 adapter）。
