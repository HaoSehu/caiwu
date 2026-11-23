package adapter

// 回执仓储的 sqlmock 单测。
//
// # 这里钉死的是什么
//
// 回执重算计费时，单价必须取自**扣费记录**（`sms_payg_charges`），
// 而不是 `sms_messages.unit_price_cents`——后者从未被写入，恒为 0。
// 曾经踩过一次：状态从 pending 变 success、billable_count 也涨了，
// 唯独金额一直是 0，而所有断言都只看状态，因此没有任何测试发现。
//
// 因此本文件的重点是：
//  1. 按量批次 → 金额按 `单价 × 重算后条数` 写入批次与扣费行；
//  2. 已 success 的收件人 → `affected=0` → ignored，**不重算计费**；
//  3. 他人批次 → no_batch；
//  4. 无 seq 的聚合回执 → ignored（不猜）。

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/sms"
)

func newReceiptRepo(t *testing.T) (*SmsReceiptRepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo, err := NewSmsReceiptRepo(db)
	if err != nil {
		t.Fatalf("NewSmsReceiptRepo: %v", err)
	}
	return repo, mock
}

// TestReceiptPaygRecalculatesAmount 按量批次：回执应用后金额按真实单价重算。
//
// 单价 5 分、重算后 3 条 → 批次与扣费行都应为 15 分。
// 若单价仍从 `sms_messages.unit_price_cents`（恒 0）取，这里会是 0。
func TestReceiptPaygRecalculatesAmount(t *testing.T) {
	repo, mock := newReceiptRepo(t)
	mock.ExpectBegin()

	mock.ExpectQuery("SELECT id, status, billable_count, balance_cost_cents").
		WithArgs("SMS2601010001", uint64(2)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "status", "billable_count", "balance_cost_cents"}).
			AddRow(uint64(7), "partial", uint32(10), uint32(10)))

	mock.ExpectExec("UPDATE sms_message_recipients").
		WithArgs("DELIVRD", uint64(7), uint32(2)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	mock.ExpectExec("SET m.billable_count").
		WithArgs(uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	mock.ExpectQuery("SELECT billable_count, balance_cost_cents, unit_price_cents").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"billable_count", "balance_cost_cents", "unit_price_cents"}).
			AddRow(uint32(3), uint32(10), uint32(0)))

	mock.ExpectQuery("AS is_payg").
		WithArgs(uint64(7), uint64(2)).
		WillReturnRows(sqlmock.NewRows([]string{
			"batch_id", "billable_count", "balance_cost_cents",
			"unit_price_cents", "payg_quantity", "is_payg",
		}).AddRow(uint64(7), uint32(3), uint32(10), int64(5), uint32(2), true))

	mock.ExpectExec("UPDATE sms_messages SET balance_cost_cents").
		WithArgs(uint32(15), uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sms_payg_charges").
		WithArgs(int64(15), uint32(3), uint64(7), uint64(2)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	seq := 2
	out, err := repo.ApplyReceipt(context.Background(), &sms.SmsReceiptInput{
		UserID: 2, BatchNo: "SMS2601010001", Seq: &seq,
		ProviderCode: "DELIVRD", Status: sms.ReceiptDelivered,
	})
	if err != nil {
		t.Fatalf("ApplyReceipt: %v", err)
	}
	if out != sms.ReceiptApplied {
		t.Fatalf("应为 applied，实际 %v", out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestReceiptAlreadySuccessIsIgnored 已送达的收件人：affected=0 → 不重算。
func TestReceiptAlreadySuccessIsIgnored(t *testing.T) {
	repo, mock := newReceiptRepo(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, status, billable_count, balance_cost_cents").
		WithArgs("SMS2601010001", uint64(2)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "status", "billable_count", "balance_cost_cents"}).
			AddRow(uint64(7), "partial", uint32(10), uint32(10)))
	// 0 行受影响 = 已是 success，不得再动计费。
	mock.ExpectExec("UPDATE sms_message_recipients").
		WithArgs("", uint64(7), uint32(2)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	seq := 2
	out, err := repo.ApplyReceipt(context.Background(), &sms.SmsReceiptInput{
		UserID: 2, BatchNo: "SMS2601010001", Seq: &seq, Status: sms.ReceiptFailed,
	})
	if err != nil {
		t.Fatalf("ApplyReceipt: %v", err)
	}
	if out != sms.ReceiptIgnored {
		t.Fatalf("应为 ignored，实际 %v", out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("不应有额外语句: %v", err)
	}
}

// TestReceiptForeignBatchIsNoBatch 他人批次与不存在同样处理，避免探测。
func TestReceiptForeignBatchIsNoBatch(t *testing.T) {
	repo, mock := newReceiptRepo(t)
	mock.ExpectBegin()
	// 双条件查不到 → 视同「无此批次」。
	mock.ExpectQuery("SELECT id, status, billable_count, balance_cost_cents").
		WithArgs("SMS2601010001", uint64(2)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()

	seq := 0
	out, err := repo.ApplyReceipt(context.Background(), &sms.SmsReceiptInput{
		UserID: 2, BatchNo: "SMS2601010001", Seq: &seq, Status: sms.ReceiptDelivered,
	})
	if err != nil {
		t.Fatalf("ApplyReceipt: %v", err)
	}
	if out != sms.ReceiptNoBatch {
		t.Fatalf("他人批次应为 no_batch，实际 %v", out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestReceiptWithoutSeqIsIgnored 上游只给聚合结果时不做「按比例更新」的猜测。
func TestReceiptWithoutSeqIsIgnored(t *testing.T) {
	repo, mock := newReceiptRepo(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, status, billable_count, balance_cost_cents").
		WithArgs("SMS2601010001", uint64(2)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "status", "billable_count", "balance_cost_cents"}).
			AddRow(uint64(7), "partial", uint32(10), uint32(10)))
	mock.ExpectRollback()

	out, err := repo.ApplyReceipt(context.Background(), &sms.SmsReceiptInput{
		UserID: 2, BatchNo: "SMS2601010001", Status: sms.ReceiptDelivered,
	})
	if err != nil {
		t.Fatalf("ApplyReceipt: %v", err)
	}
	if out != sms.ReceiptIgnored {
		t.Fatalf("无 seq 应为 ignored，实际 %v", out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}
