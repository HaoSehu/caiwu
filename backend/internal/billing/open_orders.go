// 开放 API 的订单与流水只读投影。
//
// # 与账单投影（open_api.go）同一原则
//
//   - **显式裁剪**：只下发 spec `Order` / `LedgerEntry` schema 里定义的字段，
//     内部运营状态（待退款标记、履约状态、操作人）不下发；
//   - **归属来自密钥**：user_id 一律取 `apauth.OpenIdentity.UserID`，
//     绝不从请求参数取——否则任意一把密钥都能读他人数据；
//   - **越权 404**：开放端统一 404，与「不存在」同响应（见 open_api.go 的详述）。
package billing

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// OpenOrderView 是开放 API 的订单投影。
//
// 刻意**丢弃** UserID / ProductID / ServiceID / ProductSnapshot / RefundCents /
// CancelledAt / MemberDiscountCents：集成商需要的是「这单买了什么、多少钱、
// 什么状态」，内部 ID 与快照 JSON 不下发（快照里可能含配置项与上游信息）。
type OpenOrderView struct {
	ID             string      `json:"id"`
	OrderNo        string      `json:"order_no"`
	Type           string      `json:"type"`
	Status         OrderStatus `json:"status"`
	Currency       string      `json:"currency"`
	AmountCents    int64       `json:"amount_cents"`
	DiscountCents  int64       `json:"discount_cents"`
	PaidCents      int64       `json:"paid_cents"`
	BillingCycle   string      `json:"billing_cycle"`
	Quantity       uint32      `json:"quantity"`
	PaidAt         *string     `json:"paid_at"`
	CreatedAt      string      `json:"created_at"`
}

// newOpenOrderView 把领域模型映射成开放投影。
func newOpenOrderView(o *Order) OpenOrderView {
	return OpenOrderView{
		ID:            formatID(o.ID),
		OrderNo:       o.OrderNo,
		Type:          o.Type,
		Status:        o.Status,
		Currency:      o.Currency,
		AmountCents:   o.AmountCents,
		DiscountCents: o.DiscountCents,
		PaidCents:     o.PaidCents,
		BillingCycle:  o.BillingCycle,
		Quantity:      o.Quantity,
		PaidAt:        formatOptTime(o.PaidAt),
		CreatedAt:     formatTime(o.CreatedAt),
	}
}

// OpenOrdersHandler 提供开放 API 的订单端点。
type OpenOrdersHandler struct {
	orders *OrderService
}

// NewOpenOrdersHandler 构造。
func NewOpenOrdersHandler(orders *OrderService) (*OpenOrdersHandler, error) {
	if orders == nil {
		return nil, errs.New(errs.CodePLTInternal, "billing: OpenOrdersHandler 需要 OrderService")
	}
	return &OpenOrdersHandler{orders: orders}, nil
}

// MountOpen 注册开放 API 的订单路由。
func (h *OpenOrdersHandler) MountOpen(r chi.Router) {
	r.Get("/open/orders", h.handleList)
	r.Get("/open/orders/{id}", h.handleGet)
}

// handleList 处理 GET /api/v1/open/orders。
func (h *OpenOrdersHandler) handleList(w http.ResponseWriter, r *http.Request) {
	userID, err := openUserID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req, err := httpx.ParsePage(r, clientDefaultPageSize, nil)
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
	// 固定 id DESC：不把 sort 暴露给集成方（与本仓 open 账单同口径）。
	result, err := h.orders.ListByUser(r.Context(), userID, "id", true, page, size)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]OpenOrderView, len(result.Data))
	for i := range result.Data {
		items[i] = newOpenOrderView(&result.Data[i])
	}
	httpx.WriteJSON(w, http.StatusOK,
		httpx.NewPage(req, pageTotal(result.Meta.Total), items, r))
}

// handleGet 处理 GET /api/v1/open/orders/{id}。
func (h *OpenOrdersHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	userID, err := openUserID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "订单不存在"))
		return
	}
	order, err := h.orders.Get(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrOrderNotFound, "订单不存在"))
		return
	}
	if order.UserID != userID {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "订单不存在"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newOpenOrderView(order))
}
