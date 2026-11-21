package adapter

// database 仓储的 sqlmock 测试：钉死「SQL 文本 + 参数顺序 + 扫描目标」。
//
// # 这份测试覆盖的失败姿态
//
//	成功      每条语句的成功路径（返回行 / 影响 1 行）
//	404       查不到 → ErrBackupNotFound（GetTask）；Find* 查不到 → (nil, nil)
//	500       DB 故障原样上抛，不得被翻译成「不存在」
//	0 行      `UPDATE ... WHERE status='completed'` 影响 0 行 → false（不是 error）
//
// # 三条必须钉死的接缝
//
//  1. **op='backup' 条件必须出现在每条读备份的语句里**。三条任务共用
//     kind='db_backup'，少写一次 op 条件，一次 OPTIMIZE 就会出现在备份列表里，
//     甚至可以被「校验 / 下载」。断言的是**规范化后**的 SQL 子串。
//  2. **列表与计数的 WHERE 必须逐字一致**。断言两者都含同一段筛选文本，
//     且参数顺序都是 (status, status) / (status, status, limit, offset)。
//  3. **回写是「影响 1 行」语义**。断言 0 行 → false 且 error 为 nil。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/database"
)

// ── 夹具 ──────────────────────────────────────────────────────────

var dbAdapterNow = time.Date(2026, 11, 21, 9, 30, 0, 0, time.UTC)

// mustDatabaseRepo 构造仓储；失败即用例失败。
func mustDatabaseRepo(t *testing.T, db *sql.DB) *DatabaseRepo {
	t.Helper()
	repo, err := NewDatabaseRepo(db)
	if err != nil {
		t.Fatalf("NewDatabaseRepo: %v", err)
	}
	return repo
}

// dbListColumns 是备份列表查询的列集（顺序与 SELECT 一致）。
func dbListColumns() []string {
	return []string{
		"id", "status", "progress_percent", "payload_json", "result_json",
		"error", "created_at", "finished_at",
	}
}

// dbListRow 返回一行备份任务。各字段取不同的可辨识值：列序漂移时断言当场失败。
func dbListRow() []driver.Value {
	return []driver.Value{
		uint64(101), "completed", uint8(100),
		[]byte(`{"op":"backup","compression":"gzip"}`),
		[]byte(`{"filename":"b1.sql","size_bytes":1024,"sha256":"abc"}`),
		sql.NullString{}, dbAdapterNow,
		sql.NullTime{Time: dbAdapterNow, Valid: true},
	}
}

// dbGetColumns 是 GetTask 查询的列集。
func dbGetColumns() []string {
	return []string{
		"id", "kind", "status", "progress_percent", "payload_json", "result_json",
		"error", "created_by_type", "created_by_id", "started_at", "finished_at", "created_at",
	}
}

// dbGetRow 返回一行完整任务。
func dbGetRow() []driver.Value {
	return []driver.Value{
		uint64(101), "db_backup", "completed", uint8(100),
		[]byte(`{"op":"backup"}`),
		[]byte(`{"filename":"b1.sql","size_bytes":10,"sha256":"abc"}`),
		sql.NullString{},
		"admin", sql.NullInt64{Int64: 42, Valid: true},
		sql.NullTime{Time: dbAdapterNow, Valid: true},
		sql.NullTime{Time: dbAdapterNow, Valid: true},
		dbAdapterNow,
	}
}

// dbFindColumns 是 FindActive / FindByDedupe 的列集。
func dbFindColumns() []string {
	return []string{
		"id", "kind", "status", "progress_percent", "payload_json",
		"result_json", "error", "created_at", "finished_at",
	}
}

// dbFindRow 返回一行未完成的任务。
func dbFindRow() []driver.Value {
	return []driver.Value{
		uint64(105), "db_backup", "running", uint8(30),
		[]byte(`{"op":"optimize","tables":["users"]}`),
		[]byte(nil),
		sql.NullString{}, dbAdapterNow,
		sql.NullTime{},
	}
}

