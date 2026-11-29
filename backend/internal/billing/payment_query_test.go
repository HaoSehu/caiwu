package billing

// 主动查询回补测试（C-BIL-015）。
//
// 三条不变量：
//   - 终态支付单不再问网关（浪费配额，且可能把已退款问成 succeeded）；
//   - 网关确认已付 → 触发入账；
//   - 网关未确认 + 已过窗口 → 作废 pending（不复用失效收银台链接）。

import (
	"context"
	"errors"
	"testing"
	"time"
)

type qrGateway struct {
	res *PaymentQueryResult
	err error
	got *Payment
}

func (g *qrGateway) Precreate(context.Context, *Payment) (string, error) { return "", nil }
func (g *qrGateway) Query(_ context.Context, p *Payment) (*PaymentQueryResult, error) {
	g.got = p
	return g.res, g.err
}

type qrSettler struct {
	calls int
	in    *CallbackSettlementInput
	err   error
}

func (s *qrSettler) Settle(_ context.Context, in *CallbackSettlementInput) (uint64, error) {
	s.calls++
	s.in = in
	return 1, s.err
}

type qrCanceller struct {
	calls int
	rows  int64
	err   error
	gotID uint64
}

func (c *qrCanceller) CancelPending(_ context.Context, id uint64) (int64, error) {
	c.calls++
	c.gotID = id
	return c.rows, c.err
}

type qrRepo struct {
	invoice *Invoice
	payment *Payment
	// afterSettle 在入账后读回时返回的支付单（模拟库内已 succeeded）
	afterSettle *Payment
	settled     bool
}

func (r *qrRepo) GetInvoiceForRead(context.Context, uint64) (*Invoice, error) {
	return r.invoice, nil
}

func (r *qrRepo) GetPaymentForRead(context.Context, uint64) (*Payment, error) {
	if r.settled && r.afterSettle != nil {
		return r.afterSettle, nil
	}
	return r.payment, nil
}

func newQueryFixture(t *testing.T, opts func(*qrGateway, *qrSettler, *qrCanceller, *qrRepo)) (
	*InvoicePaymentQueryService, *qrGateway, *qrSettler, *qrCanceller, *qrRepo,
) {
	t.Helper()
	created := time.Now().Add(-10 * time.Minute) // 已过 300 秒窗口
	repo := &qrRepo{
		invoice: &Invoice{ID: 1, UserID: 508, Status: InvoiceUnpaid},
		payment: &Payment{
			ID: 500, PaymentNo: "PY-Q", InvoiceID: 1, UserID: 508,
			Channel: ChannelYipay, GatewayKey: "yipay",
			Status: PaymentPending, AmountCents: 10000, CreatedAt: created,
		},
	}
	gw := &qrGateway{res: &PaymentQueryResult{Status: PaymentPending}}
	st := &qrSettler{}
	cn := &qrCanceller{rows: 1}
	if opts != nil {
		opts(gw, st, cn, repo)
	}
	svc, err := NewInvoicePaymentQueryService(repo)
	if err != nil {
		t.Fatalf("NewInvoicePaymentQueryService: %v", err)
	}
	if rerr := svc.WithRecovery(PaymentQueryRecoveryDeps{
		Gateway: gw, Settle: st, Auditor: &fakeAuditor{}, Canceller: cn,
	}); rerr != nil {
		t.Fatalf("WithRecovery: %v", rerr)
	}
	return svc, gw, st, cn, repo
}

// TestQueryRecoverySettlesWhenGatewaySaysPaid 网关确认已付 → 触发入账。
func TestQueryRecoverySettlesWhenGatewaySaysPaid(t *testing.T) {
	svc, gw, st, cn, repo := newQueryFixture(t, func(g *qrGateway, s *qrSettler, _ *qrCanceller, r *qrRepo) {
		paid := time.Now()
		g.res = &PaymentQueryResult{Status: PaymentSucceeded, TradeNo: "T-9", PaidAt: &paid}
		s.err = nil
		r.afterSettle = &Payment{
			ID: 500, PaymentNo: "PY-Q", InvoiceID: 1, UserID: 508,
			Channel: ChannelYipay, Status: PaymentSucceeded, AmountCents: 10000, CreatedAt: time.Now(),
		}
	})

	p, err := svc.Get(context.Background(), 1, 500, 508)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if gw.got == nil {
		t.Fatal("pending 单应问一次网关")
	}
	if st.calls != 1 {
		t.Fatalf("网关确认已付应入账 1 次，实际 %d", st.calls)
	}
	if st.in.OutTradeNo != "PY-Q" || st.in.GatewayTradeNo != "T-9" || st.in.AmountCents != 10000 {
		t.Fatalf("入参不对: %+v", st.in)
	}
	if p.Status != PaymentSucceeded {
		t.Fatalf("返回状态应反映已付，实际 %q", p.Status)
	}
	if cn.calls != 0 {
		t.Fatal("已付不得再作废")
	}
	_ = repo
}

