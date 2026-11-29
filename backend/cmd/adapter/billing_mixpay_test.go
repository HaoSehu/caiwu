package adapter

// `MixGatewayBridge` 的编排测试。
//
// # 这条测试防什么
//
// `MixGatewayBridge.CreatePendingPayment` 曾经先调 `PaymentService.CreatePayment`
// （其内部已调 `gateway.Precreate`），再调 `b.precreator.Precreate` ——
// **同一 out_trade_no 向网关下两次单**。生产装配里两者是同一个 `yipayClient`，
// 重复单会成为网关侧的真实订单：用户付了其中一张，本地只认另一张。
//
// 因此这里钉死：**一次 CreatePendingPayment 只能触发一次 Precreate**。

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/billing"
)

// countingGateway 统计 Precreate 次数（模拟真实网关客户端）。
type countingGateway struct {
	precreates   int
	payURL       string
	precreateErr error
	// lastPayment 记录最后一次预下单收到的支付单（用于断言字段是否传到位）。
	lastPayment *billing.Payment
}

func (g *countingGateway) Precreate(_ context.Context, p *billing.Payment) (string, error) {
	g.precreates++
	g.lastPayment = p
	if g.precreateErr != nil {
		return "", g.precreateErr
	}
	if g.payURL == "" {
		return "https://pay.example/qr", nil
	}
	return g.payURL, nil
}

func (g *countingGateway) Query(context.Context, *billing.Payment) (*billing.PaymentQueryResult, error) {
	return &billing.PaymentQueryResult{Status: billing.PaymentPending}, nil
}

// bridgeFixture 装配一个真实的 PaymentService + 桥接。
type bridgeFixture struct {
	gateway  *countingGateway
	bridge   *MixGatewayBridge
	payments *billing.PaymentService
}

// newBridgeFixture 用内存替身构造真实的 PaymentService。
func newBridgeFixture(t *testing.T, precreatorNil bool) *bridgeFixture {
	t.Helper()
	gw := &countingGateway{}
	invoices := &bridgeInvoices{}
	svc, err := billing.NewPaymentService(
		&bridgePayments{}, invoices, &bridgeLocks{}, okBridgeAuditor{}, gw)
	if err != nil {
		t.Fatalf("NewPaymentService: %v", err)
	}
	var pre Precreator
	if !precreatorNil {
		// 生产装配里这是同一个 gw；这里也传 gw，以复现「同一实现」的场景。
		pre = gwAdapter{gw: gw}
	}
	br, err := NewMixGatewayBridge(svc, pre)
	if err != nil {
		t.Fatalf("NewMixGatewayBridge: %v", err)
	}
	return &bridgeFixture{gateway: gw, bridge: br, payments: svc}
}

// gwAdapter 把 countingGateway 适配成 Precreator（同一底层实现）。
type gwAdapter struct{ gw *countingGateway }

func (a gwAdapter) Precreate(ctx context.Context, _ billing.PaymentChannel, p *billing.Payment) (string, error) {
	return a.gw.Precreate(ctx, p)
}

// TestBridgePrecreatesExactlyOnce **核心回归**：一次建单只应预下单一次。
//
// 修复前这条会得到 2（PaymentService 内一次 + bridge 再一次）。
func TestBridgePrecreatesExactlyOnce(t *testing.T) {
	f := newBridgeFixture(t, false)
	_, _, err := f.bridge.CreatePendingPayment(context.Background(), &billing.Payment{
		InvoiceID: 1, UserID: 508, Channel: billing.ChannelYipay,
		AmountCents: 10000, Currency: "CNY", PaymentNo: "PY-1",
	}, "key-1")
	if err != nil {
		t.Fatalf("CreatePendingPayment: %v", err)
	}
	if f.gateway.precreates != 1 {
		t.Fatalf("预下单次数应为 1（不得重复下单），实际 %d", f.gateway.precreates)
	}
}

