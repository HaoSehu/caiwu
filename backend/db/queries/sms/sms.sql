-- sms 域：账户与签名查询（只读）
--
-- # 对应端点与 Go 实现
--
--   GET /api/v1/client/sms/account             → GetSmsAccountByUser
--                                               + SumSmsPackageAvailable
--                                               + SumSmsMonthPaygUsage
--                                               + GetTenantSmsUnitPriceCents
--                                               + GetGlobalSmsUnitPriceCents
--                                                 实现：internal/sms/account.go
--   GET /api/v1/client/sms/access_info         → 无 SQL（纯配置，见
--                                               internal/sms/account.go 的 AccessInfoService）
--   GET /api/v1/client/sms/signatures          → ListSmsSignaturesForUser
--                                               + CountSmsSignaturesForUser
--   GET /api/v1/client/sms/signatures/{id}     → GetSmsSignatureOwned
--   GET /api/v1/admin/sms/signatures           → ListSmsSignaturesForAdmin（全站）
--                                               或 ListSmsSignaturesForAdminByUser
--                                               （按租户过滤）+ 对应 Count
--                                               + ListIdentityUserBriefsByIDs
--
-- 适配器：`cmd/adapter/sms.go`（`SmsAccountRepo` / `SmsSignatureRepo` / `SmsUserBriefRepo`）。
--
-- # 生成物
--
-- 本文件由 `sqlc generate` 生成 `db/gen/sms.sql.go`（`dbgen` 包）。
-- 适配器 `cmd/adapter/sms.go` 直接调用生成函数，**不手写 SQL**。
-- 列集与参数顺序是对外契约的一部分：改动会让 `cmd/adapter/sms_test.go`
-- 的 sqlmock 断言失败，而不是「看起来对但其实是邻居的值」。
--
-- # sqlc 与本文件的三条硬约束（都是实测量出来的）
--
-- 1. **可选过滤的两条路**：MySQL 引擎的 sqlc 对 `col = COALESCE(narg, col)`
--    的处理取决于语句里有没有同名列的其它引用，一旦判成
--    `column reference "col" is ambiguous`，会让**整个仓库**的
--    `sqlc generate` 失败（不只是本文件）。
--    - 状态过滤：`status = COALESCE(sqlc.narg('status'), status)` 在**无别名**
--      语句里可用（生成 `sql.NullString`，nil = 不过滤）；
--    - 租户过滤：只能拆成两条语句（全站 / 按租户），见
--      ListSmsSignaturesForAdmin 与 ListSmsSignaturesForAdminByUser。
-- 2. **带别名的语句里所有列引用都要带别名前缀**：`FROM sms_signatures AS sig`
--    之后写裸 `user_id`/`id` 会与 SELECT 列表里的裸列名冲突而报歧义。
--    本文件的签名语句全部写成 `sig.<col>`。
-- 3. **标量子查询里不得出现与外层同名的列**：`SELECT COALESCE((SELECT …
--    WHERE user_id = ?), (SELECT …))` 会被判成歧义，所以单价解析拆成
--    tenant / global 两条语句，两级优先级在 Go 侧表达。
--
-- # 口径（与 000019_sms.up.sql / 000014_identity.up.sql 的注释一致）
--
-- 1. **条数是条数、金额是金额**：
--    - `sms_resource_packs.remaining_count`、`sms_payg_charges.quantity`
--      是「条」；
--    - `sms_payg_charges.amount_cents`、`sms_pricing_rules.unit_price_cents`
--      是「分」。
--    两套量纲不得在 SQL 里相加或换算；余额 ÷ 单价的折算在 Go 侧完成
--    （`AccountService.Overview`），因为它依赖账户状态判断。
-- 2. **SUM(BIGINT) 在 MySQL 里是 DECIMAL**：金额/条数聚合一律
--    `CAST(COALESCE(SUM(...), 0) AS SIGNED)`，让生成物直接得到 int64
--    （若 CAST 成 CHAR，生成物是 `interface{}`，适配器还要做文本解析）。
--    禁止让 DECIMAL 经 float64 中转。
-- 3. **签名可见性**：
--    - 会员端只看 `user_id = ? AND is_platform = 0`——平台预留签名
--      （user_id=0）不得出现在任何租户的列表里，也不可被单个 GET 读到；
--    - 管理端可跨租户：全站用 ListSmsSignaturesForAdmin（含平台预留行），
--      按租户过滤用 ListSmsSignaturesForAdminByUser。
-- 4. **状态值域**（库注释，逐字）：
--    - `sms_accounts.status`: active / suspended
--    - `sms_accounts.billing_status`: ok / insufficient
--    - `sms_signatures.status`: draft / pending / approved / rejected / offline
--    查询**不过滤未知状态**（历史数据可能有契约外的值），按状态过滤时才用等值。
-- 5. 本域 13 张表**均无 deleted_at**（迁移头部原则 5），不要加软删条件。
-- 6. `sms_payg_charges.status` 的合法值是 charged / refunded / waived / failed；
--    本月用量只算 charged + waived（与旧库 `SmsQueryService::monthlyMetered` 一致：
--    refunded 已冲销，failed 没有扣钱）。
-- 7. 资源包可用余量口径与旧库 `SmsPackageService::summaryForUser` 一致：
--    `status='active' AND expires_at > ? AND remaining_count > 0`。
--    注意：资源包**列表**端点的可用性判据是「只看 expires_at、不看 status」
--    （见 sms_package.sql）；这里统计「可用余量」时按旧库口径同时看 status，
--    因为 depleted/expired 行的 remaining_count 未保证归零（DDL 注释说
--    「过期后归零」是由扣减链路保证的，不保证历史 ETL 行），只看 expires_at
--    会把已耗尽的包重复计入。
-- 8. 所有租户侧查询都带 `user_id = ?`：越权行在 SQL 层就不可见，
--    仓储返回 `sms.ErrSignatureNotFound`，handler 统一 404（不泄露主键存在性）。

