package menuprofiles

// 本文件是「管理端按分群更新菜单模板」的 HTTP 层（1 个端点）。
//
// # 路由（相对 /api/v1）
//
//	PUT /admin/serviceconsole/menu_profiles    更新菜单模板（adminUpdateMenuProfiles）
//
// 挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403。
// 本层不解析主体 ID：菜单模板是配置而不是资金/审计动作，没有「谁改的」
// 落库列（表结构里也没有 updated_by）。将来若要审计，应写
// `platform_activity_logs`，那时再取 ID。
//
// 权限码（旧库 `PRODUCT_MANAGE`）**未校验**：Go 侧没有权限码常量表，
// `authz.RequireScope` 至今零调用（全仓同款缺口，已记入 coordinatorTodo）。
//
// # 响应形状
//
// 契约声明 200 的 body 是 `MenuProfile`（**不带信封**），但全仓成功出口
// `httpx.WriteJSON` 恒加 `{code,message,data}`（ADR-014 §4.1）。与
// settings / permissions / dashboard 同款：沿用信封，差异记入 coordinatorTodo。
//
// # 错误映射
//
//	body 非法 / 未知字段   → 422（httpx.DecodeJSON 原样）
//	空分群 / 空菜单        → 422（本层）
//	分群不在闭集 / 菜单键非法 / 动作键未登记 → 422（桥接的 serviceconsole 域）
//	其余                   → errs.From（PLT_INTERNAL 500）
//
// 本端点**没有** 404 / 409：分群来自 body 而不是路径，未知分群是参数非法；
// 「还没有模板」是正常状态（首次配置），不是资源缺失。

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// maxBodyBytes 是本域请求体上限。
//
// 请求体只有 customer_type + menu_keys 两个字段，域层已限制键数与单项长度
// （64 个键 × 64 字符）；64 KiB 留足余量，同时挡住超大 body。
const maxBodyBytes = 64 << 10

// Deps 是 HTTP 层的依赖。
type Deps struct {
	Service *Service
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是菜单模板更新端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "menuprofiles: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"menuprofiles: ClaimsFrom 不能为 nil（否则会员端令牌也能改菜单模板）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 1 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Put("/admin/serviceconsole/menu_profiles", h.save)
}

// Routes 返回只含本域路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// saveRequest 是 `adminUpdateMenuProfiles` 的请求体。
//
// 契约的 required 是 [customer_type, menu_keys]，两个字段都必须出现；
// 但「出现但为空」由服务层的形状校验拒绝（422），不在这里用指针区分
// 「缺失」与「空值」——两种情况对调用方的处置完全相同。
type saveRequest struct {
	CustomerType string   `json:"customer_type"`
	MenuKeys     []string `json:"menu_keys"`
}

// save 更新某分群的菜单模板。
func (h *Handler) save(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	var body saveRequest
	if err := httpx.DecodeJSON(w, r, &body, maxBodyBytes); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	profile, err := h.svc.Save(r.Context(), SaveInput{
		CustomerType: body.CustomerType,
		MenuKeys:     body.MenuKeys,
	})
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newProfileDTO(profile))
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

// profileDTO 是契约 `MenuProfile` 的对外形状。
//
// 与 `internal/serviceconsole/http.go` 的 `menuProfileDTO` 逐字段一致：
// 同一张表的两个写端点若输出不同形状，前端必须为同一资源写两套类型。
// 字段变更时两处**必须同批**改。
type profileDTO struct {
	ID              string    `json:"id"`
	CustomerType    string    `json:"customer_type"`
	MenuKeys        []string  `json:"menu_keys"`
	ActionWhitelist *[]string `json:"action_whitelist"`
	Version         uint32    `json:"version"`
	CreatedAt       string    `json:"created_at"`
	UpdatedAt       string    `json:"updated_at"`
}

// newProfileDTO 映射一条菜单模板。
//
//   - ID 对外是十进制字符串（避免 JS 精度问题）；
//   - menu_keys 恒为数组（空结果序列化成 `[]` 而不是 null）；
//   - action_whitelist 的 nil 与 [] 语义不同，必须原样保留：
//     null = 不额外限制，[] = 禁止全部动作。
func newProfileDTO(p *Profile) profileDTO {
	if p == nil {
		return profileDTO{MenuKeys: []string{}}
	}
	return profileDTO{
		ID:              formatID(p.ID),
		CustomerType:    p.CustomerType,
		MenuKeys:        nonNilStrings(p.MenuKeys),
		ActionWhitelist: cloneWhitelist(p.ActionWhitelist),
		Version:         p.Version,
		CreatedAt:       formatTime(p.CreatedAt),
		UpdatedAt:       formatTime(p.UpdatedAt),
	}
}
