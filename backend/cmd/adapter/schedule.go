package adapter

// 定时任务运行台账（platform_schedule_task_runs）的持久化适配器。
//
// # 对应关系
//
//	ScheduleRepo → schedule.Repository
//	              （LastRunIDs / RunsByIDs / ConsecutiveFailures /
//	               ListRunsForTask / CountRunsForTask / ActiveRunForTask /
//	               ReclaimStale / CreateManualRun / FailQueuedRun / GetRun /
//	               AutomationSettings）
//
// # SQL 来源
//
// 语句登记在 `db/queries/platform/schedule.sql`（供协调者统一跑 sqlc generate）。
// 本文件与同批其它适配器一致：用**逐字等价**的手写参数化 SQL，这样在
// `db/gen` 重新生成之前代码也能编译与测试；生成物落地后可逐条替换为
// `dbgen.Queries` 调用而不改变行为。`AutomationSettings` 复用
// `platform_settings`（已在 `db/queries/platform/settings.sql` 登记过
// 按分组查询，但生成物的行类型不带「表不存在」的区分，因此这里也手写）。
//
// # 列裁剪（与域模型的契约）
//
// 读语句**只选** schedule.RunRecord 声明的列，绝不选：
//
//	summary          可能含任务内部参数
//	rule_description 排障用，契约未声明
//	source / queue / manual_retry_* / updated_at  同上
//
// 多回一列不会报错，只会让「响应里有而契约没写」的字段悄悄出现——
// 这类漂移在审查里最难发现，所以用列清单钉死。
//
// # 时间口径
//
// 台账是 `DATETIME(3)`，驱动按 DSN 的 `loc=UTC` 解析。本文件所有时间参数
// 与返回值都按 UTC 处理（`now.UTC()` 在写入前显式调用）：
// 传本地时区进去会被驱动当成 UTC 字面值，表现为「写入时刻偏移 8 小时」。
//
// # 空 slice 的安全降级
//
// `RunsByIDs` / `ListRunsForTask` 收到空 ids / 空状态集合时**不发 SQL**，
// 直接返回空结果。理由：拼接 `IN ()` 是语法错误，而 sqlc 对空 slice 的
// 处理（`IN (NULL)`）虽然安全，手写实现没有那层生成逻辑，必须自己兜住。
//
// # 表不存在
//
// `AutomationSettings` 在 `platform_settings` 尚未迁移时返回
// `schedule.ErrSettingsUnavailable`（MySQL 1146），而不是空 map——
// 语义差别见该哨兵的注释。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/schedule"
)

// errScheduleRepoNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var errScheduleRepoNotReady = errors.New(
	"adapter: 定时任务台账仓储未初始化（请用 NewScheduleRepo 构造）")

// scheduleRunColumns 是 RunRecord 的列清单。
//
// 抽成常量而不是在每条语句里重复：列清单一旦在两条语句间分叉，
// 同一个 RunRecord 就会在不同路径上被填进不同的值（scan 目标错位），
// 而这类错误不会报错——只会让列表里的 status 与详情里的 status 不一致。
const scheduleRunColumns = `id, task_key, status, attempt, duration_ms, error_msg,
       queued_at, started_at, finished_at, created_at`

// ScheduleRepo 实现 `schedule.Repository`。
//
// 只持有 `*sql.DB`（不持有 `*dbgen.Queries`）：本文件全部语句都是手写的，
// 在生成物落地前持有 Queries 只会是一块死字段。生成物落地后本文件逐条
// 替换为 `dbgen.Queries` 调用时再引入。
type ScheduleRepo struct {
	db *sql.DB
}

// NewScheduleRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewScheduleRepo(db *sql.DB) (*ScheduleRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（ScheduleRepo）")
	}
	return &ScheduleRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ schedule.Repository = (*ScheduleRepo)(nil)

// ready 报告适配器是否已构造。
func (r *ScheduleRepo) ready() error {
	if r == nil || r.db == nil {
		return errScheduleRepoNotReady
	}
	return nil
}

// LastRunIDs 返回每个任务的最近一条运行记录 id。
//
// 一次分组查询取回全部任务（19 个任务一次往返），调用方再按 id 批量回读。
func (r *ScheduleRepo) LastRunIDs(ctx context.Context) (map[string]uint64, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	const query = `SELECT task_key, MAX(id) AS last_run_id
FROM platform_schedule_task_runs
GROUP BY task_key`
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询各任务最近运行 id 失败: %w", err)
	}
	defer closeRows(rows, "LastRunIDs")
	out := make(map[string]uint64)
	for rows.Next() {
		var (
			key string
			id  uint64
		)
		if err := rows.Scan(&key, &id); err != nil {
			return nil, fmt.Errorf("adapter: 扫描最近运行 id 失败: %w", err)
		}
		out[key] = id
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历最近运行 id 失败: %w", err)
	}
	return out, nil
}

