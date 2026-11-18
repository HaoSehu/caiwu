// Package contract 定义跨域共享的**纯类型**。
//
// 设计依据：
//   - docs/DOMAIN-MODEL.md §1「platform/contract（纯类型）：DTO / 领域事件 / 枚举」
//   - docs/DOMAIN-MODEL.md §5.1 R3「域只能依赖：标准库、platform、platform/contract」
//
// **硬约束：本包不含任何行为**。没有函数、没有方法（除字符串枚举的 `Valid()`）、
// 没有数据库或网络访问。它只回答「跨域传什么形状的数据」。
//
// 为什么必须这么纯：所有业务域都可以 import 它（域隔离规则允许），
// 一旦它带上行为，各域就会通过它间接耦合，域隔离形同虚设。
package contract

import "time"

// Event 是所有领域事件的公共信封。
//
// 具体事件（如 InvoicePaid）用 Event 包住自己的 payload。
// Outbox 表按这个结构落库（见 SCHEMA-DESIGN 的 platform_outbox）。
type Event struct {
	// ID 是事件唯一标识（幂等去重用）
	ID string
	// Type 是事件类型，格式 `<domain>.<verb>`，如 `invoice.paid`
	Type string
	// AggregateType / AggregateID 定位事件源头，便于按聚合重放
	AggregateType string
	AggregateID   string
	// OccurredAt 是业务发生时刻（不是写入 outbox 的时刻）
	OccurredAt time.Time
	// TraceID 贯穿全链路（与日志、错误响应里的 request_id 同源）
	TraceID string
	// Payload 是事件的 JSON 序列化内容
	Payload []byte
}

// 事件类型常量。
//
// 来源：DOMAIN-MODEL.md §4「领域事件清单」（证据驱动，从旧系统调用点反推）。
// 新增事件必须在此登记，避免各域散落字符串。
const (
	// EventInvoicePaid 账单已付。消费方：履约、通知、推荐奖励、优惠券同步。
	// 证据：app/Events/InvoicePaid.php、InvoicePaidOrchestrator.php:134
	EventInvoicePaid = "invoice.paid"

	// EventPaymentCallback 网关回调。
	EventPaymentCallback = "payment.callback"

	// EventServiceAutoRenew 服务自动续费。
	EventServiceAutoRenew = "service.auto_renew"

	// EventSmsMessageSent 短信受理成功。**不在发送主链路**（只用于异步告警）。
	//
	// 命名统一为两段式 `domain.verb`（DOMAIN-MODEL §4 原文写作 `sms.message.sent`，
	// 三段式会让「按 domain 前缀路由」的实现多一种分支）。语义仍是「短信消息已发送」。
	EventSmsMessageSent = "sms.sent"

	// EventMessageDelivery 消息投递状态变更。
	EventMessageDelivery = "message.delivery"

	// EventApprovalDecided 产品审批决定。
	EventApprovalDecided = "approval.decided"

	// EventProvisionSucceeded 开通成功。
	EventProvisionSucceeded = "provision.succeeded"

	// EventProvisionFailed 开通失败（需人工介入或退款）。
	EventProvisionFailed = "provision.failed"

	// EventRefundCompleted 退款完成。
	EventRefundCompleted = "refund.completed"

	// EventUserDisabled 用户被禁用（触发会话吊销，对应 C-IDN-025）。
	EventUserDisabled = "user.disabled"
)

// AllEventTypes 返回全部已登记的事件类型。
//
// 供测试断言「事件类型不重复、且都符合 `domain.verb` 格式」。
func AllEventTypes() []string {
	return []string{
		EventInvoicePaid,
		EventPaymentCallback,
		EventServiceAutoRenew,
		EventSmsMessageSent,
		EventMessageDelivery,
		EventApprovalDecided,
		EventProvisionSucceeded,
		EventProvisionFailed,
		EventRefundCompleted,
		EventUserDisabled,
	}
}

// 主体类型（与 authz.TypAdmin / TypClient 的取值一致，但本包不 import authz，
// 避免 contract 依赖任何实现包）。
const (
	PrincipalAdmin  = "admin"
	PrincipalClient = "client"
	PrincipalSystem = "system"
)

// InvoicePaidPayload 是 EventInvoicePaid 的载荷。
//
// 金额一律整数最小单位（分），与红线一致。
type InvoicePaidPayload struct {
	InvoiceID   string `json:"invoice_id"`
	UserID      string `json:"user_id"`
	OrderID     string `json:"order_id,omitempty"`
	AmountCents int64  `json:"amount_cents"`
	PaidCents   int64  `json:"paid_cents"`
	InvoiceType string `json:"invoice_type"`
	PaidAtUnix  int64  `json:"paid_at_unix"`
}

// PaymentCallbackPayload 是 EventPaymentCallback 的载荷。
//
// **注意**：只记真实第三方资金流入（红线）。余额支付不进 payments，
// 因此本事件不会由 balance 触发。
type PaymentCallbackPayload struct {
	PaymentID      string `json:"payment_id"`
	InvoiceID      string `json:"invoice_id"`
	GatewayKey     string `json:"gateway_key"`
	GatewayTradeNo string `json:"gateway_trade_no"`
	AmountCents    int64  `json:"amount_cents"`
	SignatureOK    bool   `json:"signature_ok"`
}

// ProvisionFailedPayload 是 EventProvisionFailed 的载荷。
type ProvisionFailedPayload struct {
	ServiceID string `json:"service_id"`
	OrderID   string `json:"order_id,omitempty"`
	InvoiceID string `json:"invoice_id,omitempty"`
	Reason    string `json:"reason"`
	// Retryable 表示是否值得自动重试（不可重试的需人工介入）
	Retryable bool `json:"retryable"`
}

// RefundCompletedPayload 是 EventRefundCompleted 的载荷。
//
// **必须带 EntitlementRevoked**：退款要回收权益（如短信包），
// 否则用户可以「买包 → 退款 → 包还在」套利（DOMAIN-MODEL R-26）。
type RefundCompletedPayload struct {
	RefundID           string `json:"refund_id"`
	InvoiceID          string `json:"invoice_id"`
	UserID             string `json:"user_id"`
	AmountCents        int64  `json:"amount_cents"`
	EntitlementRevoked bool   `json:"entitlement_revoked"`
}
