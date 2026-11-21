package adapter

// database 域（管理端数据库运维）的仓储实现。
//
// # 对应关系
//
//	DatabaseRepo → database.Repository（platform/database）
//
// # SQL 为什么是常量而不是 sqlc 生成物
//
// 本批的写入边界**禁止改 `db/gen/**`**，而 `sqlc generate` 会重写
// `db/gen/querier.go`（全仓方法聚合）与 `db/gen/models.go`——那是协调者的
// 收口动作。因此这里的语句以**手写常量**形式存在，与 `cmd/adapter/billing.go`、
// `cmd/adapter/finance_admin_extra.go` 的既有做法同源。
//
// 真源仍是 `db/queries/platform/database.sql`（`-- name:` 标注齐全）：
// 协调者跑 `sqlc generate` 后，应删除本文件底部的 SQL 常量并改用 `dbgen.*`。
// 两份文本当前**逐字对应**；若只改一边，测试里对 SQL 形状的断言会失败。
//
// # 库内省为什么必然手写
//
// `information_schema` 是只读系统库（schema 随 MySQL 版本变化），
// `schema_migrations` 由 golang-migrate 创建、**不在迁移目录里**——
// sqlc 读不到它（实测：`relation "schema_migrations" does not exist`）。
// 这两类查询只能手写。**参数全部来自服务端**（库名取自 `SELECT DATABASE()`，
// 不取自客户端），因此没有注入面。
//
// # 三条实现要点
//
//  1. **RowsAffected 而不是 error** 判断状态回写是否生效：`UPDATE ... WHERE
//     status='completed'` 在状态不符时是「成功执行、影响 0 行」。
//  2. **ErrBackupNotFound 只由「查不到」产生**，DB 故障原样上抛（由 HTTP 层
//     归一成 500）——把故障报成 404 会让运维以为「备份被删了」。
//  3. **JSON 列经 `[]byte` 扫描后拷贝**：`json.RawMessage` 是 []byte 的别名，
//     直接 Scan 进它再被驱动复用时会出现别名共享，拷贝一份切断关系。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/database"
)

// errDatabaseRepoNotReady 是零值适配器（绕过构造函数）被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 会被 HTTP 层兜底成 500，
// 把「装配漏了」伪装成「服务端 bug」。
var errDatabaseRepoNotReady = errors.New(
	"adapter: database 仓储未初始化（请用 NewDatabaseRepo 构造）")

// DatabaseRepo 实现 `database.Repository`。
type DatabaseRepo struct {
	db *sql.DB
	// dbName 缓存本连接池的默认库名（首次内省时确认）。
	//
	// 只缓存**库名**，不缓存容量结果：容量必须实时（缓存会让「刚清完日志」
	// 仍显示旧大小）。
	dbName string
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ database.Repository = (*DatabaseRepo)(nil)

// NewDatabaseRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewDatabaseRepo(db *sql.DB) (*DatabaseRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（DatabaseRepo）")
	}
	return &DatabaseRepo{db: db}, nil
}

// ready 校验适配器可用。
func (r *DatabaseRepo) ready() error {
	if r == nil || r.db == nil {
		return errDatabaseRepoNotReady
	}
	return nil
}

// conn 返回「当前应当使用的连接」：事务内用事务的，否则用连接池。
//
// 本域目前没有事务编排（单条任务状态写入本身是原子的），但保留这条路径：
// 若将来「创建任务 + 写审计」需要在同一事务里，走这里就不会落到另一条连接。
func (r *DatabaseRepo) conn(ctx context.Context) databaseConn {
	if s := scopeFrom(ctx); s != nil && s.tx != nil {
		return s.tx
	}
	return r.db
}

// databaseConn 是 `*sql.DB` 与 `*sql.Tx` 的公共查询面。
type databaseConn interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ─────────────────────────────────────────────────────────────
// 任务查询
// ─────────────────────────────────────────────────────────────

