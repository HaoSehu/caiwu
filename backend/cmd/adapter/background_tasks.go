package adapter

// 通用后台任务（platform_background_tasks）的仓储实现。
//
// # 对应关系
//
//	BackgroundTaskRepo → background.Repository
//
// 全部语句都由 sqlc 从 `db/queries/platform/background_tasks.sql` 生成
// （`db/gen/background_tasks.sql.go`），本文件只做「域模型 ↔ 生成参数」的
// 映射与错误翻译。**不写手写 SQL**：状态转移的 `WHERE status = ...` 是
// 「任务不被重复执行」的唯一保障，任何一处手写都意味着它可以悄悄漂移。
//
// # 三条实现要点
//
//  1. **状态转移看 RowsAffected，不看是否报错**：`UPDATE ... WHERE status =
//     'pending'` 在状态不符时是成功执行、影响 0 行。若只判 error，两个并发
//     Claim 都会认为认领成功，同一个任务会被执行两遍。
//  2. **1062 翻译成域哨兵**：`uk_dedupe_active` 冲突时驱动错误原文含冲突键值
//     （`Duplicate entry 'plugin_scan:3:plugin_scan'`），直接透出会泄漏内部
//     去重键拼接格式。翻译后由用例层复用既有任务。
//  3. **读写都必须经过 `scopeFrom(ctx)` 的 Queries**：后台任务创建常与业务
//     写入同事务（例如「发起备份」时先记一条审计）。走 `r.q` 会让事务内的
//     Create 落到另一条连接上，业务回滚后任务仍存在。
//
// # 列与域模型的差异（不得静默）
//
// `GetBackgroundTask` / `ListBackgroundTasksByCreator` 两条生成查询**没有选取
// payload_json**（见 SQL 注释与 sqlc 生成的 Row 类型）。因此 Get / List
// 返回的 Task.Payload 来自 `payload_json` 列（worker 按它执行任务）。
// `TestBackgroundRepoGetSelectsPayload` 正向钉住这一点——
// 钉死它——若后续补齐列，该用例会失败并提醒同步更新注释与域模型说明。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/platform/background"
)

// errBackgroundRepoNotReady 是零值适配器（绕过构造函数）被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 HTTP 层会被兜底成 500，
// 把「装配漏了」伪装成「服务端 bug」。
var errBackgroundRepoNotReady = errors.New(
	"adapter: background 仓储未初始化（请用 NewBackgroundTaskRepo 构造）")

// BackgroundTaskRepo 把 sqlc 生成物适配成 `background.Repository`。
type BackgroundTaskRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewBackgroundTaskRepo 构造后台任务仓储；nil DB 直接拒绝（fail-closed）。
func NewBackgroundTaskRepo(db *sql.DB) (*BackgroundTaskRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（BackgroundTaskRepo）")
	}
	return &BackgroundTaskRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ background.Repository = (*BackgroundTaskRepo)(nil)

// queries 返回「当前应当使用的 Queries」：事务内用事务的，否则用连接池。
//
// 与同包其它适配器一致：**context 上有事务作用域就必须走它**。
// 不写 `s.q != nil` 的回退分支——那会在 txScope 构造不全时静默绕过事务，
// 而事务内的 Create 落到另一条连接上，业务回滚后任务仍然存在。
func (r *BackgroundTaskRepo) queries(ctx context.Context) *dbgen.Queries {
	if s := scopeFrom(ctx); s != nil {
		return s.q
	}
	return r.q
}

