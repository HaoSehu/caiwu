-- catalog 域：商品 / 分组 / 产品类型 / 发布包 / 服务实例 / 上游绑定 查询（只读）
--
-- 不变量与前提（见 000011_catalog.up.sql 与 docs/API-DESIGN.md）：
--   C-CAT-007 发布包是不可变配置快照：本文件只读 catalog_product_releases，
--             不提供任何 UPDATE / DELETE，发布/回滚走 append-only 事件路径。
--   C-CAT-019 商品详情的多级分组路径由调用方用三条分组查询自行拼接，
--             不在 SQL 里做跨三级 JOIN（分组行数 6/15/25，拼接成本可忽略）。
--   金额列 setup_fee_cents / amount_cents 一律整数分，直接透传，禁止在此做任何换算。
--   时间列 DATETIME(3) 由驱动按 UTC 解析，SQL 里不做时区转换。
--
-- 软删约定：catalog 域只有 catalog_products 有 deleted_at（迁移头部设计原则 4），
--   故所有商品读路径都带 `deleted_at IS NULL`：历史订单/账单引用的是商品快照，
--   已删商品不得从查询里「复活」。管理员恢复/强制删除需要能看到已删行，
--   属另一组带 `deleted_at IS NOT NULL` 的查询，不在本文件范围内。
--   catalog_services 无软删（交易四表之一），不要给它加 deleted_at 条件。
--
-- 分页统一用 `LIMIT ? OFFSET ?`，总数由配套的 Count* 查询单独出，不用 SQL_CALC_FOUND_ROWS。

-- 商品详情：管理端/站点都要能打开下架商品（status=0）的详情，历史订单入口
-- 也指向它，所以**不过滤 status**；但必须过滤 deleted_at（见文件头软删约定）。
-- 调用方注意：无行时返回 sql.ErrNoRows，须转成 404，不能当成「商品不存在」的 500。
-- name: GetProductByID :one
SELECT id, name, product_group_id, service_type_code, product_type,
       console_template, purchase_template_key, active_release_id,
       custom_display_name, remark, pricing, setup_fee_cents,
       config_options, purchase_requires, stock, status, sort_order,
       auto_setup, created_at, updated_at
FROM catalog_products
WHERE id = ? AND deleted_at IS NULL;

-- 站点商品列表：只出上架（status=1）且未软删的商品。
-- 排序 (sort_order, id) 命中 idx_group_status_sort 的后缀，id 兜底保证分页稳定
-- （sort_order 可重复，只按 sort_order 分页会漏行/重行）。
-- 调用方注意：本查询不带分组过滤，分组维度请用 product_group_id 由调用方拼
-- 或走分组树查询；总数用 CountProductsOnSale。
-- name: ListProductsOnSale :many
SELECT id, name, custom_display_name, product_group_id, product_type,
       purchase_template_key, console_template, pricing, setup_fee_cents,
       stock, sort_order, active_release_id, created_at
FROM catalog_products
WHERE status = 1 AND deleted_at IS NULL
ORDER BY sort_order, id
LIMIT ? OFFSET ?;

-- 与 ListProductsOnSale 严格同条件（status=1 AND deleted_at IS NULL）的计数，
-- 两处条件必须同步修改，否则分页末页会出现空页/多页。
-- name: CountProductsOnSale :one
SELECT COUNT(*)
FROM catalog_products
WHERE status = 1 AND deleted_at IS NULL;

-- 按 product_type 取商品（分类视图）。
-- 故意**不过滤 status**：管理员按类型批量调整分类时需要看到下架商品。
-- 调用方注意：站点侧若只展示上架商品，不要复用本查询——请用 ListProductsOnSale，
-- 或按 product_type 走站点专用查询（当前批次未提供，避免两套分页条件漂移）。
-- name: ListProductsByType :many
SELECT id, name, custom_display_name, product_group_id, product_type,
       purchase_template_key, console_template, pricing, setup_fee_cents,
       stock, status, sort_order, active_release_id, created_at
FROM catalog_products
WHERE product_type = ? AND deleted_at IS NULL
ORDER BY sort_order, id
LIMIT ? OFFSET ?;

-- 产品类型详情。类型是能力契约（purchase_template_key / console_template_key /
-- capabilities_json 决定前端渲染与开通方式），调用方不要只取 code/label。
-- name: GetProductTypeByID :one
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at
FROM catalog_product_types
WHERE id = ?;

-- 全部产品类型（含 is_enabled=0 的停用项），按 sort_order, id 排序。
-- 不分页：全表仅个位数行。站点侧如需只展示启用类型，由调用方按 is_enabled 过滤即可，
-- 不要为此在 SQL 里再加条件，否则管理端要再复制一份查询。
-- name: ListProductTypes :many
SELECT id, code, label, icon, purchase_template_key, console_template_key,
       capabilities_json, billing_mode, fulfillment_mode, plugin_driven,
       sort_order, is_enabled, created_at, updated_at
