package adapter

// 调度队列作业（platform_outbox）的持久化适配器。
//
// # 对应关系
//
//	ScheduleQueueRepo → schedulequeue.Repository
//	                    （List / Count / Get / Retry）
//
// # SQL 来源
//
// 语句登记在 `db/queries/platform/schedule_queue_jobs.sql`（供协调者统一跑
// sqlc generate）。本文件用**逐字等价**的手写参数化 SQL——与本批其它适配器
// 一致，这样在 `db/gen` 重新生成之前代码也能编译与测试。
//
// # 为什么数据源是 platform_outbox
//
// 见 `internal/platform/schedulequeue/model.go` 文件头：新库没有 Laravel 的
// `jobs` / `failed_jobs`，等价物是事务性发件箱 `platform_outbox`。
//
// # 两条读路径（不筛状态 / 按状态集合筛）
//
// 不用 `(? = '' OR status IN (...))` 一条顶两条：sqlc 的 MySQL 引擎对
// 「可选 IN 列表」的类型推断不稳（`sqlc.slice` 在 OR 常量表达式里会被推成
// 不可比较的类型），而且列表与计数必须**逐字同 WHERE**——两条独立的语句
// 更容易保持一一对应（各自由测试钉死）。与 `db/queries/platform/schedule.sql`
// 同一手法。
//
// # 空集合的安全降级
//
// `List` / `Count` 收到空状态集合时**走不筛状态那条**，而不是发
// `IN ()`（语法错误）或 `IN (NULL)`（恒空集，会把「不筛」变成「筛掉全部」）。
//
// # 重试的 CAS
//
// `Retry` 是条件更新（`WHERE id=? AND status IN ('failed','dead')`），
// 返回 `RowsAffected == 1`。状态不符时是「成功执行、影响 0 行」——
// 只判 error 会让两个管理员并发重试都认为成功。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/schedulequeue"
)

// errScheduleQueueRepoNotReady 是零值适配器被调用时的错误。
var errScheduleQueueRepoNotReady = errors.New(
	"adapter: 队列作业仓储未初始化（请用 NewScheduleQueueRepo 构造）")

// scheduleQueueColumns 是 `schedulequeue.Record` 的列清单（顺序与 scan 一一对应）。
//
// 抽成常量而不是在四条语句里重复：列清单一旦分叉，同一条作业就会在不同
// 路径上被填进不同的值（scan 目标错位），而这类错误不会报错。
//
// 刻意不选 payload / claim_token / trace_id / updated_at（见 SQL 文件头）。
const scheduleQueueColumns = `id, event_type, aggregate_type, status, attempts, next_attempt_at,
       last_error, created_at`

// ScheduleQueueRepo 实现 `schedulequeue.Repository`。
type ScheduleQueueRepo struct {
	db *sql.DB
}

// NewScheduleQueueRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewScheduleQueueRepo(db *sql.DB) (*ScheduleQueueRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（ScheduleQueueRepo）")
	}
	return &ScheduleQueueRepo{db: db}, nil
}

// 编译期断言。
var _ schedulequeue.Repository = (*ScheduleQueueRepo)(nil)

// ready 报告适配器是否已构造。
func (r *ScheduleQueueRepo) ready() error {
	if r == nil || r.db == nil {
		return errScheduleQueueRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 读路径
// ─────────────────────────────────────────────────────────────

// List 按筛选分页取作业（id 倒序）。
func (r *ScheduleQueueRepo) List(
	ctx context.Context, f schedulequeue.Filter, limit, offset int,
) ([]schedulequeue.Record, error) {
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
	where, args := buildScheduleQueueWhere(f)
	query := "SELECT " + scheduleQueueColumns + `
FROM platform_outbox
` + where + `
ORDER BY id DESC
LIMIT ? OFFSET ?`
	args = append(args, lim, off)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询队列作业失败: %w", err)
	}
	defer closeRows(rows, "ScheduleQueue.List")
	return scanScheduleQueueRows(rows)
}

// Count 统计条数（WHERE 与 List 逐字一致）。
func (r *ScheduleQueueRepo) Count(ctx context.Context, f schedulequeue.Filter) (int, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	where, args := buildScheduleQueueWhere(f)
	query := "SELECT COUNT(*)\nFROM platform_outbox\n" + where
	var total int
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计队列作业失败: %w", err)
	}
	return total, nil
}

