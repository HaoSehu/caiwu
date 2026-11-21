package billing

// 客户端计费补全的 HTTP 适配层：取消账单 / 取消订单 / 查询支付。
//
// # 覆盖的 operationId（`docs/pending-by-domain.json` 的 billing 分组）
//
//	POST /client/billing/invoices/{id}/cancel                    clientCancelInvoice
//	POST /client/billing/orders/{id}/cancel                      clientCancelOrder
//	GET  /client/billing/invoices/{id}/payments/{payment_id}     clientGetInvoicePayment
//
// 其余三个（`clientCreateInvoice` / `clientPayInvoice` / `adminClearRefundRequirement`）
// 分别由 `place_order_http.go` / `mixpay_http.go` / `admin_extra.go` 承担。
//
// # 为什么独立 Handler + 独立 Mount
//
// 与 `admin_extra.go` / `mixpay_http.go` 同一裁决：本批次不允许改
// `cmd/api/routes.go`。装配层只需构造本 Handler 并调用 `MountClientExtra`，
// 与其他既有 `Mount*` 并存（路径不重叠，chi 不会冲突）。
//
// **取消订单是第二个 Mount**（`MountClientOrderCancel`）：它尚未登记进
// `apiRoutes`，若与已在表中的三条同处一个 Mount，协调者补表之前
// `verifyRouteTable` 就会 panic。理由与接线顺序见该方法注释。
//
// # 复用 `Handler` 的 claims 解析
//
// `subjectID` 的「解析失败一律 403、绝不回退到 0」口径必须全域一致：
// 0 在服务层会被当成系统发起，等于把匿名请求提权。此处复用同一个 `*Handler`，
// 不另写一份解析。

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ClientExtraDeps 是客户端计费补全 Handler 的依赖。
//
// 三个用例**都可为 nil**：装配层可能只接好其中一条。
// 为 nil 的路由不注册（而不是注册后 500）：`verifyRouteTable` 会因此报
// 「apiRoutes 声明了但未注册」，把装配缺口挡在启动期，而不是运行时才炸。
type ClientExtraDeps struct {
	// Base 提供 claims → 操作人解析（必填）。
	Base *Handler
	// InvoiceCancel 是账单取消用例。
	InvoiceCancel *InvoiceCancelService
	// OrderCancel 是订单取消用例。
	OrderCancel *OrderCancelService
	// PaymentQuery 是支付查询用例。
	PaymentQuery *InvoicePaymentQueryService
	// CreateInvoice 是下单用例（nil 时不注册 POST /invoices）。
	CreateInvoice *InvoiceCreateService
}

// ClientExtraHandler 是客户端计费补全的 HTTP 适配层。
//
// 无内部可变状态，可并发共享。
type ClientExtraHandler struct {
	base        *Handler
	invoiceCxl  *InvoiceCancelService
	orderCxl    *OrderCancelService
	paymentQry  *InvoicePaymentQueryService
	createInvoi *InvoiceCreateService
}

// NewClientExtraHandler 构造 handler；Base 为 nil 即拒绝（否则无法识别操作人）。
func NewClientExtraHandler(deps ClientExtraDeps) (*ClientExtraHandler, error) {
	if deps.Base == nil {
		return nil, errors.New("billing: ClientExtraDeps.Base 不能为 nil（复用 claims→操作人解析）")
	}
	return &ClientExtraHandler{
		base:        deps.Base,
		invoiceCxl:  deps.InvoiceCancel,
		orderCxl:    deps.OrderCancel,
		paymentQry:  deps.PaymentQuery,
		createInvoi: deps.CreateInvoice,
	}, nil
}

// MountClientExtra 注册客户端计费补全路由（路径相对 /api/v1）。
//
// 装配层负责套 `requireAuth(manager, authz.TypClient)` 与 claims 注入；
// 本层不重复做认证。
//
// **不含取消订单**：那条走独立的 `MountClientOrderCancel`，理由见该方法。
func (h *ClientExtraHandler) MountClientExtra(r chi.Router) {
	if h.createInvoi != nil {
		r.Post("/client/billing/invoices", h.createInvoice)
	}
	if h.invoiceCxl != nil {
		r.Post("/client/billing/invoices/{id}/cancel", h.cancelInvoice)
	}
	if h.paymentQry != nil {
		r.Get("/client/billing/invoices/{id}/payments/{payment_id}", h.getInvoicePayment)
	}
}

