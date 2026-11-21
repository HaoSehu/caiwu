// manual_entry_http.go —— 手工录单 / 手工建账单的 HTTP 适配层。
//
// 职责边界与 http.go 一致：**解析请求 → 调服务 → 写响应**。这里不判会员状态、
// 不校验金额策略、不碰仓储——业务判定全在 `manual_entry.go` 的用例层。
//
// # 覆盖的 operationId
//
//	POST /admin/identity/users/{id}/manual_orders      adminCreateManualOrder
//	POST /admin/identity/users/{id}/manual_invoices    adminCreateManualInvoice
//
// 两者都要求 `Idempotency-Key`（契约的 `IdempotencyKeyRequired` 参数）：
// 缺键或格式非法一律 422 `PLT_IDEMPOTENCY_KEY_INVALID`，且**在解析请求体之前**
// 拒绝——键是资金写操作的准入条件，不是请求体的一部分。
//
// # 为什么单独一个 Handler（不并进 Handler.MountAdmin）
//
// 与 `ServiceOpsHandler` / `AdminStaffHandler` 完全同一裁决：
// `cmd/api/routes.go` 的 `apiRoutes` 与 `api/openapi.yaml` 属于协调者统一维护
// 的装配文件（本批次禁改），`verifyRouteTable` 会把「已注册但不在表中」判为
// 致命错误。因此本文件只提供 `MountAdminExtra`，由协调者在同一次提交里：
//
//  1. `apiRoutes` 增加两条（authAdmin, domain=identity, wired=true）；
//  2. admin 分组内调用 `handlers.manualEntry.MountAdminExtra(r)`；
//  3. `probeCovered` 里同样追加该调用；
//  4. `api/openapi.yaml` 两个 operation 的 `x-implemented` 置 true。
//
// 接线完成前这两条端点不对外暴露（404），而不是「挂上了但路由表没登记」。
//
// # 响应为什么带 user 摘要
//
// OpenAPI 的 `AdminOrder` / `AdminInvoice` 都嵌入了 `user`（`AdminUserBrief`）。
// 补录刚创建的单据，前端要在成功提示里显示「给谁补的」，因此这里直接用
// 目标会员（服务层已确认存在）填摘要，而不是再查一次。
//
// # 写能力未接入时的响应
//
// 用例层在写能力为 nil 时返回 422 + 明确说明（`ErrManualEntryUnwired`）。
// 本层把它映射成同码的业务错误而不是 500：这是**能力缺口**，不是服务端 bug，
// 但也不能伪装成 201（伪造的 201 会让运营拿一个不存在的单号去对账）。
package identity

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/idempotency"
)

// manualEntryCurrencyCNY 是补录单据的默认币种。
//
// 当前只支持人民币：`billing_orders.currency` 的默认值也是 CNY，而手工补录
// 还没有任何多币种来源（请求体不带币种）。写路径返回空币种时回落到它，
// 避免响应里出现空字符串（前端会把它当成一个未知币种渲染）。
const manualEntryCurrencyCNY = "CNY"

// manualEntryCurrencyOrCNY 在币种为空时回落到 CNY。
func manualEntryCurrencyOrCNY(c string) string {
	if c == "" {
		return manualEntryCurrencyCNY
	}
	return c
}

const (
	// manualEntryBodyLimit 是补录请求体的上限。
	//
	// 最大字段组合是「100 行明细（每行含 description + 金额） + 每行可选
	// config 对象 + reason 500 字」。32KB 对纯文本明细足够，同时能挡住把
	// 大文件塞进 config 的误用。
	manualEntryBodyLimit = 32 << 10

	// 补录端点的相对路径（与 openapi 逐字一致）。
	manualOrdersPath   = "/admin/identity/users/{id}/manual_orders"
	manualInvoicesPath = "/admin/identity/users/{id}/manual_invoices"

	// manualOrderLocationPfx / manualInvoiceLocationPfx 是 201 的 Location 前缀。
	//
	// 单据归属 billing 域，因此指向 billing 的详情端点而不是 identity 的路径：
	// 补录创建出来的是一张**订单/账单**，客户端下一步要读的就是它。
	manualOrderLocationPfx   = "/api/v1/admin/billing/orders/"
	manualInvoiceLocationPfx = "/api/v1/admin/billing/invoices/"
)

// ManualEntryHandlerDeps 是补录端点 HTTP 层的依赖集合。
type ManualEntryHandlerDeps struct {
	// Base 提供 claims 解析与错误映射（与 Handler 同一份口径）。
	Base *Handler
	// Entry 是补录用例层（必填）。
	Entry *ManualEntryService
}