// buildScheduleQueueWhere 构造 WHERE 子句与参数。
//
// 列表与计数**必须**共用这一个函数：两处手写同样的 WHERE 是「最后一页为空」
// 与「total 与 list 不符」的经典来源。
func buildScheduleQueueWhere(f schedulequeue.Filter) (string, []any) {
	// queue 过滤：空串表示不筛（`(? = '' OR aggregate_type = ?)` 在
	// aggregate_type 上不是索引前缀时仍会全表扫，但 outbox 是追加型小表，
	// 且 status 索引前缀通常已经大幅收窄）。
	where := `WHERE (? = '' OR aggregate_type = ?)`
	args := []any{f.Queue, f.Queue}

	statuses := f.DBStatuses()
	if len(statuses) == 0 {
		return where, args
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")
	where += "\n  AND status IN (" + placeholders + ")"
	for _, s := range statuses {
		args = append(args, s)
	}
	return where, args
}

// Get 按 id 取一条；不存在返回 `schedulequeue.ErrJobNotFound`。
func (r *ScheduleQueueRepo) Get(ctx context.Context, id uint64) (*schedulequeue.Record, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, schedulequeue.ErrJobNotFound
	}
	query := "SELECT " + scheduleQueueColumns + `
FROM platform_outbox
WHERE id = ?`
	rows, err := r.db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询队列作业失败: %w", err)
	}
	defer closeRows(rows, "ScheduleQueue.Get")
	recs, err := scanScheduleQueueRows(rows)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, schedulequeue.ErrJobNotFound
	}
	return &recs[0], nil
}

// ─────────────────────────────────────────────────────────────
// 重试
// ─────────────────────────────────────────────────────────────

// Retry 把 failed / dead 的作业重置为 pending。
//
// 返回 false 表示状态不符（或行不存在），由用例层回查区分 404 / 409。
func (r *ScheduleQueueRepo) Retry(ctx context.Context, id uint64, now time.Time) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	if id == 0 {
		return false, nil
	}
	const query = `UPDATE platform_outbox
SET status = 'pending',
    attempts = 0,
    next_attempt_at = ?,
    last_error = NULL,
    claimed_at = NULL,
    claim_token = NULL,
    updated_at = ?
WHERE id = ?
  AND status IN ('failed', 'dead')`
	// 时间统一 UTC：驱动按 DSN 的 loc=UTC 解释时间参数，
	// 传本地时区进去会被当成 UTC 字面值（表现为「重试后要等 8 小时才被取走」）。
	ts := now.UTC()
	res, err := r.db.ExecContext(ctx, query, ts, ts, id)
	if err != nil {
		return false, fmt.Errorf("adapter: 重试队列作业失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("adapter: 读取重试行数失败: %w", err)
	}
	return n == 1, nil
}

// ─────────────────────────────────────────────────────────────
// 扫描
// ─────────────────────────────────────────────────────────────

// scanScheduleQueueRows 把结果集读成 Record 切片。
//
// 列顺序必须与 `scheduleQueueColumns` 逐字一致；nullable 列用 sql.Null*
// 接住再转换——直接扫进指针在 NULL 上会报错。
func scanScheduleQueueRows(rows *sql.Rows) ([]schedulequeue.Record, error) {
	out := make([]schedulequeue.Record, 0, 8)
	for rows.Next() {
		var (
			rec         schedulequeue.Record
			attempts    uint32
			nextAttempt sql.NullTime
			lastError   sql.NullString
			createdAt   sql.NullTime
		)
		if err := rows.Scan(
			&rec.ID, &rec.EventType, &rec.Aggregate, &rec.RawStatus, &attempts,
			&nextAttempt, &lastError, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("adapter: 扫描队列作业失败: %w", err)
		}
		rec.Attempts = attempts
		if nextAttempt.Valid {
			rec.NextAttempt = nextAttempt.Time.UTC()
		}
		if lastError.Valid {
			rec.LastError = lastError.String
		}
		if createdAt.Valid {
			rec.CreatedAt = createdAt.Time.UTC()
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历队列作业失败: %w", err)
	}
	return out, nil
}
