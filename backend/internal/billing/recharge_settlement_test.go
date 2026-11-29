package billing

// 充值到账与入账分派的测试。
//
// 重点覆盖三条负向不变量（比正路径更值钱）：
//   - 充值账单**不得**被送入开通流程（否则钱到了却打成待退款）；
//   - 重复回调**不得**重复加余额；
//   - 账单类型读失败时**不得**猜成购买账单。

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 测试替身 ──────────────────────────────────────────────────────────────

type fakeRechargeRepo struct {
	payment *Payment
	invoice *Invoice
	// markSucceededErr / markPaidErr 模拟推进失败
	markSucceededErr error
	markPaidErr      error
	// recordErr 模拟凭证写入失败（nil 表示成功）
	recordErr error
	// getPaymentErr 模拟读支付单故障
	getPaymentErr error
	getInvoiceErr error

	succeededCalls int
	paidCalls      int
	recordCalls    int
}

func (f *fakeRechargeRepo) GetByOutTradeNoForUpdate(_ context.Context, _ string) (*Payment, error) {
	if f.getPaymentErr != nil {
		return nil, f.getPaymentErr
	}
	return f.payment, nil
}

func (f *fakeRechargeRepo) MarkSucceeded(context.Context, uint64, string, time.Time) error {
	f.succeededCalls++
	return f.markSucceededErr
}

func (f *fakeRechargeRepo) GetInvoiceForUpdate(_ context.Context, _ uint64) (*Invoice, error) {
	if f.getInvoiceErr != nil {
		return nil, f.getInvoiceErr
	}
	return f.invoice, nil
}

func (f *fakeRechargeRepo) MarkPaid(context.Context, uint64, int64, time.Time) error {
	f.paidCalls++
	return f.markPaidErr
}

func (f *fakeRechargeRepo) InsertRechargeRecord(_ context.Context, _ *RechargeRecordInput) error {
	f.recordCalls++
	return f.recordErr
}

type fakeCreditSink struct {
	calls    int
	entryID  uint64
	err      error
	lastAmt  int64
	lastUser uint64
}

func (f *fakeCreditSink) CreditRecharge(_ context.Context, userID uint64, amountCents int64, _ uint64, _ string) (uint64, error) {
	f.calls++
	f.lastAmt = amountCents
	f.lastUser = userID
	if f.err != nil {
		return 0, f.err
	}
	if f.entryID != 0 {
		return f.entryID, nil
	}
	return 777, nil
}

// rtTx 就地执行事务，但**记录 fn 的返回值**（即是否回滚）。
//
// 早先的替身只有 `return fn(ctx)`，无法区分「提交」与「回滚」——
// 这让「重复加余额是否被回滚」这条最关键的不变量完全测不出来。
type rtTx struct {
	calls int
	// rolledBack 为 true 表示 fn 返回了错误（真实事务会回滚）。
	rolledBack bool
	lastErr    error
}

func (t *rtTx) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	t.calls++
	t.lastErr = fn(ctx)
	t.rolledBack = t.lastErr != nil
	return t.lastErr
}

// rechargeInvoice 构造一张未付充值账单。
func rechargeInvoice() *Invoice {
	return &Invoice{
		ID: 1, InvoiceNo: "IV-RC-1", UserID: 508, Type: InvoiceTypeRecharge,
		Status: InvoiceUnpaid, Currency: "CNY",
		AmountCents: 10000, PayableCents: 10000, PaidCents: 0,
	}
}

// rechargePayment 构造一笔 pending 充值支付。
func rechargePayment() *Payment {
	return &Payment{
		ID: 500, PaymentNo: "PY-RC-1", InvoiceID: 1, UserID: 508,
		Channel: ChannelYipay, Status: PaymentPending, AmountCents: 10000,
		Currency: "CNY", GatewayKey: "yipay",
	}
}

func newRechargeSettlementFixture(t *testing.T, opts func(*fakeRechargeRepo, *fakeCreditSink)) (
	*RechargeSettlementService, *fakeRechargeRepo, *fakeCreditSink, *rtTx,
) {
	t.Helper()
	repo := &fakeRechargeRepo{payment: rechargePayment(), invoice: rechargeInvoice()}
	credit := &fakeCreditSink{}
	if opts != nil {
		opts(repo, credit)
	}
	tx := &rtTx{}
	svc, err := NewRechargeSettlementService(repo, credit, tx, &fakeAuditor{})
	if err != nil {
		t.Fatalf("NewRechargeSettlementService: %v", err)
	}
	return svc, repo, credit, tx
}