// ready 校验适配器可用。
func (r *BackgroundTaskRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errBackgroundRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 写路径
// ─────────────────────────────────────────────────────────────

// Create 插入一条 pending 任务并回读落库后的完整任务。
//
// 回读而不是用入参拼装：`created_at` / `progress_percent` / 生成列
// `dedupe_active` 都由数据库决定，用入参拼出来的「已创建」任务与真实行
// 在时间上可能差几毫秒，前端会看到「创建时间在请求之前」。
func (r *BackgroundTaskRepo) Create(ctx context.Context, in *background.CreateInput) (*background.Task, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if in == nil {
		return nil, errors.New("adapter: Create 的入参不能为 nil")
	}
	actorID, ok := uint64ToNullInt64(in.Actor.ID)
	if !ok {
		return nil, fmt.Errorf("adapter: 发起方 ID %d 超出 BIGINT 上限", in.Actor.ID)
	}
	res, err := r.queries(ctx).CreateBackgroundTask(ctx, dbgen.CreateBackgroundTaskParams{
		Kind:          string(in.Kind),
		PayloadJson:   rawMessagePtr(in.Payload),
		DedupeKey:     nullStringFromString(in.DedupeKey),
		CreatedByType: string(in.Actor.Type),
		CreatedByID:   actorID,
	})
	if err != nil {
		if isDuplicateKey(err) {
			// 不带驱动原文：1062 的消息里含冲突键值（去重键与 kind 的拼接）。
			return nil, fmt.Errorf("adapter: 后台任务去重键冲突（kind=%s）: %w",
				string(in.Kind), background.ErrDuplicateDedupe)
		}
		return nil, fmt.Errorf("adapter: 创建后台任务失败: %w", err)
	}
	id, idErr := res.LastInsertId()
	if idErr != nil {
		return nil, fmt.Errorf("adapter: 读取新建后台任务主键失败: %w", idErr)
	}
	if id <= 0 {
		// AUTO_INCREMENT 恒 >= 1；<=0 只可能是驱动/代理异常，
		// 转成 uint64 会得到 18e18 这样的假 ID。
		return nil, fmt.Errorf("adapter: 新建后台任务返回非法主键 %d", id)
	}
	task, err := r.Get(ctx, uint64(id))
	if err != nil {
		return nil, fmt.Errorf("adapter: 回读新建后台任务失败: %w", err)
	}
	// Get 的查询不选 payload_json；创建返回值必须带回本次入参快照，
	// 否则调用方拿到的「刚创建的任务」缺了它刚传的参数。
	task.Payload = in.Payload
	task.DedupeKey = in.DedupeKey
	return task, nil
}

// Claim 认领任务：pending → running。返回是否由本次调用成功认领。
func (r *BackgroundTaskRepo) Claim(ctx context.Context, id uint64, startedAt time.Time) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	rows, err := r.queries(ctx).ClaimPendingBackgroundTask(ctx, dbgen.ClaimPendingBackgroundTaskParams{
		StartedAt: sql.NullTime{Time: startedAt, Valid: true},
		ID:        id,
	})
	if err != nil {
		return false, fmt.Errorf("adapter: 认领后台任务失败: %w", err)
	}
	return rows == 1, nil
}

// UpdateProgress 更新进度（仅 running）。
func (r *BackgroundTaskRepo) UpdateProgress(ctx context.Context, id uint64, percent uint8) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	rows, err := r.queries(ctx).UpdateBackgroundTaskProgress(ctx, dbgen.UpdateBackgroundTaskProgressParams{
		ProgressPercent: percent,
		ID:              id,
	})
	if err != nil {
		return false, fmt.Errorf("adapter: 更新后台任务进度失败: %w", err)
	}
	return rows == 1, nil
}

// Complete 标记完成（running → completed），同一条语句写 result 与 finished_at。
func (r *BackgroundTaskRepo) Complete(ctx context.Context, id uint64, result json.RawMessage, finishedAt time.Time) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	rows, err := r.queries(ctx).CompleteBackgroundTask(ctx, dbgen.CompleteBackgroundTaskParams{
		ResultJson: rawMessagePtr(result),
		FinishedAt: sql.NullTime{Time: finishedAt, Valid: true},
		ID:         id,
	})
	if err != nil {
		return false, fmt.Errorf("adapter: 标记后台任务完成失败: %w", err)
	}
	return rows == 1, nil
}

// Fail 标记失败（running → failed）。
//
// 生成参数里的 `LEFT` 字段是 sqlc 对 `LEFT(?, 500)` 里占位符的命名（列名
// 推导失败时取表达式名），它就是「失败原因」入参——按字符截断由 SQL 完成，
// 用例层已先截断一次（保证脱敏后的文本长度可控）。
func (r *BackgroundTaskRepo) Fail(ctx context.Context, id uint64, cause string, finishedAt time.Time) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	rows, err := r.queries(ctx).FailBackgroundTask(ctx, dbgen.FailBackgroundTaskParams{
		LEFT:       cause,
		ResultJson: nil,
		FinishedAt: sql.NullTime{Time: finishedAt, Valid: true},
		ID:         id,
	})
	if err != nil {
		return false, fmt.Errorf("adapter: 标记后台任务失败失败: %w", err)
	}
	return rows == 1, nil
}

