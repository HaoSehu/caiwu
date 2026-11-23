// 短信送达回执的 HTTP 入口。
//
// # 端点
//
//	POST /api/v1/open/sms/receipts
//
// # 为什么是开放端（HMAC）而不是公开端
//
// 回执能改计费（重算 billable 并退差额）。公开端谁都能打，等于把计费
// 开关交给互联网。开放端要求 HMAC 签名，且归属用户来自密钥——
// 密钥只能改自己批次的计费。
//
// # 验签：当前是骨架，未装配时 501
//
// 上游回调通常带自己的签名头（各家算法不同）。与 `webhooks.verification`
// 同一裁决：
//   - 未注入 `ReceiptVerifier` → 501 + 解除条件（**不是 401**，
//     401 会让上游去查自己的密钥配置）；
//   - 注入了但验签失败 → 401（统一文案，不回显细节）。
//
// 为什么不在 HMAC 之外再加一层验签：HMAC 已能证明「调用方持有效密钥」。
// 上游验签是**额外**的纵深防御（防止密钥泄露后被任意伪造回执），
// 因此在骨架里保留为可选注入。
package sms

import (
	"context"
	"errors"
	"io"
	"net/http"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"

	"github.com/go-chi/chi/v5"
)

// ReceiptVerifier 是上游回执的验签能力。
//
// 返回 nil 表示验签通过；返回 `ErrReceiptVerifierNotConfigured` 表示
// 实现方是未接线桩（handler 据此回 501 而不是 401）。
type ReceiptVerifier interface {
	VerifyReceipt(ctx context.Context, rc *ReceiptRequestContext, body []byte) error
}

// ReceiptRequestContext 是验签需要的请求元信息（不含 body）。
type ReceiptRequestContext struct {
	Method string
	Path   string
	Header http.Header
}

// ErrReceiptVerifierNotConfigured 表示验签能力尚未接入。
var ErrReceiptVerifierNotConfigured = errors.New("sms: 回执验签未接入")

// receiptMaxBodyBytes 是回执报文体上限（4 KiB）。
//
// 回执只该有「批次号 + 序号 + 状态 + 错误码」几个字段。4 KiB 足够，
// 且能防止伪造的超大报文占用内存与解析时间。
const receiptMaxBodyBytes = 4 << 10

// ReceiptHandler 是回执端点的处理器。
type ReceiptHandler struct {
	svc      *SmsReceiptService
	verifier ReceiptVerifier
}

// NewReceiptHandler 构造。
//
// `verifier` 可为 nil：nil 时端点仍挂载并回 501（零副作用），
// 而不是从路由表消失——后者会让上游看到 404，无法区分「路径写错」
// 与「能力没做」。
func NewReceiptHandler(svc *SmsReceiptService, verifier ReceiptVerifier) (*ReceiptHandler, error) {
	if svc == nil {
		return nil, errs.New(errs.CodePLTInternal, "sms: SmsReceiptService 不能为 nil")
	}
	return &ReceiptHandler{svc: svc, verifier: verifier}, nil
}

// MountOpen 注册回执路由（装配层负责套 HMAC 中间件与 scope）。
func (h *ReceiptHandler) MountOpen(r chi.Router) {
	r.Post("/open/sms/receipts", h.handleReceipt)
}

// receiptBody 是回执报文（字段名与主流厂商的公共子集一致）。
type receiptBody struct {
	// BatchNo 是我方批次号（提交时返回的 message_id）。
	BatchNo string `json:"batch_no"`
	// Seq 是号码序号；上游不提供时无法定位到具体号码。
	Seq *int `json:"seq,omitempty"`
	// Status 是上游状态原文（由 receiptStatusFrom 映射到本域三态）。
	Status string `json:"status"`
	// ProviderCode 是上游错误码（成功时为空）。
	ProviderCode string `json:"provider_code,omitempty"`
}

func (h *ReceiptHandler) handleReceipt(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// 1. 归属用户来自 HMAC 身份
	ident, ok := apauth.OpenIdentityFrom(ctx)
	if !ok || ident.UserID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "鉴权上下文缺失"))
		return
	}

	// 2. 读报文（保留原始字节：验签依赖确切字节）
	body, err := readReceiptBody(w, r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	// 3. 验签（未装配 → 501；失败 → 401）
	if h.verifier == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotImplemented,
			receiptUnconfiguredDetail).WithCause(ErrReceiptVerifierNotConfigured))
		return
	}
	if verr := h.verifier.VerifyReceipt(ctx, &ReceiptRequestContext{
		Method: r.Method, Path: r.URL.Path, Header: r.Header,
	}, body); verr != nil {
		if errors.Is(verr, ErrReceiptVerifierNotConfigured) {
			errs.WriteProblem(w, r, errs.New(errs.CodePLTNotImplemented,
				receiptUnconfiguredDetail).WithCause(verr))
			return
		}
		// 验签失败统一 401，**不回显**验签器原始错误（可能含报文片段）。
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNSignatureInvalid, "回执验签失败"))
		return
	}

	// 4. 解析 + 应用
	var payload receiptBody
	if derr := httpx.DecodeJSON(w, r, &payload, receiptMaxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	status, ok := receiptStatusFrom(payload.Status)
	if !ok {
		// 未知状态不是错误：上游可能新增了状态值。回 204 忽略，
		// 避免它无限重投同一条我们永远处理不了的回执。
		httpx.NoContent(w)
		return
	}

	outcome, aerr := h.svc.Apply(ctx, &SmsReceiptInput{
		UserID:       ident.UserID,
		BatchNo:      payload.BatchNo,
		Seq:          payload.Seq,
		ProviderCode: payload.ProviderCode,
		Status:       status,
	})
	if aerr != nil {
		errs.WriteProblem(w, r, aerr)
		return
	}
	// 契约：无论 applied / ignored / no_batch 一律 204——
	// 对上游而言「我们收下了」就够，具体结果进日志与审计。
	_ = outcome
	httpx.NoContent(w)
}

// receiptStatusFrom 把上游状态原文映射到本域三态。
//
// 只认确定的词；其余返回 false（调用方忽略整条回执）。
// **不做模糊匹配**（如「包含 fail 就算失败」）：上游状态词表会变，
// 模糊匹配会把新增的中间态误判成终态。
func receiptStatusFrom(raw string) (ReceiptStatus, bool) {
	switch raw {
	case "delivered", "DELIVERED", "success", "SUCCESS", "DELIVRD":
		return ReceiptDelivered, true
	case "failed", "FAILED", "undeliverable", "UNDELIV", "rejected", "expired":
		return ReceiptFailed, true
	}
	return ReceiptUnknown, false
}

// receiptUnconfiguredDetail 是 501 的对外说明。
const receiptUnconfiguredDetail = "短信送达回执验签尚未接线：需要上游网关的签名算法与共享密钥。" +
	"解除条件：实现 sms.ReceiptVerifier 并注入 ReceiptHandler（或声明上游回调无签名，此时" +
	"应显式配置为「跳过验签」并记录该偏离）。本请求未做任何修改（未验签、未改计费）。"

// readReceiptBody 读原始报文并施加大小上限。
//
// 用 MaxBytesReader 而不是先 ContentLength 判断：后者可由客户端伪造。
func readReceiptBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	limited := http.MaxBytesReader(w, r.Body, receiptMaxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"回执报文读取失败：超过大小上限或连接中断").WithCause(err)
	}
	return body, nil
}
