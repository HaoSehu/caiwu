package billing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Coupon 是优惠券模板的**计算所需字段**（不含发放/使用记录）。
//
// 金额字段：`DiscountValueCents` 与 `DiscountPercentBp` **互斥**——
// `discount_type='fixed'` 用前者表示「减免额（分）」；
// `discount_type='override'` 用前者表示「**用户实付价**（分）」；
// `'percentage'` 用后者（基点，9000 = 90%）。
type Coupon struct {
	ID                 uint64
	Code               string
	DiscountType       string // fixed / percentage / override
	DiscountValueCents int64
	DiscountPercentBp  *int32
	// MinAmountCents 是使用门槛（应付达到此值才可用）
	MinAmountCents int64
	// MaxDiscountAmountCents 是减免上限（percentage 时封顶，可为 nil）
	MaxDiscountAmountCents *int64
	// FirstOrderOnly 仅限首单
	FirstOrderOnly bool
}

// DiscountResult 是优惠计算结果。
type DiscountResult struct {
	// DiscountCents 实际减免（分），恒 >= 0 且 <= 原价
	DiscountCents int64
	// Reason 在未命中时说明原因（便于前端提示与排查）
	Reason string
}

// CalculateDiscount 计算优惠券能减免多少。
//
// **所有算术在整数域**：百分比用基点（bp）整数运算，
// 不使用 float。舍入用「向下取整」——宁可少减一分，也不要因浮点误差多减。
//
// # 三种券的语义（与旧系统 CouponNormalizer 对齐）
//
//   - `fixed`：`DiscountValueCents` 是**减免额**（直接减）。
//   - `override`：`DiscountValueCents` 是**用户实付价**（覆盖价）。
//     减免 = max(原价 − 覆盖价, 0)。
//     「9.9 元开通 99 元套餐」这类券必须按覆盖价理解；
//     若把它当减免额，用户要付 89.1 元（审计 BIL-DISC-1）。
//   - `percentage`：按 `DiscountPercentBp` 折算。
//
// # 最低应收 0.01
//
// 减免必须被压到 `amount - 1`（分）：**不允许产生 0 元账单**。
// 0 元账单无法走任何支付入口（PayWithBalance / CreatePayment 都拒绝
// 「尚欠为 0」），账单会永久卡在 unpaid 且无法开通（审计 BIL-DISC-2）。
// 这与旧系统 `min(discount, max(amount - 0.01, 0))` 同口径。
//
// 返回的错误只用于**参数非法**；「不满足条件」用 Reason 表达（不是错误），
// 因为「券不可用」是正常业务结果，不是异常。
func CalculateDiscount(c *Coupon, amountCents int64, isFirstOrder bool) (*DiscountResult, error) {
	if c == nil {
		return nil, errors.New("billing: 优惠券不能为 nil")
	}
	if amountCents < 0 {
		return nil, errs.New(errs.CodeBILPaymentAmountOutOfRange, "金额不能为负")
	}

	// 门槛检查
	if amountCents < c.MinAmountCents {
		return &DiscountResult{
			Reason: fmt.Sprintf("订单金额 %d 分未达到使用门槛 %d 分", amountCents, c.MinAmountCents),
		}, nil
	}
	// 首单限制
	if c.FirstOrderOnly && !isFirstOrder {
		return &DiscountResult{Reason: "该券仅限首单使用"}, nil
	}

	var discount int64
	switch c.DiscountType {
	case "fixed":
		discount = c.DiscountValueCents
	case "override":
		// DiscountValueCents 是**覆盖价（用户实付）**，不是减免额。
		// 减免 = 原价 − 覆盖价。覆盖价高于原价时不减免（负数归零由下方兜住）。
		discount = amountCents - c.DiscountValueCents
		if discount < 0 {
			return &DiscountResult{
				Reason: fmt.Sprintf("覆盖价 %d 分高于订单金额 %d 分，该券不适用",
					c.DiscountValueCents, amountCents),
			}, nil
		}
	case "percentage":
		if c.DiscountPercentBp == nil {
			return nil, errs.New(errs.CodeBILInvoiceStatusInvalid,
				"百分比券缺少折扣率")
		}
		bp := int64(*c.DiscountPercentBp)
		if bp <= 0 || bp > 10000 {
			return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"百分比券的折扣率 %d bp 超出 (0, 10000] 范围", bp)
		}
		// 减免 = 原价 × (10000 - bp) / 10000
		// 例：bp=9000（九折）→ 减免 10%
		//
		// **先乘后除**，并检查溢出：amount 最大约 2^53，
		// 乘以 10000 后约 2^66，会溢出 int64。
		// 因此改用「先算减免比例再相乘」的等价形式，或对大额做分段。
		offBp := 10000 - bp
		// discount = amount * offBp / 10000
		// 为避免溢出，先除 10000 再乘（损失精度但不会溢出），
		// 或者用 128 位模拟。这里选择：若 amount 较小直接乘，否则分段。
		const safeMul = int64(1) << 49 // amount * 10000 不溢出的上界
		if amountCents <= safeMul {
			discount = amountCents * offBp / 10000
		} else {
			// 大额：先算 quotient 与 remainder，避免中间结果溢出
			q := amountCents / 10000
			r := amountCents % 10000
			discount = q*offBp + r*offBp/10000
		}
	default:
		return nil, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"未知的折扣类型 %q", c.DiscountType)
	}

	// 封顶
	if c.MaxDiscountAmountCents != nil && discount > *c.MaxDiscountAmountCents {
		discount = *c.MaxDiscountAmountCents
	}
	// **最低应收 1 分**：减免不得超过 amount - 1，否则产出 0 元账单。
	// 0 元账单会被所有支付入口拒绝（尚欠为 0），永久卡在 unpaid 且无法开通。
	// amount == 0 时没有可减免空间，直接归零（0 元订单本身由下单校验拦截）。
	maxDiscount := amountCents - 1
	if maxDiscount < 0 {
		maxDiscount = 0
	}
	if discount > maxDiscount {
		discount = maxDiscount
	}
	if discount < 0 {
		discount = 0
	}
	return &DiscountResult{DiscountCents: discount}, nil
}

