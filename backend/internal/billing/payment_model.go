package billing

import (
	"context"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// PaymentStatus 是支付状态。
type PaymentStatus string

const (
	// PaymentPending 待支付（网关订单已创建，等待用户付款）
	PaymentPending PaymentStatus = "pending"
	// PaymentSucceeded 支付成功（第三方确认到账）
	PaymentSucceeded PaymentStatus = "succeeded"
	// PaymentFailed 支付失败
	//
	// 库内没有 failed（`ck_payment_status` 只接受 pending/succeeded/cancelled/refunded），
	// 适配器按 `failed ⇔ cancelled` 双向映射。
	PaymentFailed PaymentStatus = "failed"
	// PaymentCancelled 已取消（对外枚举值；库内状态读回时映射为 `PaymentFailed`）
	PaymentCancelled PaymentStatus = "cancelled"
	// PaymentRefunded 已退款
	PaymentRefunded PaymentStatus = "refunded"
)

// Valid 报告状态是否合法。
func (s PaymentStatus) Valid() bool {
	switch s {
	case PaymentPending, PaymentSucceeded, PaymentFailed, PaymentCancelled, PaymentRefunded:
		return true
	}
	return false
}

// PaymentChannel 是支付通道。
//
// **关键不变量（C-BIL-003）**：`payments` 表只记**真实第三方资金流入**。
// `balance` / `free` / `manual` **不得**进 payments——它们由 finance 域的台账记录。
//
// 这条不变量由 DB 的 CHECK 约束与应用层双重保证：
// 见 `db/migrations/000010_billing.up.sql` 的 `ck_payment_channel_real`。
type PaymentChannel string

const (
	// ChannelAlipay 支付宝（真实资金流入）
	ChannelAlipay PaymentChannel = "alipay"
	// ChannelWechat 微信支付（真实资金流入）
	ChannelWechat PaymentChannel = "wechat"
	// ChannelBalance **不是** payments 表的通道——仅用于「混合支付」的业务判断
	ChannelBalance PaymentChannel = "balance"
	// ChannelFree 免费开通（不走 payments）
	ChannelFree PaymentChannel = "free"
	// ChannelManual 手工开服（不走 payments）
	ChannelManual PaymentChannel = "manual"
)

// IsRealGateway 报告该通道是否为**真实第三方资金流入**。
//
// 只有返回 true 的通道才允许写入 `payments` 表（C-BIL-003）。
func (c PaymentChannel) IsRealGateway() bool {
	switch c {
	case ChannelAlipay, ChannelWechat:
		return true
	case ChannelBalance, ChannelFree, ChannelManual:
		return false
	}
	return false
}

// Payment 是支付记录的对外视图——**只表示真实第三方资金流入**。
type Payment struct {
	ID uint64
	// PaymentNo 是对外可检索的支付单号（库内 `payment_no`，唯一键）。
	//
	// spec 的 `Payment.payment_no` 是必填字段：客户端要拿它对账与回查。
	// 早期域模型没有这个字段，适配器只能生成后丢掉，查询端点因此无法
	// 返回它（BIL-PAY-1）。现在随行读回，只读不参与业务判断。
	PaymentNo string
	InvoiceID uint64
	UserID    uint64
	Channel   PaymentChannel
	Status    PaymentStatus
	// AmountCents 是本次支付金额（**整数分**）
	AmountCents int64
	Currency    string
	// GatewayTradeNo 是第三方交易号（用于对账与幂等去重）
	GatewayTradeNo string
	// GatewayKey 是网关配置标识（旧库允许为空）
	GatewayKey string
	PayURL     string
	PaidAt     *time.Time
	CreatedAt  time.Time
}

// ValidateForInsert 校验支付记录是否满足 C-BIL-003。
//
// **必须在写库前调用**：让「余额/免费/手工进 payments」在应用层被拒，
// 而不是等到 DB CHECK 报一个难读的约束错误。
func (p *Payment) ValidateForInsert() error {
	if p == nil {
		return errs.New(errs.CodeBILPaymentAmountOutOfRange, "支付记录不能为 nil")
	}
	if !p.Channel.IsRealGateway() {
		return errs.Newf(errs.CodeBILPaymentGatewayDisabled,
			"通道 %q 不是真实第三方资金流入，不得写入 payments（C-BIL-003）", p.Channel)
	}
	if p.AmountCents <= 0 {
		return errs.New(errs.CodeBILPaymentAmountOutOfRange,
			"支付金额必须大于 0")
	}
	if p.InvoiceID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "支付必须关联账单")
	}
	return nil
}

// PaymentRepository 是支付记录的持久化契约。
type PaymentRepository interface {
	Insert(ctx context.Context, p *Payment) (uint64, error)
	GetByID(ctx context.Context, id uint64) (*Payment, error)
	// ListByInvoice 返回某账单的全部支付记录（可能多笔：混合支付/重试）
	ListByInvoice(ctx context.Context, invoiceID uint64) ([]Payment, error)
	// SumSucceededForInvoice 返回某账单**已成功**支付的累计金额（分）
	SumSucceededForInvoice(ctx context.Context, invoiceID uint64) (int64, error)
	// CancelPending 把仍为 pending 的付款单作废为 cancelled（CAS），返回受影响行数。
	//
	// 用于「预下单失败」：网关单没建成功，我方不能留一条可被回调/重试误用的
	// pending 孤儿行（ADP-MIX-ORPHAN-02）。0 行 = 该单已非 pending（已完成/已取消）。
	CancelPending(ctx context.Context, id uint64) (int64, error)
}
