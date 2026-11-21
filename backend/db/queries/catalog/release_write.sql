-- catalog 域：发布包写路径（创建草稿 / 发布 / 回滚）
--
-- # 对应端点
--
--   POST /api/v1/admin/product_releases              → adminCreateProductRelease
--   POST /api/v1/admin/product_releases/{id}/publish → adminPublishProductRelease
--   POST /api/v1/admin/product_releases/{id}/rollback → adminRollbackProductRelease
--
-- # 对应 Go 实现
--
-- `cmd/adapter/catalog_release_write.go`（`CatalogReleaseWriteRepo`）。该文件目前
-- **手写 SQL**（与 `catalog_write.go` / `catalog_admin_extra.go` 同一先例：本批
-- 硬约束不允许执行 `sqlc generate`，适配器引用未生成的函数会直接编译失败）。
-- 本文件登记语句供协调者统一生成；生成后适配器可逐条迁到生成函数，
-- 迁移时**列集与参数顺序不得变化**。
--
-- # 不变量（每条语句下面的注释逐条对应）
--
--   · **不可变**：本文件没有任何改 manifest_json / checksum 的 UPDATE。
--     允许的写只有状态推进（→ published、→ superseded）与指针切换；
--   · **一个商品最多一个 published**：发布/回滚必须在同一事务里
--     「标其它 published 为 superseded → 标目标为 published →
--     切 products.active_release_id」。少做一步，读路径
--     `ReleaseService.GetCurrent` 就会报「多个当前发布包」（500）——
--     那是它刻意的行为（把半完成的发布暴露出来，而不是随机挑一个）；
--   · **版本号商品维度递增**：取 `MAX(version)+1` 必须在持有商品行锁
--     （LockProductForRelease）之后，否则并发两次创建会撞 uk_product_version；
--   · 金额键不在这里出现：manifest_json 是调用方提交的原文，本域不解析；
--   · 跨域写：`marketing_release_rollouts` 与 `marketing_release_events`
--     属 marketing 域，但发布/回滚与它们**必须同事务**（灰度规则与事件账本
--     落空会让「已发布」的版本没有可解释的灰度与举证）。因此由
--     `cmd/adapter` 在同一事务内直接写这两张表，不在运行时跨域调用。

-- ─────────────────────────────────────────────────────────────
-- 创建草稿
-- ─────────────────────────────────────────────────────────────

-- name: LockProductForRelease :one
-- 发布包写路径的商品行锁读。**含已软删**：软删商品不得再生成发布包
-- （它已从售卖与站点路径消失，新版本没有任何读路径会用到）。
-- 只取三列：`id` 用于确认命中、`deleted_at` 用于拒绝、`active_release_id`
-- 用于判定「目标已是当前版本」与生成事件的 before 快照。商品名不取——
-- 发布事件的身份由 product_id 承担，商品改名不应让历史事件看起来像另一件商品。
-- 调用方注意：无行返回 sql.ErrNoRows → 404/422；`deleted_at` 非 NULL → 拒绝。
-- 必须在事务内调用，否则锁立即释放，版本号自增失去串行化保证。
SELECT id, deleted_at, active_release_id
FROM catalog_products
WHERE id = ?
FOR UPDATE;

-- 版本号查询**不在此重复登记**：`product_write.sql` 的
-- `MaxProductReleaseVersion` 就是同一条语句（同一张表、同一个 WHERE）。
-- 两个名字对应同一语义会让「改一处忘另一处」成为必然；适配器
-- `catalog_release_write.go` 复用它登记的那条 SQL 形状即可。

-- name: InsertDraftProductRelease :execresult
-- 追加一条草稿发布包。status 恒为 'draft'：契约把「创建」与「发布」分成
-- 两个端点，创建阶段不得直接生效（否则「编辑与发布分权」形同虚设）。
-- requested_by 是提交人（identity 域 admin_users.id，跨域只存 ID）。
-- published_at 留 NULL：草稿尚未生效，写入时间会让「何时上线」无从判断。
INSERT INTO catalog_product_releases (
  product_id, version, manifest_json, checksum, status,
  requested_by, approved_by, published_at, reason
) VALUES (?, ?, ?, ?, 'draft', ?, NULL, NULL, ?);

-- name: GetProductReleaseByID :one
-- 按 ID 读完整发布包行（回读 / 发布 / 回滚共用）。
-- 调用方注意：无行返回 sql.ErrNoRows → 404。
SELECT id, product_id, version, manifest_json, checksum, status,
       requested_by, approved_by, publish_at, published_at,
       superseded_by, reason, created_at, updated_at
FROM catalog_product_releases
WHERE id = ?;

-- name: LockProductReleaseByID :one
-- 发布 / 回滚的行锁读：同一发布包并发「发布 + 回滚」时，后到者必须看到
-- 先到者已提交的状态，才能正确判定 `ErrReleaseAlreadyCurrent`。
-- 列集与 GetProductReleaseByID 完全一致（复用同一扫描函数）。
SELECT id, product_id, version, manifest_json, checksum, status,
       requested_by, approved_by, publish_at, published_at,
       superseded_by, reason, created_at, updated_at
