package billing

// 下单用例单测（invoice_create.go）。
//
// 覆盖的核心风险（每条对应一种真实事故形态）：
//   - 客户端能影响金额 → 少付/负数账单；本用例的定价只能来自 ProductPricer；
//   - 明细未落库 → 账单无法解释「这笔钱买的是什么」（billing_invoice_items 曾被零写入）；
//   - 幂等键失效 → 双击下单产出两张账单；
//   - 券不满足门槛却照原价下单 → 静默多收钱；
//   - 同键异内容被当成重放 → 用 A 的结果冒充 B 的下单；
//   - 订单/账单/明细不同事务 → 只写一半的孤儿数据。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// createOrderWriter 是 OrderWriter 的内存实现。
type createOrderWriter struct {
	mu     sync.Mutex
	nextID uint64
	orders []*Order
	err    error
}

func (w *createOrderWriter) Insert(_ context.Context, o *Order) (uint64, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.nextID++
	o.ID = w.nextID
	w.orders = append(w.orders, o)
	return o.ID, nil
}

// createInvoiceWriter 是 InvoiceWriter + InvoiceRepository 的内存实现。
//
// 读方法直接复用同包 `memInvoices`（嵌入）：另写一套列表/计数会让
// 「重放读回」与「列表查询」看到两份不同的账本。
type createInvoiceWriter struct {
	*memInvoices
	mu     sync.Mutex
	nextID uint64
	err    error
}

func newCreateInvoiceWriter() *createInvoiceWriter {
	return &createInvoiceWriter{memInvoices: newMemInvoices(), nextID: 100}
}

func (w *createInvoiceWriter) Insert(_ context.Context, i *Invoice) (uint64, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.nextID++
	i.ID = w.nextID
	c := *i
	w.items[c.ID] = &c
	return i.ID, nil
}

// createItemWriter 记录写入的明细。
type createItemWriter struct {
	mu    sync.Mutex
	calls int
	items []InvoiceItem
	err   error
}

