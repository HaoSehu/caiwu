package referral

import (
	"context"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

type fakeWithdrawalWrite struct {
	name        string
	no          string
	snapshotErr error
	createErr   error
	created     *WithdrawalCreate
}

func (f *fakeWithdrawalWrite) ReceiverSnapshot(context.Context, uint64) (string, string, error) {
	return f.name, f.no, f.snapshotErr
}

func (f *fakeWithdrawalWrite) CreateWithdrawal(_ context.Context, in WithdrawalCreate) (*Withdrawal, error) {
	f.created = &in
	if f.createErr != nil {
		return nil, f.createErr
	}
	return &Withdrawal{ID: 1, Status: "pending"}, nil
}

func (f *fakeWithdrawalWrite) InTx(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

type fakeWithdrawLedger struct {
	moved int64
	err   error
}

func (f *fakeWithdrawLedger) MoveToPending(_ context.Context, _ uint64, cents int64) error {
	if f.err != nil {
		return f.err
	}
	f.moved += cents
	return nil
}

func (f *fakeWithdrawLedger) RollbackPending(_ context.Context, _ uint64, cents int64) error {
	f.moved -= cents
	return nil
}

func newWithdrawalService(t *testing.T, write WithdrawalWriteRepository,
	ledger WithdrawalLedger) *Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Rewards:        &fakeRewardRepo{},
		Ledger:         &fakeLedgerRepo{},
		Withdrawals:    &fakeWithdrawalRepo{},
		Admin:          &fakeAdminRepo{},
		MemberWrite:    write,
		WithdrawLedger: ledger,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func TestCreateWithdrawalRejectsMissingReceiverName(t *testing.T) {
	write := &fakeWithdrawalWrite{name: "", no: "alipay@example.com"}
	ledger := &fakeWithdrawLedger{}
	svc := newWithdrawalService(t, write, ledger)

	_, err := svc.CreateWithdrawal(context.Background(), 508,
		WithdrawalRequest{AmountCents: 1000, TraceID: "trace-name-missing"})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeREFReceiverNameMissing {
		t.Fatalf("姓名缺失必须 422 REF_RECEIVER_NAME_MISSING：%+v", e)
	}
	if write.created != nil {
		t.Fatalf("姓名缺失不得建单：%+v", write.created)
	}
	if ledger.moved != 0 {
		t.Fatalf("姓名缺失不得搬移余额，实际 %d", ledger.moved)
	}
}

func TestCreateWithdrawalRejectsMissingAccount(t *testing.T) {
	write := &fakeWithdrawalWrite{name: "张三", no: ""}
	ledger := &fakeWithdrawLedger{}
	svc := newWithdrawalService(t, write, ledger)

	_, err := svc.CreateWithdrawal(context.Background(), 508,
		WithdrawalRequest{AmountCents: 1000, TraceID: "trace-no-account"})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("未绑定账号必须 422：%+v", e)
	}
	if ledger.moved != 0 {
		t.Fatalf("未绑定账号不得搬移余额，实际 %d", ledger.moved)
	}
}

func TestCreateWithdrawalUsesRealNameFallback(t *testing.T) {
	write := &fakeWithdrawalWrite{name: "张三", no: "alipay@example.com"}
	ledger := &fakeWithdrawLedger{}
	svc := newWithdrawalService(t, write, ledger)

	got, err := svc.CreateWithdrawal(context.Background(), 508,
		WithdrawalRequest{AmountCents: 1000, TraceID: "trace-real-name"})
	if err != nil {
		t.Fatalf("CreateWithdrawal: %v", err)
	}
	if got == nil || got.ID != 1 {
		t.Fatalf("应返回已建提现单：%+v", got)
	}
	if write.created == nil || write.created.AccountName != "张三" {
		t.Fatalf("收款人姓名必须回填实名：%+v", write.created)
	}
	if ledger.moved != 1000 {
		t.Fatalf("余额应搬移 1000，实际 %d", ledger.moved)
	}
}

func TestCreateWithdrawalPendingConflict(t *testing.T) {
	write := &fakeWithdrawalWrite{
		name:      "张三",
		no:        "alipay@example.com",
		createErr: ErrWithdrawalPendingExists,
	}
	svc := newWithdrawalService(t, write, &fakeWithdrawLedger{})

	_, err := svc.CreateWithdrawal(context.Background(), 508,
		WithdrawalRequest{AmountCents: 1000, TraceID: "trace-pending"})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeREFWithdrawalPending {
		t.Fatalf("待审冲突必须 409 REF_WITHDRAWAL_PENDING：%+v", e)
	}
}
