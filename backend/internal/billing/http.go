// 本文件是 billing 域的 HTTP 适配层。
//
// 职责边界（《重构任务文档》）：**解析请求 → 调服务 → 写响应**。
// 这里不出现状态机、不直接访问仓储、不拼 SQL。
//
// 契约依据：docs/API-DESIGN.md §1
//   - 路由前缀由装配层挂载到 /api/v1/{client,admin}
//   - 成功：直接返回数据或 {data, meta, links}（分页）
//   - 错误：RFC 9457 application/problem+json（统一经 errs.WriteProblem）
//   - **不用 code=0 信封**
//   - 金额一律 int64 分，JSON 里保持整数（不转字符串、不转 float）
//
// 归属校验：客户端资源的一切查询都以 **claims 里的用户 ID** 为准，
// 绝不信路径参数或 query 里的 user_id（否则可越权枚举他人订单/账单）。
//
// 关于 claims 的获取：本层的 `Deps.ClaimsFrom` 是一个注入的只读访问器
// （签名与设计文档中的 `authz.ClaimsFrom(ctx) (*authz.Claims, bool)` 一致）。
// 之所以注入而不是直接调用 `authz.ClaimsFrom`：该访问器目前在
// `platform/authz` 尚未提供（见 docs/design/p1/BILLING-LIFECYCLE.md §7.3），
// 而本批次不得改动 platform 层。装配层可传入 `authz.ClaimsFrom` 或自己的等价实现，
// 后续 authz 补齐后可直接替换，无需改动本文件。
package billing

