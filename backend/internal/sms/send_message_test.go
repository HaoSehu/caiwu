// send_message_test.go —— 业务发送的不变量。
//
// 这几条都是从**真库端到端冒烟**中发现的真实缺陷（静态检查与单测都没抓到）：
//   - 投递成功后完全不回填 → 批次永远 pending、用户看到「发送中」；
//   - 用测试发送的回填查询 → 列表显示「计费 0 条」而实际已扣费；
//   - 幂等冲突未映射 → 409 归一成 500。
package sms

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeSender struct {
	chargeErr error
	refunded  bool
	settleErr error
	settled   []int64
	marked    []markCall
}

type markCall struct {
	status string
	charge int64
}

func (f *fakeSender) LoadApprovedSignature(context.Context, uint64, uint64) (*Signature, error) {
	return &Signature{ID: 1, Name: "【测试】"}, nil
}
func (f *fakeSender) LoadApprovedTemplate(context.Context, uint64, *uint64) (*TemplateView, error) {
	return nil, nil
}
func (f *fakeSender) AccountReady(context.Context, uint64) error { return nil }
func (f *fakeSender) PlanBilling(context.Context, uint64, int64) (*BillingPlan, error) {
	return &BillingPlan{BillableCount: 1, UnitPriceCents: 5, AmountCents: 5}, nil
}
func (f *fakeSender) InsertBatch(context.Context, TestBatchInsert) (uint64, error) { return 42, nil }
func (f *fakeSender) ChargeBilling(context.Context, uint64, uint64, *BillingPlan) error {
	return f.chargeErr
}
func (f *fakeSender) RefundBilling(context.Context, uint64, uint64, *BillingPlan) error {
	f.refunded = true
	return nil
}
func (f *fakeSender) SettleBilling(_ context.Context, _ uint64, _ uint64,
	_ *BillingPlan, accepted int64) error {
	f.settled = append(f.settled, accepted)
	return f.settleErr
}
func (f *fakeSender) MarkResult(_ context.Context, _ uint64, _ *TestSendResult,
	status string, charge int64) error {
	f.marked = append(f.marked, markCall{status: status, charge: charge})
	return nil
}

type fakeDeliver struct {
	res *TestSendResult
	err error
}

func (d *fakeDeliver) SendTest(context.Context, TestSendRequest) (*TestSendResult, error) {
	return d.res, d.err
}

type fakeCipher struct{}

func (fakeCipher) Encrypt(string) (string, error) { return "enc", nil }

type fakeHasher struct{}

func (fakeHasher) Hash(string) string { return "h" }

func newSendSvc(t *testing.T, s *fakeSender, d *fakeDeliver) *SendMessageService {
	t.Helper()
	svc, err := NewSendMessageService(s, d, fakeCipher{}, fakeHasher{}, func() time.Time {
		return time.Unix(1700000000, 0)
	})
	if err != nil {
		t.Fatalf("NewSendMessageService: %v", err)
	}
	return svc
}

func okInput() SendMessageInput {
	return SendMessageInput{
		SignatureID: 1, PhoneNumbers: []string{"13800001111"},
		Content: "hello", IdempotencyKey: "k1",
	}
}

// TestSendMarksSuccessResult 投递成功后必须回填（且带上实际扣费金额）。
//
// 不回填时批次停在 pending，用户在列表里只看到「发送中」。
func TestSendMarksSuccessResult(t *testing.T) {
	s := &fakeSender{}
	d := &fakeDeliver{res: &TestSendResult{ProviderBatchID: "GW-1", Accepted: 1}}
	svc := newSendSvc(t, s, d)

	if _, err := svc.Send(context.Background(), 2, okInput()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(s.marked) != 1 {
		t.Fatalf("必须回填 1 次，实际 %d", len(s.marked))
	}
	if s.marked[0].status != testBatchStatusSuccess {
		t.Fatalf("状态应为 success，实际 %q", s.marked[0].status)
	}
	if s.marked[0].charge != 5 {
		t.Fatalf("回填的扣费金额应为 5，实际 %d", s.marked[0].charge)
	}
}

// TestSendPartialAndFailedStatus：部分成功记 partial、零接受记 failed。
func TestSendPartialAndFailedStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		res    *TestSendResult
		status string
	}{
		{"partial", &TestSendResult{ProviderBatchID: "G", Accepted: 1, Rejected: 1}, testBatchStatusPartial},
		{"all-failed", &TestSendResult{ProviderBatchID: "G", Accepted: 0}, testBatchStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &fakeSender{}
			svc := newSendSvc(t, s, &fakeDeliver{res: tc.res})
			if _, err := svc.Send(context.Background(), 2, okInput()); err != nil {
				t.Fatalf("Send: %v", err)
			}
			if s.marked[0].status != tc.status {
				t.Fatalf("状态应为 %s，实际 %s", tc.status, s.marked[0].status)
			}
		})
	}
}

