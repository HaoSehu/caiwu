-- 管理端 database 域的后台任务查询（platform_background_tasks）。
--
-- 设计依据：000043_platform_background_tasks.up.sql；任务状态机与
-- 去重语义见 `internal/platform/background/task.go` 与 `service.go`。
--
-- # 为什么用 payload_json 里的 op 区分「备份 / 优化 / 演练」
--
-- 表上的 kind 是**平台级闭集**（plugin_scan / plugin_upgrade / db_backup /
-- log_cleanup / media_migration），而 `background.Create` 会拒绝未登记的
-- kind；未登记的 kind 又永远没有 worker 认领（task.go：「新增类型必须同时
-- ①在此登记 ②让对应域的 worker 按该 kind 轮询」）。
--
-- 本批的边界不允许改 `internal/platform/background` 包，因此数据库域的
-- 三类任务都落在 `kind = 'db_backup'` 上，用 payload 的 `op` 区分：
--
--   op = 'backup'        全量备份
--   op = 'optimize'      OPTIMIZE TABLE
--   op = 'restore_drill' 恢复演练
--
-- 代价是**每一条「这是不是备份」的判断都必须带 op 条件**：
-- `JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup'`。
-- 少写一次，一次 OPTIMIZE 就会出现在备份列表里，甚至可以被「校验 / 下载」。
-- 新增 `db_optimize` / `db_restore_drill` kind 需要改 background 包
-- （每类一个常量 + 一个 Valid 分支），已记入交付回执的 coordinatorTodo。
--
-- # 为什么 WHERE 里允许 `(? = '' OR status = ?)` 这种 OR
--
-- 与 `db/queries/platform/archive.sql` 刻意拆成两条语句不同：那里 channel
-- 是**索引前缀**，OR 会让索引失效；这里索引前缀是常量 `kind = 'db_backup'`
-- （命中 idx_kind_created），status 只是回表后的残余过滤，行数在万级以内，
-- OR 常量不会带来可见代价。拆成四条语句反而让「列表与计数的 WHERE 必须
-- 逐字一致」多出两处可以漂移的地方。
--
-- # 时间为什么统一存 RFC 3339 字符串
--
-- 校验 / 演练时刻写在 `result_json` 里（表上没有对应列）。JSON 数字与布尔
-- 在不同 MySQL 版本、不同驱动参数类型下会落成 `1/0` 或 `true/false`，读侧
-- 一旦按错形状解析就会静默丢字段。字符串没有这个歧义，Go 侧只做一次
-- `time.Parse(time.RFC3339, ...)`。

-- name: ListDatabaseBackupTasks :many
-- 备份列表：只含 op='backup' 的任务（优化与演练不会出现在这里）。
SELECT id, status, progress_percent, payload_json, result_json, error,
       created_at, finished_at
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup'
  AND (sqlc.arg(status) = '' OR status = sqlc.arg(status))
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountDatabaseBackupTasks :one
-- 与 ListDatabaseBackupTasks **逐字同 WHERE**（否则最后一页会空/越界仍有数据）。
SELECT COUNT(*)
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup'
  AND (sqlc.arg(status) = '' OR status = sqlc.arg(status));

-- name: GetDatabaseTask :one
-- 按 ID 取**数据库维护任务**（kind 限定，op 不限；含 payload 与 result）。
--
-- 为什么要连 payload 一起取：
--   1. `background.Task` 的 Get 不选 payload_json，而校验 / 演练 / 下载
--      必须先看 op 才知道这个 ID 是不是一次备份；
--   2. 去重复用的返回路径（background.Create 命中已存在任务）里 Payload
--      也是 nil，服务层需要回读才能判断 op 是否一致。
--
-- 不是 db_backup 任务（或不存在）时返回 sql.ErrNoRows——上层按 404 处理，
-- 不区分「不存在」与「不是本域任务」：对外暴露这个差别等于提供 ID 枚举。
SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       created_by_type, created_by_id, started_at, finished_at, created_at
FROM platform_background_tasks
WHERE id = sqlc.arg(id)
  AND kind = 'db_backup';

-- name: FindActiveDatabaseTask :one
-- 取**当前未完成**的数据库维护任务（pending / running），按 ID 倒序。
--
-- 用途：数据库维护的**单飞**约束。全量备份、OPTIMIZE TABLE、恢复演练
-- 三者都会长时间占满 IO，且 OPTIMIZE 期间的表结构与备份导出的快照可能
-- 互相干扰，因此同一时刻只允许一个。表上的 `uk_dedupe_active` 只对
-- 「同 kind + 同 dedupe_key」生效，三类任务共用 kind=db_backup 但
-- dedupe_key 不同，唯一键拦不住跨 op 并发——这条查询是唯一的拦截点。
SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       created_at, finished_at
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND status IN ('pending', 'running')
ORDER BY id DESC
LIMIT 1;