FROM catalog_product_releases
WHERE id = ?
FOR UPDATE;

-- name: MarkProductReleasePublished :execresult
-- 状态推进：目标版本 → published，写实际生效时间，并**清空 superseded_by**。
--
-- 为什么必须清空 superseded_by：回滚的目标通常是一个 previously superseded
-- 的版本，它的 superseded_by 还指着「当时替换它的那一版」。回滚后这一版
-- 重新生效，若不清空，版本链里会出现「11 被 17 替代」与「17 被 11 替代」
-- 并存的环——审计与「上一版是谁」的推导都会失效。
--
-- `WHERE id = ?` 不带状态条件：状态判定在 Go 侧（CanPublish）已完成，
-- 且行锁已持有；在 SQL 里再写一份状态白名单会让两处判定漂移。
UPDATE catalog_product_releases
SET status = 'published',
    published_at = ?,
    superseded_by = NULL,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ?;

-- name: SupersedeOtherPublishedReleases :execresult
-- 把同一商品下除目标外的全部 published 标 superseded 并记录替代者。
-- **不删除**历史行：回滚与审计都依赖完整版本链。
-- 参数顺序：superseded_by、product_id、目标 id。
UPDATE catalog_product_releases
SET status = 'superseded',
    superseded_by = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE product_id = ? AND id <> ? AND status = 'published';

-- ─────────────────────────────────────────────────────────────
-- 回滚
-- ─────────────────────────────────────────────────────────────

-- name: RecordProductReleaseRollbackReason :execresult
-- 回滚时把原因写进目标版本（**只动 reason 列**）。
--
-- 为什么可以改 reason：它是「最近一次操作的说明」，不是发布内容。
-- manifest_json / checksum / version 一律不动——那三项才是不可变的部分。
--
-- 为什么是覆盖而不是 CONCAT 追加：列宽只有 255，域层已把本次原因限制在
-- 255 字符内；再追加历史原因必然溢出，而溢出会以 1406 让整个回滚事务失败
-- （表现为「回滚偶尔失败」）。历史原因并不会丢——每次回滚都往
-- marketing_release_events 追加一条 rolled_back 事件，事件里的 reason
-- 与 before/after 才是完整的举证链。
UPDATE catalog_product_releases
SET reason = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 灰度（marketing 域表，跨域同事务写）
-- ─────────────────────────────────────────────────────────────

-- name: DeleteReleaseRollouts :exec
-- 同一发布包同时只保留一条启用规则：多条百分比规则叠加会让「命中率」
-- 变成无法解释的复合概率。发布/回滚时整体替换（先删后插）。
DELETE FROM marketing_release_rollouts WHERE release_id = ?;

-- name: InsertReleaseRollout :execresult
-- 插入一条灰度规则。
-- scope_type ∈ all/user/segment/percent（表 CHECK 约束）；
-- scope_value 是 JSON：user 存用户 ID 数组，all 存 NULL；
-- percentage 列 NOT NULL DEFAULT 100，all/user 由 Go 侧显式写 100。
INSERT INTO marketing_release_rollouts (
  release_id, scope_type, scope_value, percentage, is_enabled
) VALUES (?, ?, ?, ?, 1);

-- ─────────────────────────────────────────────────────────────
-- 发布事件账本（marketing 域表，跨域同事务写）
-- ─────────────────────────────────────────────────────────────

-- name: InsertReleaseEvent :execresult
-- 追加一条发布事件。append-only：本文件不提供它的 UPDATE / DELETE。
-- checksum 覆盖 before/after 全量载荷（见 Go 侧 ComputeReleaseEventChecksum），
-- 用于事后证明「这条事件记录的是什么，没有被改过」。
INSERT INTO marketing_release_events (
  release_id, product_id, event, actor_id, actor_name,
  before_json, after_json, checksum, reason, trace_id, occurred_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetAdminIdentityForReleaseEvent :one
-- 发布事件里的 `actor_name` 是**名称快照**：即使管理员后来改名或离职，
-- 账本仍要显示当时的操作人叫什么。此查询只用于写事件前取当前昵称。
--
-- 为什么拆成两列而不是 `COALESCE(NULLIF(nickname,''), username)`：
-- sqlc 的 MySQL 引擎对 COALESCE 的类型推断不稳定（同一问题在
-- `MaxProductReleaseVersion` 的注释里已记录），推导成 interface{} 后
-- 调用方每次都要类型断言，而断言失败会把显示名静默当成空串。
-- 两列都是明确的 VARCHAR 列，生成物一定是 (string, sql.NullString)。
-- 调用方注意：无行返回 sql.ErrNoRows → 用空串（不阻断操作）。
SELECT username, nickname
FROM identity_admin_users
WHERE id = ?;
