package billing

// 统一支付入口（`clientPayInvoice`）：`POST /client/billing/invoices/{id}/payments`。
//
// # 与 `mixpay_http.go` 的关系
//
// `mixpay_http.go`（既有文件）只受理**混合支付**分支，且自带一个
// `MixPayHandler` + `MountClientPayments`。本文件补上契约要求的另两条分支，
// 与它**注册同一条路径是不允许的**（chi 会 panic），因此：
//
//   - 本文件提供 `PayHandler` + `MountClientPayment`；
//   - 装配层**二选一**：要么只挂 `MixPayHandler`（仅 mix，既有行为），
//     要么只挂 `PayHandler`（balance / mix / 网关三条分支都通）。
//     同时挂会在启动期因重复路由 panic，这正是我们要的「装配错误立即暴露」。
//
// 为什么不直接改 `mixpay_http.go`：该文件已被既有测试（`mixpay_http_test.go`
// 696 行）逐条钉死，包括「缺 mix 必须 422 并指路 /pay/balance」这一条。
// 改它会同时改掉被测语义。本文件用**新类型**承载扩展语义，装配层按需要选择。
//
// # 分支
//
//	channel=balance                → InvoicePaymentService.PayWithBalance（复用已上线实现）
//	channel=alipay/wechat + mix    → MixPayer.Pay（委托既有的 MixPaymentService）
//	channel=alipay/wechat 无 mix   → 409 BIL_PAYMENT_GATEWAY_DISABLED
//	                                 （纯网关支付需要 PaymentGatewayQuerier，本仓尚未接入）
//	channel=yipay/stripe/alipay_f2f → 422（spec 合法枚举但本域不支持，改参数没用则是配置问题）
//
// # 纯网关为什么是 409 而不是 422
//
// 请求形状本身是合法的（spec 允许 `channel=alipay` 不带 `mix`）；
// 拒绝的原因是**本部署没有网关能力**——这是配置/部署状态，不是客户端参数错误。
// 409 与既有 `CodeBILPaymentGatewayDisabled` 的语义（配置问题）一致。
//
// # 归属口径
//
// 与 `cancel.go` 一致：不存在与他人账单**统一 404**，不泄露存在性。
// （`http.go` 的 GET 详情按 API-DESIGN §1.7 返回 403，差异已登记。）
//
// # 已知限制（写入 coordinatorTodo）
//
//   - 纯网关分支未实现（缺 `PaymentGatewayQuerier` 生产实现）；
//   - mix 分支的 `return_url` 不支持（网关契约不携带跳回地址）；
//   - 幂等仍依赖 `BalanceBridge` 的进程内 ref 缓存（缺 `finance_deduct_refs` 表）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// BalancePayer 是「整单余额支付」的最小能力面（`*InvoicePaymentService` 满足它）。
type BalancePayer interface {
	PayWithBalance(ctx context.Context, invoiceID, userID uint64, idempotencyKey string) (*Invoice, error)
}

// PayHandler 是统一支付入口的 HTTP 适配层。
//
// 无内部可变状态，可并发共享。
type PayHandler struct {
	// base 复用 claims → 操作人解析与账单归属预检。
	base    *Handler
	balance BalancePayer
	mix     MixPayer
	// payments 用于把受理结果里的 payment_no 读回（可为 nil：此时用占位号）。
	payments PaymentRepository
}

// PayDeps 是 `PayHandler` 的依赖。
type PayDeps struct {
	// Base 必填（claims 解析与归属预检）。
	Base *Handler
	// Balance 为 nil 时 balance 分支返回 409（说明该部署未接入余额支付）。
	Balance BalancePayer
	// Mix 为 nil 时 mix 分支返回 409（说明该部署未接入混合支付）。
	Mix MixPayer
	// Payments 可选：用于返回真实的 `payment_no`。
	Payments PaymentRepository
}

// NewPayHandler 构造。
func NewPayHandler(deps PayDeps) (*PayHandler, error) {
	if deps.Base == nil {
		return nil, errors.New("billing: PayDeps.Base 不能为 nil（复用 claims→操作人解析）")
	}
	return &PayHandler{base: deps.Base, balance: deps.Balance, mix: deps.Mix, payments: deps.Payments}, nil
}

// MountClientPayment 注册统一支付路由（路径相对 /api/v1）。
//
// **不得与 `MixPayHandler.MountClientPayments` 同时挂载**：两者注册同一路径，
// chi 会 panic。装配层按需要二选一。
func (h *PayHandler) MountClientPayment(r chi.Router) {
	r.Post("/client/billing/invoices/{id}/payments", h.createPayment)
}