// TestBridgeRejectsWhenPrecreatorNil 未接网关时必须在落库前拒绝。
func TestBridgeRejectsWhenPrecreatorNil(t *testing.T) {
	f := newBridgeFixture(t, true)
	_, _, err := f.bridge.CreatePendingPayment(context.Background(), &billing.Payment{
		InvoiceID: 1, UserID: 508, Channel: billing.ChannelYipay,
		AmountCents: 10000, Currency: "CNY", PaymentNo: "PY-1",
	}, "key-1")
	if err == nil {
		t.Fatal("未接网关必须拒绝")
	}
	if f.gateway.precreates != 0 {
		t.Fatalf("未接网关时不得调用网关，实际 %d", f.gateway.precreates)
	}
}

// TestBridgeReturnsPaymentServicePayURL 返回的 payURL 来自 PaymentService。
func TestBridgeReturnsPaymentServicePayURL(t *testing.T) {
	f := newBridgeFixture(t, false)
	f.gateway.payURL = "https://pay.example/from-service"
	_, payURL, err := f.bridge.CreatePendingPayment(context.Background(), &billing.Payment{
		InvoiceID: 1, UserID: 508, Channel: billing.ChannelYipay,
		AmountCents: 10000, Currency: "CNY", PaymentNo: "PY-1",
	}, "key-1")
	if err != nil {
		t.Fatalf("CreatePendingPayment: %v", err)
	}
	if payURL != "https://pay.example/from-service" {
		t.Fatalf("payURL 应来自 PaymentService 的预下单结果，实际 %q", payURL)
	}
}

// TestBridgePropagatesPrecreateFailure 网关预下单失败必须上抛。
func TestBridgePropagatesPrecreateFailure(t *testing.T) {
	f := newBridgeFixture(t, false)
	f.gateway.precreateErr = errors.New("网关拒绝")
	if _, _, err := f.bridge.CreatePendingPayment(context.Background(), &billing.Payment{
		InvoiceID: 1, UserID: 508, Channel: billing.ChannelYipay,
		AmountCents: 10000, Currency: "CNY", PaymentNo: "PY-1",
	}, "key-1"); err == nil {
		t.Fatal("预下单失败必须上抛")
	}
}

// TestBridgePassesPaymentType 支付方式必须传到 PaymentService。
//
// 这是「选微信却下支付宝单」的回归点：bridge 若丢掉 PaymentType，
// `CreatePaymentInput.PaymentType` 为空，客户端会回落成 alipay。
func TestBridgePassesPaymentType(t *testing.T) {
	f := newBridgeFixture(t, false)
	f.gateway.payURL = "https://x/y"
	if _, _, err := f.bridge.CreatePendingPayment(context.Background(), &billing.Payment{
		InvoiceID: 1, UserID: 508, Channel: billing.ChannelYipay, PaymentType: "wxpay",
		AmountCents: 10000, Currency: "CNY", PaymentNo: "PY-1",
	}, "key-1"); err != nil {
		t.Fatalf("CreatePendingPayment: %v", err)
	}
	if f.gateway.lastPayment == nil {
		t.Fatal("网关应收到支付单")
	}
	if got := f.gateway.lastPayment.PaymentType; got != "wxpay" {
		t.Fatalf("PaymentType 必须传到网关（否则选微信会下支付宝单），实际 %q", got)
	}
}

// ── 内存替身 ──────────────────────────────────────────────────────────

// bridgeInvoices 提供一张可支付的账单。
type bridgeInvoices struct{}

func (bridgeInvoices) Get(_ context.Context, id uint64) (*billing.Invoice, error) {
	return &billing.Invoice{
		ID: id, InvoiceNo: "IV-1", UserID: 508, Status: billing.InvoiceUnpaid,
		Currency: "CNY", AmountCents: 10000, PayableCents: 10000,
		CreatedAt: time.Now(),
	}, nil
}

func (bridgeInvoices) ListByUser(context.Context, uint64, string, bool, int32, int32) ([]billing.Invoice, error) {
	return nil, nil
}
func (bridgeInvoices) CountByUser(context.Context, uint64) (int64, error) { return 0, nil }
func (bridgeInvoices) ListByOrder(context.Context, uint64) ([]billing.Invoice, error) {
	return nil, nil
}
func (bridgeInvoices) ListRequiringRefund(context.Context, int32) ([]billing.Invoice, error) {
	return nil, nil
}
func (bridgeInvoices) GetForUpdate(ctx context.Context, id uint64) (*billing.Invoice, error) {
	return bridgeInvoices{}.Get(ctx, id)
}