// ── 构造器 ────────────────────────────────────────────────────────

// TestDatabaseRepoRejectsNilDB 构造器 fail-closed。
func TestDatabaseRepoRejectsNilDB(t *testing.T) {
	if _, err := NewDatabaseRepo(nil); err == nil {
		t.Fatal("nil DB 必须被拒绝")
	}
}

// TestDatabaseRepoZeroValueFailsClosed 零值适配器（绕过构造函数）调用任何方法都报错。
func TestDatabaseRepoZeroValueFailsClosed(t *testing.T) {
	var repo DatabaseRepo
	ctx := context.Background()
	if _, err := repo.ListBackups(ctx, "", 10, 0); err == nil {
		t.Error("ListBackups 应报未初始化")
	}
	if _, err := repo.GetTask(ctx, 1); err == nil {
		t.Error("GetTask 应报未初始化")
	}
	if _, err := repo.Introspect(ctx); err == nil {
		t.Error("Introspect 应报未初始化")
	}
	if _, err := repo.RetentionDays(ctx); err == nil {
		t.Error("RetentionDays 应报未初始化")
	}
	if _, err := repo.MarkVerified(ctx, 1, dbAdapterNow); err == nil {
		t.Error("MarkVerified 应报未初始化")
	}
}

// ── ListBackups ───────────────────────────────────────────────────

// TestDatabaseRepoListBackups 成功路径：参数顺序 + 扫描目标 + op 条件。
func TestDatabaseRepoListBackups(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	mock.ExpectQuery(`FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup'
  AND (? = '' OR status = ?)
ORDER BY id DESC
LIMIT ? OFFSET ?`).
		WithArgs("completed", "completed", int32(10), int32(20)).
		WillReturnRows(sqlmock.NewRows(dbListColumns()).AddRow(dbListRow()...))

	got, err := repo.ListBackups(context.Background(), "completed", 10, 20)
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应返回 1 行，实际 %d", len(got))
	}
	rec := got[0]
	if rec.ID != 101 || rec.Status != "completed" {
		t.Errorf("扫描目标错位: %+v", rec)
	}
	if rec.Op() != database.OpBackup {
		t.Errorf("payload 应扫进 Op=backup，实际 %q", rec.Op())
	}
	if rec.FinishedAt == nil || !rec.FinishedAt.Equal(dbAdapterNow) {
		t.Errorf("finished_at 应扫进指针且为 UTC，实际 %+v", rec.FinishedAt)
	}
	mustMet(t, mock)
}

// TestDatabaseRepoListBackupsUnfiltered 空 status：仍传两次空串（SQL 里是 `? = ”`）。
func TestDatabaseRepoListBackupsUnfiltered(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	mock.ExpectQuery(`AND (? = '' OR status = ?)`).
		WithArgs("", "", int32(5), int32(0)).
		WillReturnRows(sqlmock.NewRows(dbListColumns()))

	got, err := repo.ListBackups(context.Background(), "", 5, 0)
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("空结果应为空切片，实际 %d 行", len(got))
	}
	mustMet(t, mock)
}

// TestDatabaseRepoListBackupsRejectsBadPaging 非法分页在触达 SQL 之前被拒。
func TestDatabaseRepoListBackupsRejectsBadPaging(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	if _, err := repo.ListBackups(context.Background(), "", 0, 0); err == nil {
		t.Error("limit=0 应被拒绝")
	}
	if _, err := repo.ListBackups(context.Background(), "", 10, -1); err == nil {
		t.Error("负 offset 应被拒绝")
	}
}

// TestDatabaseRepoListBackupsFailure DB 故障原样上抛。
func TestDatabaseRepoListBackupsFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectQuery(`FROM platform_background_tasks`).WillReturnError(errors.New("boom"))
	if _, err := repo.ListBackups(context.Background(), "", 10, 0); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// ── CountBackups ──────────────────────────────────────────────────

