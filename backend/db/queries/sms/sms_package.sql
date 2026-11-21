-- sms 域：资源包 / 资源包流水 / 资源包货架 查询（只读）
--
-- # 对应端点与 Go 实现
--
--   GET /api/v1/client/sms/packages                       → ListResourcePacksByUser
--                                                         + CountResourcePacksByUser
--   GET /api/v1/client/sms/packages/{id}/transactions     → GetResourcePackOwned
--                                                         + ListPackTransactions
--                                                         + CountPackTransactions
--   GET /api/v1/client/sms/packages/catalog               → ListSmsPackageSkusOnSale
--
-- 实现：`cmd/adapter/sms_package.go`（`SmsPackageRepo` → `sms.ResourcePackRepository`）。
-- 该适配器当前**手写 SQL**（与 `cmd/adapter/content.go`、`billing_admin_extra.go`
-- 同一先例）：本批硬约束不允许执行 `sqlc generate`，而适配器若引用尚未生成的
-- 函数会直接编译失败。本文件登记语句供协调者统一生成；生成后适配器可逐条迁到
-- 生成函数，迁移时**列集与参数顺序不得变化**。
--
-- # 口径（与 000019_sms.up.sql 的注释一致）
--
-- 1. **条数不是金额**：total_count / used_count / remaining_count / delta_count /
--    count_after 全是整数「条数」，与 finance 域的 *_cents 是两套量纲，
--    禁止在 SQL 里做任何相加或换算。
-- 2. 本域唯二的金额列是 `sms_resource_packs.unit_price_cents`（购买折算单价）
--    与 `sms_package_skus.price_cents`（售价），一律整数分。
--    **unit_price_cents 绝不出现在对会员端的查询列集里**——它能反推平台毛利。
-- 3. 可用性以 `expires_at` 为准，**不看 status**（FEFO，契约
--    clientListSmsPackages 的描述明写「可用性以过期时间为准，不看状态」）。
--    因此列表与计数都**不过滤 status、不过滤 remaining_count**：
--    条数为 0 的包是用户的历史资产，隐藏它会让用户无法解释「买过的包去哪了」。
-- 4. 所有租户侧查询都带 `user_id = ?`（越权行在 SQL 层就不可见，
--    handler 统一映射 404，不泄露主键存在性）。
-- 5. 本域 13 张表**均无 deleted_at**（迁移头部原则 5），不要加软删条件。
--
-- # 关于 sqlc.arg
--
-- 需要按「可选」出现的过滤条件用 `sqlc.arg(...)` 命名参数（同一参数在
-- WHERE 出现两次时只生成一个字段）。本文件的过滤条件都是必填，故用裸 `?`；
-- 仅 `GetResourcePackOwned` 的 (user_id, id) 同时出现在两条查询里，各写各的。

-- ─────────────────────────────────────────────────────────────
-- 资源包列表（会员端）
-- ─────────────────────────────────────────────────────────────

-- 会员资源包分页。
--
-- 排序口径（契约要求「可用性以过期时间」）：
--   1. 未过期的排在过期之前 —— `expires_at > ?` 是 CASE 判据，**不是** WHERE；
--      过期包仍在结果里，只是排在后面；
--   2. 同组内按 expires_at 升序（先到期先用，FEFO 的展示顺序）；
--   3. id 兜底：expires_at 可重复，只按它分页会漏行/重行。
--
-- `LIMIT ? OFFSET ?` 参数化；总数由 CountResourcePacksByUser 单独出，
-- 两者 WHERE 必须逐字一致（本查询的 WHERE 只有 user_id，计数同理）。
-- name: ListResourcePacksByUser :many
SELECT id, user_id, package_no, sku_id, source, name_snapshot,
       total_count, used_count, remaining_count,
       status, effective_at, expires_at, created_at
FROM sms_resource_packs
WHERE user_id = ?
ORDER BY CASE WHEN expires_at > ? THEN 0 ELSE 1 END,
         expires_at,
         id
LIMIT ? OFFSET ?;

-- 与 ListResourcePacksByUser 严格同 WHERE（只有 user_id），
-- 两处条件必须同步修改，否则分页末页会出现空页/多页。
-- name: CountResourcePacksByUser :one
SELECT COUNT(*)
FROM sms_resource_packs
WHERE user_id = ?;

-- 单包归属校验：不属于该租户与不存在返回同一个空结果（调用方统一 404）。
--
-- 列集包含 member 端展示所需字段；**刻意不含 unit_price_cents**
-- （成本口径，见文件头第 2 条）。
-- name: GetResourcePackOwned :one
SELECT id, user_id, package_no, sku_id, source, name_snapshot,
       total_count, used_count, remaining_count,
       status, effective_at, expires_at, created_at
FROM sms_resource_packs
WHERE id = ? AND user_id = ?;

-- ─────────────────────────────────────────────────────────────
-- 资源包流水（只增，会员端）
-- ─────────────────────────────────────────────────────────────

-- 单包流水分页，按主键倒序（流水只增，id 序即时间序且无时钟回拨风险）。
--
-- **也带 user_id**：即使 handler 已用 GetResourcePackOwned 校验过归属，
-- SQL 也不依赖「调用方记得先校验」这一约定——漏校验时最坏是多查一行，
-- 而不是把他人流水下发出去。
--
-- `message_id` 对非发送类流水为 NULL，Go 侧扫进 sql.NullInt64。
-- name: ListPackTransactions :many
SELECT id, pack_id, user_id, type, delta_count, count_after,
       message_id, created_at
FROM sms_pack_transactions
WHERE pack_id = ? AND user_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- 与 ListPackTransactions 严格同 WHERE。
-- name: CountPackTransactions :one
SELECT COUNT(*)
FROM sms_pack_transactions
WHERE pack_id = ? AND user_id = ?;

-- ─────────────────────────────────────────────────────────────
-- 资源包货架（会员端可售规格）
-- ─────────────────────────────────────────────────────────────

-- 上架规格全量（货架规模是个位数到几十，不分页）。
--
-- 只出 `status = 1`（上架）；排序 (sort_order, id) 命中 idx_status_sort，
-- id 兜底保证顺序稳定。
-- **不查** description / created_at / updated_at：契约的 SmsPackageSku
-- 只有 id/name/messages/price_cents/validity_days/enabled 六个字段。
-- `count` 是 MySQL 关键字，用反引号；Go 侧字段名是 Messages。
-- name: ListSmsPackageSkusOnSale :many
SELECT id, code, name, `count`, valid_days, price_cents, status, sort_order
FROM sms_package_skus
WHERE status = 1
ORDER BY sort_order, id;
