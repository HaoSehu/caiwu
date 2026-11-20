-- catalog 域：管理端目录补全 + 站点补全查询
--
-- # 对应端点
--
--   GET /api/v1/admin/product_groups               → ListAll{First,Second,Third}ProductGroups
--   GET /api/v1/admin/product_types                → ListProductTypesForAdmin
--   GET /api/v1/site/product_types                 → ListProductTypesForSite
--   GET /api/v1/admin/product_releases             → List/CountProductReleasesForAdmin
--   GET /api/v1/admin/catalog/products/{id}        → GetProductForAdmin
--   GET /api/v1/site/product_groups/{id}/children  → GetVisibleSecondGroupForSite
--                                                    + ListSiteThirdGroupsBySecond
--   GET /api/v1/site/product_groups/{id}/products  → GetVisible{Second,Third}GroupForSite
--                                                    + ListVisibleProductsByGroups
--                                                    （分组商品查询见下一节）
--
-- # 与本文件对应的 Go 实现
--
-- `cmd/adapter/catalog_admin_extra.go`（`CatalogAdminExtraRepo`）。该文件目前
-- **手写 SQL**（与 `cmd/adapter/billing_admin_extra.go`、`content.go` 同一先例）：
-- 本批硬约束不允许执行 `sqlc generate`，而适配器若引用尚未生成的函数会直接编译失败。
-- 本文件登记语句供协调者统一生成；生成后适配器可逐条迁到生成函数，
-- 迁移时**列集与参数顺序不得变化**。
--
-- 参数用 `sqlc.arg(...)` 命名而不是裸 `?`：同一参数在 WHERE 里出现两次时，
-- 命名参数只生成一个字段，裸 `?` 会生成两个（顺序错位不会被编译期发现）。
--
-- # 不变量
--
--   · 金额列（products.setup_fee_cents、pricing 内的价格键）一律整数分，直接透传；
--   · 三张分组表的列结构不同，**不 UNION**（缺列会被伪造成 NULL，调用方无法区分
--     「没有这一列」与「这一列为空」），拆成三条查询由调用方按 parent 组装；
--   · 管理端发布包列表**不过滤 status**（默认全状态）；状态过滤由调用方给出
--     一个「对外状态 → 落库状态」的展开串（逗号分隔），用 FIND_IN_SET 表达；
--   · products 详情查询**不过滤 deleted_at**：管理端要能打开已软删商品
--     （与 ListProductsForAdmin 口径一致，见 catalog.sql 的软删约定）；
--     站点路径全部带 deleted_at IS NULL。

-- ─────────────────────────────────────────────────────────────
-- 分组：三张表分别全量读取（树组装与结构校验在域内完成）
-- ─────────────────────────────────────────────────────────────

-- name: ListAllFirstProductGroups :many
-- 一级分组全量。code 是用户端「已开通产品」的分组键（P0 R-15/R-16）。
SELECT id, code, product_type, name, slug, description, icon, banner_image,
       sort_order, is_visible, is_system, created_at, updated_at
FROM catalog_first_product_groups
ORDER BY sort_order, id;

-- name: ListAllSecondProductGroups :many
-- 二级分组全量（含隐藏行）。站点可见性由调用方按 is_visible 判定，
-- 不在这里过滤：管理端需要看到隐藏分组。
SELECT id, first_product_group_id, name, slug, description, banner_image,
       sort_order, is_visible, created_at, updated_at
FROM catalog_second_product_groups
ORDER BY sort_order, id;

-- name: ListAllThirdProductGroups :many
-- 三级分组全量（含隐藏行）。catalog_products.product_group_id 指向本表。
SELECT id, second_product_group_id, name, slug, description,
       sort_order, is_visible, created_at, updated_at
FROM catalog_third_product_groups
ORDER BY sort_order, id;

-- ─────────────────────────────────────────────────────────────
-- 产品类型
-- ─────────────────────────────────────────────────────────────

-- name: ListProductTypesForAdmin :many
-- 管理端：全部产品类型（含 is_enabled=0 的停用项）。
-- 类型是能力契约（billing_mode / fulfillment_mode / capabilities_json 决定
-- 购买页、控制台与开通方式），调用方不要只取 code/label。
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at
FROM catalog_product_types
ORDER BY sort_order, id;

-- name: ListProductTypesForSite :many
-- 站点：只下发启用类型（停用类型不可购买，出现在官网只会引导到死链）。
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at
FROM catalog_product_types
WHERE is_enabled = 1
ORDER BY sort_order, id;

-- ─────────────────────────────────────────────────────────────
-- 商品详情（管理端）
-- ─────────────────────────────────────────────────────────────

-- name: GetProductForAdmin :one
-- 管理端商品详情。**不过滤 deleted_at**（与 ListProductsForAdmin 同口径：
-- 运营要能翻到已软删的行做排查）。
-- 调用方注意：无行时返回 sql.ErrNoRows，须转成 404。
SELECT id, name, product_group_id, service_type_code, product_type,
       console_template, purchase_template_key, active_release_id,
       custom_display_name, remark, pricing, setup_fee_cents,
       config_options, purchase_requires, stock, status, sort_order,
       auto_setup, created_at, updated_at, deleted_at
FROM catalog_products
WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 发布包（只读；C-CAT-007 不可变快照）
-- ─────────────────────────────────────────────────────────────