-- ─────────────────────────────────────────────────────────────
-- 1. 账户
-- ─────────────────────────────────────────────────────────────

-- name: GetSmsAccountByUser :one
-- 按租户读短信账户（1:1，uk_user 唯一键）。
-- 无行 = 尚未开通，适配器翻译成 sms.ErrAccountNotFound。
-- 只取对外需要的列：notify_email 是 PII，本查询**不选它**
-- （概览与任何响应都用不到它，少选一列就少一份泄露面）。
-- allow_template_submit / smart_check_* 属于设置端点，概览不下发。
SELECT id, user_id, status, payg_enabled, billing_status, pricing_rule_id,
       allow_channel_choice, allow_template_submit, observation_until,
       created_at
FROM sms_accounts
WHERE user_id = ?;

-- name: SumSmsPackageAvailable :one
-- 资源包可用余量（条数）：未过期 + 有效 + 仍有剩余。
-- SUM 返回 DECIMAL，CAST 成 SIGNED 让生成物直接是 int64（禁止经 float64）。
SELECT CAST(COALESCE(SUM(remaining_count), 0) AS SIGNED) AS available_remaining
FROM sms_resource_packs
WHERE user_id = ?
  AND status = 'active'
  AND expires_at > ?
  AND remaining_count > 0;

-- name: SumSmsMonthPaygUsage :one
-- 本月按量扣费条数：charged（已扣）+ waived（免收）。
-- refunded 已冲销、failed 未扣钱，都不计入「本月用了多少」。
SELECT CAST(COALESCE(SUM(quantity), 0) AS SIGNED) AS used_messages
FROM sms_payg_charges
WHERE user_id = ?
  AND status IN ('charged', 'waived')
  AND created_at >= ?;

