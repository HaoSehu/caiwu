// 本文件是 notification 域的 HTTP 适配层。
//
// 职责边界（《重构任务文档》第二节）：**解析请求 → 调服务 → 写响应**。
// 这里不出现状态机、不访问仓储、不拼 SQL：投递能否重试、状态如何迁移、
// 分页如何归一，都由域服务与仓储契约决定，本层只做传输层映射。
//
// 契约依据：docs/API-DESIGN.md §1
//   - 路由挂在 `/api/v1` 下：`/admin/notification/*`、`/client/notifications/*`
//   - 成功：直接返回数据或 {data, meta, links}（httpx.NewPage）
//   - 错误：RFC 9457 application/problem+json（统一经 errs.WriteProblem）
//   - **不用 code=0 信封**
//   - ID 对外一律字符串（避免 JS 精度问题），内部仍是 uint64
//   - 空字符串输出 null
//
// # 身份边界（本文件最重要的一条）
//
// client 端用户身份**只**来自鉴权中间件写入 context 的 claims，绝不接受
// `user_id` 查询参数：否则任何已登录用户都能枚举他人的公告阅读记录。
// 请求里出现 `user_id` 一律 422（显式拒绝而非静默忽略——静默忽略会让
// 「筛选没生效」变成难查的线上问题）。claims 缺失返回 401，不回退成 0。
//
// # 只读能力的接口归属
//
// 本层需要「模板列表 / 投递列表 / 公告已读列表 / 人工重试」四项能力，
// 而 notification 域服务目前只提供解析、渲染与投递状态机（Claim/Complete/
// RecoverExpired/Enqueue）。按域隔离规则，handler 不直接持有仓储，
// 因此这里按 finance 的 `LedgerQueryReader` 先例，在**本文件内**定义窄接口，
// 由 `cmd/` 的适配器实现并注入。这样：
//   - 单测可用替身驱动，不需要数据库；
//   - 暴露面只在本文件可见，域实现变化不会穿透到装配层；
//   - 域服务补齐对应方法后可直接满足接口，无需改动本文件。
//
// # 重试的幂等性
//
// POST `/admin/notification/deliveries/{id}/retry` 不要求幂等键：人工重试
// 的语义是「把这**一条**任务重新放回队列」，重复点击不得产生第二条投递。
// 该保证由 `DeliveryRetrier` 的实现承担（服务层 Enqueue 已用
// `request_key` 与 `(recipient_id, channel)` 两个唯一键实现同样的幂等语义，
// 重试路径应复用它），本层只负责把结果原样映射为响应。
package notification

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

const (
	// adminDefaultPageSize 是管理端列表的默认每页条数（API-DESIGN §1.2：admin 20）。
	adminDefaultPageSize = 20
	// clientDefaultPageSize 是客户端列表的默认每页条数（API-DESIGN §1.2：client 15）。
	clientDefaultPageSize = 15

	// fieldUserID 是用户 ID 的查询参数名（client 端出现即拒绝）。
	fieldUserID = "user_id"

	// pathParamID 是 chi 路由里的 ID 参数名。
	pathParamID = "id"

	// maxPageParam 是 page 的上界。
	//
	// 服务层 offset 是 `(page-1)*page_size` 的整数乘法；放任 page 取到
	// int32 上限会让乘积溢出成负数，SQL OFFSET 直接报错或返回错误数据。
	// 取 (MaxInt32 / MaxPageSize) + 1，保证乘积不溢出 int32。
	maxPageParam = math.MaxInt32/httpx.MaxPageSize + 1
)

// 排序白名单。直接把用户输入拼进 ORDER BY 是注入面，因此只允许适配器
// 真实支持的字段。
var (
	templateSortFields = map[string]bool{"sort_order": true, "code": true, "name": true}
	deliverySortFields = map[string]bool{"created_at": true, "id": true}
)

// ── 能力接口 ────────────────────────────────────────────────────────────

// TemplateQuery 是模板列表的查询条件（nil 指针表示不过滤）。
type TemplateQuery struct {
	Channel   *Channel
	Audience  *Audience
	SceneCode string
	Enabled   *bool
	Limit     int
	Offset    int
}

// TemplateLister 是模板列表能力（管理端维护用的只读集合）。
//
// 与 TemplateService 的 Resolve/ResolveForScene 分开：发送路径只按
// `(channel, code)` 或场景取**单条启用**模板，管理端要看到含停用的全集，
// 两条路径的可见性判据不同，混成一个方法会让「是否含停用」取决于调用方
// 记得传哪个布尔值。
type TemplateLister interface {
	ListTemplates(ctx context.Context, q *TemplateQuery) ([]Template, int64, error)
}