// ── 正路径 ────────────────────────────────────────────────────────────────

// TestRechargeSettlementHappyPath 一次到账：推进支付单 → 加余额 → 账单置付 → 写凭证。
func TestRechargeSettlementHappyPath(t *testing.T) {
	svc, repo, credit, tx := newRechargeSettlementFixture(t, nil)

	id, err := svc.Settle(context.Background(), &RechargeSettlementInput{
		OutTradeNo: "PY-RC-1", GatewayTradeNo: "T-1", AmountCents: 10000,
	})
	if err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if id != 1 {
		t.Fatalf("返回账单 ID = %d，期望 1", id)
	}
	if repo.succeededCalls != 1 || credit.calls != 1 || repo.paidCalls != 1 || repo.recordCalls != 1 {
		t.Fatalf("四步应各执行一次: succeeded=%d credit=%d paid=%d record=%d",
			repo.succeededCalls, credit.calls, repo.paidCalls, repo.recordCalls)
	}
	if credit.lastAmt != 10000 || credit.lastUser != 508 {
		t.Fatalf("加余额参数不对: user=%d amt=%d", credit.lastUser, credit.lastAmt)
	}
	if tx.calls != 1 {
		t.Fatalf("必须在事务内完成，实际 RunInTx=%d", tx.calls)
	}
}

// TestRechargeSettlementIdempotentOnPaidInvoice 账单已 paid → 幂等返回，不再动钱。
func TestRechargeSettlementIdempotentOnPaidInvoice(t *testing.T) {
	svc, repo, credit, _ := newRechargeSettlementFixture(t, func(r *fakeRechargeRepo, _ *fakeCreditSink) {
		inv := rechargeInvoice()
		inv.Status = InvoicePaid
		inv.PaidCents = 10000
		r.invoice = inv
	})
	if _, err := svc.Settle(context.Background(), &RechargeSettlementInput{
		OutTradeNo: "PY-RC-1", GatewayTradeNo: "T-1", AmountCents: 10000,
	}); err != nil {
		t.Fatalf("重复到账应幂等成功: %v", err)
	}
	if credit.calls != 0 {
		t.Fatalf("已 paid 的账单不得再加余额（实际 %d 次）", credit.calls)
	}
	if repo.recordCalls != 0 {
		t.Fatalf("已 paid 的账单不得重复写凭证（实际 %d 次）", repo.recordCalls)
	}
}

// TestRechargeSettlementRejectsNonRechargeInvoice **核心负向不变量**：
// 购买账单不得按充值入账（否则会白送余额）。
func TestRechargeSettlementRejectsNonRechargeInvoice(t *testing.T) {
	svc, _, credit, _ := newRechargeSettlementFixture(t, func(r *fakeRechargeRepo, _ *fakeCreditSink) {
		inv := rechargeInvoice()
		inv.Type = "new" // 购买账单
		r.invoice = inv
	})
	_, err := svc.Settle(context.Background(), &RechargeSettlementInput{
		OutTradeNo: "PY-RC-1", GatewayTradeNo: "T-1", AmountCents: 10000,
	})
	if err == nil {
		t.Fatal("购买账单不得按充值入账")
	}
	if credit.calls != 0 {
		t.Fatalf("类型不符时不得加余额（实际 %d 次）", credit.calls)
	}
}

// TestRechargeSettlementAmountMismatch 金额不符必须拒绝，且不加余额。
func TestRechargeSettlementAmountMismatch(t *testing.T) {
	svc, _, credit, _ := newRechargeSettlementFixture(t, nil)
	_, err := svc.Settle(context.Background(), &RechargeSettlementInput{
		OutTradeNo: "PY-RC-1", GatewayTradeNo: "T-1", AmountCents: 9999,
	})
	if err == nil {
		t.Fatal("金额不符必须拒绝")
	}
	if biz := errs.As(err); biz == nil || biz.Code != errs.CodeBILPaymentAmountOutOfRange {
		t.Fatalf("错误码应为 %s，实际 %v", errs.CodeBILPaymentAmountOutOfRange, err)
	}
	if credit.calls != 0 {
		t.Fatal("金额不符时不得加余额")
	}
}