FROM catalog_product_types
ORDER BY sort_order, id;

-- ── 三级分组树 ────────────────────────────────────────────────
-- 三张分组表的列结构不同（一级有 code / product_type / icon / banner_image /
-- is_system，二三级没有），用 UNION 拼会把缺失列伪造成 NULL，调用方无法区分
-- 「没有这一列」和「这一列为空」；因此拆成三条查询，由调用方按 parent 拼树。
-- 三张表都没有 deleted_at，不要加软删条件；全部行数 6/15/25，故不分页。

-- 一级分组全量（树根）。code 是用户端「已开通产品」的分组键（P0 R-15/R-16），
-- 调用方不得用 product_type 替代 code 做分组。
-- name: ListFirstProductGroups :many
SELECT id, code, product_type, name, slug, description, icon, banner_image,
       sort_order, is_visible, is_system, created_at, updated_at
FROM catalog_first_product_groups
ORDER BY sort_order, id;

-- 二级分组：按一级分组取子节点。
-- 调用方注意：first_product_group_id 必须来自同一棵树，缺失时返回空切片（不是错误）。
-- name: ListSecondProductGroups :many
SELECT id, first_product_group_id, name, slug, description, banner_image,
       sort_order, is_visible, created_at, updated_at
FROM catalog_second_product_groups
WHERE first_product_group_id = ?
ORDER BY sort_order, id;

-- 三级分组：按二级分组取子节点。catalog_products.product_group_id 指向的正是这一层，
-- 因此「分组下商品」需要先用本查询拿到三级 id 列表，再查商品。
-- name: ListThirdProductGroups :many
SELECT id, second_product_group_id, name, slug, description,
       sort_order, is_visible, created_at, updated_at
FROM catalog_third_product_groups
WHERE second_product_group_id = ?
ORDER BY sort_order, id;

-- ── 发布包（只读；C-CAT-007 不可变快照）────────────────────────

-- 商品当前生效的发布包：以 catalog_products.active_release_id 为唯一真源
-- （迁移注释：读路径以它为准），**不要**改成「取最新 published」——灰度/回滚后
-- 最新 published 未必是生效版本。
-- 调用方注意：active_release_id 为 NULL（未发布过）时返回 sql.ErrNoRows，
-- 这是正常状态，须按「无生效版本」处理而不是 404/500。
-- name: GetProductReleaseCurrent :one
SELECT r.id, r.product_id, r.version, r.manifest_json, r.checksum, r.status,
       r.requested_by, r.approved_by, r.publish_at, r.published_at,
       r.superseded_by, r.reason, r.created_at, r.updated_at
FROM catalog_product_releases r
JOIN catalog_products p ON p.active_release_id = r.id
WHERE p.id = ? AND p.deleted_at IS NULL;

-- 商品的全部发布包（含 draft/offline/superseded，审计与回滚需要看到历史）。
-- 按 version 倒序；version 在商品维度唯一（uk_product_version），分页稳定。
-- 调用方注意：manifest_json 内的金额键是整数分，读取时不得产生小数。
-- name: ListProductReleases :many
SELECT id, product_id, version, manifest_json, checksum, status,
       requested_by, approved_by, publish_at, published_at,
       superseded_by, reason, created_at, updated_at
FROM catalog_product_releases
WHERE product_id = ?
ORDER BY version DESC
LIMIT ? OFFSET ?;

-- ── 服务实例（无软删）──────────────────────────────────────────

-- 服务详情（控制台/工单定位用）。
-- 调用方注意：provision_data 内含 connection_secret 密文，
-- 只能由下游按白名单字段投影后再出参，禁止整块回显给前端。
-- name: GetServiceByID :one
SELECT id, user_id, product_id, order_id, invoice_id, name, domain,
       billing_cycle, amount_cents, locked_pricing, renew_coupon_id,
       renew_coupon_snapshot, status, provision_data, expires_at,
       auto_renew, suspended_reason, created_at, updated_at, remark,
       operator, trace_id, provision_lease_token, provision_lease_until,
       provision_attempts
FROM catalog_services
WHERE id = ?;

-- 用户的服务列表（控制台首屏），按主键倒序（新开通在前）。
-- 不选 provision_data / locked_pricing 等大 JSON，列表页不需要。
-- 分页用 LIMIT/OFFSET，总数由 CountServicesByUser 单独查。
-- name: ListServicesByUser :many
SELECT id, user_id, product_id, name, domain, billing_cycle, amount_cents,
       status, expires_at, auto_renew, suspended_reason, created_at