// RunsByIDs 按 id 批量取运行记录。
func (r *ScheduleRepo) RunsByIDs(ctx context.Context, ids []uint64) ([]schedule.RunRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []schedule.RunRecord{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	query := `SELECT ` + scheduleRunColumns + `
FROM platform_schedule_task_runs
WHERE id IN (` + placeholders + `)`
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 批量查询运行记录失败: %w", err)
	}
	defer closeRows(rows, "RunsByIDs")
	return scanScheduleRuns(rows)
}

// ConsecutiveFailures 返回每个任务「末尾连续失败」的次数。
func (r *ScheduleRepo) ConsecutiveFailures(ctx context.Context) (map[string]int, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	const query = `SELECT r.task_key, COUNT(*) AS consecutive_failures
FROM platform_schedule_task_runs AS r
WHERE r.status = 'failed'
  AND r.id > COALESCE((
        SELECT MAX(x.id) FROM platform_schedule_task_runs AS x
        WHERE x.task_key = r.task_key AND x.status <> 'failed'
      ), 0)
GROUP BY r.task_key`
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("adapter: 统计连续失败失败: %w", err)
	}
	defer closeRows(rows, "ConsecutiveFailures")
	out := make(map[string]int)
	for rows.Next() {
		var (
			key   string
			count int
		)
		if err := rows.Scan(&key, &count); err != nil {
			return nil, fmt.Errorf("adapter: 扫描连续失败失败: %w", err)
		}
		out[key] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历连续失败失败: %w", err)
	}
	return out, nil
}

// ListRunsForTask 按任务键分页取运行记录（id 倒序）。
//
// dbStatuses 为空表示不筛状态（走无 IN 的那条语句，避免 `IN (NULL)` 的
// 空集语义把「不筛」变成「筛掉全部」）。
func (r *ScheduleRepo) ListRunsForTask(
	ctx context.Context, taskKey string, dbStatuses []string, limit, offset int,
) ([]schedule.RunRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	lim, ok := toInt32(limit)
	if !ok {
		return nil, fmt.Errorf("adapter: limit %d 超出 int32 范围", limit)
	}
	off, ok := toInt32(offset)
	if !ok {
		return nil, fmt.Errorf("adapter: offset %d 超出 int32 范围", offset)
	}
	var (
		query string
		args  []any
	)
	if len(dbStatuses) == 0 {
		query = `SELECT ` + scheduleRunColumns + `
FROM platform_schedule_task_runs
WHERE task_key = ?
ORDER BY id DESC
LIMIT ? OFFSET ?`
		args = []any{taskKey, lim, off}
	} else {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(dbStatuses)), ",")
		query = `SELECT ` + scheduleRunColumns + `
FROM platform_schedule_task_runs
WHERE task_key = ?
  AND status IN (` + placeholders + `)
ORDER BY id DESC
LIMIT ? OFFSET ?`
		args = make([]any, 0, len(dbStatuses)+3)
		args = append(args, taskKey)
		for _, s := range dbStatuses {
			args = append(args, s)
		}
		args = append(args, lim, off)
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询运行记录失败: %w", err)
	}
	defer closeRows(rows, "ListRunsForTask")
	return scanScheduleRuns(rows)
}

// CountRunsForTask 统计条数，WHERE 与 ListRunsForTask 逐字一致。
func (r *ScheduleRepo) CountRunsForTask(
	ctx context.Context, taskKey string, dbStatuses []string,
) (int, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	var (
		query string
		args  []any
	)
	if len(dbStatuses) == 0 {
		query = `SELECT COUNT(*) FROM platform_schedule_task_runs WHERE task_key = ?`
		args = []any{taskKey}
	} else {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(dbStatuses)), ",")
		query = `SELECT COUNT(*)
FROM platform_schedule_task_runs
WHERE task_key = ?
  AND status IN (` + placeholders + `)`
		args = make([]any, 0, len(dbStatuses)+1)
		args = append(args, taskKey)
		for _, s := range dbStatuses {
			args = append(args, s)
		}
	}
	var total int
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计运行记录失败: %w", err)
	}
	return total, nil
}

