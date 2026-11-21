package adapter

// dashboard 适配器的 sqlmock 测试：钉死八条查询的口径与降级语义。
//
// # 必须钉死的四点
//
//  1. **今日口径的时间边界由参数传入**：SQL 里**不得**出现 `CURDATE()` /
//     `NOW()`——数据库会话时区是 UTC，而业务口径是 Asia/Shanghai。
//  2. **待退款用 requires_refund_state**：`requires_refund` 是「曾被打标」
//     的审计痕迹，置 1 后不复位；用它会让这个数字只增不减。
//  3. **工单用 status IN (0,1,2)**：3 是已关闭，算进来会让红点永不消失。
//  4. **表不存在 → 0（降级），其它故障 → 0 + degraded；全部失败 → error**。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/dashboard"
)

// dashboardAdapterDayStart / End 是测试用的「今日」边界（UTC）。
var (
	dashboardAdapterDayStart = time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)
	dashboardAdapterDayEnd   = time.Date(2026, 11, 21, 16, 0, 0, 0, time.UTC)
)

// mustDashboardRepo 构造仓储；失败即用例失败。
func mustDashboardRepo(t *testing.T, db *sql.DB) *DashboardRepo {
	t.Helper()
	repo, err := NewDashboardRepo(db)
	if err != nil {
		t.Fatalf("NewDashboardRepo: %v", err)
	}
	return repo
}

// expectCount 为一条 COUNT 查询排期望。
func expectCount(mock sqlmock.Sqlmock, fragment string, value int64) {
	mock.ExpectQuery(fragment).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(value))
}

// expectAllCounters 为六个 COUNT 排期望（顺序与 dashboardCounters 一致）。
func expectAllCounters(mock sqlmock.Sqlmock) {
	expectCount(mock, "FROM platform_alerts WHERE status = 'open'", 3)
	expectCount(mock, "FROM tickets WHERE status IN (0, 1, 2)", 7)
	expectCount(mock, "FROM referral_referral_withdrawals WHERE status = 0", 2)
	expectCount(mock, "FROM finance_operations WHERE status = 'ack_pending'", 1)
	expectCount(mock, "FROM finance_reconciliation_diffs WHERE status = 'open'", 4)
	expectCount(mock, "FROM billing_invoices WHERE requires_refund_state = 'flagged'", 5)
	mock.ExpectQuery("FROM billing_invoices WHERE status = 'paid'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(123456)))
	mock.ExpectQuery("FROM billing_recharge_records WHERE direction = 'in'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(654321)))
}

// ── 构造器 ────────────────────────────────────────────────────────

// TestNewDashboardRepoRejectsNilDB nil DB 即拒绝。
func TestNewDashboardRepoRejectsNilDB(t *testing.T) {
	if _, err := NewDashboardRepo(nil); err == nil {
		t.Fatal("nil DB 时 NewDashboardRepo 必须报错")
	}
}

// TestDashboardRepoZeroValueFails 零值适配器报错而不是 panic。
func TestDashboardRepoZeroValueFails(t *testing.T) {
	var repo DashboardRepo
	if _, _, err := repo.Snapshot(context.Background(), dashboardAdapterDayStart, dashboardAdapterDayEnd); err == nil {
		t.Fatal("零值适配器的 Snapshot 必须报错")
	}
}

// TestDashboardSnapshotZeroTimeIsError 零值边界 → 错误（否则今日口径退化成全表）。
func TestDashboardSnapshotZeroTimeIsError(t *testing.T) {
	db, _ := newMockDB(t)
	repo := mustDashboardRepo(t, db)
	if _, _, err := repo.Snapshot(context.Background(), time.Time{}, dashboardAdapterDayEnd); err == nil {
		t.Fatal("零值 dayStart 必须报错")
	}
	if _, _, err := repo.Snapshot(context.Background(), dashboardAdapterDayStart, time.Time{}); err == nil {
		t.Fatal("零值 dayEnd 必须报错")
	}
}

// ── 成功路径 ──────────────────────────────────────────────────────

// TestDashboardSnapshotSuccess 八个计数器全部读出。
func TestDashboardSnapshotSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDashboardRepo(t, db)
	expectAllCounters(mock)

	counts, failures, err := repo.Snapshot(context.Background(), dashboardAdapterDayStart, dashboardAdapterDayEnd)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("无失败时 failures 应为空，实际 %v", failures)
	}
	want := dashboard.Counts{
		OpenAlerts: 3, PendingTickets: 7, PendingWithdrawals: 2,
		AckPendingOperations: 1, ReconciliationDiffsOpen: 4, RequiresRefund: 5,
		TodayIncomeCents: 123456, TodayRechargeCents: 654321,
	}
	if counts != want {
		t.Fatalf("计数器不符\n实际: %+v\n期望: %+v", counts, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("未消费全部期望：%v", err)
	}
}

// TestDashboardSnapshotSQLAvoidsDBClock SQL 不得依赖数据库时钟。
//
// 这条断言是间接的：`ExpectQuery` 用片段匹配，只要实现改成 `CURDATE()`，
// 下面这几条期望就匹配不上（会报「call to Query ... was not expected」）。
func TestDashboardSnapshotSQLAvoidsDBClock(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDashboardRepo(t, db)
	expectAllCounters(mock)
	if _, _, err := repo.Snapshot(context.Background(), dashboardAdapterDayStart, dashboardAdapterDayEnd); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	// 时间参数必须是显式传入的 UTC 值（WithArgs 已在 expectAllCounters 里钉死）。
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("今日口径必须用传入的时间参数（不得用 CURDATE/NOW）：%v", err)
	}
}

