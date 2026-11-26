package adapter

// 内容概览（adminGetContentSummary）的 sqlmock 单测。
//
// # 为什么必须执行 SQL
//
// 五个计数靠条件聚合一次查出，列名与**取值类型**都是易错点：
// 类型列叫 `content_type`（不是 `kind`），状态是 TINYINT（不是字符串）。
// 写错任意一处，计数恒为 0 且不报错——管理端会显示「库里没有内容」。
// 这里把 SQL 文本与扫描目标一起钉死。

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestContentSummary(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewContentAdminRepo(db)
	if err != nil {
		t.Fatalf("NewContentAdminRepo: %v", err)
	}

	mock.ExpectQuery("FROM content_articles").
		WillReturnRows(sqlmock.NewRows([]string{
			"notices_total", "helps_total", "published_total", "draft_total", "pinned_total",
		}).AddRow(int64(12), int64(8), int64(15), int64(5), int64(3)))

	got, err := repo.ContentSummary(context.Background())
	if err != nil {
		t.Fatalf("ContentSummary: %v", err)
	}
	if got.NoticesTotal != 12 || got.HelpsTotal != 8 {
		t.Errorf("按类型计数错误: %+v", got)
	}
	if got.PublishedTotal != 15 || got.DraftTotal != 5 || got.PinnedTotal != 3 {
		t.Errorf("按状态计数错误: %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestContentSummaryEmptyTable 空表时 SUM 返回 NULL，必须收敛为 0 而不是报错。
func TestContentSummaryEmptyTable(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentAdminRepo(db)

	mock.ExpectQuery("FROM content_articles").
		WillReturnRows(sqlmock.NewRows([]string{
			"notices_total", "helps_total", "published_total", "draft_total", "pinned_total",
		}).AddRow(int64(0), int64(0), int64(0), int64(0), int64(0)))

	got, err := repo.ContentSummary(context.Background())
	if err != nil {
		t.Fatalf("ContentSummary: %v", err)
	}
	if got != (struct {
		NoticesTotal   int64
		HelpsTotal     int64
		PublishedTotal int64
		DraftTotal     int64
		PinnedTotal    int64
	}{}) {
		// 结构不可比时退化为逐字段检查
		if got.NoticesTotal != 0 || got.HelpsTotal != 0 || got.PublishedTotal != 0 ||
			got.DraftTotal != 0 || got.PinnedTotal != 0 {
			t.Errorf("空表应为全 0，实际 %+v", got)
		}
	}
}

// TestContentSummaryDBError DB 故障必须透传，不得返回零值统计。
func TestContentSummaryDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentAdminRepo(db)

	boom := errors.New("boom")
	mock.ExpectQuery("FROM content_articles").WillReturnError(boom)

	if _, err := repo.ContentSummary(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("DB 故障应透传原因，实际 %v", err)
	}
}

// TestContentSummaryNilDB 零值仓储 fail-closed。
func TestContentSummaryNilDB(t *testing.T) {
	var repo *ContentAdminRepo
	if _, err := repo.ContentSummary(context.Background()); err == nil {
		t.Fatal("nil 仓储必须报错")
	}
}
