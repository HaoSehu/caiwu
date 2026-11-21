package adapter

// alerts 仓储的 sqlmock 测试：钉死「SQL 文本 + 参数顺序 + 扫描目标」。
//
// # 这份测试覆盖的失败姿态
//
//	成功      每条语句的成功路径（返回行 / 影响 1 行）
//	404       查不到 → alerts.ErrAlertNotFound（Get）
//	409 语义  影响 0 行 → false, nil（不是 error）
//	500       DB 故障原样上抛，不得被翻译成「不存在」
//
// # 三条必须钉死的接缝
//
//  1. **Resolve 必须补 `acknowledged_at = COALESCE(acknowledged_at, ?)`**。
//     漏掉它，「关闭未确认的告警」会在 MySQL 上触发
//     `ck_alert_ack_consistency`（错误 3819）稳定失败——而单元测试与
//     带 CHECK 的内存库都不一定拦得住，只有断言 SQL 文本能钉死。
//  2. **两条状态转移都是条件更新**：`WHERE status='open'` /
//     `WHERE status IN ('open','acknowledged')`。少了条件，并发确认会
//     互相覆盖对方的操作人与时刻。
//  3. **列清单不得含 `dedupe_key` / `updated_at`**：内部巡检口径不得对外。
//
// # 参数顺序
//
// `Resolve` 的参数是 (resolution, resolved_by, resolved_at, 补确认时刻, id)——
// 两个时刻是**同一个值**，但仍分两次传：SQL 里它们是两个独立的占位符，
// 只传一次的写法会少一个参数，驱动报 `sql: expected 5 arguments`。
// `WithArgs` 逐字断言这个顺序。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/alerts"
)

// ── 夹具 ──────────────────────────────────────────────────────────

var alertAdapterNow = time.Date(2026, 11, 21, 9, 30, 0, 0, time.UTC)

// mustAlertsRepo 构造仓储；失败即用例失败。
func mustAlertsRepo(t *testing.T, db *sql.DB) *AlertsRepo {
	t.Helper()
	repo, err := NewAlertsRepo(db)
	if err != nil {
		t.Fatalf("NewAlertsRepo: %v", err)
	}
	return repo
}

// alertRowColumns 是读语句的列集（顺序与 SELECT 一致）。
func alertRowColumns() []string {
	return []string{
		"id", "kind", "severity", "status", "message", "resource_type", "resource_id",
		"acknowledged_by", "acknowledged_at", "resolved_by", "resolved_at", "resolution",
		"created_at",
	}
}

// openAlertRow 返回一条 open 告警（可空列全 NULL）。
func openAlertRow() []driver.Value {
	return []driver.Value{
		uint64(7), "schedule_failure", "warning", "open", "定时任务连续失败 3 次",
		sql.NullString{}, sql.NullString{},
		sql.NullInt64{}, sql.NullTime{}, sql.NullInt64{}, sql.NullTime{},
		sql.NullString{}, alertAdapterNow,
	}
}

// closedAlertRow 返回一条已闭环告警（可空列有值）。
func closedAlertRow() []driver.Value {
	resType, resID := "invoice", "123"
	note := "已扩容并复核"
	return []driverValue{
		uint64(8), "reconciliation_diffs_open", "critical", "resolved", "对账差异 3 笔",
		sql.NullString{String: resType, Valid: true},
		sql.NullString{String: resID, Valid: true},
		sql.NullInt64{Int64: 42, Valid: true}, sql.NullTime{Time: alertAdapterNow, Valid: true},
		sql.NullInt64{Int64: 43, Valid: true}, sql.NullTime{Time: alertAdapterNow, Valid: true},
		sql.NullString{String: note, Valid: true},
		alertAdapterNow,
	}
}

// ── 构造器 ────────────────────────────────────────────────────────

// TestNewAlertsRepoRejectsNilDB fail-closed。
func TestNewAlertsRepoRejectsNilDB(t *testing.T) {
	if _, err := NewAlertsRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}

// TestAlertsRepoZeroValueFails 零值适配器（绕过构造函数）报可读错误而不是 panic。
func TestAlertsRepoZeroValueFails(t *testing.T) {
	var repo AlertsRepo
	if _, err := repo.List(context.Background(), alerts.Filter{}, 10, 0); err == nil {
		t.Fatal("零值仓储应报错")
	}
	if _, err := repo.Count(context.Background(), alerts.Filter{}); err == nil {
		t.Fatal("零值仓储应报错")
	}
	if _, err := repo.Get(context.Background(), 1); err == nil {
		t.Fatal("零值仓储应报错")
	}
	if _, err := repo.Acknowledge(context.Background(), 1, 42, alertAdapterNow); err == nil {
		t.Fatal("零值仓储应报错")
	}
	if _, err := repo.Resolve(context.Background(), 1, 42, "已处理", alertAdapterNow); err == nil {
		t.Fatal("零值仓储应报错")
	}
}