// ActiveRunForTask 返回该任务未结束的最新一条记录；没有则 nil。
func (r *ScheduleRepo) ActiveRunForTask(ctx context.Context, taskKey string) (*schedule.RunRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	query := `SELECT ` + scheduleRunColumns + `
FROM platform_schedule_task_runs
WHERE task_key = ?
  AND status IN ('queued', 'running')
ORDER BY id DESC
LIMIT 1`
	rows, err := r.db.QueryContext(ctx, query, taskKey)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询活跃运行记录失败: %w", err)
	}
	defer closeRows(rows, "ActiveRunForTask")
	recs, err := scanScheduleRuns(rows)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}
	return &recs[0], nil
}

// ReclaimStale 把租约超时仍未结束的记录收敛为 failed，返回回收条数。
//
// 截止时刻 = now - leaseSeconds，且下限 60 秒（与旧系统 `max(60, …)` 一致）：
// 更短的租约会把正常执行误判为陈旧。
func (r *ScheduleRepo) ReclaimStale(
	ctx context.Context, taskKey string, leaseSeconds int, now time.Time,
) (int, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	lease := leaseSeconds
	if lease < 60 {
		lease = 60
	}
	cutoff := now.UTC().Add(-time.Duration(lease) * time.Second)
	const query = `UPDATE platform_schedule_task_runs
SET status = 'failed', error_msg = ?, finished_at = ?, updated_at = ?
WHERE task_key = ?
  AND status IN ('queued', 'running')
  AND COALESCE(updated_at, queued_at, started_at, created_at) <= ?`
	res, err := r.db.ExecContext(ctx, query,
		reclaimErrorText, now.UTC(), now.UTC(), taskKey, cutoff)
	if err != nil {
		return 0, fmt.Errorf("adapter: 回收陈旧运行记录失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取回收行数失败: %w", err)
	}
	return int(n), nil
}

// reclaimErrorText 是回收时写入的失败原因（与旧系统文案一致）。
const reclaimErrorText = "运行租约超时，未自动重跑；请确认业务副作用后再触发"

// CreateManualRun 插入一条 queued 的人工触发记录，返回新行 id。
//
// summary 只写触发者 ID：用于追溯「谁点的」，不含任何请求参数
// （本端点没有请求体）。JSON 编码失败不可能发生（只有整数），
// 但仍处理错误——`{}` 兜底比 write 一个空串进 JSON 列更安全。
func (r *ScheduleRepo) CreateManualRun(ctx context.Context, in schedule.ManualRunInput) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	summary, err := json.Marshal(map[string]uint64{"admin_user_id": in.AdminID})
	if err != nil {
		return 0, fmt.Errorf("adapter: 编码运行记录 summary 失败: %w", err)
	}
	const query = `INSERT INTO platform_schedule_task_runs (
  task_key, task_name, rule_description, source, queue, status, attempt,
  summary, queued_at, created_at, updated_at
) VALUES (?, ?, '手动触发', 'manual_trigger', ?, 'queued', 1, ?, ?, ?, ?)`
	now := in.Now.UTC()
	res, err := r.db.ExecContext(ctx, query,
		in.TaskKey, in.TaskName, in.Queue, summary, now, now, now)
	if err != nil {
		return 0, fmt.Errorf("adapter: 创建运行记录失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取新运行记录 id 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 新建运行记录返回非正数 id（%d）", id)
	}
	return uint64(id), nil
}

// FailQueuedRun 把一条 queued 记录推进到 failed（CAS）。
//
// 返回是否影响了 1 行；0 行表示记录已被别的执行方改动。
func (r *ScheduleRepo) FailQueuedRun(
	ctx context.Context, runID uint64, cause string, now time.Time,
) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	if runID == 0 {
		return false, errors.New("adapter: 运行记录 id 不能为 0")
	}
	const query = `UPDATE platform_schedule_task_runs
SET status = 'failed', error_msg = ?, finished_at = ?, updated_at = ?
WHERE id = ? AND status = 'queued'`
	res, err := r.db.ExecContext(ctx, query, truncateRunes(cause, 500), now.UTC(), now.UTC(), runID)
	if err != nil {
		return false, fmt.Errorf("adapter: 收尾运行记录失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("adapter: 读取收尾行数失败: %w", err)
	}
	return n == 1, nil
}

