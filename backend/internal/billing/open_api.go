// 开放 API 的账单只读投影。
//
// # 为什么不能复用 client 端的 invoiceDTO
//
// `client` 端的 DTO 是**给账单归属人**看的，包含：
//
//   - `user_id`：归属人自己知道，但第三方集成商不需要，下发等于多泄露一个内部 ID 空间；
//   - `fulfillment_pending` / `requires_refund` / `requires_refund_state`：
//     **内部运营状态**。集成商看到「这单需要退款」会触发他们的客诉流程，
//     而我们可能只是审计打标、实际无需退款；
//   - `refund_cents`：spec 的 `Invoice` schema 未定义此字段。
//
// 因此本投影是**显式裁剪**的独立 DTO，字段与 spec 的 `Invoice` 逐一对应。
// 新增字段前必须先改 spec——这个顺序不能反。
//
// # 归属过滤
//
// 所有查询都以 `apauth.OpenIdentity.UserID`（密钥归属用户）为条件，
// **不从请求参数取 user_id**。开放 API 的任何「按用户查询」如果信任入参，
// 任意一把密钥都能读他人账单。
package billing

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// openInvoiceSortFields 是开放 API 允许的排序字段。
//
// 与 client 端共用同一组字段：spec 里两端的账单列表支持同样的排序，
// 不额外放宽（放宽会让第三方能按 admin 才该用的字段排序，间接探测数据）。
var openInvoiceSortFields = invoiceSortFields

// OpenInvoiceView 是开放 API 的账单投影（字段严格等于 spec 的 Invoice schema）。
type OpenInvoiceView struct {
	ID                  string        `json:"id"`
	InvoiceNo           string        `json:"invoice_no"`
	Type                string        `json:"type"`
	Status              InvoiceStatus `json:"status"`
	Currency            string        `json:"currency"`
	AmountCents         int64         `json:"amount_cents"`
	DiscountCents       int64         `json:"discount_cents"`
	MemberDiscountCents int64         `json:"member_discount_cents"`
	PayableCents        int64         `json:"payable_cents"`
	PaidCents           int64         `json:"paid_cents"`
	OrderID             *string       `json:"order_id"`
	DueAt               *string       `json:"due_at"`
	PaidAt              *string       `json:"paid_at"`
	CreatedAt           string        `json:"created_at"`
}

// newOpenInvoiceView 把领域模型映射成开放投影。
//
// 刻意**丢弃** UserID / OriginInvoiceID / ProductID / BillingCycle / Quantity /
// RefundCents / PartiallyPaid / FulfillmentPending / RequiresRefund* / UpdatedAt。
// 少下发比多下发安全：多下发的字段一旦被集成商依赖，将来就再也删不掉。
func newOpenInvoiceView(i *Invoice) OpenInvoiceView {
	return OpenInvoiceView{
		ID:                  formatID(i.ID),
		InvoiceNo:           i.InvoiceNo,
		Type:                i.Type,
		Status:              i.Status,
		Currency:            i.Currency,
		AmountCents:         i.AmountCents,
		DiscountCents:       i.DiscountCents,
		MemberDiscountCents: i.MemberDiscountCents,
		PayableCents:        i.PayableCents,
		PaidCents:           i.PaidCents,
		OrderID:             formatOptID(i.OrderID),
		DueAt:               formatOptTime(i.DueAt),
		PaidAt:              formatOptTime(i.PaidAt),
		CreatedAt:           formatTime(i.CreatedAt),
	}
}

// OpenBillingHandler 是开放 API 的账单端点。
//
// 依赖只有 `InvoiceService`（列表与详情都已存在），不需要 claims 访问器——
// 归属用户来自 `apauth.OpenIdentityFrom`。
type OpenBillingHandler struct {
	invoices *InvoiceService
}

// NewOpenBillingHandler 构造；nil 依赖拒绝（fail-closed）。
func NewOpenBillingHandler(invoices *InvoiceService) (*OpenBillingHandler, error) {
	if invoices == nil {
		return nil, errors.New("billing: OpenBillingHandler 需要 InvoiceService")
	}
	return &OpenBillingHandler{invoices: invoices}, nil
}

// MountOpen 注册开放 API 的账单路由。
//
// **不套 `requireAuth`**：open 端用 HMAC 签名鉴权，由装配层注入。
// 本方法只负责路径绑定与业务逻辑。
func (h *OpenBillingHandler) MountOpen(r chi.Router) {
	r.Get("/open/invoices", h.handleList)
	r.Get("/open/invoices/{id}", h.handleGet)
}

// handleList 处理 GET /api/v1/open/invoices。
func (h *OpenBillingHandler) handleList(w http.ResponseWriter, r *http.Request) {
	userID, err := openUserID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req, err := httpx.ParsePage(r, clientDefaultPageSize, openInvoiceSortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req = clampPage(req)
	page, size, err := pageParams(req)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	// 开放 API 的账单投影固定按 id DESC（不暴露 sort 参数给集成方）。
	result, err := h.invoices.ListByUser(r.Context(), userID, "id", true, page, size)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]OpenInvoiceView, len(result.Data))
	for i := range result.Data {
		items[i] = newOpenInvoiceView(&result.Data[i])
	}
	httpx.WriteJSON(w, http.StatusOK,
		httpx.NewPage(req, pageTotal(result.Meta.Total), items, r))
}

// handleGet 处理 GET /api/v1/open/invoices/{id}。
//
// # 越权为什么是 404 而不是 403
//
// client / admin 端的口径是「越权 403，不得 404 以掩盖」（API-DESIGN §1.7）——
// 那是给**已登录的账单归属人**看的：他看到 403 会知道「这单不是我的」，
// 是有用信息。
//
// 开放 API 面向**第三方集成商**：他们的密钥只应访问自己服务过的用户
// （即密钥归属用户）。返回 403 会让集成商知道「这个 ID 存在，只是不属于我」，
// 于是账单 ID 变成可枚举的——这是我们不愿意暴露的运营数据规模。
// 因此 open 端统一 404，且**与「id 不存在」完全同响应**。
func (h *OpenBillingHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	userID, err := openUserID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 解析失败直接 404：非法格式与不存在同响应，否则 422 会泄露
	// 「这个路径模式存在、只是参数有要求」。
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "账单不存在"))
		return
	}
	inv, err := h.invoices.Get(r.Context(), id)
	if err != nil {
		// 仓储的「未找到」必须映射成 404，否则会归一成 500 PLT_INTERNAL，
		// 让集成商以为是我们服务故障而去重试。
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	if inv.UserID != userID {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "账单不存在"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newOpenInvoiceView(inv))
}

// openUserID 从开放 API 身份里取归属用户 ID。
//
// 缺失说明鉴权中间件没挂上——这是装配错误（500），不是客户端错误（401）。
// 已通过鉴权的请求不该再因为「没有身份」被拒，那会掩盖装配问题。
func openUserID(r *http.Request) (uint64, error) {
	ident, ok := apauth.OpenIdentityFrom(r.Context())
	if !ok || ident.UserID == 0 {
		return 0, errs.New(errs.CodePLTInternal, "鉴权上下文缺失")
	}
	return ident.UserID, nil
}
