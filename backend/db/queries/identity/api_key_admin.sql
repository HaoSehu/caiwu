-- identity 域：会员 API 密钥的**控制台写侧**与调用记录读取。
--
-- # 为什么不并进 api_key_auth.sql
--
-- 那个文件的注释写明它是**鉴权视图**（按 api_id 查，必须含密文），
-- 本文件是**控制台视图**（按 user_id / id 收敛，**永不选密文**）。
-- 两者用途相反，混在一起最容易发生的错误就是「列表查询顺手把密文带出来」。
--
-- # 与其他 identity 查询的关系
--
-- `identity.sql` 里已有 `ListAPIKeysByUser` / `CountAPIKeysByUser`（只读列表），
-- 本文件补齐写路径（Insert / Get / Update / Delete）与调用记录（ListCallLogs）。
--
-- # 三条不可动摇的约束
--
--   1. **所有按主键的语句都必须同时带 `user_id`**：只按 id 查/改/删，
--      一次 ID 猜测就能读写他人密钥。越权在 SQL 层就不可见，适配器把
--      「0 行」翻译成 404。
--   2. **GET / UPDATE / DELETE 的 SELECT 里没有 `secret_ciphertext`**：
--      密文只允许被鉴权链路（LookupAPIKeyByApiID）读取。控制台拿到的永远是
--      `secret_hint`（末 4 位）。
--   3. **UPDATE 必须支持「未提交的字段不被覆盖成零值」**：旧实现用
--      `array_key_exists` 语义区分「不传」与「传空」，单条 `UPDATE ... SET name = ?`
--      做不到。这里用 `COALESCE(narg, 原值)` 表达「传 NULL = 不改」，
--      用 `CASE WHEN set_x = 1 THEN narg ELSE 原值 END` 表达「可清空的列」。

-- ---------------------------------------------------------------------------
-- 写路径
-- ---------------------------------------------------------------------------

-- name: InsertAPIKey :execresult
-- 新建密钥。返回 sql.Result：调用方用 LastInsertId() 回填 id。
--
-- 调用方注意：
--   · `secret_ciphertext` 必须是**已加密**的密文（Laravel Crypt 信封），
--     列上的 ck_apikey_secret_nonempty 会拒绝空串——明文落库会让开放 API
--     验签全线失败，且列注释明写「禁止哈希替代」；
--   · `secret_hint` 必须是 secret 的**末 4 位**（ck_apikey_hint_len 要求 4 字符）；
--   · `api_id` 撞 uk_api_id 时 MySQL 报 1062，由服务层重试（最多 3 次）；
--   · created_at / updated_at 走列默认值 CURRENT_TIMESTAMP(3)，不在此赋值。
INSERT INTO identity_api_keys (
  user_id, name, api_id, secret_ciphertext, secret_hint,
  scopes, allowed_ips, rate_limit_per_minute, expires_at
) VALUES (
  ?, ?, ?, ?, ?,
  ?, ?, ?, ?
);

-- name: GetAPIKeyByIDForUser :one
-- 按 (user_id, id) 定点读，**不含 secret_ciphertext**。
-- 无行返回 sql.ErrNoRows → 适配器翻译成域哨兵 → handler 404（不是 403）。
-- 用于 Update / Delete / CallLogs 的归属校验与回读。
SELECT id, user_id, name, api_id, secret_hint, scopes, allowed_ips,
       rate_limit_per_minute, expires_at, last_used_at, last_used_ip,
       disabled_at, created_at, updated_at
FROM identity_api_keys
WHERE id = ? AND user_id = ?;

