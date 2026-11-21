package services

// 本文件是 services 域的 HTTP 层。
//
// 职责边界（《重构任务文档》第二节）：handler 只做
// 「解析请求 → 调服务 → 写响应」，不含业务逻辑。状态判断、金额计算、
// 归属校验、分页归一化全部在域服务里完成，这里只做传输层映射。
//
// # 响应约定（API-DESIGN.md §1 / ADR-014）
//
//   - 成功：一律 `httpx.WriteJSON`（含 `{code:0,message:"ok",data:...}` 信封）。
//     **payload 直接是要返回的结构体，不要再套一层 `{data:...}`**：
//     那会产生 `{"data":{"data":...}}` 的双层嵌套（sms 域 package.go 有同款注释）。
//   - 失败：一律 `errs.WriteProblem`（RFC 9457 problem+json），禁手写错误 JSON。
//   - 金额：整数分，JSON 里仍是数字（不转字符串、不转 float）。
//   - ID：对外十进制字符串（避免 JS 精度丢失），内部仍 uint64。
//   - 时间：RFC 3339 带时区。
//   - 分页：`httpx.ParsePage` + `httpx.NewPage`（本批只有操作日志类端点需要，
//     而它属 catalog；本域没有分页端点）。
//
// # 鉴权边界
//
// `/client/*` 与 `/admin/*` 由装配层套 `requireAuth`，claims 由中间件写入
// context，handler 经 `Deps.ClaimsFrom` 只读获取。**绝不接受** `user_id`
// 查询参数或请求体字段：那会让任何登录用户操作别人的服务。
//
// 越权（服务存在但属于他人）一律 **404**，不是 403——403 会泄露存在性。
//
// # 控制台动作端点挂在哪
//
// 电源/改密/重装/VNC/NAT/安全组这些「要出站调上游插件」的端点**不**在本文件
// 的 `MountClient` 里，而是按能力拆成独立 handler 与独立 Mount 方法
// （`MountClientPower` / `MountClientReinstall` / `MountClientVncNat` /
// `MountClientSecurityGroup`）。原因：`cmd/api/routes.go` 的 `apiRoutes` 是
// 路由唯一清单，由协调者串行收口；分文件挂载避免并行批次在同一处互相踩。
//
// 本文件只承载「纯本地读写」的端点（改名、自动续费、连接信息、指标、
// 模块状态、续费报价/下单、批量主机名）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// pathParamID 是 chi 路由里的服务 ID 参数名（与 catalog 保持一致）。
const pathParamID = "id"

// Deps 是本域 handler 的依赖集合。
//
// 全部**必填**（fail-closed）：缺任一项都属于装配错误，必须在启动阶段暴露，
// 而不是等第一个请求才 panic（panic 在 HTTP 层会变成 500，把装配问题伪装成
// 服务端 bug）。
type Deps struct {
	Update        *UpdateUseCase
	AutoRenew     *AutoRenewUseCase
	Connection    *ConnectionUseCase
	Metrics       *MetricsUseCase
	ModuleStatus  *ModuleStatusUseCase
	Renewal       *RenewalUseCase
	HostnameBatch *HostnameBatchUseCase
	ClaimsFrom    func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 services 域的 HTTP handler。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	update        *UpdateUseCase
	autoRenew     *AutoRenewUseCase
	connection    *ConnectionUseCase
	metrics       *MetricsUseCase
	moduleStatus  *ModuleStatusUseCase
	renewal       *RenewalUseCase
	hostnameBatch *HostnameBatchUseCase
	claimsFrom    func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Update == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.Update 不能为 nil（handler 装配缺失）")
	case deps.AutoRenew == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.AutoRenew 不能为 nil（handler 装配缺失）")
	case deps.Connection == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.Connection 不能为 nil（handler 装配缺失）")
	case deps.Metrics == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.Metrics 不能为 nil（handler 装配缺失）")
	case deps.ModuleStatus == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.ModuleStatus 不能为 nil（handler 装配缺失）")
	case deps.Renewal == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.Renewal 不能为 nil（handler 装配缺失）")
	case deps.HostnameBatch == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.HostnameBatch 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &Handler{
		update:        deps.Update,
		autoRenew:     deps.AutoRenew,
		connection:    deps.Connection,
		metrics:       deps.Metrics,
		moduleStatus:  deps.ModuleStatus,
		renewal:       deps.Renewal,
		hostnameBatch: deps.HostnameBatch,
		claimsFrom:    deps.ClaimsFrom,
	}, nil
}

