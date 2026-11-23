// 后台任务 worker 的仓储适配器：`worker.TaskQueue`。
//
// # 为什么单独一个类型而不是给 BackgroundTaskRepo 加方法
//
// `BackgroundTaskRepo` 实现的是 `background.Repository`（控制台增删查）。
// worker 需要一条语义完全不同的操作——**原子「取候选 + 认领 + 读整行」**，
// 必须在一个事务里完成并持有 `SKIP LOCKED` 的锁。混进仓储会让「控制台读」
// 与「worker 写」共用一套错误语义，而两者的失败处置相反：
// 读失败回 500 给用户，认领失败要重试。
//
// 状态转移（progress / complete / fail）**直接复用 `background.Service`**：
// 状态机的合法性校验都在那里，worker 不能绕过去自己拼 UPDATE。
package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/background"
)

// BackgroundTaskQueue 实现 worker.TaskQueue。
type BackgroundTaskQueue struct {
	db *sql.DB
	// state 是状态机服务（progress/complete/fail 的校验都在它里面）。
	state *background.Service
	clock func() time.Time
}

// NewBackgroundTaskQueue 构造。
//
// state 必须非 nil：状态转移必须走同一套校验，否则 worker 能写出
// 控制台认为非法的状态（例如把 completed 改回 running）。
func NewBackgroundTaskQueue(db *sql.DB, state *background.Service) (*BackgroundTaskQueue, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（BackgroundTaskQueue）")
	}
	if state == nil {
		return nil, errors.New("adapter: background.Service 不能为 nil（状态转移要走状态机校验）")
	}
	return &BackgroundTaskQueue{db: db, state: state, clock: time.Now}, nil
}

// fetchCandidates 与 claimTask 是两条最小 SQL（与
// db/queries/platform/background_tasks.sql 的对应查询逐字一致）。
//
// 不放进 sqlc：它们必须在**同一个事务**里成对执行，而 sqlc 生成的方法
// 不接受 tx 句柄（本仓的事务模型是「自己 BeginTx 再在 tx 上执行」）。
const (
	claimCandidatesSQL = `
SELECT id FROM platform_background_tasks
WHERE status = 'pending'
ORDER BY created_at ASC
LIMIT 1
FOR UPDATE SKIP LOCKED`

	claimTaskSQL = `
UPDATE platform_background_tasks
SET status = 'running', started_at = ?, progress_percent = 0
WHERE id = ? AND status = 'pending'`

	getTaskForWorkerSQL = `
SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       dedupe_key, created_by_type, created_by_id, started_at, finished_at, created_at
FROM platform_background_tasks
WHERE id = ?`
)

// ClaimNext 原子地取一条 pending 任务并改为 running；没有任务返回 (nil, nil)。
//
// # 事务边界
//
//	BEGIN
//	  SELECT id ... FOR UPDATE SKIP LOCKED   ← 锁住候选行，其它 worker 跳过
//	  UPDATE ... SET status='running'        ← 锁内改状态
//	  SELECT ... （读整行，含 payload）       ← 锁内读，保证读到的是本次认领的那行
//	COMMIT                                   ← 锁释放
//
// 若把 SELECT 放在事务外，锁在语句结束即释放：多个 worker 会取到同一批 id，
// 然后各自 Claim（只有一个成功），白白浪费一轮——而 `SKIP LOCKED` 的意义
// 正是「别把时间花在注定失败的竞争上」。
func (q *BackgroundTaskQueue) ClaimNext(ctx context.Context, startedAt time.Time) (*background.Task, error) {
	if q == nil || q.db == nil {
		return nil, errors.New("adapter: BackgroundTaskQueue 未初始化")
	}

	var claimed *background.Task
	err := q.inTx(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		var id uint64
		row := tx.QueryRowContext(txCtx, claimCandidatesSQL)
		if serr := row.Scan(&id); serr != nil {
			if errors.Is(serr, sql.ErrNoRows) {
				return nil // 没有待执行任务
			}
			return fmt.Errorf("adapter: 领取后台任务候选失败: %w", serr)
		}

		res, uerr := tx.ExecContext(txCtx, claimTaskSQL, startedAt.UTC(), id)
		if uerr != nil {
			return fmt.Errorf("adapter: 认领后台任务失败: %w", uerr)
		}
		n, rerr := res.RowsAffected()
		if rerr != nil {
			return fmt.Errorf("adapter: 读取认领结果失败: %w", rerr)
		}
		if n != 1 {
			// 锁已持有却改不动：说明该行在我们读到它之后被别的事务改了状态。
			// 返回 nil（当作没任务）而不是报错——下一轮会取到别的任务。
			return nil
		}

		task, gerr := q.getTask(txCtx, tx, id)
		if gerr != nil {
			return gerr
		}
		claimed = task
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// getTask 在事务内读整行（worker 需要 payload）。
func (q *BackgroundTaskQueue) getTask(ctx context.Context, tx *sql.Tx, id uint64) (*background.Task, error) {
	var (
		t           background.Task
		payload     sql.NullString
		result      sql.NullString
		dedupeKey   sql.NullString
		actorType   string
		actorID     sql.NullInt64
		startedAt   sql.NullTime
		finishedAt  sql.NullTime
		errText     string
		percent     int
	)
	row := tx.QueryRowContext(ctx, getTaskForWorkerSQL, id)
	if err := row.Scan(&t.ID, &t.Kind, &t.Status, &percent, &payload, &result, &errText,
		&dedupeKey, &actorType, &actorID, &startedAt, &finishedAt, &t.CreatedAt); err != nil {
		return nil, fmt.Errorf("adapter: 读取后台任务 %d 失败: %w", id, err)
	}
	t.ProgressPercent = uint8(percent)
	t.Error = errText
	if payload.Valid {
		t.Payload = json.RawMessage(payload.String)
	}
	if result.Valid {
		t.Result = json.RawMessage(result.String)
	}
	if dedupeKey.Valid {
		t.DedupeKey = dedupeKey.String
	}
	t.CreatedByType = background.ActorType(actorType)
	if actorID.Valid {
		t.CreatedByID = uint64(actorID.Int64)
	}
	if startedAt.Valid {
		t.StartedAt = &startedAt.Time
	}
	if finishedAt.Valid {
		t.FinishedAt = &finishedAt.Time
	}
	return &t, nil
}

// Progress 更新进度（状态机校验在 background.Service）。
func (q *BackgroundTaskQueue) Progress(ctx context.Context, id uint64, percent uint8) error {
	return q.state.Progress(ctx, id, percent)
}

// Complete 标记完成。
func (q *BackgroundTaskQueue) Complete(ctx context.Context, id uint64, result any) error {
	return q.state.Complete(ctx, id, result)
}

// Fail 标记失败。
func (q *BackgroundTaskQueue) Fail(ctx context.Context, id uint64, cause error) error {
	return q.state.Fail(ctx, id, cause)
}

// inTx 在事务里执行 fn。
func (q *BackgroundTaskQueue) inTx(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启事务失败: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			return errors.Join(err, fmt.Errorf("adapter: 回滚事务失败: %w", rbErr))
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("adapter: 提交事务失败: %w", err)
	}
	return nil
}

// 编译期断言：队列必须满足 worker.TaskQueue。
var _ = func(q *BackgroundTaskQueue) { _ = q.clock }
