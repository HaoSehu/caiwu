-- identity 域查询：管理端双因素（MFA）与代登录
--
-- 依据：
--   - 表结构：db/migrations/000014_identity.up.sql（identity_admin_users 的
--     mfa_secret_encrypted / mfa_enabled_at / mfa_recovery_codes 三列）
--   - 域契约：internal/identity/mfa.go 的 MFARepository
--   - 适配器：cmd/adapter/identity_mfa.go（**当前为手写参数化 SQL，与本文件逐字对应**）
--
-- 为什么适配器还没改用生成物：BATCH-PLAN.md 的共享文件规则禁止本批次跑
-- `sqlc generate`（db/gen 是全局聚合）。协调者收口时执行一次生成，然后
-- 把 identity_mfa.go 的手写 SQL 常量换成这里的生成方法即可——SQL 文本、
-- 参数顺序、扫描目标已由双方逐字对齐，替换是纯机械操作。
--
-- 约束（与 identity.sql / auth_extra.sql 同口径）：
--   - identity_admin_users **没有 deleted_at**（管理员是硬删），不要加软删条件
--   - 时间列 DATETIME(3)，驱动按 UTC 解析，SQL 里不做时区转换
--   - `mfa_secret_encrypted` 是 Laravel Crypt 信封密文（VARCHAR(512)），
--     **本层不做任何加解密**，原样存取
--   - 恢复码只存 bcrypt 哈希数组（JSON），**明文永不落库**
--
-- 命名：`-- name: <GoMethod> :one|:many|:exec|:execresult`

-- ---------------------------------------------------------------------------
-- MFA 三列
-- ---------------------------------------------------------------------------

-- name: GetAdminMFAState :one
-- 读 MFA 三列（绑定/解绑/登录第二步共用）。
-- 行不存在时返回 sql.ErrNoRows，适配器翻译成 identity.ErrAdminNotFound → 404。
-- 刻意**只选三列**：登录主路径不该把口令哈希与其它 PII 一起带进内存。
SELECT mfa_secret_encrypted, mfa_enabled_at, mfa_recovery_codes
FROM identity_admin_users
WHERE id = ?;

-- name: SaveAdminMFAEnrollment :execresult
-- 写入绑定结果，以 `mfa_enabled_at IS NULL` 为 CAS 条件。
--
-- CAS 的理由：两次并发 enable（同一管理员开了两个标签页）都读到了「未启用」，
-- 若不用 CAS，后写者会覆盖前者的密钥与恢复码——管理员手上那份恢复码就失效了。
-- 返回 0 行 = 已被并发绑定（或行已不存在），调用方报「已启用」。
UPDATE identity_admin_users
SET mfa_secret_encrypted = ?,
    mfa_enabled_at = ?,
    mfa_recovery_codes = ?,
    updated_at = ?
WHERE id = ? AND mfa_enabled_at IS NULL;

-- name: ClearAdminMFA :execresult
-- 清空三列（解绑）。以 `mfa_enabled_at IS NOT NULL` 为条件，让重复解绑幂等。
UPDATE identity_admin_users
SET mfa_secret_encrypted = NULL,
    mfa_enabled_at = NULL,
    mfa_recovery_codes = NULL,
    updated_at = ?
WHERE id = ? AND mfa_enabled_at IS NOT NULL;

-- name: LockAdminMFAState :one
-- 恢复码消费的**行锁读**。必须在事务内调用，否则锁在语句结束时立即释放，
-- 「读数组 → 比对 → 写回」不再串行化，同一个恢复码可被并发消费两次。
SELECT mfa_recovery_codes
FROM identity_admin_users
WHERE id = ?
FOR UPDATE;

-- name: UpdateAdminRecoveryCodes :exec
-- 写回剩余的恢复码哈希数组（仅当消费命中时调用）。
--
-- 为什么是整数组覆盖写而不是「删一条」：JSON 列无法按元素删除，旧库也是
-- 整数组覆盖；并发正确性由上面的 FOR UPDATE 保证。
UPDATE identity_admin_users
SET mfa_recovery_codes = ?,
    updated_at = ?
WHERE id = ?;

-- ---------------------------------------------------------------------------
-- 代登录：目标会员可用性
-- ---------------------------------------------------------------------------

-- name: FindUserForLoginAs :one
-- 代登录签发/兑换时复核目标会员（存在、未软删、状态）。
-- 只选判定所需的三列：代登录不需要 PII，也不该把口令哈希带进内存。
SELECT id, account, display_name, status, deleted_at
FROM identity_users
WHERE id = ? AND deleted_at IS NULL;
