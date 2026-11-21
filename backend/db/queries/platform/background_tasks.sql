-- 通用后台任务（platform_background_tasks）读写。
--
-- 设计依据：000043_platform_background_tasks.up.sql 的建表注释。
--
-- # 为什么查询里不出现「按 kind 分表」
--
-- 所有异步操作共用一张表。`kind` 是过滤维度，不是分表依据——
-- 分表会让「我最近发起的所有任务」这类跨类型查询变成 UNION。

-- name: CreateBackgroundTask :execresult
-- 创建任务。`dedupe_key` 可为 NULL（不去重）。
--
-- 唯一键 `uk_dedupe_active` 只在「未完成」时生效（生成列把
-- completed/failed 折叠成 NULL），因此重复创建已完成的同 key 任务是允许的。
INSERT INTO platform_background_tasks (
  kind, status, progress_percent, payload_json, dedupe_key,
  created_by_type, created_by_id
) VALUES (?, 'pending', 0, ?, ?, ?, ?);

-- name: GetBackgroundTask :one
-- **必须包含 payload_json 与 dedupe_key**：worker 按 payload 执行任务，
-- 少了这两列会让任务「领到了但不知道该做什么」。
SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       dedupe_key, created_by_type, created_by_id, started_at, finished_at, created_at
FROM platform_background_tasks
WHERE id = ?;

-- name: FindActiveBackgroundTaskByDedupe :one
-- 「同 key 的未完成任务」——用于「正在扫描中，请稍后」这类响应。
--
-- **空去重键返回 0 行**（不是「匹配所有同 kind 的未完成任务」）：
-- 生成列在 dedupe_key IS NULL 时为 NULL，而 `NULL = ...` 恒为 NULL。
-- 语义上「不去重」= 没有「活动任务」可复用，调用方应当新建。
-- 用 sqlc.arg 给两个参数起名：`CONCAT(?, ':', ?)` 会被生成成
-- CONCAT / CONCAT_2 这种无法阅读的字段名，且顺序容易搞错。
SELECT id, kind, status, progress_percent, created_at
FROM platform_background_tasks
WHERE dedupe_active = CONCAT(sqlc.arg('dedupe_key'), ':', sqlc.arg('kind'))
LIMIT 1;

-- name: ListBackgroundTasksByCreator :many
-- 「我的任务」列表。按创建时间倒序，分页。
SELECT id, kind, status, progress_percent, payload_json, error, dedupe_key,
       created_at, finished_at
FROM platform_background_tasks
WHERE created_by_type = ? AND created_by_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountBackgroundTasksByCreator :one
SELECT COUNT(*) FROM platform_background_tasks
WHERE created_by_type = ? AND created_by_id = ?;

-- name: ClaimPendingBackgroundTask :execrows
-- worker 认领一个待执行任务。
--
-- **带 `status = 'pending'` 条件**：两个 worker 同时认领同一条时，
-- 只有一个能拿到 RowsAffected=1。不加这个条件会重复执行任务
-- （例如重复备份、重复清理日志）。
--
-- 上层应当先 `SELECT ... FOR UPDATE SKIP LOCKED` 取候选 id 再调本语句；
-- 本语句自身也带条件，是第二道防线。
UPDATE platform_background_tasks
SET status = 'running', started_at = ?, progress_percent = 0
WHERE id = ? AND status = 'pending';

-- name: UpdateBackgroundTaskProgress :execrows
-- 更新进度。只在 running 状态可更新——已失败的任务不该被 worker 写回进度。
UPDATE platform_background_tasks
SET progress_percent = ?
WHERE id = ? AND status = 'running';

-- name: CompleteBackgroundTask :execrows
-- 标记完成。`finished_at` 与 status 必须同时写（有 CHECK 约束保证一致）。
UPDATE platform_background_tasks
SET status = 'completed', progress_percent = 100, result_json = ?, finished_at = ?
WHERE id = ? AND status = 'running';

-- name: FailBackgroundTask :execrows
-- 标记失败。error 截断到 500（列宽），避免长堆栈写不进去。
UPDATE platform_background_tasks
SET status = 'failed', error = LEFT(?, 500), result_json = ?, finished_at = ?
WHERE id = ? AND status = 'running';

-- name: CountStaleRunningTasks :one
-- 卡死检测：running 但 started_at 早于阈值的任务数。
--
-- 用 COUNT 而不是列表：告警只需要知道「有几条卡住」，
-- 具体是哪些可以再查。这个查询会被定时任务高频调用。
SELECT COUNT(*) FROM platform_background_tasks
WHERE status = 'running' AND started_at < ?;

-- name: ListClaimableBackgroundTaskIDs :many
-- worker 取候选任务。
--
-- **`FOR UPDATE SKIP LOCKED` 不可省**：多个 worker 并发轮询时，
-- 不加它会让它们取到同一批 id，然后逐个 `Claim` 失败重试——浪费一整轮。
-- 加上之后，第一个 worker 锁住的行对其它 worker 直接跳过。
--
-- 调用方应在同一事务里：先本查询取 id（加锁），再 `ClaimPendingBackgroundTask`，
-- 然后提交。事务边界覆盖「取候选 + 认领」两步，锁才会生效到认领完成。
SELECT id FROM platform_background_tasks
WHERE status = 'pending'
ORDER BY created_at ASC
LIMIT ?
FOR UPDATE SKIP LOCKED;
