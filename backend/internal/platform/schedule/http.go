package schedule

// 本文件是定时任务域的管理端 HTTP 层（3 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET  /admin/schedules                 列表（分页 + 可选 ?status=）
//	POST /admin/schedules/{id}/trigger    手动触发（202 + ScheduleRun）
//	GET  /admin/schedules/{id}/runs       运行记录（分页 + 可选 ?status=）
//
// 三个都挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # `{id}` 是任务键，不是自增 ID
//
// 契约把路径参数声明为 `ResourceId`（「整数以字符串表示」），本域刻意不遵守：
// 任务清单是代码常量，没有任何一列能存它的自增 id，而编一套 id 会在注册表
// 增删时漂移（见包注释）。键的合法字符集按 SQL 标识符的保守子集校验
// （字母、数字、`._-`），长度上限与台账列宽 120 对齐——超长/含非法字符的键
//
//	**不可能在注册表里**，直接 404，不送进任何 SQL。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403；主体不是
// 正整数 → 403（**不回退到 0**：0 会写进台账的 summary，审计无法追溯到人）。
//
// 权限码（契约描述里的 `schedule.trigger`）**未校验**：Go 侧没有权限码常量表，
// `authz.RequireScope` 至今零调用；拿字符串去校验只会让所有管理员令牌都 403。
// 这是已知缺口，已写入回执的 coordinatorTodo。
//
// # 错误映射
//
//	ErrTaskNotFound          → 404（PLT_NOT_FOUND）
//	ErrTaskBusy              → 409（IDN_CONFLICT，detail 保留具体原因）
//	ErrManualTriggerDisabled → 409（同上）
//	参数/分页非法           → 422（errs 原样）
//	其余                     → errs.From（PLT_INTERNAL 500）
//
// 409 用平台已登记的 `IDN_CONFLICT`（「当前状态不允许该操作」）而不是新码：
// errs 码表不在本批边界内，而该码的语义与状态码恰好是这里需要的。

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// defaultPageSize 是列表默认页大小（与契约 PageSize 的 default 一致）。
const defaultPageSize = 20

// maxTaskKeyBytes 与台账列宽 `task_key VARCHAR(120)` 一致。
const maxTaskKeyBytes = 120

