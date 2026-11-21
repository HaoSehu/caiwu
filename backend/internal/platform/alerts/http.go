package alerts

// 本文件是告警域的管理端 HTTP 层（3 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET  /admin/alerts                       列表（分页 + 可选 ?status= ?severity=）
//	POST /admin/alerts/{id}/acknowledge      确认（204）
//	POST /admin/alerts/{id}/resolve          关闭（204，需 resolution）
//
// 三个都挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403；
// 主体不是正整数 → 403（**不回退到 0**：0 会写进 `acknowledged_by`，
// 审计无法追溯到人）。列表端点不需要主体 ID，但同样先验令牌端——
// 装配层漏套中间件时，client 令牌不能因为「列表不写库」而混进来。
//
// 权限码（契约描述里的 `alerts.manage` 之类）**未校验**：Go 侧没有权限码
// 常量表，`authz.RequireScope` 至今零调用；拿字符串去校验只会让所有管理员
// 令牌都 403（scopes 来自 identity_roles.permissions）。这是已知缺口，
// 已写入回执的 coordinatorTodo。
//
// # 错误映射
//
//	ErrAlertNotFound   → 404（PLT_NOT_FOUND）
//	ErrAlertConflict   → 409（IDN_CONFLICT，detail 保留当前状态）
//	参数/分页/请求体非法 → 422（errs 原样）
//	其余                → errs.From（PLT_INTERNAL 500）
//
// 409 用平台已登记的 `IDN_CONFLICT`（「当前状态不允许该操作」）而不是新码：
// errs 码表不在本批边界内，而该码的语义与状态码恰好是这里需要的。
// 与 `internal/platform/schedule`、`internal/platform/database` 同一口径。
//
// # `{id}` 的解析口径
//
// 非法 ID（空、非数字、0）返回 **404 而不是 422**：路径参数是资源标识，
// 「格式不对到不可能是告警」与「这条告警不存在」对外同形。制造第二个错误
// 分支只会让客户端多写一套处理，而操作人真正需要的信息是「这个 ID 没有对应
// 的告警」。与 `internal/platform/database` 的 `pathID` 同一口径。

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

// maxBodyBytes 是关闭告警请求体的上限。
//
// resolution 上限 500 字符（utf8mb4 下最坏 2000 字节），1 MiB 是给未来字段
// 留的余量，同时防止一个超大 body 吃掉进程内存。
const maxBodyBytes = 1 << 20

// Deps 是 HTTP 层的依赖。
type Deps struct {
	Service *Service
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是告警域的 3 个管理端端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "alerts: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"alerts: ClaimsFrom 不能为 nil（否则无法取当前管理员）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 3 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/alerts", h.list)
	r.Post("/admin/alerts/{id}/acknowledge", h.acknowledge)
	r.Post("/admin/alerts/{id}/resolve", h.resolve)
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

// list 返回告警分页。
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	// 排序白名单为空：契约只声明了 page / page_size / status / severity，
	// 排序固定 created_at DESC, id DESC（见 SQL）。传 sort 会被 ParsePage 拒绝。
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
	severity, err := ParseSeverityFilter(r.URL.Query().Get("severity"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	res, err := h.svc.List(r.Context(), Filter{Status: status, Severity: severity},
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

// acknowledge 确认一条告警。
func (h *Handler) acknowledge(w http.ResponseWriter, r *http.Request) {
	adminID, ok := h.requireAdminID(w, r)
	if !ok {
		return
	}
	id, err := alertIDParam(r)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if err := h.svc.Acknowledge(r.Context(), id, adminID); err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// resolveBody 是关闭告警的请求体。
//
// 用指针字段而不是空结构：契约 `required: [resolution]`，缺字段必须报错。
// 若用 `string`，缺字段与空串无法区分，只能统一报「不能为空」——
// 那对「字段名拼错」的排查帮助很小。
type resolveBody struct {
	Resolution *string `json:"resolution"`
}

// resolve 关闭一条告警。
func (h *Handler) resolve(w http.ResponseWriter, r *http.Request) {
	adminID, ok := h.requireAdminID(w, r)
	if !ok {
		return
	}
	id, err := alertIDParam(r)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	var body resolveBody
	if derr := httpx.DecodeJSON(w, r, &body, maxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	if body.Resolution == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"缺少必填字段 resolution").
			WithFields(errs.FieldError{Field: "resolution", Message: "不能为空"}))
		return
	}
	// 长度与内容校验在用例层（ValidateResolution），这里只负责「必填」。
	if err := h.svc.Resolve(r.Context(), id, adminID, *body.Resolution); err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.NoContent(w)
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
// 解析失败一律 403——**不得回退到 0**：0 写进 `acknowledged_by` /
// `resolved_by` 就是「无人操作」，闭环留痕永久失效。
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

// alertIDParam 取路径里的 `{id}`（正整数）。
//
// 空值 / 非数字 / 0 一律 ErrAlertNotFound（404）：见文件头「{id} 的解析口径」。
func alertIDParam(r *http.Request) (uint64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, "id"))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, ErrAlertNotFound
	}
	return id, nil
}

// ── 错误映射 ──────────────────────────────────────────────────────

// writeProblem 把领域错误翻译成 problem+json。
func (h *Handler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrAlertNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "告警不存在"))
	case errors.Is(err, ErrAlertConflict):
		// detail 保留具体原因（当前状态 + 被拒绝的动作）：运营据此决定是刷新
		// 列表还是换一条处理，而不是拿到一句「冲突」去猜。
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict, conflictDetail(err)))
	default:
		// 其余（含仓储故障）由 errs.From 归一为 PLT_INTERNAL（500），
		// 内部原因只进服务端日志，不进响应体。
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// conflictDetail 提取 409 的具体原因。
//
// `fmt.Errorf("%w: 具体原因", ErrAlertConflict)` 的 Error() 形如
// `alerts: 告警当前状态不允许该操作: 告警 #7 当前状态为 resolved，无法确认`。
// 给客户端的 detail 只保留冒号后的部分（前缀是实现细节）。
func conflictDetail(err error) string {
	const marker = "alerts: 告警当前状态不允许该操作: "
	msg := err.Error()
	if i := strings.Index(msg, marker); i >= 0 {
		if rest := strings.TrimSpace(msg[i+len(marker):]); rest != "" {
			return rest
		}
	}
	return "告警当前状态不允许该操作"
}