// TestSendDeliveryFailureRefundsAndMarksFailed：投递失败必须退费且回填 failed。
func TestSendDeliveryFailureRefundsAndMarksFailed(t *testing.T) {
	s := &fakeSender{}
	svc := newSendSvc(t, s, &fakeDeliver{err: errors.New("gateway down")})

	if _, err := svc.Send(context.Background(), 2, okInput()); err == nil {
		t.Fatal("投递失败必须返回错误")
	}
	if !s.refunded {
		t.Fatal("投递失败必须退费")
	}
	if len(s.marked) != 1 || s.marked[0].status != testBatchStatusFailed {
		t.Fatalf("失败路径也必须回填 failed：%+v", s.marked)
	}
}

// TestSendChargeFailureDoesNotDeliver：扣费失败不得继续投递（否则白送短信）。
func TestSendChargeFailureDoesNotDeliver(t *testing.T) {
	s := &fakeSender{chargeErr: errors.New("no money")}
	delivered := false
	d := &fakeDeliver{res: &TestSendResult{ProviderBatchID: "G", Accepted: 1}}
	svc := newSendSvc(t, s, d)
	// 用一个包装确认 deliver 未被调用
	wrapped := &countingDeliver{inner: d, called: &delivered}
	svc.deliver = wrapped

	if _, err := svc.Send(context.Background(), 2, okInput()); err == nil {
		t.Fatal("扣费失败必须返回错误")
	}
	if delivered {
		t.Fatal("扣费失败后不得投递（会白送短信）")
	}
}

type countingDeliver struct {
	inner  *fakeDeliver
	called *bool
}

func (c *countingDeliver) SendTest(ctx context.Context, in TestSendRequest) (*TestSendResult, error) {
	*c.called = true
	return c.inner.SendTest(ctx, in)
}

// TestMapSendErrorCoversIdempotencyConflict：幂等冲突必须映射成 409。
//
// 不映射会归一成 500——真库冒烟时就是这个表现。
func TestMapSendErrorCoversIdempotencyConflict(t *testing.T) {
	err := MapSendError(ErrIdempotencyConflict)
	if err == nil {
		t.Fatal("不得返回 nil")
	}
	if !strings.Contains(err.Error(), "Idempotency-Key") {
		t.Fatalf("错误文案应说明幂等键冲突：%v", err)
	}
}

// TestSendRejectsEmptyContent：空内容 422（最便宜的先做）。
func TestSendRejectsEmptyContent(t *testing.T) {
	svc := newSendSvc(t, &fakeSender{}, &fakeDeliver{})
	in := okInput()
	in.Content = "   "
	if _, err := svc.Send(context.Background(), 2, in); err == nil {
		t.Fatal("空内容必须拒绝")
	}
}

// TestSendSettlesBillingByAccepted 按实际接受数结算差额（本地计费口径）。
//
// 预扣按提交数（3 条），上游只接受 2 条 → 必须结算为 2 条，
// 否则「按 3 条扣费、按 2 条计费」，账单与实际用量对不上。
func TestSendSettlesBillingByAccepted(t *testing.T) {
	s := &fakeSender{}
	d := &fakeDeliver{res: &TestSendResult{ProviderBatchID: "G", Accepted: 2, Rejected: 1}}
	svc := newSendSvc(t, s, d)

	in := okInput()
	in.PhoneNumbers = []string{"1", "2", "3"}
	if _, err := svc.Send(context.Background(), 2, in); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(s.settled) != 1 || s.settled[0] != 2 {
		t.Fatalf("应按 accepted=2 结算，实际 %v", s.settled)
	}
	// 回填的扣费金额也应是「单价 × 接受数」= 5 × 2 = 10。
	if s.marked[0].charge != 10 {
		t.Fatalf("回填金额应为 10，实际 %d", s.marked[0].charge)
	}
}

// TestSettledChargePackageIsZero 走资源包时金额恒为 0（包已预付，只扣条数）。
func TestSettledChargePackageIsZero(t *testing.T) {
	pkgID := uint64(9)
	plan := &BillingPlan{PackageID: &pkgID, BillableCount: 3, UnitPriceCents: 5, AmountCents: 0}
	if got := settledCharge(plan, 2); got != 0 {
		t.Fatalf("资源包结算金额应为 0，实际 %d", got)
	}
	// 按量：5 × 2 = 10
	plan2 := &BillingPlan{BillableCount: 3, UnitPriceCents: 5, AmountCents: 15}
	if got := settledCharge(plan2, 2); got != 10 {
		t.Fatalf("按量结算金额应为 10，实际 %d", got)
	}
}

// TestSendSettleFailureSurfaces 结算失败必须让调用方知道（账实不符不能静默）。
func TestSendSettleFailureSurfaces(t *testing.T) {
	s := &fakeSender{settleErr: errors.New("db down")}
	d := &fakeDeliver{res: &TestSendResult{ProviderBatchID: "G", Accepted: 2}}
	svc := newSendSvc(t, s, d)
	in := okInput()
	in.PhoneNumbers = []string{"1", "2", "3"}
	if _, err := svc.Send(context.Background(), 2, in); err == nil {
		t.Fatal("结算失败必须返回错误")
	}
}
