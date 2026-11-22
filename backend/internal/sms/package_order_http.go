package sms

// 购买资源包的 HTTP 层（`POST /api/v1/client/sms/packages/orders`，
// operationId `clientCreateSmsPackageOrder`）。
//
// # 契约（api/openapi.yaml）
//
//	请求头  Idempotency-Key  必填，`^[A-Za-z0-9_-]{16,128}$`
//	请求体  {sku_id: string, quantity: int 1..100, user_coupon_id: string|null}
//	201     返回 schema `Invoice`，附 Location → 新建账单的 URI
//	409     同键不同内容 / 处理中；422 参数非法
//
// # 状态码怎么定的
//
//   - 401 缺令牌 / 403 令牌不是 client 端 / 422 参数非法 / 409 幂等冲突：
//     由本层与 `errs` 码表给出；
//   - **501**：参数全部合法但本部署没有下单链路（`PackageOrderPlacer` 未注入）。
//     见 `package_order.go` 文件头：不伪造账单，也不把「没做」伪装成 500 或空 200；
//   - 201 只在 placer 真的建出账单时返回——`Location` 指向
//     `/api/v1/client/billing/invoices/{id}`，因为账单主键是 billing 的资源，
//     不是 sms 的资源（sms 这边没有「订单」可指）。
//
// # 幂等重放
//
// 重放判定由 placer（billing 的幂等守卫）完成；本层只负责在 placer 报告
// 「这是重放」时把 201 降成 200 并附 `Idempotent-Replay: true`——与
// `identity` 的 `handleCreateSession` 同一口径：**没有新建资源就不是 201**，
// 否则客户端的「创建成功 → 跳详情」逻辑会重复触发创建后的副作用。
//
// # 为什么用户身份只认 claims
//
// 与其余 client 端点一致：`user_id` 绝不接受请求体或查询参数。会员端
// 写别人账户的资源包等于直接送资源，这里没有任何「管理员代操作」场景。
//
// # 响应 DTO 只含契约字段
//
// 契约 schema `Invoice` 只有 15 个字段；billing 域模型还有 user_id、
// refund_cents、fulfillment_pending、requires_refund_state 等，
// **一个都不下发**。多下发不是「多给点信息」：它们会进入前端的
// 开放类型、被持久化、被缓存，之后想收回就是破坏性变更。

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/idempotency"
)

// packageOrderInvoiceLocationPrefix 是 201 的 Location 前缀（账单在 billing 域）。
//
// 不写 `…/sms/packages/orders/{id}`：本端点不产生 sms 侧的订单资源，
// Location 必须指向**真实存在的**资源 URI，否则客户端 GET 它会 404。
const packageOrderInvoiceLocationPrefix = "/api/v1/client/billing/invoices/"

// packageOrderBodyLimit 是请求体上限：三个字段，4KB 够用有余。
const packageOrderBodyLimit int64 = 4 << 10

// packageOrderBody 是契约声明的请求体（`clientCreateSmsPackageOrder`）。
//
// 字段用指针区分「未传」与「传了零值」：
//   - `quantity` 缺失时 JSON 解码不会报错（Go 的零值），必须自己判——
//     缺省成 1 会让「客户端忘了传」变成一笔真实下单；
//   - `user_coupon_id` 的可空语义见 `parseOptionalPackageOrderCouponID`。
//
// `DisallowUnknownFields` 由 `httpx.DecodeJSON` 打开：契约外的字段一律 422。
type packageOrderBody struct {
	SKUID        string  `json:"sku_id"`
	Quantity     *int64  `json:"quantity"`
	UserCouponID *string `json:"user_coupon_id"`
}