// ── 列表 ──────────────────────────────────────────────────────────

// TestAlertsRepoListUnfiltered 无筛选：不带 WHERE，参数只有 limit/offset。
func TestAlertsRepoListUnfiltered(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`SELECT id, kind, severity, status, message, resource_type, resource_id,
       acknowledged_by, acknowledged_at, resolved_by, resolved_at, resolution, created_at
FROM platform_alerts
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`).
		WithArgs(20, 0).
		WillReturnRows(sqlmock.NewRows(alertRowColumns()).AddRow(openAlertRow()...))

	got, err := repo.List(context.Background(), alerts.Filter{}, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应返回 1 行，实际 %d", len(got))
	}
	rec := got[0]
	// 逐字段断言：列序漂移会在这里立刻变红。
	if rec.ID != 7 || rec.Kind != "schedule_failure" || rec.Severity != "warning" ||
		rec.Status != "open" || rec.Message != "定时任务连续失败 3 次" {
		t.Fatalf("扫描目标错位: %+v", rec)
	}
	if rec.ResourceType != nil || rec.ResourceID != nil || rec.AcknowledgedBy != nil ||
		rec.AcknowledgedAt != nil || rec.ResolvedBy != nil || rec.ResolvedAt != nil ||
		rec.Resolution != nil {
		t.Errorf("NULL 列必须映射为 nil: %+v", rec)
	}
	if !rec.CreatedAt.Equal(alertAdapterNow) || rec.CreatedAt.Location() != time.UTC {
		t.Errorf("created_at 应为 UTC: %v", rec.CreatedAt)
	}
	mustMet(t, mock)
}

// TestAlertsRepoListFiltered 两个筛选：WHERE 片段 + 参数顺序 (status, severity, limit, offset)。
func TestAlertsRepoListFiltered(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`FROM platform_alerts WHERE status = ? AND severity = ?`).
		WithArgs("open", "critical", 50, 100).
		WillReturnRows(sqlmock.NewRows(alertRowColumns()).AddRow(closedAlertRow()...))

	got, err := repo.List(context.Background(),
		alerts.Filter{Status: alerts.StatusOpen, Severity: alerts.SeverityCritical}, 50, 100)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	rec := got[0]
	if rec.ID != 8 || rec.Kind != "reconciliation_diffs_open" || rec.Status != "resolved" {
		t.Fatalf("扫描目标错位: %+v", rec)
	}
	if rec.ResourceType == nil || *rec.ResourceType != "invoice" {
		t.Errorf("resource_type 映射错误: %v", rec.ResourceType)
	}
	if rec.AcknowledgedBy == nil || *rec.AcknowledgedBy != 42 {
		t.Errorf("acknowledged_by 映射错误: %v", rec.AcknowledgedBy)
	}
	if rec.ResolvedBy == nil || *rec.ResolvedBy != 43 {
		t.Errorf("resolved_by 映射错误: %v", rec.ResolvedBy)
	}
	if rec.Resolution == nil || *rec.Resolution != "已扩容并复核" {
		t.Errorf("resolution 映射错误: %v", rec.Resolution)
	}
	mustMet(t, mock)
}

// TestAlertsRepoListOnlyStatus 单个筛选：只出现一个条件。
func TestAlertsRepoListOnlyStatus(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`FROM platform_alerts WHERE status = ? ORDER BY`).
		WithArgs("resolved", 10, 0).
		WillReturnRows(sqlmock.NewRows(alertRowColumns()))

	got, err := repo.List(context.Background(), alerts.Filter{Status: alerts.StatusResolved}, 10, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("空结果应为空切片，实际 %d 行", len(got))
	}
	if got == nil {
		t.Error("空结果不得返回 nil slice（JSON 会序列化成 null）")
	}
	mustMet(t, mock)
}

// TestAlertsRepoListRejectsNonPositiveLimit LIMIT 0 会静默返回空页 → 提前拒绝。
func TestAlertsRepoListRejectsNonPositiveLimit(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustAlertsRepo(t, db)
	if _, err := repo.List(context.Background(), alerts.Filter{}, 0, 0); err == nil {
		t.Fatal("limit<=0 必须报错")
	}
}

