-- identity 域查询：会员认证剩余端点（刷新令牌之外的全部持久化）
--
-- 依据：
--   - 表结构：db/migrations/000014_identity.up.sql（唯一真源）
--              db/migrations/000035_identity_verification_challenges.up.sql
--   - 域契约：internal/identity/client_auth_extra.go 的 AuthExtraStore / CodeVerifier
--   - 适配器：cmd/adapter/identity_auth_extra.go（本批次 SQL 为手写并与此文件逐字对应；
--     sqlc 生成后适配器应改为调用生成物，本文件即生成来源）
--
-- 约束（与 identity.sql / verification.sql 同口径）：
--   - 软删：identity_users 一律过滤 deleted_at IS NULL；验证码挑战表无软删列
--   - 时间列 DATETIME(3)，驱动按 UTC 解析，SQL 里不做时区转换
--   - PII：**不选 phone / email 明文进列表**；本文件只用定点读（按单值过滤）
--   - 口令写操作只能 CAS（以旧哈希为条件），禁止无条件覆盖
--   - 验证码只存 HMAC 摘要（target_hash / code_hash），**明文永不落库**
--   - 唯一性：identity_users 的 phone / email 没有唯一索引（软删释放唯一性），
--     冲突检测由应用层在同一事务内完成；account 有 uk_account 兜底
--
-- 命名：`-- name: <GoMethod> :one|:many|:exec|:execresult|:execrows`

-- ---------------------------------------------------------------------------
-- 通知偏好（identity_users 的 7 个 tinyint 开关）
-- ---------------------------------------------------------------------------

-- name: GetClientNotificationPreferences :one
-- 会员自助读取通知偏好。7 列都是 NOT NULL DEFAULT，行存在即一定有值。
-- 软删行按不存在处理：已删除账号不应再读到自己（服务端会映射成 404）。
SELECT login_email_alert, login_notify, login_location_alert,
       password_change_alert, phone_change_alert, email_change_alert,
       marketing_alert
FROM identity_users
WHERE id = ? AND deleted_at IS NULL;

-- name: UpdateClientNotificationPreferences :exec
-- 全量写 7 个开关（调用方先把「只改一个」合并成完整快照再写）。
-- 为什么全量而不是字段级：7 列都是布尔、无 NULL 语义，全量写只有一次往返，
-- 也不会出现「只写其中几个」导致其余列被误读成未修改。
-- updated_at 由调用方时钟给定（与 UpdateUserProfile 口径一致）。
UPDATE identity_users
SET login_email_alert = ?,
    login_notify = ?,
    login_location_alert = ?,
    password_change_alert = ?,
    phone_change_alert = ?,
    email_change_alert = ?,
    marketing_alert = ?,
    updated_at = ?
WHERE id = ? AND deleted_at IS NULL;

-- ---------------------------------------------------------------------------
-- 支付宝收款账号（identity_users.alipay_account / alipay_real_name）
-- ---------------------------------------------------------------------------

-- name: GetClientAlipayAccount :one
-- 读取收款账号与收款人姓名（明文只在服务端内存里用于脱敏输出，不回传明文）。
-- 两个列都可空/可为空串：空串与 NULL 在旧库语义里都表示「未绑定」。
SELECT alipay_account, alipay_real_name, updated_at
FROM identity_users
WHERE id = ? AND deleted_at IS NULL;

-- name: UpdateClientAlipayAccount :exec
-- 只改收款账号。收款人姓名不随本端点修改（请求体里只有脱敏值，
-- 把脱敏值写回姓名等于用 `张*` 覆盖真实姓名，属于数据损坏）。
UPDATE identity_users
SET alipay_account = ?, updated_at = ?
WHERE id = ? AND deleted_at IS NULL;

-- ---------------------------------------------------------------------------
-- 按手机号 / 邮箱定位会员（验证码登录、重置密码、注册查重共用）
-- ---------------------------------------------------------------------------