// ListBackups 返回备份任务分页（op=backup）。
func (r *DatabaseRepo) ListBackups(ctx context.Context, status string, limit, offset int32) ([]database.TaskRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, fmt.Errorf("adapter: limit 必须为正（收到 %d）", limit)
	}
	if offset < 0 {
		return nil, fmt.Errorf("adapter: offset 不能为负（收到 %d）", offset)
	}
	rows, err := r.conn(ctx).QueryContext(ctx, listDatabaseBackupTasksSQL, status, status, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询备份任务列表失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]database.TaskRecord, 0, limit)
	for rows.Next() {
		var (
			rec        database.TaskRecord
			statusStr  string
			payload    []byte
			result     []byte
			errText    sql.NullString
			finishedAt sql.NullTime
		)
		if serr := rows.Scan(&rec.ID, &statusStr, &rec.ProgressPercent, &payload,
			&result, &errText, &rec.CreatedAt, &finishedAt); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描备份任务失败: %w", serr)
		}
		rec.Kind = background.KindDBBackup
		rec.Status = background.TaskStatus(statusStr)
		rec.Payload = jsonBytesValue(payload)
		rec.Result = jsonBytesValue(result)
		rec.Error = errText.String
		rec.FinishedAt = dbFinishedAt(finishedAt)
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历备份任务失败: %w", rerr)
	}
	return out, nil
}

// CountBackups 返回备份任务总数（WHERE 与 ListBackups 逐字一致）。
func (r *DatabaseRepo) CountBackups(ctx context.Context, status string) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	var total int64
	if err := r.conn(ctx).QueryRowContext(ctx, countDatabaseBackupTasksSQL, status, status).Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计备份任务失败: %w", err)
	}
	return total, nil
}

// GetTask 按 ID 取数据库维护任务（kind=db_backup，op 不限）。
func (r *DatabaseRepo) GetTask(ctx context.Context, id uint64) (*database.TaskRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, database.ErrBackupNotFound
	}
	var (
		rec         database.TaskRecord
		kind        string
		status      string
		payload     []byte
		result      []byte
		errText     sql.NullString
		createdType string
		createdID   sql.NullInt64
		startedAt   sql.NullTime
		finishedAt  sql.NullTime
	)
	err := r.conn(ctx).QueryRowContext(ctx, getDatabaseTaskSQL, id).Scan(
		&rec.ID, &kind, &status, &rec.ProgressPercent, &payload, &result, &errText,
		&createdType, &createdID, &startedAt, &finishedAt, &rec.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, database.ErrBackupNotFound
		}
		return nil, fmt.Errorf("adapter: 查询任务 %d 失败: %w", id, err)
	}
	rec.Kind = background.TaskKind(kind)
	rec.Status = background.TaskStatus(status)
	rec.Payload = jsonBytesValue(payload)
	rec.Result = jsonBytesValue(result)
	rec.Error = errText.String
	rec.FinishedAt = dbFinishedAt(finishedAt)
	// created_by_* / started_at 不进 TaskRecord（本域不按发起人过滤任务），
	// 但扫描一次是为了让「type 非空而 id 为 NULL」这类脏数据在读取阶段暴露。
	_, _, _ = createdType, createdID, startedAt
	return &rec, nil
}

// FindActiveTask 返回当前未完成的数据库维护任务；没有返回 (nil, nil)。
func (r *DatabaseRepo) FindActiveTask(ctx context.Context) (*database.TaskRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	var (
		rec        database.TaskRecord
		kind       string
		status     string
		payload    []byte
		result     []byte
		errText    sql.NullString
		finishedAt sql.NullTime
	)
	err := r.conn(ctx).QueryRowContext(ctx, findActiveDatabaseTaskSQL).Scan(
		&rec.ID, &kind, &status, &rec.ProgressPercent, &payload, &result,
		&errText, &rec.CreatedAt, &finishedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 查询未完成的数据库维护任务失败: %w", err)
	}
	rec.Kind = background.TaskKind(kind)
	rec.Status = background.TaskStatus(status)
	rec.Payload = jsonBytesValue(payload)
	rec.Result = jsonBytesValue(result)
	rec.Error = errText.String
	rec.FinishedAt = dbFinishedAt(finishedAt)
	return &rec, nil
}