-- name: ListProductReleasesForAdmin :many
-- 管理端发布包列表。
--
-- `product_id = 0` 表示不按商品过滤（AUTO_INCREMENT 主键恒 >= 1）；
-- `status_csv` 是落库状态的逗号串，空串表示全状态。状态用 FIND_IN_SET
-- 而不是 `IN (sqlc.slice(...))`：后者要求至少一个值，无法表达「不过滤」，
-- 调用方就得为两种情形各写一条查询。
--
-- 排序 (version DESC, id DESC)：version 在商品维度唯一，id 兜底保证
-- 「同一商品多条同版本」这类脏数据下分页不重不漏。
-- 总数由 CountProductReleasesForAdmin 单独查，WHERE 必须逐字一致。
SELECT id, product_id, version, manifest_json, checksum, status,
       requested_by, approved_by, publish_at, published_at,
       superseded_by, reason, created_at, updated_at
FROM catalog_product_releases
WHERE (sqlc.arg('product_id') = 0 OR product_id = sqlc.arg('product_id'))
  AND (sqlc.arg('status_csv') = '' OR FIND_IN_SET(status, sqlc.arg('status_csv')))
ORDER BY version DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountProductReleasesForAdmin :one
-- ListProductReleasesForAdmin 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM catalog_product_releases
WHERE (sqlc.arg('product_id') = 0 OR product_id = sqlc.arg('product_id'))
  AND (sqlc.arg('status_csv') = '' OR FIND_IN_SET(status, sqlc.arg('status_csv')));

-- ─────────────────────────────────────────────────────────────
-- 站点分组可见性
-- ─────────────────────────────────────────────────────────────

-- name: GetVisibleSecondGroupForSite :one
-- 站点可见性判定：二级分组与它的一级父分组都必须 is_visible = 1。
-- 「不可见即不存在」——对外统一 404，避免用状态码枚举隐藏分组。
-- 取整行（而不是只取 id）：调用方要据此拼面包屑与分组卡片。
-- 调用方注意：无行返回 sql.ErrNoRows。
SELECT g.id, g.first_product_group_id, g.name, g.slug, g.description,
       g.banner_image, g.sort_order, g.is_visible, g.created_at, g.updated_at
FROM catalog_second_product_groups g
JOIN catalog_first_product_groups f ON f.id = g.first_product_group_id
WHERE g.id = ? AND g.is_visible = 1 AND f.is_visible = 1;

-- name: GetVisibleThirdGroupForSite :one
-- 站点可见性判定：三级、二级、一级三层都必须 is_visible = 1
-- （隐藏任意一层都让三级分组在站点上没有可达路径）。
-- 调用方注意：无行返回 sql.ErrNoRows。
SELECT t.id, t.second_product_group_id, t.name, t.slug, t.description,
       t.sort_order, t.is_visible, t.created_at, t.updated_at
FROM catalog_third_product_groups t
JOIN catalog_second_product_groups g ON g.id = t.second_product_group_id
JOIN catalog_first_product_groups f ON f.id = g.first_product_group_id
WHERE t.id = ? AND t.is_visible = 1 AND g.is_visible = 1 AND f.is_visible = 1;

-- name: ListSiteThirdGroupsBySecond :many
-- 某个（已通过可见性校验的）二级分组下的可见三级分组。
-- 排序 (sort_order, id)：sort_order 可重复，id 兜底保证前端两次刷新顺序一致。
SELECT id, second_product_group_id, name, slug, description,
       sort_order, is_visible, created_at, updated_at
FROM catalog_third_product_groups
WHERE second_product_group_id = ? AND is_visible = 1
ORDER BY sort_order, id;

-- ─────────────────────────────────────────────────────────────
-- 分组商品（站点）
-- ─────────────────────────────────────────────────────────────
-- IN 列表用 sqlc.slice 表达（值全部走参数，不是字符串拼接）；
-- 列表与计数的 WHERE 必须逐字一致。

-- name: ListVisibleProductsByGroups :many
-- 这些三级分组下的**上架且未软删**商品，分页。
-- 排序 (sort_order, id) 与站点商品列表一致（同一商品在两个视图里的相对位置稳定）。
--
-- 分组 ID 列表用 `sqlc.slice('group_ids')`：它展开成一个 `?` 占位符序列，
-- 值全部走参数（不是字符串拼接）。`ListVisibleProductsByGroups` 在 Go 侧
-- 用等价的 `IN (?, ?, ...)` 拼接实现，**列集与 WHERE 的其余部分必须逐字一致**。
SELECT id, name, product_group_id, service_type_code, product_type,
       console_template, purchase_template_key, active_release_id,
       custom_display_name, remark, pricing, setup_fee_cents,
       config_options, purchase_requires, stock, sort_order,
       auto_setup, created_at
FROM catalog_products
WHERE product_group_id IN (sqlc.slice('group_ids'))
  AND status = 1
  AND deleted_at IS NULL
ORDER BY sort_order, id
LIMIT ? OFFSET ?;

-- name: CountVisibleProductsByGroups :one
-- ListVisibleProductsByGroups 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM catalog_products
WHERE product_group_id IN (sqlc.slice('group_ids'))
  AND status = 1
  AND deleted_at IS NULL;