// DeliveryQuery 是投递记录列表的查询条件。
type DeliveryQuery struct {
	Status  *DeliveryStatus
	Channel *Channel
	Limit   int
	Offset  int
}

// DeliveryLister 是投递记录列表能力（管理端排障）。
//
// 返回的 `Delivery` 含 `PayloadEncrypted`（收件地址与渲染结果密文），
// **适配器可以填充它**（管理端重试时需要原样回放），但 handler 的 DTO
// 绝不包含该字段——本域红线：密文不进任何响应。
type DeliveryLister interface {
	ListDeliveries(ctx context.Context, q *DeliveryQuery) ([]Delivery, int64, error)
}

// DeliveryRetrier 是人工重试能力。
//
// **契约（必须由实现保证）**：
//  1. 幂等：同一 id 重复调用返回同一条任务，不得产生第二条投递；
//  2. 只有失败终态（failed）可被重试；processing / accepted / delivered /
//     unknown 不得被拉回 pending——unknown 不自动重发是本域核心不变量，
//     人工重试若绕过它，重复发码/重复计费会从 API 打开缺口；
//  3. 重试必须重置 attempts 预算或按实现定义的策略重新排队，并清空租约；
//  4. 不可重试时返回域错误（`errs.New/Newf`），由本层原样输出；
//     任务不存在返回 `ErrDeliveryNotFound`。
type DeliveryRetrier interface {
	RetryDelivery(ctx context.Context, id uint64) (*Delivery, error)
}

// NoticeReadQuery 是公告已读列表的查询条件。
//
// UserID **必须**由 claims 得出，适配器不得信任其它来源。
type NoticeReadQuery struct {
	UserID uint64
	Limit  int
	Offset int
}

// NoticeReadLister 是公告已读列表能力。
type NoticeReadLister interface {
	ListNoticeReads(ctx context.Context, q *NoticeReadQuery) ([]NoticeRead, int64, error)
}

