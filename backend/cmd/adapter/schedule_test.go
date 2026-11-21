package adapter

// 定时任务台账适配器的 sqlmock 用例。
//
// # 断言什么
//
// 与 `sqlmock_test.go` 的约定一致：用**有序断言**（ExpectQuery/ExpectExec +
// WithArgs）与**可控结果集**（NewRows），钉死三件事：
//
//  1. **语句文本**：列清单、WHERE、ORDER BY、LIMIT/OFFSET 一个都不能少；
//  2. **参数顺序**：`taskKey, statuses..., limit, offset` 的顺序错位会让
//     筛选条件跑进 LIMIT 的位置；
//  3. **扫描目标**：列顺序改了而 Scan 没改，`duration_ms` 会被读进 `error_msg`，
//     不报错但数据全错。
//
// # 为什么还要断言「不选哪些列」
//
// 台账有 summary / rule_description / source 等列，契约不暴露。适配器一旦
// 顺手 `SELECT *`，这些字段就会在响应里悄悄出现——这类漂移在审查里最难发现。
// 因此有一条用例直接检查列清单常量里没有这些词。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/platform/schedule"
)

// scheduleTestColumns 是读语句的列清单（独立写一份，不复用生产常量）。
//
// 不复用是有意的：生产常量被误改时，这一份会让「列清单变了但 Scan 没变」
// 立刻表现为扫描错位失败；复用同一个常量则两处一起变，测试仍然全绿。
var scheduleTestColumns = []string{
	"id", "task_key", "status", "attempt", "duration_ms", "error_msg",
	"queued_at", "started_at", "finished_at", "created_at",
}

// schedRow 造一行，参数顺序与 scheduleTestColumns 一致。
func schedRow(id uint64, taskKey, status string, attempt int,
	duration any, errMsg any, queuedAt, startedAt, finishedAt any, createdAt time.Time,
) []driver.Value {
	return []driver.Value{id, taskKey, status, attempt, duration, errMsg,
		queuedAt, startedAt, finishedAt, createdAt}
}

// schedRows 用给定行构造结果集。
func schedRows(rows ...[]driver.Value) *sqlmock.Rows {
	out := sqlmock.NewRows(scheduleTestColumns)
	for _, r := range rows {
		out.AddRow(r...)
	}
	return out
}

// newScheduleRepoForTest 构造适配器。
func newScheduleRepoForTest(t *testing.T, db *sql.DB) *ScheduleRepo {
	t.Helper()
	repo, err := NewScheduleRepo(db)
	if err != nil {
		t.Fatalf("NewScheduleRepo: %v", err)
	}
	return repo
}

// ── LastRunIDs ────────────────────────────────────────────────────

// TestScheduleLastRunIDs 分组聚合的语句与结果。
func TestScheduleLastRunIDs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	mock.ExpectQuery(`SELECT task_key, MAX(id) AS last_run_id FROM platform_schedule_task_runs GROUP BY task_key`).
		WillReturnRows(sqlmock.NewRows([]string{"task_key", "last_run_id"}).
			AddRow("service-auto-renew", uint64(9)).
			AddRow("log-archive", uint64(4)))

	got, err := repo.LastRunIDs(context.Background())
	if err != nil {
		t.Fatalf("LastRunIDs: %v", err)
	}
	if got["service-auto-renew"] != 9 || got["log-archive"] != 4 {
		t.Errorf("结果不符: %v", got)
	}
	mustMet(t, mock)
}

// ── RunsByIDs ─────────────────────────────────────────────────────

