package content

// 媒体库运维端点的 HTTP 层（2 条，均属管理端）。
//
// # 路由（相对 `/api/v1`）
//
//	GET  /admin/media/storage_drivers   存储驱动清单（含各驱动用量）
//	POST /admin/media/migrations        受理一次双向迁移（202 + MediaMigration）
//
// 两条都挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
// 与 `admin_extra.go` 的 `AdminExtraHandler` 分开：那个 handler 只有只读
// 能力且依赖全部是「读投影」；本文件需要后台任务能力（写 `platform_background_tasks`）
// 与用量聚合两个不同的依赖集合，混在一个 Deps 里会让「只想挂只读端点」的
// 场景被迫构造一张可写的任务表。
//
// # 身份边界
//
// 身份**只**来自 claims：缺 claims → 401；令牌端不是 admin → 403；
// 迁移端点的主体不是正整数 → 403（**不回退到 0**：0 会写进任务的
// created_by_id，而迁移是改写全库 media 行的动作，「谁发起的」必须可追溯）。
//
// # 错误映射
//
//	ErrMediaMigrationInProgress          → 409（IDN_CONFLICT）
//	background.ErrTaskNotFound           → 404（PLT_NOT_FOUND）
//	参数/驱动非法                        → 422（errs 原样）
//	其余                                 → errs.From（PLT_INTERNAL 500）
//
// 409 复用平台已登记的 `IDN_CONFLICT`（「当前状态不允许该操作」）而不是新码：
// errs 码表不在本批边界内，而该码的语义与状态码恰好是这里需要的。
// 与 logcleanup / database / alerts 三域同一口径。
//
// # 成功信封
//
// 驱动清单按 spec 的 `{data: [...]}` 形状（`adminListMediaStorageDrivers`
// 的 200 schema 只声明了 `data`，**不是**分页信封）；迁移按
// `httpx.Accepted`（202）返回 `MediaMigration` 本体——与 spec 的
// `$ref: MediaMigration` 一致（非 `{code,data}` 包裹）。

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// MediaOpsDeps 是本文件两条端点的依赖集合（全部必填，fail-closed）。
type MediaOpsDeps struct {
	// Storage 提供驱动清单与用量。
	Storage *MediaStorageService
	// Migrations 提供迁移受理。
	Migrations *MediaMigrationService
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// MediaOpsHandler 是媒体库运维端点（零值不可用）。
type MediaOpsHandler struct {
	storage    *MediaStorageService
	migrations *MediaMigrationService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewMediaOpsHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewMediaOpsHandler(deps MediaOpsDeps) (*MediaOpsHandler, error) {
	switch {
	case deps.Storage == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaOpsDeps.Storage 不能为 nil（存储驱动服务未注入）")
	case deps.Migrations == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaOpsDeps.Migrations 不能为 nil（迁移服务未注入）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaOpsDeps.ClaimsFrom 不能为 nil（否则无法取审计主体）")
	}
	return &MediaOpsHandler{
		storage:    deps.Storage,
		migrations: deps.Migrations,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountAdmin 注册两条管理端路由（装配层负责套 `requireAuth(admin)`）。
func (h *MediaOpsHandler) MountAdmin(r chi.Router) {
	r.Get("/admin/media/storage_drivers", h.handleListStorageDrivers)
	r.Post("/admin/media/migrations", h.handleCreateMigration)
}

// Routes 返回只含本组路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *MediaOpsHandler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// ── 端点 ────────────────────────────────────────────────────────────────

// handleListStorageDrivers 返回存储驱动清单。
//
// 不分页：驱动是静态闭集（4 个），分页只会给前端多一层无意义的处理。
func (h *MediaOpsHandler) handleListStorageDrivers(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeProblem(w, r, err)
		return
	}

	drivers, err := h.storage.Drivers(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	out := make([]mediaStorageDriverResponse, 0, len(drivers))
	for i := range drivers {
		out = append(out, newMediaStorageDriverResponse(&drivers[i]))
	}
	// 直接写切片：`httpx.WriteJSON` 会套成功信封，得到 spec 声明的
	// `{code, message, data: [...]}`（`data` 是顶层字段，不再多套一层）。
	// 与 `admin_extra.go` 的分类列表不同：那里 spec 的 `data` 是对象，
	// 这里 spec 的 `data` 就是数组本身。
	httpx.WriteJSON(w, http.StatusOK, out)
}

// handleCreateMigration 受理一次媒体迁移。
//
// 请求体 `dry_run` 缺省为 **true**（与契约 default 一致）：迁移会改写全库
// `content_media_files` 的 disk/path/url，缺省即预演是刻意的安全默认。
func (h *MediaOpsHandler) handleCreateMigration(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminActor(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	var req mediaMigrationRequest
	if derr := httpx.DecodeJSON(w, r, &req, maxMediaOpsBodyBytes); derr != nil {
		h.writeProblem(w, r, derr)
		return
	}

	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}

	migration, err := h.migrations.Start(r.Context(), MediaMigrationInput{
		FromDriver: MediaDisk(req.FromDriver),
		ToDriver:   MediaDisk(req.ToDriver),
		DryRun:     dryRun,
		ActorID:    adminID,
	})
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	httpx.Accepted(w, newMediaMigrationResponse(migration))
}

// ── 身份 ────────────────────────────────────────────────────────────────

// requireAdmin 校验当前请求来自管理端令牌（不需要主体 ID 的端点用）。
func (h *MediaOpsHandler) requireAdmin(ctx context.Context) error {
	_, err := h.adminActor(ctx)
	return err
}

// adminActor 校验管理端令牌并返回管理员 ID。
//
// 解析失败一律 403——**不得回退到 0**：0 在任务表里是「系统主体」，
// 把匿名请求记成系统操作会让迁移这种改写全库的动作追责断链。
func (h *MediaOpsHandler) adminActor(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return 0, terr
	}
	id, perr := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if perr != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID")
	}
	return id, nil
}

// ── 请求体 ──────────────────────────────────────────────────────────────

// maxMediaOpsBodyBytes 是本组请求体上限（两个字段，8 KiB 已很宽）。
const maxMediaOpsBodyBytes = 8 << 10

// mediaMigrationRequest 是 `adminCreateMediaMigration` 的请求体。
//
// `FromDriver` / `ToDriver` 是必填字符串（契约 `required`）；闭集校验在
// 服务层完成，本层只做 JSON 形状解析。`DryRun` 用指针区分「未提供」
// 与「显式 false」——前者取契约默认 true。
type mediaMigrationRequest struct {
	FromDriver string `json:"from_driver"`
	ToDriver   string `json:"to_driver"`
	DryRun     *bool  `json:"dry_run"`
}

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeProblem 把领域错误翻译成 problem+json。
func (h *MediaOpsHandler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrMediaMigrationInProgress):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"已有媒体迁移任务未完成，请等待其结束后再提交"))
	case errors.Is(err, background.ErrTaskNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "媒体迁移任务不存在"))
	case errors.Is(err, background.ErrNotPending), errors.Is(err, background.ErrNotRunning):
		// 状态机冲突（理论上已在服务层翻译成 409 或忽略）：兜底成 409
		// 而不是 500——它是「当前状态不允许」，不是服务故障。
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict, "媒体迁移任务状态已变化，请刷新后重试"))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// ── 响应 DTO ────────────────────────────────────────────────────────────