// ─────────────────────────────────────────────────────────────
// 读路径
// ─────────────────────────────────────────────────────────────

// Get 按 ID 取任务；不存在返回 ErrTaskNotFound。
func (r *BackgroundTaskRepo) Get(ctx context.Context, id uint64) (*background.Task, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, background.ErrTaskNotFound
	}
	row, err := r.queries(ctx).GetBackgroundTask(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, background.ErrTaskNotFound
		}
		return nil, fmt.Errorf("adapter: 查询后台任务失败: %w", err)
	}
	createdByID, err := nullInt64ToUint64(row.CreatedByID)
	if err != nil {
		return nil, err
	}
	task := &background.Task{
		ID:              row.ID,
		Kind:            background.TaskKind(row.Kind),
		Status:          background.TaskStatus(row.Status),
		ProgressPercent: row.ProgressPercent,
		Payload:         rawMessageValue(row.PayloadJson),
		Result:          rawMessageValue(row.ResultJson),
		Error:           row.Error.String,
		DedupeKey:       row.DedupeKey.String,
		CreatedByType:   background.ActorType(row.CreatedByType),
		CreatedByID:     createdByID,
		StartedAt:       nullTimePtr(row.StartedAt),
		FinishedAt:      nullTimePtr(row.FinishedAt),
		CreatedAt:       row.CreatedAt,
	}
	return task, nil
}

// FindActiveByDedupe 查找同 kind + 同去重键的未完成任务。
//
// 生成查询的 WHERE 是 `dedupe_active = CONCAT(去重键, ':', kind)`。
// 生成列在 `dedupe_key IS NULL` 时产出 NULL，所以空去重键查不到任何行
// （见本函数开头的提前返回）。
//
// **必须按这个拼接口径传参**——传拼好的整串会查不到，表现为
// 「明明有正在执行的任务却重复创建」。
func (r *BackgroundTaskRepo) FindActiveByDedupe(ctx context.Context, kind background.TaskKind, dedupeKey string) (*background.Task, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	// 空去重键 = 不去重：没有「活动任务」可复用，直接返回未找到。
	//
	// **不要靠 SQL 的 `NULL = ...` 处理这件事**：那虽然也能返回 0 行，
	// 但把语义藏在三值逻辑里，读代码的人必须先想清楚 NULL 比较才敢确认。
	// 显式提前返回让「不去重」这个决定留在 Go 侧。
	if dedupeKey == "" {
		return nil, background.ErrTaskNotFound
	}
	row, err := r.queries(ctx).FindActiveBackgroundTaskByDedupe(ctx, dbgen.FindActiveBackgroundTaskByDedupeParams{
		DedupeKey: dedupeKey,
		Kind:      string(kind),
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, background.ErrTaskNotFound
		}
		return nil, fmt.Errorf("adapter: 查询未完成的后台任务失败: %w", err)
	}
	return &background.Task{
		ID:              row.ID,
		Kind:            background.TaskKind(row.Kind),
		Status:          background.TaskStatus(row.Status),
		ProgressPercent: row.ProgressPercent,
		CreatedAt:       row.CreatedAt,
		DedupeKey:       dedupeKey,
	}, nil
}