// TestDatabaseRepoCountBackups 计数 WHERE 必须与列表一致。
func TestDatabaseRepoCountBackups(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	mock.ExpectQuery(`SELECT COUNT(*)
FROM platform_background_tasks
WHERE kind = 'db_backup'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup'
  AND (? = '' OR status = ?)`).
		WithArgs("failed", "failed").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(7)))

	total, err := repo.CountBackups(context.Background(), "failed")
	if err != nil {
		t.Fatalf("CountBackups: %v", err)
	}
	if total != 7 {
		t.Errorf("总数应为 7，实际 %d", total)
	}
	mustMet(t, mock)
}

// TestDatabaseRepoCountBackupsFailure DB 故障原样上抛。
func TestDatabaseRepoCountBackupsFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectQuery(`SELECT COUNT(*)`).WillReturnError(errors.New("boom"))
	if _, err := repo.CountBackups(context.Background(), ""); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// ── GetTask ───────────────────────────────────────────────────────

// TestDatabaseRepoGetTask 成功路径。
func TestDatabaseRepoGetTask(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	mock.ExpectQuery(`WHERE id = ?
  AND kind = 'db_backup'`).
		WithArgs(uint64(101)).
		WillReturnRows(sqlmock.NewRows(dbGetColumns()).AddRow(dbGetRow()...))

	rec, err := repo.GetTask(context.Background(), 101)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if rec.ID != 101 || rec.Kind != "db_backup" {
		t.Errorf("扫描错位: %+v", rec)
	}
	if rec.Op() != database.OpBackup {
		t.Errorf("payload 应扫进 Op=backup，实际 %q", rec.Op())
	}
	mustMet(t, mock)
}