// TestDashboardSnapshotTimeArgsAreUTC 时间参数以 UTC 传入。
func TestDashboardSnapshotTimeArgsAreUTC(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDashboardRepo(t, db)
	expectAllCounters(mock)
	// 故意传本地时区的等值时刻：实现必须自己 .UTC()，否则驱动会按
	// loc=UTC 解释本地字面值（偏移 8 小时）。
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("加载时区: %v", err)
	}
	localStart := dashboardAdapterDayStart.In(shanghai) // 同一时刻，不同时区对象
	if _, _, err := repo.Snapshot(context.Background(), localStart, dashboardAdapterDayEnd); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("时间参数应被统一转 UTC：%v", err)
	}
}

// ── 降级语义 ──────────────────────────────────────────────────────

// TestDashboardSnapshotMissingTableIsZero 表不存在 → 0，不算失败。
func TestDashboardSnapshotMissingTableIsZero(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDashboardRepo(t, db)
	mock.ExpectQuery("FROM platform_alerts WHERE status = 'open'").
		WillReturnError(errors.New("Error 1146: Table 'caiwu.platform_alerts' doesn't exist"))
	expectCount(mock, "FROM tickets WHERE status IN (0, 1, 2)", 7)
	expectCount(mock, "FROM referral_referral_withdrawals WHERE status = 0", 2)
	expectCount(mock, "FROM finance_operations WHERE status = 'ack_pending'", 1)
	expectCount(mock, "FROM finance_reconciliation_diffs WHERE status = 'open'", 4)
	expectCount(mock, "FROM billing_invoices WHERE requires_refund_state = 'flagged'", 5)
	mock.ExpectQuery("FROM billing_invoices WHERE status = 'paid'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(0)))
	mock.ExpectQuery("FROM billing_recharge_records WHERE direction = 'in'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(0)))

	counts, failures, err := repo.Snapshot(context.Background(), dashboardAdapterDayStart, dashboardAdapterDayEnd)
	if err != nil {
		t.Fatalf("表不存在不应让整体失败：%v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("表不存在是真实 0（不是降级），实际 failures=%v", failures)
	}
	if counts.OpenAlerts != 0 || counts.PendingTickets != 7 {
		t.Fatalf("迁移中期的部分可用状态不对：%+v", counts)
	}
}

// TestDashboardSnapshotOneFailureIsDegraded 单点故障 → 0 + failures 记名。
func TestDashboardSnapshotOneFailureIsDegraded(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDashboardRepo(t, db)
	expectCount(mock, "FROM platform_alerts WHERE status = 'open'", 3)
	expectCount(mock, "FROM tickets WHERE status IN (0, 1, 2)", 7)
	mock.ExpectQuery("FROM referral_referral_withdrawals WHERE status = 0").
		WillReturnError(errors.New("lock wait timeout"))
	expectCount(mock, "FROM finance_operations WHERE status = 'ack_pending'", 1)
	expectCount(mock, "FROM finance_reconciliation_diffs WHERE status = 'open'", 4)
	expectCount(mock, "FROM billing_invoices WHERE requires_refund_state = 'flagged'", 5)
	mock.ExpectQuery("FROM billing_invoices WHERE status = 'paid'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(0)))
	mock.ExpectQuery("FROM billing_recharge_records WHERE direction = 'in'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(0)))

	counts, failures, err := repo.Snapshot(context.Background(), dashboardAdapterDayStart, dashboardAdapterDayEnd)
	if err != nil {
		t.Fatalf("单点故障不应让整体失败：%v", err)
	}
	if len(failures) != 1 {
		t.Fatalf("failures 应只含 1 项，实际 %v", failures)
	}
	if _, ok := failures["pending_withdrawals"]; !ok {
		t.Fatalf("失败字段应为 pending_withdrawals，实际 %v", failures)
	}
	if counts.PendingWithdrawals != 0 {
		t.Fatalf("失败字段应降级为 0，实际 %d", counts.PendingWithdrawals)
	}
	if counts.PendingTickets != 7 {
		t.Fatalf("其余字段应保留，实际 %+v", counts)
	}
}

// TestDashboardSnapshotAllFailuresIsError 全部失败 → error。
func TestDashboardSnapshotAllFailuresIsError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDashboardRepo(t, db)
	boom := errors.New("connection refused")
	mock.ExpectQuery("FROM platform_alerts").WillReturnError(boom)
	mock.ExpectQuery("FROM tickets").WillReturnError(boom)
	mock.ExpectQuery("FROM referral_referral_withdrawals").WillReturnError(boom)
	mock.ExpectQuery("FROM finance_operations").WillReturnError(boom)
	mock.ExpectQuery("FROM finance_reconciliation_diffs").WillReturnError(boom)
	mock.ExpectQuery("FROM billing_invoices WHERE requires_refund_state").WillReturnError(boom)
	mock.ExpectQuery("FROM billing_invoices WHERE status = 'paid'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnError(boom)
	mock.ExpectQuery("FROM billing_recharge_records").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnError(boom)

	_, failures, err := repo.Snapshot(context.Background(), dashboardAdapterDayStart, dashboardAdapterDayEnd)
	if err == nil {
		t.Fatal("全部计数器失败必须返回错误（否则是一张假的「一切正常」仪表盘）")
	}
	if len(failures) != 8 {
		t.Fatalf("failures 应含 8 项供排障，实际 %d", len(failures))
	}
	if !strings.Contains(err.Error(), "全部") {
		t.Fatalf("错误文案应说明全部失败，实际 %v", err)
	}
}

// TestDashboardSnapshotNullSumIsZero SUM 返回 NULL 时按 0 处理。
func TestDashboardSnapshotNullSumIsZero(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDashboardRepo(t, db)
	expectCount(mock, "FROM platform_alerts WHERE status = 'open'", 0)
	expectCount(mock, "FROM tickets WHERE status IN (0, 1, 2)", 0)
	expectCount(mock, "FROM referral_referral_withdrawals WHERE status = 0", 0)
	expectCount(mock, "FROM finance_operations WHERE status = 'ack_pending'", 0)
	expectCount(mock, "FROM finance_reconciliation_diffs WHERE status = 'open'", 0)
	expectCount(mock, "FROM billing_invoices WHERE requires_refund_state = 'flagged'", 0)
	// COALESCE 已兜住；这里模拟驱动返回 NULL（防御性路径）。
	mock.ExpectQuery("FROM billing_invoices WHERE status = 'paid'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(sql.NullInt64{}))
	mock.ExpectQuery("FROM billing_recharge_records WHERE direction = 'in'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(sql.NullInt64{}))

	counts, _, err := repo.Snapshot(context.Background(), dashboardAdapterDayStart, dashboardAdapterDayEnd)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if counts.TodayIncomeCents != 0 || counts.TodayRechargeCents != 0 {
		t.Fatalf("NULL SUM 应按 0 处理，实际 %+v", counts)
	}
}

// TestDashboardSnapshotNegativeCountClamped 负计数不转成巨大 uint64。
//
// COUNT 理论上非负，但脏数据 / 聚合改写可能产生负值；`uint64(-1)` 会是
// 18446744073709551615，前端会显示一个天文数字。
func TestDashboardSnapshotNegativeCountClamped(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustDashboardRepo(t, db)
	expectCount(mock, "FROM platform_alerts WHERE status = 'open'", -1)
	expectCount(mock, "FROM tickets WHERE status IN (0, 1, 2)", 0)
	expectCount(mock, "FROM referral_referral_withdrawals WHERE status = 0", 0)
	expectCount(mock, "FROM finance_operations WHERE status = 'ack_pending'", 0)
	expectCount(mock, "FROM finance_reconciliation_diffs WHERE status = 'open'", 0)
	expectCount(mock, "FROM billing_invoices WHERE requires_refund_state = 'flagged'", 0)
	mock.ExpectQuery("FROM billing_invoices WHERE status = 'paid'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(0)))
	mock.ExpectQuery("FROM billing_recharge_records WHERE direction = 'in'").
		WithArgs(dashboardAdapterDayStart, dashboardAdapterDayEnd).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(0)))

	counts, _, err := repo.Snapshot(context.Background(), dashboardAdapterDayStart, dashboardAdapterDayEnd)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if counts.OpenAlerts != 0 {
		t.Fatalf("负计数应被夹到 0，实际 %d", counts.OpenAlerts)
	}
}