import (
	"context"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// 幂等键相关约束（API-DESIGN §1.5）。
const (
	// IdempotencyHeader 是资金类写操作的幂等键请求头。
	IdempotencyHeader = "Idempotency-Key"

	// idempotencyKeyMinLen / idempotencyKeyMaxLen 与 API-DESIGN §1.5 一致。
	idempotencyKeyMinLen = 16
	idempotencyKeyMaxLen = 128

	// clientDefaultPageSize 是客户端列表的默认每页条数（API-DESIGN §1.2）。
	clientDefaultPageSize = 15
	// adminDefaultQueueLimit 是待退款队列的默认条数。
	adminDefaultQueueLimit = 50

	// maxPageParam 是 page 的上限。
	//
	// 服务层的 offset 是 `(page-1)*size` 的 int32 乘法。若放任 page 取到
	// int32 上限，乘法会溢出成负数，SQL OFFSET 直接报错或返回错误数据。
	// 取 (MaxInt32 / MaxPageSize) + 1，保证 `(page-1)*100` 不溢出 int32。
	maxPageParam = math.MaxInt32/MaxPageSize + 1
)

// idempotencyKeyPattern 是幂等键的字符集约束（API-DESIGN §1.5）。
var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// 列表排序白名单。直接把用户输入拼进 ORDER BY 是注入面，
// 因此只允许服务层真实支持的字段（按主键倒序，id 与 created_at 同向）。
var (
	orderSortFields   = map[string]bool{"created_at": true, "id": true}
	invoiceSortFields = map[string]bool{"created_at": true, "id": true}
)

// Deps 是 Handler 依赖的服务与访问器。
//
// 所有字段**必须非 nil**：资金链路上缺任何一环都应启动失败，而不是运行时降级。
type Deps struct {
	Orders     *OrderService
	Invoices   *InvoiceService
	Payments   *InvoicePaymentService
	Refunds    *RefundWorkflow
	ClaimsFrom func(context.Context) (*authz.Claims, bool)
}

// Handler 是 billing 的 HTTP 处理器。
//
// 无内部可变状态，可并发共享。
type Handler struct {
	orders     *OrderService
	invoices   *InvoiceService
	payments   *InvoicePaymentService
	refunds    *RefundWorkflow
	claimsFrom func(context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	if deps.Orders == nil {
		return nil, errors.New("billing: Deps.Orders 不能为 nil")
	}
	if deps.Invoices == nil {
		return nil, errors.New("billing: Deps.Invoices 不能为 nil")
	}
	if deps.Payments == nil {
		return nil, errors.New("billing: Deps.Payments 不能为 nil")
	}
	if deps.Refunds == nil {
		return nil, errors.New("billing: Deps.Refunds 不能为 nil")
	}
	if deps.ClaimsFrom == nil {
		return nil, errors.New("billing: Deps.ClaimsFrom 不能为 nil（否则无法取当前操作人）")
	}
	return &Handler{
		orders:     deps.Orders,
		invoices:   deps.Invoices,
		payments:   deps.Payments,
		refunds:    deps.Refunds,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountClient 注册客户端路由（与其他域一致，路径相对 /api/v1）。
//
// 装配层负责套 `requireAuth(manager, authz.TypClient)`；
// 本层不重复做认证（鉴权由中间件统一完成）。
func (h *Handler) MountClient(r chi.Router) {
	r.Get("/client/billing/orders", h.listClientOrders)
	r.Get("/client/billing/orders/{id}", h.getClientOrder)
	r.Get("/client/billing/invoices", h.listClientInvoices)
	r.Get("/client/billing/invoices/{id}", h.getClientInvoice)
	r.Post("/client/billing/invoices/{id}/pay/balance", h.payInvoiceWithBalance)
}

// MountAdmin 注册管理端路由（与其他域一致）。
//
// 装配层负责套 `requireAuth(manager, authz.TypAdmin)`。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/billing/invoices/requiring_refund", h.listRequiringRefund)
	r.Post("/admin/billing/invoices/{id}/refund_claim", h.claimRefund)
	r.Post("/admin/billing/invoices/{id}/refund", h.refundInvoice)
	r.Post("/admin/billing/invoices/{id}/offset", h.offsetInvoice)
}

// ── 客户端 ──────────────────────────────────────────────────────────────

// listClientOrders 处理 GET /client/billing/orders。
func (h *Handler) listClientOrders(w http.ResponseWriter, r *http.Request) {
	serveClientPage(h, w, r, orderSortFields, h.orders.ListByUser, newOrderDTO)
}

// getClientOrder 处理 GET /client/billing/orders/{id}。
//
// 归属校验必须在 handler：订单服务只回答「这个 ID 是什么」，
// 不知道调用者是谁。
//
// 越权返回 **403**（`IDN_FORBIDDEN`），不是 404：API-DESIGN.md §1.7
// 对 client 端有明确口径——「资源归属校验（越权返回 403，**不得返回 404
// 以掩盖**）」。此前的 404 是为了反枚举，但那是与契约对立的自选口径；
// 审计条目 BE-API-SPEC-403 要求以 API-DESIGN 为准。
//
// 注意区分两种「查不到」：
//   - 资源根本不存在 → 404（不泄露任何归属信息）；
//   - 资源存在但属于别人 → 403（契约规定）。
//
// 后者确实暴露了「该 ID 存在」，这是契约接受的代价；需要反枚举的场景
// 应该由不可枚举的 ID（而非状态码）承担，而不是让实现与契约长期矛盾。
func (h *Handler) getClientOrder(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	o, err := h.orders.Get(ctx, id)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrOrderNotFound, "订单不存在"))
		return
	}
	if o.UserID != userID {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "无权访问该订单"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newOrderDTO(o))
}

// listClientInvoices 处理 GET /client/billing/invoices。
func (h *Handler) listClientInvoices(w http.ResponseWriter, r *http.Request) {
	serveClientPage(h, w, r, invoiceSortFields, h.invoices.ListByUser, newInvoiceDTO)
}

// getClientInvoice 处理 GET /client/billing/invoices/{id}。
//
// 越权口径同 getClientOrder：资源不存在 404，存在但属于别人 403
// （API-DESIGN.md §1.7「越权返回 403，不得返回 404 以掩盖」）。
func (h *Handler) getClientInvoice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	inv, err := h.invoices.Get(ctx, id)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	if inv.UserID != userID {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "无权访问该账单"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newInvoiceDTO(inv))
}

