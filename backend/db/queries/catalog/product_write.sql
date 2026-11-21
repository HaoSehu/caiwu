-- catalog 域：商品写路径（管理端 CRUD + 发布包快照）
--
-- # 对应端点
--
--   POST   /api/v1/admin/catalog/products              → adminCreateProduct
--   PATCH  /api/v1/admin/catalog/products/{id}         → adminUpdateProduct
--   DELETE /api/v1/admin/catalog/products/{id}         → adminDeleteProduct
--   POST   /api/v1/admin/catalog/products/{id}/restore → adminRestoreProduct
--
-- # 对应 Go 实现
--
-- `cmd/adapter/catalog_write.go`（`CatalogWriteRepo`）。该文件目前**手写 SQL**
-- （与 `catalog_admin_extra.go`、`billing_admin_extra.go` 同一先例）：本批硬约束
-- 不允许执行 `sqlc generate`，而适配器若引用尚未生成的函数会直接编译失败。
-- 本文件登记语句供协调者统一生成；生成后适配器可逐条迁到生成函数，
-- 迁移时**列集与参数顺序不得变化**。
--
-- # 不变量
--
--   · C-CAT-007 已发布版本不可变：改商品 = 新增一行 release + 把旧 published
--     标 superseded + 切 products.active_release_id，**绝不 UPDATE 旧 release**；
--   · version 自增用单语句 `COALESCE(MAX(version),0)+1`（见 MaxProductReleaseVersion），
--     不能先查后加，否则并发两次保存会撞 uk_product_version；
--   · 金额列一律整数分（BIGINT），pricing JSON 内的价格键同样是整数分；
--   · 软删只动 deleted_at，不物理删除：历史订单/账单引用商品快照；
--   · 删除前置校验要看 catalog_services（无软删列，统计全部行）。

-- ─────────────────────────────────────────────────────────────
-- 存在性校验（写前 422，而不是让外键 1452 兜底成 500）
-- ─────────────────────────────────────────────────────────────

-- name: ExistsThirdProductGroup :one
-- 商品只能挂在三级分组下（fk_products_group 指向 catalog_third_product_groups）。
-- 存在性必须在写前显式判定：靠外键 1452 兜底会把「参数填错」报成 500。
SELECT EXISTS(SELECT 1 FROM catalog_third_product_groups WHERE id = ?);

-- name: ExistsProductTypeByCode :one
-- 产品类型是能力契约，商品必须引用一个已注册的 code（逻辑引用，不建 FK）。
SELECT EXISTS(SELECT 1 FROM catalog_product_types WHERE code = ?);

-- name: GetProductTypeByCode :one
-- 发布包 manifest 需要类型的计费/交付形态与模板键。
-- 调用方注意：无行返回 sql.ErrNoRows，须转成 422（引用了不存在的类型）。
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at
FROM catalog_product_types
WHERE code = ?;

-- ─────────────────────────────────────────────────────────────
-- 商品主表写路径
-- ─────────────────────────────────────────────────────────────

-- name: GetProductForUpdate :one
-- 写路径的行锁读：**含已软删**（删除/恢复都要看到真实行），且 `FOR UPDATE`
-- 让同一商品的并发保存串行化（版本号自增才有意义）。
-- 调用方注意：无行返回 sql.ErrNoRows；必须在事务内调用，否则锁立即释放。
SELECT id, name, product_group_id, service_type_code, product_type,
       console_template, purchase_template_key, active_release_id,
       custom_display_name, remark, pricing, setup_fee_cents,
       config_options, purchase_requires, stock, status, sort_order,
       auto_setup, created_at, updated_at, deleted_at
FROM catalog_products
WHERE id = ?
FOR UPDATE;

-- name: CountServicesByProduct :one
-- 删除前置校验：有服务实例的商品不得删除（旧实现同样拒绝）。
-- catalog_services 无 deleted_at（交易四表之一），统计全部行。
SELECT COUNT(*) FROM catalog_services WHERE product_id = ?;