// MountClient 注册客户端路由（装配层负责套 requireAuth(client)）。
//
// 路径相对 `/api/v1` 挂载点。注意 chi 的匹配优先级：
// `/client/services/{id}/renewals` 与 `/client/services/{id}/connection`
// 是同一层的静态段，互不遮蔽。
func (h *Handler) MountClient(r chi.Router) {
	r.Patch("/client/services/{id}", h.handleUpdateService)
	r.Patch("/client/services/{id}/auto_renew", h.handleUpdateAutoRenew)
	r.Get("/client/services/{id}/connection", h.handleGetConnection)
	r.Get("/client/services/{id}/metrics", h.handleGetMetrics)
	r.Get("/client/services/{id}/module_status", h.handleGetModuleStatus)
	r.Get("/client/services/{id}/renewals", h.handlePreviewRenewal)
	r.Post("/client/services/{id}/renewals", h.handleCreateRenewal)
}

// MountAdmin 注册管理端路由（装配层负责套 requireAuth(admin)）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Post("/admin/services/custom_hostnames/batch", h.handleBatchHostnames)
}

// ── 请求体上限 ─────────────────────────────────────────────────────────

const (
	// updateBodyLimit 是改名请求体上限（两个短字符串）。
	updateBodyLimit int64 = 8 << 10
	// autoRenewBodyLimit 是开关请求体上限（一个布尔）。
	autoRenewBodyLimit int64 = 1 << 10
	// renewalBodyLimit 是续费下单请求体上限（三个字段）。
	renewalBodyLimit int64 = 8 << 10
	// hostnameBatchBodyLimit 是批量主机名请求体上限。
	//
	// 200 条 × 255 字符 ≈ 51KB，加 JSON 结构约 70KB。给 256KB 留足余量，
	// 既不会因为合法请求被拒，也不会让单次请求吃下无上限的内存。
	hostnameBatchBodyLimit int64 = 256 << 10
)

// ── 客户端：改名/备注 ──────────────────────────────────────────────────

// updateServiceRequest 是 PATCH /client/services/{id} 的请求体。
//
// 两个字段都是指针：nil = 本次不修改该字段。
// 用值类型无法区分「没传」与「传了空串」，而后者对 remark 是「清空」，
// 对 name 是「非法」。spec 里两者都是 optional，因此必须用指针。
type updateServiceRequest struct {
	Name   *string `json:"name"`
	Remark *string `json:"remark"`
}

