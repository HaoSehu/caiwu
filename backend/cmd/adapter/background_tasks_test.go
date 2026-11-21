package adapter

// 后台任务适配器测试：sqlmock 钉死「SQL 文本 + 参数顺序 + 扫描目标」。
//
// # 这份测试覆盖的失败姿态
//
//	成功      每条语句的成功路径（影响 1 行 / 返回 1 行）
//	404       查不到 → ErrTaskNotFound（Get / FindActiveByDedupe）
//	422 前置  非法 ID / 非法分页参数在触达 SQL 之前被拒
//	500       DB 故障原样上抛，不得被翻译成「去重冲突」或「不存在」
//
// 401 / 403 属传输层（claims 校验），本包不含 HTTP 层，由挂载方负责——
// 见回执 coordinatorTodo。
//
// # 三条必须钉死的接缝
//
//  1. **状态转移看 RowsAffected**：`UPDATE ... WHERE status='pending'` 在状态
//     不符时「执行成功、影响 0 行」。断言 0 行 → false，而不是 nil error。
//  2. **1062 的原文不得外泄**：驱动消息含 `Duplicate entry '…:…'`，
//     带出即泄漏去重键拼接格式。断言错误文本不含 `Duplicate entry`。
//  3. **Complete / Fail 的终态与 finished_at 在同一条语句**：断言 SQL 文本
//     同时含 `status = 'completed'`（或 `'failed'`）与 `finished_at = ?`，
//     且参数个数与顺序正确——分两次写会违反表上的 CHECK 约束。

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
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/platform/background"
)

// ── 夹具 ──────────────────────────────────────────────────────────

var bgAdapterNow = time.Date(2026, 11, 21, 9, 30, 0, 0, time.UTC)

// bgAdmin 是常用发起方。
var bgAdmin = background.Actor{Type: background.ActorAdmin, ID: 42}

// mustBackgroundRepo 构造仓储；失败即用例失败。
func mustBackgroundRepo(t *testing.T, db *sql.DB) *BackgroundTaskRepo {
	t.Helper()
	repo, err := NewBackgroundTaskRepo(db)
	if err != nil {
		t.Fatalf("NewBackgroundTaskRepo: %v", err)
	}
	return repo
}

// bgGetColumns 是 GetBackgroundTask 的列集（顺序与 SELECT 一致）。
func bgGetColumns() []string {
	return []string{
		"id", "kind", "status", "progress_percent", "payload_json", "result_json", "error",
		"dedupe_key", "created_by_type", "created_by_id", "started_at", "finished_at", "created_at",
	}
}

// bgGetRow 返回一行完整任务。各字段取不同的可辨识值：列序漂移时断言当场失败。
func bgGetRow() []driver.Value {
	return []driver.Value{
		uint64(101), "db_backup", "running", uint8(35),
		[]byte(`{"scope":"all"}`), []byte(`{"bytes":1024}`), sql.NullString{},
		sql.NullString{String: "backup:nightly", Valid: true},
		"admin", sql.NullInt64{Int64: 42, Valid: true},
		sql.NullTime{Time: bgAdapterNow, Valid: true},
		sql.NullTime{},
		bgAdapterNow.Add(-time.Hour),
	}
}

// bgListColumns 是 ListBackgroundTasksByCreator 的列集。
func bgListColumns() []string {
	return []string{
		"id", "kind", "status", "progress_percent", "payload_json", "error",
		"dedupe_key", "created_at", "finished_at",
	}
}

// ── 构造器 ────────────────────────────────────────────────────────

// TestBackgroundRepoRejectsNilDB 构造器 fail-closed。
func TestBackgroundRepoRejectsNilDB(t *testing.T) {
	if _, err := NewBackgroundTaskRepo(nil); err == nil {
		t.Fatal("nil DB 必须被拒绝")
	}
}

