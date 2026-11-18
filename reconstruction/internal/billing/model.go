package billing

import (
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// CurrencyCNY 是人民币（当前系统唯一支持的币种）。
//
// 用常量而非字面量：币种在金额校验与展示里反复出现，拼错「CNY」/「CNy」
// 会让对账按币种分组时出现两个桶。
const CurrencyCNY = "CNY"

// OrderStatus 是订单状态。
//
// 对应旧库 `OrderStatus`（0/1/4/5）的语义归一。
type OrderStatus string

const (
	// OrderPending 待支付
	OrderPending OrderStatus = "pending"
	// OrderPaid 已支付
	OrderPaid OrderStatus = "paid"
	// OrderCancelled 已取消
	OrderCancelled OrderStatus = "cancelled"
	// OrderRefunded 已退款
	OrderRefunded OrderStatus = "refunded"
)

// Valid 报告状态是否合法。
func (s OrderStatus) Valid() bool {
	switch s {
	case OrderPending, OrderPaid, OrderCancelled, OrderRefunded:
		return true
	}
	return false
}

// InvoiceStatus 是账单状态。
//
// **`partially_paid` 刻意不在此列**：它是 `paid_cents > 0 && paid_cents < payable_cents`
// 的**派生状态**，不落库（SCHEMA-DESIGN §2.2）。派生状态落库会导致
// 「两个字段互相矛盾」的脏数据。
type InvoiceStatus string

const (
	// InvoiceUnpaid 未支付
	InvoiceUnpaid InvoiceStatus = "unpaid"
	// InvoicePaid 已支付
	InvoicePaid InvoiceStatus = "paid"
	// InvoiceCancelled 已取消
	InvoiceCancelled InvoiceStatus = "cancelled"
	// InvoiceRefunded 已退款
	InvoiceRefunded InvoiceStatus = "refunded"
)

// Valid 报告状态是否合法。
func (s InvoiceStatus) Valid() bool {
	switch s {
	case InvoiceUnpaid, InvoicePaid, InvoiceCancelled, InvoiceRefunded:
		return true
	}
	return false
}

// RequiresRefundState 是 `requires_refund` 的处理状态。
//
// 见 `docs/design/p1/BILLING-LIFECYCLE.md`：
// `flag`（requires_refund）是「曾被打标」的审计痕迹，置 1 后**永不自动复位**；
// 当前是否待处理由本状态表达。
type RequiresRefundState string

const (
	// RefundStateNone 从未打标
	RefundStateNone RequiresRefundState = "none"
	// RefundStateFlagged 已打标待处理（**续费阻断用此值**）
	RefundStateFlagged RequiresRefundState = "flagged"
	// RefundStateInProgress 处理中
	RefundStateInProgress RequiresRefundState = "in_progress"
	// RefundStateResolved 已退款
	RefundStateResolved RequiresRefundState = "resolved"
	// RefundStateOffset 已手工冲抵
	RefundStateOffset RequiresRefundState = "offset"
	// RefundStateCleared 已清除（**退款成功后必须清除，否则永久阻断续费**）
	RefundStateCleared RequiresRefundState = "cleared"
)

// Valid 报告状态是否合法。
func (s RequiresRefundState) Valid() bool {
	switch s {
	case RefundStateNone, RefundStateFlagged, RefundStateInProgress,
		RefundStateResolved, RefundStateOffset, RefundStateCleared:
		return true
	}
	return false
}

// BlocksRenewal 报告该状态是否阻断自动续费。
//
// 只有 `flagged` 阻断——`in_progress` 表示人已在处理，不应重复阻断。
func (s RequiresRefundState) BlocksRenewal() bool { return s == RefundStateFlagged }

// Order 是订单的对外视图。
//
// **金额是下单时的快照**（C-BIL-001）。查资金必须查 `Invoice`——
// 订单上的 `PaidCents` 只是方便展示的冗余，不能作为资金事实。
type Order struct {
	ID          uint64
	OrderNo     string
	UserID      uint64
	ProductID   *uint64
	Type        string
	Status      OrderStatus
	Currency    string
	AmountCents int64
	// DiscountCents / MemberDiscountCents 是下单时的优惠快照
	DiscountCents       int64
	MemberDiscountCents int64
	// PaidCents 是**快照**，不是资金真源（见上）
	PaidCents    int64
	RefundCents  int64
	BillingCycle string
	Quantity     uint32
	ServiceID    *uint64
	// ProductSnapshot 是**下单时冻结的商品快照**（JSON）。
	//
	// C-BIL-001：商品改价后历史订单必须能还原当时的价格与配置。
	// 早期适配器固定写 `'{}'`、域模型也没有这个字段，于是校验「快照非空」
	// 之后快照从未落库（审计 BIL-ORDER-1）。现在快照随 Order 一路传到仓储。
	ProductSnapshot []byte
	PaidAt          *time.Time
	RefundedAt      *time.Time
	CancelledAt     *time.Time
	CreatedAt       time.Time
}

// Invoice 是账单的对外视图——**资金域的唯一真源**。
type Invoice struct {
	ID              uint64
	InvoiceNo       string
	UserID          uint64
	OrderID         *uint64
	OriginInvoiceID *uint64
	ProductID       *uint64
	Type            string
	Status          InvoiceStatus
	Currency        string
	BillingCycle    string
	Quantity        uint32
	// AmountCents 是**目录价**；PayableCents 是**应付**（已扣优惠）。
	//
	// 恒等式：PayableCents == AmountCents - DiscountCents - MemberDiscountCents
	AmountCents         int64
	DiscountCents       int64
	MemberDiscountCents int64
	PayableCents        int64
	PaidCents           int64
	RefundCents         int64
	DueAt               *time.Time
	PaidAt              *time.Time
	CancelledAt         *time.Time
	// FulfillmentPending 表示「已付款但开通未完成」（与 requires_refund 正交）
	FulfillmentPending bool
	// RequiresRefund 是**审计痕迹**：曾被打标即为 true，不复位
	RequiresRefund      bool
	RequiresRefundState RequiresRefundState
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// PartiallyPaid 报告账单是否处于「部分支付」。
//
// **派生而非落库**：`0 < paid < payable`。见 InvoiceStatus 的注释。
func (i *Invoice) PartiallyPaid() bool {
	return i.PaidCents > 0 && i.PaidCents < i.PayableCents
}

// OutstandingCents 返回尚欠金额（分）。
//
// 已付超过应付时返回 0（超额支付应通过退款处理，不是负欠款）。
func (i *Invoice) OutstandingCents() (int64, error) {
	if i.PaidCents >= i.PayableCents {
		return 0, nil
	}
	// 不变量：payable = amount - discounts。若不等，说明数据有问题。
	want := i.AmountCents - i.DiscountCents - i.MemberDiscountCents
	if want != i.PayableCents {
		return 0, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 的金额恒等式不成立：amount(%d) - discount(%d) - member(%d) = %d，但 payable = %d",
			i.InvoiceNo, i.AmountCents, i.DiscountCents, i.MemberDiscountCents, want, i.PayableCents)
	}
	return i.PayableCents - i.PaidCents, nil
}

// ErrOrderNotFound 表示订单不存在。
var ErrOrderNotFound = errors.New("billing: 订单不存在")

// ErrInvoiceNotFound 表示账单不存在。
var ErrInvoiceNotFound = errors.New("billing: 账单不存在")

// validateUserID 校验用户 ID（0 无意义，且会被越权利用）。
func validateUserID(userID uint64) error {
	if userID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "userID 不能为 0")
	}
	return nil
}
