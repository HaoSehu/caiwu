-- referral 域查询（推荐奖励 / 推荐账户流水 / 推荐提现）
--
-- 约束（与 db/queries/finance/accounts.sql 同口径）：
--   - 金额一律 BIGINT 分（*_cents），禁止 float
--   - 本文件只放读查询；写业务表（奖励/提现）由 service 层事务编排，
--     referral_accounts（余额真源）的读与写都属 finance 域，不在本文件
--   - 分页 LIMIT/OFFSET 一律参数化
--   - **Count 的 WHERE 必须与对应 List 逐字一致**：两边一旦漂移，
--     就会表现成「最后一页之后仍显示有数据」这类只能靠翻页发现的错乱。
--     先例与修复理由见 db/queries/finance/accounts.sql:56-80。
--
-- 三条硬规则在本文件的具体落实：
--   ① **不 SELECT 敏感列**。`referral_referral_withdrawals.account_no` /
--      `account_name` 是明文 PII（000021_referral.up.sql 第 ⑥ 条）。
--      本文件只取 account_no，**只用于上层脱敏**（`alipay_account_masked`），
--      且不取 account_name：完整姓名不进入 Go 内存、不进入响应。
--      列裁剪由 cmd/adapter/referral_read.go 的守卫测试断言。
--   ② **时间统一由表默认值生成**，本文件无写入语句。
--   ③ 排序固定 `(created_at DESC, id DESC)`：三表都有 `created_at` 可能
--      同毫秒的并发写入（同一事务里批量插 account_log），只按 created_at
--      排序会在翻页时出现行漂移/重复；加 id 作为决胜键后顺序稳定。
--
-- 跨域列（referred_user_id → 邮箱）**不在此 JOIN**：
-- 域隔离规则要求 identity 表只能经 identity 域的查询或 cmd/adapter 桥接访问，
-- 脱敏展示值由 adapter 在 referral 域内单独组织（见 cmd/adapter/referral_read.go）。

-- name: ListRewardsByReferrer :many
-- 推荐人视角的奖励分页（会员端 /client/referral/rewards）。
--
-- status 过滤可空：NULL = 不过滤（sqlc.narg 生成 sql.NullInt64）。
-- `referee_masked`（被推荐人脱敏邮箱）不在此列：referral 域不持有 identity 表，
-- 由 adapter 用 ListReferredEmails 批量补齐；**禁止**在本查询里 JOIN identity_users。
SELECT id, referrer_user_id, referred_user_id, order_id, invoice_id, product_id,
       order_amount_cents, reward_rate_bps, reward_amount_cents,
       available_at, released_at, status, rewarded_at, remark, created_at
FROM referral_referral_rewards
WHERE referrer_user_id = ?
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountRewardsByReferrer :one
-- ListRewardsByReferrer 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM referral_referral_rewards
WHERE referrer_user_id = ?
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'));

-- name: ListReferredEmailsByUserIDs :many
-- 批量取被推荐人邮箱，供 adapter 做脱敏展示（`referee_masked`）。
--
-- **这是跨域只读投影**：query 属 referral 域（本文件），但读的是 identity 表。
-- 与 db/queries/finance/admin_extra.sql:200 / db/queries/billing/admin_extra.sql:229
-- 的既有先例同口径——只读、不 JOIN 到本域查询里、不在本域持久化。
-- 若将来 identity 域提供正式的「用户摘要」能力接口，应改为经 cmd/adapter 注入。
--
-- 只取 email，**不取 phone / real_name / 密码哈希**：展示只需要一个脱敏标识。
SELECT id, email
FROM identity_users
WHERE id IN (sqlc.slice('user_ids'));

-- name: ListAccountLogsByUser :many
-- 推荐账户流水分页（会员端 /client/referral/ledger_entries）。
--
-- 四列快照是 `referral_accounts` 的同构投影（000021:88），**不是**本表自己算的余额；
-- 上层只读取，不重算（重算会出现「列表与对账结果不一致」）。
-- event_type 过滤可空：NULL = 不过滤。
SELECT id, user_id, event_type, change_cents,
       frozen_cents, available_cents, pending_withdrawal_cents, withdrawn_cents,
       remark, reference_id, reference_type, operator, trace_id, created_at
FROM referral_referral_account_logs
WHERE user_id = ?
  AND (sqlc.narg('event_type') IS NULL OR event_type = sqlc.narg('event_type'))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountAccountLogsByUser :one
-- ListAccountLogsByUser 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM referral_referral_account_logs
WHERE user_id = ?
  AND (sqlc.narg('event_type') IS NULL OR event_type = sqlc.narg('event_type'));

-- name: ListWithdrawalsByUser :many
-- 提现记录分页（会员端 /client/referral/withdrawals）。
--
-- **不取 account_name**：它是完整姓名快照（PII），列表只展示 account_no 的脱敏值，
-- 且脱敏只能由 adapter 的 MaskAccount 做一份（读路径重算会与写入路径分叉）。
-- 需要「收款人首字」时由上层按需另加查询，不要为此放宽本查询的列裁剪。
--
-- status 过滤可空：**按名字映射后**传 DB 序号（见 internal/referral/model.go 的
-- withdrawalStatusToDB），禁止把契约枚举序号直接当 DB 值用——两套序号含义不同。
SELECT id, user_id, amount_cents, method, account_no, status,
       payment_no, remark, operator, paid_at, processed_at, created_at
FROM referral_referral_withdrawals
WHERE user_id = ?
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountWithdrawalsByUser :one
-- ListWithdrawalsByUser 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM referral_referral_withdrawals
WHERE user_id = ?
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'));

-- name: InsertReferralWithdrawal :execlastid
-- 新建提现申请单（会员端 POST /client/referral/withdrawals）。
--
-- # 为什么 trace_id 由调用方生成
--
-- 该列是 NOT NULL + UNIQUE，且不能为 NULL（写 NULL 会直接 500）。
-- 由 Go 侧生成随机串，使「同一请求重试」能撞上唯一键——这正是幂等的
-- 第二道防线（第一道是 finance_operations 的幂等键）。
--
-- # 为什么 status 不在这里写
--
-- 列默认值是 0（待处理），与业务语义一致。显式写 0 只是重复默认值，
-- 反而让「默认值被改过」这件事不可见。
--
-- # uk_pending_user 的并发语义
--
-- (CASE WHEN status = 0 THEN user_id END) 上的唯一键保证同一会员
-- 最多只有一张待处理单。并发重复提交会撞 1062，适配器翻译成
-- ErrWithdrawalPendingExists（409），而不是让两张单都进队列。
INSERT INTO referral_referral_withdrawals
    (user_id, amount_cents, method, account_name, account_no, trace_id, remark, operator, created_at)
VALUES
    (?, ?, ?, ?, ?, ?, ?, 'client', NOW(3));