// bridgePayments 是 PaymentRepository 的内存替身。
type bridgePayments struct{ next uint64 }

func (p *bridgePayments) Insert(_ context.Context, pay *billing.Payment) (uint64, error) {
	p.next++
	return p.next, nil
}
func (p *bridgePayments) GetByID(context.Context, uint64) (*billing.Payment, error) {
	return nil, nil
}
func (p *bridgePayments) ListByInvoice(context.Context, uint64) ([]billing.Payment, error) {
	return nil, nil
}
func (p *bridgePayments) SumSucceededForInvoice(context.Context, uint64) (int64, error) {
	return 0, nil
}
func (p *bridgePayments) CancelPending(context.Context, uint64) (int64, error) { return 1, nil }
func (p *bridgePayments) GetByOutTradeNoForUpdate(context.Context, string) (*billing.Payment, error) {
	return nil, nil
}
func (p *bridgePayments) MarkSucceeded(context.Context, uint64, string, time.Time) error { return nil }

// bridgeLocks 是 LockManager 的空实现。
type bridgeLocks struct{}

func (bridgeLocks) WithInvoiceLock(ctx context.Context, _ uint64, fn func(context.Context) error) error {
	return fn(ctx)
}

// okBridgeAuditor 恒成功。
type okBridgeAuditor struct{}

func (okBridgeAuditor) Record(context.Context, string, string, uint64, string) error { return nil }

// TestBridgeDoesNotDeadlockUnderInvoiceLock **核心回归**：桥接在已持账单锁内被调用。
//
// `MixPaymentService.Pay` 用 `WithInvoiceLock` 包住 `CreatePendingPayment`。
// 若桥接内部再调 `CreatePayment`（自带同账单加锁），内存锁会永久阻塞——
// 表现为混付请求挂死到超时。
//
// 本用例用一个「不可重入」的锁替身复现该场景：第二次取锁立即返回错误
// （而不是挂死，让测试能在秒级失败而不是等 10 分钟超时）。
func TestBridgeDoesNotDeadlockUnderInvoiceLock(t *testing.T) {
	gw := &countingGateway{}
	// **关键：PaymentService 与外层必须共用同一个锁实例**，
	// 否则内层拿到的是新的空锁，重入检测永远不触发（测试会假绿）。
	lock := &nonReentrantLock{}
	svc, err := billing.NewPaymentService(
		&bridgePayments{}, &bridgeInvoices{}, lock, okBridgeAuditor{}, gw)
	if err != nil {
		t.Fatalf("NewPaymentService: %v", err)
	}
	br, err := NewMixGatewayBridge(svc, gwAdapter{gw: gw})
	if err != nil {
		t.Fatalf("NewMixGatewayBridge: %v", err)
	}
	// 模拟 MixPaymentService：先取锁，再在锁内调桥接。
	lockErr := lock.WithInvoiceLock(context.Background(), 1, func(locked context.Context) error {
		_, _, berr := br.CreatePendingPayment(locked, &billing.Payment{
			InvoiceID: 1, UserID: 508, Channel: billing.ChannelYipay,
			AmountCents: 10000, Currency: "CNY", PaymentNo: "PY-1",
		}, "key-1")
		return berr
	})
	if lockErr != nil {
		t.Fatalf("桥接在持锁内必须能建单（不得重入取锁），实际 %v", lockErr)
	}
	if gw.precreates != 1 {
		t.Fatalf("应预下单一次，实际 %d", gw.precreates)
	}
}

// nonReentrantLock 是「不可重入」的账单锁替身。
//
// 第二次取**同一账单**的锁立即返回错误，模拟真实内存锁的死锁语义
// （真实实现会挂住，这里改成快速失败以便测试）。
type nonReentrantLock struct {
	held map[uint64]bool
}

func (l *nonReentrantLock) WithInvoiceLock(ctx context.Context, id uint64, fn func(context.Context) error) error {
	if l.held == nil {
		l.held = map[uint64]bool{}
	}
	if l.held[id] {
		return errors.New("锁替身：同一账单被重入取锁（真实实现会死锁）")
	}
	l.held[id] = true
	defer delete(l.held, id)
	return fn(ctx)
}
