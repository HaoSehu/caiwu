package adapter

// 短信监控趋势与消息列表的 sqlmock 单测。
//
// 两个易错点：
//  1. `content_rendered` 是 MEDIUMTEXT，列表用 `LEFT(..., 60)` 截断——
//     漏掉会让一页 20 条把整表正文拉进内存。
//  2. 趋势只统计已结束批次；`sent = 0` 时比率必须为 0 而不是 NaN。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/sms"
)

func TestMonitorTrends(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsAdminReadRepo(db)
	if err != nil {
		t.Fatalf("NewSmsAdminReadRepo: %v", err)
	}

	now := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	mock.ExpectQuery("FROM sms_messages").
		WillReturnRows(sqlmock.NewRows([]string{"bucket", "sent", "success", "failed", "blocked"}).
			AddRow("2026-11-24", int64(100), int64(90), int64(8), int64(2)).
			AddRow("2026-11-25", int64(50), int64(50), int64(0), int64(0)))

	got, err := repo.Trends(context.Background(), now.AddDate(0, 0, -1), now.AddDate(0, 0, 1))
	if err != nil {
		t.Fatalf("Trends: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应有 2 个数据点，实际 %d", len(got))
	}
	if got[0].Bucket != "2026-11-24" || got[0].Sent != 100 || got[0].Success != 90 {
		t.Errorf("首点数据错误: %+v", got[0])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMonitorTrendsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	now := time.Now()

	mock.ExpectQuery("FROM sms_messages").
		WillReturnRows(sqlmock.NewRows([]string{"bucket", "sent", "success", "failed", "blocked"}))

	got, err := repo.Trends(context.Background(), now, now)
	if err != nil {
		t.Fatalf("Trends: %v", err)
	}
	if got == nil {
		t.Fatal("无数据时应返回空切片而不是 nil")
	}
	if len(got) != 0 {
		t.Errorf("应为 0 个点，实际 %d", len(got))
	}
}

func TestMonitorMessages(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery("FROM sms_messages").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(1)))
	mock.ExpectQuery("LEFT(content_rendered, 60)").
		WillReturnRows(sqlmock.NewRows([]string{
			"message_id", "user_id", "source", "signature_name", "channel_name",
			"content_preview", "total_count", "success_count", "failed_count",
			"blocked_count", "billable_count", "balance_cost_cents", "status",
			"error_code", "error_message", "created_at",
		}).AddRow("SMS2026112500001", uint64(7), "console_test", "签名A", "通道B",
			"您的验证码是 123456", int64(10), int64(9), int64(1), int64(0),
			int64(9), int64(450), "succeeded", int64(0), "",
			time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)))

	got, total, err := repo.Messages(context.Background(), sms.MonitorMessageFilter{}, 20, 0)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if total != 1 || len(got) != 1 {
		t.Fatalf("total=%d len=%d，期望 1/1", total, len(got))
	}
	m := got[0]
	if m.MessageID != "SMS2026112500001" || m.SuccessCount != 9 || m.CostCents != 450 {
		t.Errorf("字段扫描错误: %+v", m)
	}
	if m.ContentPreview != "您的验证码是 123456" {
		t.Errorf("预览未正确扫描: %q", m.ContentPreview)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMonitorMessagesEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)

	mock.ExpectQuery("SELECT COUNT(*) FROM sms_messages").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(0)))

	got, total, err := repo.Messages(context.Background(), sms.MonitorMessageFilter{}, 20, 0)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if total != 0 || got == nil {
		t.Fatal("空结果应返回空切片与 total=0")
	}
}

func TestMonitorDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsAdminReadRepo(db)
	boom := errors.New("boom")
	mock.ExpectQuery("FROM sms_messages").WillReturnError(boom)

	now := time.Now()
	if _, err := repo.Trends(context.Background(), now, now); !errors.Is(err, boom) {
		t.Fatalf("DB 故障应透传，实际 %v", err)
	}
}
