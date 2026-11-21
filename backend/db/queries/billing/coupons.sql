-- billing 域：优惠券（`/api/v1/client/coupons*` 与 `/api/v1/admin/coupons*`）
--
-- 对应端点（api/openapi.yaml）：
--   GET    /api/v1/client/coupons              clientListCoupons
--   GET    /api/v1/client/coupons/public       clientListPublicCoupons
--   POST   /api/v1/client/coupons/{id}/claim   clientClaimCoupon
--   GET    /api/v1/admin/coupons               adminListCoupons
--   POST   /api/v1/admin/coupons               adminCreateCoupon
--   PATCH  /api/v1/admin/coupons/{id}          adminUpdateCoupon
--   PUT    /api/v1/admin/coupons/{id}/status   adminUpdateCouponStatus
--
-- 适配器：`cmd/adapter/billing_coupon.go`（`BillingCouponRepo`）。
--
-- # 契约字段 ↔ 列名对照（**必读**，两套同名不同义）
--
-- | 契约字段              | 落库列                        | 备注 |
-- |----------------------|------------------------------|------|
-- | `scope`              | **无列**                      | 契约指「适用范围」：all/product_group/marketing_group/product |
-- | `scope_ids`          | `product_ids`（仅 scope=product） | 其余 scope 无列承载，见下 |
-- | `discount_type`      | `discount_type`               | 契约 fixed/percent ↔ 库 fixed/percentage/override |
-- | `value`              | `discount_value_cents` / `discount_percent_bp` | fixed → 前者（分）；percent → 后者（万分比） |
-- | `min_amount_cents`   | `min_amount_cents`            | 分 |
-- | `max_discount_cents` | `max_discount_amount_cents`   | 分 |
-- | `claim_limit_per_user` | **无列**（恒 1）             | 由 `uk_coupon_user` 强制；`per_user_limit` 是「核销次数」上限，不是领取张数 |
-- | `total_quantity`     | `total_usage_limit`           | NULL = 不限量 |
-- | `valid_from`         | `starts_at`                   | |
-- | `valid_to`           | `expires_at`                  | |
-- | `high_value`         | **无列**（派生）               | fixed 且 value > 100000 分（旧系统 1000 元阈值）→ true |
-- | `status`             | `status`（TINYINT 0/1）       | 四态由 status + starts_at + expires_at 派生，见 billing/coupon.go |
--
-- `discount_scope`（first_month/recurring/renew，优惠**阶段**）与契约的
-- `scope`（适用**范围**）同名不同义，**不要**互相赋值。本文件里任何
-- `discount_scope` 都不出现：新券一律落默认值 `first_month`，沿用旧系统
-- 「券作用于首月」的口径；该字段不在本批契约内。
--
-- # 为什么可选筛选用 `sqlc.arg(...) = ''` 而不是 sqlc.narg
--
-- 与 `db/queries/sms/admin_read.sql` / `catalog/admin_extra.sql` 同一形态：
-- MySQL 引擎的 sqlc 对 `col = COALESCE(narg, col)` 的推断会按语句内其它同名
-- 引用漂移，一旦判成 `column reference is ambiguous` 会让**整个仓库**的
-- `sqlc generate` 失败。空串短路既避开歧义，又让「不过滤」用一个参数表达。
--
-- # 软删
--
-- `billing_coupons` 是 billing 域唯一带 `deleted_at` 的表（000010 差异 6），
-- 所有查询都必须带 `deleted_at IS NULL`：旧系统用 Eloquent SoftDeletes，
-- 漏掉它会把已删除的券重新暴露给会员。

-- ─────────────────────────────────────────────────────────────
-- 1. 管理端读取
-- ─────────────────────────────────────────────────────────────

-- name: GetCouponByID :one
-- 单券读取（管理端更新前的行锁外读取、以及创建/更新后的回读）。
--
-- `claimed_count` / `used_count` 读时聚合，不读 `billing_coupons.used_count`：
-- 那个计数列目前没有写入路径（券核销尚未迁移），读它恒为 0，会让管理端
-- 看到「无人使用」的假象。聚合口径与旧系统 adminList 的 withCount 一致：
--   claimed_count = 该券全部领取记录（含已用、已回收）
--   used_count    = 仅 status=2（已使用）
SELECT c.id, c.name, c.code, c.distribution_type, c.discount_type,
       c.discount_value_cents, c.discount_percent_bp,
       c.min_amount_cents, c.max_discount_amount_cents,
       c.product_ids, c.total_usage_limit, c.per_user_limit,
       c.status, c.starts_at, c.expires_at, c.created_at,
       CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc
             WHERE uc.coupon_id = c.id) AS SIGNED) AS claimed_count,
       CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc
             WHERE uc.coupon_id = c.id AND uc.status = 2) AS SIGNED) AS used_count
