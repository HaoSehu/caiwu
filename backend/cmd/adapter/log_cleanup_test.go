package adapter

// log_cleanup 适配器的 sqlmock 测试：钉死「SQL 文本 + 参数顺序 + 扫描目标」。
//
// # 这份测试覆盖的失败姿态
//
//	成功      每条语句的成功路径（返回行 / 计数）
//	404       Get 查不到 → logcleanup.ErrTaskNotFound
//	表不存在   1146 → CountRowsBefore 返回 0（不是错误）
//	500       DB 故障原样上抛，不得被翻译成「不存在」
//
// # 三条必须钉死的接缝
//
//  1. **表名与时间列来自代码常量**：`CountRowsBefore(admin_login)` 的 SQL
//     必须是 `identity_admin_login_logs.logged_at`——用 `created_at` 会把
//     批量补录的历史登录记录当成新数据。断言 SQL 文本是唯一能钉死它的手段。
//  2. **op 过滤条件不得丢**：`kind='log_cleanup'` 之外必须带
//     `payload_json.op='log_cleanup'`，否则同 kind 的其它子类型会混进列表。
//  3. **sms / email 共用通知日志表但按 channel 列过滤**：少写条件会让
//     清理短信时把邮件日志也删掉。
//
// # 参数顺序
//
// `CountRowsBefore(sms)` 的参数是 (before, "sms")——两个占位符，顺序必须先
// 时间后过滤值。`WithArgs` 逐字断言这个顺序。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/logcleanup"
)

// logCleanupAdapterNow 是测试用的固定截止时刻。
var logCleanupAdapterNow = time.Date(2026, 11, 21, 9, 30, 0, 0, time.UTC)

// mustLogCleanupRepo 构造仓储；失败即用例失败。
func mustLogCleanupRepo(t *testing.T, db *sql.DB) *LogCleanupRepo {
	t.Helper()
	repo, err := NewLogCleanupRepo(db)
	if err != nil {
		t.Fatalf("NewLogCleanupRepo: %v", err)
	}
	return repo
}

// logCleanupRowColumns 是读语句的列集（顺序与 SELECT 一致）。
func logCleanupRowColumns() []string {
	return []string{
		"id", "status", "progress_percent", "error", "created_at", "finished_at",
		"payload_json", "result_json",
	}
}

// cleanupPayloadJSON 构造一条 payload（op=log_cleanup）。
func cleanupPayloadJSON(t *testing.T, channel logcleanup.Channel, before time.Time, dryRun bool) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"op": "log_cleanup", "channel": string(channel),
		"before": before.UTC().Format(time.RFC3339), "dry_run": dryRun,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return raw
}

// cleanupResultJSON 构造一条 result。
func cleanupResultJSON(t *testing.T, rows uint64, guard bool) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"deleted_rows": rows, "capacity_guard_passed": guard,
	})
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	return raw
}

// ── 构造器 ────────────────────────────────────────────────────────

// TestNewLogCleanupRepoRejectsNilDB nil DB 即拒绝（fail-closed）。
func TestNewLogCleanupRepoRejectsNilDB(t *testing.T) {
	if _, err := NewLogCleanupRepo(nil); err == nil {
		t.Fatal("nil DB 时 NewLogCleanupRepo 必须报错")
	}
}

// TestLogCleanupRepoZeroValueFails 零值适配器报错而不是 panic。
func TestLogCleanupRepoZeroValueFails(t *testing.T) {
	var repo LogCleanupRepo
	if _, err := repo.List(context.Background(), 20, 0); err == nil {
		t.Fatal("零值适配器的 List 必须报错")
	}
	if _, err := repo.Count(context.Background()); err == nil {
		t.Fatal("零值适配器的 Count 必须报错")
	}
	if _, err := repo.Get(context.Background(), 1); err == nil {
		t.Fatal("零值适配器的 Get 必须报错")
	}
	if _, err := repo.CountRowsBefore(context.Background(), logcleanup.ChannelActivity, logCleanupAdapterNow); err == nil {
		t.Fatal("零值适配器的 CountRowsBefore 必须报错")
	}
	if _, err := repo.TableBytes(context.Background(), logcleanup.ChannelActivity); err == nil {
		t.Fatal("零值适配器的 TableBytes 必须报错")
	}
}

// TestLogCleanupKindMatchesDomain 适配器里的字面量与域常量一致。
func TestLogCleanupKindMatchesDomain(t *testing.T) {
	if string(logCleanupKind) != logcleanup.TaskKindLogCleanup {
		t.Fatalf("适配器 kind=%q 与域常量 %q 不一致（会表现为「建了但列表查不到」）",
			logCleanupKind, logcleanup.TaskKindLogCleanup)
	}
}

// ── 读路径 ────────────────────────────────────────────────────────