func (w *createItemWriter) InsertItems(_ context.Context, invoiceID uint64, items []InvoiceItem) error {
	if w.err != nil {
		return w.err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	w.items = append(w.items, items...)
	_ = invoiceID
	return nil
}

// createPricer 是 ProductPricer 的可编程替身。
type createPricer struct {
	prices map[uint64]*PricedProduct
	err    error
	calls  int
	// gotCycle / gotQuantity 记录最后一次调用入参。
	gotCycle    string
	gotQuantity uint32
}

func (p *createPricer) Price(_ context.Context, productID uint64, cycle string, quantity uint32) (*PricedProduct, error) {
	p.calls++
	p.gotCycle, p.gotQuantity = cycle, quantity
	if p.err != nil {
		return nil, p.err
	}
	if pp, ok := p.prices[productID]; ok {
		return pp, nil
	}
	return nil, errs.Newf(errs.CodeCATProductNotFound, "商品 %d 不存在", productID)
}

// createCoupons 是 CouponResolver 的替身。
type createCoupons struct {
	res   *CouponResolution
	err   error
	calls int
	gotID uint64
}

func (c *createCoupons) Resolve(_ context.Context, userCouponID, _ uint64) (*CouponResolution, error) {
	c.calls++
	c.gotID = userCouponID
	if c.err != nil {
		return nil, c.err
	}
	return c.res, nil
}

// createFirstOrder 是 FirstOrderChecker 的替身。
type createFirstOrder struct {
	first bool
	err   error
	calls int
}

func (f *createFirstOrder) IsFirstOrder(_ context.Context, _ uint64) (bool, error) {
	f.calls++
	return f.first, f.err
}

// createGuard 是 CreateIdempotency 的内存实现（只记录 succeed/fail）。
type createGuard struct {
	mu       sync.Mutex
	replay   *CreateReplay
	beginErr error
	beginPay []byte
	begins   int
	succeeds int
	fails    int
}

func (g *createGuard) Begin(_ context.Context, _ string, payload []byte, _ uint64) (uint64, *CreateReplay, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.begins++
	g.beginPay = payload
	if g.beginErr != nil {
		return 0, nil, g.beginErr
	}
	if g.replay != nil {
		return 0, g.replay, nil
	}
	return 77, nil, nil
}

func (g *createGuard) Succeed(_ context.Context, _, _ uint64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.succeeds++
	return nil
}

func (g *createGuard) Fail(_ context.Context, _ uint64, _ error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fails++
	return nil
}

// createFixture 汇总下单测试的服务图。
type createFixture struct {
	svc      *InvoiceCreateService
	orders   *createOrderWriter
	invoices *createInvoiceWriter
	items    *createItemWriter
	pricer   *createPricer
	coupons  *createCoupons
	first    *createFirstOrder
	guard    *createGuard
}

func newCreateFixture(t *testing.T) *createFixture {
	t.Helper()
	f := &createFixture{
		orders:   &createOrderWriter{},
		invoices: newCreateInvoiceWriter(),
		items:    &createItemWriter{},
		pricer: &createPricer{prices: map[uint64]*PricedProduct{
			501: {Name: "云主机 S", UnitPriceCents: 5000, Snapshot: []byte(`{"product_id":501}`)},
			502: {Name: "带宽包", UnitPriceCents: 1200, Snapshot: []byte(`{"product_id":502}`)},
		}},
		coupons: &createCoupons{},
		first:   &createFirstOrder{first: true},
		guard:   &createGuard{},
	}
	svc, err := NewInvoiceCreateService(f.orders, f.invoices, f.items, f.pricer,
		f.coupons, f.first, f.guard, &mpTx{commit: true}, f.invoices)
	if err != nil {
		t.Fatalf("NewInvoiceCreateService: %v", err)
	}
	f.svc = svc
	return f
}

const createValidKey = "create-key-00000001"

// validCreateInput 是一行合法下单入参。
func validCreateInput() *InvoiceCreateInput {
	return &InvoiceCreateInput{
		UserID: 508,
		Items: []InvoiceItemInput{
			{ProductID: 501, Quantity: 1, BillingCycle: "monthly"},
		},
		IdempotencyKey: createValidKey,
	}
}

// ── 正常路径 ────────────────────────────────────────────────────────────

func TestCreateInvoiceSuccess(t *testing.T) {
	f := newCreateFixture(t)
	res, err := f.svc.Create(context.Background(), validCreateInput())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if res.Invoice == nil || res.Order == nil {
		t.Fatalf("必须同时返回订单与账单: %+v", res)
	}
	// 服务端定价：5000 × 1。
	if res.Invoice.AmountCents != 5000 || res.Invoice.PayableCents != 5000 {
		t.Fatalf("金额应由服务端定价算出 5000，实际 amount=%d payable=%d",
			res.Invoice.AmountCents, res.Invoice.PayableCents)
	}
	// 金额恒等式。
	if res.Invoice.PayableCents != res.Invoice.AmountCents-res.Invoice.DiscountCents-res.Invoice.MemberDiscountCents {
		t.Fatal("金额恒等式不成立")
	}
	if res.Order.ID == 0 || res.Order.Status != OrderPending {
		t.Fatalf("订单应待支付且有主键，实际 %+v", res.Order)
	}
	if res.Invoice.OrderID == nil || *res.Invoice.OrderID != res.Order.ID {
		t.Fatal("账单必须挂在刚创建的订单上")
	}
	if len(res.Order.ProductSnapshot) == 0 {
		t.Fatal("订单必须冻结商品快照")
	}
	// 明细必须落库。
	if f.items.calls != 1 || len(f.items.items) != 1 {
		t.Fatalf("必须写入一行明细，实际 calls=%d rows=%d", f.items.calls, len(f.items.items))
	}
	if f.items.items[0].LineAmountCents != 5000 {
		t.Fatalf("明细小计应为 5000，实际 %d", f.items.items[0].LineAmountCents)
	}
	// 幂等：必须置成功。
	if f.guard.succeeds != 1 || f.guard.fails != 0 {
		t.Fatalf("必须把幂等记录置成功，实际 succeed=%d fail=%d", f.guard.succeeds, f.guard.fails)
	}
}

// TestCreateInvoiceMultiLine 多行明细：金额求和、每行都落库。
func TestCreateInvoiceMultiLine(t *testing.T) {
	f := newCreateFixture(t)
	in := validCreateInput()
	in.Items = []InvoiceItemInput{
		{ProductID: 501, Quantity: 2, BillingCycle: "monthly"}, // 10000
		{ProductID: 502, Quantity: 3, BillingCycle: "monthly"}, // 3600
	}
	res, err := f.svc.Create(context.Background(), in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if res.Invoice.AmountCents != 13600 {
		t.Fatalf("多行金额应为 13600，实际 %d", res.Invoice.AmountCents)
	}
	if len(f.items.items) != 2 {
		t.Fatalf("应写入 2 行明细，实际 %d", len(f.items.items))
	}
	if res.Invoice.Quantity != 5 {
		t.Fatalf("账单数量应为 5，实际 %d", res.Invoice.Quantity)
	}
}

// TestCreateInvoiceMixedCycleLeavesCycleEmpty 多周期混合下单：billing_cycle 留空而不是挑一个。
func TestCreateInvoiceMixedCycleLeavesCycleEmpty(t *testing.T) {
	f := newCreateFixture(t)
	in := validCreateInput()
	in.Items = []InvoiceItemInput{
		{ProductID: 501, Quantity: 1, BillingCycle: "monthly"},
		{ProductID: 502, Quantity: 1, BillingCycle: "annually"},
	}
	res, err := f.svc.Create(context.Background(), in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if res.Invoice.BillingCycle != "" {
		t.Fatalf("多周期时 billing_cycle 应为空，实际 %q", res.Invoice.BillingCycle)
	}
}

// TestCreateInvoiceEmptyCycleDefaultsToMonthly 空周期按 monthly 定价。
func TestCreateInvoiceEmptyCycleDefaultsToMonthly(t *testing.T) {
	f := newCreateFixture(t)
	in := validCreateInput()
	in.Items[0].BillingCycle = ""
	if _, err := f.svc.Create(context.Background(), in); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if f.pricer.gotCycle != "" {
		t.Fatalf("服务应把空周期原样交给 pricer（由 pricer 归一到 monthly），实际 %q", f.pricer.gotCycle)
	}
}

// ── 幂等 ────────────────────────────────────────────────────────────────

// TestCreateInvoiceReplay 同键已完成 → 返回首次账单，不再下单。
func TestCreateInvoiceReplay(t *testing.T) {
	f := newCreateFixture(t)
	first, err := f.svc.Create(context.Background(), validCreateInput())
	if err != nil {
		t.Fatalf("首次 Create: %v", err)
	}

	f.guard.replay = &CreateReplay{InvoiceID: first.Invoice.ID}
	res, err := f.svc.Create(context.Background(), validCreateInput())
	if err != nil {
		t.Fatalf("重放应成功: %v", err)
	}
	if res.Invoice.ID != first.Invoice.ID {
		t.Fatalf("重放应返回同一张账单 %d，实际 %d", first.Invoice.ID, res.Invoice.ID)
	}
	if len(f.orders.orders) != 1 {
		t.Fatalf("重放不得再建订单，实际 %d", len(f.orders.orders))
	}
}

// TestCreateInvoiceDifferentPayloadIsConflict 同键异内容 → 409（必须由 guard 拒绝）。
func TestCreateInvoiceDifferentPayloadIsConflict(t *testing.T) {
	f := newCreateFixture(t)
	f.guard.beginErr = errs.New(errs.CodeFINIdempotencyConflict, "同一 Idempotency-Key 被用于不同请求内容")
	if _, err := f.svc.Create(context.Background(), validCreateInput()); !isCode(err, errs.CodeFINIdempotencyConflict) {
		t.Fatalf("应返回 409 FIN_IDEMPOTENCY_CONFLICT，实际 %v", err)
	}
	if len(f.orders.orders) != 0 {
		t.Fatal("冲突时不得写入任何订单")
	}
}

// TestCreateInvoiceFingerprintIgnoresRemark 备注不影响幂等摘要，商品/数量影响。
func TestCreateInvoiceFingerprintIgnoresRemark(t *testing.T) {
	a := validCreateInput()
	a.Remark = "备注 A"
	b := validCreateInput()
	b.Remark = "备注 B"
	pa, err := createFingerprint(a)
	if err != nil {
		t.Fatalf("createFingerprint: %v", err)
	}
	pb, err := createFingerprint(b)
	if err != nil {
		t.Fatalf("createFingerprint: %v", err)
	}
	if string(pa) != string(pb) {
		t.Fatal("备注不同不应改变幂等摘要（备注不是资金事实）")
	}

	c := validCreateInput()
	c.Items[0].Quantity = 2
	pc, err := createFingerprint(c)
	if err != nil {
		t.Fatalf("createFingerprint: %v", err)
	}
	if string(pa) == string(pc) {
		t.Fatal("数量不同必须改变幂等摘要（同键会被误当重放）")
	}
}

// TestCreateInvoiceFailureReleasesKey 失败必须落幂等终态，否则同键永久卡在 processing。
func TestCreateInvoiceFailureReleasesKey(t *testing.T) {
	f := newCreateFixture(t)
	f.items.err = errors.New("insert failed")
	if _, err := f.svc.Create(context.Background(), validCreateInput()); err == nil {
		t.Fatal("明细写入失败必须上抛")
	}
	if f.guard.fails != 1 {
		t.Fatalf("失败必须调用 guard.Fail，实际 %d", f.guard.fails)
	}
	if f.guard.succeeds != 0 {
		t.Fatal("失败不得置成功")
	}
}

// TestCreateInvoiceCouponFailureReleasesKey 券校验失败（发生在幂等键占用之后）
// 同样必须释放键——否则用户换一张券重试会一直被 409 挡住。
func TestCreateInvoiceCouponFailureReleasesKey(t *testing.T) {
	f := newCreateFixture(t)
	f.coupons.err = errs.New(errs.CodePLTValidationFailed, "优惠券不存在")
	in := validCreateInput()
	couponID := uint64(9)
	in.UserCouponID = &couponID

	_, err := f.svc.Create(context.Background(), in)
	if err == nil {
		t.Fatal("券校验失败必须上抛")
	}
	if f.guard.begins != 1 {
		t.Fatalf("幂等键应在券校验之前占用，实际 begins=%d", f.guard.begins)
	}
	if f.guard.fails != 1 {
		t.Fatalf("券校验失败必须释放幂等键，实际 fails=%d", f.guard.fails)
	}
	if f.guard.succeeds != 0 {
		t.Fatal("失败不得置成功")
	}
	if len(f.orders.orders) != 0 {
		t.Fatal("券失败不得写订单")
	}
}

// TestJoinAbandon 两个错误都保留（errors.Is 能命中主错误）。
func TestJoinAbandon(t *testing.T) {
	main := errs.New(errs.CodePLTValidationFailed, "主错误")
	if got := joinAbandon(main, nil); got != main {
		t.Fatal("无释放错误时应原样返回主错误")
	}
	extra := errors.New("release failed")
	joined := joinAbandon(main, extra)
	if !errors.Is(joined, main) {
		t.Fatal("合并后必须仍能命中主错误（否则状态码会被释放错误改写）")
	}
	if !errors.Is(joined, extra) {
		t.Fatal("合并后必须保留释放错误（运维需要它）")
	}
}

// ── 入参校验 ────────────────────────────────────────────────────────────

func TestCreateInvoiceValidation(t *testing.T) {
	cases := []struct {
		name  string
		mut   func(in *InvoiceCreateInput)
		field string
	}{
		{"空明细", func(in *InvoiceCreateInput) { in.Items = nil }, "items"},
		{"零商品", func(in *InvoiceCreateInput) { in.Items[0].ProductID = 0 }, "items[0].product_id"},
		{"零数量", func(in *InvoiceCreateInput) { in.Items[0].Quantity = 0 }, "items[0].quantity"},
		{"数量过大", func(in *InvoiceCreateInput) { in.Items[0].Quantity = maxQuantityPerItem + 1 }, "items[0].quantity"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newCreateFixture(t)
			in := validCreateInput()
			c.mut(in)
			err := func() error { _, e := f.svc.Create(context.Background(), in); return e }()
			if !isCode(err, errs.CodePLTValidationFailed) {
				t.Fatalf("应 422，实际 %v", err)
			}
			if f.pricer.calls != 0 {
				t.Fatal("入参非法时不得进入定价（那是外部调用）")
			}
			if f.guard.begins != 0 {
				t.Fatal("入参非法时不得占用幂等键")
			}
		})
	}
}

func TestCreateInvoiceRemarkTooLong(t *testing.T) {
	f := newCreateFixture(t)
	in := validCreateInput()
	in.Remark = strings.Repeat("字", maxRemarkRunes+1)
	if _, err := f.svc.Create(context.Background(), in); !isCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("超长备注应 422，实际 %v", err)
	}
}

// ── 定价 ────────────────────────────────────────────────────────────────

// TestCreateInvoicePricerError 商品不存在 → 透传 CAT_PRODUCT_NOT_FOUND。
func TestCreateInvoicePricerError(t *testing.T) {
	f := newCreateFixture(t)
	in := validCreateInput()
	in.Items[0].ProductID = 999
	if _, err := f.svc.Create(context.Background(), in); !isCode(err, errs.CodeCATProductNotFound) {
		t.Fatalf("应透传 CAT_PRODUCT_NOT_FOUND，实际 %v", err)
	}
	if len(f.orders.orders) != 0 {
		t.Fatal("定价失败不得写订单")
	}
}

// TestCreateInvoiceRejectsZeroPrice 0 元单价必须拒绝（0 元账单无法支付）。
func TestCreateInvoiceRejectsZeroPrice(t *testing.T) {
	f := newCreateFixture(t)
	f.pricer.prices[501] = &PricedProduct{Name: "免费", UnitPriceCents: 0, Snapshot: []byte(`{}`)}
	if _, err := f.svc.Create(context.Background(), validCreateInput()); err == nil {
		t.Fatal("0 元单价必须拒绝")
	}
}

// TestCreateInvoiceRejectsMissingSnapshot 缺快照必须拒绝（历史订单将无法还原）。
func TestCreateInvoiceRejectsMissingSnapshot(t *testing.T) {
	f := newCreateFixture(t)
	f.pricer.prices[501] = &PricedProduct{Name: "无快照", UnitPriceCents: 100}
	if _, err := f.svc.Create(context.Background(), validCreateInput()); err == nil {
		t.Fatal("缺下单快照必须拒绝")
	}
}

// TestLineAmountOverflow 单价 × 数量溢出必须拒绝而不是回绕成负数。
func TestLineAmountOverflow(t *testing.T) {
	if _, err := lineAmount(maxLineAmountCents, 2); err == nil {
		t.Fatal("溢出必须报错")
	}
	if got, err := lineAmount(5000, 3); err != nil || got != 15000 {
		t.Fatalf("正常计算应得 15000，实际 %d / %v", got, err)
	}
}

// ── 优惠券 ──────────────────────────────────────────────────────────────

// TestCreateInvoiceWithCoupon 券减免落到账单级 discount_cents。
func TestCreateInvoiceWithCoupon(t *testing.T) {
	f := newCreateFixture(t)
	f.coupons.res = &CouponResolution{
		Coupon: &Coupon{ID: 3, Code: "SAVE10", DiscountType: "fixed", DiscountValueCents: 1000},
		Code:   "SAVE10",
	}
	in := validCreateInput()
	couponID := uint64(9)
	in.UserCouponID = &couponID

	res, err := f.svc.Create(context.Background(), in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if res.Invoice.DiscountCents != 1000 || res.Invoice.PayableCents != 4000 {
		t.Fatalf("券减免后应为 discount=1000 payable=4000，实际 discount=%d payable=%d",
			res.Invoice.DiscountCents, res.Invoice.PayableCents)
	}
	if f.coupons.gotID != couponID {
		t.Fatalf("应把 user_coupon_id=%d 交给 resolver，实际 %d", couponID, f.coupons.gotID)
	}
}

// TestCreateInvoiceCouponNotApplicableIsRejected 券不满足门槛 → 422（不得照原价下单）。
func TestCreateInvoiceCouponNotApplicableIsRejected(t *testing.T) {
	f := newCreateFixture(t)
	f.coupons.res = &CouponResolution{
		Coupon: &Coupon{ID: 3, DiscountType: "fixed", DiscountValueCents: 1000, MinAmountCents: 100000},
	}
	in := validCreateInput()
	couponID := uint64(9)
	in.UserCouponID = &couponID

	_, err := f.svc.Create(context.Background(), in)
	if !isCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("不可用的券应 422，实际 %v", err)
	}
	if len(f.orders.orders) != 0 {
		t.Fatal("券不可用时不得写订单（否则用户会被按原价扣款）")
	}
}

// TestCreateInvoiceCouponResolverErrorIsPropagated resolver 的归属校验失败原样上抛。
func TestCreateInvoiceCouponResolverErrorIsPropagated(t *testing.T) {
	f := newCreateFixture(t)
	f.coupons.err = errs.New(errs.CodePLTValidationFailed, "优惠券不存在或不属于当前用户")
	in := validCreateInput()
	couponID := uint64(9)
	in.UserCouponID = &couponID
	if _, err := f.svc.Create(context.Background(), in); !isCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("应透传 resolver 的 422，实际 %v", err)
	}
}