FROM billing_coupons AS c
WHERE c.id = sqlc.arg('id') AND c.deleted_at IS NULL;

-- name: ListAdminCoupons :many
-- 管理端券列表。
--
-- 列集与 GetCouponByID **逐字一致**（列表/详情不得分叉：少一列会让详情
-- 与列表对同一张券给出不同结论）。
--
-- status 是**四态派生筛**，`mode` 取 ''/active/paused/expired/draft：
--   paused  = status=0
--   draft   = status=1 且 starts_at 尚未到（**派生值**，无独立列）
--   active  = status=1 且时间窗内
--   expired = status=1 且 starts_at 已到、expires_at 已过
-- 派生口径必须与 `billing.DeriveCouponStatus` 逐条一致（顺序也一致：
-- 停用 → 未开始 → 已过期 → 生效中），否则「筛选 active 却看到 expired 的券」。
--
-- 注：draft 不能被**写入**（adminUpdateCouponStatus 拒绝），但可以被派生出来
-- ——运营把券的 starts_at 排在未来时，它在管理端就应当显示为 draft。
SELECT c.id, c.name, c.code, c.distribution_type, c.discount_type,
       c.discount_value_cents, c.discount_percent_bp,
       c.min_amount_cents, c.max_discount_amount_cents,
       c.product_ids, c.total_usage_limit, c.per_user_limit,
       c.status, c.starts_at, c.expires_at, c.created_at,
       CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc
             WHERE uc.coupon_id = c.id) AS SIGNED) AS claimed_count,
       CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc
             WHERE uc.coupon_id = c.id AND uc.status = 2) AS SIGNED) AS used_count
FROM billing_coupons AS c
WHERE c.deleted_at IS NULL
  AND (sqlc.arg('kw') = ''
       OR c.name LIKE sqlc.arg('kw_pattern') ESCAPE '!'
       OR c.description LIKE CAST(sqlc.arg('kw_pattern') AS CHAR) ESCAPE '!'
       OR c.code LIKE sqlc.arg('kw_pattern') ESCAPE '!')
  AND (sqlc.arg('mode') = ''
       OR (sqlc.arg('mode') = 'paused' AND c.status = 0)
       OR (sqlc.arg('mode') = 'draft' AND c.status = 1
           AND c.starts_at IS NOT NULL AND c.starts_at > sqlc.arg('now'))
       OR (sqlc.arg('mode') = 'active' AND c.status = 1
           AND (c.starts_at IS NULL OR c.starts_at <= sqlc.arg('now'))
           AND (c.expires_at IS NULL OR c.expires_at >= sqlc.arg('now')))
       OR (sqlc.arg('mode') = 'expired' AND c.status = 1
           AND (c.starts_at IS NULL OR c.starts_at <= sqlc.arg('now'))
           AND c.expires_at IS NOT NULL AND c.expires_at < sqlc.arg('now')))
ORDER BY c.sort_order DESC, c.id DESC
LIMIT ? OFFSET ?;

-- name: CountAdminCoupons :one
-- ListAdminCoupons 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM billing_coupons AS c
WHERE c.deleted_at IS NULL
  AND (sqlc.arg('kw') = ''
       OR c.name LIKE sqlc.arg('kw_pattern') ESCAPE '!'
       OR c.description LIKE CAST(sqlc.arg('kw_pattern') AS CHAR) ESCAPE '!'
       OR c.code LIKE sqlc.arg('kw_pattern') ESCAPE '!')
  AND (sqlc.arg('mode') = ''
       OR (sqlc.arg('mode') = 'paused' AND c.status = 0)
       OR (sqlc.arg('mode') = 'draft' AND c.status = 1
           AND c.starts_at IS NOT NULL AND c.starts_at > sqlc.arg('now'))
       OR (sqlc.arg('mode') = 'active' AND c.status = 1
           AND (c.starts_at IS NULL OR c.starts_at <= sqlc.arg('now'))
           AND (c.expires_at IS NULL OR c.expires_at >= sqlc.arg('now')))
       OR (sqlc.arg('mode') = 'expired' AND c.status = 1
           AND (c.starts_at IS NULL OR c.starts_at <= sqlc.arg('now'))
           AND c.expires_at IS NOT NULL AND c.expires_at < sqlc.arg('now')));

-- ─────────────────────────────────────────────────────────────
-- 2. 管理端写入（调用方负责事务与行锁）
-- ─────────────────────────────────────────────────────────────