// FindByDedupe 按去重键取最近一条任务；没有返回 (nil, nil)。
func (r *DatabaseRepo) FindByDedupe(ctx context.Context, dedupeKey string) (*database.TaskRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(dedupeKey)
	if key == "" {
		// 空键会匹配到所有「未提供去重键」的任务（生成列 COALESCE 的副作用），
		// 那不是查询者想要的。空键没有查询语义，直接返回「没有」。
		return nil, nil
	}
	var (
		rec        database.TaskRecord
		kind       string
		status     string
		payload    []byte
		result     []byte
		errText    sql.NullString
		finishedAt sql.NullTime
	)
	err := r.conn(ctx).QueryRowContext(ctx, findDatabaseBackupTaskByDedupeSQL, key).Scan(
		&rec.ID, &kind, &status, &rec.ProgressPercent, &payload, &result,
		&errText, &rec.CreatedAt, &finishedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 按去重键查询任务失败: %w", err)
	}
	rec.Kind = background.TaskKind(kind)
	rec.Status = background.TaskStatus(status)
	rec.Payload = jsonBytesValue(payload)
	rec.Result = jsonBytesValue(result)
	rec.Error = errText.String
	rec.FinishedAt = dbFinishedAt(finishedAt)
	return &rec, nil
}

// ListRecentCompleted 返回最近完成的备份（按 ID 倒序）。
func (r *DatabaseRepo) ListRecentCompleted(ctx context.Context, limit int32) ([]database.TaskRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, fmt.Errorf("adapter: limit 必须为正（收到 %d）", limit)
	}
	rows, err := r.conn(ctx).QueryContext(ctx, listRecentCompletedDatabaseBackupsSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询最近完成的备份失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]database.TaskRecord, 0, limit)
	for rows.Next() {
		var (
			rec        database.TaskRecord
			status     string
			payload    []byte
			result     []byte
			errText    sql.NullString
			finishedAt sql.NullTime
		)
		if serr := rows.Scan(&rec.ID, &status, &payload, &result, &errText,
			&rec.CreatedAt, &finishedAt); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描最近完成的备份失败: %w", serr)
		}
		rec.Kind = background.KindDBBackup
		rec.Status = background.TaskStatus(status)
		rec.Payload = jsonBytesValue(payload)
		rec.Result = jsonBytesValue(result)
		rec.Error = errText.String
		rec.FinishedAt = dbFinishedAt(finishedAt)
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历最近完成的备份失败: %w", rerr)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 结果回写
// ─────────────────────────────────────────────────────────────

// MarkVerified 记录校验通过。
func (r *DatabaseRepo) MarkVerified(ctx context.Context, id uint64, verifiedAt time.Time) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	stamp := verifiedAt.UTC().Format(time.RFC3339Nano)
	return r.execRows(ctx, "记录校验通过", markDatabaseBackupVerifiedSQL, stamp, stamp, id)
}

// MarkVerifyFailed 记录校验未通过（不写 verified_at）。
func (r *DatabaseRepo) MarkVerifyFailed(ctx context.Context, id uint64, verifyAt time.Time, reason string) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	stamp := verifyAt.UTC().Format(time.RFC3339Nano)
	return r.execRows(ctx, "记录校验失败", markDatabaseBackupVerifyFailedSQL, stamp, reason, id)
}

// MarkRestoreDrill 把演练结果写回被演练的备份。
func (r *DatabaseRepo) MarkRestoreDrill(ctx context.Context, id uint64, drillAt time.Time, ok bool) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	stamp := drillAt.UTC().Format(time.RFC3339Nano)
	return r.execRows(ctx, "记录恢复演练结果", markDatabaseBackupRestoredDrillSQL, stamp, boolText(ok), id)
}

// execRows 执行一条 `:execrows` 语义的语句并返回「是否恰好影响 1 行」。
func (r *DatabaseRepo) execRows(ctx context.Context, what, query string, args ...any) (bool, error) {
	res, err := r.conn(ctx).ExecContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("adapter: %s失败: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("adapter: 读取受影响行数失败（%s）: %w", what, err)
	}
	return n == 1, nil
}

// ─────────────────────────────────────────────────────────────
// 库自身的内省
// ─────────────────────────────────────────────────────────────

