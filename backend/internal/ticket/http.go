// 本文件是 ticket 域的 HTTP 适配层。
//
// 职责边界（《重构任务文档》第二节）：**解析请求 → 调服务 → 写响应**。
// 这里不出现状态机判定、不拼 SQL、不访问 db；非法迁移、越权、关闭后回复
// 全部由域服务（service.go）裁决，本层只做传输层映射与错误翻译。
//
// 契约依据：docs/API-DESIGN.md §1
//   - 路由挂在 `/api/v1` 下：`/client/tickets*`、`/admin/tickets*`
//   - 成功：直接返回数据；列表用 `{data, meta, links}`（httpx.NewPage）
//   - 失败：一律 RFC 9457 `application/problem+json`（errs.WriteProblem）
//   - **不用 code=0 信封**
//   - 金额：本域没有金额列；若将来加补偿/赔付字段，同样 int64 分
//   - ID 对外是字符串（避免 JS 精度问题），内部仍是 uint64
//
// # 身份边界（本文件最重要的一条）
//
// client 端用户身份**只**来自鉴权中间件写入 context 的 claims，**绝不接受**
// `user_id` 查询参数——否则任何已登录会员都能读他人工单。请求里出现
// `user_id` 一律 422（明确拒绝而非静默忽略）。claims 缺失返回 401，
// 解析失败返回 403，**不得回退成 0**（0 在服务层是「系统」的身份语义）。
//
// # 读侧为什么是接口而不是 Service 方法
//
// 域服务只提供写用例（Create/Reply/Close/Transition/Assign），列表与会话
// 读取在 `db/queries/ticket/ticket.sql` 里，由 cmd/ 的适配器实现。若把读
// 塞进 Service，本批次就要改服务层（越界）；若直接持有 *db.Queries，域内
// 就反向依赖了生成物。因此按 catalog 的 `AdminProductLister` 先例，在本层
// 定义 `Reader`，装配层注入，单测用替身驱动。
package ticket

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
	// clientDefaultPageSize 是客户端列表的默认每页条数（API-DESIGN §1.2：client 15）。
	clientDefaultPageSize = 15
	// adminDefaultPageSize 是管理端列表的默认每页条数（API-DESIGN §1.2：admin 20）。
	adminDefaultPageSize = 20

	// pathParamID 是 chi 路由里的工单 ID 参数名。
	pathParamID = "id"

	// 查询参数名。集中成常量，避免同一字段在解析与错误上报里写成两个名字。
	fieldStatus   = "status"
	fieldUserID   = "user_id"
	fieldAssignee = "assignee_id"
	fieldPriority = "priority"

	// maxPageParam 是 page 的上界。
	//
	// Offset 是 `(page-1)*page_size` 的整数乘法，服务层用 int32 承载。
	// 放任 page 取到上限会让乘法溢出成负数，SQL OFFSET 直接报错或返回
	// 错误数据。取 (MaxInt32 / MaxPageSize) + 1，保证乘积不溢出。
	maxPageParam = math.MaxInt32/httpx.MaxPageSize + 1
)

// ListQuery 是列表查询条件（客户端与管理端共用）。
//
// Status / UserID 为 nil 表示「不过滤」：管理端默认要看含已关闭的全量，
// 客户端默认看自己的全部工单。排序由仓储固定为 `updated_at DESC, id DESC`
// （见 ticket.sql），因此这里没有排序字段——声称支持而实际不生效比不支持更糟。
type ListQuery struct {
	Limit  int32
	Offset int32
	Status *Status
	// UserID 仅管理端使用；nil = 全站。
	UserID *uint64
}

// Reader 是工单的只读能力（本层定义，cmd/ 用 sqlc 适配）。
//
// 契约：
//   - GetTicket 无行时返回 ErrTicketNotFound（不要 (nil, nil)）；
//   - ListReplies 按 created_at 升序，已召回的回复**照样返回**（由 DTO 层
//     决定是否隐藏正文），这样总数与历史位置稳定；
//   - 两个列表方法返回的 total 必须与 items 使用同一过滤条件。
type Reader interface {
	GetTicket(ctx context.Context, id uint64) (*Ticket, error)
	ListTicketsByUser(ctx context.Context, userID uint64, q ListQuery) ([]Ticket, int64, error)
	ListTicketsForAdmin(ctx context.Context, q ListQuery) ([]Ticket, int64, error)
	ListReplies(ctx context.Context, ticketID uint64) ([]Reply, error)
}