-- name: GetTenantSmsUnitPriceCents :one
-- 租户专属单价（分/条）：scope='tenant' AND user_id=? 中 min_count 命中的最高档。
--
-- 生效窗口：effective_from 空或 <= now，effective_to 空或 > now；
-- status 必须为 1（启用）。同 min_count 多行时取 id 最大（后建覆盖先建，
-- 与旧库 orderByDesc('id') 一致）。
--
-- 无行 = 该租户没有命中任何规则；适配器此时回落到 **全局** 语句
-- （GetGlobalSmsUnitPriceCents），两级优先级放在 Go 侧表达。
--
-- 为什么拆成两条而不是一条 COALESCE(子查询, 子查询)：MySQL 引擎的 sqlc 会把
-- 子查询里的 `user_id` 判成 `column reference "user_id" is ambiguous`
-- （列在标量子查询与外层语句间重名），导致整个仓库 `sqlc generate` 失败。
-- 这与「可选过滤必须拆查询」是同一类约束，见本文件头。
SELECT unit_price_cents
FROM sms_pricing_rules
WHERE scope = 'tenant' AND user_id = ? AND status = 1
  AND min_count <= ?
  AND (effective_from IS NULL OR effective_from <= ?)
  AND (effective_to   IS NULL OR effective_to   >  ?)
ORDER BY min_count DESC, id DESC
LIMIT 1;

-- name: GetGlobalSmsUnitPriceCents :one
-- 全局阶梯单价（分/条）：scope='global' AND user_id IS NULL 中命中的最高档。
--
-- `user_id IS NULL` 是 DDL 的 ck_price_scope_user 约束（全局规则不得挂租户）。
-- 无行 = 没有任何全局规则；适配器返回 0（「没配价格」不是故障）。
SELECT unit_price_cents
FROM sms_pricing_rules
WHERE scope = 'global' AND user_id IS NULL AND status = 1
  AND min_count <= ?
  AND (effective_from IS NULL OR effective_from <= ?)
  AND (effective_to   IS NULL OR effective_to   >  ?)
ORDER BY min_count DESC, id DESC
LIMIT 1;

-- ─────────────────────────────────────────────────────────────
-- 2. 签名（会员端）
-- ─────────────────────────────────────────────────────────────

-- name: ListSmsSignaturesForUser :many
-- 会员端签名分页，id 倒序（最新在前，与旧库 orderByDesc('id') 一致）。
-- status 传 NULL 表示不过滤（COALESCE 写法避免为「无过滤」再造一条查询）。
-- 列表与计数（CountSmsSignaturesForUser）的 WHERE 必须逐字一致，
-- 否则会出现「列表有 3 页、总数只有 1 页」的分页错位。
-- is_platform = 0：平台预留签名不属于任何租户。
SELECT id, user_id, is_platform, name, normalized_name, status,
       channel_type, sign_type, remark, reject_reason,
       provider_sign_id, provider_sign_name, provider_status,
       is_default, usage_count, submitted_at, reviewed_at, created_at
FROM sms_signatures
WHERE user_id = ?
  AND is_platform = 0
  AND status = COALESCE(sqlc.narg('status'), status)
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountSmsSignaturesForUser :one
-- 与 ListSmsSignaturesForUser 完全同 WHERE（NULL=不过滤）。
SELECT COUNT(*)
FROM sms_signatures
WHERE user_id = ?
  AND is_platform = 0
  AND status = COALESCE(sqlc.narg('status'), status);

-- name: GetSmsSignatureOwned :one
-- 会员端签名详情：**归属校验写进 SQL**（user_id + is_platform=0）。
-- 无行 = 不存在或属于他人，适配器统一翻译成 sms.ErrSignatureNotFound → 404。
-- 即使调用方忘了先校验归属，这里也不会返回他人行。
SELECT id, user_id, is_platform, name, normalized_name, status,
       channel_type, sign_type, remark, reject_reason,
       provider_sign_id, provider_sign_name, provider_status,
       is_default, usage_count, submitted_at, reviewed_at, created_at
FROM sms_signatures
WHERE id = ? AND user_id = ? AND is_platform = 0;