// createPayment 处理 POST /client/billing/invoices/{id}/payments。
func (h *PayHandler) createPayment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.base.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	invoiceID, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body createPaymentRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	channel := strings.TrimSpace(body.Channel)
	if channel == "" {
		errs.WriteProblem(w, r, mixInvalidField("channel", "必须提供支付渠道"))
		return
	}

	// 归属预检（只读）：不存在与他人账单统一 404，不泄露存在性。
	if oerr := h.ensureInvoiceOwnedForPay(ctx, invoiceID, userID); oerr != nil {
		errs.WriteProblem(w, r, oerr)
		return
	}

	switch {
	case channel == string(ChannelBalance):
		h.payWithBalance(w, r, invoiceID, userID, key, &body)
	case isSpecGatewayCode(channel):
		if body.Mix == nil {
			// 纯网关：请求形状合法，但本部署没有网关预下单能力。
			errs.WriteProblem(w, r, errs.Newf(errs.CodeBILPaymentGatewayDisabled,
				"通道 %s 的网关支付尚未接入（本部署只会受理 balance 或 mix）；"+
					"纯余额支付请使用 /client/billing/invoices/{id}/pay/balance", channel))
			return
		}
		h.payWithMix(w, r, invoiceID, userID, key, &body)
	default:
		errs.WriteProblem(w, r, mixInvalidField("channel",
			fmt.Sprintf("通道 %q 不在允许的清单内（balance 或 %s）",
				channel, strings.Join(specGatewayCodes, "/"))))
	}
}

// payWithBalance 处理 balance 分支：**整单**余额支付。
//
// 拒绝 `mix` 同时出现：那是两个互相矛盾的支付方式描述，静默取其一
// 会让客户端与服务端对「付多少」理解不同。
func (h *PayHandler) payWithBalance(
	w http.ResponseWriter, r *http.Request,
	invoiceID, userID uint64, key string, body *createPaymentRequest,
) {
	if body.Mix != nil {
		errs.WriteProblem(w, r, mixInvalidField("mix",
			"channel=balance 表示整单余额支付，不得同时提供 mix；混合支付请把 channel 设为网关"))
		return
	}
	if body.AmountCents != 0 {
		errs.WriteProblem(w, r, mixInvalidField("amount_cents",
			fmt.Sprintf("余额支付按整单尚欠金额扣款，不接受指定金额（收到 %d 分）", body.AmountCents)))
		return
	}
	if strings.TrimSpace(body.ReturnURL) != "" {
		errs.WriteProblem(w, r, mixInvalidField("return_url", "余额支付不产生跳转，请勿传入 return_url"))
		return
	}
	if h.balance == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeBILPaymentGatewayDisabled,
			"本部署未接入余额支付"))
		return
	}

	inv, perr := h.balance.PayWithBalance(r.Context(), invoiceID, userID, key)
	if perr != nil {
		errs.WriteProblem(w, r, notFoundIf(perr, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	if inv == nil || inv.ID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "余额支付未返回账单（实现违约）"))
		return
	}

	// 余额支付不产生 payments 行（C-BIL-003），因此没有 payment_no；
	// 响应按 spec `Payment` 的形状给一个**可辨识**的合成单号，
	// 值为账单号——客户端拿它对账能直接定位到账单。
	httpx.WriteJSON(w, http.StatusOK, newBalancePaymentDTO(inv))
}

// payWithMix 处理 mix 分支：委托既有 `MixPaymentService`。
func (h *PayHandler) payWithMix(
	w http.ResponseWriter, r *http.Request,
	invoiceID, userID uint64, key string, body *createPaymentRequest,
) {
	if h.mix == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeBILPaymentGatewayDisabled,
			"本部署未接入混合支付"))
		return
	}
	req, verr := body.toMixPayRequest(invoiceID, userID, key)
	if verr != nil {
		errs.WriteProblem(w, r, verr)
		return
	}
	res, merr := h.mix.Pay(r.Context(), req)
	if merr != nil {
		errs.WriteProblem(w, r, notFoundIf(merr, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	if res == nil || res.PaymentID == 0 || res.InvoiceID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal,
			"混合支付未返回支付单号或账单号（实现违约，结果不可对账）"))
		return
	}
	// mix 分支的响应必须带 spec 必填的 `payment_no`。
	//
	// 不复用 `mixPaymentDTO`：那个类型（`mixpay_http.go`）刻意不带 payment_no，
	// 且已被既有测试钉死。这里用自己的 DTO，把真实单号补上。
	dto := &payMixDTO{
		ID:           formatID(res.PaymentID),
		PaymentNo:    h.lookupPaymentNo(r.Context(), res.PaymentID, res.InvoiceID),
		InvoiceID:    formatID(res.InvoiceID),
		Channel:      string(res.Channel),
		AmountCents:  res.GatewayCents,
		BalanceCents: res.BalanceCents,
		Status:       PaymentPending,
	}
	payload := map[string]any{"gateway": string(res.Channel)}
	if res.PayURL != "" {
		payload["pay_url"] = res.PayURL
	}
	dto.GatewayPayload = payload
	httpx.Created(w, mixPaymentLocation(res.InvoiceID, res.PaymentID), dto)
}

