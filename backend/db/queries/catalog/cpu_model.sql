-- catalog 域：CPU 型号目录（迁移 000044 的 `catalog_cpu_models`）
--
-- # 对应端点
--
--   GET    /api/v1/admin/cpu_models       → adminListCpuModels
--   POST   /api/v1/admin/cpu_models       → adminCreateCpuModel
--   PATCH  /api/v1/admin/cpu_models/{id}  → adminUpdateCpuModel
--   DELETE /api/v1/admin/cpu_models/{id}  → adminDeleteCpuModel
--
-- # 对应 Go 实现
--
-- `cmd/adapter/catalog_cpu_model.go`（`CatalogCpuModelRepo`）。该文件目前
-- **手写 SQL**（与 `catalog_admin_extra.go` / `catalog_write.go` /
-- `catalog_group_write.go` 同一先例）：本批硬约束不允许执行 `sqlc generate`，
-- 而适配器若引用尚未生成的函数会直接编译失败。本文件登记语句供协调者统一
-- 生成；生成后适配器可按 `TODO(sqlc)` 逐条迁到生成函数，迁移时**列集与
-- 参数顺序不得变化**。
--
-- # 列集与顺序（生成后不得改动）
--
--   id, code, vendor, model_name, cores, threads,
--   base_clock_mhz, boost_clock_mhz, is_enabled, sort_order, remark,
--   created_at, updated_at
--
-- 与 `db/gen/models.go` 的 `CatalogCpuModel` 字段顺序一致：扫描目标漂移
-- （`cores` 被读进 `threads`）不会报错，只会让所有型号的核数悄悄错位。
--
-- # 不变量
--
--   · **列表不分页**：型号目录是配置型小表，spec 的该端点也无分页参数；
--     ORDER BY (sort_order, id) 是管理端展示顺序的唯一口径；
--   · 列表**不过滤 is_enabled**：管理端要能看到已下架型号并重新启用
--     （与 `ListProductTypesForAdmin` 同一口径）；
--   · `code` 撞 `uk_code` 走 1062 → 适配器翻译成 `ErrCpuModelCodeConflict`
--     （409），**不得**透出驱动原文（原文含 `Duplicate entry '...'`）；
--   · UPDATE 的跨字段不变量 `threads >= cores` 必须在**持有行锁之后**用
--     合并后的值判定（只改 cores 也可能违反），因此写路径先 `LockCpuModel`；
--   · 删除前置：型号可能被商品 `config_options` 引用（JSON 内的选项子项
--     `value` 存 code）。旧库没有这张表也没有"型号引用"外键，因此用
--     `JSON_SEARCH` 在**同一事务**内扫描 `catalog_products.config_options`；
--     命中即 409，不做级联清理（打断在售商品的配置项是资损级动作）。
--     `JSON_SEARCH` 的 `one_or_all` 用 `'all'` 只为拿到全部命中做计数，
--     判定只关心「非 NULL」。

-- ─────────────────────────────────────────────────────────────
-- 读取
-- ─────────────────────────────────────────────────────────────

-- name: ListCpuModels :many
SELECT id, code, vendor, model_name, cores, threads,
       base_clock_mhz, boost_clock_mhz, is_enabled, sort_order, remark,
       created_at, updated_at
FROM catalog_cpu_models
ORDER BY sort_order, id;

-- name: GetCpuModel :one
SELECT id, code, vendor, model_name, cores, threads,
       base_clock_mhz, boost_clock_mhz, is_enabled, sort_order, remark,
       created_at, updated_at
FROM catalog_cpu_models
WHERE id = ?;

-- name: LockCpuModel :one
-- 写前置：确认存在并持有行锁。调用方必须在事务内调用，否则锁立即释放，
-- 合并校验（threads >= cores）与唯一键检查都会失去串行化保证。
SELECT id, code, vendor, model_name, cores, threads,
       base_clock_mhz, boost_clock_mhz, is_enabled, sort_order, remark,
       created_at, updated_at
FROM catalog_cpu_models
WHERE id = ?
FOR UPDATE;

-- ─────────────────────────────────────────────────────────────
-- 写入
-- ─────────────────────────────────────────────────────────────

-- name: InsertCpuModel :execresult
INSERT INTO catalog_cpu_models (
  code, vendor, model_name, cores, threads,
  base_clock_mhz, boost_clock_mhz, is_enabled, sort_order, remark
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateCpuModel :exec
-- 全字段覆盖而不是逐字段 SET：调用方（适配器）已在行锁内合并出完整的新行，
-- 逐字段拼接会让「这次改了哪几列」成为第二个真源，与合并逻辑必然漂移。
UPDATE catalog_cpu_models SET
  code = ?,
  vendor = ?,
  model_name = ?,
  cores = ?,
  threads = ?,
  base_clock_mhz = ?,
  boost_clock_mhz = ?,
  is_enabled = ?,
  sort_order = ?,
  remark = ?
WHERE id = ?;

-- name: DeleteCpuModel :exec
DELETE FROM catalog_cpu_models WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 引用检查（删除前置）
-- ─────────────────────────────────────────────────────────────

-- name: ListProductsWithConfigOptions :many
-- 取出全部「有配置项」的商品原文，供删除前置的引用检查在 Go 里精确遍历。
--
-- **为什么不用 JSON_SEARCH 直接在 SQL 里判**：`JSON_SEARCH` 的
-- `search_str` 是 LIKE 语义，`_` 与 `%` 是通配符。型号 code 允许 `_`
-- （如 `epyc_9654`），搜它会把 `epycX9654` 也算命中 → 没引用的型号被判成
-- 「被引用」，删除被无理由拒绝。我们要的是字符串**精确相等**，这是
-- `JSON_SEARCH` 表达不了的语义。
-- 因此 SQL 只负责「把候选行取回来」，精确比较（任意字符串值 == code 或
-- == 十进制 id）在 `cmd/adapter/catalog_cpu_model.go` 的
-- `jsonReferencesValue` 里做。
--
-- 只取两列：`id` 用于错误信息指认商品，`config_options` 是待比较的原文。
-- 已软删商品也包含：恢复后引用依旧生效，漏计会让删除在恢复后变悬空。
SELECT id, config_options
FROM catalog_products
WHERE config_options IS NOT NULL;