// TestBackgroundRepoZeroValueFailsClosed 零值适配器（绕过构造函数）调用任何方法都报错。
func TestBackgroundRepoZeroValueFailsClosed(t *testing.T) {
	var repo BackgroundTaskRepo
	ctx := context.Background()
	if _, err := repo.Get(ctx, 1); err == nil {
		t.Error("Get 应报未初始化")
	}
	if _, err := repo.Create(ctx, &background.CreateInput{}); err == nil {
		t.Error("Create 应报未初始化")
	}
	if _, err := repo.Claim(ctx, 1, bgAdapterNow); err == nil {
		t.Error("Claim 应报未初始化")
	}
	if _, err := repo.CountByCreator(ctx, bgAdmin); err == nil {
		t.Error("CountByCreator 应报未初始化")
	}
}

// ── Create ────────────────────────────────────────────────────────

// TestBackgroundRepoCreate 成功路径：INSERT 参数顺序 + 回读 + payload 快照回填。
func TestBackgroundRepoCreate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	payload := json.RawMessage(`{"scope":"all"}`)
	mock.ExpectExec(`INSERT INTO platform_background_tasks (
  kind, status, progress_percent, payload_json, dedupe_key,
  created_by_type, created_by_id
) VALUES (?, 'pending', 0, ?, ?, ?, ?)`).
		WithArgs("db_backup", []byte(payload), sql.NullString{String: "db:nightly", Valid: true},
			"admin", sql.NullInt64{Int64: 42, Valid: true}).
		WillReturnResult(sqlmock.NewResult(101, 1))

	mock.ExpectQuery(`SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       dedupe_key, created_by_type, created_by_id, started_at, finished_at, created_at
FROM platform_background_tasks
WHERE id = ?`).
		WithArgs(uint64(101)).
		WillReturnRows(sqlmock.NewRows(bgGetColumns()).AddRow(bgGetRow()...))

	task, err := repo.Create(context.Background(), &background.CreateInput{
		Kind:      background.KindDBBackup,
		Payload:   payload,
		DedupeKey: "db:nightly",
		Actor:     bgAdmin,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if task.ID != 101 || task.Kind != background.KindDBBackup || task.Status != background.StatusRunning {
		t.Fatalf("行映射错误: %+v", task)
	}
	if task.ProgressPercent != 35 {
		t.Errorf("progress 列未正确扫描: %d", task.ProgressPercent)
	}
	// 回读查询不选 payload_json；Create 必须用入参快照补上，否则调用方拿到的
	// 「刚创建的任务」缺了它刚传的参数。
	if string(task.Payload) != string(payload) {
		t.Errorf("payload 未回填: %s", string(task.Payload))
	}
	if task.DedupeKey != "db:nightly" {
		t.Errorf("去重键未回填: %q", task.DedupeKey)
	}
	if task.CreatedByType != background.ActorAdmin || task.CreatedByID != 42 {
		t.Errorf("发起方映射错误: %+v", task)
	}
	if task.StartedAt == nil || !task.StartedAt.Equal(bgAdapterNow) {
		t.Errorf("started_at 映射错误: %+v", task.StartedAt)
	}
	if task.FinishedAt != nil {
		t.Errorf("未结束的任务 finished_at 必须为 nil，实际 %v", task.FinishedAt)
	}
	if string(task.Result) != `{"bytes":1024}` {
		t.Errorf("result 映射错误: %s", string(task.Result))
	}
	mustMet(t, mock)
}

// TestBackgroundRepoCreateDuplicateDedupe 1062 → ErrDuplicateDedupe，且不带驱动原文。
func TestBackgroundRepoCreateDuplicateDedupe(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	mock.ExpectExec(`INSERT INTO platform_background_tasks`).
		WithArgs("plugin_scan", nil, sql.NullString{String: "plugin:3", Valid: true},
			"admin", sql.NullInt64{Int64: 42, Valid: true}).
		WillReturnError(&mysql.MySQLError{Number: 1062,
			Message: "Duplicate entry 'plugin:3:plugin_scan' for key 'uk_dedupe_active'"})

	_, err := repo.Create(context.Background(), &background.CreateInput{
		Kind:      background.KindPluginScan,
		DedupeKey: "plugin:3",
		Actor:     bgAdmin,
	})
	if !errors.Is(err, background.ErrDuplicateDedupe) {
		t.Fatalf("1062 应翻译成 ErrDuplicateDedupe，实际 %v", err)
	}
	// 驱动原文含冲突键值（去重键与 kind 的拼接），不得出现在错误里。
	if strings.Contains(err.Error(), "Duplicate entry") ||
		strings.Contains(err.Error(), "uk_dedupe_active") {
		t.Fatalf("错误文本泄露了唯一键细节: %q", err.Error())
	}
	mustMet(t, mock)
}

// TestBackgroundRepoCreateDBFailure 非 1062 的 DB 故障原样上抛（不得误判为去重）。
func TestBackgroundRepoCreateDBFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	boom := errors.New("connection reset by peer")
	mock.ExpectExec(`INSERT INTO platform_background_tasks`).
		WithArgs("db_backup", nil, sql.NullString{}, "admin", sql.NullInt64{Int64: 42, Valid: true}).
		WillReturnError(boom)

	_, err := repo.Create(context.Background(), &background.CreateInput{
		Kind: background.KindDBBackup, Actor: bgAdmin,
	})
	if !errors.Is(err, boom) {
		t.Fatalf("DB 故障必须可追溯，实际 %v", err)
	}
	if errors.Is(err, background.ErrDuplicateDedupe) {
		t.Fatal("DB 故障不得被当成去重冲突（上层会静默复用一条不存在的任务）")
	}
	mustMet(t, mock)
}