// payInvoiceWithBalance 处理 POST /client/billing/invoices/{id}/pay/balance。
//
// **必须带 Idempotency-Key**：缺键时重复提交会重复扣余额。
// 缺失/格式非法均返回 422（PLT_IDEMPOTENCY_KEY_INVALID）——
// 这是「参数不合法」而非「请求格式错误」（后者才是 400）。
func (h *Handler) payInvoiceWithBalance(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	// 归属、状态与金额校验都在服务层锁内完成；这里不重复判断。
	inv, err := h.payments.PayWithBalance(ctx, id, userID, key)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newInvoiceDTO(inv))
}

// ── 管理端 ──────────────────────────────────────────────────────────────

// listRequiringRefund 处理 GET /admin/billing/invoices/requiring_refund。
//
// 这是**按 state='flagged' 筛的人工队列**，不是通用分页列表：
// 服务层只提供 limit、不提供 total，因此响应为 {"data": [...]} 而非
// {data, meta, links}——伪造一个 total 会让运营误判积压量。
func (h *Handler) listRequiringRefund(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	limit, err := queueLimit(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	list, err := h.invoices.ListRequiringRefund(ctx, limit)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]invoiceDTO, len(list))
	for i := range list {
		items[i] = newInvoiceDTO(&list[i])
	}
	httpx.WriteJSON(w, http.StatusOK, items)
}

// claimRefund 处理 POST /admin/billing/invoices/{id}/refund_claim。
//
// 认领是 CAS（flagged → in_progress），本身幂等于并发安全，不需要幂等键；
// 两人同时点「我来处理」时后到者会收到 409。
func (h *Handler) claimRefund(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	operatorID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	if err := h.refunds.Claim(ctx, id, operatorID); err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	httpx.NoContent(w)
}

// refundInvoice 处理 POST /admin/billing/invoices/{id}/refund。
//
// 请求体：{"reason": "..."}（必填，进入审计与权益回收原因）。
// **必须带 Idempotency-Key**：退款是资金写操作。
//
// 可退上限由本层从账单快照推导（paid_cents - refund_cents）：
// RefundService 的契约明确要求调用方传入 RefundableCents
// （它只负责在锁内用「已退累计 + 本次 <= 上限」兜底）。
func (h *Handler) refundInvoice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	operatorID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body struct {
		Reason string `json:"reason"`
	}
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)
	if body.Reason == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "退款原因不能为空").
			WithFields(errs.FieldError{Field: "reason", Message: "不能为空"}))
		return
	}

	inv, err := h.invoices.Get(ctx, id)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	// 减法而非「已退 + 本次」：两个接近 MaxInt64 的值相加会回绕成负数。
	refundable := inv.PaidCents - inv.RefundCents
	if refundable <= 0 {
		errs.WriteProblem(w, r, errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"账单 %s 无可退金额（已付 %d 分，已退 %d 分）",
			inv.InvoiceNo, inv.PaidCents, inv.RefundCents))
		return
	}
	// 只有真实购买类账单有资金流出，退回余额才是等额返还。充值(recharge)、
	// 补录(manual)、扣款(deduction)、返利(referral_credit) 退到余额等于凭空造钱。
	// 本端点此前绕过该白名单（红字冲正路径 AdminRefundService 早已校验）。
	// 与 admin_extra.go 的 refundableInvoiceTypes 同源，必须保持一致。
	if !refundableInvoiceTypes[inv.Type] {
		errs.WriteProblem(w, r, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %s 类型为 %s，只有新购/续费/附加配置可退回余额（充值/补录/扣款/返利没有对应的资金流出）",
			inv.InvoiceNo, inv.Type))
		return
	}

	if err := h.refunds.Refund(ctx, &RefundInput{
		InvoiceID:       id,
		OperatorID:      operatorID,
		IdempotencyKey:  key,
		Reason:          body.Reason,
		RefundableCents: refundable,
	}); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// offsetInvoice 处理 POST /admin/billing/invoices/{id}/offset。
