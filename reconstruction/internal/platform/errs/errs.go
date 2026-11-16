// Package errs 实现统一错误模型。
//
// 设计依据：reconstruction/docs/API-DESIGN.md §1.3 / §1.4
//
//   - 对外一律 RFC 9457 `application/problem+json`
//   - 业务错误码格式 `DOMAIN_REASON`（如 FIN_INSUFFICIENT_BALANCE）
//   - 每个码唯一映射一个 HTTP 状态码
//   - 错误码表集中维护，禁止散落字符串（由 TestCodeTable_NoDuplicates 强制）
//
// 禁止：手写错误 JSON。所有错误响应必须经 WriteProblem 输出。
package errs

import (
	"errors"
	"fmt"
	"net/http"
)

// Code 是业务错误码，格式 `DOMAIN_REASON`。
type Code string

// 域前缀。新增域必须先在此登记，否则 linters 与测试会拒绝。
const (
	DomainFIN Code = "FIN" // finance
	DomainBIL Code = "BIL" // billing
	DomainCAT Code = "CAT" // catalog
	DomainPRV Code = "PRV" // provisioning
	DomainUPS Code = "UPS" // upstream
	DomainIDN Code = "IDN" // identity
	DomainNTF Code = "NTF" // notification
	DomainTKT Code = "TKT" // ticket
	DomainCNT Code = "CNT" // content
	DomainSVC Code = "SVC" // serviceconsole
	DomainPLG Code = "PLG" // plugin
	DomainSMS Code = "SMS" // sms
	DomainMKT Code = "MKT" // marketing
	DomainREF Code = "REF" // referral
	DomainOPS Code = "OPS" // admin-ops
	DomainAUT Code = "AUT" // automation
	DomainPLT Code = "PLT" // platform
)

// 错误码定义。每个码唯一映射一个 HTTP 状态码。
//
// 命名约定：`<DOMAIN>_<REASON>`，全大写下划线分隔。
// 新增码必须同时在此定义并在 init 中登记 Status。
const (
	// ── finance ──
	CodeFINInsufficientBalance Code = "FIN_INSUFFICIENT_BALANCE"
	CodeFINLotInsufficient     Code = "FIN_LOT_INSUFFICIENT"
	CodeFINConcurrentModified  Code = "FIN_CONCURRENT_MODIFIED"
	CodeFINIdempotencyConflict Code = "FIN_IDEMPOTENCY_CONFLICT"
	CodeFINAckPending          Code = "FIN_ACK_PENDING"
	CodeFINAmountInvalid       Code = "FIN_AMOUNT_INVALID"

	// ── billing ──
	CodeBILInvoiceStatusInvalid     Code = "BIL_INVOICE_STATUS_INVALID"
	CodeBILOrderStatusInvalid       Code = "BIL_ORDER_STATUS_INVALID"
	CodeBILPaymentGatewayDisabled   Code = "BIL_PAYMENT_GATEWAY_DISABLED"
	CodeBILPaymentAmountOutOfRange  Code = "BIL_PAYMENT_AMOUNT_OUT_OF_RANGE"
	CodeBILPaymentAlreadySucceeded  Code = "BIL_PAYMENT_ALREADY_SUCCEEDED"
	CodeBILRefundRequiresEntitlement Code = "BIL_REFUND_REQUIRES_ENTITLEMENT"

	// ── identity ──
	CodeIDNUnauthenticated  Code = "IDN_UNAUTHENTICATED"
	CodeIDNForbidden        Code = "IDN_FORBIDDEN"
	CodeIDNAccountDisabled  Code = "IDN_ACCOUNT_DISABLED"
	CodeIDNSignatureInvalid Code = "IDN_SIGNATURE_INVALID"
	CodeIDNTokenExpired     Code = "IDN_TOKEN_EXPIRED" //nolint:gosec // G101 误报：错误码常量，非凭据

	// ── sms ──
	CodeSMSChannelUnavailable   Code = "SMS_CHANNEL_UNAVAILABLE"
	CodeSMSSignatureNotApproved Code = "SMS_SIGNATURE_NOT_APPROVED"
	CodeSMSQuotaInsufficient    Code = "SMS_QUOTA_INSUFFICIENT"

	// ── platform ──
	CodePLTRateLimited           Code = "PLT_RATE_LIMITED"
	CodePLTIdempotencyKeyInvalid Code = "PLT_IDEMPOTENCY_KEY_INVALID"
	CodePLTValidationFailed      Code = "PLT_VALIDATION_FAILED"
	CodePLTInternal              Code = "PLT_INTERNAL"
	CodePLTNotFound            Code = "PLT_NOT_FOUND"
	CodePLTMethodNotAllowed    Code = "PLT_METHOD_NOT_ALLOWED"
)