// TestRechargeSettlementPaymentNotFound 商户单号不认识 → 明确错误。
func TestRechargeSettlementPaymentNotFound(t *testing.T) {
	svc, _, credit, _ := newRechargeSettlementFixture(t, func(r *fakeRechargeRepo, _ *fakeCreditSink) {
		r.payment = nil
	})
	_, err := svc.Settle(context.Background(), &RechargeSettlementInput{
		OutTradeNo: "PY-NONE", GatewayTradeNo: "T-1", AmountCents: 10000,
	})
	if err == nil {
		t.Fatal("支付单不存在必须报错")
	}
	if credit.calls != 0 {
		t.Fatal("支付单不存在时不得加余额")
	}
}

// TestRechargeSettlementPropagatesPaymentAdvanceError 推进支付单失败必须上抛
// （不得被 `_ =` 吞掉——那会留下「余额加了但支付单还是 pending」）。
func TestRechargeSettlementPropagatesPaymentAdvanceError(t *testing.T) {
	svc, _, _, _ := newRechargeSettlementFixture(t, func(r *fakeRechargeRepo, _ *fakeCreditSink) {
		r.markSucceededErr = errors.New("db down")
	})
	_, err := svc.Settle(context.Background(), &RechargeSettlementInput{
		OutTradeNo: "PY-RC-1", GatewayTradeNo: "T-1", AmountCents: 10000,
	})
	if err == nil {
		t.Fatal("支付单推进失败必须上抛")
	}
}

// TestRechargeSettlementMissingGatewayTradeNo 缺网关流水号时拒绝推进。
func TestRechargeSettlementMissingGatewayTradeNo(t *testing.T) {
	svc, _, credit, _ := newRechargeSettlementFixture(t, nil)
	_, err := svc.Settle(context.Background(), &RechargeSettlementInput{
		OutTradeNo: "PY-RC-1", AmountCents: 10000,
	})
	if err == nil {
		t.Fatal("缺网关流水号必须拒绝")
	}
	if credit.calls != 0 {
		t.Fatal("缺流水号时不得加余额")
	}
}

// TestRechargeSettlementDuplicateRecordRollsBack **核心不变量**：
// 凭证唯一键冲突说明「另一笔事务已入账」，本事务内的加余额必须**回滚**。
//
// 修复前这里 `return nil` 提交事务，等于把重复加的余额落库——
// 并发重放会让用户被加两次钱，而凭证只有一条，差额永远查不平。
func TestRechargeSettlementDuplicateRecordRollsBack(t *testing.T) {
	svc, _, credit, tx := newRechargeSettlementFixture(t, func(r *fakeRechargeRepo, _ *fakeCreditSink) {
		r.recordErr = ErrRechargeRecordDuplicate
	})
	if _, err := svc.Settle(context.Background(), &RechargeSettlementInput{
		OutTradeNo: "PY-RC-1", GatewayTradeNo: "T-1", AmountCents: 10000,
	}); err != nil {
		t.Fatalf("凭证重复对调用方应是幂等成功，实际 %v", err)
	}
	// 事务必须回滚：`rolledBack` 由 fn 的返回值决定。
	if !tx.rolledBack {
		t.Fatal("凭证重复时事务必须回滚，否则重复加的余额会被提交")
	}
	// 加余额确实被尝试过（说明我们确实靠回滚兜住，而不是压根没执行）。
	if credit.calls != 1 {
		t.Fatalf("应尝试加余额一次并回滚，实际 %d", credit.calls)
	}
}

// ── 分派器 ────────────────────────────────────────────────────────────────

type fakeTarget struct {
	invType string
	err     error
}

func (f *fakeTarget) InvoiceTypeByOutTradeNo(context.Context, string) (string, error) {
	return f.invType, f.err
}

type fakeSettler struct {
	calls int
	id    uint64
}

func (f *fakeSettler) Settle(context.Context, *CallbackSettlementInput) (uint64, error) {
	f.calls++
	return f.id, nil
}