// TestBackgroundRepoCreateRejectsOversizedActorID 发起方 ID 超出 BIGINT 上限 → 报错且不触达 SQL。
func TestBackgroundRepoCreateRejectsOversizedActorID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	_, err := repo.Create(context.Background(), &background.CreateInput{
		Kind:  background.KindDBBackup,
		Actor: background.Actor{Type: background.ActorAdmin, ID: ^uint64(0)},
	})
	if err == nil {
		t.Fatal("超出 BIGINT 上限的 ID 必须被拒绝")
	}
	mustMet(t, mock) // 没有任何 SQL 被执行
}

// TestBackgroundRepoCreateReadBackFailure 插入成功但回读失败 → 报错（不得返回半成品）。
func TestBackgroundRepoCreateReadBackFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	mock.ExpectExec(`INSERT INTO platform_background_tasks`).
		WithArgs("db_backup", nil, sql.NullString{}, "admin", sql.NullInt64{Int64: 42, Valid: true}).
		WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectQuery(`FROM platform_background_tasks
WHERE id = ?`).
		WithArgs(uint64(7)).
		WillReturnError(errors.New("read timeout"))

	if _, err := repo.Create(context.Background(), &background.CreateInput{
		Kind: background.KindDBBackup, Actor: bgAdmin,
	}); err == nil {
		t.Fatal("回读失败必须报错（否则调用方拿到零值任务继续执行）")
	}
	mustMet(t, mock)
}

// ── 状态转移 ──────────────────────────────────────────────────────