-- name: InsertProduct :execresult
-- 新建商品。active_release_id 留空（首次编辑才生成发布包，与旧实现一致）。
-- console_template 由调用方归一化后写入（列有 DEFAULT 'compute'，但 INSERT
-- 列了该字段时默认值不生效，所以空值必须在 Go 侧补）。
INSERT INTO catalog_products (
  name, product_group_id, service_type_code, product_type, console_template,
  purchase_template_key, custom_display_name, remark, pricing, setup_fee_cents,
  config_options, purchase_requires, stock, status, sort_order, auto_setup
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateProduct :execresult
-- 修改商品主表字段。**不含** active_release_id（由发布包流程单独切换）
-- 与 deleted_at（软删/恢复各有专用语句）。
UPDATE catalog_products SET
  name = ?,
  product_group_id = ?,
  service_type_code = ?,
  product_type = ?,
  console_template = ?,
  purchase_template_key = ?,
  custom_display_name = ?,
  remark = ?,
  pricing = ?,
  setup_fee_cents = ?,
  config_options = ?,
  purchase_requires = ?,
  stock = ?,
  status = ?,
  sort_order = ?,
  auto_setup = ?
WHERE id = ?;

-- name: SoftDeleteProduct :execresult
-- 软删。`deleted_at IS NULL` 条件让重复删除变成 0 行受影响（上层据此报 409），
-- 而不是把删除时间改成「最后一次点删除的时刻」。
UPDATE catalog_products
SET deleted_at = ?
WHERE id = ? AND deleted_at IS NULL;

-- name: RestoreProduct :execresult
-- 恢复软删。`deleted_at IS NOT NULL` 条件让「恢复未删除商品」变成 0 行受影响。
UPDATE catalog_products
SET deleted_at = NULL
WHERE id = ? AND deleted_at IS NOT NULL;

-- ─────────────────────────────────────────────────────────────
-- 发布包快照（C-CAT-007：不可变，只追加）
-- ─────────────────────────────────────────────────────────────

-- name: MaxProductReleaseVersion :one
-- 商品维度的下一个版本号。**必须**用单语句取（而不是先 SELECT 再 +1）：
-- 两次并发保存若各自读到同一个 max，会撞 uk_product_version 让其中一次失败。
-- 行锁（GetProductForUpdate）已把同一商品的写串行化，本表达式是第二道保险。
--
-- CAST 成 SIGNED：裸 `COALESCE(MAX(version), 0)` 会被 sqlc 推导成 `interface{}`
-- （version 是 INT UNSIGNED，COALESCE 的类型推断在 sqlc 的 MySQL 引擎里不稳定），
-- 那样调用方每次都要做一次类型断言，而断言失败会把版本号静默当成 0。
SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version
FROM catalog_product_releases
WHERE product_id = ?;

-- name: InsertProductRelease :execresult
-- 写入一条不可变发布包。status 恒为 'published'（地基期「保存即发布」，
-- 审批流接入后改为 draft + 审批，届时调用方传别的状态）。
INSERT INTO catalog_product_releases (
  product_id, version, manifest_json, checksum, status,
  requested_by, approved_by, published_at, reason
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: SupersedePublishedReleases :execresult
-- 把同一商品下除新版本外的全部 published 置为 superseded 并记录替代者。
-- **不删除**历史行：回滚与审计都依赖完整版本链。
UPDATE catalog_product_releases
SET status = 'superseded',
    superseded_by = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE product_id = ? AND id <> ? AND status = 'published';

-- name: SetProductActiveRelease :execresult
-- 切换读路径真源（catalog_products.active_release_id 是唯一真源，
-- 不要改成「取最新 published」——灰度/回滚后最新 published 未必生效）。
UPDATE catalog_products
SET active_release_id = ?
WHERE id = ?;
