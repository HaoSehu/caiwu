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
	CodeFINAccountNotFound     Code = "FIN_ACCOUNT_NOT_FOUND"
	// CodeFINBalanceOverflow 余额数据异常（加减后溢出 int64）。
	//
	// 与 FIN_AMOUNT_INVALID 区分：后者是**调用方入参错**（4xx，可重试/纠正），
	// 前者是**账上余额已不合理**（数据损坏征兆，需人工核查）。
	// 混用会让客户端把「数据坏了」当成「参数填错」而无脑重试。
	CodeFINBalanceOverflow Code = "FIN_BALANCE_OVERFLOW"

	// ── billing ──
	CodeBILInvoiceNotFound           Code = "BIL_INVOICE_NOT_FOUND"
	CodeBILInvoiceStatusInvalid      Code = "BIL_INVOICE_STATUS_INVALID"
	CodeBILOrderStatusInvalid        Code = "BIL_ORDER_STATUS_INVALID"
	CodeBILPaymentGatewayDisabled    Code = "BIL_PAYMENT_GATEWAY_DISABLED"
	CodeBILPaymentAmountOutOfRange   Code = "BIL_PAYMENT_AMOUNT_OUT_OF_RANGE"
	CodeBILPaymentAlreadySucceeded   Code = "BIL_PAYMENT_ALREADY_SUCCEEDED"
	CodeBILRefundRequiresEntitlement Code = "BIL_REFUND_REQUIRES_ENTITLEMENT"

	// ── catalog ──
	CodeCATProductNotFound  Code = "CAT_PRODUCT_NOT_FOUND"
	CodeCATProductOffSale   Code = "CAT_PRODUCT_OFF_SALE"
	CodeCATAttributeInvalid Code = "CAT_ATTRIBUTE_INVALID"
	CodeCATPriceInvalid     Code = "CAT_PRICE_INVALID"
	// CodeCATGroupTreeInvalid 分组树结构非法（环 / 孤儿 / 越级 / 自指 / 重复）。
	//
	// **必须用 422 而非 500**：这是**数据配置问题**，不是服务端 bug。
	// 而错误的价值全在 `Problems` 的逐节点清单——若用 500，
	// 中间的 HTTP 层可能出于「不泄露内部细节」清空 detail，
	// 运营就看不到该改哪个节点了。
	CodeCATGroupTreeInvalid Code = "CAT_GROUP_TREE_INVALID"

	// ── upstream ──
	CodeUPSSupplierNotFound Code = "UPS_SUPPLIER_NOT_FOUND"
	CodeUPSBindingExists    Code = "UPS_BINDING_EXISTS"

	// ── notification ──
	CodeNTFTemplateNotFound Code = "NTF_TEMPLATE_NOT_FOUND"
	CodeNTFDeliveryFailed   Code = "NTF_DELIVERY_FAILED"

	// ── ticket ──
	CodeTKTNotFound      Code = "TKT_NOT_FOUND"
	CodeTKTStatusInvalid Code = "TKT_STATUS_INVALID"

	// ── serviceconsole ──
	CodeSVCRegistryNotFound Code = "SVC_REGISTRY_NOT_FOUND"

	// ── content ──
	CodeCNTArticleNotFound Code = "CNT_ARTICLE_NOT_FOUND"

	// ── provisioning ──
	CodePRVAttemptNotFound   Code = "PRV_ATTEMPT_NOT_FOUND"
	CodePRVProvisionFailed   Code = "PRV_PROVISION_FAILED"
	CodePRVBindingUnresolved Code = "PRV_BINDING_UNRESOLVED"

	// ── identity ──
	CodeIDNUnauthenticated  Code = "IDN_UNAUTHENTICATED"
	CodeIDNForbidden        Code = "IDN_FORBIDDEN"
	CodeIDNAccountDisabled  Code = "IDN_ACCOUNT_DISABLED"
	CodeIDNSignatureInvalid Code = "IDN_SIGNATURE_INVALID"
	CodeIDNTokenExpired     Code = "IDN_TOKEN_EXPIRED" //nolint:gosec // G101 误报：错误码常量，非凭据
	// CodeIDNConflict 是「当前状态不允许该操作」的通用冲突码（409）。
	//
	// 为什么必须单独一个码而不是复用 422：两者对客户端的含义完全不同——
	// 422 是「你的参数写错了，改参数重发」，409 是「参数没问题，但对象现在
	// 这个状态做不了，先去改变状态」。管理端员工域有三处属于后者：
	// 删除未停用账号、停用最后一个超管、移除最后一个超管的超管角色。
	// 复用 PLT_VALIDATION_FAILED 会让前端把「先去停用」误报成「用户名格式错误」。
	CodeIDNConflict Code = "IDN_CONFLICT"

	// ── sms ──
	CodeSMSChannelUnavailable   Code = "SMS_CHANNEL_UNAVAILABLE"
	CodeSMSSignatureNotApproved Code = "SMS_SIGNATURE_NOT_APPROVED"
	CodeSMSQuotaInsufficient    Code = "SMS_QUOTA_INSUFFICIENT"
	// 写路径的状态冲突：与 422（参数错）区分——客户端参数没错，
	// 是**当前状态不允许该操作**（如「已下线」终态不能再提交审核）。
	CodeSMSStateConflict Code = "SMS_STATE_CONFLICT"
	// 同租户内名称/归一化名重复（依赖 uk_user_name 唯一键）。
	CodeSMSDuplicate Code = "SMS_DUPLICATE"
	// 删除渠道时该渠道仍被路由引用：必须先解绑。
	CodeSMSChannelReferenced Code = "SMS_CHANNEL_REFERENCED"

	// ── referral ──
	//
	// 五个码覆盖推荐域的两类失败：**筛选参数非法**（422，调用方可纠正）与
	// **提现业务前置不满足**（409/422，需用户操作后重试）。
	// 与 FIN_AMOUNT_INVALID 分开：那个是资金内核的入参错误，
	// 推荐域要在问题响应里指名「是推荐业务的哪条前置」，混用会让前端
	// 无法给出针对性提示（「余额不足」与「低于起提金额」的处理完全不同）。
	//
	// CodeREFStatusInvalid 状态/类型筛选值不在契约枚举内。
	CodeREFStatusInvalid Code = "REF_STATUS_INVALID"
	// CodeREFUnsupportedFilter 契约声明了该筛选参数但当前实现不支持
	// （admin 概览的 from/to）。用 422 而非静默忽略：静默忽略会让
	// 「我筛了本月」变成「看到全量」，是最难察觉的一类错误。
	CodeREFUnsupportedFilter Code = "REF_UNSUPPORTED_FILTER"
	// CodeREFWithdrawalPending 已有待审核提现，不能重复申请。
	CodeREFWithdrawalPending Code = "REF_WITHDRAWAL_PENDING"
	// CodeREFInsufficientAvailable 可提现余额不足。
	CodeREFInsufficientAvailable Code = "REF_INSUFFICIENT_AVAILABLE"
	// CodeREFWithdrawalBelowMin 低于起提金额。
	CodeREFWithdrawalBelowMin Code = "REF_WITHDRAWAL_BELOW_MIN"
	// CodeREFAlipayNotBound 未绑定支付宝收款账号。
	CodeREFAlipayNotBound Code = "REF_ALIPAY_NOT_BOUND"
	// CodeREFReceiverNameMissing 已绑定账号但收款人姓名缺失（实名姓名也为空）。
	CodeREFReceiverNameMissing Code = "REF_RECEIVER_NAME_MISSING"

	// ── platform ──
	CodePLTRateLimited           Code = "PLT_RATE_LIMITED"
	CodePLTIdempotencyKeyInvalid Code = "PLT_IDEMPOTENCY_KEY_INVALID"
	CodePLTValidationFailed      Code = "PLT_VALIDATION_FAILED"
	CodePLTInternal              Code = "PLT_INTERNAL"
	CodePLTNotFound              Code = "PLT_NOT_FOUND"
	CodePLTMethodNotAllowed      Code = "PLT_METHOD_NOT_ALLOWED"
	// 开放 API 的 nonce 重放：与 401「签名验证失败」必须分开，
	// 否则集成商无法区分「我重试了同一个请求」和「我签名算法错了」。
	CodePLTReplayDetected Code = "PLT_REPLAY_DETECTED"
	// 请求体超过参与签名的上限。用 413 而非 422：这是传输层限制，
	// 客户端应改小请求而不是改参数。
	CodePLTPayloadTooLarge Code = "PLT_PAYLOAD_TOO_LARGE"
	// CodePLTNotImplemented 是「该能力在本部署**没有数据面**」（501）。
	//
	// 与 PLT_SERVICE_UNAVAILABLE（503，路由未接线，`cmd/api` 的
	// `codeNotWired`）和 PLT_INTERNAL（500，重试或修复部署后可能成功）
	// 都不同：501 表示**缺的是能力本身**——例如「日志内容查询」在库里
	// 没有任何日志内容表，改部署、重试、等待都不会让它变成可用。
	//
	// 为什么必须单独一个码而不是复用 503/500：
	//   - 用 200 + 空列表是**伪造数据**（「最近没有日志」是假结论）；
	//   - 用 500 会让监控把它计成故障，并诱导调用方无限重试；
	//   - 用 503 会被网关/客户端按「稍后重试」处理，同样是无意义重试。
	// detail 里写明缺什么（哪张表 / 哪个执行器），让运维与集成商能区分
	// 「服务坏了」与「这个能力还没做」。
	CodePLTNotImplemented Code = "PLT_NOT_IMPLEMENTED"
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
	CodeFINAccountNotFound:     http.StatusConflict,
	// 余额溢出是**服务端数据异常**，不是客户端参数问题 → 500 而非 422
	CodeFINBalanceOverflow: http.StatusInternalServerError,

	CodeBILInvoiceNotFound:         http.StatusNotFound,
	CodeBILInvoiceStatusInvalid:    http.StatusConflict,
	CodeBILOrderStatusInvalid:      http.StatusConflict,
	CodeBILPaymentGatewayDisabled:  http.StatusConflict,
	CodeBILPaymentAmountOutOfRange: http.StatusUnprocessableEntity,
	CodeBILPaymentAlreadySucceeded: http.StatusConflict,
	CodeCATProductNotFound:         http.StatusNotFound,
	CodeCATProductOffSale:          http.StatusConflict,
	CodeCATAttributeInvalid:        http.StatusUnprocessableEntity,
	CodeCATPriceInvalid:            http.StatusUnprocessableEntity,
	// 422：数据配置问题，需把逐节点清单透传给运营
	CodeCATGroupTreeInvalid:          http.StatusUnprocessableEntity,
	CodePRVAttemptNotFound:           http.StatusNotFound,
	CodeUPSSupplierNotFound:          http.StatusNotFound,
	CodeUPSBindingExists:             http.StatusConflict,
	CodeNTFTemplateNotFound:          http.StatusNotFound,
	CodeNTFDeliveryFailed:            http.StatusBadGateway,
	CodeTKTNotFound:                  http.StatusNotFound,
	CodeTKTStatusInvalid:             http.StatusUnprocessableEntity,
	CodeSVCRegistryNotFound:          http.StatusNotFound,
	CodeCNTArticleNotFound:           http.StatusNotFound,
	CodePRVProvisionFailed:           http.StatusInternalServerError,
	CodePRVBindingUnresolved:         http.StatusConflict,
	CodeBILRefundRequiresEntitlement: http.StatusConflict,

	CodeIDNUnauthenticated:  http.StatusUnauthorized,
	CodeIDNForbidden:        http.StatusForbidden,
	CodeIDNAccountDisabled:  http.StatusForbidden,
	CodeIDNSignatureInvalid: http.StatusUnauthorized,
	CodeIDNTokenExpired:     http.StatusUnauthorized,
	CodeIDNConflict:         http.StatusConflict,

	CodeSMSChannelUnavailable:   http.StatusUnprocessableEntity,
	CodeSMSSignatureNotApproved: http.StatusConflict,
	CodeSMSQuotaInsufficient:    http.StatusConflict,
	CodeSMSStateConflict:        http.StatusConflict,
	CodeSMSDuplicate:            http.StatusConflict,
	CodeSMSChannelReferenced:    http.StatusConflict,

	// referral：筛选非法是可纠正入参 → 422；
	// 「已有待审提现」是状态冲突 → 409（与 FIN_INSUFFICIENT_BALANCE 同口径）；
	// 「余额不足」「低于起提额」「未绑定收款账号」都是前置未满足 → 422
	// （它们需要用户先去补齐/攒够，不是「重试就好」的冲突）。
	CodeREFStatusInvalid:         http.StatusUnprocessableEntity,
	CodeREFUnsupportedFilter:     http.StatusUnprocessableEntity,
	CodeREFWithdrawalPending:     http.StatusConflict,
	CodeREFInsufficientAvailable: http.StatusUnprocessableEntity,
	CodeREFWithdrawalBelowMin:    http.StatusUnprocessableEntity,
	CodeREFAlipayNotBound:        http.StatusUnprocessableEntity,
	CodeREFReceiverNameMissing:   http.StatusUnprocessableEntity,

	CodePLTRateLimited:           http.StatusTooManyRequests,
	CodePLTIdempotencyKeyInvalid: http.StatusUnprocessableEntity,
	CodePLTValidationFailed:      http.StatusUnprocessableEntity,
	CodePLTInternal:              http.StatusInternalServerError,
	CodePLTNotFound:              http.StatusNotFound,
	CodePLTMethodNotAllowed:      http.StatusMethodNotAllowed,
	CodePLTReplayDetected:        http.StatusConflict,
	CodePLTPayloadTooLarge:       http.StatusRequestEntityTooLarge,
	// 501：缺的是能力本身，不是临时故障（见 CodePLTNotImplemented 注释）。
	CodePLTNotImplemented: http.StatusNotImplemented,
}

