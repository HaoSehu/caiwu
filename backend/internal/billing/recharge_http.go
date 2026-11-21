package billing

// 充值域（`recharges`）的 HTTP 适配层。
//
// # 覆盖的 operationId
//
//	GET /admin/recharges                adminListRecharges
//	GET /client/recharges/channels      clientListRechargeChannels
//	GET /client/recharges/{payment_no}  clientGetRecharge
//
// 三条都是只读：**零资金风险**（写入路径 `clientCreateRecharge` 见
// `recharge.go` 文件头的阻塞说明）。
//
// # 为什么独立 Handler + 独立 Mount
//
// 与 `admin_extra.go` / `mixpay_http.go` / `client_extra_http.go` 同一裁决：
// 并行批次不允许改 `cmd/api/routes.go`，装配层只需构造本 Handler 并调用
// `MountClientRecharges` / `MountAdminRecharges`，与既有 `Mount*` 并存
// （路径不重叠，chi 不会冲突）。
//
// # 复用 `Handler` 的 claims 解析
//
// `subjectID` 的「解析失败一律 403、绝不回退到 0」口径必须全域一致：
// 0 在服务层会被当成系统发起，等于把匿名请求提权。此处复用同一个 `*Handler`。
//
// # 越权口径
//
// client 详情的契约只声明 200/404（没有 403），因此「不存在」与
// 「属于别人」**同形 404**——与 `cancel.go` / `payment_query.go` 一致，
// 与 `http.go` GET 详情的 403 口径的差异已在服务层注释里登记。

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// RechargeDeps 是充值域 Handler 的依赖。
//
// Base 必填（提供 claims 解析）；三个用例都可为 nil：
// 为 nil 的路由不注册，由 `verifyRouteTable` 在启动期报「声明了但未注册」，
// 而不是等到运行时才 500。
type RechargeDeps struct {
	// Base 提供 claims → 操作人解析（必填）
	Base *Handler
	// Admin 是管理端充值列表用例
	Admin *AdminRechargeQueryService
	// Client 是客户端充值查询用例
	Client *ClientRechargeService
	// Channels 是客户端可用渠道用例
	Channels *RechargeChannelService
}

// RechargeHandler 是充值域的 HTTP 适配层。
//
// 无内部可变状态，可并发共享。
type RechargeHandler struct {
	base     *Handler
	admin    *AdminRechargeQueryService
	client   *ClientRechargeService
	channels *RechargeChannelService
}

// NewRechargeHandler 构造；Base 为 nil 即拒绝（否则无法识别操作人）。
func NewRechargeHandler(deps RechargeDeps) (*RechargeHandler, error) {
	if deps.Base == nil {
		return nil, errors.New("billing: RechargeDeps.Base 不能为 nil（复用 claims→操作人解析）")
	}
	return &RechargeHandler{
		base:     deps.Base,
		admin:    deps.Admin,
		client:   deps.Client,
		channels: deps.Channels,
	}, nil
}

// MountClientRecharges 注册客户端充值路由（路径相对 /api/v1）。
//
// 装配层负责套 `requireAuth(manager, authz.TypClient)` 与 claims 注入。
//
// **只挂 spec 里属于 client 的两条**：`POST /client/recharges`
// （`clientCreateRecharge`）的实现被网关能力阻塞，保持未实现；
// 若在这里注册一条恒 503 的路由，`verifyRouteTable` 会因为它不在
// `apiRoutes` 表中而 panic——未实现的端点必须由装配层的
// `registerLeftovers` 兜底，不能由域自行注册。
func (h *RechargeHandler) MountClientRecharges(r chi.Router) {
	if h.channels != nil {
		r.Get("/client/recharges/channels", h.listRechargeChannels)
	}
	if h.client != nil {
		r.Get("/client/recharges/{payment_no}", h.getRecharge)
	}
}

// MountAdminRecharges 注册管理端充值路由（路径相对 /api/v1）。
//
// 装配层负责套 `requireAuth(manager, authz.TypAdmin)`。
func (h *RechargeHandler) MountAdminRecharges(r chi.Router) {
	if h.admin != nil {
		r.Get("/admin/recharges", h.listAdminRecharges)
	}
}

// ─────────────────────────────────────────────────────────────
// 客户端
// ─────────────────────────────────────────────────────────────

// listRechargeChannels 处理 GET /client/recharges/channels。
//
// 响应是 `{data: RechargeChannel[]}`（spec 未声明分页，也没有 meta/links）。
//
// 渠道清单与用户无关，但仍**要求已认证**：本路由属于 `/client` 分组，
// 若装配层因失误把它挂进公开端，缺 claims 的请求必须 401 而不是匿名
// 拿到渠道清单（fail-closed，与 `coupon_http.go` 的客户端列表同口径）。
func (h *RechargeHandler) listRechargeChannels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.base.subjectID(ctx); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	channels, err := h.channels.List(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]rechargeChannelDTO, len(channels))
	for i := range channels {
		items[i] = rechargeChannelDTO{
			Code:    channels[i].Code,
			Name:    channels[i].Name,
			Enabled: channels[i].Enabled,
		}
	}
	httpx.WriteJSON(w, http.StatusOK, items)
}