-- name: UpdateAPIKey :execresult
-- 局部更新。**每一列都由「是否提交」决定**，未提交的列保持原值。
--
--   · name / scopes / rate_limit_per_minute：`COALESCE(narg, 原值)`，
--     传 NULL 表示「本次不改」。这三列非空，不存在「清空」语义。
--   · allowed_ips / expires_at：可清空，因此需要独立的 set 标志位——
--     `COALESCE` 分不清「不传」与「显式传 NULL 清空」。
--     标志位用 `CAST(... AS UNSIGNED)` 让 sqlc 推导成整数而非 interface{}
--     （裸 `sqlc.arg(...) = 1` 会生成 interface{}，调用方只能传任意类型）。
--
-- 条件同时带 id 与 user_id：0 行 = 不存在或不是本人的（handler 统一 404）。
-- updated_at 显式写：MySQL 的 ON UPDATE 只在**列值实际变化**时生效，
-- 而本语句在「值未变」时也会走 SET 分支，靠 ON UPDATE 会让 updated_at 停在旧值。
UPDATE identity_api_keys
SET name                  = COALESCE(sqlc.narg('name'), name),
    scopes                = COALESCE(sqlc.narg('scopes'), scopes),
    rate_limit_per_minute = COALESCE(sqlc.narg('rate_limit_per_minute'), rate_limit_per_minute),
    allowed_ips           = CASE WHEN CAST(sqlc.arg('set_allowed_ips') AS UNSIGNED) = 1
                                 THEN sqlc.narg('allowed_ips') ELSE allowed_ips END,
    expires_at            = CASE WHEN CAST(sqlc.arg('set_expires_at') AS UNSIGNED) = 1
                                 THEN sqlc.narg('expires_at') ELSE expires_at END,
    updated_at            = sqlc.arg('updated_at')
WHERE id = sqlc.arg('id') AND user_id = sqlc.arg('user_id');

-- name: DeleteAPIKey :execresult
-- 物理删除（对齐腾讯云口径：删除不可恢复；旧实现同样硬删）。
-- 条件带 user_id：0 行 = 不存在或不是本人的（handler 统一 404）。
-- 调用记录**不级联删除**：identity_api_call_logs 是 append-only 审计，
-- 且密钥删除后 api_id 是唯一还能追溯的标识（见 DeleteAPIKey 的审计 detail）。
DELETE FROM identity_api_keys
WHERE id = sqlc.arg('id') AND user_id = sqlc.arg('user_id');

-- ---------------------------------------------------------------------------
-- 调用记录
-- ---------------------------------------------------------------------------

-- name: ListAPICallLogsByKey :many
-- 单个密钥的调用记录（分页，按 id DESC 与旧实现一致）。
--
-- **双条件 user_id + api_key_id**：只有 api_key_id 时，拿别人的密钥 ID 就能
-- 读到他人调用历史；只有 user_id 时又退化成「这个人的全部密钥」。
-- idx_key_time(api_key_id, created_at) 覆盖本查询的过滤；排序用 id 而非
-- created_at 是为了「同毫秒多条」时分页稳定（created_at 精度 DATETIME(3)）。
--
-- 不选请求体 / query：表里根本没有这些列（见 000037 迁移的列清单），
-- 开放 API 的 body 可能含实例密码。
SELECT id, api_key_id, user_id, method, path, status, business_code,
       ip_address, duration_ms, request_id, created_at
FROM identity_api_call_logs
WHERE api_key_id = ? AND user_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountAPICallLogsByKey :one
-- ListAPICallLogsByKey 的配对数。WHERE 必须与列表**逐字一致**，
-- 否则分页会出现「最后一页为空 / 越界仍显示有数据」。
SELECT COUNT(*)
FROM identity_api_call_logs
WHERE api_key_id = ? AND user_id = ?;

-- name: InsertAPICallLog :exec
-- 写入一条开放 API 调用记录（append-only 审计）。
--
-- 调用方是开放 API 链尾的「调用记录中间件」，**必须吞掉所有错误**：
-- 记录失败不能让已经成功的业务请求变成 500（审计不等于业务结果）。
--
-- 不记录请求体 / query string：表的列清单里就没有，因为开放 API 的 body
-- 可能含实例密码等敏感字段（见 000037 迁移注释）。
-- path 由调用方截到 120（列宽）；business_code 取响应体信封的 code
-- （0 = 成功），解析不出时填 -1 以便与「成功的 0」区分。
INSERT INTO identity_api_call_logs (
  api_key_id, user_id, method, path, status, business_code,
  ip_address, duration_ms, request_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);