// PlaceOrderInput 是下单入参。
type PlaceOrderInput struct {
	UserID uint64
	// ProductID 是商品 ID（catalog 域，本域只记 ID）
	ProductID uint64
	// ProductSnapshot 是下单时的商品快照（JSON）
	//
	// **必须在下单时冻结**：商品改价后，历史订单仍要能显示当时的价格与配置。
	ProductSnapshot []byte
	Type            string // new / renew / upgrade / downgrade
	BillingCycle    string
	Quantity        uint32
	// AmountCents 是**下单时的应收金额**（由调用方按商品定价算出）
	AmountCents int64
	// Coupon 是可选的优惠券（已校验归属与可用性）
	Coupon *Coupon
	// IsFirstOrder 用于首单券判定
	IsFirstOrder bool
	// Currency 默认为 CNY
	Currency string
}

// PlaceOrderResult 是下单结果。
type PlaceOrderResult struct {
	Order   *Order
	Invoice *Invoice
	// Discount 是优惠计算结果（含未命中原因）
	Discount *DiscountResult
}

// OrderWriter 是订单写入契约（与只读的 OrderRepository 分开）。
type OrderWriter interface {
	// Insert 写入订单，返回新 ID。
	//
	// **必须与账单写入在同一事务**（见 PlaceOrderService 的注释）。
	Insert(ctx context.Context, o *Order) (uint64, error)
}

// InvoiceWriter 是账单写入契约。
type InvoiceWriter interface {
	Insert(ctx context.Context, i *Invoice) (uint64, error)
}