-- ─────────────────────────────────────────────────────────────
-- 3. 签名（管理端）
-- ─────────────────────────────────────────────────────────────

-- name: ListSmsSignaturesForAdmin :many
-- 管理端签名审核列表（**不过滤租户**，全站）。
--
-- 排序：待审（pending）排最前，其余按 id 倒序——审核员打开页面第一眼
-- 就该是待处理队列（与旧库 SmsSignatureController::index 一致）。
-- 平台预留签名（is_platform=1）**出现在管理端列表里**：管理员维护它们，
-- 但它们不属于任何租户，user 摘要为空。
--
-- status 传 NULL = 全部状态（COALESCE 的 null 分支写在本语句里）。
SELECT sig.id, sig.user_id, sig.is_platform, sig.name, sig.normalized_name, sig.status,
       sig.channel_type, sig.sign_type, sig.remark, sig.reject_reason,
       sig.provider_sign_id, sig.provider_sign_name, sig.provider_status,
       sig.is_default, sig.usage_count, sig.submitted_at, sig.reviewed_at, sig.created_at
FROM sms_signatures AS sig
WHERE sig.status = COALESCE(sqlc.narg('status'), sig.status)
ORDER BY CASE WHEN sig.status = 'pending' THEN 0 ELSE 1 END,
         sig.id DESC
LIMIT ? OFFSET ?;

-- name: CountSmsSignaturesForAdmin :one
-- 与 ListSmsSignaturesForAdmin 完全同 WHERE。
SELECT COUNT(*)
FROM sms_signatures AS sig
WHERE sig.status = COALESCE(sqlc.narg('status'), sig.status);

-- name: ListSmsSignaturesForAdminByUser :many
-- 管理端按租户过滤的签名列表。
--
-- **不能**用 `WHERE user_id = COALESCE(narg, user_id)` 的写法：MySQL 引擎的
-- sqlc 会把它判成 `column reference "user_id" is ambiguous`（同值占位符与
-- 同名列在同一表达式里），导致整个仓库 `sqlc generate` 失败。
-- 本项目既定做法是**拆成两条查询**（带过滤 / 不带过滤），见本文件头的说明。
--
-- 该语句刻意**不带** `is_platform = 0`：管理员按租户号查时不存在
-- 「平台行混入」的问题（平台行的 user_id 是 0），而管理员需要看到
-- 挂在某个租户下的全部行。会员端列表另有 `is_platform = 0`（见上）。
SELECT sig.id, sig.user_id, sig.is_platform, sig.name, sig.normalized_name, sig.status,
       sig.channel_type, sig.sign_type, sig.remark, sig.reject_reason,
       sig.provider_sign_id, sig.provider_sign_name, sig.provider_status,
       sig.is_default, sig.usage_count, sig.submitted_at, sig.reviewed_at, sig.created_at
FROM sms_signatures AS sig
WHERE sig.user_id = ?
  AND sig.status = COALESCE(sqlc.narg('status'), sig.status)
ORDER BY CASE WHEN sig.status = 'pending' THEN 0 ELSE 1 END,
         sig.id DESC
LIMIT ? OFFSET ?;

-- name: CountSmsSignaturesForAdminByUser :one
-- 与 ListSmsSignaturesForAdminByUser 完全同 WHERE。
SELECT COUNT(*)
FROM sms_signatures AS sig
WHERE sig.user_id = ?
  AND sig.status = COALESCE(sqlc.narg('status'), sig.status);

-- name: ListIdentityUserBriefsByIDs :many
-- 管理端签名列表的会员摘要（批量，禁止 N+1）。
--
-- **只查 phone_masked，不查 phone**：完整手机号没有任何管理端列表展示需求，
-- 多回一列就多一份泄露面（与 cmd/adapter/billing_admin_extra.go 的同一口径）。
-- 空集时适配器不发 SQL（直接返回空 map）。
SELECT id, account, display_name, phone_masked, customer_type
FROM identity_users
WHERE id IN (sqlc.slice('ids'));