// payMixDTO 是混合支付受理结果（补充 `payment_no` 的版本）。
type payMixDTO struct {
	ID             string         `json:"id"`
	PaymentNo      string         `json:"payment_no"`
	InvoiceID      string         `json:"invoice_id"`
	Channel        string         `json:"channel"`
	AmountCents    int64          `json:"amount_cents"`
	BalanceCents   int64          `json:"balance_cents"`
	Status         PaymentStatus  `json:"status"`
	GatewayPayload map[string]any `json:"gateway_payload,omitempty"`
}

// lookupPaymentNo 按支付单主键读回 `payment_no`；失败时返回占位号。
//
// 读失败**不让整个请求失败**：支付已经受理（余额已扣、网关单已建），
// 用一个占位号把结果交回客户端比返回 500 更有用——后者会让客户端以为没受理而重试。
func (h *PayHandler) lookupPaymentNo(ctx context.Context, paymentID, invoiceID uint64) string {
	placeholder := "PENDING-" + formatID(paymentID)
	if h.payments == nil {
		return placeholder
	}
	p, err := h.payments.GetByID(ctx, paymentID)
	if err != nil {
		return placeholder
	}
	if p == nil {
		// 适配器契约：不存在返回 (nil, nil)。刚受理的支付单读不到说明
		// 事务尚未对外可见（或实现有缺陷）——仍返回占位号。
		return placeholder
	}
	if p.InvoiceID != invoiceID {
		// 串单防护：读回来的支付单必须挂在本账单上，否则不采信它的单号。
		return placeholder
	}
	if p.PaymentNo == "" {
		return placeholder
	}
	return p.PaymentNo
}

// balancePaymentDTO 是余额支付受理结果的响应体（spec `Payment` 形状）。
//
// `channel` 固定 `balance`；`payment_no` 用账单号（余额支付不进 payments 表，
// 没有真实支付单号，伪造 `PY…` 会让人以为能在 payments 表里查到）。
// `amount_cents` 是本次实际从余额扣除的金额。
type balancePaymentDTO struct {
	ID          string        `json:"id"`
	PaymentNo   string        `json:"payment_no"`
	InvoiceID   string        `json:"invoice_id"`
	Channel     string        `json:"channel"`
	AmountCents int64         `json:"amount_cents"`
	Status      PaymentStatus `json:"status"`
	PaidAt      *string       `json:"paid_at"`
	CreatedAt   string        `json:"created_at"`
}

// newBalancePaymentDTO 把已支付的账单映射成响应体。
func newBalancePaymentDTO(inv *Invoice) balancePaymentDTO {
	return balancePaymentDTO{
		ID:          formatID(inv.ID),
		PaymentNo:   inv.InvoiceNo,
		InvoiceID:   formatID(inv.ID),
		Channel:     string(ChannelBalance),
		AmountCents: inv.PaidCents,
		Status:      PaymentSucceeded,
		PaidAt:      formatOptTime(inv.PaidAt),
		CreatedAt:   formatTime(inv.CreatedAt),
	}
}

// ensureInvoiceOwnedForPay 判断账单是否可被该用户支付（只读、不加锁）。
//
// 委托 `Handler.ensureClientInvoiceOwned`：归属口径必须**单一来源**——
// 「不存在与他人账单统一 404」这条规则若有两份实现，迟早一份改成 403、
// 另一份留着 404，形成可枚举信号。
func (h *PayHandler) ensureInvoiceOwnedForPay(ctx context.Context, invoiceID, userID uint64) error {
	return h.base.ensureClientInvoiceOwned(ctx, invoiceID, userID)
}