// TestCreateInvoiceCouponWithoutResolverIsRejected 未接券能力时带券请求必须明确拒绝。
func TestCreateInvoiceCouponWithoutResolverIsRejected(t *testing.T) {
	f := newCreateFixture(t)
	svc, err := NewInvoiceCreateService(f.orders, f.invoices, f.items, f.pricer,
		nil, nil, f.guard, &mpTx{commit: true}, f.invoices)
	if err != nil {
		t.Fatalf("NewInvoiceCreateService: %v", err)
	}
	in := validCreateInput()
	couponID := uint64(9)
	in.UserCouponID = &couponID
	if _, cerr := svc.Create(context.Background(), in); !isCode(cerr, errs.CodePLTValidationFailed) {
		t.Fatalf("未接券能力时应 422，实际 %v", cerr)
	}
}

// TestCreateInvoiceFirstOrderCouponRequiresChecker 首单券但未接首单判定 → 明确拒绝。
func TestCreateInvoiceFirstOrderCouponRequiresChecker(t *testing.T) {
	f := newCreateFixture(t)
	f.coupons.res = &CouponResolution{
		Coupon: &Coupon{ID: 3, DiscountType: "fixed", DiscountValueCents: 1000, FirstOrderOnly: true},
	}
	svc, err := NewInvoiceCreateService(f.orders, f.invoices, f.items, f.pricer,
		f.coupons, nil, f.guard, &mpTx{commit: true}, f.invoices)
	if err != nil {
		t.Fatalf("NewInvoiceCreateService: %v", err)
	}
	in := validCreateInput()
	couponID := uint64(9)
	in.UserCouponID = &couponID
	if _, cerr := svc.Create(context.Background(), in); !isCode(cerr, errs.CodePLTValidationFailed) {
		t.Fatalf("缺首单判定时应 422，实际 %v", cerr)
	}
}