-- name: LockCouponByID :one
-- 行锁读取（`SELECT ... FOR UPDATE`）。
--
-- **必须在事务内调用**：`billing.TxRunner` 把事务挂在 ctx 上，适配器经
-- `billingConn` 取连接，锁才持有到提交。非事务调用时行锁在语句结束即释放，
-- 「锁 → 判 → 写」的保护形同虚设。
--
-- 只取判定所需列（不取聚合计数）：行锁期间做 `COUNT(*)` 会引入额外锁等待。
SELECT c.id, c.name, c.code, c.distribution_type, c.discount_type,
       c.discount_value_cents, c.discount_percent_bp,
       c.min_amount_cents, c.max_discount_amount_cents,
       c.product_ids, c.requires_product_ids, c.only_old_client,
       c.total_usage_limit, c.per_user_limit,
       c.status, c.starts_at, c.expires_at, c.created_at
FROM billing_coupons AS c
WHERE c.id = sqlc.arg('id') AND c.deleted_at IS NULL
FOR UPDATE;

-- name: InsertCoupon :execresult
-- 新建券模板。
--
-- 只写本批契约覆盖的列，其余列走迁移默认值（`discount_scope='first_month'`、
-- `first_order_only=0`、`only_old_client=0`、`is_discount=1`、`sort_order=0`）。
-- `code` 由服务层生成（CPN + 10 位大写字母数字），唯一键 `uk_code` 兜底；
-- 撞键时适配器返回 `billing.ErrCouponCodeTaken`，由服务层重试。
--
-- `status` 与 `per_user_limit` 用**字面量**而不是参数：
--   - 新建恒为启用（status=1）；契约没有 draft 写法，停用走 UpdateCouponStatus；
--   - `per_user_limit` 是「核销次数」上限，不在本批契约内，写 NULL 保持不限；
--     若做成参数而调用方传 0，会被旧系统语义读成「零次可用」，反而更糟。
INSERT INTO billing_coupons
  (name, code, distribution_type, discount_type,
   discount_value_cents, discount_percent_bp,
   min_amount_cents, max_discount_amount_cents, product_ids,
   total_usage_limit, per_user_limit, status, starts_at, expires_at,
   operator_name, trace_id)
VALUES
  (sqlc.arg('name'), sqlc.arg('code'), 'public', sqlc.arg('discount_type'),
   sqlc.arg('discount_value_cents'), sqlc.arg('discount_percent_bp'),
   sqlc.arg('min_amount_cents'), sqlc.arg('max_discount_amount_cents'),
   sqlc.arg('product_ids'),
   sqlc.arg('total_usage_limit'), NULL, 1, sqlc.arg('starts_at'), sqlc.arg('expires_at'),
   sqlc.arg('operator_name'), sqlc.arg('trace_id'));

-- name: UpdateCoupon :execrows
-- 全量更新（契约 adminUpdateCoupon 的请求体是完整 CouponInput，不是部分更新）。
--
-- **不写 code**：契约没有编码字段，改码会让已发出去的券码失效。
-- **不写 distribution_type**：新建恒为 public，定向发放不在本批契约内。
-- **不写 status**：契约 `CouponInput` 没有 status 字段，改状态走
--   `UpdateCouponStatus`（PUT /admin/coupons/{id}/status）。若在这里顺手写
--   status，一次 PATCH 会把运营刚停用的券悄悄重新启用。
-- 返回受影响行数，0 行 = 券不存在或已软删（由调用方转 404）。
UPDATE billing_coupons
SET name                      = sqlc.arg('name'),
    discount_type             = sqlc.arg('discount_type'),
    discount_value_cents      = sqlc.arg('discount_value_cents'),
    discount_percent_bp       = sqlc.arg('discount_percent_bp'),
    min_amount_cents          = sqlc.arg('min_amount_cents'),
    max_discount_amount_cents = sqlc.arg('max_discount_amount_cents'),
    product_ids               = sqlc.arg('product_ids'),
    total_usage_limit         = sqlc.arg('total_usage_limit'),
    starts_at                 = sqlc.arg('starts_at'),
    expires_at                = sqlc.arg('expires_at'),
    operator_name             = sqlc.arg('operator_name'),
    trace_id                  = sqlc.arg('trace_id'),
    updated_at                = CURRENT_TIMESTAMP(3)
WHERE id = sqlc.arg('id') AND deleted_at IS NULL;