FROM catalog_services
WHERE user_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- 与 ListServicesByUser 同条件的计数；两处条件必须同步改。
-- name: CountServicesByUser :one
SELECT COUNT(*)
FROM catalog_services
WHERE user_id = ?;

-- 控制台服务列表（带筛选）。
--
-- 与 ListServicesByUser 的关系：那条是「无筛选」的最简路径，被开放 API 复用；
-- 本条件更全，只服务控制台。**两条的 WHERE 不要互相引用**，各改各的。
--
-- 筛选语义：
--   - keyword：服务名或域名包含匹配（大小写不敏感靠 collation，见下）
--   - status：精确状态（0..4）
--   - status_scope=active   → status=1
--   - status_scope=expiring → status=1 且 expires_at 落在 [now, before)
--   - status_scope=expired  → status=1 且 expires_at < now
--   - auto_renew：精确匹配 0/1
--
-- keyword 用 `LIKE CONCAT('%', ?, '%')`：空串时退化成 `LIKE '%%'`（匹配全部），
-- 调用方无需为「无关键词」另写一条 SQL。collation 是 utf8mb4_unicode_ci，
-- 天然大小写不敏感（见 000011 的建表）。
-- name: ListServicesByUserFiltered :many
SELECT id, user_id, product_id, name, domain, billing_cycle, amount_cents,
       status, expires_at, auto_renew, suspended_reason, created_at
FROM catalog_services
WHERE user_id = sqlc.arg('user_id')
  AND (sqlc.arg('keyword') = '' OR name LIKE CONCAT('%', sqlc.arg('keyword'), '%')
       OR domain LIKE CONCAT('%', sqlc.arg('keyword'), '%'))
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.arg('has_scope') = 0
       OR (sqlc.arg('scope') = 'active' AND status = 1)
       OR (sqlc.arg('scope') = 'expiring' AND status = 1
           AND expires_at IS NOT NULL
           AND expires_at >= sqlc.arg('now')
           AND expires_at < sqlc.arg('before'))
       OR (sqlc.arg('scope') = 'expired' AND status = 1
           AND expires_at IS NOT NULL
           AND expires_at < sqlc.arg('now')))
  AND (sqlc.narg('auto_renew') IS NULL OR auto_renew = sqlc.narg('auto_renew'))
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- 与上面**逐字同条件**的计数（只是没有 LIMIT/OFFSET）。
-- name: CountServicesByUserFiltered :one
SELECT COUNT(*)
FROM catalog_services
WHERE user_id = sqlc.arg('user_id')
  AND (sqlc.arg('keyword') = '' OR name LIKE CONCAT('%', sqlc.arg('keyword'), '%')
       OR domain LIKE CONCAT('%', sqlc.arg('keyword'), '%'))
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.arg('has_scope') = 0
       OR (sqlc.arg('scope') = 'active' AND status = 1)
       OR (sqlc.arg('scope') = 'expiring' AND status = 1
           AND expires_at IS NOT NULL
           AND expires_at >= sqlc.arg('now')
           AND expires_at < sqlc.arg('before'))
       OR (sqlc.arg('scope') = 'expired' AND status = 1
           AND expires_at IS NOT NULL
           AND expires_at < sqlc.arg('now')))
  AND (sqlc.narg('auto_renew') IS NULL OR auto_renew = sqlc.narg('auto_renew'));

-- 到期提醒扫描：半开区间 [window_from, window_to)，按到期时间升序。
-- 排除已终止（status=3 已删除）；同时排除 0 开通中与 4 异常：
-- 前者到期时间尚未生效，后者走运维告警而不是续费通知。
-- 参数是 DATETIME(3) 字面量（UTC），调用方不要传带时区的字符串。
-- 调用方注意：本查询跨用户，供调度器批量出提醒，禁止直接暴露给 C 端接口。
-- name: ListExpiringServices :many
-- 到期时间落在 [from, to) 区间内的服务（续费提醒窗口）。
-- **两端口必须分别传参**：传同一个值会让区间恒空（CAT-SERVICE-EXPIRING-EMPTY-WINDOW）。
SELECT id, user_id, product_id, name, billing_cycle, amount_cents,
       status, expires_at, auto_renew
FROM catalog_services
WHERE status IN (1, 2)
  AND expires_at IS NOT NULL
  AND expires_at >= sqlc.arg('from_at')
  AND expires_at < sqlc.arg('to_at')
ORDER BY expires_at, id
LIMIT ? OFFSET ?;

-- ── 商品上游绑定 ───────────────────────────────────────────────

