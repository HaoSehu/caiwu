// 本文件把「混合支付（余额预扣 + 网关补足）」接到 HTTP。
//
// # 契约
//
// 唯一对应 `api/openapi.yaml` 的 `clientPayInvoice`：
// `POST /api/v1/client/billing/invoices/{id}/payments`（请求体 `CreatePaymentRequest`）。
// spec 里没有独立的 `/pay/mix` 路径——旧系统的 `/pay/balance`、`/pay/mix`、
// `/pay/alipay` 三条路径在新契约中合并成这一条，用 `mix` 对象描述余额部分。
// 因此本文件只实现**混合支付分支**：
//   - 纯余额：走已实现的 `POST .../pay/balance`（InvoicePaymentService）；
//   - 纯网关：尚未接线，本文件以 422 明确拒绝并说明去向，而不是静默降级。
//
// # 为什么是独立的 Handler 类型
//
// `http.go` 的 `Handler` 已经承载账单查询与余额支付，其 `MountClient` 由装配层调用。
// 本批次不允许改 `cmd/api/routes.go` 与 `http.go`，所以这里提供独立的
// `MixPayHandler` + `MountClientPayments`，由协调者在 client group 里**追加**一次挂载
// （与 `handlers.billing.MountClient` 并存，两条路径不重叠，chi 不会冲突）。
//
// # 装配清单（协调者必须完成）
//
//  1. `MixGateway` 生产适配器（**当前不存在**）：`CreatePendingPayment` 必须做到
//     「第三方预下单 + payments 落库」要么全成功、要么不留下任何可支付的网关单，
//     并在落库后回填 paymentID（违约返回 0 会被服务层按失败处理并回补余额）。
//     `internal/billing/payment.go` 的 `PaymentService` 已具备 pending 复用 + Precreate
//     流程，适配器可基于它实现，避免第二套预下单逻辑。
//  2. `PendingRestoreRepository` 生产适配器（**当前不存在，且无对应表**）：
//     需新增迁移（invoice_id / user_id / amount_cents / ref / last_error /
//     replayed_at / created_at）。`ListPending` 只返回 `replayed_at IS NULL` 且按主键升序；
//     `MarkReplayed` / `RecordError` 必须带主键条件。缺了它 = 回补失败的钱无人跟踪。
//  3. 其余依赖已有实现：`adapter.NewBillingInvoiceRepo`（InvoiceRepository）、
//     `adapter.NewBalanceBridge`（BalanceOperator）、`adapter.NewMemoryBillingLock`
//     或 Redis 版（LockManager）、`adapter.NewSlogAuditor`（Auditor）、
//     `adapter.NewBillingTxRunner`（TxRunner）。
//  4. 用 `NewMixPaymentService(...)` 构造服务，再 `NewMixPayHandler(handlers.billing, svc)`，
//     并在 client group 里调用 `mixHandler.MountClientPayments(r)`。
//  5. 路由表与 spec：`apiRoutes` 增加
//     `{POST, "/client/billing/invoices/{id}/payments", authClient, "billing", true, ""}`，
//     并把 spec 中 `clientPayInvoice` 的 `x-implemented` 置为 true
//     （否则 `cmd/spectest` 会判出「路由不在 spec / spec 说未实现」双向漂移）。
//
// # 响应形状的一处已知偏差
//
// spec 的 201 响应引用 `Payment`，其 `payment_no` 是必填字段；但 `MixPayResult`
// 只带支付单主键（`payment_no` 由适配器在写库时生成，不回传域模型）。
// 本文件因此返回 `mixPaymentDTO`（真实可得字段），协调者需同步补 `Payment` 之外的
// 响应 schema（或先给 `billing.Payment` 补 `PaymentNo`）。**不伪造空 payment_no**：
// 那会让客户端以为能拿它去对账。
//
// # 与既有 client 端越权口径的冲突（需协调者裁定）
//
// `http.go` 对 client 端的订单/账单详情返回 **403**（API-DESIGN.md §1.7，
// 审计条目 BE-API-SPEC-403）。本文件按批次硬规则与 spec 的「不泄露存在性」
// 要求，对**不存在与他人账单统一返回 404**。两者口径不一致是既有事实：
// 本文件只覆盖支付端点，不修改既有查询端点的行为。若最终口径改为 403，
// 只需改 `ensureInvoiceOwned` 一处。
package billing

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