-- name: UpdateCouponStatus :execrows
-- 启停/置为过期：只改 status 与 expires_at（置 expired 时把 expires_at
-- 压到当前时刻，否则 status=1 的券会被派生回 active）。
UPDATE billing_coupons
SET status        = sqlc.arg('status'),
    expires_at    = sqlc.arg('expires_at'),
    operator_name = sqlc.arg('operator_name'),
    trace_id      = sqlc.arg('trace_id'),
    updated_at    = CURRENT_TIMESTAMP(3)
WHERE id = sqlc.arg('id') AND deleted_at IS NULL;

-- ─────────────────────────────────────────────────────────────
-- 3. 客户端：持券与公开可领
-- ─────────────────────────────────────────────────────────────

-- name: ListOwnedCoupons :many
-- 我的优惠券（user_coupons JOIN coupons 取展示字段）。
--
-- **必须 JOIN 并过滤 `c.deleted_at IS NULL`**：原生 JOIN 不享受软删作用域，
-- 漏掉会让已删除券的持券记录继续出现在会员列表里。
--
-- `mode` 取 ''/available/used/expired。三态**互斥且完备**（每条持券恰好落在
-- 一个分组里，分组之和 = total）：
--   available : uc.status=1 且券启用且在时间窗内
--   used      : uc.status=2
--   expired   : uc.status=3，或 uc.status=1 但券已停用/未开始/已过期
-- 与 `billing.DeriveUserCouponStatus` 逐条一致。
SELECT uc.id, uc.coupon_id, uc.user_id,
       uc.status AS user_status, uc.claimed_at, uc.used_at,
       c.name, c.discount_type, c.discount_value_cents, c.discount_percent_bp,
       c.status AS coupon_status, c.starts_at, c.expires_at
FROM billing_user_coupons AS uc
JOIN billing_coupons AS c ON c.id = uc.coupon_id AND c.deleted_at IS NULL
WHERE uc.user_id = sqlc.arg('user_id')
  AND (sqlc.arg('mode') = ''
       OR (sqlc.arg('mode') = 'used' AND uc.status = 2)
       OR (sqlc.arg('mode') = 'available' AND uc.status = 1 AND c.status = 1
           AND (c.starts_at IS NULL OR c.starts_at <= sqlc.arg('now'))
           AND (c.expires_at IS NULL OR c.expires_at >= sqlc.arg('now')))
       OR (sqlc.arg('mode') = 'expired'
           AND (uc.status = 3
                OR (uc.status = 1
                    AND (c.status = 0
                         OR (c.starts_at IS NOT NULL AND c.starts_at > sqlc.arg('now'))
                         OR (c.expires_at IS NOT NULL AND c.expires_at < sqlc.arg('now')))))))
ORDER BY uc.id DESC
LIMIT ? OFFSET ?;

-- name: CountOwnedCoupons :one
-- ListOwnedCoupons 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM billing_user_coupons AS uc
JOIN billing_coupons AS c ON c.id = uc.coupon_id AND c.deleted_at IS NULL
WHERE uc.user_id = sqlc.arg('user_id')
  AND (sqlc.arg('mode') = ''
       OR (sqlc.arg('mode') = 'used' AND uc.status = 2)
       OR (sqlc.arg('mode') = 'available' AND uc.status = 1 AND c.status = 1
           AND (c.starts_at IS NULL OR c.starts_at <= sqlc.arg('now'))
           AND (c.expires_at IS NULL OR c.expires_at >= sqlc.arg('now')))
       OR (sqlc.arg('mode') = 'expired'
           AND (uc.status = 3
                OR (uc.status = 1
                    AND (c.status = 0
                         OR (c.starts_at IS NOT NULL AND c.starts_at > sqlc.arg('now'))
                         OR (c.expires_at IS NOT NULL AND c.expires_at < sqlc.arg('now')))))));

-- name: GetUserCouponOwned :one
-- 领取成功后的回读（只允许读自己的券：`user_id` 同时进 WHERE）。
SELECT uc.id, uc.coupon_id, uc.user_id,
       uc.status AS user_status, uc.claimed_at, uc.used_at,
       c.name, c.discount_type, c.discount_value_cents, c.discount_percent_bp,
       c.status AS coupon_status, c.starts_at, c.expires_at
FROM billing_user_coupons AS uc
JOIN billing_coupons AS c ON c.id = uc.coupon_id
WHERE uc.id = sqlc.arg('id') AND uc.user_id = sqlc.arg('user_id');

