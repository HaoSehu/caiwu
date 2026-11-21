-- 调度队列作业（platform_outbox）的管理端只读查询与重试。
--
-- 对应端点（相对 /api/v1，全部要求管理端令牌）：
--
--   GET  /admin/schedule_queue_jobs                adminListScheduleQueueJobs
--   POST /admin/schedule_queue_jobs/{id}/retry     adminRetryScheduleQueueJob
--
-- # 为什么数据源是 platform_outbox 而不是 Laravel 的 jobs 表
--
-- 旧系统读 Laravel 队列的 `jobs` / `failed_jobs`。新库没有这两张表——
-- 它们由 Laravel 队列驱动维护，Go 侧不存在同一个消费进程。
-- 新库的等价物是 `platform_outbox`（000031）：事务性发件箱，
-- 与业务同事务写入、异步投递、失败退避、可转 dead。
--
-- 字段映射与状态映射见 `internal/platform/schedulequeue/model.go` 文件头。
--
-- # 列裁剪
--
-- 读语句**只选** model.go 的 Record 声明的列，绝不选：
--
--   payload         事件内容（可能含用户 ID、金额），契约未声明
--   claim_token     claim 内部凭据
--   trace_id        排障用，契约未声明
--   updated_at      同上
--
-- 多回一列不会报错，只会让「响应里有而契约没写」的字段悄悄出现——
-- 这类漂移在审查里最难发现，所以用列清单钉死。
--
-- # status 筛选为什么用 `IN (sqlc.slice(...))`
--
-- 契约的 `failed` 必须展开成 `('failed','dead')`（dead 是「重试耗尽的
-- 失败」，折叠显示成 failed）。展开在 Go 侧完成（`Status.DBStatuses()`），
-- SQL 只接一个状态集合——把「哪些台账状态属于 failed」这条知识留在域层。
--
-- # queue 为什么映射到 aggregate_type
--
-- 契约的 `?queue=` 是粗粒度过滤（「看所有账单相关作业」）。
-- `event_type` 太细（`invoice.paid` / `invoice.refunded` 各算一个），
-- `aggregate_type` 恰好是那个分组维度。

-- name: ListScheduleQueueJobsAllStatuses :many
-- 不筛状态（statuses 为空时走这条）。
SELECT id, event_type, aggregate_type, status, attempts, next_attempt_at,
       last_error, created_at
FROM platform_outbox
WHERE (sqlc.arg(queue) = '' OR aggregate_type = sqlc.arg(queue))
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountScheduleQueueJobsAllStatuses :one
-- 与 ListScheduleQueueJobsAllStatuses **逐字同 WHERE**。
SELECT COUNT(*)
FROM platform_outbox
WHERE (sqlc.arg(queue) = '' OR aggregate_type = sqlc.arg(queue));

-- name: ListScheduleQueueJobs :many
-- 按台账状态集合筛选（调用方保证 statuses 非空）。
--
-- 空 slice 会被 sqlc 生成为 `IN (NULL)`，结果恒为空集——这是**安全**的
-- 降级（不会误返回全部）；调用方应走 AllStatuses 那条。
SELECT id, event_type, aggregate_type, status, attempts, next_attempt_at,
       last_error, created_at
FROM platform_outbox
WHERE (sqlc.arg(queue) = '' OR aggregate_type = sqlc.arg(queue))
  AND status IN (sqlc.slice('statuses'))
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountScheduleQueueJobs :one
-- 与 ListScheduleQueueJobs **逐字同 WHERE**。
SELECT COUNT(*)
FROM platform_outbox
WHERE (sqlc.arg(queue) = '' OR aggregate_type = sqlc.arg(queue))
  AND status IN (sqlc.slice('statuses'));

-- name: GetScheduleQueueJob :one
-- 按 id 取一条；不存在返回 sql.ErrNoRows。
SELECT id, event_type, aggregate_type, status, attempts, next_attempt_at,
       last_error, created_at
FROM platform_outbox
WHERE id = ?;

-- name: RetryScheduleQueueJob :execrows
-- 把 failed / dead 的记录重置为 pending。
--
-- 四个列必须同时写：
--   status          → pending
--   attempts        → 0    保留会让下一次失败立刻撞上重试上限
--   next_attempt_at → 现在  否则要等退避到期才会被取走
--   last_error      → NULL 上一次的失败原因不再是这条记录的当前状态
--
-- `claimed_at` / `claim_token` 也必须清空：租约痕迹留着会让
-- 「processing 但 claimed_at 是旧的」这类判断产生歧义。
--
-- 条件 `status IN ('failed','dead')` 是唯一的安全边界：
-- 对 pending / processing 重试会与正在投递的实例竞争；
-- 对 delivered 重试是重投一条已成功的事件（纯粹的风险）。
UPDATE platform_outbox
SET status = 'pending',
    attempts = 0,
    next_attempt_at = ?,
    last_error = NULL,
    claimed_at = NULL,
    claim_token = NULL,
    updated_at = ?
WHERE id = ?
  AND status IN ('failed', 'dead');
