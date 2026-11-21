-- 开放 API 鉴权：按 api_id 查密钥 + 更新用量。
--
-- # 为什么单独建文件
--
-- `identity.sql` 里的 ListAPIKeysByUser 是**控制台视图**（不含密文），
-- 本文件的 LookupAPIKeyByApiID 是**鉴权视图**（必须含密文）。
-- 两者用途相反，混在一起容易让人误以为「列表查询顺手就能鉴权」。
--
-- # 为什么要 JOIN 用户表
--
-- 中间件需要判断「密钥归属用户是否可用」。分两次查会让每个开放 API 请求
-- 多一次往返；JOIN 一次取出，代价是查询稍长（users 走主键，可忽略）。

-- name: LookupAPIKeyByApiID :one
-- 用户可用性投影为布尔列，避免 Go 侧再判断 NULL/is_deleted/status 组合。
--   · users.deleted_at IS NULL  且  status = 1  → 1
--   · 其余（NULL deleted_at 但 status≠1、或已软删）→ 0
SELECT
  k.id,
  k.user_id,
  k.secret_ciphertext,
  k.scopes,
  k.allowed_ips,
  k.rate_limit_per_minute,
  k.expires_at,
  k.disabled_at,
  CASE
    WHEN u.id IS NOT NULL AND u.deleted_at IS NULL AND u.status = 1 THEN 1
    ELSE 0
  END AS user_active
FROM identity_api_keys k
LEFT JOIN identity_users u ON u.id = k.user_id
WHERE k.api_id = ?;

-- name: TouchAPIKeyUsage :exec
-- 只更 last_used_at / last_used_ip，**不动 updated_at**：
-- 调用频率高，让 updated_at 被调用刷屏会掩盖「真正改了配置」的时间点
-- （旧实现刻意用 query builder 绕开 Eloquent 也是这个原因）。
UPDATE identity_api_keys
SET last_used_at = CURRENT_TIMESTAMP(3),
    last_used_ip = ?
WHERE id = ?;