// TestQueryRecoveryCancelsExpiredPending 网关未确认 + 已过期 → 作废。
func TestQueryRecoveryCancelsExpiredPending(t *testing.T) {
	svc, _, st, cn, _ := newQueryFixture(t, nil)
	p, err := svc.Get(context.Background(), 1, 500, 508)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if st.calls != 0 {
		t.Fatalf("未确认已付不得入账，实际 %d", st.calls)
	}
	if cn.calls != 1 || cn.gotID != 500 {
		t.Fatalf("应作废支付单 500，实际 calls=%d id=%d", cn.calls, cn.gotID)
	}
	if p.Status != PaymentCancelled {
		t.Fatalf("返回状态应为 cancelled，实际 %q", p.Status)
	}
}

// TestQueryRecoverySkipsCancelWithinWindow 未过期时不得作废。
func TestQueryRecoverySkipsCancelWithinWindow(t *testing.T) {
	svc, _, _, cn, _ := newQueryFixture(t, func(_ *qrGateway, _ *qrSettler, _ *qrCanceller, r *qrRepo) {
		r.payment.CreatedAt = time.Now().Add(-10 * time.Second)
	})
	if _, err := svc.Get(context.Background(), 1, 500, 508); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cn.calls != 0 {
		t.Fatal("窗口内不得作废")
	}
}

// TestQueryRecoveryNilGatewayDoesNotTouch 未启用回补时只读本地，行为不变。
func TestQueryRecoveryNilGatewayDoesNotTouch(t *testing.T) {
	repo := &qrRepo{
		invoice: &Invoice{ID: 1, UserID: 508},
		payment: &Payment{ID: 1, InvoiceID: 1, UserID: 508, Status: PaymentPending,
			CreatedAt: time.Now().Add(-time.Hour)},
	}
	svc, err := NewInvoicePaymentQueryService(repo)
	if err != nil {
		t.Fatalf("NewInvoicePaymentQueryService: %v", err)
	}
	p, err := svc.Get(context.Background(), 1, 1, 508)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if p.Status != PaymentPending {
		t.Fatalf("未启用回补时状态应保持 pending，实际 %q", p.Status)
	}
}

// TestQueryRecoveryGatewayErrorDoesNotFailRequest 网关故障不得把查询打成 500。
func TestQueryRecoveryGatewayErrorDoesNotFailRequest(t *testing.T) {
	svc, _, st, _, _ := newQueryFixture(t, func(g *qrGateway, _ *qrSettler, _ *qrCanceller, _ *qrRepo) {
		g.err = errors.New("网关超时")
		g.res = nil
	})
	p, err := svc.Get(context.Background(), 1, 500, 508)
	if err != nil {
		t.Fatalf("网关故障不得让查询失败: %v", err)
	}
	if p.Status != PaymentPending {
		t.Fatalf("应返回本地状态，实际 %q", p.Status)
	}
	if st.calls != 0 {
		t.Fatal("网关故障时不得入账")
	}
}

// TestQueryRecoveryUnverifiedDowngradedDoesNotSettle 未验签的 succeeded 已降级为
// pending（在客户端里做），这里确认「pending 不触发入账」。
func TestQueryRecoveryUnverifiedDowngradedDoesNotSettle(t *testing.T) {
	svc, _, st, _, _ := newQueryFixture(t, func(g *qrGateway, _ *qrSettler, _ *qrCanceller, _ *qrRepo) {
		g.res = &PaymentQueryResult{Status: PaymentPending, TradeNo: "T-X"}
	})
	if _, err := svc.Get(context.Background(), 1, 500, 508); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if st.calls != 0 {
		t.Fatal("未确认已付不得入账")
	}
}

// TestPaymentExpired 支付窗口判定的边界。
func TestPaymentExpired(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		created time.Time
		want    bool
	}{
		{"刚创建", now, false},
		{"差一秒到期", now.Add(-PaymentSessionTTL + time.Second), false},
		{"恰好到期", now.Add(-PaymentSessionTTL), true},
		{"早已过期", now.Add(-2 * PaymentSessionTTL), true},
		{"零值不判过期", time.Time{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &Payment{CreatedAt: c.created}
			if got := p.Expired(now); got != c.want {
				t.Fatalf("Expired = %v, want %v", got, c.want)
			}
		})
	}
}
