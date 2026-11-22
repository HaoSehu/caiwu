package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

// ── 优惠计算 ──

// TestDiscountFixed 固定减免。
func TestDiscountFixed(t *testing.T) {
	c := &Coupon{DiscountType: "fixed", DiscountValueCents: 1000}
	d, err := CalculateDiscount(c, 5000, false)
	if err != nil {
		t.Fatal(err)
	}
	if d.DiscountCents != 1000 {
		t.Errorf("减免 = %d，期望 1000", d.DiscountCents)
	}
}

// TestDiscountPercentage 百分比券用**基点**整数运算。
//
// 9000 bp = 九折 = 减免 10%。
func TestDiscountPercentage(t *testing.T) {
	bp := int32(9000)
	c := &Coupon{DiscountType: "percentage", DiscountPercentBp: &bp}

	d, err := CalculateDiscount(c, 10000, false)
	if err != nil {
		t.Fatal(err)
	}
	if d.DiscountCents != 1000 {
		t.Errorf("减免 = %d，期望 1000（10000 的 10%%）", d.DiscountCents)
	}
}

// TestDiscountPercentageNoFloatError 百分比计算不得有浮点误差。
//
// 9999 分 × 10% = 999.9 → 向下取整 999（不是 1000，也不该有 .9 的残留）。
func TestDiscountPercentageNoFloatError(t *testing.T) {
	bp := int32(9000)
	c := &Coupon{DiscountType: "percentage", DiscountPercentBp: &bp}

	d, err := CalculateDiscount(c, 9999, false)
	if err != nil {
		t.Fatal(err)
	}
	// 9999 * 1000 / 10000 = 999（整数除法）
	if d.DiscountCents != 999 {
		t.Errorf("减免 = %d，期望 999（向下取整，无浮点误差）", d.DiscountCents)
	}
}

// TestDiscountPercentageLargeAmountNoOverflow **大额不得溢出**。
//
// amount * 10000 会溢出 int64（2^63 / 10000 ≈ 9.2e14）。
// 实现用分段计算，这里验证超过安全乘数的大额也正确。
func TestDiscountPercentageLargeAmountNoOverflow(t *testing.T) {
	bp := int32(5000) // 五折
	c := &Coupon{DiscountType: "percentage", DiscountPercentBp: &bp}

	// 约 2^53，远超 safeMul=2^49
	amount := int64(1) << 53
	d, err := CalculateDiscount(c, amount, false)
	if err != nil {
		t.Fatal(err)
	}
	// 五折：减免一半
	want := amount / 2
	if d.DiscountCents < want-1 || d.DiscountCents > want {
		t.Errorf("减免 = %d，期望约 %d（大额时不应溢出成负数）", d.DiscountCents, want)
	}
	if d.DiscountCents < 0 {
		t.Fatal("溢出成负数了")
	}
}

// TestDiscountBelowMinAmount 未达门槛返回原因而非错误。
func TestDiscountBelowMinAmount(t *testing.T) {
	c := &Coupon{DiscountType: "fixed", DiscountValueCents: 1000, MinAmountCents: 5000}
	d, err := CalculateDiscount(c, 3000, false)
	if err != nil {
		t.Fatal(err)
	}
	if d.DiscountCents != 0 {
		t.Errorf("未达门槛不应减免，实际 %d", d.DiscountCents)
	}
	if d.Reason == "" {
		t.Error("应说明未命中原因")
	}
}

// TestDiscountFirstOrderOnly 首单券判定。
func TestDiscountFirstOrderOnly(t *testing.T) {
	c := &Coupon{DiscountType: "fixed", DiscountValueCents: 1000, FirstOrderOnly: true}

	d, err := CalculateDiscount(c, 5000, false)
	if err != nil {
		t.Fatal(err)
	}
	if d.DiscountCents != 0 {
		t.Error("非首单不应可用")
	}
	d, err = CalculateDiscount(c, 5000, true)
	if err != nil {
		t.Fatal(err)
	}
	if d.DiscountCents != 1000 {
		t.Errorf("首单应可用，减免 %d", d.DiscountCents)
	}
}

