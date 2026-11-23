package adapter

// 运行日志清理（platform_background_tasks，kind='log_cleanup'）的持久化适配器。
//
// # 对应关系
//
//	LogCleanupRepo → logcleanup.Repository
//	                 （List / Count / Get / CountRowsBefore / TableBytes）
//
// # SQL 来源
//
// 语句登记在 `db/queries/platform/log_cleanup.sql`（供协调者统一跑
// sqlc generate）。本文件与同批其它适配器一致：用**逐字等价**的手写
// 参数化 SQL，这样在 `db/gen` 重新生成之前代码也能编译与测试；
// 生成物落地后可逐条替换为 `dbgen.Queries` 调用而不改变行为。
//
// # 表名只来自代码常量（本文件最重要的一条）
//
// `CountRowsBefore` / `TableBytes` 要按通道操作不同的表。表名**不可能**
// 参数化（SQL 标识符不能占位），因此把它拼进语句是唯一选择——但拼接的
// 来源是 `logcleanup.Channel.Spec()` 返回的**代码常量**，不是请求字符串。
//
// 双重保护：
//  1. 域层 `ParseChannel` 已拒绝任何未登记通道；
//  2. 本文件再查一次 `Spec()`，未登记直接报错（绝不把未知值拼进 SQL）。
//
// 拼进去的表名与列名仍用反引号包裹，且这些常量本身只含 `[a-z_]`。
//
// # 时间口径
//
// 表列是 `DATETIME(3)`，驱动按 DSN 的 `loc=UTC` 解析。所有时间参数
// 写入前显式 `.UTC()`：传本地时区进去会被驱动当成 UTC 字面值，
// 表现为「截止时刻偏移 8 小时」，清理范围整体错位。
//
// # 表不存在
//
// `TableBytes` 在 information_schema 里查不到时返回 0（不是错误）：
// 尚未迁移的部署不该因为「容量守卫读不到表」而 500——清理一张不存在的
// 表本来就是空操作。`CountRowsBefore` 遇到 1146 也返回 0 并记 warn，
// 理由相同。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/logcleanup"
)

// errLogCleanupRepoNotReady 是零值适配器被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 HTTP 层会被兜底成 500，
// 把「装配漏了」伪装成「服务端 bug」。
var errLogCleanupRepoNotReady = errors.New(
	"adapter: 日志清理仓储未初始化（请用 NewLogCleanupRepo 构造）")

// logCleanupColumns 是 `logcleanup.Row` 的列清单（顺序与 scan 目标一一对应）。
//
// 抽成常量而不是在三条语句里重复：列清单一旦分叉，同一条任务在不同路径上
// 会被填进不同的值（scan 目标错位），而这类错误不会报错。
const logCleanupColumns = `id, status, progress_percent, error, created_at, finished_at,
       payload_json, result_json`

// logCleanupKind 是任务类型字面量（与 `logcleanup.TaskKindLogCleanup` 同值）。
//
// 独立声明而不是引用域常量：SQL 文本是字符串拼接，编译器无法校验常量插值
// 的结果；把字面量写在这里、再由一条测试断言两者相等，比「看起来引用了」
// 更可靠（`TestLogCleanupKindMatchesDomain`）。
const logCleanupKind = "log_cleanup"

// logCleanupOpIs 是 payload 的 op 过滤条件（与 `logcleanup` 的 payloadOp 对应）。
const logCleanupOpIs = `JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'log_cleanup'`

// LogCleanupRepo 实现 `logcleanup.Repository`。
//
// 只持有 `*sql.DB`（不持有 `*dbgen.Queries`）：本文件全部语句都是手写的，
// 在生成物落地前持有 Queries 只会是一块死字段。
type LogCleanupRepo struct {
	db *sql.DB
}

// NewLogCleanupRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewLogCleanupRepo(db *sql.DB) (*LogCleanupRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（LogCleanupRepo）")
	}
	return &LogCleanupRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ logcleanup.Repository = (*LogCleanupRepo)(nil)

// ready 报告适配器是否已构造。
func (r *LogCleanupRepo) ready() error {
	if r == nil || r.db == nil {
		return errLogCleanupRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 读路径
// ─────────────────────────────────────────────────────────────

// List 按 ID 倒序取清理任务。
func (r *LogCleanupRepo) List(ctx context.Context, limit, offset int) ([]logcleanup.Row, error) {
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
	query := `SELECT ` + logCleanupColumns + `
FROM platform_background_tasks
WHERE kind = '` + logCleanupKind + `'
  AND ` + logCleanupOpIs + `
ORDER BY id DESC
LIMIT ? OFFSET ?`
	rows, err := r.db.QueryContext(ctx, query, lim, off)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询清理任务失败: %w", err)
	}
	defer closeRows(rows, "LogCleanup.List")
	return scanLogCleanupRows(rows)
}

// Count 统计清理任务数（WHERE 与 List 逐字一致）。
func (r *LogCleanupRepo) Count(ctx context.Context) (int, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	query := `SELECT COUNT(*)
FROM platform_background_tasks
WHERE kind = '` + logCleanupKind + `'
  AND ` + logCleanupOpIs
	var total int
	if err := r.db.QueryRowContext(ctx, query).Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计清理任务失败: %w", err)
	}
	return total, nil
}