-- name: ListPublicClaimableCoupons :many
-- 公开展示的可领券：启用 + 时间窗内 + 未超总量 + **该用户尚未领过**。
--
-- 「已领过」用 NOT EXISTS 而不是 LEFT JOIN + IS NULL：同一用户对同一券
-- 至多一条（`uk_coupon_user`），NOT EXISTS 语义更直白且能走
-- `idx_coupon_status`。
--
-- `total_usage_limit = 0` 视为不限量（旧库历史行有 0；NULL 与 0 都表示不限）。
-- LIMIT 是硬上限：契约 clientListPublicCoupons **没有分页参数**，
-- 全量返回在券量增长后会失控；这里封顶 200 并在 handler 注释里写明。
SELECT c.id, c.name, c.code, c.distribution_type, c.discount_type,
       c.discount_value_cents, c.discount_percent_bp,
       c.min_amount_cents, c.max_discount_amount_cents,
       c.product_ids, c.total_usage_limit, c.per_user_limit,
       c.status, c.starts_at, c.expires_at, c.created_at,
       CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc
             WHERE uc.coupon_id = c.id) AS SIGNED) AS claimed_count,
       CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc
             WHERE uc.coupon_id = c.id AND uc.status = 2) AS SIGNED) AS used_count
FROM billing_coupons AS c
WHERE c.deleted_at IS NULL
  AND c.distribution_type = 'public'
  AND c.status = 1
  AND (c.starts_at IS NULL OR c.starts_at <= sqlc.arg('now'))
  AND (c.expires_at IS NULL OR c.expires_at >= sqlc.arg('now'))
  AND (c.total_usage_limit IS NULL OR c.total_usage_limit = 0
       OR (SELECT COUNT(*) FROM billing_user_coupons AS uc
           WHERE uc.coupon_id = c.id) < c.total_usage_limit)
  AND NOT EXISTS (SELECT 1 FROM billing_user_coupons AS uc
                  WHERE uc.coupon_id = c.id AND uc.user_id = sqlc.arg('user_id'))
ORDER BY c.sort_order DESC, c.id DESC
LIMIT ?;

-- name: CountClaimedByCoupon :one
-- 该券的领取总数（含已使用与已回收）。领取上限判定用它，口径与旧系统
-- `assertCouponCanBeClaimedByUser` 的 `UserCoupon::where('coupon_id')->count()` 一致。
SELECT COUNT(*) FROM billing_user_coupons WHERE coupon_id = sqlc.arg('coupon_id');

-- name: CountUserCoupons :one
-- 该用户对该券的持券记录数（`uk_coupon_user` 保证 0 或 1）。
SELECT COUNT(*)
FROM billing_user_coupons
WHERE coupon_id = sqlc.arg('coupon_id') AND user_id = sqlc.arg('user_id');

-- name: InsertUserCoupon :execresult
-- 领取写入口。撞 `uk_coupon_user`（1062）表示并发重复领取，
-- 适配器翻译成 `billing.ErrCouponAlreadyClaimed`。
INSERT INTO billing_user_coupons
  (coupon_id, user_id, receive_type, status, claimed_at, created_at, updated_at)
VALUES
  (sqlc.arg('coupon_id'), sqlc.arg('user_id'), 'claim', 1,
   sqlc.arg('claimed_at'), CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3));

-- ─────────────────────────────────────────────────────────────
-- 4. 领取资格事实（只读投影）
-- ─────────────────────────────────────────────────────────────

-- name: UserHasPaidInvoice :one
-- 「仅老客」判定：用户名下是否存在已成交的购买账单。
--
-- 口径逐条对齐旧系统 `CouponOwnershipService::hasUserPlacedOrder`：
--   - type ∈ (new, renew)：真实购买（充值 recharge / 扣款 deduction 等不算）
--   - status ∈ (paid, refunded)：已成交；unpaid 不算，避免资格随未付账单翻转
-- 旧库的 `normal` 已由 000010 归一为 `new`（见迁移文件头），故此处不含 normal。
SELECT EXISTS (
    SELECT 1 FROM billing_invoices
    WHERE user_id = sqlc.arg('user_id')
      AND type IN ('new', 'renew')
      AND status IN ('paid', 'refunded')
) AS placed_order;

-- name: UserHoldsAnyProduct :one
-- 「需持有指定产品」判定：读 catalog 域 `catalog_services` 的只读投影。
--
-- status = 1 是「运行中」（000011 ck_services_status 的 1）。
-- 跨域只读投影放在适配器里（与 admin_extra 读 identity_users 同口径），
-- 域包不 import catalog。
SELECT EXISTS (
    SELECT 1 FROM catalog_services
    WHERE user_id = sqlc.arg('user_id')
      AND product_id IN (sqlc.slice('product_ids'))
      AND status = 1
) AS holds_product;