// TestScheduleRunsByIDs 批量回读的语句、参数顺序与列裁剪。
func TestScheduleRunsByIDs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	created := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	started := created.Add(-time.Minute)
	finished := created.Add(time.Second)
	mock.ExpectQuery(`FROM platform_schedule_task_runs WHERE id IN (?,?,?)`).
		WithArgs(uint64(9), uint64(4), uint64(2)).
		WillReturnRows(schedRows(
			schedRow(9, "service-auto-renew", "failed", 2, int64(1500), "boom",
				started, started, finished, created),
			schedRow(4, "log-archive", "success", 1, nil, nil,
				nil, started, finished, created),
		))

	got, err := repo.RunsByIDs(context.Background(), []uint64{9, 4, 2})
	if err != nil {
		t.Fatalf("RunsByIDs: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应返回 2 条，实际 %d", len(got))
	}
	if got[0].ID != 9 || got[0].TaskKey != "service-auto-renew" || got[0].RawStatus != "failed" {
		t.Errorf("首行扫描错位: %+v", got[0])
	}
	if got[0].Attempt != 2 {
		t.Errorf("attempt 应为 2，实际 %d", got[0].Attempt)
	}
	if got[0].DurationMS == nil || *got[0].DurationMS != 1500 {
		t.Errorf("duration_ms 应为 1500，实际 %v", got[0].DurationMS)
	}
	if got[0].Error != "boom" {
		t.Errorf("error 应为 boom，实际 %q", got[0].Error)
	}
	if got[0].FinishedAt == nil || !got[0].FinishedAt.Equal(finished) {
		t.Errorf("finished_at 应为 %s，实际 %v", finished, got[0].FinishedAt)
	}
	// NULL 列
	if got[1].DurationMS != nil {
		t.Errorf("NULL duration_ms 应转成 nil，实际 %v", got[1].DurationMS)
	}
	if got[1].Error != "" {
		t.Errorf("NULL error_msg 应为空串，实际 %q", got[1].Error)
	}
	if got[1].QueuedAt != nil {
		t.Errorf("NULL queued_at 应转成 nil，实际 %v", got[1].QueuedAt)
	}
	mustMet(t, mock)
}

// TestScheduleRunsByIDsEmpty 空 ids 不发 SQL。
func TestScheduleRunsByIDsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	got, err := repo.RunsByIDs(context.Background(), nil)
	if err != nil {
		t.Fatalf("RunsByIDs(nil): %v", err)
	}
	if len(got) != 0 {
		t.Errorf("空 ids 应返回空切片，实际 %d 条", len(got))
	}
	// 没有 Expect* 被消费即证明没发 SQL。
	mustMet(t, mock)
}

// ── ConsecutiveFailures ───────────────────────────────────────────

// TestScheduleConsecutiveFailures 连续失败的聚合语句。
func TestScheduleConsecutiveFailures(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	mock.ExpectQuery(`WHERE r.status = 'failed'`).
		WillReturnRows(sqlmock.NewRows([]string{"task_key", "consecutive_failures"}).
			AddRow("service-auto-renew", int64(3)))

	got, err := repo.ConsecutiveFailures(context.Background())
	if err != nil {
		t.Fatalf("ConsecutiveFailures: %v", err)
	}
	if got["service-auto-renew"] != 3 {
		t.Errorf("连续失败应为 3，实际 %v", got)
	}
	mustMet(t, mock)
}

// TestScheduleConsecutiveFailuresSQLShape 连续失败语句的关键子查询必须在。
func TestScheduleConsecutiveFailuresSQLShape(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	// 子查询是这条语句的全部语义：少了它，所有 failed 行都会被算成连续失败。
	mock.ExpectQuery(`SELECT MAX(x.id) FROM platform_schedule_task_runs AS x WHERE x.task_key = r.task_key AND x.status <> 'failed'`).
		WillReturnRows(sqlmock.NewRows([]string{"task_key", "consecutive_failures"}))
	if _, err := repo.ConsecutiveFailures(context.Background()); err != nil {
		t.Fatalf("ConsecutiveFailures: %v", err)
	}
	mustMet(t, mock)
}

// ── ListRunsForTask / CountRunsForTask ────────────────────────────

// TestScheduleListRunsNoFilter 不筛状态时的语句与参数顺序。
func TestScheduleListRunsNoFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	created := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`WHERE task_key = ? ORDER BY id DESC LIMIT ? OFFSET ?`).
		WithArgs("service-auto-renew", int32(20), int32(40)).
		WillReturnRows(schedRows(
			schedRow(3, "service-auto-renew", "success", 1, nil, nil, nil, nil, nil, created),
		))

	got, err := repo.ListRunsForTask(context.Background(), "service-auto-renew", nil, 20, 40)
	if err != nil {
		t.Fatalf("ListRunsForTask: %v", err)
	}
	if len(got) != 1 || got[0].ID != 3 {
		t.Errorf("结果不符: %+v", got)
	}
	mustMet(t, mock)
}

