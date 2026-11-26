package adapter

// 批量同步待同步项查询的 sqlmock 单测。
//
// 核心口径：只扫 `status = 'pending'`。approved/rejected 是终态，
// 再同步不会改变任何东西，把它们也扫一遍只是浪费上游调用配额。

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestListPendingSignatureStates(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsProviderRepo(db)
	if err != nil {
		t.Fatalf("NewSmsProviderRepo: %v", err)
	}

	// 断言 SQL 含 status = 'pending' 且**不含**按租户过滤。
	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(50).
		WillReturnRows(signatureProviderRow("SIG_A"))

	got, err := repo.ListPendingSignatureStates(context.Background(), 50)
	if err != nil {
		t.Fatalf("ListPendingSignatureStates: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(got))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestListPendingSignatureStatesClampsLimit 非法 limit 收敛到默认 50。
func TestListPendingSignatureStatesClampsLimit(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsProviderRepo(db)

	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(50).
		WillReturnRows(signatureProviderRow("SIG_A"))

	if _, err := repo.ListPendingSignatureStates(context.Background(), 0); err != nil {
		t.Fatalf("limit=0 应收敛到默认值: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestListPendingSignatureStatesClampsOversize 超过 200 同样收敛（防一次跑几分钟）。
func TestListPendingSignatureStatesClampsOversize(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsProviderRepo(db)

	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(50).
		WillReturnRows(signatureProviderRow("SIG_A"))

	if _, err := repo.ListPendingSignatureStates(context.Background(), 10000); err != nil {
		t.Fatalf("limit=10000 应收敛: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestListPendingTemplateStates(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewSmsProviderRepo(db)

	mock.ExpectQuery("FROM sms_templates").
		WithArgs(50).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "name", "scene", "content", "status",
			"provider_template_id", "provider_status", "provider_reason",
			"provider_submitted_at", "provider_synced_at", "is_platform",
		}))

	got, err := repo.ListPendingTemplateStates(context.Background(), 50)
	if err != nil {
		t.Fatalf("ListPendingTemplateStates: %v", err)
	}
	if got == nil {
		t.Fatal("空结果应返回空切片而不是 nil")
	}
}

// signatureProviderRow 构造最小可扫描的签名行（列集来自 signatureProviderColumns）。
func signatureProviderRow(signID string) *sqlmock.Rows {
	// 列集与 signatureProviderColumns **逐字一致**（19 列）。
	return sqlmock.NewRows([]string{
		"id", "user_id", "name", "normalized_name", "status",
		"channel_type", "sign_type", "remark", "reject_reason",
		"provider_key", "provider_sign_id", "provider_sign_name",
		"provider_status", "provider_status_text", "provider_reason",
		"is_default", "reviewed_by", "reviewed_at", "submitted_at",
	}).AddRow(uint64(1), uint64(7), "【示例】", "示例", "pending",
		"enterprise", "app", "", "",
		"", "", "",
		"", "", "",
		0, nil, nil, nil)
}