//
// 手工冲抵不移动资金，因此不要求幂等键；但必须写明依据（唯一的事后解释）。
func (h *Handler) offsetInvoice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	operatorID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body struct {
		Note string `json:"note"`
	}
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	if err := h.refunds.Offset(ctx, id, operatorID, strings.TrimSpace(body.Note)); err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrInvoiceNotFound, "账单不存在"))
		return
	}
	httpx.NoContent(w)
}

// ── 请求解析辅助 ────────────────────────────────────────────────────────

// serveClientPage 是客户端订单/账单列表的共用骨架。
//
// 两端列表只在「服务方法」与「DTO 映射」上不同：分页解析、归属取值、
// 空切片归一与响应信封完全一致。抽出来是为了避免两处逻辑漂移
// （例如一处加了 page 上界、另一处忘了）。
//
// **userID 一律取自 claims**，不从 query 或路径读——否则可越权枚举他人数据。
func serveClientPage[T any, D any](
	h *Handler,
	w http.ResponseWriter,
	r *http.Request,
	sortFields map[string]bool,
	list func(ctx context.Context, userID uint64, sortField string, desc bool, page, size int32) (*Page[T], error),
	toDTO func(*T) D,
) {
	ctx := r.Context()
	userID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req, err := httpx.ParsePage(r, clientDefaultPageSize, sortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 先夹住 page 上界再转换：links 也必须用夹住后的值，
	// 否则响应里的 self/next 会指向一个服务层根本不会接受的页码。
	req = clampPage(req)
	page, size, err := pageParams(req)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	sortField, sortDesc := primarySort(req)
	result, err := list(ctx, userID, sortField, sortDesc, page, size)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	items := make([]D, len(result.Data))
	for i := range result.Data {
		items[i] = toDTO(&result.Data[i])
	}
	httpx.WriteJSON(w, http.StatusOK,
		httpx.NewPage(req, pageTotal(result.Meta.Total), items, r))
}

// primarySort 从分页请求里取首个排序字段与方向（多字段只取第一个）。
//
// 列表 SQL 只支持单键排序（created_at / id 白名单）；契约允许多字段，但实现
// 取首个即可覆盖实际用法。无 sort 时回落默认 (id, DESC)——与旧固定行为一致。
func primarySort(req httpx.PageRequest) (field string, desc bool) {
	if len(req.Sort) == 0 {
		return "id", true
	}
	return req.Sort[0].Field, req.Sort[0].Desc
}

// subjectID 返回当前操作人的 ID（claims.sub）。
//
// claims 由鉴权中间件注入。解析失败一律 403——**不得回退到 0**：
// 0 在服务层会被当作「系统发起」，等于把匿名请求提权成系统操作。
func (h *Handler) subjectID(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体无法识别")
	}
	return id, nil
}

// pathID 解析路径中的正整数 ID（路由参数名固定为 id）。
func pathID(r *http.Request) (uint64, error) {
	const name = "id"
	raw := strings.TrimSpace(chi.URLParam(r, name))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "路径参数 %s 必须是正整数", name).
			WithFields(errs.FieldError{Field: name, Message: "必须是正整数"})
	}
	return id, nil
}

// idempotencyKey 读取并校验 Idempotency-Key 请求头。
//
// 缺失或格式非法都返回 422：幂等键是**参数**，不是请求的语法结构，
// 按语义应归入「参数校验失败」而不是 400 Bad Request。
func idempotencyKey(r *http.Request) (string, error) {
	key := strings.TrimSpace(r.Header.Get(IdempotencyHeader))
	invalid := func(msg string) error {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, msg).
			WithFields(errs.FieldError{Field: IdempotencyHeader, Message: msg})
	}
	if key == "" {
		return "", invalid("资金类写操作必须提供 Idempotency-Key")
	}
	if len(key) < idempotencyKeyMinLen || len(key) > idempotencyKeyMaxLen {
		return "", invalid("Idempotency-Key 长度必须在 16..128 之间")
	}
	if !idempotencyKeyPattern.MatchString(key) {
		return "", invalid("Idempotency-Key 只能包含字母、数字、下划线与连字符")
	}
	return key, nil
}