// MountClientOrderCancel 注册客户端取消订单路由（`clientCancelOrder`）。
//
// # 为什么单独一个 Mount，而不是塞进 MountClientExtra
//
// 与 ticket 的 `MountClientReopen`、notification 的 `MountClientNoticeFeed`
// 同一先例：路由的「注册」必须与它在 `cmd/api/routes.go` 的 `apiRoutes`
// 表条目**同批**出现，否则 `verifyRouteTable` 在装配期 panic
// 「已注册但不在 apiRoutes 表中」——整个服务起不来。
//
// 本批的边界不允许改 `cmd/api/routes.go`。若把这条写进 `MountClientExtra`，
// 在协调者补表条目之前，服务就已经站不起来了（而 `MountClientExtra` 的
// 另外三条**已在表中**，不能一起挪走）。拆开之后协调者可以「先加表、再挂载」，
// 中间没有起不来的窗口。
//
// 接线顺序（协调者）：
//
//  1. `apiRoutes` 追加一条（domain=`billing`、wired=true）：
//     `POST /client/billing/orders/{id}/cancel`
//  2. client 路由组追加一次 `MountClientOrderCancel`（`probeCovered` 也要同步）
//  3. spec 里 `clientCancelOrder` 的 `x-implemented` 改为 true
//
// 三步缺任何一步都会被现有机制发现：少 1 → 启动 panic；少 2 → spectest 报
// 「spec 说已实现、运行期没有路由」；少 3 → spectest 报双向漂移。
func (h *ClientExtraHandler) MountClientOrderCancel(r chi.Router) {
	if h.orderCxl != nil {
		r.Post("/client/billing/orders/{id}/cancel", h.cancelOrder)
	}
}

// ─────────────────────────────────────────────────────────────
// 取消账单 / 取消订单
// ─────────────────────────────────────────────────────────────

// cancelInvoice 处理 POST /client/billing/invoices/{id}/cancel。
//
// 无请求体：取消的语义由路径完全确定（不需要 reason——客户端取消没有
// 自由文本字段可审计，审计写的是固定动作 + 账单号）。
func (h *ClientExtraHandler) cancelInvoice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.base.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	if _, cerr := h.invoiceCxl.Cancel(ctx, id, userID); cerr != nil {
		errs.WriteProblem(w, r, notFoundIf(cerr, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	httpx.NoContent(w)
}

// cancelOrder 处理 POST /client/billing/orders/{id}/cancel。
func (h *ClientExtraHandler) cancelOrder(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.base.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	if _, cerr := h.orderCxl.Cancel(ctx, id, userID); cerr != nil {
		errs.WriteProblem(w, r, notFoundIf(cerr, ErrOrderNotFound, "订单不存在"))
		return
	}
	httpx.NoContent(w)
}

// ─────────────────────────────────────────────────────────────
// 查询支付
// ─────────────────────────────────────────────────────────────

// getInvoicePayment 处理 GET /client/billing/invoices/{id}/payments/{payment_id}。
func (h *ClientExtraHandler) getInvoicePayment(w http.ResponseWriter, r *http.Request) {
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
	paymentID, err := paymentPathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	p, err := h.paymentQry.Get(ctx, invoiceID, paymentID, userID)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrPaymentNotFound, "支付记录不存在"))
		return
	}
	// 不写审计：C-BIL-014 要求的是「查询**网关**状态落审计」，
	// 而本实现只读本地记录、没有网关调用（`PaymentGatewayQuerier` 尚未接入）。
	// 为一次本地读伪造一条「网关查询」审计，会让事后排查误以为这条链路已打通。
	httpx.WriteJSON(w, http.StatusOK, newPaymentDTO(p))
}