// TestSplitSettlementRoutesRechargeToRecharge 充值账单必须去充值入账。
func TestSplitSettlementRoutesRechargeToRecharge(t *testing.T) {
	purchase, recharge := &fakeSettler{id: 1}, &fakeSettler{id: 2}
	split, err := NewSplitSettlement(&fakeTarget{invType: InvoiceTypeRecharge}, purchase, recharge)
	if err != nil {
		t.Fatalf("NewSplitSettlement: %v", err)
	}
	id, serr := split.Settle(context.Background(), &CallbackSettlementInput{OutTradeNo: "X"})
	if serr != nil {
		t.Fatalf("Settle: %v", serr)
	}
	if id != 2 || recharge.calls != 1 || purchase.calls != 0 {
		t.Fatalf("充值账单应路由到充值入账: id=%d purchase=%d recharge=%d",
			id, purchase.calls, recharge.calls)
	}
}

// TestSplitSettlementRoutesPurchaseToPurchase 非充值账单去购买入账。
func TestSplitSettlementRoutesPurchaseToPurchase(t *testing.T) {
	purchase, recharge := &fakeSettler{id: 1}, &fakeSettler{id: 2}
	split, _ := NewSplitSettlement(&fakeTarget{invType: "new"}, purchase, recharge)
	id, _ := split.Settle(context.Background(), &CallbackSettlementInput{OutTradeNo: "X"})
	if id != 1 || purchase.calls != 1 || recharge.calls != 0 {
		t.Fatalf("购买账单应路由到购买入账: id=%d", id)
	}
}

// TestSplitSettlementTargetErrorDoesNotGuess **关键**：读账单类型失败时
// 不得猜成购买账单（那会把充值送去开通并丢加余额）。
func TestSplitSettlementTargetErrorDoesNotGuess(t *testing.T) {
	purchase, recharge := &fakeSettler{}, &fakeSettler{}
	split, _ := NewSplitSettlement(&fakeTarget{err: errors.New("db down")}, purchase, recharge)
	if _, err := split.Settle(context.Background(), &CallbackSettlementInput{OutTradeNo: "X"}); err == nil {
		t.Fatal("读账单类型失败必须报错")
	}
	if purchase.calls != 0 || recharge.calls != 0 {
		t.Fatal("类型不明时两条入账都不得执行")
	}
}

// TestSplitSettlementNilRechargeFailsExplicitly 未接充值入账时，
// 充值账单的回调必须明确失败而不是落到购买入账。
func TestSplitSettlementNilRechargeFailsExplicitly(t *testing.T) {
	purchase := &fakeSettler{}
	split, _ := NewSplitSettlement(&fakeTarget{invType: InvoiceTypeRecharge}, purchase, nil)
	if _, err := split.Settle(context.Background(), &CallbackSettlementInput{OutTradeNo: "X"}); err == nil {
		t.Fatal("未接充值入账时充值回调必须失败")
	}
	if purchase.calls != 0 {
		t.Fatal("充值账单绝不能落到购买入账")
	}
}

// TestSplitSettlementRequiresTarget 构造期拒绝缺依赖。
func TestSplitSettlementRequiresTarget(t *testing.T) {
	if _, err := NewSplitSettlement(nil, &fakeSettler{}, nil); err == nil {
		t.Fatal("缺 SettlementTarget 必须拒绝")
	}
	if _, err := NewSplitSettlement(&fakeTarget{}, nil, nil); err == nil {
		t.Fatal("缺购买入账必须拒绝")
	}
}

// TestSplitSettlementEmptyTypeRejected 分派阶段就拒绝「单号不认识」。
//
// 不能落到购买入账：那条路径要到行锁内才发现支付单不存在，
// 日志上会与「类型判断失败」混淆。
func TestSplitSettlementEmptyTypeRejected(t *testing.T) {
	purchase, recharge := &fakeSettler{}, &fakeSettler{}
	split, _ := NewSplitSettlement(&fakeTarget{invType: ""}, purchase, recharge)
	if _, err := split.Settle(context.Background(), &CallbackSettlementInput{OutTradeNo: "UNKNOWN"}); err == nil {
		t.Fatal("空类型必须拒绝")
	}
	if purchase.calls != 0 || recharge.calls != 0 {
		t.Fatal("类型不明时两条入账都不得执行")
	}
}