// queueLimit 解析待退款队列的 limit 参数。
//
// 越界时归一到默认值而不是报错：管理端页面不应因一个非法 query 白屏。
func queueLimit(r *http.Request) (int32, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return adminDefaultQueueLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, errs.New(errs.CodePLTValidationFailed, "limit 必须是整数").
			WithFields(errs.FieldError{Field: "limit", Message: "必须是整数"})
	}
	if n <= 0 || n > MaxPageSize {
		return adminDefaultQueueLimit, nil
	}
	// 此处 n ∈ [1, MaxPageSize]，转换必然落在 int32 内。
	return int32(n), nil //nolint:gosec // G109 误报：上面已把 n 限制在 1..100
}

// clampPage 限制 page 上界，避免服务层 `(page-1)*size` 的 int32 溢出。
func clampPage(p httpx.PageRequest) httpx.PageRequest {
	if p.Page > maxPageParam {
		p.Page = maxPageParam
	}
	return p
}

// pageParams 把已归一的新分页参数转成服务层需要的 int32。
//
// 这里的上界判断不是形式主义：`maxPageParam` 与 `MaxPageSize` 已保证
// 落在 int32 内，转换因此安全；显式检查让 gosec G115 与读者都能确认这一点。
func pageParams(p httpx.PageRequest) (page, size int32, err error) {
	p = clampPage(p)
	if p.Page < 1 || p.PageSize < 1 || p.Page > maxPageParam || p.PageSize > MaxPageSize {
		return 0, 0, errs.New(errs.CodePLTValidationFailed, "分页参数超出允许范围").
			WithFields(errs.FieldError{Field: "page", Message: "超出允许范围"})
	}
	// 上界判断已保证二者都在 int32 内。
	return int32(p.Page), int32(p.PageSize), nil
}

// pageTotal 把 int64 总数安全收敛到 httpx.NewPage 的 int 入参。
func pageTotal(total int64) int {
	if total < 0 {
		return 0
	}
	if total > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(total)
}