-- name: FindClientUserByPhone :one
-- 手机号定点读。phone 没有唯一索引（软删释放唯一性），取 id 最小的确定性一条；
-- 若同一手机号存在多条 active 行，说明应用层唯一性失守，调用方必须告警。
-- 必须回传 password_hash：改绑手机时要用它校验当前口令（服务层 CAS 也以它为条件）。
SELECT id, account, password_hash, password_algo, email, phone, phone_masked,
       display_name, customer_type, member_level_id, company, real_name,
       id_card_encrypted, verification_status, verification_message, verified_at,
       referral_code, referrer_user_id, total_sales_cents, status,
       last_login_ip, last_login_at, deleted_at, created_at, updated_at
FROM identity_users
WHERE phone = ? AND deleted_at IS NULL
ORDER BY id ASC
LIMIT 1;

-- name: FindClientUserByEmail :one
-- 邮箱定点读，理由与 FindClientUserByPhone 相同。
SELECT id, account, password_hash, password_algo, email, phone, phone_masked,
       display_name, customer_type, member_level_id, company, real_name,
       id_card_encrypted, verification_status, verification_message, verified_at,
       referral_code, referrer_user_id, total_sales_cents, status,
       last_login_ip, last_login_at, deleted_at, created_at, updated_at
FROM identity_users
WHERE email = ? AND deleted_at IS NULL
ORDER BY id ASC
LIMIT 1;

-- name: CountClientUsersByPhone :one
-- 手机号占用检查（排除自身）。`id <> ?` 在注册场景传 0（不排除任何人）。
SELECT COUNT(*)
FROM identity_users
WHERE phone = ? AND deleted_at IS NULL AND id <> ?;

-- name: CountClientUsersByEmail :one
-- 邮箱占用检查（排除自身），理由同上。
SELECT COUNT(*)
FROM identity_users
WHERE email = ? AND deleted_at IS NULL AND id <> ?;

-- ---------------------------------------------------------------------------
-- 改绑手机 / 邮箱、注册
-- ---------------------------------------------------------------------------

-- name: LockClientUser :one
-- 改绑前的加锁读：**必须在事务内**，与随后的查重 + UPDATE 同事务提交，
-- 否则行锁在语句结束时立即释放，两个并发改绑可以同时通过查重。
-- 只取 id：调用方已持有域模型，这里要的只是「行存在 + 持有行锁」。
SELECT id
FROM identity_users
WHERE id = ? AND deleted_at IS NULL
FOR UPDATE;

-- name: UpdateClientPhone :exec
-- 改绑手机。phone_masked 由调用方按同一口径计算后写入，保证列表接口不读明文。
UPDATE identity_users
SET phone = ?, phone_masked = ?, updated_at = ?
WHERE id = ? AND deleted_at IS NULL;

-- name: UpdateClientEmail :exec
-- 改绑邮箱。identity_users 没有 email_masked 列，故只写 email。
UPDATE identity_users
SET email = ?, updated_at = ?
WHERE id = ? AND deleted_at IS NULL;

-- name: InsertClientUser :execresult
-- 注册建号。只写必要的列，其余走列默认值：
--   - display_name 默认空串（「未设置」）；customer_type 由入参给定
--   - status 显式写 1：不依赖列默认值，避免将来默认值漂移时新用户直接不可登录
--   - referrer_user_id / referred_at 仅在邀请码命中时非 NULL
-- account 冲突由 uk_account 抛 1062，适配器翻译成域哨兵 ErrAccountTaken。
-- phone / email 冲突没有 DB 约束兜底，由调用方在消费验证码**之前**做占用检查。
INSERT INTO identity_users (
  account, password_hash, password_algo, email, phone, phone_masked,
  display_name, customer_type, referrer_user_id, referred_at,
  status, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?);

-- name: FindClientUserIDByReferralCode :one
-- 邀请码 → 推荐人 ID。referral_code 唯一（uk_referral_code，软删时由 ETL/应用置 NULL），
-- 不存在返回 sql.ErrNoRows，调用方按 422 字段错误处理（**不得**静默忽略邀请码）。
SELECT id
FROM identity_users
WHERE referral_code = ? AND deleted_at IS NULL;