// handleUpdateService 改服务名称/备注。
func (h *Handler) handleUpdateService(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body updateServiceRequest
	if derr := httpx.DecodeJSON(w, r, &body, updateBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	svc, err := h.update.Update(r.Context(), &UpdateInput{
		ServiceID: id,
		UserID:    userID,
		Name:      body.Name,
		Remark:    body.Remark,
	})
	if err != nil {
		errorTranslating(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newServiceDTO(svc))
}

// ── 客户端：自动续费 ───────────────────────────────────────────────────

// autoRenewRequest 是 PATCH /client/services/{id}/auto_renew 的请求体。
//
// `Enabled` 用指针：spec 里它是 required，缺失时必须 422 而不是默认 false。
// 默认 false 会让一次字段名拼错的请求静默关掉用户的自动续费。
type autoRenewRequest struct {
	Enabled *bool `json:"enabled"`
}

// handleUpdateAutoRenew 开关自动续费。
func (h *Handler) handleUpdateAutoRenew(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body autoRenewRequest
	if derr := httpx.DecodeJSON(w, r, &body, autoRenewBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	svc, err := h.autoRenew.Set(r.Context(), &AutoRenewInput{
		ServiceID: id,
		UserID:    userID,
		Enabled:   body.Enabled,
	})
	if err != nil {
		errorTranslating(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newServiceDTO(svc))
}

// ── 客户端：连接信息 ───────────────────────────────────────────────────

// handleGetConnection 返回连接信息（凭据脱敏）。
func (h *Handler) handleGetConnection(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	info, err := h.connection.Connection(r.Context(), id, userID)
	if err != nil {
		errorTranslating(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newConnectionDTO(info))
}

// connectionDTO 是 ServiceConnection 的对外表示。
//
// **不含任何凭据**：`has_password` 只是布尔，`ssh_keys` 恒为空数组
// （新库没有 SSH 密钥表——见 coordinatorTodo）。
type connectionDTO struct {
	PublicIP    *string `json:"public_ip"`
	PrivateIP   *string `json:"private_ip"`
	SSHPort     *uint32 `json:"ssh_port"`
	Username    *string `json:"username"`
	HasPassword bool    `json:"has_password"`
	SSHKeys     []any   `json:"ssh_keys"`
}

// newConnectionDTO 映射连接信息。
func newConnectionDTO(c *ConnectionInfo) connectionDTO {
	return connectionDTO{
		PublicIP:    c.PublicIP,
		PrivateIP:   c.PrivateIP,
		SSHPort:     c.SSHPort,
		Username:    c.Username,
		HasPassword: c.HasPassword,
		// 空数组而不是 null：前端 `.map()` 不该需要判空。
		SSHKeys: []any{},
	}
}

// ── 客户端：监控指标 ───────────────────────────────────────────────────

// handleGetMetrics 返回监控时序。
func (h *Handler) handleGetMetrics(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	q := r.URL.Query()
	step, err := parseOptionalStep(q.Get("step"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	series, err := h.metrics.Query(r.Context(), &MetricQuery{
		ServiceID: id,
		UserID:    userID,
		Metric:    q.Get("metric"),
		Range:     q.Get("range"),
		StepSec:   step,
	})
	if err != nil {
		errorTranslating(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newMetricSeriesDTO(series))
}

// parseOptionalStep 解析 step 查询参数。
//
// 只做「是不是整数、是不是正数」；上下限（>=60、<= 区间 1/10）在域层判定，
// 因为上限依赖 range，而 range 的合法性也在域层。
func parseOptionalStep(raw string) (*int32, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(trimmed, 10, 32)
	if err != nil || n <= 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "step 必须是正整数").
			WithFields(errs.FieldError{Field: "step", Message: "必须是正整数"})
	}
	v := int32(n)
	return &v, nil
}

// metricSeriesDTO 是 MetricSeries 的对外表示。
type metricSeriesDTO struct {
	Metric string           `json:"metric"`
	Unit   string           `json:"unit"`
	Points []metricPointDTO `json:"points"`
}

// metricPointDTO 是一个采样点。
//
// `value` 是 **int64**：契约要求千分之一整数缩放，禁 float。
type metricPointDTO struct {
	TS    string `json:"ts"`
	Value int64  `json:"value"`
}

// newMetricSeriesDTO 映射时序数据。
func newMetricSeriesDTO(s *MetricSeries) metricSeriesDTO {
	points := make([]metricPointDTO, 0, len(s.Points))
	for _, p := range s.Points {
		points = append(points, metricPointDTO{
			TS:    p.TS.UTC().Format(time.RFC3339),
			Value: p.Value,
		})
	}
	return metricSeriesDTO{Metric: s.Metric, Unit: s.Unit, Points: points}
}

// ── 客户端：模块状态 ───────────────────────────────────────────────────

// handleGetModuleStatus 返回模块状态列表。
func (h *Handler) handleGetModuleStatus(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	list, err := h.moduleStatus.List(r.Context(), id, userID)
	if err != nil {
		errorTranslating(w, r, err)
		return
	}

	out := make([]moduleStatusDTO, 0, len(list))
	for _, m := range list {
		out = append(out, moduleStatusDTO{
			Code:   m.Code,
			Name:   m.Name,
			State:  m.State,
			Detail: m.Detail,
		})
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// moduleStatusDTO 是 ServiceModuleStatus 的对外表示。
type moduleStatusDTO struct {
	Code   string  `json:"code"`
	Name   string  `json:"name"`
	State  string  `json:"state"`
	Detail *string `json:"detail"`
}

// ── 客户端：续费 ───────────────────────────────────────────────────────

// handlePreviewRenewal 返回续费报价。
func (h *Handler) handlePreviewRenewal(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	couponID, err := parseOptionalIDQuery(r.URL.Query().Get("user_coupon_id"), "user_coupon_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	quote, err := h.renewal.Preview(r.Context(), &PreviewInput{
		ServiceID:    id,
		UserID:       userID,
		BillingCycle: r.URL.Query().Get("billing_cycle"),
		UserCouponID: couponID,
	})
	if err != nil {
		errorTranslating(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newRenewalQuoteDTO(quote))
}

// renewalQuoteDTO 是 RenewalQuote 的对外表示（PriceQuote 的超集）。
//
// `quote_id` / `amount_cents` / `expires_at` 是 PriceQuote 的必填字段。
// 未定价的周期不出现在 options 里（域层已过滤），因此这里不需要再判空。
type renewalQuoteDTO struct {
	QuoteID             string             `json:"quote_id"`
	Currency            string             `json:"currency"`
	ListPriceCents      int64              `json:"list_price_cents"`
	DiscountCents       int64              `json:"discount_cents"`
	MemberDiscountCents int64              `json:"member_discount_cents"`
	AmountCents         int64              `json:"amount_cents"`
	BillingCycle        string             `json:"billing_cycle"`
	ExpiresAt           string             `json:"expires_at"`
	ServiceID           string             `json:"service_id"`
	CurrentExpiresAt    *string            `json:"current_expires_at"`
	NewExpiresAt        *string            `json:"new_expires_at"`
	Options             []renewalOptionDTO `json:"options"`
}

// renewalOptionDTO 是单个周期的报价。
type renewalOptionDTO struct {
	QuoteID             string `json:"quote_id"`
	Currency            string `json:"currency"`
	ListPriceCents      int64  `json:"list_price_cents"`
	DiscountCents       int64  `json:"discount_cents"`
	MemberDiscountCents int64  `json:"member_discount_cents"`
	AmountCents         int64  `json:"amount_cents"`
	BillingCycle        string `json:"billing_cycle"`
	ExpiresAt           string `json:"expires_at"`
}

// newRenewalQuoteDTO 映射续费报价。
func newRenewalQuoteDTO(q *RenewalQuote) renewalQuoteDTO {
	expires := q.ExpiresAt.UTC().Format(time.RFC3339)
	options := make([]renewalOptionDTO, 0, len(q.Options))
	for _, o := range q.Options {
		options = append(options, renewalOptionDTO{
			// 各周期的报价共用同一个 quote_id：它是「这一次报价」的标识，
			// 不是「这一个周期」的标识；下单时按周期重新计算。
			QuoteID:             q.QuoteID,
			Currency:            currencyCNY,
			ListPriceCents:      o.ListPriceCents,
			DiscountCents:       o.DiscountCents,
			MemberDiscountCents: o.MemberDiscountCents,
			AmountCents:         o.AmountCents,
			BillingCycle:        o.BillingCycle,
			ExpiresAt:           expires,
		})
	}
	return renewalQuoteDTO{
		QuoteID:             q.QuoteID,
		Currency:            currencyCNY,
		ListPriceCents:      q.ListPriceCents,
		DiscountCents:       q.DiscountCents,
		MemberDiscountCents: q.MemberDiscountCents,
		AmountCents:         q.AmountCents,
		BillingCycle:        q.BillingCycle,
		ExpiresAt:           expires,
		ServiceID:           strconv.FormatUint(q.ServiceID, 10),
		CurrentExpiresAt:    formatTimePtr(q.CurrentExpiresAt),
		NewExpiresAt:        formatTimePtr(q.NewExpiresAt),
		Options:             options,
	}
}

// handleCreateRenewal 创建续费订单与账单。
func (h *Handler) handleCreateRenewal(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	// 幂等键必须在读 body 之前校验：缺键是资金写操作的第一道门，
	// 让它先于任何业务解析失败，可以避免「body 有问题时提示看不出缺键」。
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body createRenewalRequest
	if derr := httpx.DecodeJSON(w, r, &body, renewalBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	couponID, err := parseOptionalIDString(body.UserCouponID, "user_coupon_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	order, err := h.renewal.Create(r.Context(), &CreateInput{
		ServiceID:      id,
		UserID:         userID,
		BillingCycle:   body.BillingCycle,
		UserCouponID:   couponID,
		IdempotencyKey: key,
	})
	if err != nil {
		errorTranslating(w, r, err)
		return
	}

	invoice := newInvoiceDTO(order)
	location := fmt.Sprintf("/api/v1/client/billing/invoices/%d", order.InvoiceID)
	httpx.Created(w, location, invoice)
}

// createRenewalRequest 是 POST /client/services/{id}/renewals 的请求体。
type createRenewalRequest struct {
	BillingCycle string  `json:"billing_cycle"`
	UserCouponID *string `json:"user_coupon_id"`
}

// invoiceDTO 是 Invoice 的对外表示。
//
// 只填 `billing/http.go` 里同名字段的子集：续费场景没有多行明细
// （items 恒为空数组），其余字段与账单查询端点同形状。
type invoiceDTO struct {
	ID                  string        `json:"id"`
	InvoiceNo           string        `json:"invoice_no"`
	Type                string        `json:"type"`
	Status              string        `json:"status"`
	Currency            string        `json:"currency"`
	AmountCents         int64         `json:"amount_cents"`
	DiscountCents       int64         `json:"discount_cents"`
	MemberDiscountCents int64         `json:"member_discount_cents"`
	PayableCents        int64         `json:"payable_cents"`
	PaidCents           int64         `json:"paid_cents"`
	OrderID             *string       `json:"order_id"`
	Items               []invoiceItem `json:"items"`
	DueAt               *string       `json:"due_at"`
	PaidAt              *string       `json:"paid_at"`
	CreatedAt           string        `json:"created_at"`
}

// invoiceItem 是账单明细行（本批恒为空）。
type invoiceItem struct {
	Description string  `json:"description"`
	AmountCents int64   `json:"amount_cents"`
	ProductID   *string `json:"product_id"`
	ServiceID   *string `json:"service_id"`
}

// newInvoiceDTO 映射续费账单。
func newInvoiceDTO(o *RenewalOrder) invoiceDTO {
	return invoiceDTO{
		ID:                  strconv.FormatUint(o.InvoiceID, 10),
		InvoiceNo:           o.InvoiceNo,
		Type:                o.Type,
		Status:              o.Status,
		Currency:            o.Currency,
		AmountCents:         o.AmountCents,
		DiscountCents:       o.DiscountCents,
		MemberDiscountCents: o.MemberDiscountCents,
		PayableCents:        o.PayableCents,
		PaidCents:           o.PaidCents,
		OrderID:             formatOptionalID(o.OrderID),
		Items:               []invoiceItem{},
		DueAt:               nil,
		PaidAt:              nil,
		CreatedAt:           o.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// ── 管理端：批量主机名 ─────────────────────────────────────────────────

// batchHostnameRequest 是 POST /admin/services/custom_hostnames/batch 的请求体。
type batchHostnameRequest struct {
	Items []batchHostnameItem `json:"items"`
}

// batchHostnameItem 是一条批量项。
//
// `service_id` 是字符串（对外 ID 契约），但用 `*string` 以便区分
// 「缺字段」与「空串」——两者都是错误，只是错误信息不同。
type batchHostnameItem struct {
	ServiceID *string `json:"service_id"`
	Hostname  string  `json:"hostname"`
}

// handleBatchHostnames 批量维护自定义主机名。
func (h *Handler) handleBatchHostnames(w http.ResponseWriter, r *http.Request) {
	claims, ok := h.adminClaims(w, r)
	if !ok {
		return
	}
	actorID, err := strconv.ParseUint(strings.TrimSpace(claims.Subject), 10, 64)
	if err != nil {
		// 管理员主体解析失败：403 而不是 500。主体非数字说明令牌被篡改或
		// 装配层用了错的令牌类型，都不是服务端 bug。
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID"))
		return
	}

	var body batchHostnameRequest
	if derr := httpx.DecodeJSON(w, r, &body, hostnameBatchBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	items := make([]HostnameItem, 0, len(body.Items))
	for i, raw := range body.Items {
		svcID, ierr := parseRequiredIDPtr(raw.ServiceID, fmt.Sprintf("items[%d].service_id", i))
		if ierr != nil {
			errs.WriteProblem(w, r, ierr)
			return
		}
		items = append(items, HostnameItem{ServiceID: svcID, Hostname: raw.Hostname})
	}

	result, err := h.hostnameBatch.Batch(r.Context(), &BatchInput{
		ActorID:   actorID,
		ActorName: actorName(claims),
		Items:     items,
	})
	if err != nil {
		errorTranslating(w, r, err)
		return
	}

	httpx.Accepted(w, batchHostnameResponseFrom(result))
}

// batchHostnameResponse 是批量回执的对外表示。
type batchHostnameResponse struct {
	Accepted int            `json:"accepted"`
	Rejected int            `json:"rejected"`
	Errors   []errs.Problem `json:"errors"`
}

// batchHostnameResponseFrom 映射批量回执。
//
// 单条错误转成 `errs.Problem`：spec 里 errors[] 直接 `$ref: Problem`，
// 因此批量回执里的错误与普通请求的错误是同一个形状，前端只需一套解析。
func batchHostnameResponseFrom(res *HostnameBatchResult) batchHostnameResponse {
	out := batchHostnameResponse{
		Accepted: res.Accepted,
		Rejected: res.Rejected,
		Errors:   make([]errs.Problem, 0, len(res.Errors)),
	}
	for _, e := range res.Errors {
		bizErr := errs.From(e.AsError())
		status := errs.Status(bizErr.Code)
		out.Errors = append(out.Errors, errs.Problem{
			Type:   problemType(bizErr.Code),
			Title:  errs.Title(bizErr.Code),
			Status: status,
			Detail: problemDetail(bizErr),
			Code:   bizErr.Code,
			Errors: bizErr.Fields,
			// 批量回执没有单条 request_id：整个请求共用一个，
			// 但它已在响应头里，这里留空避免误导「每条有自己的 ID」。
		})
	}
	return out
}

// ── 身份 ───────────────────────────────────────────────────────────────

// clientUserID 从 claims 解析当前会员 ID。
func (h *Handler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	return requireClientUserID(w, r, h.claimsFrom)
}

// requireClientUserID 是**全部 client handler 共用**的会员身份解析。
//
// 用户身份**只**来自中间件写入的 claims；解析失败一律 403，绝不 fallback 到 0
// （0 会命中「用户 0 的服务」这类越权读取）。
//
// 做成包级函数而不是各 handler 各写一份（sms 域已有同款先例）：身份解析的
// 分叉就是安全漏洞的温床——只要有一个 handler 在「sub 非数字该 403 还是 422」
// 上选了另一条路，越权面就出现了。
func requireClientUserID(
	w http.ResponseWriter, r *http.Request,
	claimsFrom func(ctx context.Context) (*authz.Claims, bool),
) (uint64, bool) {
	claims, ok := claimsFrom(r.Context())
	if !ok || claims == nil || claims.Subject == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return 0, false
	}
	if err := authz.RequireType(claims, authz.TypClient); err != nil {
		errs.WriteProblem(w, r, err)
		return 0, false
	}
	userID, parseErr := strconv.ParseUint(strings.TrimSpace(claims.Subject), 10, 64)
	if parseErr != nil || userID == 0 {
		errs.WriteProblem(w, r,
			errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID"))
		return 0, false
	}
	return userID, true
}

// adminClaims 取出管理端 claims。
func (h *Handler) adminClaims(w http.ResponseWriter, r *http.Request) (*authz.Claims, bool) {
	claims, ok := h.claimsFrom(r.Context())
	if !ok || claims == nil || claims.Subject == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return nil, false
	}
	if err := authz.RequireType(claims, authz.TypAdmin); err != nil {
		errs.WriteProblem(w, r, err)
		return nil, false
	}
	return claims, true
}

// actorName 返回审计用的管理员名称。
//
// claims 里没有昵称字段（只有 sub/typ/jti/…），因此退化成「admin:<id>」。
// 要展示真实昵称需要查 identity_admin_users——那属于跨域读，
// 本批不做（审计只要求「能定位到是谁」，ID 已足够）。
func actorName(claims *authz.Claims) string {
	return "admin:" + claims.Subject
}

// ── 请求解析 ───────────────────────────────────────────────────────────

// pathID 解析路径里的 `{id}`。
func pathID(r *http.Request) (uint64, error) {
	return parseRequiredID(chi.URLParam(r, pathParamID), pathParamID)
}

// parseRequiredID 解析必填的正整数 ID。
func parseRequiredID(raw, field string) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "%s 必须是正整数", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是正整数"})
	}
	return id, nil
}

// parseRequiredIDPtr 解析批量项里的必填 ID 字符串指针。
func parseRequiredIDPtr(raw *string, field string) (uint64, error) {
	if raw == nil {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "缺少 %s", field).
			WithFields(errs.FieldError{Field: field, Message: "必填"})
	}
	return parseRequiredID(*raw, field)
}

// parseOptionalIDQuery 解析可选的 ID 查询参数（空串表示不传）。
func parseOptionalIDQuery(raw, field string) (*uint64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	id, err := parseRequiredID(raw, field)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// parseOptionalIDString 解析可选的 ID 字符串指针（nil 表示不传）。
func parseOptionalIDString(raw *string, field string) (*uint64, error) {
	if raw == nil {
		return nil, nil
	}
	if strings.TrimSpace(*raw) == "" {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "%s 不能为空字符串", field).
			WithFields(errs.FieldError{Field: field, Message: "要么省略，要么传正整数"})
	}
	id, err := parseRequiredID(*raw, field)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// ── 幂等键 ─────────────────────────────────────────────────────────────

// 幂等键约束（API-DESIGN §1.5）。
const (
	idempotencyHeader    = "Idempotency-Key"
	idempotencyKeyMinLen = 16
	idempotencyKeyMaxLen = 128
)

// idempotencyKey 读取并校验 Idempotency-Key 请求头。
func idempotencyKey(r *http.Request) (string, error) {
	key := strings.TrimSpace(r.Header.Get(idempotencyHeader))
	invalid := func(msg string) error {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, msg).
			WithFields(errs.FieldError{Field: idempotencyHeader, Message: msg})
	}
	if key == "" {
		return "", invalid("资金类写操作必须提供 Idempotency-Key")
	}
	if len(key) < idempotencyKeyMinLen || len(key) > idempotencyKeyMaxLen {
		return "", invalid(fmt.Sprintf("Idempotency-Key 长度必须在 %d..%d 之间",
			idempotencyKeyMinLen, idempotencyKeyMaxLen))
	}
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return "", invalid("Idempotency-Key 只允许字母、数字、下划线或连字符")
		}
	}
	return key, nil
}

// ── 序列化辅助 ─────────────────────────────────────────────────────────

// problemType 与 errs 包内部同构（`<base>/<code 小写连字符>`）。
//
// 不导出 errs 的这个函数是因为它只服务于 Problem 构造；批量回执里需要
// 逐条构造 Problem，因此在这里复刻一份**同构**实现。两处必须一致：
// 由 bulk 回执的测试断言 type 前缀等于 `errs.ProblemTypeBase`。
func problemType(c errs.Code) string {
	return errs.ProblemTypeBase + "/" + strings.ToLower(strings.ReplaceAll(string(c), "_", "-"))
}

// problemDetail 返回可对外展示的 detail（内部错误不外泄，与 WriteProblem 同口径）。
func problemDetail(e *errs.Error) string {
	if e.Code == errs.CodePLTInternal {
		return ""
	}
	return e.Detail
}

// formatTimePtr 格式化可空时间。
func formatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format(time.RFC3339)
	return &s
}

// formatOptionalID 把可空 ID 转成对外字符串。
func formatOptionalID(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := strconv.FormatUint(*id, 10)
	return &s
}

// ── 错误分类 ───────────────────────────────────────────────────────────

// 本域的哨兵在 HTTP 层的映射：
//
//	ErrServiceNotFound → 404 PLT_NOT_FOUND
//	ErrNotOwned        → 404 PLT_NOT_FOUND（**不是 403**：403 会泄露存在性）
//
// 由 translateErr 统一完成，handler 里不需要逐个 errors.Is。

// translateErr 把域哨兵翻译成对外的业务错误。
//
// 幂等：对已经是 `*errs.Error` 的错误原样返回（`errs.From` 只做归一）。
func translateErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrServiceNotFound):
		return errs.New(errs.CodePLTNotFound, "服务实例不存在")
	case errors.Is(err, ErrNotOwned):
		return errs.New(errs.CodePLTNotFound, "服务实例不存在")
	default:
		return err
	}
}

// newServiceDTO 是 ServiceInstance 的对外表示（与 catalog 的
// serviceResponse 同形状，避免同一资源在两处有两种字段名）。
type serviceDTO struct {
	ID              string  `json:"id"`
	ProductID       string  `json:"product_id"`
	Name            string  `json:"name"`
	Domain          string  `json:"domain"`
	BillingCycle    string  `json:"billing_cycle"`
	AmountCents     int64   `json:"amount_cents"`
	Status          string  `json:"status"`
	ExpiresAt       *string `json:"expires_at"`
	AutoRenew       bool    `json:"auto_renew"`
	SuspendedReason *string `json:"suspended_reason"`
	CreatedAt       *string `json:"created_at"`
}

// newServiceDTO 映射服务实例。
func newServiceDTO(s *Service) serviceDTO {
	return serviceDTO{
		ID:              strconv.FormatUint(s.ID, 10),
		ProductID:       strconv.FormatUint(s.ProductID, 10),
		Name:            s.Name,
		Domain:          s.Domain,
		BillingCycle:    s.BillingCycle,
		AmountCents:     s.AmountCents,
		Status:          string(s.Status),
		ExpiresAt:       formatTimePtr(s.ExpiresAt),
		AutoRenew:       s.AutoRenew,
		SuspendedReason: s.SuspendedReason,
		CreatedAt:       formatTimePtr(s.CreatedAt),
	}
}

// errorTranslating 是 handler 的统一错误出口。
//
// 每个 handler 末尾都写 `errs.WriteProblem(w, r, translateErr(err))`；
// 抽成变量让「忘了翻译哨兵」在 review 时一眼可见（对比：直接传 err 也行，
// 但 404 就会退化成 500）。
var errorTranslating = func(w http.ResponseWriter, r *http.Request, err error) {
	errs.WriteProblem(w, r, translateErr(err))
}