// TestBackgroundRepoClaim 认领：SQL 必须带 `status = 'pending'`，按影响行数判定。
func TestBackgroundRepoClaim(t *testing.T) {
	t.Run("成功", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)

		mock.ExpectExec(`UPDATE platform_background_tasks
SET status = 'running', started_at = ?, progress_percent = 0
WHERE id = ? AND status = 'pending'`).
			WithArgs(sql.NullTime{Time: bgAdapterNow, Valid: true}, uint64(101)).
			WillReturnResult(sqlmock.NewResult(0, 1))

		ok, err := repo.Claim(context.Background(), 101, bgAdapterNow)
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if !ok {
			t.Fatal("影响 1 行应返回 true")
		}
		mustMet(t, mock)
	})

	t.Run("已被别人领走", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)

		mock.ExpectExec(`WHERE id = ? AND status = 'pending'`).
			WithArgs(sql.NullTime{Time: bgAdapterNow, Valid: true}, uint64(101)).
			WillReturnResult(sqlmock.NewResult(0, 0))

		ok, err := repo.Claim(context.Background(), 101, bgAdapterNow)
		if err != nil {
			t.Fatalf("0 行不是错误: %v", err)
		}
		if ok {
			t.Fatal("影响 0 行必须返回 false（并发认领的第二个 worker 不得执行任务）")
		}
		mustMet(t, mock)
	})

	t.Run("数据库故障", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)
		boom := errors.New("lock wait timeout")

		mock.ExpectExec(`UPDATE platform_background_tasks`).
			WithArgs(sql.NullTime{Time: bgAdapterNow, Valid: true}, uint64(101)).
			WillReturnError(boom)

		if _, err := repo.Claim(context.Background(), 101, bgAdapterNow); !errors.Is(err, boom) {
			t.Fatalf("故障必须可追溯，实际 %v", err)
		}
		mustMet(t, mock)
	})
}

// TestBackgroundRepoUpdateProgress 进度只在 running 可写（SQL 条件）。
func TestBackgroundRepoUpdateProgress(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	mock.ExpectExec(`UPDATE platform_background_tasks
SET progress_percent = ?
WHERE id = ? AND status = 'running'`).
		WithArgs(uint8(80), uint64(101)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ok, err := repo.UpdateProgress(context.Background(), 101, 80)
	if err != nil {
		t.Fatalf("UpdateProgress: %v", err)
	}
	if !ok {
		t.Fatal("影响 1 行应返回 true")
	}
	mustMet(t, mock)

	// 状态不符：0 行、无错误。
	mock.ExpectExec(`WHERE id = ? AND status = 'running'`).
		WithArgs(uint8(90), uint64(101)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	ok, err = repo.UpdateProgress(context.Background(), 101, 90)
	if err != nil {
		t.Fatalf("0 行不是错误: %v", err)
	}
	if ok {
		t.Fatal("影响 0 行必须返回 false")
	}
	mustMet(t, mock)
}

// TestBackgroundRepoComplete 完成：status 与 finished_at 必须在同一条 UPDATE。
func TestBackgroundRepoComplete(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	result := json.RawMessage(`{"rows":1200}`)
	mock.ExpectExec(`UPDATE platform_background_tasks
SET status = 'completed', progress_percent = 100, result_json = ?, finished_at = ?
WHERE id = ? AND status = 'running'`).
		WithArgs([]byte(result), sql.NullTime{Time: bgAdapterNow, Valid: true}, uint64(101)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ok, err := repo.Complete(context.Background(), 101, result, bgAdapterNow)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if !ok {
		t.Fatal("影响 1 行应返回 true")
	}
	mustMet(t, mock)
}

// TestBackgroundRepoCompleteWithoutResult 无结果时 result_json 写 NULL。
func TestBackgroundRepoCompleteWithoutResult(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	mock.ExpectExec(`SET status = 'completed', progress_percent = 100, result_json = ?, finished_at = ?`).
		WithArgs(nil, sql.NullTime{Time: bgAdapterNow, Valid: true}, uint64(101)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if _, err := repo.Complete(context.Background(), 101, nil, bgAdapterNow); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	mustMet(t, mock)
}

// TestBackgroundRepoFail 失败：status 与 finished_at 同一条语句，原因走 LEFT(?,500)。
func TestBackgroundRepoFail(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	mock.ExpectExec(`UPDATE platform_background_tasks
SET status = 'failed', error = LEFT(?, 500), result_json = ?, finished_at = ?
WHERE id = ? AND status = 'running'`).
		WithArgs("mysqldump 退出码 2", nil,
			sql.NullTime{Time: bgAdapterNow, Valid: true}, uint64(101)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ok, err := repo.Fail(context.Background(), 101, "mysqldump 退出码 2", bgAdapterNow)
	if err != nil {
		t.Fatalf("Fail: %v", err)
	}
	if !ok {
		t.Fatal("影响 1 行应返回 true")
	}
	mustMet(t, mock)
}

// ── 读路径 ────────────────────────────────────────────────────────

// TestBackgroundRepoGet 行映射 + 404。
func TestBackgroundRepoGet(t *testing.T) {
	t.Run("成功", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)

		mock.ExpectQuery(`SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       dedupe_key, created_by_type, created_by_id, started_at, finished_at, created_at
FROM platform_background_tasks
WHERE id = ?`).
			WithArgs(uint64(101)).
			WillReturnRows(sqlmock.NewRows(bgGetColumns()).AddRow(bgGetRow()...))

		task, err := repo.Get(context.Background(), 101)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if task.ID != 101 || task.Kind != background.KindDBBackup ||
			task.Status != background.StatusRunning || task.ProgressPercent != 35 {
			t.Fatalf("行映射错误: %+v", task)
		}
		if task.CreatedByType != background.ActorAdmin || task.CreatedByID != 42 {
			t.Errorf("发起方映射错误: %+v", task)
		}
		if task.Error != "" {
			t.Errorf("成功任务的 error 应为空，实际 %q", task.Error)
		}
		mustMet(t, mock)
	})

	t.Run("不存在", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)

		mock.ExpectQuery(`FROM platform_background_tasks
WHERE id = ?`).
			WithArgs(uint64(101)).
			WillReturnError(sql.ErrNoRows)

		if _, err := repo.Get(context.Background(), 101); !errors.Is(err, background.ErrTaskNotFound) {
			t.Fatalf("应为 ErrTaskNotFound，实际 %v", err)
		}
		mustMet(t, mock)
	})

	t.Run("ID 为 0 不发查询", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)

		if _, err := repo.Get(context.Background(), 0); !errors.Is(err, background.ErrTaskNotFound) {
			t.Fatalf("ID=0 应为 ErrTaskNotFound，实际 %v", err)
		}
		mustMet(t, mock)
	})

	t.Run("数据库故障", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)
		boom := errors.New("read timeout")

		mock.ExpectQuery(`FROM platform_background_tasks`).
			WithArgs(uint64(101)).
			WillReturnError(boom)

		if _, err := repo.Get(context.Background(), 101); !errors.Is(err, boom) {
			t.Fatalf("故障必须可追溯（不得伪装成 404），实际 %v", err)
		}
		mustMet(t, mock)
	})
}