// Deps 是 HTTP 层的依赖。
type Deps struct {
	Service *Service
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是定时任务域的 3 个管理端端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "schedule: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "schedule: ClaimsFrom 不能为 nil（否则无法取当前管理员）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 3 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/schedules", h.list)
	r.Post("/admin/schedules/{id}/trigger", h.trigger)
	r.Get("/admin/schedules/{id}/runs", h.runs)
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

// list 返回任务分页。
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	page, err := httpx.ParsePage(r, defaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	status, err := ParseTaskStatusFilter(r.URL.Query().Get("status"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	res, err := h.svc.ListTasks(r.Context(), TaskListQuery{Status: status}, page.Limit(), page.Offset())
	if err != nil {
		errs.WriteProblem(w, r, errs.From(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, res.Total, res.Items, r))
}

// trigger 手动触发一个任务。
func (h *Handler) trigger(w http.ResponseWriter, r *http.Request) {
	adminID, ok := h.requireAdminID(w, r)
	if !ok {
		return
	}
	key, err := taskKeyParam(r)
	if err != nil {
		// 走统一的错误映射：taskKeyParam 只产出 ErrTaskNotFound，
		// 直接交给 errs.WriteProblem 会被归一成 PLT_INTERNAL（500）——
		// 畸形键是「资源不存在」，必须是 404。
		h.writeProblem(w, r, err)
		return
	}
	res, err := h.svc.Trigger(r.Context(), key, adminID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if res.Reclaimed > 0 {
		// 回收说明台账里有过期未收尾的记录（worker 崩过、执行器从未接）。
		// 记一条日志给运维：这是「同一任务此前卡住过」的唯一痕迹。
		slog.InfoContext(r.Context(), "reclaimed stale schedule runs before manual trigger",
			slog.String("task", key), slog.Int("reclaimed", res.Reclaimed))
	}
	httpx.WriteJSON(w, http.StatusAccepted, res.Run.View())
}

// runs 返回一个任务的运行记录分页。
func (h *Handler) runs(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	key, err := taskKeyParam(r)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, defaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	status, err := ParseRunStatusFilter(r.URL.Query().Get("status"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	res, err := h.svc.ListRuns(r.Context(), key, status, page.Limit(), page.Offset())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	views := make([]RunView, 0, len(res.Items))
	for i := range res.Items {
		views = append(views, res.Items[i].View())
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, res.Total, views, r))
}

// ── 身份 ──────────────────────────────────────────────────────────

// requireAdmin 校验当前请求来自管理端令牌（不需要主体 ID 的端点用）。
//
// 返回 false 时已写出错误响应，调用方直接 return。
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	_, ok := h.requireAdminID(w, r)
	return ok
}

// requireAdminID 校验管理端令牌并返回管理员 ID。
//
// 先校验令牌端（防装配层漏套中间件时 client 令牌混入），再解析 subject。
// 解析失败一律 403——**不得回退到 0**：0 在台账里是「无触发者」。
func (h *Handler) requireAdminID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	c, ok := h.claimsFrom(r.Context())
	if !ok || c == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息"))
		return 0, false
	}
	if err := authz.RequireType(c, authz.TypAdmin); err != nil {
		errs.WriteProblem(w, r, err)
		return 0, false
	}
	id, perr := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if perr != nil || id == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID"))
		return 0, false
	}
	return id, true
}

// ── 参数 ──────────────────────────────────────────────────────────

// taskKeyParam 取路径里的 `{id}`（任务键）。
//
// 空值/超长/含非法字符一律 404 而不是 422：路径参数是资源标识，
// 「不是注册表里的任务」与「格式不对到不可能是任务」对外同形——
// 制造第二个错误分支只会让客户端多写一套处理。
//
// 字符集是保守子集（字母、数字、`.` `_` `-`）：注册表里的键全部落在这个
// 集合内（含 `finance-hot-standby-drift` 这类连字符键）。
func taskKeyParam(r *http.Request) (string, error) {
	raw := strings.TrimSpace(chi.URLParam(r, "id"))
	if raw == "" || len(raw) > maxTaskKeyBytes {
		return "", ErrTaskNotFound
	}
	for _, c := range raw {
		okChar := c == '.' || c == '_' || c == '-' ||
			(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !okChar {
			return "", ErrTaskNotFound
		}
	}
	return raw, nil
}

// ── 错误映射 ──────────────────────────────────────────────────────

// writeProblem 把领域错误翻译成 problem+json。
func (h *Handler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrTaskNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "定时任务不存在"))
	case errors.Is(err, ErrTaskBusy), errors.Is(err, ErrManualTriggerDisabled):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict, sentinelDetail(err)))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// sentinelDetail 提取 409 的具体原因。
//
// `fmt.Errorf("%w: 具体原因", ErrTaskBusy)` 的 Error() 是
// `schedule: 该任务已有排队或运行中的记录: 具体原因`。给客户端的 detail
// 只保留冒号后的部分（前缀是实现细节），没有具体原因时用哨兵默认文案。
func sentinelDetail(err error) string {
	msg := err.Error()
	for _, sentinel := range []error{ErrTaskBusy, ErrManualTriggerDisabled} {
		marker := sentinel.Error() + ": "
		if i := strings.Index(msg, marker); i >= 0 {
			if rest := strings.TrimSpace(msg[i+len(marker):]); rest != "" {
				return rest
			}
		}
	}
	for _, sentinel := range []error{ErrTaskBusy, ErrManualTriggerDisabled} {
		if errors.Is(err, sentinel) {
			return strings.TrimPrefix(sentinel.Error(), "schedule: ")
		}
	}
	return "当前状态不允许该操作"
}
