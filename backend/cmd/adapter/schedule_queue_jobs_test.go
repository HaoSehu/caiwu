package adapter

// schedulequeue 适配器的 sqlmock 测试：钉死「SQL 文本 + 参数顺序 + 扫描目标」。
//
// # 必须钉死的四点
//
//  1. **failed 筛选展开成 ('failed','dead')**：否则 dead（重试耗尽，
//     最需要人工介入）的记录在「失败」筛选里看不到。
//  2. **列表与计数共用同一个 WHERE 构造**：两处手写是「最后一页为空」
//     与「total 与 list 不符」的经典来源。
//  3. **重试的 CAS 条件**：`WHERE id=? AND status IN ('failed','dead')`。
//     少了条件会对 delivered / processing 也生效。
//  4. **重试同时清 attempts / last_error / claimed_at / claim_token**：
//     保留 attempts 会让下一次失败立刻撞上限；保留租约痕迹会让
//     「processing 但 claimed_at 是旧的」产生歧义。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/schedulequeue"
)

// queueAdapterNow 是测试用的固定时刻。
var queueAdapterNow = time.Date(2026, 11, 21, 9, 30, 0, 0, time.UTC)

func mustScheduleQueueRepo(t *testing.T, db *sql.DB) *ScheduleQueueRepo {
	t.Helper()
	repo, err := NewScheduleQueueRepo(db)
	if err != nil {
		t.Fatalf("NewScheduleQueueRepo: %v", err)
	}
	return repo
}

// queueRowColumns 是读语句的列集（顺序与 SELECT 一致）。
func queueRowColumns() []string {
	return []string{
		"id", "event_type", "aggregate_type", "status", "attempts",
		"next_attempt_at", "last_error", "created_at",
	}
}

// queueRow 返回一行 outbox 记录。
func queueRow(id uint64, rawStatus string, attempts uint32, lastError sql.NullString) []driver.Value {
	return []driver.Value{
		id, "invoice.paid", "invoice", rawStatus, attempts,
		sql.NullTime{Time: queueAdapterNow, Valid: true},
		lastError, queueAdapterNow,
	}
}

// ── 构造器 ────────────────────────────────────────────────────────

// TestNewScheduleQueueRepoRejectsNilDB nil DB 即拒绝。
func TestNewScheduleQueueRepoRejectsNilDB(t *testing.T) {
	if _, err := NewScheduleQueueRepo(nil); err == nil {
		t.Fatal("nil DB 时必须报错")
	}
}

// TestScheduleQueueRepoZeroValueFails 零值适配器报错而不是 panic。
func TestScheduleQueueRepoZeroValueFails(t *testing.T) {
	var repo ScheduleQueueRepo
	if _, err := repo.List(context.Background(), schedulequeue.Filter{}, 20, 0); err == nil {
		t.Fatal("零值适配器的 List 必须报错")
	}
	if _, err := repo.Count(context.Background(), schedulequeue.Filter{}); err == nil {
		t.Fatal("零值适配器的 Count 必须报错")
	}
	if _, err := repo.Get(context.Background(), 1); err == nil {
		t.Fatal("零值适配器的 Get 必须报错")
	}
	if _, err := repo.Retry(context.Background(), 1, queueAdapterNow); err == nil {
		t.Fatal("零值适配器的 Retry 必须报错")
	}
}

// ── 读路径 ────────────────────────────────────────────────────────

// TestScheduleQueueListNoFilter 不筛状态：只带 queue 条件。
func TestScheduleQueueListNoFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	rows := sqlmock.NewRows(queueRowColumns()).
		AddRow(queueRow(3, "failed", 3, sql.NullString{String: "gateway timeout", Valid: true})...)
	mock.ExpectQuery("SELECT id, event_type, aggregate_type, status, attempts, next_attempt_at, last_error, created_at FROM platform_outbox WHERE (? = '' OR aggregate_type = ?) ORDER BY id DESC LIMIT ? OFFSET ?").
		WithArgs("", "", int32(20), int32(0)).
		WillReturnRows(rows)

	got, err := repo.List(context.Background(), schedulequeue.Filter{}, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应有 1 行，实际 %d", len(got))
	}
	if got[0].RawStatus != "failed" || got[0].LastError != "gateway timeout" {
		t.Fatalf("扫描目标不对：%+v", got[0])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("未消费全部期望：%v", err)
	}
}

// TestScheduleQueueListFailedExpandsDead failed 筛选在 SQL 里展开成 ('failed','dead')。
func TestScheduleQueueListFailedExpandsDead(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	rows := sqlmock.NewRows(queueRowColumns()).
		AddRow(queueRow(2, "dead", 10, sql.NullString{String: "gave up", Valid: true})...)
	mock.ExpectQuery("AND status IN (?,?)").
		WithArgs("", "", "failed", "dead", int32(20), int32(0)).
		WillReturnRows(rows)

	got, err := repo.List(context.Background(),
		schedulequeue.Filter{Status: schedulequeue.StatusFailed}, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].RawStatus != "dead" {
		t.Fatalf("应返回 dead 行，实际 %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("状态展开或参数顺序不符：%v", err)
	}
}

// TestScheduleQueueListQueueFilter queue 作为 aggregate_type 等值过滤。
func TestScheduleQueueListQueueFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	mock.ExpectQuery("WHERE (? = '' OR aggregate_type = ?)").
		WithArgs("invoice", "invoice", int32(10), int32(20)).
		WillReturnRows(sqlmock.NewRows(queueRowColumns()))
	if _, err := repo.List(context.Background(),
		schedulequeue.Filter{Queue: "invoice"}, 10, 20); err != nil {
		t.Fatalf("List: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("参数不符：%v", err)
	}
}

// TestScheduleQueueCountSameWhere 计数的 WHERE 与列表一致（同样的参数序列）。
func TestScheduleQueueCountSameWhere(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	mock.ExpectQuery("SELECT COUNT(*) FROM platform_outbox WHERE (? = '' OR aggregate_type = ?) AND status IN (?,?)").
		WithArgs("invoice", "invoice", "failed", "dead").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(2)))
	got, err := repo.Count(context.Background(), schedulequeue.Filter{
		Status: schedulequeue.StatusFailed, Queue: "invoice",
	})
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if got != 2 {
		t.Fatalf("应为 2，实际 %d", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("计数的 WHERE 应与列表一致：%v", err)
	}
}