// mediaStorageDriverResponse 是 spec 的 `MediaStorageDriver` 形状。
//
// 不输出 `configured`：Go 侧没有驱动配置真源（见 media_storage.go 文件头），
// 契约该字段可选，省略比编造安全。
type mediaStorageDriverResponse struct {
	Code       string `json:"code"`
	Name       string `json:"name"`
	Active     bool   `json:"active"`
	FileCount  int64  `json:"file_count"`
	TotalBytes int64  `json:"total_bytes"`
}

// newMediaStorageDriverResponse 映射一条驱动。
func newMediaStorageDriverResponse(d *MediaStorageDriver) mediaStorageDriverResponse {
	return mediaStorageDriverResponse{
		Code:       string(d.Code),
		Name:       d.Name,
		Active:     d.Active,
		FileCount:  d.FileCount,
		TotalBytes: d.TotalBytes,
	}
}

// mediaMigrationResponse 是 spec 的 `MediaMigration`（`BackgroundTask` 扩展）。
//
// 字段与 `background.TaskView` 逐字对齐（id/kind/status/progress_percent/
// error/created_at/finished_at），再追加 4 个迁移字段。
// 可空字段**不带 omitempty**：客户端拿到的永远是显式 `null`，
// 避免「还没结果」与「字段不存在」在解析层混为一谈。
type mediaMigrationResponse struct {
	ID              string  `json:"id"`
	Kind            string  `json:"kind"`
	Status          string  `json:"status"`
	ProgressPercent uint8   `json:"progress_percent"`
	Error           *string `json:"error"`
	CreatedAt       string  `json:"created_at"`
	FinishedAt      *string `json:"finished_at"`

	FromDriver    string `json:"from_driver"`
	ToDriver      string `json:"to_driver"`
	DryRun        bool   `json:"dry_run"`
	MigratedFiles int64  `json:"migrated_files"`
	FailedFiles   int64  `json:"failed_files"`
}

// newMediaMigrationResponse 映射一次迁移任务。
//
// `created_at` 用 `formatTime` 而不是 `formatTimestamp`：任务表该列
// NOT NULL DEFAULT CURRENT_TIMESTAMP(3)，零值只可能来自适配器扫描失败，
// 而契约把它列为必填——输出 RFC 3339（零值即 "0001-01-01T00:00:00Z"，
// 虽然难看但仍是合法时间，前端不会因此崩在解析上）。
func newMediaMigrationResponse(m *MediaMigration) mediaMigrationResponse {
	var errText *string
	if m.Error != "" {
		s := m.Error
		errText = &s
	}
	return mediaMigrationResponse{
		ID:              formatID(m.ID),
		Kind:            string(background.KindMediaMigration),
		Status:          string(m.Status),
		ProgressPercent: m.ProgressPercent,
		Error:           errText,
		CreatedAt:       formatTime(m.CreatedAt),
		FinishedAt:      formatOptTime(m.FinishedAt),
		FromDriver:      string(m.FromDriver),
		ToDriver:        string(m.ToDriver),
		DryRun:          m.DryRun,
		MigratedFiles:   m.MigratedFiles,
		FailedFiles:     m.FailedFiles,
	}
}
