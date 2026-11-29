package billing

// 支付窗口过期清理测试。
//
// 覆盖三条：
//   - 只作废过期 pending 单；
//   - CAS 未命中（并发已推进）算 Skipped，不算失败；
//   - 单条件失败不中断整批。

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeExpiryScanner struct {
	rows  []ExpiredPayment
	err   error
	got   time.Time
	limit int32
}

func (f *fakeExpiryScanner) ListExpiredPending(_ context.Context, cutoff time.Time, limit int32) ([]ExpiredPayment, error) {
	f.got, f.limit = cutoff, limit
	return f.rows, f.err
}

type fakeExpiryCanceller struct {
	// results 按调用顺序返回受影响行数；nil 表示全部 1。
	results  map[uint64]int64
	errs     map[uint64]error
	calls    []uint64
	fallback int64
}

func (f *fakeExpiryCanceller) CancelPending(_ context.Context, id uint64) (int64, error) {
	f.calls = append(f.calls, id)
	if err, ok := f.errs[id]; ok {
		return 0, err
	}
	if n, ok := f.results[id]; ok {
		return n, nil
	}
	return f.fallback, nil
}

func newExpiryFixture(rows []ExpiredPayment, cn *fakeExpiryCanceller) (*PaymentExpiryService, *fakeExpiryScanner) {
	sc := &fakeExpiryScanner{rows: rows}
	if cn == nil {
		cn = &fakeExpiryCanceller{fallback: 1}
	}
	svc, err := NewPaymentExpiryService(sc, cn, okAuditor{})
	if err != nil {
		panic(err)
	}
	svc.now = func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) }
	return svc, sc
}

// TestSweepCancelsExpiredPending 正常批量作废。
func TestSweepCancelsExpiredPending(t *testing.T) {
	cn := &fakeExpiryCanceller{fallback: 1}
	svc, sc := newExpiryFixture([]ExpiredPayment{
		{Payment: Payment{ID: 1, PaymentNo: "P1", Status: PaymentPending}},
		{Payment: Payment{ID: 2, PaymentNo: "P2", Status: PaymentPending}},
	}, cn)

	res, err := svc.Sweep(context.Background(), 100)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if res.Scanned != 2 || res.Cancelled != 2 || res.Skipped != 0 {
		t.Fatalf("结果不对: %+v", res)
	}
	// cutoff 必须是 now - (TTL + 宽限期)：给「已付款但回调在途」留余量。
	wantCutoff := time.Date(2026, 11, 29, 11, 50, 0, 0, time.UTC)
	if !sc.got.Equal(wantCutoff) {
		t.Fatalf("cutoff = %v，期望 %v", sc.got, wantCutoff)
	}
	if sc.limit != 100 {
		t.Fatalf("limit = %d，期望 100", sc.limit)
	}
}

// TestSweepCountsCasMissAsSkipped CAS 返回 0（并发已推进）算 Skipped。
func TestSweepCountsCasMissAsSkipped(t *testing.T) {
	cn := &fakeExpiryCanceller{results: map[uint64]int64{2: 0}, fallback: 1}
	svc, _ := newExpiryFixture([]ExpiredPayment{
		{Payment: Payment{ID: 1, Status: PaymentPending}},
		{Payment: Payment{ID: 2, Status: PaymentPending}},
	}, cn)
	res, err := svc.Sweep(context.Background(), 10)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if res.Cancelled != 1 || res.Skipped != 1 {
		t.Fatalf("结果不对: %+v", res)
	}
}

// TestSweepContinuesAfterSingleFailure 单条失败不影响其余。
func TestSweepContinuesAfterSingleFailure(t *testing.T) {
	cn := &fakeExpiryCanceller{
		errs:     map[uint64]error{1: errors.New("db down")},
		fallback: 1,
	}
	svc, _ := newExpiryFixture([]ExpiredPayment{
		{Payment: Payment{ID: 1, Status: PaymentPending}},
		{Payment: Payment{ID: 2, Status: PaymentPending}},
	}, cn)
	res, err := svc.Sweep(context.Background(), 10)
	if err != nil {
		t.Fatalf("Sweep 不应因单条失败而报错: %v", err)
	}
	if res.Cancelled != 1 {
		t.Fatalf("应作废 1 条（ID=2），实际 %+v", res)
	}
	if len(cn.calls) != 2 {
		t.Fatalf("两条都应尝试（失败的不中断），实际调用 %v", cn.calls)
	}
}

// TestSweepScannerErrorPropagates 扫描失败必须上抛。
func TestSweepScannerErrorPropagates(t *testing.T) {
	sc := &fakeExpiryScanner{err: errors.New("db down")}
	svc, _ := NewPaymentExpiryService(sc, &fakeExpiryCanceller{}, okAuditor{})
	if _, err := svc.Sweep(context.Background(), 10); err == nil {
		t.Fatal("扫描失败必须上抛")
	}
}

// TestSweepLimitClamped limit 收敛到 [1,500]。
func TestSweepLimitClamped(t *testing.T) {
	cases := []struct{ in, want int32 }{
		{0, 100}, {-5, 100}, {1000, 500}, {50, 50},
	}
	for _, c := range cases {
		svc, sc := newExpiryFixture(nil, nil)
		if _, err := svc.Sweep(context.Background(), c.in); err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if sc.limit != c.want {
			t.Errorf("limit(%d) = %d，期望 %d", c.in, sc.limit, c.want)
		}
	}
}

// TestNewPaymentExpiryServiceRequiresDeps 构造期拒绝缺依赖。
func TestNewPaymentExpiryServiceRequiresDeps(t *testing.T) {
	if _, err := NewPaymentExpiryService(nil, &fakeExpiryCanceller{}, okAuditor{}); err == nil {
		t.Fatal("缺 scanner 必须拒绝")
	}
	if _, err := NewPaymentExpiryService(&fakeExpiryScanner{}, nil, okAuditor{}); err == nil {
		t.Fatal("缺 canceller 必须拒绝")
	}
	if _, err := NewPaymentExpiryService(&fakeExpiryScanner{}, &fakeExpiryCanceller{}, nil); err == nil {
		t.Fatal("缺 auditor 必须拒绝")
	}
}

// TestSweepSkipsPrepaidPending **核心不变量**：余额已预扣的单不得直接作废。
//
// 混付的余额预扣在更早的事务里已提交，作废支付单不会退回它。
// 不加区分地作废会留下「余额被扣、账单未付、支付单已取消」的三不管状态。
func TestSweepSkipsPrepaidPending(t *testing.T) {
	cn := &fakeExpiryCanceller{fallback: 1}
	svc, _ := newExpiryFixture([]ExpiredPayment{
		{Payment: Payment{ID: 1, Status: PaymentPending}, PrepaidCents: 0},
		{Payment: Payment{ID: 2, Status: PaymentPending}, PrepaidCents: 5000},
	}, cn)

	res, err := svc.Sweep(context.Background(), 10)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if res.Cancelled != 1 {
		t.Fatalf("只应作废无预扣的那条，实际作废 %d", res.Cancelled)
	}
	if res.Skipped != 1 {
		t.Fatalf("有预扣的应计入 Skipped，实际 %d", res.Skipped)
	}
	// 有预扣的单绝不能被调用 CancelPending。
	for _, id := range cn.calls {
		if id == 2 {
			t.Fatal("余额已预扣的支付单不得被作废（钱会悬空）")
		}
	}
}
