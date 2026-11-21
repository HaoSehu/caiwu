-- sms 域租户设置的查询（第三批 6 个端点）
--
-- 对应端点（相对 /api/v1，全部要求会员端令牌）：
--
--   GET    /client/sms/settings/anti_abuse         clientGetSmsAntiAbuseSettings
--   PATCH  /client/sms/settings/anti_abuse         clientUpdateSmsAntiAbuseSettings
--   GET    /client/sms/settings/anti_abuse/events  clientListSmsAntiAbuseEvents
--   GET    /client/sms/settings/smart_check        clientGetSmsSmartCheckSettings
--   PATCH  /client/sms/settings/smart_check        clientUpdateSmsSmartCheckSettings
--   GET    /client/sms/settings/smart_check/events clientListSmsSmartCheckEvents
--
-- # 为什么不重复登记设置表本身的读写语句
--
-- `sms_write.sql` §7 已经登记了本批要用的全部 `sms_settings` / `sms_accounts`
-- 语句（`GetSmsAccountSettings` / `GetSmsTenantSetting` / `GetSmsEffectiveSetting` /
-- `UpsertSmsTenantSetting` / `UpdateSmsAntiAbuseColumns` / `UpdateSmsSmartCheckColumns`）。
-- 再在本文件复制一份同样的 SQL 只会产生两个名字、一份语义——两份迟早会分叉，
-- 而分叉的表现是「同一个键在两条路径上读到不同的值」。
--
-- 因此本文件只登记**确实新增**的语句：
--
--   · 事件列表（§1、§2）：`sms_guard_events` / `sms_anomaly_events` 的
--     租户级分页查询。此前这两张表只在 `admin_read.sql` 里被读（管理端视角），
--     会员端视角的列裁剪与时间筛选条件不同，必须单独登记。
--   · 删除租户覆盖行（§3）：当前 6 个端点不使用（PATCH 传空列表写 `[]`
--     而不是删行——「显式清空」与「从未配置」在 `source` 上有区别），
--     保留给「恢复平台默认」这个后续动作。
--
-- # 事件列表的时间范围（与列表/计数逐字同 WHERE）
--
-- `sms_guard_events.hit_at` 用「>= 零值 AND <= 极大值」表达「不限」：
-- 一条 SQL 同时服务「不限时间」与「限定区间」，避免拆成两条 WHERE 不同的
-- 语句——列表与计数一旦分叉，分页总数就与实际条数不符。
--
-- `sms_anomaly_events` 的契约端点**没有** from/to 参数，因此不加时间条件：
-- 加了却没人传，就是一段永远不会执行的死代码。
--
-- # 列裁剪（硬约束）
--
-- 响应不得含完整手机号、完整邮箱、渠道凭据与上游密钥：
--
--   sms_guard_events      不取 recipient_hash（可用于关联的伪标识）/ batch_id（内部主键）
--   sms_anomaly_events    不取 window_start / window_end / baseline_value（判定细节）
--                         与 detail_json（含窗口内批次样本，可能间接暴露号码）

-- ─────────────────────────────────────────────────────────────
-- 1. 防刷命中事件（sms_guard_events，只读）
-- ─────────────────────────────────────────────────────────────

-- name: ListSmsGuardEventsForUser :many
-- 按租户列出防刷命中（hit_at 倒序）。
--
-- 参数：user_id, from, to, limit, offset。
SELECT id, user_id, scope, rule_code, recipient_masked,
       limit_value, current_value, hit_at
FROM sms_guard_events
WHERE user_id = ?
  AND hit_at >= ?
  AND hit_at <= ?
ORDER BY hit_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountSmsGuardEventsForUser :one
-- 与 `ListSmsGuardEventsForUser` **逐字同 WHERE**（分页总数必须与列表一致）。
--
-- 参数：user_id, from, to。
SELECT COUNT(*)
FROM sms_guard_events
WHERE user_id = ?
  AND hit_at >= ?
  AND hit_at <= ?;

-- ─────────────────────────────────────────────────────────────
-- 2. 智能检查触发事件（sms_anomaly_events，只读）
-- ─────────────────────────────────────────────────────────────

-- name: ListSmsAnomalyEventsForUser :many
-- 按租户列出智能检查触发（created_at 倒序）。
--
-- 参数：user_id, limit, offset。
SELECT id, user_id, rule_code, metric_value, threshold,
       status, email_sent_at, created_at
FROM sms_anomaly_events
WHERE user_id = ?
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountSmsAnomalyEventsForUser :one
-- 与 `ListSmsAnomalyEventsForUser` **逐字同 WHERE**。
--
-- 参数：user_id。
SELECT COUNT(*) FROM sms_anomaly_events WHERE user_id = ?;

-- ─────────────────────────────────────────────────────────────
-- 3. 删除租户覆盖行（回落到平台默认）
-- ─────────────────────────────────────────────────────────────
--
-- 当前 6 个端点不使用：PATCH 传空列表写 `[]`（显式「我没有黑名单」，遮蔽平台默认），
-- 与「从未配置、回落到平台」是两种不同状态，`source` 要能区分它们。
-- 保留语句是为了「恢复平台默认」这个动作有落点（coordinatorTodo：契约未提供）。

-- name: DeleteSmsTenantSetting :execresult
-- 参数：user_id, setting_key。
DELETE FROM sms_settings
WHERE user_id = ? AND setting_key = ?;