// TestDatabaseRepoGetTaskNotFound 查不到 → ErrBackupNotFound（不是普通 error）。
func TestDatabaseRepoGetTaskNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectQuery(`WHERE id = ?`).WithArgs(uint64(999)).WillReturnError(sql.ErrNoRows)

	_, err := repo.GetTask(context.Background(), 999)
	if !errors.Is(err, database.ErrBackupNotFound) {
		t.Fatalf("应为 ErrBackupNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestDatabaseRepoGetTaskFailure DB 故障不得被翻译成「不存在」。
func TestDatabaseRepoGetTaskFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectQuery(`WHERE id = ?`).WithArgs(uint64(101)).WillReturnError(errors.New("boom"))

	_, err := repo.GetTask(context.Background(), 101)
	if err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	if errors.Is(err, database.ErrBackupNotFound) {
		t.Fatal("DB 故障不得被翻译成「不存在」")
	}
	mustMet(t, mock)
}

// TestDatabaseRepoGetTaskZeroID 0 不触达 SQL。
func TestDatabaseRepoGetTaskZeroID(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	if _, err := repo.GetTask(context.Background(), 0); !errors.Is(err, database.ErrBackupNotFound) {
		t.Fatalf("0 应直接返回 ErrBackupNotFound，实际 %v", err)
	}
}

// ── FindActiveTask / FindByDedupe ────────────────────────────────

// TestDatabaseRepoFindActiveTask 成功路径：必须带 status IN ('pending','running')。
func TestDatabaseRepoFindActiveTask(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	mock.ExpectQuery(`WHERE kind = 'db_backup'
  AND status IN ('pending', 'running')`).
		WillReturnRows(sqlmock.NewRows(dbFindColumns()).AddRow(dbFindRow()...))

	rec, err := repo.FindActiveTask(context.Background())
	if err != nil {
		t.Fatalf("FindActiveTask: %v", err)
	}
	if rec == nil || rec.ID != 105 {
		t.Fatalf("应返回 105，实际 %+v", rec)
	}
	if rec.Op() != database.OpOptimize {
		t.Errorf("op 应为 optimize，实际 %q", rec.Op())
	}
	mustMet(t, mock)
}

// TestDatabaseRepoFindActiveTaskNone 没有未完成任务 → (nil, nil)（不是错误）。
func TestDatabaseRepoFindActiveTaskNone(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectQuery(`status IN ('pending', 'running')`).WillReturnError(sql.ErrNoRows)

	rec, err := repo.FindActiveTask(context.Background())
	if err != nil {
		t.Fatalf("查不到不应返回错误: %v", err)
	}
	if rec != nil {
		t.Fatalf("查不到应返回 nil，实际 %+v", rec)
	}
	mustMet(t, mock)
}

// TestDatabaseRepoFindByDedupe 成功路径：参数是去重键。
func TestDatabaseRepoFindByDedupe(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	mock.ExpectQuery(`AND dedupe_key = ?`).
		WithArgs("database:drill:key-1").
		WillReturnRows(sqlmock.NewRows(dbFindColumns()).AddRow(dbFindRow()...))

	rec, err := repo.FindByDedupe(context.Background(), "database:drill:key-1")
	if err != nil {
		t.Fatalf("FindByDedupe: %v", err)
	}
	if rec == nil || rec.ID != 105 {
		t.Fatalf("应返回 105，实际 %+v", rec)
	}
	mustMet(t, mock)
}

// TestDatabaseRepoFindByDedupeEmptyKey 空键不触达 SQL（空键查询没有语义）。
func TestDatabaseRepoFindByDedupeEmptyKey(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	rec, err := repo.FindByDedupe(context.Background(), "   ")
	if err != nil || rec != nil {
		t.Fatalf("空键应返回 (nil,nil)，实际 (%+v,%v)", rec, err)
	}
}

// ── ListRecentCompleted ──────────────────────────────────────────

// TestDatabaseRepoListRecentCompleted 成功路径：只取 completed 且 op=backup。
func TestDatabaseRepoListRecentCompleted(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	cols := []string{"id", "status", "payload_json", "result_json", "error", "created_at", "finished_at"}
	row := []driver.Value{
		uint64(101), "completed",
		[]byte(`{"op":"backup"}`),
		[]byte(`{"verified_at":"2026-11-20T10:00:00Z","last_restore_drill_at":"2026-11-20T11:00:00Z","last_restore_drill_ok":"true"}`),
		sql.NullString{}, dbAdapterNow,
		sql.NullTime{Time: dbAdapterNow, Valid: true},
	}
	mock.ExpectQuery(`WHERE kind = 'db_backup'
  AND status = 'completed'
  AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'backup'
ORDER BY id DESC
LIMIT ?`).
		WithArgs(int32(500)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(row...))

	got, err := repo.ListRecentCompleted(context.Background(), 500)
	if err != nil {
		t.Fatalf("ListRecentCompleted: %v", err)
	}
	if len(got) != 1 || got[0].ID != 101 {
		t.Fatalf("应返回 1 行 101，实际 %+v", got)
	}
	br := parsedBackupResultForTest(t, got[0].Result)
	if v, ok := br["verified_at"].(string); !ok || v == "" {
		t.Error("verified_at 应能从 result 里读出来")
	}
	mustMet(t, mock)
}

// parsedBackupResultForTest 是测试侧的 JSON 断言辅助（不依赖包内私有函数）。
func parsedBackupResultForTest(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var out map[string]any
	if len(raw) == 0 {
		return out
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("result 不是合法 JSON: %v", err)
	}
	return out
}

// TestDatabaseRepoListRecentCompletedRejectsBadLimit 非法 limit 在触达 SQL 之前被拒。
func TestDatabaseRepoListRecentCompletedRejectsBadLimit(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	if _, err := repo.ListRecentCompleted(context.Background(), 0); err == nil {
		t.Error("limit=0 应被拒绝")
	}
}

// ── 回写 ──────────────────────────────────────────────────────────

// TestDatabaseRepoMarkVerified 成功路径：两个时间参数 + id，且带 status='completed'。
func TestDatabaseRepoMarkVerified(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	stamp := dbAdapterNow.UTC().Format(time.RFC3339Nano)

	mock.ExpectExec(`UPDATE platform_background_tasks
SET result_json = JSON_SET(
      COALESCE(result_json, JSON_OBJECT()),
      '$.verified_at', CAST(? AS CHAR),
      '$.last_verify_at', CAST(? AS CHAR),
      '$.last_verify_ok', CAST('true' AS CHAR)
    )
WHERE id = ?
  AND status = 'completed'`).
		WithArgs(stamp, stamp, uint64(101)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ok, err := repo.MarkVerified(context.Background(), 101, dbAdapterNow)
	if err != nil {
		t.Fatalf("MarkVerified: %v", err)
	}
	if !ok {
		t.Fatal("影响 1 行应返回 true")
	}
	mustMet(t, mock)
}

// TestDatabaseRepoMarkVerifiedZeroRows 影响 0 行 → false 且 error 为 nil。
func TestDatabaseRepoMarkVerifiedZeroRows(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectExec(`UPDATE platform_background_tasks`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), uint64(101)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	ok, err := repo.MarkVerified(context.Background(), 101, dbAdapterNow)
	if err != nil {
		t.Fatalf("0 行不是错误: %v", err)
	}
	if ok {
		t.Fatal("影响 0 行应返回 false")
	}
	mustMet(t, mock)
}

// TestDatabaseRepoMarkVerifyFailed 失败回写：写 reason，不写 verified_at。
func TestDatabaseRepoMarkVerifyFailed(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	stamp := dbAdapterNow.UTC().Format(time.RFC3339Nano)

	mock.ExpectExec(`'$.last_verify_error', CAST(? AS CHAR)`).
		WithArgs(stamp, "sha256 不匹配", uint64(101)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ok, err := repo.MarkVerifyFailed(context.Background(), 101, dbAdapterNow, "sha256 不匹配")
	if err != nil {
		t.Fatalf("MarkVerifyFailed: %v", err)
	}
	if !ok {
		t.Fatal("影响 1 行应返回 true")
	}
	mustMet(t, mock)
}

// TestDatabaseRepoMarkRestoreDrill 演练回写：布尔以 "true"/"false" 字符串写入。
func TestDatabaseRepoMarkRestoreDrill(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	stamp := dbAdapterNow.UTC().Format(time.RFC3339Nano)

	mock.ExpectExec(`'$.last_restore_drill_ok', CAST(? AS CHAR)`).
		WithArgs(stamp, "false", uint64(101)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ok, err := repo.MarkRestoreDrill(context.Background(), 101, dbAdapterNow, false)
	if err != nil {
		t.Fatalf("MarkRestoreDrill: %v", err)
	}
	if !ok {
		t.Fatal("影响 1 行应返回 true")
	}
	mustMet(t, mock)
}

// TestDatabaseRepoMarkExecFailure DB 故障原样上抛。
func TestDatabaseRepoMarkExecFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectExec(`UPDATE platform_background_tasks`).WillReturnError(errors.New("boom"))
	if _, err := repo.MarkVerified(context.Background(), 101, dbAdapterNow); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// ── Introspect ────────────────────────────────────────────────────

// TestDatabaseRepoIntrospect 成功路径：三段查询依次执行。
func TestDatabaseRepoIntrospect(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	mock.ExpectQuery(`SELECT DATABASE()`).
		WillReturnRows(sqlmock.NewRows([]string{"db"}).AddRow("caiwu"))
	mock.ExpectQuery(`FROM schema_migrations LIMIT 1`).
		WillReturnRows(sqlmock.NewRows([]string{"version", "dirty"}).AddRow(int64(43), false))
	mock.ExpectQuery(`SELECT VERSION()`).
		WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.36"))
	mock.ExpectQuery(`FROM information_schema.tables`).
		WithArgs("caiwu").
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "rows", "data", "index"}).
			AddRow("accounts", uint64(5), uint64(100), uint64(20)).
			AddRow("billing_orders", uint64(10), uint64(200), uint64(40)))

	info, err := repo.Introspect(context.Background())
	if err != nil {
		t.Fatalf("Introspect: %v", err)
	}
	if info.Version != "43" || info.Dirty {
		t.Errorf("版本应为 43 / 非 dirty，实际 %q / %v", info.Version, info.Dirty)
	}
	if info.Engine != "8.0.36" {
		t.Errorf("引擎应为 8.0.36，实际 %q", info.Engine)
	}
	if len(info.Tables) != 2 {
		t.Fatalf("应有 2 张表，实际 %d", len(info.Tables))
	}
	if info.SizeBytes != 360 {
		t.Errorf("总字节应为 360，实际 %d", info.SizeBytes)
	}
	if info.Tables[0].Rows != 5 || info.Tables[1].DataBytes != 200 {
		t.Errorf("表容量扫描错位: %+v", info.Tables)
	}
	mustMet(t, mock)
}

// TestDatabaseRepoIntrospectMissingMigrationTable 迁移表不存在 → 空版本，不是错误。
func TestDatabaseRepoIntrospectMissingMigrationTable(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	mock.ExpectQuery(`SELECT DATABASE()`).WillReturnRows(sqlmock.NewRows([]string{"db"}).AddRow("caiwu"))
	mock.ExpectQuery(`SELECT version, dirty FROM schema_migrations`).
		WillReturnError(errors.New("Error 1146 (42S02): Table 'caiwu.schema_migrations' doesn't exist"))
	mock.ExpectQuery(`SELECT VERSION()`).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.36"))
	mock.ExpectQuery(`FROM information_schema.tables`).WithArgs("caiwu").
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "rows", "data", "index"}))

	info, err := repo.Introspect(context.Background())
	if err != nil {
		t.Fatalf("迁移表不存在不应报错: %v", err)
	}
	if info.Version != "" {
		t.Errorf("未迁移时版本应为空串，实际 %q", info.Version)
	}
	mustMet(t, mock)
}