// ListByCreator 返回某个发起方的任务分页。
func (r *BackgroundTaskRepo) ListByCreator(ctx context.Context, actor background.Actor, limit, offset int) ([]background.Task, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		// `LIMIT 0` 会静默返回空页，前端会以为「没有任务」。
		return nil, errors.New("adapter: ListByCreator 的 limit 必须为正")
	}
	if offset < 0 {
		return nil, fmt.Errorf("adapter: ListByCreator 的 offset 不能为负（收到 %d）", offset)
	}
	lim, ok := toInt32(limit)
	if !ok {
		return nil, fmt.Errorf("adapter: limit %d 超出 int32 范围", limit)
	}
	off, ok := toInt32(offset)
	if !ok {
		return nil, fmt.Errorf("adapter: offset %d 超出 int32 范围", offset)
	}
	actorID, ok := uint64ToNullInt64(actor.ID)
	if !ok {
		return nil, fmt.Errorf("adapter: 发起方 ID %d 超出 BIGINT 上限", actor.ID)
	}
	rows, err := r.queries(ctx).ListBackgroundTasksByCreator(ctx, dbgen.ListBackgroundTasksByCreatorParams{
		CreatedByType: string(actor.Type),
		CreatedByID:   actorID,
		Limit:         lim,
		Offset:        off,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询后台任务列表失败: %w", err)
	}
	out := make([]background.Task, 0, len(rows))
	for i := range rows {
		// 取地址遍历：行类型 128 字节，按值拷贝会让每页多一次整块复制。
		row := &rows[i]
		out = append(out, background.Task{
			ID:              row.ID,
			Kind:            background.TaskKind(row.Kind),
			Status:          background.TaskStatus(row.Status),
			ProgressPercent: row.ProgressPercent,
			Error:           row.Error.String,
			CreatedAt:       row.CreatedAt,
			FinishedAt:      nullTimePtr(row.FinishedAt),
			CreatedByType:   actor.Type,
			CreatedByID:     actor.ID,
		})
	}
	return out, nil
}

// CountByCreator 返回同一发起方的任务总数。
func (r *BackgroundTaskRepo) CountByCreator(ctx context.Context, actor background.Actor) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	actorID, ok := uint64ToNullInt64(actor.ID)
	if !ok {
		return 0, fmt.Errorf("adapter: 发起方 ID %d 超出 BIGINT 上限", actor.ID)
	}
	n, err := r.queries(ctx).CountBackgroundTasksByCreator(ctx, dbgen.CountBackgroundTasksByCreatorParams{
		CreatedByType: string(actor.Type),
		CreatedByID:   actorID,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计后台任务失败: %w", err)
	}
	return n, nil
}

// ─────────────────────────────────────────────────────────────
// 小工具（background 前缀，避免与同包其它域 helper 重名）
// ─────────────────────────────────────────────────────────────

// rawMessagePtr 把 JSON 载荷转成 sqlc 的 `*json.RawMessage`；空值保持 nil。
//
// 必须拷贝一份：调用方的 `json.RawMessage` 底层是 slice，直接取地址会让
// 数据库驱动与调用方共享同一块内存（调用方之后修改入参，落库值跟着变）。
func rawMessagePtr(raw json.RawMessage) *json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	cp := make(json.RawMessage, len(raw))
	copy(cp, raw)
	return &cp
}

// rawMessageValue 把 sqlc 的 `*json.RawMessage` 转成域模型值；nil 保持 nil。
func rawMessageValue(raw *json.RawMessage) json.RawMessage {
	if raw == nil || len(*raw) == 0 {
		return nil
	}
	return *raw
}

// uint64ToNullInt64 把无符号 ID 转成可空 BIGINT 参数。
//
// 超过 MaxInt64 时返回 false，由调用方报错。**不得静默截断**：
// 截断后的 ID 指向另一行（可能是别人的任务），这类错误的后果是越权。
func uint64ToNullInt64(v uint64) (sql.NullInt64, bool) {
	if v > math.MaxInt64 {
		return sql.NullInt64{}, false
	}
	return sql.NullInt64{Int64: int64(v), Valid: true}, true // #nosec G115 -- 上一行已判界
}

// nullInt64ToUint64 把可空 BIGINT 转成无符号值（NULL → 0）。
//
// 负值属于数据异常：`created_by_id` 列是 BIGINT UNSIGNED，出现负值只可能
// 来自手工改库或驱动异常。返回错误而不是夹取成 0——0 会被当成「系统主体」，
// 把一条脏数据伪装成合法记录。
func nullInt64ToUint64(v sql.NullInt64) (uint64, error) {
	if !v.Valid {
		return 0, nil
	}
	if v.Int64 < 0 {
		return 0, fmt.Errorf("adapter: 后台任务发起方 ID 为负值 %d，数据异常", v.Int64)
	}
	return uint64(v.Int64), nil
}