// paymentPathID 解析路径参数 payment_id（正整数）。
func paymentPathID(r *http.Request) (uint64, error) {
	return parsePositivePathParam(r, "payment_id")
}

// parsePositivePathParam 解析任意路径参数为十进制正整数。
//
// 与 `pathID` 分开而不是把它泛化：`pathID` 的报错文案（"路径参数 id ..."）
// 已被既有测试钉死，改动会波及无关用例；这里复刻同一口径但参数名可指定。
func parsePositivePathParam(r *http.Request, name string) (uint64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, name))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "路径参数 %s 必须是正整数", name).
			WithFields(errs.FieldError{Field: name, Message: "必须是正整数"})
	}
	return id, nil
}

// ─────────────────────────────────────────────────────────────
// 下单
// ─────────────────────────────────────────────────────────────

// createInvoiceRequest 是 spec 的 `CreateInvoiceRequest`。
//
// 手写而非用 internal/gen：本包 HTTP 层一律手写 DTO（见 http.go 的说明），
// 且金额/ID 的解析口径（ID 是字符串、金额是整数分）需要逐字段控制。
type createInvoiceRequest struct {
	Items []createInvoiceItem `json:"items"`
	// UserCouponID 是用户持券 ID（字符串形式的正整数）。
	UserCouponID *string `json:"user_coupon_id"`
	Remark       string  `json:"remark"`
}

// createInvoiceItem 是 `CreateInvoiceRequest.items[]` 的一行。
type createInvoiceItem struct {
	ProductID    string          `json:"product_id"`
	Quantity     int64           `json:"quantity"`
	Config       json.RawMessage `json:"config"`
	BillingCycle string          `json:"billing_cycle"`
}

// createInvoice 处理 POST /client/billing/invoices。
//
// 顺序：claims → 幂等键 → 请求体 → 传输层校验 → 服务调用。
// 幂等键在解析请求体之前校验：缺键的请求不该进入定价与券校验。
func (h *ClientExtraHandler) createInvoice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.base.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body createInvoiceRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, verr := body.toCreateInput(userID, key)
	if verr != nil {
		errs.WriteProblem(w, r, verr)
		return
	}

	res, err := h.createInvoi.Create(ctx, in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	if res == nil || res.Invoice == nil || res.Invoice.ID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "下单未返回账单（实现违约）"))
		return
	}
	httpx.Created(w, "/api/v1/client/billing/invoices/"+formatID(res.Invoice.ID),
		newInvoiceDTO(res.Invoice))
}

// toCreateInput 把 HTTP 请求体翻译成服务层入参，并完成全部传输层校验。
//
// 只校验「形状与取值域」（可解析、正数、长度）；商品存在性、状态、定价、
// 券可用性都在服务层——那里能看到数据库的当前事实。
func (b *createInvoiceRequest) toCreateInput(userID uint64, key string) (*InvoiceCreateInput, error) {
	if len(b.Items) == 0 {
		return nil, createFieldError("items", "必须至少提供一行明细")
	}
	if len(b.Items) > maxInvoiceItems {
		return nil, createFieldError("items", fmt.Sprintf("最多 %d 行明细", maxInvoiceItems))
	}

	items := make([]InvoiceItemInput, len(b.Items))
	for i := range b.Items {
		it := &b.Items[i]
		field := fmt.Sprintf("items[%d]", i)
		pid, perr := parseUintString(it.ProductID)
		if perr != nil {
			return nil, createFieldError(field+".product_id", "必须是正整数字符串")
		}
		if it.Quantity < 1 {
			return nil, createFieldError(field+".quantity", "必须大于 0")
		}
		if it.Quantity > maxQuantityPerItem {
			return nil, createFieldError(field+".quantity",
				fmt.Sprintf("不得超过 %d", maxQuantityPerItem))
		}
		if len(it.Config) > 0 {
			// 必须是 JSON **对象**：`encoding/json` 会把标量（`5`）也解进 RawMessage，
			// 但配置在语义上是键值集合。放进快照一个标量会让「买了什么配置」
			// 变成一个无法解释的值，事后对账与客服都读不懂。
			if !json.Valid(it.Config) || !isJSONObject(it.Config) {
				return nil, createFieldError(field+".config", "必须是 JSON 对象")
			}
		}
		items[i] = InvoiceItemInput{
			ProductID:    pid,
			Quantity:     uint32(it.Quantity), // 上界已夹在 maxQuantityPerItem 内
			BillingCycle: strings.TrimSpace(it.BillingCycle),
			Config:       it.Config,
		}
	}

	var couponID *uint64
	if b.UserCouponID != nil && strings.TrimSpace(*b.UserCouponID) != "" {
		id, cerr := parseUintString(*b.UserCouponID)
		if cerr != nil {
			return nil, createFieldError("user_coupon_id", "必须是正整数字符串")
		}
		couponID = &id
	}

	return &InvoiceCreateInput{
		UserID:         userID,
		Items:          items,
		UserCouponID:   couponID,
		Remark:         b.Remark,
		IdempotencyKey: key,
	}, nil
}