// TestAlertsRepoListRepoFailure DB 故障上抛。
func TestAlertsRepoListRepoFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`FROM platform_alerts`).WillReturnError(errors.New("connection reset"))
	if _, err := repo.List(context.Background(), alerts.Filter{}, 10, 0); err == nil {
		t.Fatal("DB 故障必须上抛")
	}
	mustMet(t, mock)
}

// TestAlertsRepoListScanError 扫描失败上抛（行形状与列数不符）。
func TestAlertsRepoListScanError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	// 少一列 → scan 目标不匹配。
	mock.ExpectQuery(`FROM platform_alerts`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "kind"}).AddRow(uint64(7), "x"))
	if _, err := repo.List(context.Background(), alerts.Filter{}, 10, 0); err == nil {
		t.Fatal("扫描失败必须上抛")
	}
	mustMet(t, mock)
}

// ── 计数 ──────────────────────────────────────────────────────────

// TestAlertsRepoCount WHERE 与 List 一致，参数只含筛选项。
func TestAlertsRepoCount(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM platform_alerts WHERE status = ? AND severity = ?`).
		WithArgs("open", "warning").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(17)))

	n, err := repo.Count(context.Background(),
		alerts.Filter{Status: alerts.StatusOpen, Severity: alerts.SeverityWarning})
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if n != 17 {
		t.Errorf("应为 17，实际 %d", n)
	}
	mustMet(t, mock)
}

// TestAlertsRepoCountUnfiltered 无筛选：不带 WHERE。
func TestAlertsRepoCountUnfiltered(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM platform_alerts`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))

	if _, err := repo.Count(context.Background(), alerts.Filter{}); err != nil {
		t.Fatalf("Count: %v", err)
	}
	mustMet(t, mock)
}

// TestAlertsRepoCountFailure DB 故障上抛。
func TestAlertsRepoCountFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`SELECT COUNT`).WillReturnError(errors.New("deadlock"))
	if _, err := repo.Count(context.Background(), alerts.Filter{}); err == nil {
		t.Fatal("DB 故障必须上抛")
	}
	mustMet(t, mock)
}

// ── 详情 ──────────────────────────────────────────────────────────

// TestAlertsRepoGet 成功路径。
func TestAlertsRepoGet(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`FROM platform_alerts WHERE id = ?`).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(alertRowColumns()).AddRow(openAlertRow()...))

	rec, err := repo.Get(context.Background(), 7)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if rec.ID != 7 || rec.Status != "open" {
		t.Fatalf("扫描目标错位: %+v", rec)
	}
	mustMet(t, mock)
}