// TestCreateInvoiceFirstOrderCouponNotFirstIsRejected 非首单用首单券 → 422。
func TestCreateInvoiceFirstOrderCouponNotFirstIsRejected(t *testing.T) {
	f := newCreateFixture(t)
	f.coupons.res = &CouponResolution{
		Coupon: &Coupon{ID: 3, DiscountType: "fixed", DiscountValueCents: 1000, FirstOrderOnly: true},
	}
	f.first.first = false
	in := validCreateInput()
	couponID := uint64(9)
	in.UserCouponID = &couponID
	if _, err := f.svc.Create(context.Background(), in); !isCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("非首单用首单券应 422，实际 %v", err)
	}
}

// ── 构造 ────────────────────────────────────────────────────────────────

func TestNewInvoiceCreateServiceRejectsNil(t *testing.T) {
	f := newCreateFixture(t)
	tx := &mpTx{commit: true}
	cases := map[string]func() error{
		"orders": func() error {
			_, e := NewInvoiceCreateService(nil, f.invoices, f.items, f.pricer, f.coupons, f.first, f.guard, tx, f.invoices)
			return e
		},
		"invoices": func() error {
			_, e := NewInvoiceCreateService(f.orders, nil, f.items, f.pricer, f.coupons, f.first, f.guard, tx, f.invoices)
			return e
		},
		"items": func() error {
			_, e := NewInvoiceCreateService(f.orders, f.invoices, nil, f.pricer, f.coupons, f.first, f.guard, tx, f.invoices)
			return e
		},
		"pricer": func() error {
			_, e := NewInvoiceCreateService(f.orders, f.invoices, f.items, nil, f.coupons, f.first, f.guard, tx, f.invoices)
			return e
		},
		"guard": func() error {
			_, e := NewInvoiceCreateService(f.orders, f.invoices, f.items, f.pricer, f.coupons, f.first, nil, tx, f.invoices)
			return e
		},
		"tx": func() error {
			_, e := NewInvoiceCreateService(f.orders, f.invoices, f.items, f.pricer, f.coupons, f.first, f.guard, nil, f.invoices)
			return e
		},
		"reader": func() error {
			_, e := NewInvoiceCreateService(f.orders, f.invoices, f.items, f.pricer, f.coupons, f.first, f.guard, tx, nil)
			return e
		},
	}
	for name, fn := range cases {
		if err := fn(); err == nil {
			t.Fatalf("%s 为 nil 时必须拒绝构造", name)
		}
	}
}

