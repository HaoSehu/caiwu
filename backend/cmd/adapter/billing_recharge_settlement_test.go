package adapter

// 充值到账相关的两个适配器 SQL 测试：
//
//  1. `PrepaidByInvoice`——混付入账的「余额已预扣多少」；
//  2. `ListExpiredPending`——过期清理的扫描（带预扣额）。
//
// 两者都直接决定资金判定，SQL 文本、参数顺序与扫描目标必须逐字钉死。

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestPrepaidByInvoiceSQL 断言 SQL 文本、参数与结果解析。
func TestPrepaidByInvoiceSQL(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewBillingRechargeRecordRepo(db, &BillingPaymentRepo{db: db})
	if err != nil {
		t.Fatalf("NewBillingRechargeRecordRepo: %v", err)
	}

	mock.ExpectQuery(prepaidByInvoiceSQL).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"prepaid"}).AddRow("3000"))

	got, perr := repo.PrepaidByInvoice(context.Background(), 7)
	if perr != nil {
		t.Fatalf("PrepaidByInvoice: %v", perr)
	}
	if got != 3000 {
		t.Fatalf("预扣额 = %d，期望 3000", got)
	}
	mustMet(t, mock)
}

// TestPrepaidByInvoiceZero 无预扣时返回 0（不是错误）。
func TestPrepaidByInvoiceZero(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingRechargeRecordRepo(db, &BillingPaymentRepo{db: db})
	mock.ExpectQuery("FROM finance_ledger_entries").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"prepaid"}).AddRow("0"))

	got, err := repo.PrepaidByInvoice(context.Background(), 9)
	if err != nil || got != 0 {
		t.Fatalf("无预扣应为 (0,nil)，实际 (%d,%v)", got, err)
	}
}

// TestPrepaidByInvoiceRejectsZeroID 缺账单 ID 必须拒绝（否则全表聚合）。
func TestPrepaidByInvoiceRejectsZeroID(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewBillingRechargeRecordRepo(db, &BillingPaymentRepo{db: db})
	if _, err := repo.PrepaidByInvoice(context.Background(), 0); err == nil {
		t.Fatal("账单 ID 为 0 必须拒绝")
	}
}

// TestListExpiredPendingSQL 断言扫描 SQL 带预扣子查询，且解析两列。
func TestListExpiredPendingSQL(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingRechargeRecordRepo(db, &BillingPaymentRepo{db: db})

	cutoff := time.Date(2026, 11, 29, 11, 50, 0, 0, time.UTC)
	cols := []string{
		"id", "payment_no", "user_id", "invoice_id", "gateway_key", "payment_type",
		"amount_cents", "currency", "status", "gateway_trade_no", "paid_at",
		"created_at", "prepaid_cents",
	}
	mock.ExpectQuery(listExpiredPendingSQL).
		WithArgs(cutoff, int32(50)).
		WillReturnRows(sqlmock.NewRows(cols).
			AddRow(uint64(1), "PY-1", uint64(508), uint64(7), "yipay", "yipay",
				int64(10000), "CNY", "pending", nil, nil, time.Now(), "0").
			AddRow(uint64(2), "PY-2", uint64(509), uint64(8), "yipay", "yipay",
				int64(5000), "CNY", "pending", nil, nil, time.Now(), "3000"))

	got, err := repo.ListExpiredPending(context.Background(), cutoff, 50)
	if err != nil {
		t.Fatalf("ListExpiredPending: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应返回 2 行，实际 %d", len(got))
	}
	if got[0].PrepaidCents != 0 || got[1].PrepaidCents != 3000 {
		t.Fatalf("预扣额解析错误: %d / %d", got[0].PrepaidCents, got[1].PrepaidCents)
	}
	if got[1].Payment.AmountCents != 5000 || got[1].Payment.ID != 2 {
		t.Fatalf("支付单字段解析错误: %+v", got[1].Payment)
	}
	mustMet(t, mock)
}