// TxRunner 在事务内执行 fn（由 cmd/ 注入）。
type TxRunner interface {
	RunInTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// PlaceOrderService 是下单用例：**订单与账单在同一事务内生成**。
//
// 为什么必须同事务（DOMAIN-MODEL §2.2）：
//   - 订单是购买契约，账单是结算凭证。只写订单不写账单 → 用户下了单却无法付款
//   - 只写账单不写订单 → 出现无法追溯到「买的是什么」的孤立账单
type PlaceOrderService struct {
	orders   OrderWriter
	invoices InvoiceWriter
	tx       TxRunner
	clock    func() time.Time
}

// NewPlaceOrderService 构造服务。
//
// tx **不得为 nil**：没有事务就无法保证订单与账单原子生成。
func NewPlaceOrderService(orders OrderWriter, invoices InvoiceWriter, tx TxRunner, clock func() time.Time) (*PlaceOrderService, error) {
	if orders == nil {
		return nil, errors.New("billing: OrderWriter 不能为 nil")
	}
	if invoices == nil {
		return nil, errors.New("billing: InvoiceWriter 不能为 nil")
	}
	if tx == nil {
		return nil, errors.New("billing: TxRunner 不能为 nil（订单与账单必须同事务）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &PlaceOrderService{orders: orders, invoices: invoices, tx: tx, clock: clock}, nil
}

// Place 下单：生成订单 + 账单。
//
// **金额恒等式**（必须在生成时保证，而不是事后校验）：
//
//	invoice.payable_cents = invoice.amount_cents - discount_cents - member_discount_cents
func (s *PlaceOrderService) Place(ctx context.Context, in *PlaceOrderInput) (*PlaceOrderResult, error) {
	if in == nil {
		return nil, errors.New("billing: 下单入参不能为 nil")
	}
	if in.UserID == 0 {
		return nil, errs.New(errs.CodeBILOrderStatusInvalid, "userID 不能为 0")
	}
	if in.AmountCents <= 0 {
		return nil, errs.New(errs.CodeBILPaymentAmountOutOfRange, "订单金额必须大于 0")
	}
	if len(in.ProductSnapshot) == 0 {
		return nil, errs.New(errs.CodeBILOrderStatusInvalid,
			"必须冻结商品快照（否则商品改价后历史订单无法还原）")
	}
	if in.Type == "" {
		return nil, errs.New(errs.CodeBILOrderStatusInvalid, "订单类型不能为空")
	}

	currency := in.Currency
	if currency == "" {
		currency = CurrencyCNY
	}

	// 优惠计算（在事务外算，纯函数无副作用）
	var disc *DiscountResult
	var discountCents int64
	if in.Coupon != nil {
		d, derr := CalculateDiscount(in.Coupon, in.AmountCents, in.IsFirstOrder)
		if derr != nil {
			return nil, derr
		}
		// 券不适用（不满足门槛/首单/覆盖价高于原价）必须拒绝，不静默按原价：
		// 与 invoice_create.go 的下单路径同口径，避免「用户以为用了券却全价付款」。
		if d.DiscountCents <= 0 {
			reason := d.Reason
			if reason == "" {
				reason = "该券对本次订单不适用"
			}
			return nil, errs.Newf(errs.CodePLTValidationFailed, "优惠券不可用：%s", reason).
				WithFields(errs.FieldError{Field: "user_coupon_id", Message: reason})
		}
		disc = d
		discountCents = d.DiscountCents
	} else {
		disc = &DiscountResult{Reason: "未使用优惠券"}
	}

	payable := in.AmountCents - discountCents
	if payable <= 0 {
		// CalculateDiscount 已保证至少留 1 分应收（最低应收 0.01）；
		// 走到这里说明优惠计算被绕过或实现有缺陷。
		// 不能放行 0 元账单：它没有任何支付入口能推进（BIL-DISC-2）。
		return nil, errs.New(errs.CodePLTInternal,
			"优惠后应付为 %d 分（必须至少 1 分），拒绝生成 0 元账单")
	}

	now := s.clock()
	order := &Order{
		OrderNo:   newOrderNo(now, in.UserID),
		UserID:    in.UserID,
		ProductID: &in.ProductID,
		Type:      in.Type,
		Status:    OrderPending,
		Currency:  currency,
		// **快照随订单落库**：校验非空却丢掉它，等于商品改价后
		// 历史订单无从还原（BIL-ORDER-1）。这里拷一份，避免调用方
		// 复用同一个切片再修改。
		ProductSnapshot: append([]byte(nil), in.ProductSnapshot...),
		AmountCents:     in.AmountCents,
		DiscountCents:   discountCents,
		BillingCycle:    in.BillingCycle,
		Quantity:        in.Quantity,
		CreatedAt:       now,
	}
	invoice := &Invoice{
		InvoiceNo:           newInvoiceNo(now, in.UserID),
		UserID:              in.UserID,
		ProductID:           &in.ProductID,
		Type:                invoiceTypeForOrder(in.Type),
		Status:              InvoiceUnpaid,
		Currency:            currency,
		BillingCycle:        in.BillingCycle,
		Quantity:            in.Quantity,
		AmountCents:         in.AmountCents,
		DiscountCents:       discountCents,
		PayableCents:        payable,
		RequiresRefundState: RefundStateNone,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	var result *PlaceOrderResult
	err := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
		orderID, oerr := s.orders.Insert(txCtx, order)
		if oerr != nil {
			return fmt.Errorf("billing: 写入订单失败: %w", oerr)
		}
		order.ID = orderID

		invoice.OrderID = &orderID
		invoiceID, ierr := s.invoices.Insert(txCtx, invoice)
		if ierr != nil {
			return fmt.Errorf("billing: 写入账单失败: %w", ierr)
		}
		invoice.ID = invoiceID

		result = &PlaceOrderResult{Order: order, Invoice: invoice, Discount: disc}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// invoiceTypeForOrder 把订单类型映射为账单类型。
//
// 两者语义不同：订单说「买了什么动作」，账单说「记什么账」。
// 当前一一对应；将来若有「一次下单产生多张账单（首付+补差）」再扩展。
func invoiceTypeForOrder(orderType string) string {
	switch orderType {
	case "new":
		return "new"
	case "renew":
		return "renew"
	case "upgrade", "downgrade":
		return "upgrade"
	default:
		return orderType
	}
}
