-- sms 域**管理端写状态机（第二批）**的查询登记。
--
-- # 本文件的范围
--
-- 第二批交付的 14 个 admin 写端点，其**业务表**读写在 `sms_write.sql`
-- （第一批已经落地并由适配器使用）。本文件只登记第二批真正新增的一类
-- 读写：**通道凭据 → `platform_secrets`**。
--
-- 为什么单独一个文件而不是追加到 `sms_write.sql`：
--   · `sms_write.sql` 里每一句都只碰 `sms_*` 表，而这里碰的是**跨域共用**
--     的机密表。「哪些查询能碰密文」应当能由一个文件名回答；
--   · 权限面不同：凭据读写需要 keyring 能力，而通道/路由维护不需要。
--     组装时（`SmsWriteRepo` vs `SmsChannelSecretRepo`）本就要分开。
--
-- # 凭据的处置（与迁移 000042 一致）
--
--   · `sms_channels` **没有**密文列，凭据只落 `platform_secrets`；
--   · `owner_kind = 'sms_channel'`、`owner_id = sms_channels.id`、
--     `secret_name = 'credentials'`（三处硬编码必须一致：本文件、
--     `db/queries/sms/sms_write.sql` 的 EXISTS 判定、`admin_read.sql`）；
--   · `scope` 必须与前三列表达同一事实（`sms.channel.<id>.credentials`）：
--     唯一键是 `(scope, owner_kind, owner_id, secret_name)`，两者不一致
--     会让同一通道出现两行，而 EXISTS 与覆盖写各看一行，表现为
--     「明明配了却显示未配置」；
--   · **读取侧只做 EXISTS**（`secrets_configured`），全仓没有任何
--     `SELECT ciphertext` —— 不实现读方法，就没有误用的读方法。
--
-- # 参数顺序
--
-- 与 `cmd/adapter/sms_admin_write.go` 的手写 SQL 逐字一致，
-- `sqlc generate` 产出后可直接替换、参数顺序不变。

-- ─────────────────────────────────────────────────────────────
-- 1. 覆盖写通道凭据（adminCreateSmsChannel / adminUpdateSmsChannel）
-- ─────────────────────────────────────────────────────────────

-- name: UpsertSmsChannelCredentials :exec
-- 整体覆盖某通道的凭据。
--
-- # 为什么 `version = version + 1` 而不是写常量
--
-- 这一行被改过几次，是轮换与排障时唯一能回答「当前密文是不是我以为的
-- 那一次写入」的依据。写常量会让版本永远等于 1，等于放弃这个信息。
--
-- # 为什么要刷新 `configured_at` / `configured_by`
--
-- 它们回答「这份凭据什么时候、被谁配的」。覆盖写而不刷新会让时间戳
-- 停留在首次配置，事故复盘时指向错误的操作。
--
-- # `ciphertext` 的类型
--
-- VARBINARY(8192) 且有 CHECK（OCTET_LENGTH >= 40）：空串不可能表示
-- 「已配置」。适配器在调用前已拦空密文，这里不填充也不截断。
--
-- 参数：scope, owner_kind, owner_id, secret_name, ciphertext, key_id,
--       configured_at, configured_by。
INSERT INTO platform_secrets (
  scope, owner_kind, owner_id, secret_name,
  ciphertext, key_id, version, configured_at, configured_by
) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?)
ON DUPLICATE KEY UPDATE
  ciphertext = VALUES(ciphertext),
  key_id = VALUES(key_id),
  version = version + 1,
  configured_at = VALUES(configured_at),
  configured_by = VALUES(configured_by);

-- ─────────────────────────────────────────────────────────────
-- 2. 删除通道凭据（adminUpdateSmsChannel 传 `{}` / adminDeleteSmsChannel）
-- ─────────────────────────────────────────────────────────────

-- name: DeleteSmsChannelCredentials :exec
-- 清除某通道的凭据。
--
-- 幂等：无行不算错。「清除一份本来就不存在的凭据」与「清除成功」对
-- 调用方是同一件事，判成 404 只会让前端为「首次配置先清空」写特判。
--
-- **不带 scope 条件**：按 owner 三列删除能覆盖 scope 曾经写错的存量行
-- （scope 只是唯一键的一部分，不是语义真源）。若按 scope 删，一行
-- scope 与 owner 不一致的脏数据会删不掉，而 EXISTS 判定又会命中它——
-- 表现为「凭据删了但还是显示已配置」。
--
-- 参数：owner_kind, owner_id, secret_name。
DELETE FROM platform_secrets
WHERE owner_kind = ? AND owner_id = ? AND secret_name = ?;

-- ─────────────────────────────────────────────────────────────
-- 3. 待裁决（coordinatorTodo，本文件不实现）
-- ─────────────────────────────────────────────────────────────
--
-- · `platform_secrets.owner_kind` 当前是 `VARCHAR(32)` + 无枚举约束，
--   `'sms_channel'` **不需要扩展枚举**（000030 的列注释列举了
--   admin/user/plugin/supplier/service/setting 六类，但只是 COMMENT，
--   不是 CHECK/ENUM）。若将来把 owner_kind 收紧成枚举，需要把
--   `sms_channel` 加进去——这一点登记在 coordinatorTodo。
--
-- · 本批没有「凭据轮换审计」的落点：`platform_secrets` 只保留最后一次
--   写入的 version/configured_at/configured_by，没有历史表。
--   需要审计轨迹时应接 `platform_activity_logs`，属独立批次。