// specGatewayCodes 是 spec 中 `PaymentGatewayCode` 的全部枚举值。
//
// 校验分两层，避免把「拼错」和「渠道未启用」混成同一个错误：
//   - 不在本清单 → 422（请求不合约，客户端改参数）；
//   - 在清单但本域 `IsRealGateway()` 为假（yipay/stripe/alipay_f2f）→ 交给
//     服务层返回 409 `BIL_PAYMENT_GATEWAY_DISABLED`（配置问题，改参数没用）。
var specGatewayCodes = []string{"alipay", "wechat", "yipay", "stripe", "alipay_f2f"}

// isSpecGatewayCode 报告 code 是否属于 spec 的网关枚举。
func isSpecGatewayCode(code string) bool {
	for _, c := range specGatewayCodes {
		if c == code {
			return true
		}
	}
	return false
}

// MixPayer 是混合支付用例的最小能力面，`*MixPaymentService` 满足它。
//
// 收窄成接口而不是直接依赖具体类型：HTTP 层只关心「按请求执行一次混合支付」，
// 这样测试可以注入可编程替身，也让协调者在服务尚未接线的阶段仍能先挂路由。
type MixPayer interface {
	Pay(ctx context.Context, req *MixPayRequest) (*MixPayResult, error)
}

// MixPayHandler 是混合支付的 HTTP 适配层。
//
// 无内部可变状态，可并发共享。
type MixPayHandler struct {
	// base 复用它解析 claims → 操作人。
	//
	// **不自己复制一份 resolve 逻辑**：`subjectID` 里「解析失败一律 403、
	// 绝不回退到 0」的口径必须全域一致，两份实现迟早漂移（0 会被服务层
	// 当成合法用户，等于把匿名请求提权）。
	base *Handler
	// payments 是混合支付用例。
	payments MixPayer
}

// NewMixPayHandler 构造混合支付 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewMixPayHandler(base *Handler, payments MixPayer) (*MixPayHandler, error) {
	if base == nil {
		return nil, errors.New("billing: 混合支付 handler 需要非 nil 的基础 Handler（复用 claims→操作人解析）")
	}
	if payments == nil {
		return nil, errors.New("billing: MixPayer 不能为 nil（混合支付必须能执行）")
	}
	return &MixPayHandler{base: base, payments: payments}, nil
}

// MountClientPayments 注册客户端支付路由（路径相对 /api/v1）。
//
// 装配层负责套 `requireAuth(manager, authz.TypClient)` 与 claims 注入；
// 本层不重复做认证。
func (h *MixPayHandler) MountClientPayments(r chi.Router) {
	r.Post("/client/billing/invoices/{id}/payments", h.createInvoicePayment)
}

// createInvoicePayment 处理 POST /client/billing/invoices/{id}/payments（混合支付分支）。
//
// 顺序：claims → 路径 ID → 幂等键 → 请求体 → 服务调用。
// 幂等键在解析请求体之前校验：缺键的请求根本不该进入金额解析与服务调用。
func (h *MixPayHandler) createInvoicePayment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// 操作人**只**来自 claims：路径与 query 里的 user_id 都不参与身份判定，
	// 否则任何人可以用别人的账单调自己的余额。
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

	req, verr := body.toMixPayRequest(invoiceID, userID, key)
	if verr != nil {
		errs.WriteProblem(w, r, verr)
		return
	}

	// 归属预检（**只为响应形状**，不是权威校验）。
	//
	// 服务层在锁内也会校验归属，但它对「不存在」和「属于别人」都必须返回
	// 同一个业务码（它还要服务内部调用方，不能区分两种情形）——那会留下
	// 一个可枚举信号：拿别人的账单号能得到与「自己账单状态不对」不同的文案。
	// 本层因此显式做一次**只读**归属检查：不存在与他人账单**统一 404**，
	// 不泄露存在性。权威判断仍在服务层锁内（快照可能在此之后变化）。
	if err := h.ensureInvoiceOwned(ctx, invoiceID, userID); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	res, err := h.payments.Pay(ctx, req)
	if err != nil {
		// 账单不存在 → 404；其余（状态不允许、余额不足、网关失败…）保留服务层错误码。
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}

	// 成功路径也必须自证完整：没有支付单号/账单号就无法对账，也无法给出可回查的
	// Location。宁可 500 也不能返回一个「成功但查不到」的结果（与 MixPaymentService
	// 对违约网关的处理同一口径）。
	if res == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "混合支付未返回结果"))
		return
	}
	if res.PaymentID == 0 || res.InvoiceID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal,
			"混合支付未返回支付单号或账单号（实现违约，结果不可对账）"))
		return
	}

	httpx.Created(w, mixPaymentLocation(res.InvoiceID, res.PaymentID), newMixPaymentDTO(res))
}