// HandlerDeps 是 HTTP 层的依赖集合。
//
// 全部字段**必须非 nil**：通知链路上缺任何一环都应启动失败，
// 而不是等到第一个请求才 panic（fail-closed）。
type HandlerDeps struct {
	Templates   TemplateLister
	Deliveries  DeliveryLister
	Retrier     DeliveryRetrier
	NoticeReads NoticeReadLister
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 notification 域的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	templates   TemplateLister
	deliveries  DeliveryLister
	retrier     DeliveryRetrier
	noticeReads NoticeReadLister
	claimsFrom  func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝。
func NewHandler(deps HandlerDeps) (*Handler, error) {
	switch {
	case deps.Templates == nil:
		return nil, errors.New("notification: HandlerDeps.Templates 不能为 nil（handler 装配缺失）")
	case deps.Deliveries == nil:
		return nil, errors.New("notification: HandlerDeps.Deliveries 不能为 nil（handler 装配缺失）")
	case deps.Retrier == nil:
		return nil, errors.New("notification: HandlerDeps.Retrier 不能为 nil（handler 装配缺失）")
	case deps.NoticeReads == nil:
		return nil, errors.New("notification: HandlerDeps.NoticeReads 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("notification: HandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &Handler{
		templates:   deps.Templates,
		deliveries:  deps.Deliveries,
		retrier:     deps.Retrier,
		noticeReads: deps.NoticeReads,
		claimsFrom:  deps.ClaimsFrom,
	}, nil
}

// MountAdmin 注册管理端路由（装配层负责套 `requireAuth(manager, authz.TypAdmin)`）。
//
// 路径相对 `/api/v1` 挂载点，即 `/api/v1/admin/notification/*`。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/notification/templates", h.handleAdminListTemplates)
	r.Get("/admin/notification/deliveries", h.handleAdminListDeliveries)
	r.Post("/admin/notification/deliveries/{id}/retry", h.handleAdminRetryDelivery)
}

// MountClient 注册客户端路由（装配层负责套 `requireAuth(manager, authz.TypClient)`）。
func (h *Handler) MountClient(r chi.Router) {
	r.Get("/client/notifications/notice-reads", h.handleClientNoticeReads)
}

// Routes 返回包含本域全部路由的子路由器。
//
// 生产装配应分别调用 MountAdmin / MountClient，以便套不同的 requireAuth；
// Routes 主要用于测试。**不要**与 Mount* 同时挂到同一个 router（chi 会 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	h.MountClient(r)
	return r
}

// ── 管理端 ──────────────────────────────────────────────────────────────

// handleAdminListTemplates 处理 GET /admin/notification/templates。
func (h *Handler) handleAdminListTemplates(w http.ResponseWriter, r *http.Request) {
	serveAdminList(h, w, r, templateSortFields, parseTemplateQuery,
		h.templates.ListTemplates, newTemplateDTO)
}

// handleAdminListDeliveries 处理 GET /admin/notification/deliveries。
//
// status / channel 为可选过滤；分页固定按仓储顺序（时间倒序），
// 因此只放行 created_at / id 两个排序字段。
func (h *Handler) handleAdminListDeliveries(w http.ResponseWriter, r *http.Request) {
	serveAdminList(h, w, r, deliverySortFields, parseDeliveryQuery,
		h.deliveries.ListDeliveries, newDeliveryDTO)
}

// serveAdminList 是管理端列表端点的公共流程：
// 鉴权 → 分页 → 解析过滤 → 调服务 → 映射 DTO → 写 {data,meta,links}。
//
// 泛型参数 Q/T/D 分别是过滤条件、域条目与响应 DTO；每个端点只提供自己的
// 排序白名单、过滤解析与映射函数。抽出来是为了让「入参校验、分页上界、
// 错误出口」只有一份实现——各端点各写一遍时，任何一处漏掉 clampPage
// 或漏接 writeError 都会变成只在某个端点上出现的溢出/500。
func serveAdminList[Q, T, D any](
	h *Handler,
	w http.ResponseWriter,
	r *http.Request,
	sortFields map[string]bool,
	parseQuery func(*http.Request, httpx.PageRequest) (Q, error),
	list func(context.Context, Q) ([]T, int64, error),
	toDTO func(*T) D,
) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}

	page, err := httpx.ParsePage(r, adminDefaultPageSize, sortFields)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	q, err := parseQuery(r, page)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	items, total, err := list(ctx, q)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]D, 0, len(items))
	for i := range items {
		out = append(out, toDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}

// handleAdminRetryDelivery 处理 POST /admin/notification/deliveries/{id}/retry。
//
// 返回 202（异步受理）：重试只是把任务放回队列，真正发送由 worker 完成，
// 此刻没有「已送达」的事实可报。响应体返回当前任务快照，便于运营确认
// 重试命中的是哪一条（含 attempts / status）。
//
// 幂等由 DeliveryRetrier 契约保证，本层不读 Idempotency-Key：
// 人工重试没有客户端生成的请求标识，强加幂等键只会让运营多点几次就 422。
func (h *Handler) handleAdminRetryDelivery(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}

	id, err := positiveUint64(chi.URLParam(r, pathParamID), pathParamID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	d, err := h.retrier.RetryDelivery(ctx, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if d == nil {
		// 契约要求成功时返回任务快照；返回 nil 是适配器缺陷，
		// 不能伪造一个空对象让调用方以为重试成功。
		h.writeError(w, r, errs.New(errs.CodeNTFDeliveryFailed,
			"重试已受理但服务未返回投递快照（实现缺陷）"))
		return
	}
	httpx.Accepted(w, newDeliveryDTO(d))
}

// ── 客户端 ──────────────────────────────────────────────────────────────

// handleClientNoticeReads 处理 GET /client/notifications/notice-reads。
//
// 用户身份只来自 claims；查询参数里出现 `user_id` 一律 422。
func (h *Handler) handleClientNoticeReads(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.clientUserID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if raw := strings.TrimSpace(r.URL.Query().Get(fieldUserID)); raw != "" {
		h.writeError(w, r, errs.New(errs.CodePLTValidationFailed,
			"client 端不接受 user_id，用户身份由访问令牌确定").
			WithFields(errs.FieldError{Field: fieldUserID, Message: "该参数仅管理端可用"}))
		return
	}

	page, err := httpx.ParsePage(r, clientDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	items, total, err := h.noticeReads.ListNoticeReads(ctx, &NoticeReadQuery{
		UserID: userID,
		Limit:  page.Limit(),
		Offset: page.Offset(),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]noticeReadDTO, 0, len(items))
	for i := range items {
		out = append(out, newNoticeReadDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}

// ── 身份 ────────────────────────────────────────────────────────────────

// claims 读取中间件写入的 claims；缺失即 401（不是 500、也不是匿名放行）。
func (h *Handler) claims(ctx context.Context) (*authz.Claims, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return c, nil
}

// clientUserID 返回 client 端当前用户 ID。
//
// 先校验令牌端（防止装配层漏套中间件时 admin 令牌混入），再解析 subject。
// 解析失败一律 403——**不得回退到 0**（0 在服务层会成为非法主体）。
func (h *Handler) clientUserID(ctx context.Context) (uint64, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return 0, err
	}
	if terr := authz.RequireType(c, authz.TypClient); terr != nil {
		return 0, terr
	}
	return subjectID(c)
}

// requireAdmin 校验管理端令牌。
func (h *Handler) requireAdmin(ctx context.Context) error {
	c, err := h.claims(ctx)
	if err != nil {
		return err
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// subjectID 把 claims.sub 解析为 uint64 用户 ID。
func subjectID(c *authz.Claims) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID")
	}
	return id, nil
}

// ── 请求解析 ────────────────────────────────────────────────────────────

// parseTemplateQuery 解析模板列表的过滤条件。
//
// 只做语法与边界校验；取值合法性交给域枚举（Channel/Audience 的 Valid），
// 保证新增取值时本文件不需要同步修改。
func parseTemplateQuery(r *http.Request, page httpx.PageRequest) (*TemplateQuery, error) {
	query := r.URL.Query()
	q := &TemplateQuery{
		Limit:  page.Limit(),
		Offset: page.Offset(),
	}

	if raw := strings.TrimSpace(query.Get("channel")); raw != "" {
		ch := Channel(raw)
		if !ch.Valid() {
			return nil, invalidField("channel", "只允许 email / sms / message")
		}
		q.Channel = &ch
	}

	if raw := strings.TrimSpace(query.Get("audience")); raw != "" {
		a := Audience(raw)
		if !a.Valid() {
			return nil, invalidField("audience", "只允许 user / customer / admin")
		}
		q.Audience = &a
	}

	if raw := strings.TrimSpace(query.Get("scene_code")); raw != "" {
		if !validToken(raw) {
			return nil, invalidField("scene_code", "非空且不超过 64 字节，只含安全字符")
		}
		q.SceneCode = raw
	}

	if raw := strings.TrimSpace(query.Get("enabled")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, invalidField("enabled", "必须是 true 或 false")
		}
		q.Enabled = &v
	}
	return q, nil
}

// parseDeliveryQuery 解析投递列表的过滤条件。
func parseDeliveryQuery(r *http.Request, page httpx.PageRequest) (*DeliveryQuery, error) {
	query := r.URL.Query()
	q := &DeliveryQuery{
		Limit:  page.Limit(),
		Offset: page.Offset(),
	}

	if raw := strings.TrimSpace(query.Get("status")); raw != "" {
		st := DeliveryStatus(raw)
		if !st.Valid() {
			return nil, invalidField("status",
				"只允许 pending / processing / accepted / delivered / failed / unknown")
		}
		q.Status = &st
	}

	if raw := strings.TrimSpace(query.Get("channel")); raw != "" {
		ch := Channel(raw)
		if !ch.Valid() {
			return nil, invalidField("channel", "只允许 email / sms / message")
		}
		q.Channel = &ch
	}
	return q, nil
}

// positiveUint64 解析正整数 ID。
func positiveUint64(raw, field string) (uint64, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || v == 0 {
		return 0, invalidField(field, "必须是正整数")
	}
	return v, nil
}

// invalidField 构造字段级 422 错误。
func invalidField(field, msg string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s：%s", field, msg).
		WithFields(errs.FieldError{Field: field, Message: msg})
}

// clampPage 限制 page 上界，避免 `(page-1)*size` 溢出。
func clampPage(p httpx.PageRequest) httpx.PageRequest {
	if p.Page > maxPageParam {
		p.Page = maxPageParam
	}
	return p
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

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeError 把服务层错误映射为 RFC 9457 problem+json。
//
// 顺序：
//  1. 业务错误（errs.As 命中）原样输出——重试路径的「不可重试」应由
//     域实现以业务错误表达；
//  2. 域哨兵按语义映射（模板 404 / 投递 404 / 租约失效表示正在投递）；
//  3. 其余交给 errs.From 归一为 PLT_INTERNAL（detail 不对外泄露）。
//
// 手写错误 JSON 是禁止的——所有出口都经 errs.WriteProblem。
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrTemplateNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodeNTFTemplateNotFound, "通知模板不存在"))
	case errors.Is(err, ErrDeliveryNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "投递任务不存在"))
	case errors.Is(err, ErrLeaseLost):
		// 租约仍在别处：任务正在投递中，此刻重试会造成重复发送。
		// 专用码 NTF_DELIVERY_NOT_RETRYABLE 尚未登记，暂用 NTF_DELIVERY_FAILED
		// 承载（502），detail 说明真实原因是「正在投递」。
		errs.WriteProblem(w, r, errs.New(errs.CodeNTFDeliveryFailed,
			"投递正在处理中或已落定，当前不可重试"))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────
//
// 与域模型分开：只暴露该暴露的字段。
//   - 投递**绝不含** payload_encrypted / lease_key / lease_until：
//     前者是收件地址与正文密文（红线），后两者是 worker 栅栏的内部字段
//   - ID 对外是字符串（API-DESIGN §1.1）
//   - 空字符串统一输出 null

// templateDTO 是模板的对外表示（管理端维护视图）。
type templateDTO struct {
	ID                 string            `json:"id"`
	Channel            string            `json:"channel"`
	Code               string            `json:"code"`
	Name               string            `json:"name"`
	Description        *string           `json:"description"`
	Audience           string            `json:"audience"`
	SceneCode          *string           `json:"scene_code"`
	Subject            *string           `json:"subject"`
	Content            string            `json:"content"`
	Variables          []string          `json:"variables"`
	ProviderVariables  map[string]string `json:"provider_variables"`
	ProviderTemplateID *string           `json:"provider_template_id"`
	Enabled            bool              `json:"enabled"`
	Custom             bool              `json:"custom"`
	SortOrder          uint32            `json:"sort_order"`
}

// newTemplateDTO 把模板映射为响应 DTO。
func newTemplateDTO(t *Template) templateDTO {
	vars := t.Variables
	if vars == nil {
		vars = []string{} // 序列化为 [] 而不是 null
	}
	provider := t.ProviderVariables
	if provider == nil {
		provider = map[string]string{}
	}
	return templateDTO{
		ID:                 formatID(t.ID),
		Channel:            string(t.Channel),
		Code:               t.Code,
		Name:               t.Name,
		Description:        optString(t.Description),
		Audience:           string(t.Audience),
		SceneCode:          optStringPtr(t.SceneCode),
		Subject:            optStringPtr(t.Subject),
		Content:            t.Content,
		Variables:          vars,
		ProviderVariables:  provider,
		ProviderTemplateID: optStringPtr(t.ProviderTemplateID),
		Enabled:            t.Enabled,
		Custom:             t.Custom,
		SortOrder:          t.SortOrder,
	}
}

// deliveryDTO 是投递记录的对外表示（管理端排障视图）。
type deliveryDTO struct {
	ID            string  `json:"id"`
	RecipientID   string  `json:"recipient_id"`
	RequestKey    string  `json:"request_key"`
	Channel       string  `json:"channel"`
	ChannelName   string  `json:"channel_name"`
	Status        string  `json:"status"`
	Attempts      uint32  `json:"attempts"`
	NextAttemptAt string  `json:"next_attempt_at"`
	QueueAfter    string  `json:"queue_after"`
	ErrorCode     *string `json:"error_code"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

// newDeliveryDTO 映射投递记录。
//
// **刻意不映射**：PayloadEncrypted（密文）、LeaseKey / LeaseUntil（栅栏内部字段）。
func newDeliveryDTO(d *Delivery) deliveryDTO {
	return deliveryDTO{
		ID:            formatID(d.ID),
		RecipientID:   formatID(d.RecipientID),
		RequestKey:    d.RequestKey,
		Channel:       string(d.Channel),
		ChannelName:   d.ChannelName,
		Status:        string(d.Status),
		Attempts:      d.Attempts,
		NextAttemptAt: formatTime(d.NextAttemptAt),
		QueueAfter:    formatTime(d.QueueAfter),
		ErrorCode:     optString(d.ErrorCode),
		CreatedAt:     formatTime(d.CreatedAt),
		UpdatedAt:     formatTime(d.UpdatedAt),
	}
}

// noticeReadDTO 是公告已读的对外表示。
//
// 不含 user_id：这是调用者自己的阅读记录，回传主体只会给前端多一个
// 「别人也能伪造」的字段。
type noticeReadDTO struct {
	ArticleID string `json:"article_id"`
	ReadAt    string `json:"read_at"`
}

// newNoticeReadDTO 映射公告已读。
func newNoticeReadDTO(n *NoticeRead) noticeReadDTO {
	return noticeReadDTO{
		ArticleID: formatID(n.ArticleID),
		ReadAt:    formatTime(n.ReadAt),
	}
}

// formatID 把自增主键渲染成字符串（API-DESIGN §1.1）。
func formatID(id uint64) string { return strconv.FormatUint(id, 10) }

// formatTime 以 RFC 3339（UTC）渲染时间（API-DESIGN §1.1）。
func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// optString 把空字符串渲染为 null。
func optString(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

// optStringPtr 把可空字符串渲染为 null（空串同样视为 null）。
func optStringPtr(s *string) *string {
	if s == nil {
		return nil
	}
	return optString(*s)
}
