package settings

// 本文件是设置域的管理端 HTTP 层（3 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET /admin/settings                         分组读取（group 必填）
//	PUT /admin/settings                         按分组批量更新
//	PUT /admin/settings/{group}/secrets/{key}   写入敏感项（204）
//
// 三条都挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims（注入的 ClaimsFrom）。缺 claims → 401；
// 令牌端不是 admin → 403；主体不是正整数 → 403（**不回退到 0**：
// 0 在审计里代表 system，等于把匿名操作记成系统操作）。
//
// 权限码（契约里提到的 `settings.view` / `settings.secret_reveal`）
// **未校验**：Go 侧没有权限码常量表，`authz.RequireScope` 至今零调用。
// 前端已按权限码隐藏入口（`AdminPermissions.SETTINGS_VIEW` 等），
// 服务端这层的缺口是已知的（与 archive / database 两域同款），
// 已记入 coordinatorTodo——补它需要先把旧库的角色词表迁进 Go。
//
// # 响应形状
//
// 契约里这三个端点的 schema 都**不带信封**（`SettingGroup` 直接是 `data` 的
// 值 / 204 无 body），而全仓的成功出口只有 `httpx.WriteJSON`（它会信封）。
// 这里选择**沿用信封**：
//
//   - 与 ADR-014 §4.1「所有 2xx 都有 code/message/data」和另一端 300+ 个
//     端点的实际行为一致；
//   - 前端 `normalizeSettings` 已同时接受「数组」与「{list:[...]}」两种形态
//     （见 frontend-admin-v4/src/pages/settings/index.vue），信封的 data
//     恰好是后者；
//   - 手工拼一个不信封的 JSON 会绕开唯一成功出口，违反 API 契约规则。
//
// 这是**契约与实现的已知差异**，已记入 coordinatorTodo：应在 openapi.yaml
// 把这三个端点改为 `allOf: [PagedEnvelope...]` 的写法（或新增
// `SingleEnvelope`），而不是让实现去适配一个与全仓不一致的形状。
//
// # 错误映射
//
//	ErrGroupNotFound      → 404（PLT_NOT_FOUND）
//	ErrSecretKeyNotFound  → 404（PLT_NOT_FOUND）
//	ErrGroupReadOnly      → 409（IDN_CONFLICT，「当前状态不允许该操作」）
//	*errs.Error            → 原样（401 / 403 / 422 / 500）
//	其余                   → errs.From（PLT_INTERNAL 500）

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

// maxBodyBytes 是本域请求体上限。
//
// 一组设置最多几十个键，单个值上限 16 KiB（MaxValueLen）；取 1 MiB 留足
// 余量，同时挡住「用超大 body 把进程内存吃掉」的请求。
const maxBodyBytes = 1 << 20

// Deps 是 HTTP 层的依赖。
type Deps struct {
	Service    *Service
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是设置域的 3 个管理端端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "settings: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"settings: ClaimsFrom 不能为 nil（否则无法取当前管理员）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 3 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/settings", h.list)
	r.Put("/admin/settings", h.update)
	r.Put("/admin/settings/{group}/secrets/{key}", h.updateSecret)
}

// ── 请求体 ────────────────────────────────────────────────────────

// updateRequest 是 `adminUpdateSettings` 的请求体。
//
// 契约要求 `group` 与 `values` 都必填。`values` 用 `map[string]any`：
// 值可以是字符串、布尔或数字（统一由 NormalizeValue 归一），
// 但**不接受**嵌套结构（那会破坏 `item_value` 的标量约束）。
type updateRequest struct {
	Group  string         `json:"group"`
	Values map[string]any `json:"values"`
}

// secretRequest 是 `adminUpdateSettingSecret` 的请求体。
type secretRequest struct {
	Value string `json:"value"`
}

// ── 端点 ──────────────────────────────────────────────────────────

// list 返回一个设置分组。
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	group := strings.TrimSpace(r.URL.Query().Get("group"))
	if group == "" {
		// 契约把 group 声明为可选，但本实现不支持全表导出（见 List 的注释）。
		// 缺参不是「空结果」，必须让调用方知道要指定分组。
		errs.WriteProblem(w, r, errInvalid("group", "必须指定 group 查询参数"))
		return
	}
	view, err := h.svc.List(r.Context(), group)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

// update 按分组批量保存设置。
func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	claims, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	actorID, err := adminID(claims)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body updateRequest
	if derr := httpx.DecodeJSON(w, r, &body, maxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	if body.Values == nil {
		errs.WriteProblem(w, r, errInvalid("values", "values 不能为空"))
		return
	}

	view, uerr := h.svc.Update(r.Context(), UpdateInput{
		Group:   body.Group,
		Values:  body.Values,
		ActorID: actorID,
	})
	if uerr != nil {
		h.writeProblem(w, r, uerr)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

// updateSecret 加密写入一个敏感项。
func (h *Handler) updateSecret(w http.ResponseWriter, r *http.Request) {
	claims, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	actorID, err := adminID(claims)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body secretRequest
	if derr := httpx.DecodeJSON(w, r, &body, maxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	serr := h.svc.UpdateSecret(r.Context(), SecretInput{
		Group:   chi.URLParam(r, "group"),
		Key:     chi.URLParam(r, "key"),
		Value:   body.Value,
		ActorID: actorID,
	})
	if serr != nil {
		h.writeProblem(w, r, serr)
		return
	}
	// 契约为 204：写入后不返回任何内容（明文与密文都不回显）。
	httpx.NoContent(w)
}

// ── 身份 ──────────────────────────────────────────────────────────

// requireAdmin 取出并校验管理端身份。
//
// 返回 false 时已写出错误响应，调用方直接 return。
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) (*authz.Claims, bool) {
	c, ok := h.claimsFrom(r.Context())
	if !ok || c == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息"))
		return nil, false
	}
	if err := authz.RequireType(c, authz.TypAdmin); err != nil {
		errs.WriteProblem(w, r, err)
		return nil, false
	}
	return c, true
}

// adminID 把 claims.subject 解析成管理员 ID。
//
// 解析失败一律 403（**不回退到 0**）：0 在审计里代表 system 主体，
// 把解析不了的令牌记成系统操作会让追责断链。
func adminID(c *authz.Claims) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员标识")
	}
	return id, nil
}

// ── 错误出口 ──────────────────────────────────────────────────────

// writeProblem 把域错误翻译成 problem+json。
func (h *Handler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrGroupNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "设置分组不存在"))
	case errors.Is(err, ErrSecretKeyNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "敏感配置不存在"))
	case errors.Is(err, ErrGroupReadOnly):
		// 409 用平台已登记的 IDN_CONFLICT（「当前状态不允许该操作」）：
		// errs 码表不在本批边界内，而该码的语义与状态码恰好是这里需要的。
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"该设置分组由插件托管，管理端不可写").WithCause(err))
	default:
		// 仓储故障 → PLT_INTERNAL（detail 会被 WriteProblem 清空，原文只进日志）。
		errs.WriteProblem(w, r, err)
	}
}