// TestScheduleListRunsWithFilter 筛状态时的 IN 列表与参数顺序。
func TestScheduleListRunsWithFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	mock.ExpectQuery(`WHERE task_key = ? AND status IN (?,?) ORDER BY id DESC LIMIT ? OFFSET ?`).
		WithArgs("service-auto-renew", "queued", "running", int32(10), int32(0)).
		WillReturnRows(schedRows())
	got, err := repo.ListRunsForTask(context.Background(), "service-auto-renew",
		[]string{"queued", "running"}, 10, 0)
	if err != nil {
		t.Fatalf("ListRunsForTask: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("空结果集应返回空切片，实际 %d", len(got))
	}
	mustMet(t, mock)
}

// TestScheduleListRunsBadPaging 超 int32 的分页参数必须拒绝（不静默溢出）。
func TestScheduleListRunsBadPaging(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	if _, err := repo.ListRunsForTask(context.Background(), "k", nil, 1<<40, 0); err == nil {
		t.Error("limit 溢出 int32 必须报错")
	}
	if _, err := repo.ListRunsForTask(context.Background(), "k", nil, 20, 1<<40); err == nil {
		t.Error("offset 溢出 int32 必须报错")
	}
	mustMet(t, mock)
}

// TestScheduleCountRunsMatchesListWHERE 计数的 WHERE 必须与列表一致。
func TestScheduleCountRunsMatchesListWHERE(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	mock.ExpectQuery(`SELECT COUNT(*) FROM platform_schedule_task_runs WHERE task_key = ?`).
		WithArgs("log-archive").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(7)))
	got, err := repo.CountRunsForTask(context.Background(), "log-archive", nil)
	if err != nil {
		t.Fatalf("CountRunsForTask: %v", err)
	}
	if got != 7 {
		t.Errorf("总数应为 7，实际 %d", got)
	}
	mustMet(t, mock)

	mock.ExpectQuery(`SELECT COUNT(*) FROM platform_schedule_task_runs WHERE task_key = ? AND status IN (?)`).
		WithArgs("log-archive", "failed").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(2)))
	got, err = repo.CountRunsForTask(context.Background(), "log-archive", []string{"failed"})
	if err != nil {
		t.Fatalf("CountRunsForTask(filtered): %v", err)
	}
	if got != 2 {
		t.Errorf("总数应为 2，实际 %d", got)
	}
	mustMet(t, mock)
}

// TestScheduleReadsSelectNoForbiddenColumns 读语句列清单不得含契约之外的列。
func TestScheduleReadsSelectNoForbiddenColumns(t *testing.T) {
	forbidden := []string{"summary", "rule_description", "manual_retry_at", "manual_retry_by", "updated_at", "source", "queue", "parent_run_id"}
	words := make(map[string]bool)
	for _, f := range strings.FieldsFunc(scheduleRunColumns, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\t' || r == '\r'
	}) {
		words[f] = true
	}
	for _, col := range forbidden {
		if words[col] {
			t.Errorf("读语句列清单不得包含 %q: %s", col, scheduleRunColumns)
		}
	}
	// 正面断言：必须选的列一个都不能少。
	for _, col := range []string{"id", "task_key", "status", "attempt", "duration_ms",
		"error_msg", "queued_at", "started_at", "finished_at", "created_at"} {
		if !words[col] {
			t.Errorf("读语句列清单缺少 %q: %s", col, scheduleRunColumns)
		}
	}
}

// ── ActiveRunForTask ──────────────────────────────────────────────

