package dashboard

// 本文件是「管理端仪表盘摘要」的 HTTP 层（1 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET /admin/dashboard/summary    仪表盘摘要
//
// 挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403。
// 这里**不**解析主体 ID：摘要不写库、不留痕，没有「谁看的」这个需求。
// 但仍必须验令牌端——装配层漏套中间件时，会员端令牌不能因为
// 「这个端点只读」就混进来（摘要里含当日收入与待退款账单数，属经营数据）。
//
// 权限码 `dashboard.view` **未校验**：Go 侧没有权限码常量表，
// `authz.RequireScope` 至今零调用（全仓同款缺口，已记入 coordinatorTodo）。
//
// # 响应形状
//
// 契约声明 `data` 直接是 `DashboardSummary`（**不带信封**），
// 但全仓成功出口 `httpx.WriteJSON` 恒加 `{code,message,data}`。
// 与 settings / permissions 两域同款：沿用信封，差异记入 coordinatorTodo。
//
// # 错误映射
//
//	其余（含仓储故障）→ errs.From（PLT_INTERNAL 500）
//
// 本域没有 404 / 409：端点不接收资源标识，也没有状态机。

import (
	"context"
	"net/http"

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

// Handler 是仪表盘摘要端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "dashboard: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"dashboard: ClaimsFrom 不能为 nil（否则会员端令牌也能读经营数据）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 1 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/dashboard/summary", h.summary)
}

// Routes 返回只含本域路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// summary 返回仪表盘摘要。
func (h *Handler) summary(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	sum, err := h.svc.Summary(r.Context())
	if err != nil {
		// 全部计数器失败 / 仓储不可用 → 500。内部原因只进日志。
		errs.WriteProblem(w, r, errs.From(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, sum.View())
}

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