// TestDiscountCappedByMax 封顶生效。
func TestDiscountCappedByMax(t *testing.T) {
	maxDisc := int64(500)
	c := &Coupon{DiscountType: "fixed", DiscountValueCents: 2000, MaxDiscountAmountCents: &maxDisc}

	d, derr := CalculateDiscount(c, 5000, false)
	if derr != nil {
		t.Fatal(derr)
	}
	if d.DiscountCents != 500 {
		t.Errorf("应封顶到 500，实际 %d", d.DiscountCents)
	}
}

// TestDiscountNeverExceedsAmount **减免不得超过原价，且最低应收 1 分**。
//
// 旧实现允许 discount == amountCents，产出 0 元账单；0 元账单无法走任何
// 支付入口，会永久卡在 unpaid（审计 BIL-DISC-2）。因此封顶值是 amount-1。
func TestDiscountNeverExceedsAmount(t *testing.T) {
	c := &Coupon{DiscountType: "fixed", DiscountValueCents: 99999}

	d, derr := CalculateDiscount(c, 1000, false)
	if derr != nil {
		t.Fatal(derr)
	}
	if d.DiscountCents != 999 {
		t.Errorf("减免应被压到 999（原价 1000 - 最低应收 1），实际 %d", d.DiscountCents)
	}
}

// TestDiscountOverrideIsPayAmount **override 券的 value 是「用户实付」**，不是减免额。
//
// 旧系统 CouponNormalizer：`discount = max(amount - value, 0)`。
// 例：99 元套餐用「9.9 元开通」覆盖价券 → 减免 8910 分，用户付 990 分。
func TestDiscountOverrideIsPayAmount(t *testing.T) {
	c := &Coupon{DiscountType: "override", DiscountValueCents: 990}

	d, derr := CalculateDiscount(c, 9900, false)
	if derr != nil {
		t.Fatal(derr)
	}
	if d.DiscountCents != 8910 {
		t.Errorf("覆盖价 990 分时应减免 8910 分（9900-990），实际 %d", d.DiscountCents)
	}
}

// TestDiscountOverrideAboveAmountIsUnusable 覆盖价高于原价时不减免。
func TestDiscountOverrideAboveAmountIsUnusable(t *testing.T) {
	c := &Coupon{DiscountType: "override", DiscountValueCents: 20000}

	d, derr := CalculateDiscount(c, 10000, false)
	if derr != nil {
		t.Fatal(derr)
	}
	if d.DiscountCents != 0 {
		t.Errorf("覆盖价高于原价不应减免，实际 %d", d.DiscountCents)
	}
	if d.Reason == "" {
		t.Error("应给出不可用原因")
	}
}

// TestDiscountRejectsBadPercentBp 非法折扣率必须报错。
func TestDiscountRejectsBadPercentBp(t *testing.T) {
	for _, bp := range []int32{0, -1, 10001} {
		b := bp
		c := &Coupon{DiscountType: "percentage", DiscountPercentBp: &b}
		if _, err := CalculateDiscount(c, 10000, false); err == nil {
			t.Errorf("bp=%d 应报错", bp)
		}
	}
}

// TestDiscountRejectsUnknownType 未知折扣类型报错。
func TestDiscountRejectsUnknownType(t *testing.T) {
	c := &Coupon{DiscountType: "bogus"}
	if _, err := CalculateDiscount(c, 1000, false); err == nil {
		t.Fatal("未知类型应报错")
	}
}

// ── 下单 ──

type memOrderWriter struct {
	items  []*Order
	insErr error
}

func (m *memOrderWriter) Insert(_ context.Context, o *Order) (uint64, error) {
	if m.insErr != nil {
		return 0, m.insErr
	}
	m.items = append(m.items, o)
	return uint64(len(m.items)), nil
}

type memInvoiceWriter struct {
	items  []*Invoice
	insErr error
}

func (m *memInvoiceWriter) Insert(_ context.Context, i *Invoice) (uint64, error) {
	if m.insErr != nil {
		return 0, m.insErr
	}
	m.items = append(m.items, i)
	return uint64(len(m.items)), nil
}