// TestScheduleActiveRunForTask 只认 queued / running；无记录返回 nil。
func TestScheduleActiveRunForTask(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	created := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`WHERE task_key = ? AND status IN ('queued', 'running') ORDER BY id DESC LIMIT 1`).
		WithArgs("service-auto-renew").
		WillReturnRows(schedRows(
			schedRow(11, "service-auto-renew", "running", 1, nil, nil, nil, nil, nil, created),
		))
	got, err := repo.ActiveRunForTask(context.Background(), "service-auto-renew")
	if err != nil {
		t.Fatalf("ActiveRunForTask: %v", err)
	}
	if got == nil || got.ID != 11 || got.RawStatus != "running" {
		t.Fatalf("结果不符: %+v", got)
	}
	mustMet(t, mock)

	mock.ExpectQuery(`FROM platform_schedule_task_runs WHERE task_key = ? AND status IN ('queued', 'running')`).
		WithArgs("log-archive").
		WillReturnRows(schedRows())
	got, err = repo.ActiveRunForTask(context.Background(), "log-archive")
	if err != nil {
		t.Fatalf("ActiveRunForTask(空): %v", err)
	}
	if got != nil {
		t.Errorf("无活跃记录应返回 nil，实际 %+v", got)
	}
	mustMet(t, mock)
}

// ── ReclaimStale ──────────────────────────────────────────────────

// TestScheduleReclaimStale 回收语句与参数顺序。
func TestScheduleReclaimStale(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	cutoff := now.Add(-960 * time.Second)
	mock.ExpectExec(`UPDATE platform_schedule_task_runs SET status = 'failed', error_msg = ?, finished_at = ?, updated_at = ? WHERE task_key = ? AND status IN ('queued', 'running') AND COALESCE(updated_at, queued_at, started_at, created_at) <= ?`).
		WithArgs(reclaimErrorText, now, now, "service-auto-renew", cutoff).
		WillReturnResult(sqlmock.NewResult(0, 2))
	got, err := repo.ReclaimStale(context.Background(), "service-auto-renew", 960, now)
	if err != nil {
		t.Fatalf("ReclaimStale: %v", err)
	}
	if got != 2 {
		t.Errorf("回收条数应为 2，实际 %d", got)
	}
	mustMet(t, mock)
}

// TestScheduleReclaimStaleClampsLease 租约低于 60 秒时按 60 秒算。
func TestScheduleReclaimStaleClampsLease(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	cutoff := now.Add(-60 * time.Second)
	mock.ExpectExec(`COALESCE(updated_at, queued_at, started_at, created_at) <= ?`).
		WithArgs(reclaimErrorText, now, now, "k", cutoff).
		WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := repo.ReclaimStale(context.Background(), "k", 1, now); err != nil {
		t.Fatalf("ReclaimStale: %v", err)
	}
	mustMet(t, mock)
}

// ── CreateManualRun ───────────────────────────────────────────────

// TestScheduleCreateManualRun 插入语句与参数顺序。
func TestScheduleCreateManualRun(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(`INSERT INTO platform_schedule_task_runs ( task_key, task_name, rule_description, source, queue, status, attempt, summary, queued_at, created_at, updated_at )`).
		WithArgs("service-auto-renew", "服务自动续费", "automation",
			[]byte(`{"admin_user_id":42}`), now, now, now).
		WillReturnResult(sqlmock.NewResult(77, 1))
	id, err := repo.CreateManualRun(context.Background(), schedule.ManualRunInput{
		TaskKey: "service-auto-renew", TaskName: "服务自动续费", Queue: "automation",
		AdminID: 42, Now: now,
	})
	if err != nil {
		t.Fatalf("CreateManualRun: %v", err)
	}
	if id != 77 {
		t.Errorf("新 id 应为 77，实际 %d", id)
	}
	mustMet(t, mock)
}

// TestScheduleCreateManualRunBadID 非正数 id 必须报错。
func TestScheduleCreateManualRunBadID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(`INSERT INTO platform_schedule_task_runs`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := repo.CreateManualRun(context.Background(), schedule.ManualRunInput{
		TaskKey: "k", TaskName: "n", Queue: "automation", AdminID: 1, Now: now,
	}); err == nil {
		t.Fatal("非正数 id 必须报错")
	}
	mustMet(t, mock)
}