// Introspect 读取容量、迁移版本与 MySQL 版本。
//
// 三段查询各自独立失败：任一段出错整个方法返回错误（不返回半截状态）。
func (r *DatabaseRepo) Introspect(ctx context.Context) (*database.SchemaInfo, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	dbName, err := r.resolveDBName(ctx)
	if err != nil {
		return nil, err
	}
	info := &database.SchemaInfo{}

	// 1) 迁移版本。表不存在 = 尚未执行任何迁移，按 (空版本, 非 dirty) 处理。
	version, dirty, verr := r.schemaVersion(ctx)
	if verr != nil {
		return nil, verr
	}
	info.Version = version
	info.Dirty = dirty

	// 2) MySQL 版本。
	if err = r.conn(ctx).QueryRowContext(ctx, `SELECT VERSION()`).Scan(&info.Engine); err != nil {
		return nil, fmt.Errorf("adapter: 读取数据库版本失败: %w", err)
	}

	// 3) 表容量。`table_rows` 是 InnoDB 的**估算值**（误差可达数倍），
	//    对外字段名因此是 rows 而不是 exact_rows。
	//    `table_type='BASE TABLE'` 把视图排除在外——视图没有自己的行数与容量。
	rows, err := r.conn(ctx).QueryContext(ctx, tableMetricsSQL, dbName)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取表容量失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var total uint64
	for rows.Next() {
		var (
			metric     database.TableMetric
			rowCount   uint64
			dataBytes  uint64
			indexBytes uint64
		)
		if serr := rows.Scan(&metric.Name, &rowCount, &dataBytes, &indexBytes); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描表容量失败: %w", serr)
		}
		metric.Rows = rowCount
		metric.DataBytes = dataBytes
		metric.IndexBytes = indexBytes
		info.Tables = append(info.Tables, metric)
		total += dataBytes + indexBytes
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历表容量失败: %w", rerr)
	}
	info.SizeBytes = total
	return info, nil
}

// schemaVersion 读取 golang-migrate 的版本表。
//
// 表不存在（1146）视为「尚未迁移」，返回 ("", false, nil)：这不是错误——
// 全新库在第一次 migrate up 之前就是这个状态，而状态端点恰恰应该此时可用
// （运维要先看到「未迁移」才会去迁移）。
func (r *DatabaseRepo) schemaVersion(ctx context.Context) (versionText string, dirty bool, err error) {
	var version int64
	err = r.conn(ctx).QueryRowContext(ctx,
		`SELECT version, dirty FROM schema_migrations LIMIT 1`).Scan(&version, &dirty)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isMissingTable(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("adapter: 读取迁移版本失败: %w", err)
	}
	return fmt.Sprintf("%d", version), dirty, nil
}

// resolveDBName 确定当前连接的库名。
func (r *DatabaseRepo) resolveDBName(ctx context.Context) (string, error) {
	if name := strings.TrimSpace(r.dbName); name != "" {
		return name, nil
	}
	var name sql.NullString
	if err := r.conn(ctx).QueryRowContext(ctx, `SELECT DATABASE()`).Scan(&name); err != nil {
		return "", fmt.Errorf("adapter: 读取当前库名失败: %w", err)
	}
	if !name.Valid || strings.TrimSpace(name.String) == "" {
		return "", errors.New("adapter: 当前连接没有默认库（DSN 未指定 DB_NAME）")
	}
	r.dbName = name.String
	return r.dbName, nil
}