// TestDatabaseRepoIntrospectFailure DB 故障必须报错（不返回半截状态）。
func TestDatabaseRepoIntrospectFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectQuery(`SELECT DATABASE()`).WillReturnRows(sqlmock.NewRows([]string{"db"}).AddRow("caiwu"))
	mock.ExpectQuery(`FROM schema_migrations`).WillReturnError(errors.New("boom"))
	if _, err := repo.Introspect(context.Background()); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// TestDatabaseRepoIntrospectNoDefaultDB DSN 未指定库 → 报错。
func TestDatabaseRepoIntrospectNoDefaultDB(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectQuery(`SELECT DATABASE()`).
		WillReturnRows(sqlmock.NewRows([]string{"db"}).AddRow(nil))

	if _, err := repo.Introspect(context.Background()); err == nil {
		t.Fatal("没有默认库时必须报错")
	}
	mustMet(t, mock)
}

// ── RetentionDays ─────────────────────────────────────────────────

// TestDatabaseRepoRetentionDays 成功路径。
func TestDatabaseRepoRetentionDays(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)

	mock.ExpectQuery(`SELECT item_value
FROM platform_settings
WHERE group_key = ? AND item_key = ?`).
		WithArgs("database", "backup_retention_days").
		WillReturnRows(sqlmock.NewRows([]string{"item_value"}).AddRow("14"))

	days, err := repo.RetentionDays(context.Background())
	if err != nil {
		t.Fatalf("RetentionDays: %v", err)
	}
	if days == nil || *days != 14 {
		t.Fatalf("应为 14 天，实际 %+v", days)
	}
	mustMet(t, mock)
}

