-- 定时任务（automation）运行台账的读写。
--
-- 对应端点（相对 /api/v1，全部要求管理端令牌）：
--
--   GET  /admin/schedules                  adminListSchedules
--   POST /admin/schedules/{id}/trigger     adminTriggerSchedule
--   GET  /admin/schedules/{id}/runs        adminListScheduleRuns
--
-- # 表：platform_schedule_task_runs（000041）
--
-- 每次执行一行。契约的 `ScheduleRun` 只暴露 8 个字段，本文件的读语句
-- **只选这 8 个字段对应的列**，刻意不选：
--
--   summary        可能含任务内部参数（旧系统里甚至有去重哨兵键）
--   rule_description / source / queue / manual_retry_* / updated_at
--                  排障用，契约未声明，多回一列就多一份泄露面
--
-- # 任务清单不在这张表
--
-- 任务「有哪些、叫什么、按什么周期跑」在代码注册表（internal/platform/schedule
-- 的 registry.go），与旧系统一致——两库都没有任务定义表。
-- 因此本文件只管**运行历史**，不为「任务列表」建查询。
--
-- # 状态两套口径
--
-- 台账是六态（queued/running/success/failed/skipped/cancelled），契约是四态
-- （running/succeeded/failed/skipped）。归一化在 Go 侧（NormalizeRunStatus）；
-- 筛选时由调用方把归一状态展开成台账状态集合（DBRunStatusesFor）传进来，
-- 例如 `?status=running` → `('queued','running')`。
--
-- # 「最近一次」与「连续失败」为什么用两步查询
--
-- 各任务的最近一条记录用 `MAX(id) GROUP BY task_key` 一次取回（19 个任务一次
-- 往返，而不是 19 次单行查询），再按 id 批量回读。连续失败用相关子查询：
-- 「最近一条非 failed 记录之后有多少条 failed」。
--
-- 这两条都是**全表聚合**且没有 task_key 过滤，走 idx_task_status 的前缀；
-- 台账在真实环境里增长很慢（每个任务每天十几到几十行），全量聚合的成本
-- 远低于「每任务两次查询」的往返。若将来台账达到千万行，应改成
-- 「维护一张每任务汇总表」而不是给这里加索引——聚合语义决定了它无法只靠
-- 索引避免扫描。

-- ─────────────────────────────────────────────────────────────
-- 1. 任务列表用：各任务最近一次运行
-- ─────────────────────────────────────────────────────────────

-- name: ListScheduleLastRunIDs :many
-- 每个任务最近一条运行记录的 id（无记录的任务不出现在结果里）。
SELECT task_key, MAX(id) AS last_run_id
FROM platform_schedule_task_runs
GROUP BY task_key;

-- name: ListScheduleRunsByIDs :many
-- 按 id 批量取运行记录（用于补全「最近一次」的 status / 时间）。
--
-- 列裁剪与 ListScheduleRunsForTask 逐字一致：同一个 RunRecord 结构
-- 由两条查询填充，列清单一旦分叉，scan 目标就会静默错位。
SELECT id, task_key, status, attempt, duration_ms, error_msg,
       queued_at, started_at, finished_at, created_at
FROM platform_schedule_task_runs
WHERE id IN (sqlc.slice('ids'));

-- name: ListScheduleConsecutiveFailures :many
-- 每个任务「末尾连续失败」的次数。
--
-- 判定：id 大于「该任务最近一条非 failed 记录」的 failed 行数。
-- 从未成功过的任务（子查询命中 0 行 → COALESCE 到 0）会把全部 failed 都算进来，
-- 这正是期望语义：一个从来没成功过的任务当然处于连续失败中。
--
-- 用 id 而不是时间排序：id 单调且无时区问题；台账写入时刻可能因批量补录
-- 而乱序，按时间排序会把补录行算到错误的位置。
SELECT r.task_key, COUNT(*) AS consecutive_failures
FROM platform_schedule_task_runs AS r
WHERE r.status = 'failed'
  AND r.id > COALESCE((
        SELECT MAX(x.id) FROM platform_schedule_task_runs AS x
        WHERE x.task_key = r.task_key AND x.status <> 'failed'
      ), 0)
GROUP BY r.task_key;

-- ─────────────────────────────────────────────────────────────
-- 2. 运行记录分页（两个变体：不筛状态 / 按状态集合筛）
-- ─────────────────────────────────────────────────────────────
--
-- 为什么不用 `(? = '' OR status IN (...))` 一条顶两条：sqlc 的 MySQL 引擎
-- 对「可选 IN 列表」的类型推断不稳（`sqlc.slice` 在 OR 常量表达式里会被
-- 推成不可比较的类型），而且列表与计数必须**逐字同 WHERE**——两条独立的
-- 语句更容易保持一一对应（各自由测试钉死）。

-- name: ListScheduleRunsForTaskAllStatuses :many
-- 不筛状态的运行记录（id 倒序）。
SELECT id, task_key, status, attempt, duration_ms, error_msg,
       queued_at, started_at, finished_at, created_at
