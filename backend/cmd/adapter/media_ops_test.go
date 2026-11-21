package adapter

// 媒体运维仓储（`MediaOpsRepo`）的 sqlmock 单测。
//
// 断言对象是**接缝**（适配器 ↔ database/sql）：SQL 形状、扫描顺序、
// 错误不被吞掉。与同目录其它 sqlmock 用例共用 `newMockDB` / `mustMet`
// 与 `fragmentMatcher`（空白归一后的子串匹配）。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// ── 构造与 fail-closed ──────────────────────────────────────────────────

// TestMediaOpsRepoRejectNilDB 构造函数必须拒绝 nil DB。
func TestMediaOpsRepoRejectNilDB(t *testing.T) {
	if _, err := NewMediaOpsRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造 MediaOpsRepo")
	}
}

// TestMediaOpsRepoZeroValueFails 零值适配器必须报错而不是 panic。
func TestMediaOpsRepoZeroValueFails(t *testing.T) {
	var repo MediaOpsRepo
	if _, err := repo.MediaUsageByDisk(context.Background()); !errors.Is(err, errMediaOpsRepoNotReady) {
		t.Fatalf("零值适配器应返回未初始化错误，实际 %v", err)
	}
}

// ── 成功路径 ────────────────────────────────────────────────────────────

// TestMediaUsageByDiskSuccess 聚合结果按列序扫描，驱动标识原样传递。
//
// 闭集外的 disk（插件自定义 slug）**必须原样返回**：过滤是域层的职责
// （见 media_ops.go 文件头），适配器在这里丢行会让「域层按闭集挑」变成
// 唯一真源之外的第二个过滤点。
func TestMediaUsageByDiskSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustMediaOpsRepo(t, db)

	rows := sqlmock.NewRows([]string{"disk", "file_count", "total_bytes"}).
		AddRow("local", int64(5), int64(1024)).
		AddRow("qiniu", int64(9), int64(999)).
		AddRow("s3", int64(0), int64(0))
	mock.ExpectQuery(mediaUsageByDiskSQL).WillReturnRows(rows)

	out, err := repo.MediaUsageByDisk(context.Background())
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("应返回 3 行，实际 %d", len(out))
	}
	if string(out[0].Disk) != "local" || out[0].FileCount != 5 || out[0].TotalBytes != 1024 {
		t.Fatalf("第 1 行映射错误: %+v", out[0])
	}
	if string(out[1].Disk) != "qiniu" || out[1].FileCount != 9 || out[1].TotalBytes != 999 {
		t.Fatalf("闭集外的 disk 必须原样返回: %+v", out[1])
	}
	if out[2].FileCount != 0 || out[2].TotalBytes != 0 {
		t.Fatalf("零用量行映射错误: %+v", out[2])
	}
	mustMet(t, mock)
}

// TestMediaUsageByDiskEmpty 空表返回空切片（不是 nil，也不是错误）。
func TestMediaUsageByDiskEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustMediaOpsRepo(t, db)

	mock.ExpectQuery(mediaUsageByDiskSQL).
		WillReturnRows(sqlmock.NewRows([]string{"disk", "file_count", "total_bytes"}))

	out, err := repo.MediaUsageByDisk(context.Background())
	if err != nil {
		t.Fatalf("空表不应报错: %v", err)
	}
	if out == nil {
		t.Fatal("应返回空切片而不是 nil")
	}
	if len(out) != 0 {
		t.Fatalf("空表应返回 0 行，实际 %d", len(out))
	}
	mustMet(t, mock)
}

// ── 故障路径 ────────────────────────────────────────────────────────────

// TestMediaUsageByDiskQueryError 查询失败必须原样上抛（不得返回零值 + nil）。
func TestMediaUsageByDiskQueryError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustMediaOpsRepo(t, db)

	boom := errors.New("connection reset")
	mock.ExpectQuery(mediaUsageByDiskSQL).WillReturnError(boom)

	out, err := repo.MediaUsageByDisk(context.Background())
	if err == nil {
		t.Fatal("查询失败必须返回错误")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("错误必须可被 errors.Is 追溯，实际 %v", err)
	}
	if out != nil {
		t.Fatalf("失败时不得返回部分结果: %+v", out)
	}
	mustMet(t, mock)
}

// TestMediaUsageByDiskScanError 列类型不匹配（如 total_bytes 返回字符串）必须报错。
func TestMediaUsageByDiskScanError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := mustMediaOpsRepo(t, db)

	rows := sqlmock.NewRows([]string{"disk", "file_count", "total_bytes"}).
		AddRow("local", int64(1), "not-a-number")
	mock.ExpectQuery(mediaUsageByDiskSQL).WillReturnRows(rows)

	if _, err := repo.MediaUsageByDisk(context.Background()); err == nil {
		t.Fatal("扫描失败必须返回错误")
	}
	mustMet(t, mock)
}

// ── SQL 形状 ────────────────────────────────────────────────────────────

// TestMediaUsageByDiskSQLShape 钉死两条关键形状：GROUP BY disk + 无 WHERE。
//
// 「无 WHERE」是刻意的：闭集过滤属于域层（见文件头），SQL 里加
// `disk IN (...)` 会让新增驱动必须改两处，漂移时新驱动永远显示 0 文件。
func TestMediaUsageByDiskSQLShape(t *testing.T) {
	// 空白归一后比对：手写 SQL 的缩进/换行不承载语义。
	norm := strings.Join(strings.Fields(mediaUsageByDiskSQL), " ")
	for _, want := range []string{
		"SELECT disk, COUNT(*) AS file_count, COALESCE(SUM(size_bytes), 0) AS total_bytes",
		"FROM content_media_files",
		"GROUP BY disk",
		"ORDER BY disk ASC",
	} {
		if !strings.Contains(norm, strings.Join(strings.Fields(want), " ")) {
			t.Fatalf("SQL 缺少片段 %q\n实际: %s", want, norm)
		}
	}
	if strings.Contains(strings.ToUpper(norm), "WHERE") {
		t.Fatal("SQL 不得带 WHERE（闭集过滤属于域层）")
	}
}

// ── 辅助 ────────────────────────────────────────────────────────────────

// mustMediaOpsRepo 构造一个接到 sqlmock 的适配器。
func mustMediaOpsRepo(t *testing.T, db *sql.DB) *MediaOpsRepo {
	t.Helper()
	repo, err := NewMediaOpsRepo(db)
	if err != nil {
		t.Fatalf("构造 MediaOpsRepo 失败: %v", err)
	}
	return repo
}
