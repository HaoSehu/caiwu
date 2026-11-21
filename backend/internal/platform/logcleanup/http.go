package logcleanup

// 本文件是「运行日志清理」的管理端 HTTP 层（2 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET  /admin/log_cleanups     清理记录（分页）
//	POST /admin/log_cleanups     受理清理（202 + LogCleanup；超容量 409）
//
// 两条都挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims。缺 claims → 401；令牌端不是 admin → 403；
// 主体不是正整数 → 403（**不回退到 0**：0 会写进任务的 created_by_id，
// 而清理是破坏性操作，「谁发起的」必须可追溯）。
//
// 权限码（契约描述里的 `log.manage`）**未校验**：Go 侧没有权限码常量表，
// `authz.RequireScope` 至今零调用（全仓同款缺口，已记入 coordinatorTodo）。
//
// # 错误映射
//
//	ErrCapacityGuard   → 409（IDN_CONFLICT，detail 写明当前大小与阈值）
//	ErrTaskNotFound    → 404（PLT_NOT_FOUND）
//	参数/分页非法      → 422（errs 原样）
//	其余               → errs.From（PLT_INTERNAL 500）
//
// 409 用平台已登记的 `IDN_CONFLICT`（「当前状态不允许该操作」）而不是新码：
// errs 码表不在本批边界内，而该码的语义与状态码恰好是这里需要的。
// 与 schedule / database / alerts 三域同一口径。

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// maxBodyBytes 是本域请求体上限。
//
// 请求体只有 channel / before / dry_run 三个字段，1 KiB 都嫌多；
// 取 64 KiB 是给将来「多通道批量清理」留的余量，同时挡住超大 body。
const maxBodyBytes = 64 << 10

// Deps 是 HTTP 层的依赖。
type Deps struct {
	Service *Service
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是清理域的 2 个管理端端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "logcleanup: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"logcleanup: ClaimsFrom 不能为 nil（否则无法取当前管理员）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 2 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/log_cleanups", h.list)
	r.Post("/admin/log_cleanups", h.create)
}

// Routes 返回只含本域路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// ── 请求体 ────────────────────────────────────────────────────────

// createBody 是 `adminCreateLogCleanup` 的请求体。
//
// `Before` 用 `*time.Time`：契约 `required: [channel, before]`，缺字段与
// 「1970-01-01」在普通 time.Time 上无法区分。`DryRun` 用指针是为了识别
// 「显式传 false」与「没传」——没传时取契约默认值 true。
type createBody struct {
	Channel string     `json:"channel"`
	Before  *time.Time `json:"before"`
	DryRun  *bool      `json:"dry_run"`
}

// ── 端点 ──────────────────────────────────────────────────────────

// list 返回清理记录分页。
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	// 排序白名单为空：契约只声明了 page / page_size，排序固定 id DESC（见 SQL）。
	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	res, err := h.svc.List(r.Context(), page.Limit(), page.Offset())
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

// create 受理一次日志清理。
func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	adminID, ok := h.requireAdminID(w, r)
	if !ok {
		return
	}
	var body createBody
	if derr := httpx.DecodeJSON(w, r, &body, maxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	channel, cerr := ParseChannel(body.Channel)
	if cerr != nil {
		errs.WriteProblem(w, r, cerr)
		return
	}
	if body.Before == nil {
		errs.WriteProblem(w, r, errInvalid("before", "缺少必填字段 before"))
		return
	}
	// 契约默认 dry_run = true。缺省即预览——这是刻意的安全默认，
	// 见 model.go 文件头「为什么 dry_run 默认 true」。
	dryRun := true
	if body.DryRun != nil {
		dryRun = *body.DryRun
	}

	rec, err := h.svc.Create(r.Context(), CreateInput{
		Channel: channel,
		Before:  *body.Before,
		DryRun:  dryRun,
		Actor:   background.Actor{Type: background.ActorAdmin, ID: adminID},
	})
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	// 契约是 202：清理是异步操作，即使 dry_run 已在请求内完成计数，
	// 语义仍是「已受理」而不是「已创建资源」（没有 Location 可指向）。
	httpx.WriteJSON(w, http.StatusAccepted, rec.View())
}

// ── 身份 ──────────────────────────────────────────────────────────

// requireAdmin 校验当前请求来自管理端令牌（不需要主体 ID 的端点用）。
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	_, ok := h.requireAdminID(w, r)
	return ok
}

// requireAdminID 校验管理端令牌并返回管理员 ID。
//
// 解析失败一律 403——**不得回退到 0**：0 在任务表里是「系统主体」，
// 把匿名请求记成系统操作会让清理这种破坏性动作的追责断链。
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

// ── 错误映射 ──────────────────────────────────────────────────────

// writeProblem 把领域错误翻译成 problem+json。
func (h *Handler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrCapacityGuard):
		// detail 保留当前大小与阈值：运营据此决定是归档还是调阈值，
		// 而不是拿到一句「不允许」。
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict, conflictDetail(err)))
	case errors.Is(err, ErrTaskNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "清理任务不存在"))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// conflictDetail 提取 409 的具体原因。
//
// `fmt.Errorf("%w: 具体原因", ErrCapacityGuard)` 的 Error() 形如
// `logcleanup: 目标表超过容量阈值，请先归档: 通道 业务审计日志 当前约 …`。
// 给客户端的 detail 只保留冒号后的部分（前缀是实现细节）。
func conflictDetail(err error) string {
	const marker = "logcleanup: 目标表超过容量阈值，请先归档: "
	msg := err.Error()
	if i := strings.Index(msg, marker); i >= 0 {
		if rest := strings.TrimSpace(msg[i+len(marker):]); rest != "" {
			return rest
		}
	}
	return "目标表超过容量阈值，请先归档"
}