func newPlaceSvc(t *testing.T) (*PlaceOrderService, *memOrderWriter, *memInvoiceWriter) {
	t.Helper()
	ow := &memOrderWriter{}
	iw := &memInvoiceWriter{}
	tx := &simpleTx{onRollback: func() {
		if len(ow.items) > 0 {
			ow.items = ow.items[:len(ow.items)-1]
		}
		if len(iw.items) > 0 {
			iw.items = iw.items[:len(iw.items)-1]
		}
	}}
	s, err := NewPlaceOrderService(ow, iw, tx, func() time.Time {
		return time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, ow, iw
}

// simpleTx 是最简事务替身。
type simpleTx struct {
	onRollback func()
}

func (s *simpleTx) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	if err := fn(ctx); err != nil {
		if s.onRollback != nil {
			s.onRollback()
		}
		return err
	}
	return nil
}

func testPlaceInput() *PlaceOrderInput {
	return &PlaceOrderInput{
		UserID: 508, ProductID: 42,
		ProductSnapshot: []byte(`{"name":"云主机","price_cents":10000}`),
		Type:            "new", BillingCycle: "monthly", Quantity: 1,
		AmountCents: 10000, IsFirstOrder: true,
	}
}

// TestPlaceOrderCreatesBoth 下单同时生成订单与账单。
func TestPlaceOrderCreatesBoth(t *testing.T) {
	s, ow, iw := newPlaceSvc(t)
	res, err := s.Place(context.Background(), testPlaceInput())
	if err != nil {
		t.Fatal(err)
	}
	if len(ow.items) != 1 || len(iw.items) != 1 {
		t.Fatalf("应各生成 1 条，实际 订单=%d 账单=%d", len(ow.items), len(iw.items))
	}
	if res.Order.OrderNo == "" || res.Invoice.InvoiceNo == "" {
		t.Error("单号不能为空")
	}
	if res.Invoice.OrderID == nil || *res.Invoice.OrderID != res.Order.ID {
		t.Error("账单应关联订单")
	}
}

// TestPlaceOrderAmountIdentity **金额恒等式**：payable = amount - discount - member。
func TestPlaceOrderAmountIdentity(t *testing.T) {
	s, _, iw := newPlaceSvc(t)
	in := testPlaceInput()
	in.Coupon = &Coupon{DiscountType: "fixed", DiscountValueCents: 2000}

	if _, err := s.Place(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	inv := iw.items[0]
	want := inv.AmountCents - inv.DiscountCents - inv.MemberDiscountCents
	if inv.PayableCents != want {
		t.Fatalf("应付 %d != amount(%d) - discount(%d) - member(%d) = %d",
			inv.PayableCents, inv.AmountCents, inv.DiscountCents, inv.MemberDiscountCents, want)
	}
	if inv.PayableCents != 8000 {
		t.Errorf("应付 = %d，期望 8000", inv.PayableCents)
	}
}

// TestPlaceOrderRollsBackOnInvoiceFailure 账单写失败时订单必须回滚。
//
// 这是「同事务」的实质：不能留下「有订单没账单」的半成品。
func TestPlaceOrderRollsBackOnInvoiceFailure(t *testing.T) {
	ow := &memOrderWriter{}
	iw := &memInvoiceWriter{insErr: errors.New("账单表写入失败")}
	tx := &simpleTx{onRollback: func() {
		if len(ow.items) > 0 {
			ow.items = ow.items[:len(ow.items)-1]
		}
	}}
	s, err := NewPlaceOrderService(ow, iw, tx, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, perr := s.Place(context.Background(), testPlaceInput()); perr == nil {
		t.Fatal("账单写失败应返回错误")
	}
	if len(ow.items) != 0 {
		t.Fatalf("订单应回滚，实际残留 %d 条", len(ow.items))
	}
}

// TestPlaceOrderRequiresSnapshot 必须冻结商品快照。
func TestPlaceOrderRequiresSnapshot(t *testing.T) {
	s, _, _ := newPlaceSvc(t)
	in := testPlaceInput()
	in.ProductSnapshot = nil
	if _, err := s.Place(context.Background(), in); err == nil {
		t.Fatal("缺快照应报错（商品改价后历史订单将无法还原）")
	}
}

// TestPlaceOrderValidation 入参校验。
func TestPlaceOrderValidation(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*PlaceOrderInput)
	}{
		{"userID 为 0", func(in *PlaceOrderInput) { in.UserID = 0 }},
		{"金额为 0", func(in *PlaceOrderInput) { in.AmountCents = 0 }},
		{"金额为负", func(in *PlaceOrderInput) { in.AmountCents = -1 }},
		{"空类型", func(in *PlaceOrderInput) { in.Type = "" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := newPlaceSvc(t)
			in := testPlaceInput()
			c.mod(in)
			if _, err := s.Place(context.Background(), in); err == nil {
				t.Error("应报错")
			}
		})
	}
}

// TestNewPlaceOrderServiceRejectsNil 依赖不得为 nil（特别是 tx）。
func TestNewPlaceOrderServiceRejectsNil(t *testing.T) {
	ow := &memOrderWriter{}
	iw := &memInvoiceWriter{}
	tx := &simpleTx{}
	if _, err := NewPlaceOrderService(nil, iw, tx, nil); err == nil {
		t.Error("nil orders 应报错")
	}
	if _, err := NewPlaceOrderService(ow, nil, tx, nil); err == nil {
		t.Error("nil invoices 应报错")
	}
	if _, err := NewPlaceOrderService(ow, iw, nil, nil); err == nil {
		t.Error("nil tx 应报错（订单与账单必须同事务）")
	}
}

// TestOrderNoUnique 单号不重复。
func TestOrderNoUnique(t *testing.T) {
	seen := map[string]bool{}
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	for i := uint64(0); i < 500; i++ {
		no := newOrderNo(now, 508+i)
		if seen[no] {
			t.Fatalf("单号重复: %s", no)
		}
		seen[no] = true
	}
}

// TestOrderNoFormat 单号格式：前缀 + 14 位时间 + 8 位十六进制。
//
// 8 位（32 bit）而非 6 位：6 位只有 1677 万空间，按生日问题约 5800 单
// 就有 50% 碰撞概率；财务系统一天几千单，必须留足余量。
func TestOrderNoFormat(t *testing.T) {
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	no := newOrderNo(now, 508)
	if len(no) != 2+14+8 {
		t.Errorf("长度 = %d，期望 %d（%q）", len(no), 2+14+8, no)
	}
	if no[:2] != "OD" {
		t.Errorf("前缀 = %q，期望 OD", no[:2])
	}
}

// TestInvoiceTypeMapping 订单类型到账单类型的映射。
func TestInvoiceTypeMapping(t *testing.T) {
	cases := map[string]string{
		"new":       "new",
		"renew":     "renew",
		"upgrade":   "upgrade",
		"downgrade": "upgrade", // 降级也走 upgrade 账单
	}
	for in, want := range cases {
		if got := invoiceTypeForOrder(in); got != want {
			t.Errorf("%q → %q，期望 %q", in, got, want)
		}
	}
}

// TestPlaceOrderRejectsInapplicableCoupon 券不适用必须拒绝下单，不静默按原价。
//
// 未达门槛的券曾静默按原价生成账单（SVC-MONEY-01）。与 invoice_create 同口径。
func TestPlaceOrderRejectsInapplicableCoupon(t *testing.T) {
	s, ow, _ := newPlaceSvc(t)
	in := testPlaceInput()
	in.AmountCents = 9900
	in.Coupon = &Coupon{DiscountType: "fixed", DiscountValueCents: 500, MinAmountCents: 10000}
	if _, err := s.Place(context.Background(), in); err == nil {
		t.Fatal("未达门槛的券必须拒绝下单")
	}
	if len(ow.items) != 0 {
		t.Fatalf("券不适用时不得生成订单，实际 %d 条", len(ow.items))
	}
}
