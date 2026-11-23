// receipt_test.go —— 送达回执的不变量。
package sms

import (
	"context"
	"errors"
	"testing"
)

type fakeReceiptStore struct {
	outcome ReceiptOutcome
	err     error
	calls   []*SmsReceiptInput
}

func (f *fakeReceiptStore) ApplyReceipt(_ context.Context, in *SmsReceiptInput) (ReceiptOutcome, error) {
	f.calls = append(f.calls, in)
	return f.outcome, f.err
}

func newReceiptSvc(t *testing.T) (*SmsReceiptService, *fakeReceiptStore) {
	t.Helper()
	store := &fakeReceiptStore{outcome: ReceiptApplied}
	svc, err := NewSmsReceiptService(store)
	if err != nil {
		t.Fatalf("NewSmsReceiptService: %v", err)
	}
	return svc, store
}

func validReceipt() *SmsReceiptInput {
	seq := 0
	return &SmsReceiptInput{
		UserID: 2, BatchNo: "SMS2601010001", Seq: &seq,
		Status: ReceiptDelivered,
	}
}

// TestReceiptApplies 正常回执应到达存储层。
func TestReceiptApplies(t *testing.T) {
	svc, store := newReceiptSvc(t)
	out, err := svc.Apply(context.Background(), validReceipt())
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if out != ReceiptApplied || len(store.calls) != 1 {
		t.Fatalf("应应用 1 次，实际 %v / %d", out, len(store.calls))
	}
}

// TestReceiptUnknownStatusIsIgnored unknown 状态**不落库**。
//
// 上游给了无法识别的值：当作送达会凭空计费，当作失败会凭空退费。
// 唯一安全的处理是整条忽略。
func TestReceiptUnknownStatusIsIgnored(t *testing.T) {
	svc, store := newReceiptSvc(t)
	in := validReceipt()
	in.Status = ReceiptUnknown

	out, err := svc.Apply(context.Background(), in)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if out != ReceiptIgnored {
		t.Fatalf("应为 ignored，实际 %v", out)
	}
	if len(store.calls) != 0 {
		t.Fatal("unknown 状态不得触达存储层")
	}
}

// TestReceiptValidatesInput 缺少批次号/用户/非法 seq 都要拒绝。
func TestReceiptValidatesInput(t *testing.T) {
	svc, _ := newReceiptSvc(t)
	bad := []func(*SmsReceiptInput){
		func(r *SmsReceiptInput) { r.BatchNo = "" },
		func(r *SmsReceiptInput) { r.UserID = 0 },
		func(r *SmsReceiptInput) { neg := -1; r.Seq = &neg },
		func(r *SmsReceiptInput) { r.Status = "bogus" },
		func(r *SmsReceiptInput) { r.BatchNo = "1234567890123456789012345" }, // >24
	}
	for i, mutate := range bad {
		in := validReceipt()
		mutate(in)
		if _, err := svc.Apply(context.Background(), in); err == nil {
			t.Errorf("第 %d 个非法入参必须被拒绝", i)
		}
	}
}

// TestReceiptStatusFromMapsOnlyKnownWords 只认确定的词，不做模糊匹配。
//
// 模糊匹配（「含 fail 就算失败」）会把上游新增的中间态误判成终态。
func TestReceiptStatusFromMapsOnlyKnownWords(t *testing.T) {
	delivered := []string{"delivered", "DELIVERED", "success", "SUCCESS", "DELIVRD"}
	for _, w := range delivered {
		if got, ok := receiptStatusFrom(w); !ok || got != ReceiptDelivered {
			t.Errorf("%q 应映射为 delivered，实际 %v/%v", w, got, ok)
		}
	}
	failed := []string{"failed", "FAILED", "undeliverable", "UNDELIV", "rejected", "expired"}
	for _, w := range failed {
		if got, ok := receiptStatusFrom(w); !ok || got != ReceiptFailed {
			t.Errorf("%q 应映射为 failed，实际 %v/%v", w, got, ok)
		}
	}
	for _, w := range []string{"partial_failed", "unknown", "", "queued"} {
		if _, ok := receiptStatusFrom(w); ok {
			t.Errorf("%q 不应被识别（避免把中间态误判为终态）", w)
		}
	}
}

// TestReceiptStoreErrorSurfaces 存储错误必须上抛（不能静默当成功）。
func TestReceiptStoreErrorSurfaces(t *testing.T) {
	svc, store := newReceiptSvc(t)
	store.err = errors.New("db down")
	if _, err := svc.Apply(context.Background(), validReceipt()); err == nil {
		t.Fatal("存储错误必须上抛")
	}
}