// HandlerDeps 是 HTTP 层的依赖集合。全部字段必须非 nil（fail-closed）。
type HandlerDeps struct {
	// Service 提供写用例（创建、回复、关闭、流转、指派）。
	Service *Service
	// Reader 提供列表与会话读取。
	Reader Reader
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 ticket 域的 HTTP 处理器。无内部可变状态，可并发共享。
type Handler struct {
	svc        *Service
	reader     Reader
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝。
//
// 漏注入属于装配错误，必须在启动阶段暴露，而不是等第一个请求才 panic。
func NewHandler(deps HandlerDeps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errors.New("ticket: HandlerDeps.Service 不能为 nil（handler 装配缺失）")
	case deps.Reader == nil:
		return nil, errors.New("ticket: HandlerDeps.Reader 不能为 nil（列表/详情无数据来源）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("ticket: HandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &Handler{svc: deps.Service, reader: deps.Reader, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClient 注册客户端路由（装配层负责套 requireAuth(manager, authz.TypClient)）。
//
// 路径相对 `/api/v1` 挂载点，即最终为 `/api/v1/client/tickets*`。
func (h *Handler) MountClient(r chi.Router) {
	r.Get("/client/tickets", h.handleClientList)
	r.Post("/client/tickets", h.handleClientCreate)
	r.Get("/client/tickets/{id}", h.handleClientGet)
	r.Post("/client/tickets/{id}/replies", h.handleClientReply)
	r.Post("/client/tickets/{id}/close", h.handleClientClose)
}

// MountAdmin 注册管理端路由（装配层负责套 requireAuth(manager, authz.TypAdmin)）。
//
// **不要**与 MountClient 挂到同一个 router 的不同子路由之外再重复挂载：
// chi 会因重复路径 panic。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/tickets", h.handleAdminList)
	r.Post("/admin/tickets/{id}/assign", h.handleAdminAssign)
	r.Post("/admin/tickets/{id}/transition", h.handleAdminTransition)
}

// ── 客户端 ──────────────────────────────────────────────────────────────

// handleClientList 处理 GET /client/tickets（当前会员的工单，最新更新在前）。
func (h *Handler) handleClientList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.clientActor(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 显式拒绝而不是忽略：静默忽略会让「筛选没生效」变成难查的线上问题，
	// 而放行则直接是越权读取他人工单的入口。
	if raw := strings.TrimSpace(r.URL.Query().Get(fieldUserID)); raw != "" {
		h.writeError(w, r, invalidField(fieldUserID, "该参数仅管理端可用，用户身份由访问令牌确定"))
		return
	}

	q, page, err := parseListQuery(r, clientDefaultPageSize, false)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	h.serveList(w, r, page, q, func(c context.Context, q ListQuery) ([]Ticket, int64, error) {
		return h.reader.ListTicketsByUser(c, actor.ID, q)
	})
}

// handleClientCreate 处理 POST /client/tickets。
//
// 归属与初始状态由服务端决定：UserID 取 claims，Status/Assignee 不接受入参。
func (h *Handler) handleClientCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.clientActor(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body createTicketRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	priority, err := parsePriority(body.Priority)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	serviceID, err := parseOptionalID(body.ServiceID, "service_id")
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 字段级语义校验（标题长度、部门长度、优先级范围）在服务层，本层不复制，
	// 否则两处规则迟早漂移，且漂移后以谁为准没有答案。
	id, err := h.svc.Create(ctx, actor, CreateInput{
		UserID:     actor.ID,
		Department: body.Department,
		Subject:    body.Subject,
		Priority:   priority,
		ServiceID:  serviceID,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 不做「创建后回读」：回读失败会产生「已创建但报 500」的假失败，
	// 客户端重试就多出一张重复工单。
	httpx.Created(w, "/api/v1/client/tickets/"+formatID(id), createdDTO{ID: formatID(id)})
}

// handleClientGet 处理 GET /client/tickets/{id}（详情含会话流）。
func (h *Handler) handleClientGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.clientActor(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	t, err := h.loadVisible(ctx, actor, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	replies, err := h.reader.ListReplies(ctx, t.ID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	items := make([]replyDTO, 0, len(replies))
	for i := range replies {
		items = append(items, newReplyDTO(&replies[i], true))
	}
	dto := newTicketDTO(t)
	httpx.WriteJSON(w, http.StatusOK, ticketDetailDTO{ticketDTO: dto, Replies: items})
}

// handleClientReply 处理 POST /client/tickets/{id}/replies。
//
// **已关闭工单的回复必须 422**：域服务在写库前拒绝（状态判定），适配器还会
// 在条件 INSERT 里再挡一次并发关闭。本层只负责把两种形态（已带业务码的
// *errs.Error、裸哨兵 ErrTicketClosed）都翻译成 TKT_STATUS_INVALID，
// 绝不让哨兵落到 errs.From 变成 500——那会让用户以为服务崩了。
func (h *Handler) handleClientReply(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.clientActor(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body createReplyRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	replyID, err := h.svc.Reply(ctx, actor, id, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// Location 指向**回复所属的集合**：本域没有单条回复的读取路由，
	// 指向一个 404 的 URL 比指向包含它的工单会话更糟。
	httpx.Created(w, r.URL.Path, createdDTO{ID: formatID(replyID)})
}

// handleClientClose 处理 POST /client/tickets/{id}/close。
//
// 关闭来源由服务层按操作人身份写成 client，客户端不能自称 auto/admin。
func (h *Handler) handleClientClose(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.clientActor(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if cerr := h.svc.Close(ctx, actor, id); cerr != nil {
		h.writeError(w, r, cerr)
		return
	}
	httpx.NoContent(w)
}

// ── 管理端 ──────────────────────────────────────────────────────────────

// handleAdminList 处理 GET /admin/tickets（可跨用户；user_id 可选）。
func (h *Handler) handleAdminList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := h.staffActor(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}

	q, page, err := parseListQuery(r, adminDefaultPageSize, true)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	h.serveList(w, r, page, q, func(c context.Context, q ListQuery) ([]Ticket, int64, error) {
		return h.reader.ListTicketsForAdmin(c, q)
	})
}

// handleAdminAssign 处理 POST /admin/tickets/{id}/assign。
//
// 请求体：{"assignee_id": "..."}（客服的管理员 ID）。
// 指派到 open 工单会同时推进到 in_progress，由服务层完成。
func (h *Handler) handleAdminAssign(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.staffActor(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body assignRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	assigneeID, err := parseRequiredID(body.AssigneeID, fieldAssignee)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if aerr := h.svc.Assign(ctx, actor, id, assigneeID); aerr != nil {
		h.writeError(w, r, aerr)
		return
	}
	httpx.NoContent(w)
}

// handleAdminTransition 处理 POST /admin/tickets/{id}/transition。
//
// 请求体：{"status": "in_progress" | "resolved" | "closed"}。
// 边集（逐级前进 / 直接关闭）与目标状态合法性都在域模型里判定。
func (h *Handler) handleAdminTransition(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	actor, err := h.staffActor(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body transitionRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	to, err := parseRequiredStatus(body.Status, fieldStatus)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if terr := h.svc.Transition(ctx, actor, id, *to); terr != nil {
		h.writeError(w, r, terr)
		return
	}
	httpx.NoContent(w)
}

// ── 共用骨架 ────────────────────────────────────────────────────────────

// serveList 是两端列表的共同骨架：调用读取能力 → 映射 DTO → 分页信封。
//
// 抽出来避免两处逻辑漂移（例如一处夹了 page 上界、另一处忘了）。
func (h *Handler) serveList(
	w http.ResponseWriter,
	r *http.Request,
	page httpx.PageRequest,
	q ListQuery,
	fetch func(context.Context, ListQuery) ([]Ticket, int64, error),
) {
	items, total, err := fetch(r.Context(), q)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	out := make([]ticketDTO, 0, len(items))
	for i := range items {
		out = append(out, newTicketDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}

// loadVisible 读取工单并校验当前操作人可见性。
//
// 不存在与无权访问返回**同一个错误**（404）：区分两者等于给了「工单 ID
// 是否存在」的探测接口。
func (h *Handler) loadVisible(ctx context.Context, actor Actor, id uint64) (*Ticket, error) {
	t, err := h.reader.GetTicket(ctx, id)
	if err != nil {
		return nil, err
	}
	if t == nil || !t.VisibleTo(actor) {
		return nil, errs.Newf(errs.CodeTKTNotFound, "工单 %d 不存在", id)
	}
	return t, nil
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

// clientActor 构造客户端操作人。
//
// 先校验令牌端（防装配层漏套中间件时 admin 令牌混入），再解析 subject；
// 解析失败 403，**不回退 0**。
func (h *Handler) clientActor(ctx context.Context) (Actor, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return Actor{}, err
	}
	if terr := authz.RequireType(c, authz.TypClient); terr != nil {
		return Actor{}, terr
	}
	id, err := subjectID(c)
	if err != nil {
		return Actor{}, err
	}
	return Actor{Role: RoleClient, ID: id}, nil
}

// staffActor 构造管理端操作人（管理员 ID 即回复/关闭的审计主体）。
func (h *Handler) staffActor(ctx context.Context) (Actor, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return Actor{}, err
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return Actor{}, terr
	}
	id, err := subjectID(c)
	if err != nil {
		return Actor{}, err
	}
	return Actor{Role: RoleStaff, ID: id}, nil
}

// subjectID 把 claims.sub 解析为 uint64。
func subjectID(c *authz.Claims) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID")
	}
	return id, nil
}

// ── 请求解析 ────────────────────────────────────────────────────────────

// parseListQuery 解析分页 + 状态过滤（管理端额外解析 user_id）。
//
// 返回的 PageRequest 已夹住 page 上界，供 NewPage 生成 links——links 与
// 实际查询必须用同一个 page 值，否则 next 会指向服务端不会接受的页码。
func parseListQuery(r *http.Request, defaultSize int, allowUserID bool) (ListQuery, httpx.PageRequest, error) {
	page, err := httpx.ParsePage(r, defaultSize, nil)
	if err != nil {
		return ListQuery{}, page, err
	}
	if page.Page > maxPageParam {
		page.Page = maxPageParam
	}
	status, err := parseStatusFilter(r.URL.Query().Get(fieldStatus))
	if err != nil {
		return ListQuery{}, page, err
	}
	q := ListQuery{
		Limit:  int32(page.PageSize), //nolint:gosec // G115 误报：ParsePage 已把 PageSize 限制在 1..100
		Offset: offsetOf(page),
		Status: status,
	}
	if allowUserID {
		raw := strings.TrimSpace(r.URL.Query().Get(fieldUserID))
		if raw != "" {
			id, perr := parseRequiredID(raw, fieldUserID)
			if perr != nil {
				return ListQuery{}, page, perr
			}
			q.UserID = &id
		}
	}
	return q, page, nil
}

// offsetOf 计算并夹住 SQL OFFSET。
//
// Page 已被 maxPageParam 夹住，乘积不会溢出 int32；这里再做一次上界判断，
// 是为了让「真的溢出」变成可读的 422，而不是静默传一个负数给 SQL。
func offsetOf(page httpx.PageRequest) int32 {
	offset := int64(page.Page-1) * int64(page.PageSize)
	if offset < 0 || offset > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(offset)
}

// parseStatusFilter 解析可选的 status 过滤（空串表示不过滤）。
func parseStatusFilter(raw string) (*Status, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	return parseRequiredStatus(raw, fieldStatus)
}

// parseRequiredStatus 把状态名解析为 Status。
func parseRequiredStatus(raw, field string) (*Status, error) {
	raw = strings.TrimSpace(raw)
	for _, s := range []Status{StatusOpen, StatusInProgress, StatusResolved, StatusClosed} {
		if s.String() == raw {
			v := s
			return &v, nil
		}
	}
	return nil, invalidField(field, "只允许 open / in_progress / resolved / closed")
}

// parsePriority 把优先级名解析为 Priority；空串表示未指定（服务层归一为 low）。
//
// 只认 spec 枚举里的四个名字 [low, normal, high, urgent]（api/openapi.yaml 三处
// 一致）。**刻意不接受旧名 `medium`**：接受它等于让同一状态有两个外部名字，
// 之后每处入参校验与前端映射都要多写一个分支，而契约侧永远不会承认它。
func parsePriority(raw string) (Priority, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	for _, p := range []Priority{PriorityLow, PriorityNormal, PriorityHigh, PriorityUrgent} {
		if p.String() == raw {
			return p, nil
		}
	}
	return 0, invalidField(fieldPriority, "只允许 low / normal / high / urgent")
}

// pathID 解析路径里的 `{id}`。
func pathID(r *http.Request) (uint64, error) {
	return parseRequiredID(chi.URLParam(r, pathParamID), pathParamID)
}

// parseRequiredID 解析必填的正整数 ID。
func parseRequiredID(raw, field string) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, invalidField(field, "必须是正整数（ID 以字符串传递）")
	}
	return id, nil
}

// parseOptionalID 解析可空的字符串 ID（nil 或空串表示不设置）。
func parseOptionalID(raw *string, field string) (*uint64, error) {
	if raw == nil {
		return nil, nil
	}
	s := strings.TrimSpace(*raw)
	if s == "" {
		return nil, nil
	}
	id, err := parseRequiredID(s, field)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// invalidField 构造字段级 422 错误。
func invalidField(field, msg string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s：%s", field, msg).
		WithFields(errs.FieldError{Field: field, Message: msg})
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

// writeError 把错误映射为 RFC 9457 problem+json。
//
// 顺序：
//  1. 已带业务码的错误（errs.As 命中）原样输出——服务层的 TKT_NOT_FOUND /
//     TKT_STATUS_INVALID 就属于这一类，**不要**在这里改写它的码；
//  2. 裸哨兵：适配器/读取实现未包装的 ErrTicketNotFound、ErrReplyNotFound、
//     ErrTicketClosed。裸哨兵不是 *errs.Error，直接交给 errs.From 会变成
//     500——「工单已关闭」被报成服务端错误，用户会反复重试。
//  3. 其余归一为 PLT_INTERNAL（detail 不对外泄露）。
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrTicketClosed):
		errs.WriteProblem(w, r, errs.New(errs.CodeTKTStatusInvalid,
			"工单已关闭，不可再回复"))
	case errors.Is(err, ErrTicketNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodeTKTNotFound, "工单不存在"))
	case errors.Is(err, ErrReplyNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "回复不存在"))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// ── 请求体 DTO ──────────────────────────────────────────────────────────

// createTicketRequest 是创建工单的入参。
//
// 刻意不含 user_id / status / assignee_id / created_at：这些由服务端决定，
// 放进 body 就给了「替他人建单」「自建已关闭工单」的入口。
type createTicketRequest struct {
	Subject    string  `json:"subject"`
	Department string  `json:"department"`
	Priority   string  `json:"priority"`
	ServiceID  *string `json:"service_id"`
}

// attachmentRequest 是附件的展示元数据（文件本体在对象存储）。
type attachmentRequest struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	SizeBytes int64  `json:"size_bytes"`
}

// createReplyRequest 是追加回复的入参。
type createReplyRequest struct {
	Content      string              `json:"content"`
	Attachments  []attachmentRequest `json:"attachments"`
	QuoteReplyID *string             `json:"quote_reply_id"`
}

// toInput 把请求体映射为服务层入参（只做类型转换，不做业务校验）。
func (b createReplyRequest) toInput() (ReplyInput, error) {
	atts := make([]Attachment, 0, len(b.Attachments))
	for _, a := range b.Attachments {
		atts = append(atts, Attachment{Name: a.Name, URL: a.URL, SizeBytes: a.SizeBytes})
	}
	quote, err := parseOptionalID(b.QuoteReplyID, "quote_reply_id")
	if err != nil {
		return ReplyInput{}, err
	}
	return ReplyInput{Content: b.Content, Attachments: atts, QuoteReplyID: quote}, nil
}

// assignRequest 是指派请求体。
type assignRequest struct {
	AssigneeID string `json:"assignee_id"`
}

// transitionRequest 是状态流转请求体。
type transitionRequest struct {
	Status string `json:"status"`
}

// createdDTO 是创建/追加成功的最小响应体。
//
// 不回读完整对象：回读失败会让一次已成功的写入报 500，客户端重试就产生重复。
type createdDTO struct {
	ID string `json:"id"`
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────
//
// 与域模型分开：只暴露该暴露的字段。
//   - ID 对外是字符串（API-DESIGN §1.1）
//   - 时间统一 RFC 3339（UTC）
//   - 空字符串/未知时间统一 null

// ticketDTO 是工单的对外表示（列表与详情共用）。
type ticketDTO struct {
	ID          string  `json:"id"`
	UserID      string  `json:"user_id"`
	Department  string  `json:"department"`
	Subject     string  `json:"subject"`
	Priority    string  `json:"priority"`
	Status      string  `json:"status"`
	ServiceID   *string `json:"service_id"`
	AssigneeID  *string `json:"assignee_id"`
	CloseReason *string `json:"close_reason"`
	CreatedAt   *string `json:"created_at"`
	UpdatedAt   *string `json:"updated_at"`
}

// ticketDetailDTO 是工单详情：在列表字段之上附带会话流。
type ticketDetailDTO struct {
	ticketDTO
	Replies []replyDTO `json:"replies"`
}

// replyDTO 是单条回复。
//
// 已召回的回复 Content 输出 null（只留召回占位与时间），但不从列表里删除：
// 删除会让历史位置错乱，且审计需要看到召回痕迹。正文仍保存在库中。
type replyDTO struct {
	ID           string          `json:"id"`
	TicketID     string          `json:"ticket_id"`
	AuthorID     string          `json:"author_id"`
	IsStaff      bool            `json:"is_staff"`
	Content      *string         `json:"content"`
	Attachments  []attachmentDTO `json:"attachments"`
	QuoteReplyID *string         `json:"quote_reply_id"`
	RecalledAt   *string         `json:"recalled_at"`
	CreatedAt    *string         `json:"created_at"`
}

// attachmentDTO 是附件的对外表示（体积是 int64 字节，不是 float）。
type attachmentDTO struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	SizeBytes int64  `json:"size_bytes"`
}

// newTicketDTO 把域工单映射为响应 DTO。
func newTicketDTO(t *Ticket) ticketDTO {
	return ticketDTO{
		ID:          formatID(t.ID),
		UserID:      formatID(t.UserID),
		Department:  t.Department,
		Subject:     t.Subject,
		Priority:    t.Priority.String(),
		Status:      t.Status.String(),
		ServiceID:   formatOptID(t.ServiceID),
		AssigneeID:  formatOptID(t.AssigneeID),
		CloseReason: formatCloseReason(t.CloseReason),
		CreatedAt:   formatOptTime(&t.CreatedAt),
		UpdatedAt:   formatOptTime(&t.UpdatedAt),
	}
}

// newReplyDTO 映射回复；hideRecalled 为 true 时不输出已召回回复的正文。
func newReplyDTO(r *Reply, hideRecalled bool) replyDTO {
	atts := make([]attachmentDTO, 0, len(r.Attachments))
	for _, a := range r.Attachments {
		atts = append(atts, attachmentDTO{Name: a.Name, URL: a.URL, SizeBytes: a.SizeBytes})
	}
	var content *string
	if r.RecalledAt == nil || !hideRecalled {
		content = &r.Content
	}
	return replyDTO{
		ID:           formatID(r.ID),
		TicketID:     formatID(r.TicketID),
		AuthorID:     formatID(r.AuthorID),
		IsStaff:      r.IsStaff,
		Content:      content,
		Attachments:  atts,
		QuoteReplyID: formatOptID(r.QuoteReplyID),
		RecalledAt:   formatOptTime(r.RecalledAt),
		CreatedAt:    formatOptTime(&r.CreatedAt),
	}
}

// formatID 把自增主键渲染成字符串（API-DESIGN §1.1）。
func formatID(id uint64) string { return strconv.FormatUint(id, 10) }

// formatOptID 渲染可空 ID（nil → null）。
func formatOptID(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := formatID(*id)
	return &s
}

// formatCloseReason 渲染关闭来源；nil 说明工单未关闭（或历史行缺失）→ null。
func formatCloseReason(r *CloseReason) *string {
	if r == nil {
		return nil
	}
	s := string(*r)
	return &s
}

// formatOptTime 渲染可空时间；零值表示「历史行缺失」→ null。
func formatOptTime(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
