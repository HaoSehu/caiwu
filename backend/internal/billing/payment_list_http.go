package billing

// 客户端支付记录列表 / 详情的 HTTP 适配层（`clientListPayments` / `clientGetPayment`）。
//
// # 契约
//
//	GET /api/v1/client/payments         → 200 分页（PagedEnvelope + Payment[]）
//	GET /api/v1/client/payments/{id}    → 200 Payment / 404
//
// 两条都只声明 200（+404），因此「不存在」与「属于别人」同形 404，
// 与 `cancel.go` / `payment_query.go` / `recharge_http.go` 同一口径。
//
// # 为什么独立 Handler + 独立 Mount
//
// 与 `client_extra_http.go` / `recharge_http.go` 同一裁决：本批次不允许改
// `cmd/api/routes.go`，装配层只需构造本 Handler 并调用 `MountClientPaymentRecords`，
// 与其它 `Mount*` 并存（路径 `/client/payments*` 与账单下的
// `/client/billing/invoices/{id}/payments/{payment_id}` 不重叠，chi 不会冲突）。
//
// # 为什么复用 `Handler`
//
// `subjectID` 的「解析失败一律 403、绝不回退到 0」口径必须全域一致：
// 0 在服务层会被当成系统发起，等于把匿名请求提权成「系统查询」。此处复用
// 同一个 `*Handler`，不另写一份解析。
//
// # DTO
//
// 复用 `client_extra_http.go` 的 `paymentDTO` / `newPaymentDTO`：spec 的
// `Payment` 只有一种形状，两份 DTO 迟早一份补了字段另一份没补（列表里
// 缺 `payment_no` 时客户端无法对账）。状态映射（域内 `failed` → 对外
// `cancelled`）也随之一致。

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// paymentListSortFields 是支付列表允许的排序字段白名单。
//
// 与账单列表一致（`created_at` / `id`）：服务层固定按主键倒序，
// 白名单只用于把「拼错的字段」挡成 422，而不是拼进 ORDER BY（注入面）。
var paymentListSortFields = map[string]bool{"created_at": true, "id": true}

// ClientPaymentsDeps 是客户端支付记录 Handler 的依赖。
type ClientPaymentsDeps struct {
	// Base 提供 claims → 操作人解析（必填）。
	Base *Handler
	// Payments 是支付记录查询用例（必填）。
	//
	// 与 `ClientExtraDeps` 的「可 nil」不同：本 Handler 只服务这两条路由，
	// 少了用例就一条都挂不出来，构造期报错比运行时 404 更容易发现装配缺口。
	Payments *ClientPaymentQueryService
}

// ClientPaymentsHandler 是客户端支付记录的 HTTP 适配层。
//
// 无内部可变状态，可并发共享。
type ClientPaymentsHandler struct {
	base     *Handler
	payments *ClientPaymentQueryService
}

// NewClientPaymentsHandler 构造；任一依赖为 nil 即拒绝（fail-closed）。
func NewClientPaymentsHandler(deps ClientPaymentsDeps) (*ClientPaymentsHandler, error) {
	if deps.Base == nil {
		return nil, errors.New("billing: ClientPaymentsDeps.Base 不能为 nil（复用 claims→操作人解析）")
	}
	if deps.Payments == nil {
		return nil, errors.New("billing: ClientPaymentsDeps.Payments 不能为 nil（否则没有可查询的用例）")
	}
	return &ClientPaymentsHandler{base: deps.Base, payments: deps.Payments}, nil
}

// MountClientPaymentRecords 注册客户端支付记录路由（路径相对 /api/v1）。
//
// 装配层负责套 `requireAuth(manager, authz.TypClient)` 与 claims 注入；
// 本层不重复做认证。
func (h *ClientPaymentsHandler) MountClientPaymentRecords(r chi.Router) {
	r.Get("/client/payments", h.listPayments)
	r.Get("/client/payments/{id}", h.getPayment)
}

// listPayments 处理 GET /client/payments。
func (h *ClientPaymentsHandler) listPayments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.base.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req, err := httpx.ParsePage(r, clientDefaultPageSize, paymentListSortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 先夹上界再转换：links 也必须用夹住后的页码，
	// 否则响应里的 next 会指向服务层根本不会接受的页码。
	req = clampPage(req)
	page, size, err := pageParams(req)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	result, err := h.payments.ListByUser(ctx, userID, page, size)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	items := make([]paymentDTO, len(result.Data))
	for i := range result.Data {
		items[i] = newPaymentDTO(&result.Data[i])
	}
	httpx.WriteJSON(w, http.StatusOK,
		httpx.NewPage(req, pageTotal(result.Meta.Total), items, r))
}

// getPayment 处理 GET /client/payments/{id}。
func (h *ClientPaymentsHandler) getPayment(w http.ResponseWriter, r *http.Request) {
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

	p, err := h.payments.Get(ctx, id, userID)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrPaymentNotFound, "支付记录不存在"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPaymentDTO(p))
}