// TestScheduleCreateManualRunWritesManualMarker 语句必须写死人工触发的两个标记列。
func TestScheduleCreateManualRunWritesManualMarker(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	// rule_description='手动触发' / source='manual_trigger' / status='queued' / attempt=1
	mock.ExpectExec(`'手动触发', 'manual_trigger', ?, 'queued', 1`).
		WithArgs("k", "n", "automation", []byte(`{"admin_user_id":1}`), now, now, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	if _, err := repo.CreateManualRun(context.Background(), schedule.ManualRunInput{
		TaskKey: "k", TaskName: "n", Queue: "automation", AdminID: 1, Now: now,
	}); err != nil {
		t.Fatalf("CreateManualRun: %v", err)
	}
	mustMet(t, mock)
}

// ── FailQueuedRun ─────────────────────────────────────────────────

// TestScheduleFailQueuedRun CAS 语义：1 行 = 成功，0 行 = 已被别人改动。
func TestScheduleFailQueuedRun(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(`UPDATE platform_schedule_task_runs SET status = 'failed', error_msg = ?, finished_at = ?, updated_at = ? WHERE id = ? AND status = 'queued'`).
		WithArgs("cause", now, now, uint64(5)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	ok, err := repo.FailQueuedRun(context.Background(), 5, "cause", now)
	if err != nil {
		t.Fatalf("FailQueuedRun: %v", err)
	}
	if !ok {
		t.Error("影响 1 行应返回 true")
	}
	mustMet(t, mock)

	mock.ExpectExec(`WHERE id = ? AND status = 'queued'`).
		WithArgs("cause", now, now, uint64(6)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	ok, err = repo.FailQueuedRun(context.Background(), 6, "cause", now)
	if err != nil {
		t.Fatalf("FailQueuedRun(0行): %v", err)
	}
	if ok {
		t.Error("影响 0 行应返回 false")
	}
	mustMet(t, mock)
}

// TestScheduleFailQueuedRunRejectsZeroID id=0 直接拒绝（不发 SQL）。
func TestScheduleFailQueuedRunRejectsZeroID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	if _, err := repo.FailQueuedRun(context.Background(), 0, "x", time.Now()); err == nil {
		t.Fatal("id=0 必须被拒绝")
	}
	mustMet(t, mock)
}

// ── GetRun ────────────────────────────────────────────────────────

// TestScheduleGetRun 单行回读与「不存在」语义。
func TestScheduleGetRun(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	created := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM platform_schedule_task_runs WHERE id = ?`).
		WithArgs(uint64(5)).
		WillReturnRows(schedRows(
			schedRow(5, "service-auto-renew", "failed", 1, nil, "boom", nil, nil, nil, created),
		))
	got, err := repo.GetRun(context.Background(), 5)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got == nil || got.ID != 5 || got.Error != "boom" {
		t.Fatalf("结果不符: %+v", got)
	}
	mustMet(t, mock)

	mock.ExpectQuery(`FROM platform_schedule_task_runs WHERE id = ?`).
		WithArgs(uint64(6)).
		WillReturnRows(schedRows())
	if _, err := repo.GetRun(context.Background(), 6); !errors.Is(err, schedule.ErrTaskNotFound) {
		t.Fatalf("无行应返回 ErrTaskNotFound，实际 %v", err)
	}
	mustMet(t, mock)

	if _, err := repo.GetRun(context.Background(), 0); !errors.Is(err, schedule.ErrTaskNotFound) {
		t.Fatalf("id=0 应返回 ErrTaskNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestScheduleScanClampsAttempt 台账里的 attempt=0 对外按 1 处理。
func TestScheduleScanClampsAttempt(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	created := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`WHERE id = ?`).
		WithArgs(uint64(1)).
		WillReturnRows(schedRows(
			schedRow(1, "k", "success", 0, nil, nil, nil, nil, nil, created),
		))
	got, err := repo.GetRun(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.Attempt != 1 {
		t.Errorf("attempt=0 应归一为 1，实际 %d", got.Attempt)
	}
	mustMet(t, mock)
}

// ── AutomationSettings ────────────────────────────────────────────

// TestScheduleAutomationSettings 读平台设置；NULL 值映射为空串。
func TestScheduleAutomationSettings(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	mock.ExpectQuery(`SELECT item_key, item_value FROM platform_settings WHERE group_key = ?`).
		WithArgs("automation").
		WillReturnRows(sqlmock.NewRows([]string{"item_key", "item_value"}).
			AddRow("billing_maintenance_schedule_mode", "hourly").
			AddRow("billing_maintenance_schedule_time", nil))
	got, err := repo.AutomationSettings(context.Background(), "automation")
	if err != nil {
		t.Fatalf("AutomationSettings: %v", err)
	}
	if got["billing_maintenance_schedule_mode"] != "hourly" {
		t.Errorf("mode 读取错误: %v", got)
	}
	// NULL 值 → 空串（而不是丢键）：丢键会让调用方无法区分「没配」与「配成空」。
	if v, ok := got["billing_maintenance_schedule_time"]; !ok || v != "" {
		t.Errorf("NULL 值应映射为空串，实际 %q / %v", v, ok)
	}
	mustMet(t, mock)
}

// TestScheduleAutomationSettingsMissingTable 表不存在 → ErrSettingsUnavailable。
func TestScheduleAutomationSettingsMissingTable(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	// 用驱动真实错误类型构造 1146（isMissingTable 按错误码判定）。
	mock.ExpectQuery(`FROM platform_settings`).
		WillReturnError(mysql1146())
	if _, err := repo.AutomationSettings(context.Background(), "automation"); !errors.Is(err, schedule.ErrSettingsUnavailable) {
		t.Fatalf("表不存在应返回 ErrSettingsUnavailable，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestScheduleAutomationSettingsOtherError 其它故障不得误报成「表不存在」。
func TestScheduleAutomationSettingsOtherError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newScheduleRepoForTest(t, db)
	mock.ExpectQuery(`FROM platform_settings`).
		WillReturnError(sql.ErrConnDone)
	_, err := repo.AutomationSettings(context.Background(), "automation")
	if err == nil {
		t.Fatal("故障必须返回错误")
	}
	if errors.Is(err, schedule.ErrSettingsUnavailable) {
		t.Errorf("连接故障不得被当成「表不存在」: %v", err)
	}
	mustMet(t, mock)
}

// ── 构造与零值 ────────────────────────────────────────────────────

// TestScheduleRepoNotReady 零值适配器的方法必须报错而不是 panic。
func TestScheduleRepoNotReady(t *testing.T) {
	var repo ScheduleRepo
	ctx := context.Background()
	now := time.Now()
	cases := map[string]func() error{
		"LastRunIDs":          func() error { _, err := repo.LastRunIDs(ctx); return err },
		"RunsByIDs":           func() error { _, err := repo.RunsByIDs(ctx, []uint64{1}); return err },
		"ConsecutiveFailures": func() error { _, err := repo.ConsecutiveFailures(ctx); return err },
		"ListRunsForTask":     func() error { _, err := repo.ListRunsForTask(ctx, "k", nil, 20, 0); return err },
		"CountRunsForTask":    func() error { _, err := repo.CountRunsForTask(ctx, "k", nil); return err },
		"ActiveRunForTask":    func() error { _, err := repo.ActiveRunForTask(ctx, "k"); return err },
		"ReclaimStale":        func() error { _, err := repo.ReclaimStale(ctx, "k", 960, now); return err },
		"CreateManualRun":     func() error { _, err := repo.CreateManualRun(ctx, schedule.ManualRunInput{}); return err },
		"FailQueuedRun":       func() error { _, err := repo.FailQueuedRun(ctx, 1, "x", now); return err },
		"GetRun":              func() error { _, err := repo.GetRun(ctx, 1); return err },
		"AutomationSettings": func() error {
			_, err := repo.AutomationSettings(ctx, "automation")
			return err
		},
	}
	for name, call := range cases {
		if err := call(); err == nil {
			t.Errorf("%s 在零值适配器上必须报错", name)
		}
	}
}

// TestNewScheduleRepoRejectsNilDB fail-closed。
func TestNewScheduleRepoRejectsNilDB(t *testing.T) {
	if _, err := NewScheduleRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}

// mysql1146 构造一个 MySQL 1146（表不存在）驱动错误。
//
// 用真实驱动类型而不是自定义 error：`isMissingTable` 按 `*mysql.MySQLError`
// 的错误码判定，用替身类型会让这条用例永远测不到真实分支。
func mysql1146() error {
	return &mysql.MySQLError{Number: 1146, Message: "Table 'caiwu.platform_settings' doesn't exist"}
}
