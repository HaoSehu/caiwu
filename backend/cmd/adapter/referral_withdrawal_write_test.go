package adapter

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestSQLReceiverSnapshotFallsBackToRealName(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewReferralWithdrawalWriteRepo(db)
	if err != nil {
		t.Fatalf("NewReferralWithdrawalWriteRepo: %v", err)
	}
	mock.ExpectQuery("SELECT COALESCE(NULLIF(alipay_real_name, ''), real_name), alipay_account FROM identity_users").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"name", "account"}).
			AddRow("张三", "alipay@example.com"))

	name, account, err := repo.ReceiverSnapshot(context.Background(), 508)
	if err != nil {
		t.Fatalf("ReceiverSnapshot: %v", err)
	}
	if name != "张三" || account != "alipay@example.com" {
		t.Fatalf("姓名应回填实名，账号原样返回：name=%q account=%q", name, account)
	}
	mustMet(t, mock)
}

func TestSQLReceiverSnapshotEmptyNameStaysEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewReferralWithdrawalWriteRepo(db)
	if err != nil {
		t.Fatalf("NewReferralWithdrawalWriteRepo: %v", err)
	}
	mock.ExpectQuery("SELECT COALESCE(NULLIF(alipay_real_name, ''), real_name), alipay_account FROM identity_users").
		WithArgs(uint64(509)).
		WillReturnRows(sqlmock.NewRows([]string{"name", "account"}).
			AddRow("", "alipay@example.com"))

	name, account, err := repo.ReceiverSnapshot(context.Background(), 509)
	if err != nil {
		t.Fatalf("ReceiverSnapshot: %v", err)
	}
	if name != "" || account != "alipay@example.com" {
		t.Fatalf("未实名且支付宝姓名为空时必须保持空串：name=%q account=%q", name, account)
	}
	mustMet(t, mock)
}

func TestSQLReceiverSnapshotNoRowsIsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewReferralWithdrawalWriteRepo(db)
	if err != nil {
		t.Fatalf("NewReferralWithdrawalWriteRepo: %v", err)
	}
	mock.ExpectQuery("SELECT COALESCE(NULLIF(alipay_real_name, ''), real_name), alipay_account FROM identity_users").
		WithArgs(uint64(510)).
		WillReturnRows(sqlmock.NewRows([]string{"name", "account"}))

	name, account, err := repo.ReceiverSnapshot(context.Background(), 510)
	if err != nil {
		t.Fatalf("无记录不得报错：%v", err)
	}
	if name != "" || account != "" {
		t.Fatalf("无记录必须返回空串：name=%q account=%q", name, account)
	}
	mustMet(t, mock)
}