// TestLogCleanupListSuccess 列表：SQL 带 kind + op 条件，扫描两个 JSON 列。
func TestLogCleanupListSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)

	payload := cleanupPayloadJSON(t, logcleanup.ChannelActivity, logCleanupAdapterNow.Add(-24*time.Hour), true)
	result := cleanupResultJSON(t, 88, true)
	rows := sqlmock.NewRows(logCleanupRowColumns()).
		AddRow(uint64(11), "completed", uint8(100), sql.NullString{},
			logCleanupAdapterNow, sql.NullTime{Time: logCleanupAdapterNow, Valid: true},
			payload, result)

	mock.ExpectQuery("SELECT id, status, progress_percent, error, created_at, finished_at, payload_json, result_json FROM platform_background_tasks WHERE kind = 'log_cleanup' AND JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.op')) = 'log_cleanup' ORDER BY id DESC LIMIT ? OFFSET ?").
		WithArgs(int32(20), int32(0)).
		WillReturnRows(rows)

	got, err := repo.List(context.Background(), 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应有 1 行，实际 %d", len(got))
	}
	rec := got[0].Record()
	if rec.ID != 11 || rec.Status != "completed" {
		t.Fatalf("扫描结果不对：%+v", rec)
	}
	if rec.Channel != logcleanup.ChannelActivity || !rec.DryRun {
		t.Fatalf("payload 未解码正确：channel=%q dry=%t", rec.Channel, rec.DryRun)
	}
	if rec.DeletedRows == nil || *rec.DeletedRows != 88 {
		t.Fatalf("result.deleted_rows 应为 88，实际 %v", rec.DeletedRows)
	}
	if rec.CapacityGuardPassed == nil || !*rec.CapacityGuardPassed {
		t.Fatalf("result.capacity_guard_passed 应为 true，实际 %v", rec.CapacityGuardPassed)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("未消费全部期望：%v", err)
	}
}

// TestLogCleanupListEmpty 空结果返回空切片（不是错误）。
func TestLogCleanupListEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("FROM platform_background_tasks").
		WithArgs(int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(logCleanupRowColumns()))
	got, err := repo.List(context.Background(), 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("空结果应为空切片，实际 %v", got)
	}
}

// TestLogCleanupListRepoFailure 仓储故障原样上抛（不被翻译成空列表）。
func TestLogCleanupListRepoFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("FROM platform_background_tasks").
		WithArgs(int32(20), int32(0)).
		WillReturnError(errors.New("connection refused"))
	if _, err := repo.List(context.Background(), 20, 0); err == nil {
		t.Fatal("DB 故障必须返回错误（不得静默返回空列表）")
	}
}

// TestLogCleanupCountSuccess 计数。
func TestLogCleanupCountSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("SELECT COUNT(*) FROM platform_background_tasks WHERE kind = 'log_cleanup'").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(5)))
	got, err := repo.Count(context.Background())
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if got != 5 {
		t.Fatalf("Count 应为 5，实际 %d", got)
	}
}

// TestLogCleanupGetSuccess 按 ID 取一条。
func TestLogCleanupGetSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	payload := cleanupPayloadJSON(t, logcleanup.ChannelSMS, logCleanupAdapterNow.Add(-48*time.Hour), false)
	rows := sqlmock.NewRows(logCleanupRowColumns()).
		AddRow(uint64(7), "failed", uint8(0), sql.NullString{String: "执行器未接入", Valid: true},
			logCleanupAdapterNow, sql.NullTime{},
			payload, []byte(nil))
	mock.ExpectQuery("FROM platform_background_tasks WHERE id = ?").
		WithArgs(uint64(7)).
		WillReturnRows(rows)

	got, err := repo.Get(context.Background(), 7)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	rec := got.Record()
	if rec.Channel != logcleanup.ChannelSMS || rec.DryRun {
		t.Fatalf("payload 解码不对：%+v", rec)
	}
	if rec.Error != "执行器未接入" {
		t.Fatalf("error 列未扫描：%q", rec.Error)
	}
	if rec.FinishedAt != nil {
		t.Fatalf("NULL finished_at 应为 nil，实际 %v", rec.FinishedAt)
	}
}

// TestLogCleanupGetNotFound 查不到 → ErrTaskNotFound。
func TestLogCleanupGetNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("FROM platform_background_tasks WHERE id = ?").
		WithArgs(uint64(99)).
		WillReturnRows(sqlmock.NewRows(logCleanupRowColumns()))
	_, err := repo.Get(context.Background(), 99)
	if !errors.Is(err, logcleanup.ErrTaskNotFound) {
		t.Fatalf("应为 ErrTaskNotFound，实际 %v", err)
	}
}

// TestLogCleanupGetZeroIDIsNotFound id=0 直接 404（不发 SQL）。
func TestLogCleanupGetZeroIDIsNotFound(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	_, err := repo.Get(context.Background(), 0)
	if !errors.Is(err, logcleanup.ErrTaskNotFound) {
		t.Fatalf("id=0 应为 ErrTaskNotFound，实际 %v", err)
	}
}

// ── 计数与容量 ────────────────────────────────────────────────────

