-- 平台设置（platform_settings）读写。
--
-- 设计依据：000041_platform_and_schedule.up.sql 的建表注释。
--
-- 为什么不给「全表导出」提供查询：
-- `settings` 里可能存有密钥类配置（支付密钥、短信网关凭据）。管理端
-- 只能按 `group_key` 分组读取，服务层还要再过一层白名单——全表导出
-- 会让一次接口调用就能拉走所有密钥。

-- name: ListPlatformSettingsByGroup :many
SELECT id, group_key, item_key, item_value, updated_at
FROM platform_settings
WHERE group_key = ?
ORDER BY item_key ASC;

-- name: GetPlatformSetting :one
SELECT id, group_key, item_key, item_value, updated_at
FROM platform_settings
WHERE group_key = ? AND item_key = ?;

-- name: UpsertPlatformSetting :exec
-- 唯一键是 (group_key, item_key)，用 ON DUPLICATE KEY 保证「读-改-写」的原子性：
-- 先 SELECT 再 INSERT/UPDATE 会在并发下产生两条或丢更新。
INSERT INTO platform_settings (group_key, item_key, item_value)
VALUES (?, ?, ?)
ON DUPLICATE KEY UPDATE item_value = VALUES(item_value);

-- name: DeletePlatformSetting :exec
DELETE FROM platform_settings WHERE group_key = ? AND item_key = ?;

-- name: CountPlatformSettingsByGroup :one
SELECT COUNT(*) FROM platform_settings WHERE group_key = ?;
