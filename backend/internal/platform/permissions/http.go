package permissions

// 本文件是「管理端权限目录」的 HTTP 层（1 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET /admin/permissions    权限目录（按业务分组）
//
// 挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 为什么没有 Service / Repository
//
// 目录是**代码常量**（见 model.go 文件头）：没有存储、没有筛选、没有分页
// （契约里也没有 —— 80 条权限码一次返回，前端按分组渲染）。
// 为它造一个只做转发的 Service 与一个永远返回同一份数据的 Repository，
// 只会让「谁是目录真源」这个问题多出三层间接。
//
// 因此本 handler 只做三件事：验身份、取目录、按信封写响应。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403。
// 权限目录本身不是秘密（它决定前端显示哪些入口），但它是**管理端内部信息**：
// 泄露它可以让人知道系统有哪些高危能力、哪些接口存在。因此不开放给会员端。
//
// 这里**不**校验 `permission.list`：目录是「查看自己有哪些权限」的前提，
// 若要求先持有 `permission.list` 才能读目录，新建的最小权限角色会陷入
// 死循环（不知道有哪些码 → 无法授予 → 永远看不到目录）。旧系统同样
// 只要登录即可读（前端角色页依赖它）。这是**有意的**放宽，不是遗漏。
//
// # 响应形状
//
// 契约声明 `data` 是 `PermissionGroup[]`（**不带信封**），但全仓成功出口
// `httpx.WriteJSON` 恒加 `{code,message,data}`（ADR-014 §4.1）。
// 与 settings 域同款处理：沿用信封，差异记入 coordinatorTodo。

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
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是权限目录端点。
//
// 不持有 Service：目录是静态常量，见文件头。
type Handler struct {
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；ClaimsFrom 为 nil 即拒绝（fail-closed）。
//
// 只有这一个依赖，但它**不能**有默认值：没有 claims 读取器就只能信任
// 中间件，而「装配层漏套中间件」正是本项目反复出现的缺口（各域 handler
// 都自行再验一次令牌端）。
func NewHandler(deps Deps) (*Handler, error) {
	if deps.ClaimsFrom == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"permissions: ClaimsFrom 不能为 nil（否则无法确认调用者是管理员）")
	}
	return &Handler{claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 1 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/permissions", h.list)
}

// Routes 返回只含本域路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// list 返回按固定顺序排列的权限目录。
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, Groups())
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