-- 取商品的「主」上游绑定（status=1 中 id 最小的一条）。
-- 注意 uk_product_binding_upstream 是三元组 (product_id, supplier_plugin_binding_id,
-- upstream_product_id)，一个商品可以绑多个上游商品，所以本查询必须带 LIMIT 1，
-- 否则 :one 会在多绑定商品上抛错。需要全部绑定时用 ListUpstreamBindingsByProduct。
-- 调用方注意：provision_policy_json 可能含上游凭据引用，不得透传给前端。
-- name: GetUpstreamBindingByProduct :one
SELECT id, product_id, supplier_plugin_binding_id, plugin_id, provider_key,
       upstream_product_id, upstream_product_snapshot_json, option_schema_json,
       provision_policy_json, auto_setup, status, last_synced_at,
       last_sync_error, created_at, updated_at
FROM catalog_product_upstream_bindings
WHERE product_id = ? AND status = 1
ORDER BY id
LIMIT 1;

-- 商品的全部上游绑定（含已停用 status<>1，同步排查需要看到失败/停用的绑定）。
-- 调用方注意：supplier_plugin_binding_id / plugin_id 属跨域 ID，只存不建 FK，
-- 取详情必须走上游域接口，不得在本域 JOIN。
-- name: ListUpstreamBindingsByProduct :many
SELECT id, product_id, supplier_plugin_binding_id, plugin_id, provider_key,
       upstream_product_id, upstream_product_snapshot_json, option_schema_json,
       provision_policy_json, auto_setup, status, last_synced_at,
       last_sync_error, created_at, updated_at
FROM catalog_product_upstream_bindings
WHERE product_id = ?
ORDER BY id;

-- ── 管理端商品列表 ─────────────────────────────────────────────

-- name: ListProductsForAdmin :many
-- 管理端商品列表：**含下架（status=0）与已软删（deleted_at 非空）**，分页 + 可选状态过滤。
--
-- 与 ListProductsOnSale 的语义差异是刻意的：站点售卖路径只能看到上架且未删的商品，
-- 而运营/客诉排查必须能翻到「已下架」「已软删」的行——否则一个商品下架后会从
-- 后台凭空消失，管理员既无法重新上架，也无法解释「我的商品去哪了」。
--
-- status 可空（NULL = 全部状态）。`? IS NULL OR status = ?` 会让
-- idx_group_status_sort 失效，管理端每页 ≤100 行可接受；量级到百万行时应拆成
-- 「带 status」「不带 status」两条查询，而不是加索引提示硬扛。
--
-- group_id 同样可空：调用方传了分组却静默忽略会让「筛选没生效」变成难查的
-- 线上问题，因此接口层要求实现必须真正应用该条件（见 catalog.AdminProductLister）。
--
-- 排序 `sort_order, id` 与站点列表一致（同一商品在两个视图里的相对位置稳定）；
-- sort_order 可重复，id 兜底保证分页不重不漏。
-- 分页 LIMIT/OFFSET；总数由 CountProductsForAdmin 单独查，WHERE 必须逐字一致。
SELECT id, name, product_group_id, service_type_code, product_type,
       console_template, purchase_template_key, active_release_id,
       custom_display_name, remark, pricing, setup_fee_cents,
       config_options, purchase_requires, stock, status, sort_order,
       auto_setup, created_at, updated_at, deleted_at
FROM catalog_products
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('group_id') IS NULL OR product_group_id = sqlc.narg('group_id'))
ORDER BY sort_order, id
LIMIT ? OFFSET ?;

-- name: CountProductsForAdmin :one
-- ListProductsForAdmin 的配对数。WHERE 必须与列表**逐字一致**：
-- 条件漂移会让分页出现「最后一页为空」或「越界仍显示有数据」。
SELECT COUNT(*)
FROM catalog_products
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('group_id') IS NULL OR product_group_id = sqlc.narg('group_id'));

-- name: CountServicesByProductType :many
-- 为什么需要：控制台「服务概览」按商品类型分组统计（前 5 个 + 兜底「其它」）。
--
-- 调用方要注意：
--   · 只统计**未终止**的服务（status <> 3）：终止态是历史凭证，不该出现在概览里，
--     否则用户会看到「我有 20 台服务器」而实际只有 3 台在跑；
--   · `expiring_count` 只统计 30 天内到期的（expires_at 非空且 <= 阈值）；
--   · product_type 可能为历史值（vps/dedicated/...），调用方原样透传，不在这里归一。
SELECT p.product_type AS code,
       COUNT(*) AS total,
       CAST(COALESCE(SUM(CASE
         WHEN s.expires_at IS NOT NULL AND s.expires_at <= sqlc.arg('expiring_before')
         THEN 1 ELSE 0 END), 0) AS SIGNED) AS expiring
FROM catalog_services s
JOIN catalog_products p ON p.id = s.product_id
WHERE s.user_id = ? AND s.status <> 3
GROUP BY p.product_type
ORDER BY total DESC, p.product_type;