// ManualEntryHandler 是补录端点的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewManualEntryHandler 构造。
type ManualEntryHandler struct {
	base  *Handler
	entry *ManualEntryService
}

// NewManualEntryHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewManualEntryHandler(deps ManualEntryHandlerDeps) (*ManualEntryHandler, error) {
	switch {
	case deps.Base == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ManualEntryHandlerDeps.Base 不能为 nil（否则无法解析身份与映射错误）")
	case deps.Entry == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ManualEntryHandlerDeps.Entry 不能为 nil（否则补录端点无实现）")
	}
	return &ManualEntryHandler{base: deps.Base, entry: deps.Entry}, nil
}

// MountAdminExtra 注册补录路由（装配层负责套 `requireAuth(admin)`）。
func (h *ManualEntryHandler) MountAdminExtra(r chi.Router) {
	r.Post(manualOrdersPath, h.handleCreateManualOrder)
	r.Post(manualInvoicesPath, h.handleCreateManualInvoice)
}

// ── handlers ────────────────────────────────────────────────────────────

// handleCreateManualOrder 处理 POST /admin/identity/users/{id}/manual_orders。
func (h *ManualEntryHandler) handleCreateManualOrder(w http.ResponseWriter, r *http.Request) {
	adminID, userID, key, ok := h.begin(w, r)
	if !ok {
		return
	}
	var body manualOrderRequest
	if err := httpx.DecodeJSON(w, r, &body, manualEntryBodyLimit); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	items := make([]ManualOrderItemInput, 0, len(body.Items))
	for _, it := range body.Items {
		productID, perr := positiveManualID(it.ProductID, "items.product_id")
		if perr != nil {
			h.base.writeError(w, r, perr)
			return
		}
		qty, perr := positiveManualQuantity(it.Quantity)
		if perr != nil {
			h.base.writeError(w, r, perr)
			return
		}
		items = append(items, ManualOrderItemInput{
			ProductID: productID, Quantity: qty, Config: it.Config,
		})
	}

	res, err := h.entry.CreateOrder(r.Context(), &ManualOrderInput{
		UserID: userID, AdminID: adminID, Items: items,
		Reason: body.Reason, IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 目标会员已由用例层确认存在；摘要用 ID 之外的字段需要它自己再读一次，
	// 因此这里沿用服务层返回的单据与路径参数（账号/昵称在补录成功提示里
	// 不是必需信息，缺省为空串比多一次跨层读更稳）。
	httpx.Created(w, manualOrderLocationPfx+idString(res.ID), newManualOrderDTO(res, userID))
}

// handleCreateManualInvoice 处理 POST /admin/identity/users/{id}/manual_invoices。
func (h *ManualEntryHandler) handleCreateManualInvoice(w http.ResponseWriter, r *http.Request) {
	adminID, userID, key, ok := h.begin(w, r)
	if !ok {
		return
	}
	var body manualInvoiceRequest
	if err := httpx.DecodeJSON(w, r, &body, manualEntryBodyLimit); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	items, perr := parseManualInvoiceItems(body.Items)
	if perr != nil {
		h.base.writeError(w, r, perr)
		return
	}

	res, err := h.entry.CreateInvoice(r.Context(), &ManualInvoiceInput{
		UserID: userID, AdminID: adminID, Type: body.Type,
		Items: items, Reason: body.Reason, IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Created(w, manualInvoiceLocationPfx+idString(res.ID), newManualInvoiceDTO(res, userID))
}

// begin 是两条补录端点的公共前置：鉴权 → 操作人 → 路径 ID → 幂等键。
//
// 顺序是硬要求：鉴权先于一切（匿名请求不该触发任何解析），幂等键先于请求体
// （资金写操作缺键时不值得再解析一次 payload）。
// 返回 false 表示响应已写出。
func (h *ManualEntryHandler) begin(w http.ResponseWriter, r *http.Request) (
	adminID, userID uint64, key string, ok bool) {
	if err := h.base.requireAdmin(r.Context()); err != nil {
		h.base.writeError(w, r, err)
		return 0, 0, "", false
	}
	c, err := h.base.claims(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return 0, 0, "", false
	}
	adminID, err = subjectID(c)
	if err != nil {
		h.base.writeError(w, r, err)
		return 0, 0, "", false
	}
	userID, err = pathID(r)
	if err != nil {
		h.base.writeError(w, r, err)
		return 0, 0, "", false
	}
	key = strings.TrimSpace(r.Header.Get(idempotency.KeyHeader))
	if verr := idempotency.ValidateKey(key); verr != nil {
		h.base.writeError(w, r, verr)
		return 0, 0, "", false
	}
	return adminID, userID, key, true
}

// writeError 先处理补录域哨兵，其余委托 base。
func (h *ManualEntryHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	// 能力缺口已经是 422 业务错误（用例层构造时带了 detail），
	// 这里只保证 cause 链不丢，便于日志区分「能力缺口」与「参数错误」。
	if errors.Is(err, ErrManualEntryUnwired) {
		if e := errs.As(err); e != nil {
			errs.WriteProblem(w, r, e)
			return
		}
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"手工补录尚未接入").WithCause(err))
		return
	}
	h.base.writeError(w, r, err)
}

// ── 请求体 ──────────────────────────────────────────────────────────────

// manualOrderRequest 对齐 OpenAPI `adminCreateManualOrder` 的请求体。
//
// `product_id` 用 string 接收：ID 对外恒为十进制字符串（API-DESIGN §1.1），
// 用 uint64 接收会让超过 2^53 的 ID 在前端已失真。
type manualOrderRequest struct {
	Items  []manualOrderItemRequest `json:"items"`
	Reason string                   `json:"reason"`
}

// manualOrderItemRequest 是录单的一行明细。
type manualOrderItemRequest struct {
	ProductID string          `json:"product_id"`
	Quantity  int             `json:"quantity"`
	Config    json.RawMessage `json:"config,omitempty"`
}

// manualInvoiceRequest 对齐 OpenAPI `adminCreateManualInvoice` 的请求体。
type manualInvoiceRequest struct {
	Type   string                     `json:"type"`
	Items  []manualInvoiceItemRequest `json:"items"`
	Reason string                     `json:"reason"`
}

// manualInvoiceItemRequest 是账单的一行明细（对应 OpenAPI `InvoiceItem`）。
type manualInvoiceItemRequest struct {
	Description string  `json:"description"`
	AmountCents int64   `json:"amount_cents"`
	ProductID   *string `json:"product_id,omitempty"`
	ServiceID   *string `json:"service_id,omitempty"`
}

// ── 入参归一 ────────────────────────────────────────────────────────────

// positiveManualID 解析对外字符串 ID（正整数）。
//
// 空串报「不能为空」而不是「必须是正整数」：前者是漏填，后者是填错，
// 两者的修法不同。
func positiveManualID(raw, field string) (uint64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, invalidField(field, "不能为空")
	}
	return positiveUint64(trimmed, field)
}

// positiveManualQuantity 校验单行数量。
//
// 用 int 接收再判负：JSON 里的 `1.5` 会在解码阶段就失败（int 不接受小数），
// 而负数能进来，必须在语义层显式拒绝。
func positiveManualQuantity(v int) (uint32, error) {
	if v <= 0 {
		return 0, invalidField("items.quantity", "必须大于 0")
	}
	if v > maxManualQuantityPerItem {
		return 0, invalidField("items.quantity",
			"不得超过 1000000")
	}
	return uint32(v), nil
}

// parseManualInvoiceItems 把请求体明细转成域输入。
func parseManualInvoiceItems(raw []manualInvoiceItemRequest) ([]ManualInvoiceItemInput, error) {
	out := make([]ManualInvoiceItemInput, 0, len(raw))
	for _, it := range raw {
		item := ManualInvoiceItemInput{
			Description: it.Description,
			AmountCents: it.AmountCents,
		}
		if it.ProductID != nil && strings.TrimSpace(*it.ProductID) != "" {
			id, err := positiveUint64(*it.ProductID, "items.product_id")
			if err != nil {
				return nil, err
			}
			item.ProductID = &id
		}
		if it.ServiceID != nil && strings.TrimSpace(*it.ServiceID) != "" {
			id, err := positiveUint64(*it.ServiceID, "items.service_id")
			if err != nil {
				return nil, err
			}
			item.ServiceID = &id
		}
		out = append(out, item)
	}
	return out, nil
}

// ── 响应 DTO ────────────────────────────────────────────────────────────

// manualOrderDTO 对齐 OpenAPI `AdminOrder`（= Order + user + remark）。
//
// 只填必填项与补录场景真实存在的字段：`service_id` / `paid_at` 在补录刚
// 创建时为 null，凭空输出会让前端以为「已经挂上服务了」。
type manualOrderDTO struct {
	ID            string             `json:"id"`
	OrderNo       string             `json:"order_no"`
	Type          string             `json:"type"`
	Status        string             `json:"status"`
	Currency      string             `json:"currency"`
	AmountCents   int64              `json:"amount_cents"`
	DiscountCents int64              `json:"discount_cents"`
	PayableCents  int64              `json:"payable_cents"`
	InvoiceID     *string            `json:"invoice_id"`
	CreatedAt     string             `json:"created_at"`
	User          manualUserBriefDTO `json:"user"`
	Remark        *string            `json:"remark"`
}

// manualInvoiceDTO 对齐 OpenAPI `AdminInvoice`（= Invoice + user + 退款标记 …）。
type manualInvoiceDTO struct {
	ID                  string                 `json:"id"`
	InvoiceNo           string                 `json:"invoice_no"`
	Type                string                 `json:"type"`
	Status              string                 `json:"status"`
	Currency            string                 `json:"currency"`
	AmountCents         int64                  `json:"amount_cents"`
	DiscountCents       int64                  `json:"discount_cents"`
	MemberDiscountCents int64                  `json:"member_discount_cents"`
	PayableCents        int64                  `json:"payable_cents"`
	PaidCents           int64                  `json:"paid_cents"`
	OrderID             *string                `json:"order_id"`
	Items               []manualInvoiceItemDTO `json:"items"`
	DueAt               *string                `json:"due_at"`
	PaidAt              *string                `json:"paid_at"`
	CreatedAt           string                 `json:"created_at"`
	User                manualUserBriefDTO     `json:"user"`
	RequiresRefund      bool                   `json:"requires_refund"`
	ProvisionStatus     string                 `json:"provision_status"`
	Refunds             []any                  `json:"refunds"`
}

// manualInvoiceItemDTO 对齐 OpenAPI `InvoiceItem`。
type manualInvoiceItemDTO struct {
	Description string  `json:"description"`
	AmountCents int64   `json:"amount_cents"`
	ProductID   *string `json:"product_id"`
	ServiceID   *string `json:"service_id"`
}

// manualUserBriefDTO 对齐 OpenAPI `AdminUserBrief`。
//
// 补录响应只带 `id`：`account` 需要额外一次读会员，而补录成功的提示只需要
// 「给哪个 ID 补的」。契约里 `account` 是必填，因此留空串而不是省略键
// （省略会让前端 `user.account` 变成 undefined 并在模板里渲染成 "undefined"）。
type manualUserBriefDTO struct {
	ID           string `json:"id"`
	Account      string `json:"account"`
	DisplayName  string `json:"display_name"`
	PhoneMasked  string `json:"phone_masked"`
	CustomerType string `json:"customer_type"`
}

// newManualOrderDTO 组装订单响应。
func newManualOrderDTO(res *ManualOrderResult, userID uint64) manualOrderDTO {
	return manualOrderDTO{
		ID:            idString(res.ID),
		OrderNo:       res.OrderNo,
		Type:          res.Type,
		Status:        res.Status,
		Currency:      manualEntryCurrencyOrCNY(res.Currency),
		AmountCents:   res.AmountCents,
		DiscountCents: res.DiscountCents,
		PayableCents:  res.PayableCents,
		InvoiceID:     optIDString(res.InvoiceID),
		CreatedAt:     timeValue(res.CreatedAt),
		User:          manualUserBriefDTO{ID: idString(userID)},
		Remark:        res.Remark,
	}
}

// newManualInvoiceDTO 组装账单响应。
func newManualInvoiceDTO(res *ManualInvoiceResult, userID uint64) manualInvoiceDTO {
	items := make([]manualInvoiceItemDTO, 0, len(res.Items))
	for i := range res.Items {
		it := &res.Items[i]
		items = append(items, manualInvoiceItemDTO{
			Description: it.Description,
			AmountCents: it.AmountCents,
			ProductID:   optIDString(it.ProductID),
			ServiceID:   optIDString(it.ServiceID),
		})
	}
	return manualInvoiceDTO{
		ID:                  idString(res.ID),
		InvoiceNo:           res.InvoiceNo,
		Type:                res.Type,
		Status:              res.Status,
		Currency:            manualEntryCurrencyOrCNY(res.Currency),
		AmountCents:         res.AmountCents,
		DiscountCents:       res.DiscountCents,
		MemberDiscountCents: res.MemberDiscountCents,
		PayableCents:        res.PayableCents,
		PaidCents:           res.PaidCents,
		OrderID:             optIDString(res.OrderID),
		Items:               items,
		DueAt:               optTimeValue(res.DueAt),
		PaidAt:              optTimeValue(res.PaidAt),
		CreatedAt:           timeValue(res.CreatedAt),
		User:                manualUserBriefDTO{ID: idString(userID)},
		RequiresRefund:      false,
		ProvisionStatus:     "none",
		Refunds:             []any{},
	}
}

// 编译期断言：`*UserService` 满足补录目标的只读契约。
var _ ManualEntryUserReader = (*UserService)(nil)