// TestCountRowsBeforeActivity 业务审计日志：platform_activity_logs.created_at。
func TestCountRowsBeforeActivity(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("SELECT COUNT(*) FROM `platform_activity_logs` WHERE `created_at` < ?").
		WithArgs(logCleanupAdapterNow).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(uint64(120)))
	got, err := repo.CountRowsBefore(context.Background(), logcleanup.ChannelActivity, logCleanupAdapterNow)
	if err != nil {
		t.Fatalf("CountRowsBefore: %v", err)
	}
	if got != 120 {
		t.Fatalf("应为 120，实际 %d", got)
	}
}

// TestCountRowsBeforeAdminLoginUsesLoggedAt 登录日志必须用 logged_at。
//
// 用 created_at 会把批量补录的历史登录记录当成新数据保留，
// 或把新记录当成旧数据删除。
func TestCountRowsBeforeAdminLoginUsesLoggedAt(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("SELECT COUNT(*) FROM `identity_admin_login_logs` WHERE `logged_at` < ?").
		WithArgs(logCleanupAdapterNow).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(uint64(3)))
	if _, err := repo.CountRowsBefore(context.Background(), logcleanup.ChannelAdminLogin, logCleanupAdapterNow); err != nil {
		t.Fatalf("CountRowsBefore: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 文本不符（时间列必须是 logged_at）：%v", err)
	}
}

// TestCountRowsBeforeSMSFiltersChannel 短信日志按 channel='sms' 过滤。
func TestCountRowsBeforeSMSFiltersChannel(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("SELECT COUNT(*) FROM `notification_message_logs` WHERE `created_at` < ? AND `channel` = ?").
		WithArgs(logCleanupAdapterNow, "sms").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(uint64(9)))
	if _, err := repo.CountRowsBefore(context.Background(), logcleanup.ChannelSMS, logCleanupAdapterNow); err != nil {
		t.Fatalf("CountRowsBefore: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("参数顺序或过滤条件不符：%v", err)
	}
}

// TestCountRowsBeforeEmailFiltersChannel 邮件日志按 channel='email' 过滤。
func TestCountRowsBeforeEmailFiltersChannel(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("FROM `notification_message_logs`").
		WithArgs(logCleanupAdapterNow, "email").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(uint64(4)))
	if _, err := repo.CountRowsBefore(context.Background(), logcleanup.ChannelEmail, logCleanupAdapterNow); err != nil {
		t.Fatalf("CountRowsBefore: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("未被消费的期望：%v", err)
	}
}

// TestCountRowsBeforeMissingTableIsZero 表不存在 → 0（不是错误）。
func TestCountRowsBeforeMissingTableIsZero(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("SELECT COUNT(*)").
		WithArgs(logCleanupAdapterNow).
		WillReturnError(errors.New("Error 1146: Table 'caiwu.platform_activity_logs' doesn't exist"))
	got, err := repo.CountRowsBefore(context.Background(), logcleanup.ChannelActivity, logCleanupAdapterNow)
	if err != nil {
		t.Fatalf("表不存在不应报错（清理它是空操作）：%v", err)
	}
	if got != 0 {
		t.Fatalf("表不存在应返回 0，实际 %d", got)
	}
}

// TestCountRowsBeforeUnknownChannelIsError 未登记通道 → 错误（不拼 SQL）。
func TestCountRowsBeforeUnknownChannelIsError(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	_, err := repo.CountRowsBefore(context.Background(), logcleanup.Channel("evil"), logCleanupAdapterNow)
	if err == nil {
		t.Fatal("未登记通道必须报错（不得把未知值拼进 SQL）")
	}
	if !strings.Contains(err.Error(), "未登记的清理通道") {
		t.Fatalf("错误应指明未登记通道，实际 %v", err)
	}
}

// TestCountRowsBeforeZeroTimeIsError 零值截止时刻 → 错误。
func TestCountRowsBeforeZeroTimeIsError(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	if _, err := repo.CountRowsBefore(context.Background(), logcleanup.ChannelActivity, time.Time{}); err == nil {
		t.Fatal("零值 before 必须报错（否则等价于清空整表）")
	}
}

// TestTableBytesSuccess 容量读取（参数化表名）。
func TestTableBytesSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?").
		WithArgs("platform_schedule_run_logs").
		WillReturnRows(sqlmock.NewRows([]string{"bytes"}).AddRow(uint64(4096)))
	got, err := repo.TableBytes(context.Background(), logcleanup.ChannelScheduleRun)
	if err != nil {
		t.Fatalf("TableBytes: %v", err)
	}
	if got != 4096 {
		t.Fatalf("应为 4096，实际 %d", got)
	}
}

// TestTableBytesMissingTableIsZero 表不在 information_schema 里 → 0。
func TestTableBytesMissingTableIsZero(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustLogCleanupRepo(t, db)
	mock.ExpectQuery("FROM information_schema.tables").
		WithArgs("identity_api_call_logs").
		WillReturnRows(sqlmock.NewRows([]string{"bytes"}).AddRow(uint64(0)))
	got, err := repo.TableBytes(context.Background(), logcleanup.ChannelAPI)
	if err != nil {
		t.Fatalf("TableBytes: %v", err)
	}
	if got != 0 {
		t.Fatalf("应为 0，实际 %d", got)
	}
}