// Get 按 ID 取一条清理任务；不存在返回 `logcleanup.ErrTaskNotFound`。
func (r *LogCleanupRepo) Get(ctx context.Context, id uint64) (*logcleanup.Row, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, logcleanup.ErrTaskNotFound
	}
	query := `SELECT ` + logCleanupColumns + `
FROM platform_background_tasks
WHERE id = ?
  AND kind = '` + logCleanupKind + `'
  AND ` + logCleanupOpIs
	rows, err := r.db.QueryContext(ctx, query, id)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询清理任务失败: %w", err)
	}
	defer closeRows(rows, "LogCleanup.Get")
	recs, err := scanLogCleanupRows(rows)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, logcleanup.ErrTaskNotFound
	}
	return &recs[0], nil
}

// ─────────────────────────────────────────────────────────────
// 预览计数与容量
// ─────────────────────────────────────────────────────────────

// spec 取通道的物理落点；未登记直接报错（**绝不**拼接未知值）。
func spec(channel logcleanup.Channel) (logcleanup.ChannelSpec, error) {
	s, ok := channel.Spec()
	if !ok {
		return logcleanup.ChannelSpec{}, fmt.Errorf(
			"adapter: 未登记的清理通道 %q（表名只来自代码常量）", string(channel))
	}
	return s, nil
}

// CountRowsBefore 统计某通道在 before 之前的行数。
func (r *LogCleanupRepo) CountRowsBefore(
	ctx context.Context, channel logcleanup.Channel, before time.Time,
) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	s, err := spec(channel)
	if err != nil {
		return 0, err
	}
	if before.IsZero() {
		return 0, errors.New("adapter: CountRowsBefore 的 before 不能为零值")
	}
	query := "SELECT COUNT(*) FROM `" + s.Table + "` WHERE `" + s.TimeColumn + "` < ?"
	args := []any{before.UTC()}
	if s.FilterColumn != "" {
		// 过滤列与过滤值同样来自代码常量（notification_message_logs 的
		// channel 列区分短信 / 邮件）。
		query += " AND `" + s.FilterColumn + "` = ?"
		args = append(args, s.FilterValue)
	}
	var total uint64
	if err := r.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		if isMissingTable(err) {
			// 表尚未迁移：清理它是空操作，返回 0 而不是 500。
			slog.WarnContext(ctx, "清理目标表不存在，按 0 行处理",
				slog.String("channel", string(channel)), slog.String("table", s.Table))
			return 0, nil
		}
		return 0, fmt.Errorf("adapter: 统计清理行数失败（channel=%s）: %w", channel, err)
	}
	return total, nil
}

// TableBytes 返回通道对应表的 (数据 + 索引) 字节数。
//
// 表在 information_schema 里查不到时返回 0：容量守卫对它的结论是
// 「不超阈值」，清理照常进行（空操作）。
func (r *LogCleanupRepo) TableBytes(ctx context.Context, channel logcleanup.Channel) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	s, err := spec(channel)
	if err != nil {
		return 0, err
	}
	const query = `SELECT COALESCE(SUM(COALESCE(data_length, 0) + COALESCE(index_length, 0)), 0)
FROM information_schema.tables
WHERE table_schema = DATABASE()
  AND table_name = ?`
	var bytes uint64
	if err := r.db.QueryRowContext(ctx, query, s.Table).Scan(&bytes); err != nil {
		return 0, fmt.Errorf("adapter: 读取表容量失败（channel=%s）: %w", channel, err)
	}
	return bytes, nil
}

// ─────────────────────────────────────────────────────────────
// 扫描
// ─────────────────────────────────────────────────────────────

// scanLogCleanupRows 把结果集读成 `logcleanup.Row` 切片。
//
// 列顺序必须与 `logCleanupColumns` 逐字一致；nullable 列用 sql.Null*
// 接住再转换——直接扫进指针在 NULL 上会报错。
//
// payload / result 用 **[]byte 拷贝**而不是直接转 json.RawMessage：
// 驱动在 rows.Next() 之间可能复用底层缓冲，别名共享会让前一条记录
// 的内容被后一条覆盖（与 database 域的 jsonBytesValue 同一理由）。
func scanLogCleanupRows(rows *sql.Rows) ([]logcleanup.Row, error) {
	out := make([]logcleanup.Row, 0, 8)
	for rows.Next() {
		var (
			rec         logcleanup.Row
			progress    uint8
			errText     sql.NullString
			createdAt   sql.NullTime
			finishedAt  sql.NullTime
			payloadJSON []byte
			resultJSON  []byte
		)
		if err := rows.Scan(
			&rec.ID, &rec.Status, &progress, &errText, &createdAt, &finishedAt,
			&payloadJSON, &resultJSON,
		); err != nil {
			return nil, fmt.Errorf("adapter: 扫描清理任务失败: %w", err)
		}
		rec.ProgressPercent = progress
		if errText.Valid {
			rec.Error = errText.String
		}
		if createdAt.Valid {
			rec.CreatedAt = createdAt.Time.UTC()
		}
		rec.FinishedAt = utcNullTimePtr(finishedAt)
		rec.Payload = copyRaw(payloadJSON)
		rec.Result = copyRaw(resultJSON)
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历清理任务失败: %w", err)
	}
	return out, nil
}