// TestBackgroundRepoGetSelectsPayload 钉死「Get 必须选 payload_json」。
//
// # 这条用例曾经是反向的
//
// 初版 `GetBackgroundTask` 漏选 `payload_json` 与 `dedupe_key`，
// 当时的测试用「Payload 必须为 nil」把缺陷当成契约钉住了。
// 后果：worker 领到任务后不知道该做什么（payload 恒为 nil）。
//
// 现在列集补齐，本用例改为**正向断言**——一旦有人再把列删掉，它会失败。
func TestBackgroundRepoGetSelectsPayload(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	mock.ExpectQuery(`SELECT id, kind, status, progress_percent, payload_json, result_json, error,
       dedupe_key, created_by_type, created_by_id, started_at, finished_at, created_at
FROM platform_background_tasks`).
		WithArgs(uint64(101)).
		WillReturnRows(sqlmock.NewRows(bgGetColumns()).AddRow(bgGetRow()...))

	task, err := repo.Get(context.Background(), 101)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(task.Payload) == 0 {
		t.Fatal("Get 必须选出 payload_json（worker 按它执行任务）")
	}
	if task.DedupeKey != "backup:nightly" {
		t.Fatalf("DedupeKey 不符：%q", task.DedupeKey)
	}
	mustMet(t, mock)
}