// codeStatus 是错误码 → HTTP 状态码的唯一映射。
// 未登记的码在 Problem() 中按 500 处理，并由测试拒绝。
var codeStatus = map[Code]int{
	CodeFINInsufficientBalance: http.StatusConflict,
	CodeFINLotInsufficient:     http.StatusConflict,
	CodeFINConcurrentModified:  http.StatusConflict,
	CodeFINIdempotencyConflict: http.StatusConflict,
	CodeFINAckPending:          http.StatusConflict,
	CodeFINAmountInvalid:       http.StatusUnprocessableEntity,

	CodeBILInvoiceStatusInvalid:      http.StatusConflict,
	CodeBILOrderStatusInvalid:        http.StatusConflict,
	CodeBILPaymentGatewayDisabled:    http.StatusConflict,
	CodeBILPaymentAmountOutOfRange:   http.StatusUnprocessableEntity,
	CodeBILPaymentAlreadySucceeded:   http.StatusConflict,
	CodeBILRefundRequiresEntitlement: http.StatusConflict,

	CodeIDNUnauthenticated:  http.StatusUnauthorized,
	CodeIDNForbidden:        http.StatusForbidden,
	CodeIDNAccountDisabled:  http.StatusForbidden,
	CodeIDNSignatureInvalid: http.StatusUnauthorized,
	CodeIDNTokenExpired:     http.StatusUnauthorized,

	CodeSMSChannelUnavailable:   http.StatusUnprocessableEntity,
	CodeSMSSignatureNotApproved: http.StatusConflict,
	CodeSMSQuotaInsufficient:    http.StatusConflict,

	CodePLTRateLimited:            http.StatusTooManyRequests,
	CodePLTIdempotencyKeyInvalid:  http.StatusUnprocessableEntity,
	CodePLTValidationFailed:       http.StatusUnprocessableEntity,
	CodePLTInternal:               http.StatusInternalServerError,
	CodePLTNotFound:            http.StatusNotFound,
	CodePLTMethodNotAllowed:    http.StatusMethodNotAllowed,
}

// codeTitle 是人类可读标题（简体中文）。缺省时用 Code 本身。
var codeTitle = map[Code]string{
	CodeFINInsufficientBalance: "余额不足",
	CodeFINLotInsufficient:     "资金批次不足",
	CodeFINConcurrentModified:  "账户余额已被并发修改",
	CodeFINIdempotencyConflict: "重复请求内容不一致",
	CodeFINAckPending:          "资金已提交但终态未确认，需人工核对",
	CodeFINAmountInvalid:       "金额不合法",

	CodeBILInvoiceStatusInvalid:      "账单状态不允许该操作",
	CodeBILOrderStatusInvalid:        "订单状态不允许该操作",
	CodeBILPaymentGatewayDisabled:    "支付渠道未启用",
	CodeBILPaymentAmountOutOfRange:   "支付金额超出允许范围",
	CodeBILPaymentAlreadySucceeded:   "该付款已成功，不可重复支付",
	CodeBILRefundRequiresEntitlement: "退款需先处理已开通权益",

	CodeIDNUnauthenticated:  "未认证",
	CodeIDNForbidden:        "无操作权限",
	CodeIDNAccountDisabled:  "账号已被禁用",
	CodeIDNSignatureInvalid: "签名验证失败",
	CodeIDNTokenExpired:     "登录已过期",

	CodeSMSChannelUnavailable:   "无可用短信通道",
	CodeSMSSignatureNotApproved: "短信签名未通过审核",
	CodeSMSQuotaInsufficient:    "短信额度不足",

	CodePLTRateLimited:           "请求过于频繁",
	CodePLTIdempotencyKeyInvalid: "幂等键缺失或格式非法",
	CodePLTValidationFailed:      "参数校验失败",
	CodePLTInternal:              "内部错误",
	CodePLTNotFound:            "资源不存在",
	CodePLTMethodNotAllowed:    "该资源不支持此 HTTP 方法",
}

// FieldError 是字段级校验错误，仅 422 响应携带。
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Problem 是 RFC 9457 错误载荷。
//
// 序列化后即 `application/problem+json` 的 body。
type Problem struct {
	Type      string       `json:"type"`
	Title     string       `json:"title"`
	Status    int          `json:"status"`
	Detail    string       `json:"detail,omitempty"`
	Instance  string       `json:"instance,omitempty"`
	Code      Code         `json:"code"`
	RequestID string       `json:"request_id"`
	Errors    []FieldError `json:"errors,omitempty"`
}

// ProblemTypeBase 是 problem type URI 的前缀。
// 每个错误码对应 `<base>/<lowercased-code-with-dashes>`。
const ProblemTypeBase = "https://api.caiwu.example/problems"

// Status 返回错误码对应的 HTTP 状态码。
// 未登记的码返回 500（并由测试拒绝）。
func Status(c Code) int {
	if s, ok := codeStatus[c]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// Title 返回错误码的人类可读标题。
func Title(c Code) string {
	if t, ok := codeTitle[c]; ok {
		return t
	}
	return string(c)
}

// Error 是带业务错误码的错误类型。
//
// 所有业务错误都应构造为 *Error 或使用 Wrap，以便 WriteProblem 提取状态码。
type Error struct {
	Code    Code
	Detail  string        // 面向用户的具体说明（可含业务数据，但不得含 PII）
	Fields  []FieldError  // 仅 422
	cause   error         // 内部原因，不对外暴露
}

// New 构造一个业务错误。
func New(code Code, detail string) *Error {
	return &Error{Code: code, Detail: detail}
}

// Newf 构造一个带格式化说明的业务错误。
func Newf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// WithFields 附加字段级错误（用于 422）。
func (e *Error) WithFields(fs ...FieldError) *Error {
	e.Fields = append(e.Fields, fs...)
	return e
}

// WithCause 记录内部原因（不对外暴露，只进日志）。
func (e *Error) WithCause(err error) *Error {
	e.cause = err
	return e
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return string(e.Code) + ": " + e.Detail
	}
	return string(e.Code)
}

// Unwrap 支持 errors.Is / errors.As 链。
func (e *Error) Unwrap() error { return e.cause }

// Cause 返回内部原因（供日志使用，不得写入响应）。
func (e *Error) Cause() error { return e.cause }

// As 从错误链中提取 *Error。非业务错误返回 nil。
func As(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// From 把任意错误转换为 *Error。
// 非业务错误一律归一为 PLT_INTERNAL，且不暴露原始 message。
func From(err error) *Error {
	if e := As(err); e != nil {
		return e
	}
	return &Error{Code: CodePLTInternal, cause: err}
}
