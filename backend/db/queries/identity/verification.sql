-- identity 域查询：实名认证会话
--
-- 依据：
--   - 表结构：db/migrations/000035_identity_verification_challenges.up.sql（唯一真源）
--   - 域契约：internal/identity/verification_service.go 的 VerificationSessionRepository
--
-- 约束（与 identity.sql 同口径）：
--   - 金额一律 BIGINT 分（fee_cents），本文件不做换算
--   - **所有按 ID 的读取/更新都必须带 user_id 条件**：越权与不存在同形，
--     0 行由调用方映射为 404。不要提供「只按 id」的查询
--   - 证件号只有掩码列（real_name_masked / id_number_masked），本文件不涉及明文
--   - 时间列 DATETIME(3)，驱动按 UTC 解析，SQL 里不做时区转换
--   - finished_at 只在写入终态时由应用层赋值（见 UpdateVerificationSessionStatus）
--
-- 命名：`-- name: <GoMethod> :one|:many|:exec|:execresult|:execrows`

-- ---------------------------------------------------------------------------
-- 写
-- ---------------------------------------------------------------------------

-- name: InsertVerificationSession :execresult
-- 新建会话。ID 由 AUTO_INCREMENT 生成，调用方用 LastInsertId 回填。
-- idempotency_key 允许 NULL（重启路径不落键）；唯一键 uk_verification_sessions_user_idem
-- 只在非 NULL 时生效（MySQL 唯一索引对多个 NULL 不冲突）。
INSERT INTO identity_verification_sessions (
  user_id, customer_type, real_name_masked, id_number_masked,
  company_name, contact_phone, status, provider, provider_ref,
  redirect_url, fee_cents, invoice_id, reject_reason, idempotency_key,
  created_at, updated_at, finished_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateVerificationSessionStatus :execrows
-- 以**当前状态**为条件推进会话状态（CAS），返回受影响行数。
--
-- 条件更新而不是「读-判-写」：渠道回调与用户关闭可能同时到达，
-- 两条都读到 pending 会让终态各写一次，最终结果取决于谁后落库。
-- 0 行表示状态已被并发修改，调用方必须重读后再判，不得覆盖。
--
-- finished_at：调用方在写入终态时传入完成时间；非终态传 NULL 保持不变。
-- 用 COALESCE 保留已有值，避免「非终态更新把已完成会话的 finished_at 抹掉」。
UPDATE identity_verification_sessions
SET status       = ?,
    provider     = COALESCE(?, provider),
    provider_ref = COALESCE(?, provider_ref),
    redirect_url = COALESCE(?, redirect_url),
    fee_cents    = COALESCE(?, fee_cents),
    invoice_id   = COALESCE(?, invoice_id),
    reject_reason = COALESCE(?, reject_reason),
    finished_at  = COALESCE(?, finished_at),
    updated_at   = ?
WHERE id = ? AND user_id = ? AND status = ?;

-- name: UnbindUserVerification :execrows
-- 管理端解绑实名：把 identity_users.verification_status CAS 回 0。
--
-- 这是 `identity_users` 的写，放在本文件而不是 identity.sql：它只服务
-- adminUnbindVerification 一个端点，与实名会话生命周期同属一块业务。
--
-- 四条不变量（缺一条都会留下可被利用的窗口）：
--   1. **CAS**：`WHERE verification_status = ?`。先读后无条件 UPDATE 会把
--      一条刚到的「认证通过」回调覆盖掉，而日志里完全看不出来；
--   2. **清空 verification_certify_id**：残留的渠道会话 ID 会让迟到的回调
--      把已解绑用户写回「已认证」；
--   3. **清空 verified_at**：残留的通过时间会让报表把已解绑用户继续算进
--      已认证；
--   4. **软删行不可解绑**：`deleted_at IS NULL` 与其它 identity 写路径同口径。
--
-- 参数顺序（与 adapter 的 ExecContext 逐个对应）：
--   verification_message, updated_at, id, verification_status(CAS)
UPDATE identity_users
SET verification_status    = 0,
    verification_message   = ?,
    verification_certify_id = NULL,
    verified_at            = NULL,
    updated_at             = ?
WHERE id = ? AND verification_status = ? AND deleted_at IS NULL;

-- ---------------------------------------------------------------------------
-- 读
-- ---------------------------------------------------------------------------

-- name: GetVerificationSessionByUserAndID :one
-- 定点读取属于该用户的会话；软删不存在（本表无 deleted_at，会话是追加型事实）。
SELECT id, user_id, customer_type, real_name_masked, id_number_masked,
       company_name, contact_phone, status, provider, provider_ref,
       redirect_url, fee_cents, invoice_id, reject_reason, idempotency_key,
       created_at, updated_at, finished_at
FROM identity_verification_sessions
WHERE id = ? AND user_id = ?;

-- name: GetLatestVerificationSessionByUser :one
-- 取该用户最近创建的一条会话（created_at, id 双排序保证确定性）。
-- 从未发起过时返回 sql.ErrNoRows，调用方转成 (nil, nil)。
SELECT id, user_id, customer_type, real_name_masked, id_number_masked,
       company_name, contact_phone, status, provider, provider_ref,
       redirect_url, fee_cents, invoice_id, reject_reason, idempotency_key,
       created_at, updated_at, finished_at
FROM identity_verification_sessions
WHERE user_id = ?
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: FindActiveVerificationSessionByUser :one
-- 取该用户进行中的会话（created / redirecting / pending）。
-- 同时最多一条由服务层保证；这里 LIMIT 1 只是防御（若出现多条，
-- 取最新一条，避免一行脏数据让整个端点 500）。
SELECT id, user_id, customer_type, real_name_masked, id_number_masked,
       company_name, contact_phone, status, provider, provider_ref,
       redirect_url, fee_cents, invoice_id, reject_reason, idempotency_key,
       created_at, updated_at, finished_at
FROM identity_verification_sessions
WHERE user_id = ? AND status IN ('created', 'redirecting', 'pending')
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: FindVerificationSessionByIdempotencyKey :one
-- 按 (user_id, idempotency_key) 回读首次创建结果（幂等重放）。
-- 唯一键保证至多一行；key 为 NULL 的行永远不会命中（SQL 三值逻辑）。
SELECT id, user_id, customer_type, real_name_masked, id_number_masked,
       company_name, contact_phone, status, provider, provider_ref,
       redirect_url, fee_cents, invoice_id, reject_reason, idempotency_key,
       created_at, updated_at, finished_at
FROM identity_verification_sessions
WHERE user_id = ? AND idempotency_key = ?;

-- name: CountSubmittedVerificationSessions :one
-- 统计该用户累计**真实提交**的认证次数（免费额度口径）。
--
-- 不含 closed：关闭是用户主动放弃，不应消耗免费额度。
-- 含 created：提交后即使还没走到渠道，也已经占用了一次认证入口
-- （否则「创建 → 关闭 → 再创建」可以无限绕过免费额度）。
SELECT COUNT(*) FROM identity_verification_sessions
WHERE user_id = ? AND status <> 'closed';