// notFoundIf 把「资源不存在」的哨兵错误映射为 404 problem+json。
//
// 服务层对不存在的记录返回的是裸哨兵错误（无业务码），
// 若直接交给 WriteProblem 会变成 500。这里只在 errors.Is 命中时改写，
// 其余错误（含已带业务码的错误）原样返回。
func notFoundIf(err, sentinel error, detail string) error {
	if errors.Is(err, sentinel) {
		return errs.New(errs.CodePLTNotFound, detail)
	}
	return err
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────
//
// 金额字段全部是 int64（整数分），不做字符串化、不做 float 转换（红线）。
// ID 对外暴露为字符串（API-DESIGN §1.1：避免 JS 大整数精度问题）。

type orderDTO struct {
	ID                  string      `json:"id"`
	OrderNo             string      `json:"order_no"`
	ProductID           *string     `json:"product_id"`
	Type                string      `json:"type"`
	Status              OrderStatus `json:"status"`
	Currency            string      `json:"currency"`
	AmountCents         int64       `json:"amount_cents"`
	DiscountCents       int64       `json:"discount_cents"`
	MemberDiscountCents int64       `json:"member_discount_cents"`
	PaidCents           int64       `json:"paid_cents"`
	RefundCents         int64       `json:"refund_cents"`
	BillingCycle        string      `json:"billing_cycle"`
	Quantity            uint32      `json:"quantity"`
	ServiceID           *string     `json:"service_id"`
	PaidAt              *string     `json:"paid_at"`
	RefundedAt          *string     `json:"refunded_at"`
	CancelledAt         *string     `json:"cancelled_at"`
	CreatedAt           string      `json:"created_at"`
}

type invoiceDTO struct {
	ID                  string        `json:"id"`
	InvoiceNo           string        `json:"invoice_no"`
	UserID              string        `json:"user_id"`
	OrderID             *string       `json:"order_id"`
	OriginInvoiceID     *string       `json:"origin_invoice_id"`
	ProductID           *string       `json:"product_id"`
	Type                string        `json:"type"`
	Status              InvoiceStatus `json:"status"`
	Currency            string        `json:"currency"`
	BillingCycle        string        `json:"billing_cycle"`
	Quantity            uint32        `json:"quantity"`
	AmountCents         int64         `json:"amount_cents"`
	DiscountCents       int64         `json:"discount_cents"`
	MemberDiscountCents int64         `json:"member_discount_cents"`
	PayableCents        int64         `json:"payable_cents"`
	PaidCents           int64         `json:"paid_cents"`
	RefundCents         int64         `json:"refund_cents"`
	// PartiallyPaid 是派生状态（0 < paid < payable），不落库。
	PartiallyPaid       bool                `json:"partially_paid"`
	DueAt               *string             `json:"due_at"`
	PaidAt              *string             `json:"paid_at"`
	CancelledAt         *string             `json:"cancelled_at"`
	FulfillmentPending  bool                `json:"fulfillment_pending"`
	RequiresRefund      bool                `json:"requires_refund"`
	RequiresRefundState RequiresRefundState `json:"requires_refund_state"`
	CreatedAt           string              `json:"created_at"`
	UpdatedAt           string              `json:"updated_at"`
}

func newOrderDTO(o *Order) orderDTO {
	return orderDTO{
		ID:                  formatID(o.ID),
		OrderNo:             o.OrderNo,
		ProductID:           formatOptID(o.ProductID),
		Type:                o.Type,
		Status:              o.Status,
		Currency:            o.Currency,
		AmountCents:         o.AmountCents,
		DiscountCents:       o.DiscountCents,
		MemberDiscountCents: o.MemberDiscountCents,
		PaidCents:           o.PaidCents,
		RefundCents:         o.RefundCents,
		BillingCycle:        o.BillingCycle,
		Quantity:            o.Quantity,
		ServiceID:           formatOptID(o.ServiceID),
		PaidAt:              formatOptTime(o.PaidAt),
		RefundedAt:          formatOptTime(o.RefundedAt),
		CancelledAt:         formatOptTime(o.CancelledAt),
		CreatedAt:           formatTime(o.CreatedAt),
	}
}

func newInvoiceDTO(i *Invoice) invoiceDTO {
	return invoiceDTO{
		ID:                  formatID(i.ID),
		InvoiceNo:           i.InvoiceNo,
		UserID:              formatID(i.UserID),
		OrderID:             formatOptID(i.OrderID),
		OriginInvoiceID:     formatOptID(i.OriginInvoiceID),
		ProductID:           formatOptID(i.ProductID),
		Type:                i.Type,
		Status:              i.Status,
		Currency:            i.Currency,
		BillingCycle:        i.BillingCycle,
		Quantity:            i.Quantity,
		AmountCents:         i.AmountCents,
		DiscountCents:       i.DiscountCents,
		MemberDiscountCents: i.MemberDiscountCents,
		PayableCents:        i.PayableCents,
		PaidCents:           i.PaidCents,
		RefundCents:         i.RefundCents,
		PartiallyPaid:       i.PartiallyPaid(),
		DueAt:               formatOptTime(i.DueAt),
		PaidAt:              formatOptTime(i.PaidAt),
		CancelledAt:         formatOptTime(i.CancelledAt),
		FulfillmentPending:  i.FulfillmentPending,
		RequiresRefund:      i.RequiresRefund,
		RequiresRefundState: i.RequiresRefundState,
		CreatedAt:           formatTime(i.CreatedAt),
		UpdatedAt:           formatTime(i.UpdatedAt),
	}
}

// formatID 把自增主键渲染成字符串（API-DESIGN §1.1）。
func formatID(id uint64) string { return strconv.FormatUint(id, 10) }

func formatOptID(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := formatID(*id)
	return &s
}

// formatTime 以 RFC 3339（UTC）渲染时间（API-DESIGN §1.1）。
func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func formatOptTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatTime(*t)
	return &s
}