-- name: FindDatabaseBackupTaskByDedupe :one
-- 按去重键取**最近一条**任务（不限状态）。
--
-- 用途：恢复演练的 Idempotency-Key 重放。`uk_dedupe_active` 只在未完成时
-- 生效，已完成的同 key 任务仍会被本查询找到并原样返回，从而让「同键重放」
-- 不产生第二条演练任务。备份创建**不**用它：重建备份是合法操作。
SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       created_at, finished_at
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND dedupe_key = sqlc.arg(dedupe_key)
ORDER BY id DESC
LIMIT 1;

-- name: ListRecentCompletedDatabaseBackups :many
-- 按 ID 倒序取最近完成的备份（含 result_json）。
--
-- 「最近一次完成 / 校验 / 演练」由 Go 侧在这批行上聚合，而不是三条
-- `MAX(JSON_EXTRACT(...))`：MySQL 对 JSON 提取列的聚合，sqlc 只能推导出
-- `interface{}`，读侧还得做一次脆弱的类型断言；而这里返回的列类型是确定的。
--
-- LIMIT 由服务层给出（当前 500）：保留策略把备份收敛到 10 份左右，
-- 500 行远超实际需要；即使历史行更多，「按 ID 倒序的前 N 行」也已覆盖
-- 最新状态——本查询回答的是「最近一次」，不是「全量统计」。
SELECT id, status, payload_json, result_json, error, created_at, finished_at
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND status = 'completed'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup'
ORDER BY id DESC
LIMIT ?;

-- name: MarkDatabaseBackupVerified :execrows
-- 记录「该备份的 sha256 已重新计算并通过」。
--
-- 同时写两个键：
--   `$.verified_at`    最近一次**通过**的时刻（DatabaseStatus 用它）
--   `$.last_verify_at` / `$.last_verify_ok`  最近一次**尝试**的结果
--
-- 失败走 `MarkDatabaseBackupVerifyFailed`（不写 verified_at）：
-- 把失败也写成 verified_at 会让运维把一次坏备份误读成「刚校验过、没问题」。
--
-- 条件 `status = 'completed'`：未完成的备份没有文件，不该有校验时刻。
UPDATE platform_background_tasks
SET result_json = JSON_SET(
      COALESCE(result_json, JSON_OBJECT()),
      '$.verified_at', CAST(sqlc.arg(verified_at) AS CHAR),
      '$.last_verify_at', CAST(sqlc.arg(verified_at) AS CHAR),
      '$.last_verify_ok', CAST('true' AS CHAR)
    )
WHERE id = sqlc.arg(id)
  AND status = 'completed'
  AND kind = 'db_backup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup';

-- name: MarkDatabaseBackupVerifyFailed :execrows
-- 记录「该备份最近一次校验**未通过**」。
--
-- 不写 `verified_at`（见上一条），只写最近一次尝试的时刻与原因。
-- `reason` 由适配器截断到 300 字符：它是给人看的摘要，不是完整日志。
UPDATE platform_background_tasks
SET result_json = JSON_SET(
      COALESCE(result_json, JSON_OBJECT()),
      '$.last_verify_at', CAST(sqlc.arg(verify_at) AS CHAR),
      '$.last_verify_ok', CAST('false' AS CHAR),
      '$.last_verify_error', CAST(sqlc.arg(reason) AS CHAR)
    )
WHERE id = sqlc.arg(id)
  AND status = 'completed'
  AND kind = 'db_backup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup';

-- name: MarkDatabaseBackupRestoredDrill :execrows
-- 把一次演练的结果写回**被演练的备份**。
--
-- 三个值都是字符串，原因见文件头「时间为什么统一存 RFC 3339 字符串」：
-- `last_restore_drill_ok` 存 "true"/"false"，读出后 `strconv.ParseBool`。
UPDATE platform_background_tasks
SET result_json = JSON_SET(
      COALESCE(result_json, JSON_OBJECT()),
      '$.last_restore_drill_at', CAST(sqlc.arg(drill_at) AS CHAR),
      '$.last_restore_drill_ok', CAST(sqlc.arg(drill_ok) AS CHAR)
    )
WHERE id = sqlc.arg(id)
  AND status = 'completed'
  AND kind = 'db_backup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup';