// GetRun 按 id 取一条记录；不存在返回 schedule.ErrTaskNotFound。
//
// 用 ErrTaskNotFound 而不是新哨兵：调用方只会拿「刚创建」的 id 来查，
// 查不到说明记录被删了——对运维而言与「这个任务的运行记录不存在」同义，
// 且 handler 已有 404 分支，不制造第三个错误类型。
func (r *ScheduleRepo) GetRun(ctx context.Context, id uint64) (*schedule.RunRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, schedule.ErrTaskNotFound
	}
	query := `SELECT ` + scheduleRunColumns + `
FROM platform_schedule_task_runs
WHERE id = ?`
	rows, err := r.db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询运行记录失败: %w", err)
	}
	defer closeRows(rows, "GetRun")
	recs, err := scanScheduleRuns(rows)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, schedule.ErrTaskNotFound
	}
	return &recs[0], nil
}

// AutomationSettings 读取某个分组下的全部平台设置。
//
// 表不存在（MySQL 1146）→ schedule.ErrSettingsUnavailable：语义见该哨兵。
func (r *ScheduleRepo) AutomationSettings(
	ctx context.Context, groupKey string,
) (map[string]string, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	const query = `SELECT item_key, item_value
FROM platform_settings
WHERE group_key = ?`
	rows, err := r.db.QueryContext(ctx, query, groupKey)
	if err != nil {
		if isMissingTable(err) {
			return nil, fmt.Errorf("%w: platform_settings: %w", schedule.ErrSettingsUnavailable, err)
		}
		return nil, fmt.Errorf("adapter: 读取平台设置失败: %w", err)
	}
	defer closeRows(rows, "AutomationSettings")
	out := make(map[string]string)
	for rows.Next() {
		var (
			key   string
			value sql.NullString
		)
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("adapter: 扫描平台设置失败: %w", err)
		}
		if value.Valid {
			out[key] = value.String
		} else {
			out[key] = ""
		}
	}
	if err := rows.Err(); err != nil {
		if isMissingTable(err) {
			return nil, fmt.Errorf("%w: platform_settings: %w", schedule.ErrSettingsUnavailable, err)
		}
		return nil, fmt.Errorf("adapter: 遍历平台设置失败: %w", err)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 扫描
// ─────────────────────────────────────────────────────────────

// scanScheduleRuns 把一个结果集读成 RunRecord 切片。
//
// 列顺序必须与 `scheduleRunColumns` 逐字一致；nullable 列用 sql.Null*
// 接住再转换——直接扫进指针在 NULL 上会报错。
func scanScheduleRuns(rows *sql.Rows) ([]schedule.RunRecord, error) {
	out := make([]schedule.RunRecord, 0, 8)
	for rows.Next() {
		var (
			rec        schedule.RunRecord
			attempt    uint16
			durationMS sql.NullInt64
			errMsg     sql.NullString
			queuedAt   sql.NullTime
			startedAt  sql.NullTime
			finishedAt sql.NullTime
		)
		if err := rows.Scan(
			&rec.ID, &rec.TaskKey, &rec.RawStatus, &attempt, &durationMS, &errMsg,
			&queuedAt, &startedAt, &finishedAt, &rec.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("adapter: 扫描运行记录失败: %w", err)
		}
		rec.Attempt = int(attempt)
		// 台账 CHECK 保证 attempt ≥ 1，但历史行或手工改库可能写 0；
		// 对外展示 0 会让「第一次尝试」变成「不存在的第 0 次」。
		if rec.Attempt < 1 {
			rec.Attempt = 1
		}
		if durationMS.Valid {
			v := durationMS.Int64
			rec.DurationMS = &v
		}
		if errMsg.Valid {
			rec.Error = errMsg.String
		}
		rec.QueuedAt = utcNullTimePtr(queuedAt)
		rec.StartedAt = utcNullTimePtr(startedAt)
		rec.FinishedAt = utcNullTimePtr(finishedAt)
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历运行记录失败: %w", err)
	}
	return out, nil
}

// closeRows 关闭结果集并把关闭错误记进日志（不覆盖主流程错误）。
//
// 不在签名里返回错误：database/sql 的 Rows.Close 在正常读完后再调用
// 几乎不会失败，而它一旦失败也意味着「连接状态可疑」，由驱动自己回收。
func closeRows(rows *sql.Rows, op string) {
	if rows == nil {
		return
	}
	if err := rows.Close(); err != nil {
		slog.Warn("schedule: close rows failed", slog.String("op", op), slog.String("error", err.Error()))
	}
}

// utcNullTimePtr 把 sql.NullTime 转成 UTC 的 *time.Time。
//
// 不复用 content.go 的 nullTimePtr：那个保留数据库原样（驱动已按 DSN 的
// loc=UTC 解析），而本域的契约要求所有时刻显式 UTC——两层保证都写出来，
// 将来有人改 DSN 时这里仍然正确。
func utcNullTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	u := v.Time.UTC()
	return &u
}