// TestBackgroundRepoGetRejectsNegativeCreatorID 列里出现负的发起方 ID → 报错（数据异常）。
func TestBackgroundRepoGetRejectsNegativeCreatorID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	row := bgGetRow()
	// 按列名定位而不是硬编码索引：列集增删时这里不会悄悄改错字段。
	cols := bgGetColumns()
	idx := -1
	for i, c := range cols {
		if c == "created_by_id" {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatal("bgGetColumns 里没有 created_by_id（列集变了，测试需要同步）")
	}
	row[idx] = sql.NullInt64{Int64: -1, Valid: true}

	mock.ExpectQuery(`FROM platform_background_tasks`).
		WithArgs(uint64(101)).
		WillReturnRows(sqlmock.NewRows(bgGetColumns()).AddRow(row...))

	if _, err := repo.Get(context.Background(), 101); err == nil {
		t.Fatal("负的 created_by_id 必须报错（不得夹取成 0 伪装成系统主体）")
	}
	mustMet(t, mock)
}

// TestBackgroundRepoFindActiveByDedupe 去重回查：空键传 NULL、参数顺序正确。
func TestBackgroundRepoFindActiveByDedupe(t *testing.T) {
	t.Run("有键", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)

		mock.ExpectQuery(`SELECT id, kind, status, progress_percent, created_at
FROM platform_background_tasks
WHERE dedupe_active = CONCAT(?, ':', ?)
LIMIT 1`).
			WithArgs("plugin:3", "plugin_scan").
			WillReturnRows(sqlmock.NewRows([]string{"id", "kind", "status", "progress_percent", "created_at"}).
				AddRow(uint64(77), "plugin_scan", "running", uint8(20), bgAdapterNow))

		task, err := repo.FindActiveByDedupe(context.Background(), background.KindPluginScan, "plugin:3")
		if err != nil {
			t.Fatalf("FindActiveByDedupe: %v", err)
		}
		if task.ID != 77 || task.Status != background.StatusRunning || task.ProgressPercent != 20 {
			t.Fatalf("投影映射错误: %+v", task)
		}
		mustMet(t, mock)
	})

	t.Run("空键传 NULL", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)

		// 空去重键在适配器里**提前返回 ErrTaskNotFound**（不走 SQL）：
		// 生成列在 dedupe_key IS NULL 时产出 NULL，SQL 查不到任何行。
		// 为了让「不去重」的语义留在 Go 侧而不是藏在三值逻辑里，
		// 适配器显式短路——这条用例验证的正是那条短路。
		// 不设 ExpectQuery：空键不应触达数据库。
		if _, err := repo.FindActiveByDedupe(context.Background(), background.KindDBBackup, ""); !errors.Is(err, background.ErrTaskNotFound) {
			t.Fatalf("空结果应为 ErrTaskNotFound，实际 %v", err)
		}
		mustMet(t, mock)
	})

	t.Run("不存在", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := mustBackgroundRepo(t, db)

		mock.ExpectQuery(`WHERE dedupe_active = CONCAT(?, ':', ?)`).
			WithArgs("plugin:3", "plugin_scan").
			WillReturnError(sql.ErrNoRows)

		if _, err := repo.FindActiveByDedupe(context.Background(), background.KindPluginScan, "plugin:3"); !errors.Is(err, background.ErrTaskNotFound) {
			t.Fatalf("应为 ErrTaskNotFound，实际 %v", err)
		}
		mustMet(t, mock)
	})
}