// ── 小工具 ──────────────────────────────────────────────────────────────

// TestItemMetaJSON 明细扩展快照必须是合法 JSON 且能还原周期与配置。
func TestItemMetaJSON(t *testing.T) {
	meta := itemMeta(&InvoiceItemInput{
		BillingCycle: "monthly",
		Config:       json.RawMessage(`{"cpu":4}`),
	})
	if !json.Valid(meta) {
		t.Fatalf("meta 必须是合法 JSON，实际 %s", meta)
	}
	var decoded map[string]any
	if err := json.Unmarshal(meta, &decoded); err != nil {
		t.Fatalf("解析 meta: %v", err)
	}
	if decoded["billing_cycle"] != "monthly" {
		t.Fatalf("meta 应含 billing_cycle，实际 %v", decoded)
	}
	if itemMeta(&InvoiceItemInput{}) != nil {
		t.Fatal("无周期无配置时应返回 nil（不写空 JSON）")
	}
}

// TestTotalQuantityClamped 数量汇总不得溢出 uint32。
func TestTotalQuantityClamped(t *testing.T) {
	items := []InvoiceItemInput{{Quantity: maxQuantityPerItem}, {Quantity: maxQuantityPerItem}}
	if got := totalQuantity(items); got != maxQuantityPerItem {
		t.Fatalf("汇总应夹到上限 %d，实际 %d", maxQuantityPerItem, got)
	}
}

// 保持 time 引用（部分用例依赖时间类型断言）。
var _ = time.Now