// copyRaw 拷贝一段字节为 json.RawMessage（空入参返回 nil）。
func copyRaw(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	cp := make(json.RawMessage, len(b))
	copy(cp, b)
	return cp
}

// DeleteRowsBefore 分批删除某通道在 before 之前的行，返回删除总数。
//
// # 为什么分批
//
// 单条 `DELETE ... WHERE created_at < ?` 在百万行级别会长时间持有行锁与
// undo 空间（InnoDB 下删除不是立即回收），期间业务写入会被拖慢甚至锁等待超时。
// 按主键范围每批 `deleteBatchSize` 行，批间不持有长事务，
// 对在线业务的影响可控。
//
// # 为什么用 id 而不是 created_at 切片
//
// 时间列不是唯一的（同毫秒多行），用它做游标会漏删或重删。
// 取每批的 MAX(id) 作为下一批的起点，保证「只删 before 之前的」且不重复。
//
// 表不存在时返回 (0, nil)：尚未迁移的部署上清理是空操作。
func (r *LogCleanupRepo) DeleteRowsBefore(
	ctx context.Context, channel logcleanup.Channel, before time.Time,
) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	s, err := spec(channel)
	if err != nil {
		return 0, err
	}
	if before.IsZero() {
		return 0, errors.New("adapter: DeleteRowsBefore 的 before 不能为零值")
	}

	var total uint64
	var cursor uint64 // 上一批的最大 id；0 表示从头开始
	for {
		deleted, maxID, derr := r.deleteBatch(ctx, s, before, cursor)
		if derr != nil {
			if isMissingTable(derr) {
				slog.WarnContext(ctx, "清理目标表不存在，按空操作处理",
					slog.String("channel", string(channel)), slog.String("table", s.Table))
				return total, nil
			}
			return total, fmt.Errorf("adapter: 删除清理行失败（channel=%s）: %w", channel, derr)
		}
		total += deleted
		if deleted == 0 {
			return total, nil
		}
		cursor = maxID
	}
}

// deleteBatch 删一批并返回 (删除行数, 本批最大 id)。
func (r *LogCleanupRepo) deleteBatch(ctx context.Context, s logcleanup.ChannelSpec,
	before time.Time, afterID uint64) (uint64, uint64, error) {
	// 先取本批的 id 上界，再按 id 范围删——这样一次事务/语句内既有确定的
	// 边界，也不会因为「删除时新行插入」而漏删已选中的行。
	selectQ := "SELECT id FROM `" + s.Table +
		"` WHERE `" + s.TimeColumn + "` < ? AND id > ? ORDER BY id ASC LIMIT ?"
	args := []any{before.UTC(), afterID, deleteBatchSize}
	if s.FilterColumn != "" {
		selectQ = "SELECT id FROM `" + s.Table +
			"` WHERE `" + s.TimeColumn + "` < ? AND id > ? AND `" + s.FilterColumn + "` = ?" +
			" ORDER BY id ASC LIMIT ?"
		args = []any{before.UTC(), afterID, s.FilterValue, deleteBatchSize}
	}

	rows, qerr := r.db.QueryContext(ctx, selectQ, args...)
	if qerr != nil {
		return 0, 0, qerr
	}
	var ids []uint64
	var maxID uint64
	for rows.Next() {
		var id uint64
		if serr := rows.Scan(&id); serr != nil {
			_ = rows.Close()
			return 0, 0, serr
		}
		ids = append(ids, id)
		if id > maxID {
			maxID = id
		}
	}
	cerr := rows.Err()
	if clErr := rows.Close(); clErr != nil && cerr == nil {
		cerr = clErr
	}
	if cerr != nil {
		return 0, 0, cerr
	}
	if len(ids) == 0 {
		return 0, 0, nil
	}

	// id 来自上面刚读出的行，仍是**值**参数化（构造 IN 占位符），不拼值。
	placeholders := make([]string, len(ids))
	delArgs := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		delArgs[i] = id
	}
	delQ := "DELETE FROM `" + s.Table + "` WHERE id IN (" + strings.Join(placeholders, ",") + ")"
	res, derr := r.db.ExecContext(ctx, delQ, delArgs...)
	if derr != nil {
		return 0, 0, derr
	}
	n, rerr := res.RowsAffected()
	if rerr != nil {
		return 0, 0, rerr
	}
	return uint64(n), maxID, nil
}

// deleteBatchSize 是单批删除行数。
//
// 500 是本仓其它批处理的同量级取值（cpumodel / media 迁移）。太小会让
// 百万行表的删除退化成上千次往返；太大则单次事务的 undo 与锁持有时间变长。
const deleteBatchSize = 500