// getRecharge 处理 GET /client/recharges/{payment_no}。
func (h *RechargeHandler) getRecharge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.base.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	paymentNo := strings.TrimSpace(chi.URLParam(r, "payment_no"))
	rec, err := h.client.Get(ctx, userID, paymentNo)
	if err != nil {
		errs.WriteProblem(w, r, rechargeNotFoundIf(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newRechargeDTO(rec))
}

// rechargeNotFoundIf 把「充值单不存在/不属于你」映射成 404 problem+json。
//
// 与 `notFoundIf` 同构，单独一个函数是为了让 404 的 detail 口径
// （全站统一「资源不存在」）在本域只出现一次。
func rechargeNotFoundIf(err error) error {
	if errors.Is(err, ErrRechargeNotFound) {
		return errs.New(errs.CodePLTNotFound, "充值单不存在")
	}
	return err
}

// ─────────────────────────────────────────────────────────────
// 管理端
// ─────────────────────────────────────────────────────────────

// listAdminRecharges 处理 GET /admin/recharges。
//
// 列表本身不按操作人过滤，但仍**要求 claims 可解析**：本路由属于 `/admin`
// 分组，若装配层因失误把它挂进公开端，缺 claims 的请求必须 401 而不是
// 匿名读到全站充值流水（含会员摘要）。这是纵深防御，不是权限判断——
// 真正的端别校验由装配层的 `requireAuth(manager, authz.TypAdmin)` 完成。
func (h *RechargeHandler) listAdminRecharges(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.base.subjectID(ctx); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	preq, err := httpx.ParsePage(r, adminExtraDefaultPageSize, adminExtraSortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	preq = clampPage(preq)
	page, size, err := pageParams(preq)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	filter, err := parseAdminRechargeFilter(r, preq)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	result, err := h.admin.List(ctx, filter, page, size)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]adminRechargeDTO, len(result.Data))
	for i := range result.Data {
		items[i] = newAdminRechargeDTO(&result.Data[i])
	}
	httpx.WriteJSON(w, http.StatusOK,
		httpx.NewPage(preq, pageTotal(result.Meta.Total), items, r))
}

// parseAdminRechargeFilter 解析管理端充值列表的查询参数。
//
// 只认 spec 声明过的 `status` 与 `channel`：未声明的参数一律忽略
// （spell 错的参数若被静默接受，会让「我筛了渠道」变成「看到全渠道」）。
func parseAdminRechargeFilter(r *http.Request, preq httpx.PageRequest) (*AdminRechargeFilter, error) {
	q := r.URL.Query()
	sortBy, sortDesc, ok := sortFromPage(preq)
	if !ok {
		return nil, errs.New(errs.CodePLTValidationFailed, "仅支持单个排序字段").
			WithFields(errs.FieldError{Field: "sort", Message: "仅支持单个排序字段"})
	}
	f := &AdminRechargeFilter{SortBy: sortBy, SortDesc: sortDesc}

	if raw := strings.TrimSpace(q.Get("status")); raw != "" {
		st := RechargeStatus(raw)
		if !st.Valid() {
			return nil, invalidEnum("status", raw)
		}
		f.Status = &st
	}
	if raw := strings.TrimSpace(q.Get("channel")); raw != "" {
		// 用与创建路径同一份枚举校验：拼错的渠道名不是「筛出空列表」，
		// 而是请求不合约（422），客户端改参数才有意义。
		c := strings.ToLower(raw)
		if !isSpecGatewayCode(c) {
			return nil, invalidEnum("channel", raw)
		}
		f.Channel = &c
	}
	return f, nil
}

// ─────────────────────────────────────────────────────────────
// 响应 DTO
// ─────────────────────────────────────────────────────────────

// rechargeDTO 是契约 `Recharge` 的形状。
//
// `gateway_payload` 第一版**不下发**：它是「配置好的支付链接/二维码 URL」的
// 载体，而当前没有任何网关接入能产出它（见 `recharge.go` 文件头）。
// 契约里它非必填（且 `nullable: true`），省略比编一个空对象干净。
type rechargeDTO struct {
	PaymentNo   string `json:"payment_no"`
	AmountCents int64  `json:"amount_cents"`
	// Channel 是契约 `PaymentGatewayCode`；历史行可能为空串（渠道未迁移）
	Channel   string  `json:"channel"`
	Status    string  `json:"status"`
	InvoiceID *string `json:"invoice_id"`
	PaymentID *string `json:"payment_id"`
	CreatedAt string  `json:"created_at"`
	PaidAt    *string `json:"paid_at"`
}

// newRechargeDTO 组装客户端充值视图。
func newRechargeDTO(rec *RechargeRecord) rechargeDTO {
	paymentID := formatID(rec.PaymentID)
	return rechargeDTO{
		PaymentNo:   rec.PaymentNo,
		AmountCents: rec.AmountCents,
		Channel:     rec.ChannelCode(),
		Status:      string(rec.Status()),
		InvoiceID:   formatOptID(rec.InvoiceID),
		PaymentID:   &paymentID,
		CreatedAt:   formatTime(rec.CreatedAt),
		PaidAt:      formatOptTime(rec.PaidAt),
	}
}

// adminRechargeDTO 是契约 `AdminRecharge`（Recharge + user + channel_name）。
type adminRechargeDTO struct {
	rechargeDTO
	User        *adminUserBriefDTO `json:"user"`
	ChannelName string             `json:"channel_name,omitempty"`
}

// newAdminRechargeDTO 组装管理端充值视图。
func newAdminRechargeDTO(v *AdminRechargeView) adminRechargeDTO {
	out := adminRechargeDTO{
		rechargeDTO: newRechargeDTO(&v.Record),
		ChannelName: v.Name,
	}
	if v.User != nil {
		out.User = newUserBriefDTO(v.User)
	}
	return out
}

// rechargeChannelDTO 是契约 `RechargeChannel` 的形状。
//
// `min_cents` / `max_cents` / `fee_bp` 不下发（无来源，见 `RechargeChannel` 注释）。
type rechargeChannelDTO struct {
	Code    string `json:"code"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}
