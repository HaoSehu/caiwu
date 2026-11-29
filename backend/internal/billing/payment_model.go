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
// 见 `db/migrations/000010_billing.up.sql` 的 `ck_payment_gateway`
// （黑名单式：拦住 balance/manual/free，其余取值放行）。
type PaymentChannel string

const (
	// ChannelAlipay 支付宝（真实资金流入）
	ChannelAlipay PaymentChannel = "alipay"
	// ChannelWechat 微信支付（真实资金流入）
	ChannelWechat PaymentChannel = "wechat"
	// ChannelYipay 易支付聚合网关（真实资金流入）。
	//
	// **这是生产实际在用的网关**：旧库 `plugins/gateways/` 下只有
	// `ali_pay` / `yi_pay` / `demo_pay` 三个插件，**没有**微信支付插件；
	// 微信的唯一在线入口是易支付的 `payment_type=wxpay` 通道
	// （见 `yi_pay/config.php` 的 `payment_types`）。
	//
	// 落库口径：`billing_payments.gateway_key='yipay'`，
	// `payment_type` 记具体渠道（`alipay` / `wxpay`，即易支付的 type 参数）。
	ChannelYipay PaymentChannel = "yipay"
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
//
// `yipay` 必须在内：它是本项目生产环境唯一的第三方收款网关（见
// `ChannelYipay` 的注释）。漏掉它会让支付创建、混付、充值、回调入账
// **全部在 `ValidateForInsert` 被拒**，表现为「网关接好了但一笔都发不出去」。
//
// `wechat` 保留在内：Go 侧已有微信 APIv3 回调验签实现
// （`cmd/adapter/payment_gateway_verifier.go`），作为未来直连的能力保留；
// 但 W1-5 范围内**不实现**微信直连下单，生产微信支付走 `yipay` 的 wxpay 通道。
func (c PaymentChannel) IsRealGateway() bool {
	switch c {
	case ChannelAlipay, ChannelWechat, ChannelYipay:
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
	// PaymentType 是网关内部的**支付方式**（易支付的 `alipay` / `wxpay`）。
	//
	// 与 `Channel` 的区别：`Channel` 是网关（`yipay`），`PaymentType` 是同一
	// 网关下具体走微信还是支付宝。两者必须分开——易支付用一个插件承载
	// 两个渠道，只用 Channel 无法表达「经易支付走微信」，客户端选微信
	// 会得到支付宝收银台。
	//
	// **不落库**：`billing_payments.payment_type` 列已被 `Channel` 占用
	// （读回时就是 Channel，见 `adapter.toBillingPayment`）。本字段只在
	// 「下单这一刻」传给网关客户端，回调对账靠 `out_trade_no` 与 `GatewayKey`。
	PaymentType string
	PayURL      string
	PaidAt      *time.Time
	CreatedAt   time.Time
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
	// GetByOutTradeNoForUpdate 在事务内按 `out_trade_no` 行锁读支付单。
	//
	// 回调只能带回下单时交给网关的 `out_trade_no`（与 `payment_no` 同值），
	// 这是「网关回调 → 本地支付单」的唯一反查键。缺它入账链路无法成立。
	GetByOutTradeNoForUpdate(ctx context.Context, outTradeNo string) (*Payment, error)
	// MarkSucceeded 把 pending 支付单推进为 succeeded，并写网关流水号与支付时间。
	//
	// **CAS**：`WHERE id=? AND status='pending'`。0 行表示已被并发推进，
	// 调用方必须当冲突处理；重复回调的幂等由服务层先读状态判断。
	MarkSucceeded(ctx context.Context, id uint64, gatewayTradeNo string, paidAt time.Time) error
}

// PaymentSessionTTL 是支付窗口时长（旧库 `CacheTtl::CHECKOUT_PAYMENT_SESSION_SECONDS = 300`）。
//
// 与旧库保持同一数值：用户在收银台停留超过它，待支付单就该作废。
// 不沿用「网关侧过期」作为唯一依据——网关的过期时间不一定配了，
// 而本地每张 pending 单长期挂着会让「复用 pending」命中一张早已失效的单。
const PaymentSessionTTL = 300 * time.Second

// PaymentExpiryGrace 是批量清理相对支付窗口的**宽限期**。
//
// 用户踩点付款、网关重投延迟都可能让回调晚于支付窗口到达。
// 清理若不留余量，会把「已付款但回调在途」的单作废，而回调随后
// 因状态非 pending 被拒——钱在网关，本地不认账。
//
// 取一个窗口长度（300 秒）作为余量：与支付窗口同量级，既能覆盖
// 常见回调延迟，又不至于让过期单一挂就是几小时。
const PaymentExpiryGrace = 300 * time.Second

// ExpiresAt 返回待支付单的失效时刻（创建时刻 + 支付窗口）。
//
// 只对 pending 有意义：终态单的时间点不再变化。
func (p *Payment) ExpiresAt() time.Time {
	if p == nil {
		return time.Time{}
	}
	return p.CreatedAt.Add(PaymentSessionTTL)
}

// Expired 报告该支付单是否已过支付窗口。
//
// **不判断状态**：调用方必须自己先确认 `Status == PaymentPending`
// ——终态单「过期」没有语义，这里返回 true 只会误导。
func (p *Payment) Expired(now time.Time) bool {
	if p == nil || p.CreatedAt.IsZero() {
		return false
	}
	return !now.Before(p.ExpiresAt())
}