// codeTitle 是人类可读标题（简体中文）。缺省时用 Code 本身。
var codeTitle = map[Code]string{
	CodeFINInsufficientBalance: "余额不足",
	CodeFINLotInsufficient:     "资金批次不足",
	CodeFINConcurrentModified:  "账户余额已被并发修改",
	CodeFINIdempotencyConflict: "重复请求内容不一致",
	CodeFINAckPending:          "资金已提交但终态未确认，需人工核对",
	CodeFINAmountInvalid:       "金额不合法",
	CodeFINAccountNotFound:     "账户尚未开通",
	CodeFINBalanceOverflow:     "账户余额数据异常，需人工核查",

	CodeBILInvoiceNotFound:           "账单不存在",
	CodeBILInvoiceStatusInvalid:      "账单状态不允许该操作",
	CodeBILOrderStatusInvalid:        "订单状态不允许该操作",
	CodeBILPaymentGatewayDisabled:    "支付渠道未启用",
	CodeBILPaymentAmountOutOfRange:   "支付金额超出允许范围",
	CodeBILPaymentAlreadySucceeded:   "该付款已成功，不可重复支付",
	CodeCATProductNotFound:           "商品不存在",
	CodeCATProductOffSale:            "商品已下架",
	CodeCATAttributeInvalid:          "商品配置不合法",
	CodeCATPriceInvalid:              "价格计算失败",
	CodeCATGroupTreeInvalid:          "分组树结构非法",
	CodePRVAttemptNotFound:           "履约记录不存在",
	CodeUPSSupplierNotFound:          "供应商不存在",
	CodeUPSBindingExists:             "供应商绑定已存在",
	CodeNTFTemplateNotFound:          "通知模板不存在",
	CodeNTFDeliveryFailed:            "通知投递失败",
	CodeTKTNotFound:                  "工单不存在",
	CodeTKTStatusInvalid:             "工单状态不允许该操作",
	CodeSVCRegistryNotFound:          "控制台注册项不存在",
	CodeCNTArticleNotFound:           "内容不存在",
	CodePRVProvisionFailed:           "开通失败",
	CodePRVBindingUnresolved:         "未配置上游绑定",
	CodeBILRefundRequiresEntitlement: "退款需先处理已开通权益",

	CodeIDNUnauthenticated:  "未认证",
	CodeIDNForbidden:        "无操作权限",
	CodeIDNAccountDisabled:  "账号已被禁用",
	CodeIDNSignatureInvalid: "签名验证失败",
	CodeIDNTokenExpired:     "登录已过期",
	CodeIDNConflict:         "当前状态不允许该操作",

	CodeSMSChannelUnavailable:   "无可用短信通道",
	CodeSMSSignatureNotApproved: "短信签名未通过审核",
	CodeSMSQuotaInsufficient:    "短信额度不足",
	CodeSMSStateConflict:        "当前状态不允许该操作",
	CodeSMSDuplicate:            "名称重复",
	CodeSMSChannelReferenced:    "渠道仍被路由引用",

	CodeREFStatusInvalid:         "推荐状态筛选值非法",
	CodeREFUnsupportedFilter:     "推荐概览暂不支持该筛选",
	CodeREFWithdrawalPending:     "已有待审核的提现申请",
	CodeREFInsufficientAvailable: "可提现余额不足",
	CodeREFWithdrawalBelowMin:    "低于起提金额",
	CodeREFAlipayNotBound:        "未绑定支付宝收款账号",
	CodeREFReceiverNameMissing:   "收款人姓名缺失",

	CodePLTRateLimited:           "请求过于频繁",
	CodePLTIdempotencyKeyInvalid: "幂等键缺失或格式非法",
	CodePLTValidationFailed:      "参数校验失败",
	CodePLTInternal:              "内部错误",
	CodePLTNotFound:              "资源不存在",
	CodePLTMethodNotAllowed:      "该资源不支持此 HTTP 方法",
	CodePLTReplayDetected:        "重复的请求",
	CodePLTPayloadTooLarge:       "请求体过大",
	CodePLTNotImplemented:        "该能力尚未接入",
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
	Code   Code
	Detail string       // 面向用户的具体说明（可含业务数据，但不得含 PII）
	Fields []FieldError // 仅 422
	cause  error        // 内部原因，不对外暴露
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