// TestDatabaseRepoRetentionDaysUnset 未配置 / 非法值 → (nil, nil)。
func TestDatabaseRepoRetentionDaysUnset(t *testing.T) {
	cases := map[string]func(sqlmock.Sqlmock){
		"没有这一行": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`FROM platform_settings`).WillReturnError(sql.ErrNoRows)
		},
		"值为 NULL": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`FROM platform_settings`).
				WillReturnRows(sqlmock.NewRows([]string{"item_value"}).AddRow(nil))
		},
		"值非数字": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`FROM platform_settings`).
				WillReturnRows(sqlmock.NewRows([]string{"item_value"}).AddRow("abc"))
		},
		"负数": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`FROM platform_settings`).
				WillReturnRows(sqlmock.NewRows([]string{"item_value"}).AddRow("-3"))
		},
		"表不存在": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`FROM platform_settings`).
				WillReturnError(errors.New("Error 1146: Table 'caiwu.platform_settings' doesn't exist"))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockDB(t)
			repo := mustDatabaseRepo(t, db)
			setup(mock)
			days, err := repo.RetentionDays(context.Background())
			if err != nil {
				t.Fatalf("应返回 (nil,nil)，实际错误 %v", err)
			}
			if days != nil {
				t.Fatalf("应为 nil，实际 %+v", days)
			}
			mustMet(t, mock)
		})
	}
}

