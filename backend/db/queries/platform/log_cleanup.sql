-- 运行日志清理（复用 platform_background_tasks，kind='log_cleanup'）的读写。
--
-- 对应端点（相对 /api/v1，全部要求管理端令牌）：
--
--   GET  /admin/log_cleanups   adminListLogCleanups
--   POST /admin/log_cleanups   adminCreateLogCleanup
--
-- # 为什么没有独立表
--
-- 契约 `LogCleanup` 是 `allOf: [BackgroundTask, {channel, before,
-- deleted_rows, capacity_guard_passed}]`——它是「后台任务 + 4 个字段」。
-- 任务的生命周期与其它异步任务完全一致，建专表会让「我的异步任务」查询
-- 变成 UNION，而各域 worker 也要学两套状态机。因此 channel / before 存
-- `payload_json`，两个结果字段存 `result_json`。
--
-- # 为什么读查询要带 op 条件
--
-- `kind='log_cleanup'` 目前只有本域写入。但同一个 kind 被多个域共用时
-- （database 域的 db_backup 就是三类 op 共用一个 kind），没有 op 条件的
-- 列表会把别的子类型混进来。`payload_json.op = 'log_cleanup'` 是第二道
-- 过滤，与 `internal/platform/logcleanup/model.go` 的 payloadOp 常量对应。
--
-- # 为什么 COUNT 不带 op
--
-- `Count` 的 WHERE 必须与 `List` **逐字一致**，否则会出现「最后一页为空」
-- 或「total 与 list 条数不符」。历史行若缺 op 键（例如手工插入），
-- 两边都不计入——一致比「尽量多算」重要。

-- name: ListLogCleanupTasks :many
-- 清理任务列表（ID 倒序，含 payload / result 供域层解码）。
SELECT id, status, progress_percent, error, created_at, finished_at,
       payload_json, result_json
FROM platform_background_tasks
WHERE kind = 'log_cleanup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'log_cleanup'
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountLogCleanupTasks :one
-- 与 ListLogCleanupTasks **逐字同 WHERE**。
SELECT COUNT(*)
FROM platform_background_tasks
WHERE kind = 'log_cleanup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'log_cleanup';

-- name: GetLogCleanupTask :one
-- 按 ID 取一条清理任务；不存在返回 sql.ErrNoRows。
--
-- 带 op 条件：**不区分**「不存在」与「不是清理任务」——对外都是 404，
-- 暴露这个差别等于提供任务 ID 枚举。
SELECT id, status, progress_percent, error, created_at, finished_at,
       payload_json, result_json
FROM platform_background_tasks
WHERE id = sqlc.arg(id)
  AND kind = 'log_cleanup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'log_cleanup';

-- ─────────────────────────────────────────────────────────────
-- 预览计数与容量（表名由代码常量给出，不来自请求）
-- ─────────────────────────────────────────────────────────────
--
-- 下面两类查询是**按通道**执行的，表名与时间列在 Go 侧从
-- `internal/platform/logcleanup/model.go` 的 `channels` 常量表取。
-- 因此**不登记 sqlc 语句**——sqlc 无法参数化 SQL 标识符，写一个
-- `FROM /* table */` 的占位符会让 `sqlc generate` 直接失败（解析不通过）。
-- 适配器 `cmd/adapter/log_cleanup.go` 用手写拼接把常量替换进去，
-- 并由 `cmd/adapter/log_cleanup_test.go` 逐通道断言最终的 SQL 文本。
--
-- 为什么不把表名做成参数让 sqlc 生成：表名不能参数化（只能是标识符），
-- 把它做成参数会诱导后人传入请求值。让「表名只来自代码常量」这件事
-- 在 SQL 文件里也一眼可见，比参数化更安全。
--
--   activity      → platform_activity_logs.created_at
--   admin_login   → identity_admin_login_logs.logged_at     ← 注意不是 created_at
--   api           → identity_api_call_logs.created_at
--   sms           → notification_message_logs.created_at AND channel='sms'
--   email         → notification_message_logs.created_at AND channel='email'
--   schedule_run  → platform_schedule_run_logs.created_at
--
-- `admin_login` 的时间列必须是 `logged_at`：那是「登录尝试时刻」，
-- 而 `created_at` 只是行写入时刻（批量补录时两者差很远）。
--
-- 每个通道的等价 SQL（供人工复核，不在 sqlc 的生成范围内）：
--
--   SELECT COUNT(*) FROM `platform_activity_logs` WHERE `created_at` < ?;
--   SELECT COUNT(*) FROM `identity_admin_login_logs` WHERE `logged_at` < ?;
--   SELECT COUNT(*) FROM `identity_api_call_logs` WHERE `created_at` < ?;
--   SELECT COUNT(*) FROM `notification_message_logs`
--     WHERE `created_at` < ? AND `channel` = 'sms';
--   SELECT COUNT(*) FROM `notification_message_logs`
--     WHERE `created_at` < ? AND `channel` = 'email';
--   SELECT COUNT(*) FROM `platform_schedule_run_logs` WHERE `created_at` < ?;
--
-- 容量守卫的查询**也不登记**：它读 `information_schema.tables`，而 sqlc 的
-- schema 只包含 `db/migrations` 里的应用表——`information_schema` 在它看来
-- 是不存在的 schema（`sqlc generate` 会报 `schema "information_schema"
-- does not exist`）。`cmd/adapter/database.go` 的 `tableMetricsSQL` 同样是
-- 手写的，本域沿用同一做法。
--
-- 等价 SQL（供人工复核）：
--
--   SELECT COALESCE(SUM(COALESCE(data_length, 0) + COALESCE(index_length, 0)), 0)
--   FROM information_schema.tables
--   WHERE table_schema = DATABASE()
--     AND table_name = ?;          -- 表名作为**过滤值**参数化（不进 FROM）