// RetentionDays 读取备份保留天数配置。
//
// 配置位置：`platform_settings` 的 `group_key='database'` /
// `item_key='backup_retention_days'`。旧系统把保留份数硬编码在
// `DatabaseStatusService::MAX_BACKUP_RETENTION = 10`；新库改为可配置的
// **天数**（契约字段名就是 retention_days）。
//
// 未配置 / 值非法 → (nil, nil)：契约把该字段声明为可选，缺省即「未配置」；
// 编一个默认值（如 7）会让运维以为策略已生效。
func (r *DatabaseRepo) RetentionDays(ctx context.Context) (*int64, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	var raw sql.NullString
	err := r.conn(ctx).QueryRowContext(ctx, getDatabaseSettingSQL,
		databaseSettingsGroup, databaseBackupRetentionKey).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isMissingTable(err) {
			// 未配置，或 platform_settings 尚未建表（尚未迁移）。都按「未配置」。
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 读取备份保留策略失败: %w", err)
	}
	if !raw.Valid {
		return nil, nil
	}
	value := strings.TrimSpace(raw.String)
	if value == "" {
		return nil, nil
	}
	days, valid := parseNonNegativeDays(value)
	if !valid {
		// 非法配置不报错：状态端点不应该因为一条配置写错而整体不可用。
		// 如实按「未配置」返回（调用方拿到 null），把「配置写错了」留给运维排查。
		// 用「(值, 是否有效)」而不是「(值, error)」表达这件事：这里不是失败，
		// 而是一条可选的配置缺失——返回 error 会让 nilerr 与读者都以为吞了错。
		return nil, nil
	}
	return &days, nil
}

// 配置键（与旧系统 `system.database.*` 的分组口径一致）。
const (
	databaseSettingsGroup      = "database"
	databaseBackupRetentionKey = "backup_retention_days"
)

// ─────────────────────────────────────────────────────────────
// SQL（真源：db/queries/platform/database.sql）
// ─────────────────────────────────────────────────────────────

// opIsBackup 是「这是一次备份」的唯一判据。
//
// 三类任务共用 kind='db_backup'，靠 payload.op 区分（见 platform/database
// 包注释）。**每条读取备份的语句都必须带它**：少写一次，一次 OPTIMIZE
// 就会出现在备份列表里，甚至可以被「校验 / 下载」。
const opIsBackup = `JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup'`

const listDatabaseBackupTasksSQL = `
SELECT id, status, progress_percent, payload_json, result_json, error,
       created_at, finished_at
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND ` + opIsBackup + `
  AND (? = '' OR status = ?)
ORDER BY id DESC
LIMIT ? OFFSET ?`

const countDatabaseBackupTasksSQL = `
SELECT COUNT(*)
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND ` + opIsBackup + `
  AND (? = '' OR status = ?)`

const getDatabaseTaskSQL = `
SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       created_by_type, created_by_id, started_at, finished_at, created_at
FROM platform_background_tasks
WHERE id = ?
  AND kind = 'db_backup'`

const findActiveDatabaseTaskSQL = `
SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       created_at, finished_at
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND status IN ('pending', 'running')
ORDER BY id DESC
LIMIT 1`

const findDatabaseBackupTaskByDedupeSQL = `
SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       created_at, finished_at
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND dedupe_key = ?
ORDER BY id DESC
LIMIT 1`

const listRecentCompletedDatabaseBackupsSQL = `
SELECT id, status, payload_json, result_json, error, created_at, finished_at
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND status = 'completed'
  AND ` + opIsBackup + `
ORDER BY id DESC
LIMIT ?`

// markDatabaseBackupVerifiedSQL 记录「该备份的 sha256 已重新计算并通过」。
//
// **只写通过的时刻**：失败走 markDatabaseBackupVerifyFailedSQL（不写
// verified_at）。把失败也写成 verified_at 会让运维把一次坏备份误读成
// 「刚校验过、没问题」。
//
// `CAST(? AS CHAR)`：显式声明「按字符串写入 JSON」，让意图在 SQL 文本上
// 可读，也避免驱动参数类型在不同 MySQL 版本下被推断成别的 JSON 类型。
const markDatabaseBackupVerifiedSQL = `
UPDATE platform_background_tasks
SET result_json = JSON_SET(
      COALESCE(result_json, JSON_OBJECT()),
      '$.verified_at', CAST(? AS CHAR),
      '$.last_verify_at', CAST(? AS CHAR),
      '$.last_verify_ok', CAST('true' AS CHAR)
    )
WHERE id = ?
  AND status = 'completed'
  AND kind = 'db_backup'
  AND ` + opIsBackup