// PackageOrderDeps 是购买资源包 handler 的依赖集合。
type PackageOrderDeps struct {
	Orders     *PackageOrderService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// PackageOrderHandler 是购买资源包的 handler。
//
// 与只读的 `PackageHandler` 分开：它只多一条端点，但依赖里多了「跨域下单
// 能力」；合进 `PackageHandler` 会让三条只读端点的装配也被迫携带 placer。
//
// 零值不可用；必须以 `NewPackageOrderHandler` 构造（fail-closed）。
type PackageOrderHandler struct {
	orders     *PackageOrderService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewPackageOrderHandler 构造 handler。
//
// **nil 即拒**：`Orders` 缺仓储时无法校验 SKU；`ClaimsFrom` 缺失时无法
// 识别用户（回退成 0 会命中平台预留行）。两者都是装配错误，必须在启动
// 阶段暴露，而不是等第一个请求 panic 成 500。
func NewPackageOrderHandler(deps PackageOrderDeps) (*PackageOrderHandler, error) {
	switch {
	case deps.Orders == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"sms: PackageOrderDeps.Orders 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"sms: PackageOrderDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &PackageOrderHandler{orders: deps.Orders, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClient 注册资源包购买路由（装配层负责套 requireAuth(client)）。
//
// # 为什么单独一个 Mount
//
// `cmd/api` 的 `verifyRouteTable` 双向核对「chi 注册的路由」与 `apiRoutes`
// 表，任一方向不匹配都在**启动期 panic**。本批的边界禁止改
// `cmd/api/routes.go`，而本路由目前**不在**表里；若写进只读的
// `PackageHandler.MountClient`，整台服务立刻起不来。
//
// 协调者收口时四处一起改（缺任一处都会被现有机制发现）：
//
//  1. `apiRoutes` 追加一条：
//     `{http.MethodPost, "/client/sms/packages/orders", authClient, "sms", true, ""}`
//  2. `mountAPIRoutes` 的 client 分组里调用 `handlers.smsPackageOrders.MountClient(r)`；
//  3. `probeCovered` 里同样调用一次（否则路由被 `registerLeftovers` 兜成 503，
//     启动日志的 `unregistered` 计数也会非 0）；
//  4. spec 里 `clientCreateSmsPackageOrder` 的 `x-implemented` 改为 true
//     （**必须与 1 同批**：spec 说已实现而运行期没有路由会被 spectest 判漂移；
//     反之运行期有路由而 spec 标 false 同样报错）。
//
// 注意静态段与 `{id}` 不冲突：`/packages/orders` 是静态段，chi 会优先
// 匹配它，不会被 `/packages/{id}/transactions` 吃掉。
func (h *PackageOrderHandler) MountClient(r chi.Router) {
	r.Post("/client/sms/packages/orders", h.handleCreatePackageOrder)
}

// handleCreatePackageOrder 处理 POST /client/sms/packages/orders。
//
// 顺序：鉴权 → 幂等键 → 请求体 → 字段校验 → 服务层（校验 SKU/金额 → 委托）。
// 鉴权在最前：401/403 不能被 422 掩盖（未认证的调用方不该通过错误码
// 推断出「参数怎么写才合法」）。
func (h *PackageOrderHandler) handleCreatePackageOrder(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireClientUserID(w, r, h.claimsFrom)
	if !ok {
		return
	}

	// 键的格式在服务层再校验一次（同一份 `idempotency.ValidateKey`）：
	// 这里先取是为了把它的错误排在请求体解析之前——缺键时不必读 body。
	key := strings.TrimSpace(r.Header.Get(idempotency.KeyHeader))
	if err := idempotency.ValidateKey(key); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body packageOrderBody
	if err := httpx.DecodeJSON(w, r, &body, packageOrderBodyLimit); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	quantity, err := packageOrderQuantityFrom(body.Quantity)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	couponID, err := parseOptionalPackageOrderCouponID(body.UserCouponID)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	invoice, replayed, err := h.orders.Create(r.Context(), userID, PackageOrderInput{
		SKUID:          body.SKUID,
		Quantity:       quantity,
		UserCouponID:   couponID,
		IdempotencyKey: key,
	})
	if err != nil {
		errs.WriteProblem(w, r, packageOrderClassifyError(err))
		return
	}

	dto := newPackageOrderInvoiceDTO(invoice)
	location := packageOrderInvoiceLocationPrefix + dto.ID
	if replayed {
		// 重放：没有新建资源，因此不是 201。见文件头。
		w.Header().Set(idempotency.ReplayHeader, "true")
		httpx.WriteJSON(w, http.StatusOK, dto)
		return
	}
	httpx.Created(w, location, dto)
}

// packageOrderQuantityFrom 取 quantity（必填，1..100）。
//
// 缺失时**不设默认值**：默认 1 会让「客户端忘了传」变成一笔真实下单。
// 范围校验在服务层再做一次（同一真源 `validatePackageOrderQuantity`）；
// 这里只把「缺失」与「类型错」区分开，给出更准的字段级提示。
func packageOrderQuantityFrom(raw *int64) (int64, error) {
	if raw == nil {
		return 0, errs.New(errs.CodePLTValidationFailed, "quantity 必填").
			WithFields(errs.FieldError{Field: "quantity", Message: "必填"})
	}
	return *raw, nil
}

// parseOptionalPackageOrderCouponID 解析可空的 `user_coupon_id`。
//
// 三种输入形状：
//
//	字段缺失 / null  → (nil, nil)   不使用优惠券
//	""               → 422         空串不是「没有券」，是客户端拼错了
//	"123"            → (&123, nil)
//
// 为什么空串要拒绝：契约声明的是 `['string','null']`，空串不在其中；
// 把它当 null 处理会让「表单没填时提交空串」的用户静默失去优惠
// （券没用上但订单照下），这类偏差在资金链路上必须显式失败。
func parseOptionalPackageOrderCouponID(raw *string) (*uint64, error) {
	if raw == nil {
		return nil, nil
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"user_coupon_id 不能为空串；不使用优惠券请传 null 或省略该字段").
			WithFields(errs.FieldError{Field: "user_coupon_id", Message: "空串非法"})
	}
	id, err := parsePackageOrderSKUID(s) // 同为「十进制正整数字符串」
	if err != nil {
		// 复用严格解析器，但把字段名换成 user_coupon_id（错误提示要指对字段）。
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"user_coupon_id 必须是正整数：%q", s).
			WithFields(errs.FieldError{Field: "user_coupon_id", Message: "必须是正整数"})
	}
	return &id, nil
}

// packageOrderClassifyError 把域哨兵翻译成业务错误码。
//
// 只处理本文件新增的一个哨兵；`*errs.Error`（含 501 与 placer 返回的
// 业务码）原样透传——重写它们的码会让 409/422 被归一成 500。
//
// `ErrPackageOrderNotWired` 已经被 `Create` 包在 501 的 cause 里，
// 这里的判定只是给「有人误传裸哨兵」兜底。
func packageOrderClassifyError(err error) error {
	if errors.Is(err, ErrPackageOrderNotWired) {
		if e := errs.As(err); e != nil && e.Code == errs.CodePLTNotImplemented {
			return e
		}
		return errs.New(errs.CodePLTNotImplemented, packageOrderNotWiredDetail).
			WithCause(err)
	}
	return err
}

// ─────────────────────────────────────────────────────────────
// 响应映射
// ─────────────────────────────────────────────────────────────

// packageOrderInvoiceDTO 是契约 schema `Invoice` 的逐字段映射。
//
// 字段集合**等于** openapi.yaml 的 `Invoice.properties`，不多不少：
//
//	id / invoice_no / type / status / currency / amount_cents /
//	discount_cents / member_discount_cents / payable_cents / paid_cents /
//	order_id / items / due_at / paid_at / created_at
//
// 刻意不带的 billing 内部字段见文件头。`currency` 缺省补 `CNY`：
// 契约里它是 `const: CNY`，而库列可空/空串时前端会拿到 `""`，
// 与 const 不符。
type packageOrderInvoiceDTO struct {
	ID                  string                       `json:"id"`
	InvoiceNo           string                       `json:"invoice_no"`
	Type                string                       `json:"type"`
	Status              string                       `json:"status"`
	Currency            string                       `json:"currency"`
	AmountCents         int64                        `json:"amount_cents"`
	DiscountCents       int64                        `json:"discount_cents"`
	MemberDiscountCents int64                        `json:"member_discount_cents"`
	PayableCents        int64                        `json:"payable_cents"`
	PaidCents           int64                        `json:"paid_cents"`
	OrderID             *string                      `json:"order_id"`
	Items               []packageOrderInvoiceItemDTO `json:"items"`
	DueAt               *string                      `json:"due_at"`
	PaidAt              *string                      `json:"paid_at"`
	CreatedAt           string                       `json:"created_at"`
}

// packageOrderInvoiceItemDTO 是契约 schema `InvoiceItem`。
//
// 金额字段名是 `amount_cents`（契约原文），不是 `amount`。
type packageOrderInvoiceItemDTO struct {
	Description string  `json:"description"`
	AmountCents int64   `json:"amount_cents"`
	ProductID   *string `json:"product_id"`
	ServiceID   *string `json:"service_id"`
}

// newPackageOrderInvoiceDTO 把领域账单映射为响应 DTO。
//
// `items` 恒为非 nil 切片：契约声明它是 array，`null` 会让前端 `.map()` 崩。
func newPackageOrderInvoiceDTO(inv *PackageOrderInvoice) packageOrderInvoiceDTO {
	items := make([]packageOrderInvoiceItemDTO, 0, len(inv.Items))
	for i := range inv.Items {
		it := &inv.Items[i]
		items = append(items, packageOrderInvoiceItemDTO{
			Description: it.Description,
			AmountCents: it.AmountCents,
			ProductID:   packageFormatOptionalIDPtr(it.ProductID),
			ServiceID:   packageFormatOptionalIDPtr(it.ServiceID),
		})
	}
	currency := inv.Currency
	if currency == "" {
		currency = "CNY"
	}
	return packageOrderInvoiceDTO{
		ID:                  packageFormatID(inv.ID),
		InvoiceNo:           inv.InvoiceNo,
		Type:                inv.Type,
		Status:              inv.Status,
		Currency:            currency,
		AmountCents:         inv.AmountCents,
		DiscountCents:       inv.DiscountCents,
		MemberDiscountCents: inv.MemberDiscountCents,
		PayableCents:        inv.PayableCents,
		PaidCents:           inv.PaidCents,
		OrderID:             packageFormatOptionalIDPtr(inv.OrderID),
		Items:               items,
		DueAt:               packageOrderFormatTime(inv.DueAt),
		PaidAt:              packageOrderFormatTime(inv.PaidAt),
		CreatedAt:           inv.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// packageOrderFormatTime 把可空时间格式化为 RFC 3339（UTC）。
func packageOrderFormatTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