// TestDatabaseRepoRetentionDaysFailure DB 故障必须报错。
func TestDatabaseRepoRetentionDaysFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDatabaseRepo(t, db)
	mock.ExpectQuery(`FROM platform_settings`).WillReturnError(errors.New("boom"))
	if _, err := repo.RetentionDays(context.Background()); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// ── 纯函数 ────────────────────────────────────────────────────────

// TestParseInt64Strict 严格整数解析。
func TestParseInt64Strict(t *testing.T) {
	cases := map[string]struct {
		want int64
		ok   bool
	}{
		"0":                    {0, true},
		"14":                   {14, true},
		"":                     {0, false},
		"-1":                   {0, false},
		"1.5":                  {0, false},
		" 1":                   {0, false}, //nolint:gocritic // mapKey 误报：前导空格正是本用例要验证的输入
		"99999999999999999999": {0, false}, // 溢出（> MaxInt64）
	}
	for raw, want := range cases {
		got, err := parseInt64Strict(raw)
		if want.ok && err != nil {
			t.Errorf("%q 应解析成功，实际错误 %v", raw, err)
			continue
		}
		if !want.ok && err == nil {
			t.Errorf("%q 应解析失败，实际 %d", raw, got)
			continue
		}
		if want.ok && got != want.want {
			t.Errorf("%q 应为 %d，实际 %d", raw, want.want, got)
		}
	}
}

// TestIsMissingTable 1146 识别（MySQL 原文与 sqlmock 都能命中）。
func TestIsMissingTable(t *testing.T) {
	if !isMissingTable(errors.New("Error 1146 (42S02): Table 'x.y' doesn't exist")) {
		t.Error("1146 应被识别为表不存在")
	}
	if isMissingTable(errors.New("Error 1213: deadlock")) {
		t.Error("死锁不得被识别成表不存在")
	}
	if isMissingTable(nil) {
		t.Error("nil 不得被识别成表不存在")
	}
}

// TestJSONBytesValueCopies 拷贝语义：驱动缓冲被复用时不能读到后一条内容。
func TestJSONBytesValueCopies(t *testing.T) {
	src := []byte(`{"a":1}`)
	got := jsonBytesValue(src)
	src[0] = 'X'
	if strings.HasPrefix(string(got), "X") {
		t.Fatal("jsonBytesValue 必须拷贝，不能与驱动缓冲共享底层数组")
	}
	if jsonBytesValue(nil) != nil {
		t.Error("nil 应保持 nil")
	}
}