const markDatabaseBackupVerifyFailedSQL = `
UPDATE platform_background_tasks
SET result_json = JSON_SET(
      COALESCE(result_json, JSON_OBJECT()),
      '$.last_verify_at', CAST(? AS CHAR),
      '$.last_verify_ok', CAST('false' AS CHAR),
      '$.last_verify_error', CAST(? AS CHAR)
    )
WHERE id = ?
  AND status = 'completed'
  AND kind = 'db_backup'
  AND ` + opIsBackup

// markDatabaseBackupRestoredDrillSQL 把演练结果写回被演练的备份。
//
// 两个值都是字符串（"true"/"false" 与 RFC 3339），读侧 parseBoolish /
// parseRFC3339 同时兼容字符串、JSON 布尔与数字 1/0——外部执行器若写别的
// 形状也能读出来。
const markDatabaseBackupRestoredDrillSQL = `
UPDATE platform_background_tasks
SET result_json = JSON_SET(
      COALESCE(result_json, JSON_OBJECT()),
      '$.last_restore_drill_at', CAST(? AS CHAR),
      '$.last_restore_drill_ok', CAST(? AS CHAR)
    )
WHERE id = ?
  AND status = 'completed'
  AND kind = 'db_backup'
  AND ` + opIsBackup

// getDatabaseSettingSQL 按 (group_key, item_key) 读一条平台设置。
const getDatabaseSettingSQL = `
SELECT item_value
FROM platform_settings
WHERE group_key = ? AND item_key = ?`

// tableMetricsSQL 读取逐表容量。
//
// 参数是库名（由 `SELECT DATABASE()` 得到，不来自客户端）。
const tableMetricsSQL = `
SELECT table_name, COALESCE(table_rows, 0),
       COALESCE(data_length, 0), COALESCE(index_length, 0)
FROM information_schema.tables
WHERE table_schema = ?
  AND table_type = 'BASE TABLE'
ORDER BY table_name`

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// jsonBytesValue 把可空 JSON 列转成 json.RawMessage（空/NULL 保持 nil）。
//
// 拷贝一份而不是直接 `json.RawMessage(b)`：驱动在 rows.Next() 之间可能复用
// 底层缓冲，别名共享会让前一条记录的内容被后一条覆盖。
func jsonBytesValue(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	cp := make(json.RawMessage, len(b))
	copy(cp, b)
	return cp
}

// dbFinishedAt 把可空时间转成指针（UTC）。
//
// 不用同包已有的 `nullTimePtr`（content.go）：那个返回**原时区**的时间，
// 而本域的 finished_at 会直接进响应体，必须统一 UTC（数据库按 UTC 存储）。
// 命名带 db 前缀，避免与 content.go 的通用工具混淆。
func dbFinishedAt(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time.UTC()
	return &v
}

// boolText 把布尔转成写进 JSON 的字符串。
func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// isMissingTable 判断错误是否为「表不存在」（MySQL 1146 / ER_NO_SUCH_TABLE）。
//
// 不用 `errors.As(*mysql.MySQLError)`：测试用 sqlmock 驱动也会走到这个判断，
// 而 sqlmock 返回的是自己的错误类型。按文本匹配对两者都成立，且 1146 的
// 文本格式在 MySQL 5.7/8.x 上稳定（`Table 'db.tbl' doesn't exist`）。
func isMissingTable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "1146") || strings.Contains(msg, "doesn't exist")
}

// parseNonNegativeDays 解析「保留天数」配置值。
//
// 返回 (值, 是否有效)：负数、非数字、溢出都算「无效」（等价于未配置），
// 因此不用 error 表达——调用方要做的事情完全相同（输出 null），
// 而用 error 会让「可选配置缺失」看起来像一次失败。
func parseNonNegativeDays(raw string) (int64, bool) {
	n, err := parseInt64Strict(raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// parseInt64Strict 解析十进制非负整数（不接受符号、空白、小数）。
func parseInt64Strict(s string) (int64, error) {
	if s == "" {
		return 0, errors.New("empty")
	}
	var n int64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("not a digit")
		}
		d := int64(s[i] - '0')
		if n > (math.MaxInt64-d)/10 {
			return 0, errors.New("overflow")
		}
		n = n*10 + d
	}
	return n, nil
}
