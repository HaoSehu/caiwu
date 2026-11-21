package schedulequeue

// 本文件是「调度队列作业」的管理端 HTTP 层（2 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET  /admin/schedule_queue_jobs                   列表（分页 + ?status= ?queue=）
//	POST /admin/schedule_queue_jobs/{id}/retry        重试（202）
//
// 两条都挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403。
// 重试不写操作人（outbox 表没有这一列）：它对**投递**生效，而投递本身
// 由消费方保证幂等。**但仍必须验令牌端**——队列里可能含业务事件，
// 会员端不该看到「有哪些账单通知在排队」。
//
// 权限码（契约描述里的 `schedule.retry`）**未校验**：Go 侧没有权限码常量表，
// `authz.RequireScope` 至今零调用（全仓同款缺口，已记入 coordinatorTodo）。
//
// # 契约里的 `name` 查询参数
//
// 契约只声明了 `status` 与 `queue` 两个查询参数。`name` 是响应字段，
// 没有对应的过滤参数——本实现**不**支持 `?name=`（多支持一个契约外的
// 参数会让前端误以为它能用）。仓储契约里保留 `Filter.Name` 是为将来
// 产品明确要求时不用改仓储。
//
// # 错误映射
//
//	ErrJobNotFound      → 404（PLT_NOT_FOUND）
//	ErrJobNotRetryable   → 409（IDN_CONFLICT，detail 保留当前状态）
//	参数/分页非法        → 422（errs 原样）
//	其余                → errs.From（PLT_INTERNAL 500）

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// Deps 是 HTTP 层的依赖。
type Deps struct {
	Service *Service
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是队列作业域的 2 个管理端端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "schedulequeue: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"schedulequeue: ClaimsFrom 不能为 nil（否则会员端令牌也能读队列）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 2 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/schedule_queue_jobs", h.list)
	r.Post("/admin/schedule_queue_jobs/{id}/retry", h.retry)
}

// Routes 返回只含本域路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// ── 端点 ──────────────────────────────────────────────────────────

// list 返回队列作业分页。
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	// 排序白名单为空：契约只声明 page / page_size / status / queue，
	// 排序固定 id DESC（见 SQL）。传 sort 会被 ParsePage 拒绝。
	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	status, err := ParseStatusFilter(r.URL.Query().Get("status"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	queue, err := ParseQueueFilter(r.URL.Query().Get("queue"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	res, err := h.svc.List(r.Context(), Filter{Status: status, Queue: queue},
		page.Limit(), page.Offset())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	views := make([]View, 0, len(res.Items))
	for i := range res.Items {
		views = append(views, res.Items[i].View())
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, res.Total, views, r))
}

// retry 重试一条失败的作业。
func (h *Handler) retry(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	id, err := jobIDParam(r)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	rec, err := h.svc.Retry(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	// 契约只声明 202（无 body）。本实现回读重置后的记录并返回：
	// 「已受理」对一个同步完成的重置来说信息量太低——运营最想知道的是
	// 「它现在是 pending 了吗、attempts 归零了吗」。
	// 这是契约缺口（应声明 body），已记入 coordinatorTodo。
	httpx.WriteJSON(w, http.StatusAccepted, rec.View())
}

// ── 身份 ──────────────────────────────────────────────────────────

// requireAdmin 校验当前请求来自管理端令牌。
//
// 返回 false 时已写出错误响应，调用方直接 return。
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	c, ok := h.claimsFrom(r.Context())
	if !ok || c == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息"))
		return false
	}
	if err := authz.RequireType(c, authz.TypAdmin); err != nil {
		errs.WriteProblem(w, r, err)
		return false
	}
	return true
}

// ── 参数 ──────────────────────────────────────────────────────────

// jobIDParam 取路径里的 `{id}`（正整数）。
//
// 空值 / 非数字 / 0 一律 404：路径参数是资源标识，「格式不对到不可能是
// 作业」与「这条作业不存在」对外同形。制造第二个错误分支只会让客户端
// 多写一套处理，而操作人真正需要的信息是「这个 ID 没有对应的作业」。
func jobIDParam(r *http.Request) (uint64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, "id"))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, ErrJobNotFound
	}
	return id, nil
}

// ── 错误映射 ──────────────────────────────────────────────────────

// writeProblem 把领域错误翻译成 problem+json。
func (h *Handler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrJobNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "队列作业不存在"))
	case errors.Is(err, ErrJobNotRetryable):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict, conflictDetail(err)))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// conflictDetail 提取 409 的具体原因。
//
// `fmt.Errorf("%w: 具体原因", ErrJobNotRetryable)` 的 Error() 形如
// `schedulequeue: 队列作业当前状态不允许重试: 作业 #7 当前状态为 done…`。
// 给客户端的 detail 只保留冒号后的部分（前缀是实现细节）。
func conflictDetail(err error) string {
	const marker = "schedulequeue: 队列作业当前状态不允许重试: "
	msg := err.Error()
	if i := strings.Index(msg, marker); i >= 0 {
		if rest := strings.TrimSpace(msg[i+len(marker):]); rest != "" {
			return rest
		}
	}
	return "队列作业当前状态不允许重试"
}