// TestScheduleQueueListRepoFailure 仓储故障原样上抛。
func TestScheduleQueueListRepoFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	mock.ExpectQuery("FROM platform_outbox").
		WithArgs("", "", int32(20), int32(0)).
		WillReturnError(errors.New("connection refused"))
	if _, err := repo.List(context.Background(), schedulequeue.Filter{}, 20, 0); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
}

// TestScheduleQueueGetSuccess 按 ID 取一条。
func TestScheduleQueueGetSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	mock.ExpectQuery("FROM platform_outbox WHERE id = ?").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows(queueRowColumns()).
			AddRow(queueRow(5, "pending", 0, sql.NullString{})...))
	got, err := repo.Get(context.Background(), 5)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != 5 || got.RawStatus != "pending" {
		t.Fatalf("扫描结果不对：%+v", got)
	}
	if got.LastError != "" {
		t.Fatalf("NULL last_error 应为空串，实际 %q", got.LastError)
	}
}

// TestScheduleQueueGetNotFound 查不到 → ErrJobNotFound。
func TestScheduleQueueGetNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	mock.ExpectQuery("FROM platform_outbox WHERE id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(queueRowColumns()))
	_, err := repo.Get(context.Background(), 9)
	if !errors.Is(err, schedulequeue.ErrJobNotFound) {
		t.Fatalf("应为 ErrJobNotFound，实际 %v", err)
	}
}

// TestScheduleQueueGetZeroIDIsNotFound id=0 直接 404（不发 SQL）。
func TestScheduleQueueGetZeroIDIsNotFound(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	_, err := repo.Get(context.Background(), 0)
	if !errors.Is(err, schedulequeue.ErrJobNotFound) {
		t.Fatalf("id=0 应为 ErrJobNotFound，实际 %v", err)
	}
}

// ── 重试 ──────────────────────────────────────────────────────────

// TestScheduleQueueRetrySuccess 重试：CAS 条件 + 六个列同时写。
func TestScheduleQueueRetrySuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	// 参数顺序：next_attempt_at, updated_at, id（两个时刻是同一个值，但仍是
	// 两个占位符——只传一次的写法会少一个参数）。
	mock.ExpectExec("UPDATE platform_outbox SET status = 'pending', attempts = 0, next_attempt_at = ?, last_error = NULL, claimed_at = NULL, claim_token = NULL, updated_at = ? WHERE id = ? AND status IN ('failed', 'dead')").
		WithArgs(queueAdapterNow, queueAdapterNow, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ok, err := repo.Retry(context.Background(), 7, queueAdapterNow)
	if err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if !ok {
		t.Fatal("影响 1 行时 Retry 应返回 true")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 文本或参数顺序不符：%v", err)
	}
}

// TestScheduleQueueRetryCASMiss 影响 0 行 → false（不是 error）。
func TestScheduleQueueRetryCASMiss(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	mock.ExpectExec("UPDATE platform_outbox").
		WithArgs(queueAdapterNow, queueAdapterNow, uint64(8)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	ok, err := repo.Retry(context.Background(), 8, queueAdapterNow)
	if err != nil {
		t.Fatalf("CAS 落空不应报错（由用例层回查区分 404/409）：%v", err)
	}
	if ok {
		t.Fatal("影响 0 行时 Retry 应返回 false")
	}
}

// TestScheduleQueueRetryTimeIsUTC 时间参数统一 UTC。
func TestScheduleQueueRetryTimeIsUTC(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("加载时区: %v", err)
	}
	local := queueAdapterNow.In(shanghai) // 同一时刻，不同时区对象
	mock.ExpectExec("UPDATE platform_outbox").
		WithArgs(queueAdapterNow.UTC(), queueAdapterNow.UTC(), uint64(3)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := repo.Retry(context.Background(), 3, local); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("时间参数应被统一转 UTC：%v", err)
	}
}

// TestScheduleQueueRetryRepoFailure 仓储故障上抛。
func TestScheduleQueueRetryRepoFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	mock.ExpectExec("UPDATE platform_outbox").
		WithArgs(queueAdapterNow, queueAdapterNow, uint64(4)).
		WillReturnError(errors.New("lock wait timeout"))
	if _, err := repo.Retry(context.Background(), 4, queueAdapterNow); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
}

// TestScheduleQueueRetryZeroIDRetry zero id → false，不发 SQL。
func TestScheduleQueueRetryZeroIDRetry(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustScheduleQueueRepo(t, db)
	ok, err := repo.Retry(context.Background(), 0, queueAdapterNow)
	if err != nil {
		t.Fatalf("id=0 不应报错：%v", err)
	}
	if ok {
		t.Fatal("id=0 应返回 false")
	}
}

// TestScheduleQueueColumnsExcludeSensitive 列清单不含 payload / claim_token。
func TestScheduleQueueColumnsExcludeSensitive(t *testing.T) {
	for _, forbidden := range []string{"payload", "claim_token", "trace_id", "updated_at"} {
		if strings.Contains(scheduleQueueColumns, forbidden) {
			t.Fatalf("列清单不得包含 %q（契约未声明，会扩大泄露面）", forbidden)
		}
	}
}