// TestBackgroundRepoListByCreator 参数顺序 (type, id, limit, offset) + 行映射。
func TestBackgroundRepoListByCreator(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	mock.ExpectQuery(`SELECT id, kind, status, progress_percent, payload_json, error, dedupe_key,
       created_at, finished_at
FROM platform_background_tasks
WHERE created_by_type = ? AND created_by_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?`).
		WithArgs("admin", sql.NullInt64{Int64: 42, Valid: true}, int32(20), int32(40)).
		WillReturnRows(sqlmock.NewRows(bgListColumns()).
			AddRow(uint64(3), "db_backup", "failed", uint8(60),
				[]byte(`{}`), sql.NullString{String: "磁盘满", Valid: true},
				sql.NullString{String: "backup:nightly", Valid: true},
				bgAdapterNow, sql.NullTime{Time: bgAdapterNow, Valid: true}).
			AddRow(uint64(2), "plugin_scan", "pending", uint8(0),
				[]byte(`{}`), sql.NullString{}, sql.NullString{},
				bgAdapterNow, sql.NullTime{}))

	items, err := repo.ListByCreator(context.Background(), bgAdmin, 20, 40)
	if err != nil {
		t.Fatalf("ListByCreator: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("应返回 2 行，实际 %d", len(items))
	}
	if items[0].ID != 3 || items[0].Status != background.StatusFailed || items[0].Error != "磁盘满" {
		t.Errorf("首行映射错误: %+v", items[0])
	}
	if items[0].FinishedAt == nil {
		t.Error("失败任务的 finished_at 不得丢")
	}
	if items[1].Error != "" || items[1].FinishedAt != nil {
		t.Errorf("未结束行映射错误: %+v", items[1])
	}
	if items[1].CreatedByType != background.ActorAdmin || items[1].CreatedByID != 42 {
		t.Errorf("发起方未回填: %+v", items[1])
	}
	mustMet(t, mock)
}

// TestBackgroundRepoListByCreatorRejectsBadPaging 非法分页在触达 SQL 前被拒。
func TestBackgroundRepoListByCreatorRejectsBadPaging(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)
	ctx := context.Background()

	if _, err := repo.ListByCreator(ctx, bgAdmin, 0, 0); err == nil {
		t.Error("limit=0 必须被拒绝（LIMIT 0 会静默返回空页）")
	}
	if _, err := repo.ListByCreator(ctx, bgAdmin, 10, -1); err == nil {
		t.Error("负 offset 必须被拒绝")
	}
	if _, err := repo.ListByCreator(ctx, bgAdmin, 1<<40, 0); err == nil {
		t.Error("超出 int32 的 limit 必须被拒绝")
	}
	mustMet(t, mock) // 无 SQL 执行
}

// TestBackgroundRepoCountByCreator 计数参数与返回值。
func TestBackgroundRepoCountByCreator(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM platform_background_tasks
WHERE created_by_type = ? AND created_by_id = ?`).
		WithArgs("admin", sql.NullInt64{Int64: 42, Valid: true}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(7)))

	n, err := repo.CountByCreator(context.Background(), bgAdmin)
	if err != nil {
		t.Fatalf("CountByCreator: %v", err)
	}
	if n != 7 {
		t.Errorf("计数错误: %d", n)
	}
	mustMet(t, mock)
}

// TestBackgroundRepoCountFailure 计数失败必须上抛（否则分页 total 变成 0）。
func TestBackgroundRepoCountFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustBackgroundRepo(t, db)
	boom := errors.New("deadlock found")

	mock.ExpectQuery(`SELECT COUNT(*) FROM platform_background_tasks`).
		WithArgs("admin", sql.NullInt64{Int64: 42, Valid: true}).
		WillReturnError(boom)

	if _, err := repo.CountByCreator(context.Background(), bgAdmin); !errors.Is(err, boom) {
		t.Fatalf("故障必须可追溯，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── 端到端语义（内存替身 + 适配器接口一致性）─────────────────────

// TestBackgroundRepoImplementsRepository 编译期断言的可读版本：
// 接口形状漂移时这条用例会先失败（而不是等某一处调用点报错）。
func TestBackgroundRepoImplementsRepository(t *testing.T) {
	var repo any = &BackgroundTaskRepo{}
	if _, ok := repo.(background.Repository); !ok {
		t.Fatal("*BackgroundTaskRepo 必须实现 background.Repository")
	}
}