FROM platform_schedule_task_runs
WHERE task_key = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountScheduleRunsForTaskAllStatuses :one
-- 与 ListScheduleRunsForTaskAllStatuses **逐字同 WHERE**。
SELECT COUNT(*) FROM platform_schedule_task_runs WHERE task_key = ?;

-- name: ListScheduleRunsForTask :many
-- 按台账状态集合筛选的运行记录（id 倒序）。
--
-- 调用方保证 statuses 非空（空集合应走 AllStatuses 那条），
-- 但仍写成 slice：sqlc 对空 slice 生成 `IN (NULL)`，结果恒为空集——
-- 这是**安全**的降级（不会误返回全部），比手写拼接更稳。
SELECT id, task_key, status, attempt, duration_ms, error_msg,
       queued_at, started_at, finished_at, created_at
FROM platform_schedule_task_runs
WHERE task_key = ?
  AND status IN (sqlc.slice('statuses'))
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountScheduleRunsForTask :one
-- 与 ListScheduleRunsForTask **逐字同 WHERE**。
SELECT COUNT(*)
FROM platform_schedule_task_runs
WHERE task_key = ?
  AND status IN (sqlc.slice('statuses'));

-- ─────────────────────────────────────────────────────────────
-- 3. 人工触发
-- ─────────────────────────────────────────────────────────────

-- name: FindActiveScheduleRunForTask :one
-- 该任务未结束（queued / running）的最新一条记录。
--
-- 只认这两种状态作为「活跃」：retrying / dispatch_failed 在旧系统里有专门的
-- 回收与重派逻辑，而新库的约束 `ck_task_run_status` 根本没有这两态
-- （000041 的闭集是 queued/running/success/failed/skipped/cancelled）。
SELECT id, task_key, status, attempt, duration_ms, error_msg,
       queued_at, started_at, finished_at, created_at
FROM platform_schedule_task_runs
WHERE task_key = ?
  AND status IN ('queued', 'running')
ORDER BY id DESC
LIMIT 1;

-- name: CreateManualScheduleRun :execresult
-- 插入一条人工触发的运行记录（queued）。
--
-- `rule_description` 固定「手动触发」、`source` 固定 `manual_trigger`：
-- 这两列是旧系统的既有语义，管理端据此区分「心跳派发」与「人工触发」。
-- `attempt` 恒 1：人工触发是一次全新的运行，不是某条失败的续跑
-- （续跑需要 parent_run_id 与失败原因，本域没有对应端点）。
--
-- summary 只放触发者 ID（`{"admin_user_id": N}`）：用于追溯「谁点的」，
-- **不含**任何请求参数（本端点没有请求体）。
INSERT INTO platform_schedule_task_runs (
  task_key, task_name, rule_description, source, queue, status, attempt,
  summary, queued_at, created_at, updated_at
) VALUES (?, ?, '手动触发', 'manual_trigger', ?, 'queued', 1, ?, ?, ?, ?);

-- name: FailQueuedScheduleRun :execrows
-- 把一条 queued 记录推进到 failed（CAS：仅当仍为 queued）。
--
-- 带 `status = 'queued'` 条件：若执行器（将来）已经认领了它，
-- 这里必须写 0 行而不是把一条 running 记录改写成失败——
-- 那会让真实执行中的任务在台账里显示为失败，运维据此排查会走错方向。
--
-- `updated_at` 必须同时写：回收陈旧记录的判据用 COALESCE(updated_at, ...)，
-- 不写它会让一条刚收尾的记录在下次回收时被当成「更新时间仍是入账时刻」。
UPDATE platform_schedule_task_runs
SET status = 'failed', error_msg = ?, finished_at = ?, updated_at = ?
WHERE id = ? AND status = 'queued';

-- name: ReclaimStaleScheduleRuns :execrows
-- 把租约超时仍未结束的记录收敛为 failed，返回影响行数。
--
-- 判据与旧系统 `reclaimStaleRunsForTask` 一致：
--   COALESCE(updated_at, queued_at, created_at) <= 截止时刻
-- **不自动重跑**：进程是否已经产生业务副作用无法仅凭数据库判断。
--
-- 只回收 queued / running：终态行（success/failed/skipped/cancelled）不该
-- 因为「很久没动」被改写——它们是历史结论。
UPDATE platform_schedule_task_runs
SET status = 'failed', error_msg = ?, finished_at = ?, updated_at = ?
WHERE task_key = ?
  AND status IN ('queued', 'running')
  AND COALESCE(updated_at, queued_at, started_at, created_at) <= ?;

-- name: GetScheduleRun :one
-- 按 id 取一条运行记录（人工触发后回读终态用）。
SELECT id, task_key, status, attempt, duration_ms, error_msg,
       queued_at, started_at, finished_at, created_at
FROM platform_schedule_task_runs
WHERE id = ?;