// parseUintString 解析十进制正整数字符串（ID 一律以字符串传输）。
func parseUintString(raw string) (uint64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("空字符串")
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 {
		return 0, errors.New("不是正整数")
	}
	return n, nil
}

// isJSONObject 报告原始 JSON 是否以 `{` 开头（即对象）。
//
// 只看首个非空白字符而不是完整解析：`json.Valid` 已保证语法正确，
// 这里只需要区分「对象」与「数组/标量」。
func isJSONObject(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return len(s) > 0 && s[0] == '{'
}

// createFieldError 构造 422 字段级校验错误。
func createFieldError(field, message string) error {
	return errs.New(errs.CodePLTValidationFailed, message).
		WithFields(errs.FieldError{Field: field, Message: message})
}

// ─────────────────────────────────────────────────────────────
// 支付 DTO
// ─────────────────────────────────────────────────────────────

// paymentDTO 对齐 spec 的 `Payment`。
//
// 必填字段：id / payment_no / channel / amount_cents / status / created_at。
// `gateway_payload` 与 `paid_at` 可空。
//
// **不输出 `gateway_payload`**：本地没有网关侧的支付参数（表单/二维码），
// 伪造一个空对象会让客户端以为「网关没返回参数」而不是「我方没查网关」。
// 字段在 spec 里是可空的，缺省即 null。
type paymentDTO struct {
	ID          string        `json:"id"`
	PaymentNo   string        `json:"payment_no"`
	Channel     string        `json:"channel"`
	AmountCents int64         `json:"amount_cents"`
	Status      PaymentStatus `json:"status"`
	PaidAt      *string       `json:"paid_at"`
	CreatedAt   string        `json:"created_at"`
}

// newPaymentDTO 把域模型映射成响应体。
//
// 状态映射：域模型有 `failed`，spec 的枚举是
// `pending|succeeded|cancelled|refunded`。`failed` 对外必须呈现为 `cancelled`
// ——与适配器写库时的反向映射（`billingPaymentStatusToDB`）保持对称，
// 否则同一个库内状态会在「写入时是 cancelled、读取时是 failed」之间摇摆。
func newPaymentDTO(p *Payment) paymentDTO {
	return paymentDTO{
		ID:          formatID(p.ID),
		PaymentNo:   paymentNoFallback(p),
		Channel:     string(p.Channel),
		AmountCents: p.AmountCents,
		Status:      externalPaymentStatus(p.Status),
		PaidAt:      formatOptTime(p.PaidAt),
		CreatedAt:   formatTime(p.CreatedAt),
	}
}

// externalPaymentStatus 把域内状态翻译成 spec 枚举。
//
// 只翻译 `failed → cancelled`；其余原样。未知状态不猜，直接返回原值——
// 让客户端看到一个「不在枚举内」的值，比让服务端静默改写成 cancelled
// 更容易被发现（一个脏状态不该被伪装成正常的已取消）。
func externalPaymentStatus(s PaymentStatus) PaymentStatus {
	if s == PaymentFailed {
		return PaymentCancelled
	}
	return s
}
