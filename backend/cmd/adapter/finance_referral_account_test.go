// finance_referral_account_test.go —— 推荐账户仓储的单测。
package adapter

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestEnsureReferralAccountSQL：幂等开户必须是 INSERT IGNORE（依赖 uk_user）。
//
// 裸 INSERT 会在并发开户时抛 1062，把幂等操作变成报错；而「开户」在业务上
// 是幂等的（000045 迁移注释：「不存在即建、存在即读」）。
func TestEnsureReferralAccountSQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectExec("INSERT IGNORE INTO referral_accounts").
		WithArgs(uint64(508)).
		WillReturnResult(sqlmock.NewResult(1, 1))

	repo, err := NewReferralAccountRepo(db)
	if err != nil {
		t.Fatalf("NewReferralAccountRepo: %v", err)
	}
	if err := repo.EnsureAccount(context.Background(), 508); err != nil {
		t.Fatalf("EnsureAccount: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestEnsureReferralAccountRejectsZeroUser：userID=0 直接拒绝，不发 SQL。
func TestEnsureReferralAccountRejectsZeroUser(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	repo, err := NewReferralAccountRepo(db)
	if err != nil {
		t.Fatalf("NewReferralAccountRepo: %v", err)
	}
	if err := repo.EnsureAccount(context.Background(), 0); err == nil {
		t.Fatal("userID=0 必须拒绝")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