-- ---------------------------------------------------------------------------
-- 重置密码（无当前口令，凭验证码）
-- ---------------------------------------------------------------------------

-- name: UpdateClientPasswordReset :execresult
-- 以**读取到的旧哈希**为 CAS 条件写新哈希，返回受影响行数。
-- 0 行 = 期间被并发改密或行已软删，调用方必须放弃并报「请重新发起」，
-- **不得**重试覆盖（重试等于把并发方的修改抹掉）。
UPDATE identity_users
SET password_hash = ?, password_algo = ?, updated_at = ?
WHERE id = ? AND password_hash = ? AND deleted_at IS NULL;

-- ---------------------------------------------------------------------------
-- 验证码挑战（identity_verification_challenges，只存 HMAC 摘要）
-- ---------------------------------------------------------------------------

-- name: ListActiveVerificationChallenges :many
-- 按 (purpose, method, target_hash) 找出可校验的挑战。
--
-- 为什么一次取多条（LIMIT 5）：同一号码在有效期内可能重发过验证码，
-- 只有最近一条应命中；但多条并存时逐条比对 code_hash 仍能且仅能命中一条
-- （code_hash = HMAC(challenge_id + ':' + code)，challenge_id 每行不同）。
-- attempts 已达上限的行不参与校验（等同失效，但保留行供审计）。
-- 排序 id DESC：最近的优先，命中概率最高。
SELECT id, challenge_id, code_hash
FROM identity_verification_challenges
WHERE purpose = ? AND method = ? AND target_hash = ?
  AND status = 'active'
  AND expires_at > ?
  AND attempts < ?
ORDER BY id DESC
LIMIT 5;

-- name: ConsumeVerificationChallenge :execresult
-- 一次性消费：状态从 active 推进到 consumed，同时累加尝试次数。
-- 以 status = 'active' 为条件：并发两次提交只有一次能消费成功，
-- 另一条 0 行返回，调用方按「验证码已失效」处理（防重放）。
UPDATE identity_verification_challenges
SET status = 'consumed', attempts = attempts + 1
WHERE id = ? AND status = 'active' AND expires_at > ?;

-- name: BumpVerificationChallengeAttempts :exec
-- 校验失败时累加尝试次数；达到上限时把状态改为 expired（防止无限次试错）。
-- 达到上限即失效，而不是把错误计数留在旁边：再保留 active 只会让爆破窗口变长。
UPDATE identity_verification_challenges
SET attempts = attempts + 1,
    status = IF(attempts + 1 >= ?, 'expired', status)
WHERE id = ? AND status = 'active';

-- name: InsertVerificationChallenge :execresult
-- 发码成功后写入一条挑战（只存 HMAC 摘要，绝不存明文验证码）。
--
-- `status` 直接写 'active'：校验端 `ListActiveVerificationChallenges` 只认
-- `active`。表注释里的 'pending' 是给「已生成但尚未投递」的中间态预留的，
-- 当前流程是「生成 → 投递 → 落库」中的「投递成功后立即激活」，
-- 因此没有 pending 阶段——少一个状态就少一个「投递失败却留在库里」的坑。
--
-- 同一 (purpose, method, target_hash) 允许多行：重发会各自成行，
-- 校验端按 `id DESC` 取最近的候选并逐条比对，命中即消费。
INSERT INTO identity_verification_challenges (
  challenge_id, purpose, method, target_hash, binding_hash, code_hash,
  status, attempts, expires_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, 'active', 0, ?, ?);

-- name: InvalidateActiveVerificationChallenges :exec
-- 发新码前把同一目标的旧 active 挑战置为 expired。
--
-- 为什么需要：允许多行共存会让「旧码仍然可用」（用户收到新码后旧码还没过期，
-- 攻击者若截获过旧码就多一个可用窗口）。发新码即作废旧码是更严格的口径。
UPDATE identity_verification_challenges
SET status = 'expired'
WHERE purpose = ? AND method = ? AND target_hash = ? AND status = 'active';