// createPaymentRequest 是 `clientPayInvoice` 的请求体（对应 spec 的 CreatePaymentRequest）。
//
// 手写而不是用 internal/gen 的结构体：本包的 HTTP 层一律手写 DTO（见 http.go），
// 且生成的 `CreatePaymentRequest.Channel` 是 oneOf 联合类型，解析成本高于收益。
type createPaymentRequest struct {
	// Channel 是支付渠道：`balance` 或网关枚举。
	Channel string `json:"channel"`
	// AmountCents 是 spec 定义的「余额支付部分金额」（0 表示未提供）。
	//
	// 与 mix.balance_cents 语义重叠：两者同时提供时必须一致，否则拒绝——
	// 静默取其中一个会让客户端与服务端对「扣多少余额」理解不同。
	AmountCents int64 `json:"amount_cents"`
	// Mix 是混合支付部分；缺省表示不是混合支付（本端点不支持）。
	Mix *mixPartRequest `json:"mix"`
	// ReturnURL 是支付完成后跳回地址。
	ReturnURL string `json:"return_url"`
	// PaymentType 是网关内部的支付方式（易支付的 `alipay` / `wxpay`）。
	//
	// 易支付用一个插件承载两个渠道，缺这一维就分不清「走微信还是支付宝」，
	// 客户端选微信会拿到支付宝收银台。
	PaymentType string `json:"payment_type"`
}

// mixPartRequest 是 spec 的 `CreatePaymentRequest.mix`。
type mixPartRequest struct {
	BalanceCents int64  `json:"balance_cents"`
	Gateway      string `json:"gateway"`
}

// toMixPayRequest 把 HTTP 请求体翻译成服务层入参，并完成全部传输层校验。
//
// 传输层只管「形状与取值域」：金额上下界、账单归属、状态机都在服务层锁内判断，
// 这里不重复（重复判断会用陈旧快照得出不同结论）。
func (b *createPaymentRequest) toMixPayRequest(invoiceID, userID uint64, key string) (*MixPayRequest, error) {
	channel := strings.TrimSpace(b.Channel)
	if channel == "" {
		return nil, mixInvalidField("channel", "必须提供支付渠道")
	}
	if b.Mix == nil {
		// 明确指路而不是含糊的「参数错误」：调用方可能是照着旧系统
		// `/pay/mix` 迁过来的，需要知道纯余额支付走哪条路径。
		return nil, mixInvalidField("mix",
			"本端点只受理混合支付（必须提供 mix）；纯余额支付请使用 /client/billing/invoices/{id}/pay/balance")
	}
	gateway := strings.TrimSpace(b.Mix.Gateway)
	if gateway == "" {
		return nil, mixInvalidField("mix.gateway", "混合支付必须指定网关通道")
	}
	if !isSpecGatewayCode(gateway) {
		return nil, mixInvalidField("mix.gateway",
			fmt.Sprintf("通道 %q 不在允许的网关清单内（%s）", gateway, strings.Join(specGatewayCodes, "/")))
	}
	// channel 必须与网关部分一致。`balance` 例外：它表示「以余额为主」，
	// 网关部分仍由 mix.gateway 唯一确定，不产生歧义。
	if channel != string(ChannelBalance) && channel != gateway {
		return nil, mixInvalidField("channel",
			fmt.Sprintf("channel %q 与 mix.gateway %q 不一致", channel, gateway))
	}

	balance := b.Mix.BalanceCents
	if b.AmountCents != 0 {
		if balance != 0 && balance != b.AmountCents {
			return nil, mixInvalidField("mix.balance_cents",
				fmt.Sprintf("与 amount_cents 不一致（%d != %d）：两者都表示余额支付部分",
					balance, b.AmountCents))
		}
		balance = b.AmountCents
	}
	if balance <= 0 {
		return nil, mixInvalidField("mix.balance_cents",
			fmt.Sprintf("余额支付部分必须大于 0（收到 %d；全额余额请走纯余额支付）", balance))
	}
	if strings.TrimSpace(b.ReturnURL) != "" {
		// 不静默丢弃：服务的网关契约（MixGateway.CreatePendingPayment）目前不携带
		// 跳回地址，接受后忽略会让客户端以为支付完会跳回来。
		return nil, mixInvalidField("return_url",
			"当前混合支付网关契约不携带跳回地址，请勿传入（待网关适配器支持后再开放）")
	}

	return &MixPayRequest{
		InvoiceID:      invoiceID,
		UserID:         userID,
		BalanceCents:   balance,
		Gateway:        PaymentChannel(gateway),
		PaymentType:    strings.TrimSpace(b.PaymentType),
		IdempotencyKey: key,
	}, nil
}

