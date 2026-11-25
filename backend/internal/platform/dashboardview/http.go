package dashboardview

// 本文件是「管理端看板」的 HTTP 层（2 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET /admin/dashboard/stats             业务指标
//	GET /admin/dashboard/monthly_revenue   本月收入结构
//
// 挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403。
// 两个端点都含经营数据（营业额、用户数、待办），会员端令牌不得进入，
// 因此即使只读也必须验令牌端。
//
// # 权限码
//
// 与 `/admin/dashboard/summary` 一致使用 `dashboard.view`（登记在
// `cmd/api/admin_permissions.go`）。权限码校验由装配层的中间件统一执行，
// handler 只负责令牌端校验。
//
// # 响应形状
//
// 契约声明 `data` 直接是 payload，全仓成功出口 `httpx.WriteJSON` 恒加
// `{code,message,data}` 信封——与其余域保持同一出口，不在本域特例。
//
// # 错误映射
//
// 仓储故障 → errs.From（PLT_INTERNAL 500）。本域没有 404 / 409：
// 端点不接收资源标识，也没有状态机。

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

// Handler 是看板端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "dashboardview: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"dashboardview: ClaimsFrom 不能为 nil（否则会员端令牌也能读经营数据）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 2 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/dashboard/stats", h.stats)
	r.Get("/admin/dashboard/monthly_revenue", h.monthlyRevenue)
}

// Routes 返回只含本域路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// stats 返回业务指标。
func (h *Handler) stats(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	got, err := h.svc.Stats(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, errs.From(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, got.View())
}

// monthlyRevenue 返回本月收入结构。
func (h *Handler) monthlyRevenue(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	got, err := h.svc.MonthlyRevenue(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, errs.From(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, got.View())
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