// TestAlertsRepoGetNotFound sql.ErrNoRows → 域哨兵（404）。
func TestAlertsRepoGetNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`WHERE id = ?`).
		WithArgs(uint64(999)).
		WillReturnError(sql.ErrNoRows)

	_, err := repo.Get(context.Background(), 999)
	if !errors.Is(err, alerts.ErrAlertNotFound) {
		t.Fatalf("应为 ErrAlertNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestAlertsRepoGetFailureNotMasked DB 故障不得被翻译成「不存在」。
func TestAlertsRepoGetFailureNotMasked(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectQuery(`WHERE id = ?`).
		WithArgs(uint64(7)).
		WillReturnError(errors.New("connection refused"))

	_, err := repo.Get(context.Background(), 7)
	if err == nil {
		t.Fatal("DB 故障必须上抛")
	}
	if errors.Is(err, alerts.ErrAlertNotFound) {
		t.Fatalf("DB 故障不得伪装成 not found: %v", err)
	}
	mustMet(t, mock)
}

// ── 确认 ──────────────────────────────────────────────────────────

// TestAlertsRepoAcknowledge 条件更新 + 参数顺序 (adminID, at, id)。
func TestAlertsRepoAcknowledge(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectExec(`UPDATE platform_alerts
SET status = 'acknowledged',
    acknowledged_by = ?,
    acknowledged_at = ?
WHERE id = ? AND status = 'open'`).
		WithArgs(uint64(42), alertAdapterNow, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ok, err := repo.Acknowledge(context.Background(), 7, 42, alertAdapterNow)
	if err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if !ok {
		t.Error("影响 1 行应为 true")
	}
	mustMet(t, mock)
}

// TestAlertsRepoAcknowledgeZeroRows 影响 0 行 → false, nil（不是 error）。
func TestAlertsRepoAcknowledgeZeroRows(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectExec(`WHERE id = ? AND status = 'open'`).
		WithArgs(uint64(42), alertAdapterNow, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	ok, err := repo.Acknowledge(context.Background(), 7, 42, alertAdapterNow)
	if err != nil {
		t.Fatalf("影响 0 行不应报错: %v", err)
	}
	if ok {
		t.Error("影响 0 行应为 false")
	}
	mustMet(t, mock)
}

// TestAlertsRepoAcknowledgeRejectsZeroAdmin 操作人为 0 提前拒绝（不发 SQL）。
func TestAlertsRepoAcknowledgeRejectsZeroAdmin(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustAlertsRepo(t, db)
	if _, err := repo.Acknowledge(context.Background(), 7, 0, alertAdapterNow); err == nil {
		t.Fatal("操作人为 0 必须报错")
	}
}

// TestAlertsRepoAcknowledgeFailure DB 故障上抛。
func TestAlertsRepoAcknowledgeFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectExec(`UPDATE platform_alerts`).WillReturnError(errors.New("lock wait timeout"))
	if _, err := repo.Acknowledge(context.Background(), 7, 42, alertAdapterNow); err == nil {
		t.Fatal("DB 故障必须上抛")
	}
	mustMet(t, mock)
}

// ── 关闭 ──────────────────────────────────────────────────────────

// TestAlertsRepoResolveMustBackfillAcknowledgedAt 钉死 COALESCE 与参数顺序。
//
// 这是本文件**最重要**的一条：漏掉 `acknowledged_at = COALESCE(acknowledged_at, ?)`
// 会让「关闭未确认的告警」在 MySQL 上触发 ck_alert_ack_consistency。
func TestAlertsRepoResolveMustBackfillAcknowledgedAt(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectExec(`UPDATE platform_alerts
SET status = 'resolved',
    resolution = ?,
    resolved_by = ?,
    resolved_at = ?,
    acknowledged_at = COALESCE(acknowledged_at, ?)
WHERE id = ? AND status IN ('open', 'acknowledged')`).
		WithArgs("已扩容并复核", uint64(42), alertAdapterNow, alertAdapterNow, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ok, err := repo.Resolve(context.Background(), 7, 42, "已扩容并复核", alertAdapterNow)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !ok {
		t.Error("影响 1 行应为 true")
	}
	mustMet(t, mock)
}

// TestAlertsRepoResolveZeroRows 影响 0 行 → false, nil。
func TestAlertsRepoResolveZeroRows(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectExec(`WHERE id = ? AND status IN ('open', 'acknowledged')`).
		WithArgs("已处理完成", uint64(42), alertAdapterNow, alertAdapterNow, uint64(8)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	ok, err := repo.Resolve(context.Background(), 8, 42, "已处理完成", alertAdapterNow)
	if err != nil {
		t.Fatalf("影响 0 行不应报错: %v", err)
	}
	if ok {
		t.Error("影响 0 行应为 false")
	}
	mustMet(t, mock)
}

// TestAlertsRepoResolveRejectsEmpty 空说明提前拒绝（不发 SQL）。
func TestAlertsRepoResolveRejectsEmpty(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustAlertsRepo(t, db)
	if _, err := repo.Resolve(context.Background(), 7, 42, "   ", alertAdapterNow); err == nil {
		t.Fatal("空解决说明必须报错")
	}
	if _, err := repo.Resolve(context.Background(), 7, 0, "已处理完成", alertAdapterNow); err == nil {
		t.Fatal("操作人为 0 必须报错")
	}
}

// TestAlertsRepoResolveFailure DB 故障上抛。
func TestAlertsRepoResolveFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustAlertsRepo(t, db)

	mock.ExpectExec(`UPDATE platform_alerts`).WillReturnError(errors.New("check constraint violated"))
	if _, err := repo.Resolve(context.Background(), 7, 42, "已处理完成", alertAdapterNow); err == nil {
		t.Fatal("DB 故障必须上抛")
	}
	mustMet(t, mock)
}

// ── 列裁剪 ────────────────────────────────────────────────────────

// TestAlertColumnsExcludeInternal 列清单不得含内部字段。
func TestAlertColumnsExcludeInternal(t *testing.T) {
	for _, banned := range []string{"dedupe_key", "dedupe_active", "updated_at"} {
		if strings.Contains(alertColumns, banned) {
			t.Errorf("alertColumns 不得包含内部列 %q", banned)
		}
	}
	// 13 列：与 alertRowColumns 的列数一致（漏一列会让 scan 参数不匹配）。
	if got := len(strings.Split(alertColumns, ",")); got != len(alertRowColumns()) {
		t.Errorf("列数不一致：alertColumns=%d, 期望 %d", got, len(alertRowColumns()))
	}
}