// ensureInvoiceOwned 做一次**只读**归属预检，把「不存在」与「属于别人」统一成 404。
//
// 只读、不加锁、不作权威判断：真正的归属与状态校验在服务层锁内。
// 这里的目的只有一个——不让「别人的账单」与「自己的账单状态不对」在响应上可区分。
//
// 读失败（DB 故障）如实上抛 500，绝不降级成「放行让服务层再判断」：
// 服务层若也读失败会返回 500，但若它读成功而这里读失败，放行等于跳过预检，
// 两种失败模式的响应会不一致，排查时无从下手。
func (h *MixPayHandler) ensureInvoiceOwned(ctx context.Context, invoiceID, userID uint64) error {
	inv, err := h.base.invoices.Get(ctx, invoiceID)
	if err != nil {
		return notFoundIf(err, ErrInvoiceNotFound, "账单不存在")
	}
	if inv == nil || inv.UserID != userID {
		// 与「不存在」完全相同的响应：存在性不泄露给非所有者。
		return errs.New(errs.CodePLTNotFound, "账单不存在")
	}
	return nil
}

// mixInvalidField 构造 422 字段级校验错误。
func mixInvalidField(field, message string) error {
	return errs.New(errs.CodePLTValidationFailed, message).
		WithFields(errs.FieldError{Field: field, Message: message})
}

// mixPaymentLocation 返回支付单的可回查地址（201 的 Location 头）。
func mixPaymentLocation(invoiceID, paymentID uint64) string {
	return "/api/v1/client/billing/invoices/" + formatID(invoiceID) +
		"/payments/" + formatID(paymentID)
}

// mixPaymentDTO 是混合支付的受理结果。
//
// 与 spec `Payment` 对齐的字段：id / channel / amount_cents（网关部分）/ status /
// gateway_payload。**不含 payment_no**：混合支付用例只拿到支付单主键，见文件头
// 「响应形状的一处已知偏差」。
//
// 金额一律 int64 整数分；ID 对外是十进制字符串（API-DESIGN §1.1）。
type mixPaymentDTO struct {
	ID          string `json:"id"`
	InvoiceID   string `json:"invoice_id"`
	Channel     string `json:"channel"`
	AmountCents int64  `json:"amount_cents"`
	// BalanceCents 是**已预扣**的余额部分，网关部分由 AmountCents 表示；
	// 两者之和等于受理时账单的尚欠金额。缺失它客户端无法展示拆分。
	BalanceCents   int64          `json:"balance_cents"`
	Status         PaymentStatus  `json:"status"`
	GatewayPayload map[string]any `json:"gateway_payload,omitempty"`
}

// newMixPaymentDTO 把服务结果映射成响应体。
func newMixPaymentDTO(res *MixPayResult) mixPaymentDTO {
	payload := map[string]any{"gateway": string(res.Channel)}
	if res.PayURL != "" {
		payload["pay_url"] = res.PayURL
	}
	return mixPaymentDTO{
		ID:             formatID(res.PaymentID),
		InvoiceID:      formatID(res.InvoiceID),
		Channel:        string(res.Channel),
		AmountCents:    res.GatewayCents,
		BalanceCents:   res.BalanceCents,
		Status:         PaymentPending,
		GatewayPayload: payload,
	}
}
