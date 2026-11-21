-- catalog 域：商品分组写路径（新建 / 修改 / 删除）
--
-- # 对应端点
--
--   POST   /api/v1/admin/product_groups        → adminCreateProductGroup
--   PATCH  /api/v1/admin/product_groups/{id}   → adminUpdateProductGroup
--   DELETE /api/v1/admin/product_groups/{id}   → adminDeleteProductGroup
--
-- # 对应 Go 实现
--
-- `cmd/adapter/catalog_group_write.go`（`CatalogGroupWriteRepo`）。该文件目前
-- **手写 SQL**（与 `catalog_admin_extra.go` / `catalog_write.go` 同一先例）：
-- 本批硬约束不允许执行 `sqlc generate`，而适配器若引用尚未生成的函数会直接
-- 编译失败。本文件登记语句供协调者统一生成；生成后适配器可逐条迁到生成函数，
-- 迁移时**列集与参数顺序不得变化**。
--
-- # 为什么不合并成单表 + level 列
--
-- 迁移 `000011_catalog.up.sql` 有意保留三张独立表：一级分组带
-- code / product_type / icon / banner_image / is_system，二三级没有。
-- 因此「按 (level, id) 写哪张表」在 SQL 层必须显式分支。
--
-- # 不变量
--
--   · 写路径**不碰** slug / code / product_type / icon / banner_image / description
--     （契约 `ProductGroupInput` 未声明这些字段，见 group_write.go 文件头）；
--   · 唯一的「部分更新」粒度是：name / 父列 / sort_order / is_visible；
--   · 删除前置必须**同时**检查下级分组与商品（含已软删），因为两者都是
--     ON DELETE RESTRICT 外键——漏检会让物理 DELETE 撞外键被兜成 500；
--   · 一级/二级的商品计数要沿 三级→二级→一级 上溯：商品只挂三级分组；
--   · updated_at 由列上的 ON UPDATE CURRENT_TIMESTAMP(3) 自动推进，不手写。

-- ─────────────────────────────────────────────────────────────
-- 存在性探测（层级歧义解析 + 父分组前置校验）
-- ─────────────────────────────────────────────────────────────

-- name: ExistsFirstProductGroup :one
SELECT EXISTS(SELECT 1 FROM catalog_first_product_groups WHERE id = ?);

-- name: ExistsSecondProductGroup :one
SELECT EXISTS(SELECT 1 FROM catalog_second_product_groups WHERE id = ?);

-- 三级分组的探测复用 `product_write.sql` 的 `ExistsThirdProductGroup`
-- （同一条 SQL，sqlc 全局单包生成，重复声明会报重名）。
-- 语义略有不同但判定完全相同：那边问「能否把商品挂到该分组下」，
-- 这边问「该 ID 是否为三级分组」——两者都是 `SELECT EXISTS(... WHERE id = ?)`。

-- ─────────────────────────────────────────────────────────────
-- 行锁读（写路径串行化）
-- ─────────────────────────────────────────────────────────────

-- name: LockFirstProductGroup :one
-- 写前置：确认存在并持有行锁。调用方必须在事务内调用，否则锁立即释放。
SELECT id FROM catalog_first_product_groups WHERE id = ? FOR UPDATE;

-- name: LockSecondProductGroup :one
SELECT id FROM catalog_second_product_groups WHERE id = ? FOR UPDATE;

-- name: LockThirdProductGroup :one
SELECT id FROM catalog_third_product_groups WHERE id = ? FOR UPDATE;

-- name: LockFirstProductGroupSystem :one
-- 删除一级分组时同时取 is_system：系统内置分组不可删（旧实现同样拒绝）。
SELECT is_system FROM catalog_first_product_groups WHERE id = ? FOR UPDATE;

-- ─────────────────────────────────────────────────────────────
-- INSERT
-- ─────────────────────────────────────────────────────────────
-- 只写调用方提供了值的列，其余走列默认值：
--   · 一级的 code / slug 是 UNIQUE 且允许 NULL（MySQL 唯一索引对多个 NULL
--     不冲突），不传就落 NULL，避免多家一级分组撞 uk_code / uk_slug；
--   · is_visible 由 enabled 决定，默认 1。

-- name: InsertFirstProductGroup :execresult
INSERT INTO catalog_first_product_groups (name, sort_order, is_visible)
VALUES (?, ?, ?);

-- name: InsertSecondProductGroup :execresult
INSERT INTO catalog_second_product_groups
  (first_product_group_id, name, sort_order, is_visible)
VALUES (?, ?, ?, ?);

-- name: InsertThirdProductGroup :execresult
INSERT INTO catalog_third_product_groups
  (second_product_group_id, name, sort_order, is_visible)
VALUES (?, ?, ?, ?);

-- ─────────────────────────────────────────────────────────────
-- 回读（列序必须与适配器 scanGroupRow 逐字对应）
-- ─────────────────────────────────────────────────────────────

-- name: GetFirstProductGroup :one
SELECT id, code, product_type, name, slug, description, icon, banner_image,
       sort_order, is_visible, is_system, created_at, updated_at
FROM catalog_first_product_groups
WHERE id = ?;

-- name: GetSecondProductGroup :one
SELECT id, first_product_group_id, name, slug, description, banner_image,
       sort_order, is_visible, created_at, updated_at
FROM catalog_second_product_groups
WHERE id = ?;

-- name: GetThirdProductGroup :one
SELECT id, second_product_group_id, name, slug, description,
       sort_order, is_visible, created_at, updated_at
FROM catalog_third_product_groups
WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 删除前置计数
-- ─────────────────────────────────────────────────────────────

-- name: CountSecondGroupsByFirst :one
SELECT COUNT(*) FROM catalog_second_product_groups WHERE first_product_group_id = ?;

-- name: CountThirdGroupsBySecond :one
SELECT COUNT(*) FROM catalog_third_product_groups WHERE second_product_group_id = ?;

-- name: CountProductsInFirstGroup :one
-- 沿 商品 → 三级 → 二级 → 一级 上溯。不过滤 deleted_at：软删商品同样被
-- ON DELETE RESTRICT 外键挡住，漏数会让删除在最后一步变成 500。
SELECT COUNT(*)
FROM catalog_products p
JOIN catalog_third_product_groups t ON t.id = p.product_group_id
JOIN catalog_second_product_groups s ON s.id = t.second_product_group_id
WHERE s.first_product_group_id = ?;

-- name: CountProductsInSecondGroup :one
SELECT COUNT(*)
FROM catalog_products p
JOIN catalog_third_product_groups t ON t.id = p.product_group_id
WHERE t.second_product_group_id = ?;

-- name: CountProductsInThirdGroup :one
SELECT COUNT(*) FROM catalog_products WHERE product_group_id = ?;

-- ─────────────────────────────────────────────────────────────
-- DELETE
-- ─────────────────────────────────────────────────────────────

-- name: DeleteFirstProductGroup :execresult
DELETE FROM catalog_first_product_groups WHERE id = ?;

-- name: DeleteSecondProductGroup :execresult
DELETE FROM catalog_second_product_groups WHERE id = ?;

-- name: DeleteThirdProductGroup :execresult
DELETE FROM catalog_third_product_groups WHERE id = ?;
