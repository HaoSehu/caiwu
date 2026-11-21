package database

// 本文件是 database 域的管理端 HTTP 层（7 个端点）。
//
// # 路由（相对 /api/v1）
//
//	GET  /admin/database/status                         状态
//	POST /admin/database/optimizations                  受理表优化（202）
//	GET  /admin/database/backups                        备份列表（分页）
//	POST /admin/database/backups                        受理全量备份（202）
//	POST /admin/database/backups/{id}/verify            校验备份完整性
//	POST /admin/database/backups/{id}/restore_drill     受理恢复演练（202）
//	GET  /admin/database/backups/{id}/download          下载地址
//
// 全部挂在管理端组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// # 身份边界
//
// 身份**只**来自 claims（注入的 ClaimsFrom）。缺 claims → 401；
// 令牌端不是 admin → 403；主体不是正整数 → 403（**不回退到 0**：
// 0 在后台任务里会被当成「系统主体」，等于把匿名请求提权）。
//
// 权限码（契约里的 `database.manage` 之类）**未校验**：Go 侧没有权限码
// 常量表，`authz.RequireScope` 至今零调用；拿字符串去校验只会让所有管理员
// 令牌都 403（scopes 来自 identity_roles.permissions，词表由旧系统定义）。
// 这是已知缺口，已写入回执的 coordinatorTodo。
//
// # 错误映射
//
//	ErrBackupNotFound      → 404
//	ErrConflict            → 409
//	ErrDownloadUnavailable → 500（装配缺口，detail 明说未装配）
//	其余（errs）           → 原样（422 / 401 / 403 / 500）
//
// 409 用平台已登记的 `IDN_CONFLICT`（「当前状态不允许该操作」）而不是新码：
// `errs` 码表不在本批边界内，而该码的语义与状态码恰好是这里需要的。

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/idempotency"
)

// maxBodyBytes 是本域请求体上限。
//
// 优化请求最多 500 张表，每张 64 字节 → 32 KiB；1 MiB 是给未来字段留的余量，
// 同时防止一个超大 body 把进程内存吃掉。
const maxBodyBytes = 1 << 20

// defaultPageSize 是备份列表的默认页大小（与契约 PageSize 的 default 一致）。
const defaultPageSize = 20

// Deps 是 HTTP 层的依赖。
type Deps struct {
	Service *Service
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 database 域的 7 个管理端端点。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "database: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"database: ClaimsFrom 不能为 nil（否则无法取当前管理员）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 7 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/database/status", h.handleStatus)
	r.Post("/admin/database/optimizations", h.handleCreateOptimization)
	r.Get("/admin/database/backups", h.handleListBackups)
	r.Post("/admin/database/backups", h.handleCreateBackup)
	r.Post("/admin/database/backups/{id}/verify", h.handleVerifyBackup)
	r.Post("/admin/database/backups/{id}/restore_drill", h.handleRestoreDrill)
	r.Get("/admin/database/backups/{id}/download", h.handleDownloadBackup)
}

// Routes 返回只含本域路由的子路由器（测试用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// ─────────────────────────────────────────────────────────────
// 状态
// ─────────────────────────────────────────────────────────────

// handleStatus 处理 GET /admin/database/status。
func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if _, err := h.adminID(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	status, err := h.svc.Status(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newStatusView(status))
}

// statusView 是 `DatabaseStatus` 的对外形状。
type statusView struct {
	SchemaVersion string            `json:"schema_version"`
	Engine        string            `json:"engine,omitempty"`
	SizeBytes     uint64            `json:"size_bytes"`
	Tables        []statusTableView `json:"tables"`
	Backups       backupSummaryView `json:"backups"`
}

// statusTableView 是 `DatabaseStatus.tables[]` 的元素。
type statusTableView struct {
	Name       string `json:"name"`
	Rows       uint64 `json:"rows"`
	DataBytes  uint64 `json:"data_bytes"`
	IndexBytes uint64 `json:"index_bytes"`
}

// backupSummaryView 是 `DatabaseStatus.backups`。
type backupSummaryView struct {
	LastCompletedAt    *time.Time `json:"last_completed_at"`
	LastVerifiedAt     *time.Time `json:"last_verified_at"`
	LastRestoreDrillAt *time.Time `json:"last_restore_drill_at"`
	RetentionDays      *int64     `json:"retention_days,omitempty"`
}

// newStatusView 映射状态 DTO。
//
// `last_*` 三个字段用指针且**不带 omitempty**：契约把它们声明为可空时间，
// 客户端据此区分「从未备份过」（null）与「有值」——省略字段会让按字段存在性
// 判断的前端把「null」与「老版本后端」混淆。
func newStatusView(s *ServerStatus) statusView {
	tables := make([]statusTableView, 0, len(s.Tables))
	for _, t := range s.Tables {
		tables = append(tables, statusTableView{
			Name:       t.Name,
			Rows:       t.Rows,
			DataBytes:  t.DataBytes,
			IndexBytes: t.IndexBytes,
		})
	}
	return statusView{
		SchemaVersion: s.SchemaVersion,
		Engine:        s.Engine,
		SizeBytes:     s.SizeBytes,
		Tables:        tables,
		Backups: backupSummaryView{
			LastCompletedAt:    s.Backups.LastCompletedAt,
			LastVerifiedAt:     s.Backups.LastVerifiedAt,
			LastRestoreDrillAt: s.Backups.LastRestoreDrillAt,
			RetentionDays:      s.Backups.RetentionDays,
		},
	}
}

// ─────────────────────────────────────────────────────────────
// 优化
// ─────────────────────────────────────────────────────────────

// optimizeRequest 是 `adminCreateDatabaseOptimization` 的请求体。
type optimizeRequest struct {
	Tables []string `json:"tables"`
}

// handleCreateOptimization 处理 POST /admin/database/optimizations。
func (h *Handler) handleCreateOptimization(w http.ResponseWriter, r *http.Request) {
	actor, err := h.actor(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req, err := decodeBody[optimizeRequest](w, r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	task, err := h.svc.CreateOptimization(r.Context(), CreateOptimizationInput{
		Tables: req.Tables,
		Actor:  actor,
	})
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.Accepted(w, task.View())
}

// ─────────────────────────────────────────────────────────────
// 备份列表 / 创建
// ─────────────────────────────────────────────────────────────

// backupView 是 `DatabaseBackup` 的对外形状。
//
// 可空字段（filename / size_bytes / sha256 / verified_at / last_restore_drill_* /
// error）都用指针且**不带 omitempty**：契约声明的是 `type: ['x','null']`，
// 显式 null 与「字段缺失」对客户端是两种语义（后者会被当成老版本后端）。
type backupView struct {
	ID                 string     `json:"id"`
	Status             string     `json:"status"`
	Filename           *string    `json:"filename"`
	SizeBytes          *int64     `json:"size_bytes"`
	SHA256             *string    `json:"sha256"`
	VerifiedAt         *time.Time `json:"verified_at"`
	LastRestoreDrillAt *time.Time `json:"last_restore_drill_at"`
	LastRestoreDrillOK *bool      `json:"last_restore_drill_ok"`
	Error              *string    `json:"error"`
	CreatedAt          time.Time  `json:"created_at"`
}

// newBackupView 映射备份 DTO。
func newBackupView(rec *BackupRecord) backupView {
	view := backupView{
		ID:                 strconv.FormatUint(rec.ID, 10),
		Status:             string(rec.Status),
		SizeBytes:          rec.SizeBytes,
		VerifiedAt:         rec.VerifiedAt,
		LastRestoreDrillAt: rec.LastRestoreDrillAt,
		LastRestoreDrillOK: rec.LastRestoreDrillOK,
		CreatedAt:          rec.CreatedAt.UTC(),
	}
	if v := strings.TrimSpace(rec.Filename); v != "" {
		view.Filename = &v
	}
	if v := strings.TrimSpace(rec.SHA256); v != "" {
		view.SHA256 = &v
	}
	if v := strings.TrimSpace(rec.Error); v != "" {
		view.Error = &v
	}
	return view
}

// handleListBackups 处理 GET /admin/database/backups。
func (h *Handler) handleListBackups(w http.ResponseWriter, r *http.Request) {
	if _, err := h.adminID(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, defaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 偏移溢出：page 由调用方给出且可能很大。`(page-1)*page_size` 溢出后
	// 变负数，SQL 收到负 OFFET 会报语法错（表现为 500），而根因是入参。
	// 先判再乘，与 background.ListByCreator 同一口径。
	if page.Page-1 > int(^uint(0)>>1)/page.PageSize {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "page 过大").
			WithFields(errs.FieldError{Field: "page", Message: "超出允许范围"}))
		return
	}
	// int32 范围已在上面按 `page.Page-1 > MaxInt/page.PageSize` 判过，
	// 这里再按 int32 的上界夹一次：sqlc 生成的 LIMIT/OFFSET 参数是 int32，
	// 直接转换会触发 gosec G115（整数溢出），而溢出后的偏移会静默查错页。
	offset := page.Offset()
	if page.PageSize > math.MaxInt32 || offset > math.MaxInt32 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "page 过大").
			WithFields(errs.FieldError{Field: "page", Message: "超出允许范围"}))
		return
	}
	limit := int32(page.PageSize) // #nosec G115 -- 上一行已判 <= MaxInt32
	offset32 := int32(offset)     // #nosec G115 -- 上一行已判 <= MaxInt32
	records, total, err := h.svc.ListBackups(r.Context(),
		r.URL.Query().Get("status"), limit, offset32)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	views := make([]backupView, 0, len(records))
	for i := range records {
		views = append(views, newBackupView(&records[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, int(total), views, r))
}

// createBackupRequest 是 `adminCreateDatabaseBackup` 的请求体。
//
// 契约声明 `required: false`（整个 body 可省略），因此这里所有字段都可缺省；
// `compression` 缺省为 gzip（见 normalizeCompression）。
type createBackupRequest struct {
	Compression string `json:"compression"`
}

// handleCreateBackup 处理 POST /admin/database/backups。
func (h *Handler) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	actor, err := h.actor(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req, err := decodeOptionalBody[createBackupRequest](w, r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	task, err := h.svc.CreateBackup(r.Context(), CreateBackupInput{
		Compression: req.Compression,
		Actor:       actor,
	})
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	// 契约要求 202，返回的是 `DatabaseBackup` 形状——不是 BackgroundTask。
	// 原因：备份任务有文件名/大小/校验和等备份专有字段，用 BackgroundTask
	// 会把这些信息全丢掉。任务 ID 就是备份 ID（同一张表）。
	rec := NewBackupRecord(task)
	if rec == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "database: 备份记录映射失败"))
		return
	}
	httpx.Accepted(w, newBackupView(rec))
}

// ─────────────────────────────────────────────────────────────
// 校验
// ─────────────────────────────────────────────────────────────

// verifyView 是 `RestoreCheckResult` 的对外形状。
//
// `checksum` / `expected_checksum` 用指针不带 omitempty（契约可空）；
// `tables` / `errors` 带 omitempty（契约里是可选数组，且校验端点不产出 tables）。
// **OK=false 时 errors 必须非空**——由服务层保证（见 VerifyBackup）。
type verifyView struct {
	OK               bool              `json:"ok"`
	CheckedAt        time.Time         `json:"checked_at"`
	Checksum         *string           `json:"checksum"`
	ExpectedChecksum *string           `json:"expected_checksum"`
	Tables           []verifyTableView `json:"tables,omitempty"`
	Errors           []string          `json:"errors,omitempty"`
}

// verifyTableView 是 `RestoreCheckResult.tables[]` 的元素。
type verifyTableView struct {
	Name         string `json:"name"`
	ExpectedRows int64  `json:"expected_rows,omitempty"`
	ActualRows   int64  `json:"actual_rows,omitempty"`
	OK           bool   `json:"ok"`
}

// handleVerifyBackup 处理 POST /admin/database/backups/{id}/verify。
func (h *Handler) handleVerifyBackup(w http.ResponseWriter, r *http.Request) {
	if _, err := h.adminID(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	res, err := h.svc.VerifyBackup(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	view := verifyView{
		OK:               res.OK,
		CheckedAt:        res.CheckedAt,
		Checksum:         res.Checksum,
		ExpectedChecksum: res.ExpectedChecksum,
		Errors:           res.Errors,
	}
	if len(res.Tables) > 0 {
		tables := make([]verifyTableView, 0, len(res.Tables))
		for _, t := range res.Tables {
			tables = append(tables, verifyTableView{
				Name:         t.Name,
				ExpectedRows: t.ExpectedRows,
				ActualRows:   t.ActualRows,
				OK:           t.OK,
			})
		}
		view.Tables = tables
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

// ─────────────────────────────────────────────────────────────
// 恢复演练
// ─────────────────────────────────────────────────────────────

// restoreDrillRequest 是 `adminRestoreDrillDatabaseBackup` 的请求体。
type restoreDrillRequest struct {
	Tables     []string `json:"tables"`
	KeepTempDB bool     `json:"keep_temp_db"`
}

// handleRestoreDrill 处理 POST /admin/database/backups/{id}/restore_drill。
func (h *Handler) handleRestoreDrill(w http.ResponseWriter, r *http.Request) {
	actor, err := h.actor(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if derr := requireIdempotencyKey(key); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	req, err := decodeBody[restoreDrillRequest](w, r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	task, err := h.svc.CreateRestoreDrill(r.Context(), &RestoreDrillInput{
		BackupID:       id,
		Tables:         req.Tables,
		KeepTempDB:     req.KeepTempDB,
		IdempotencyKey: key,
		Actor:          actor,
	})
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.Accepted(w, task.View())
}

// ─────────────────────────────────────────────────────────────
// 下载
// ─────────────────────────────────────────────────────────────

// downloadView 是 `adminDownloadDatabaseBackup` 的响应体。
type downloadView struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// handleDownloadBackup 处理 GET /admin/database/backups/{id}/download。
func (h *Handler) handleDownloadBackup(w http.ResponseWriter, r *http.Request) {
	if _, err := h.adminID(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	ticket, err := h.svc.DownloadBackup(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, downloadView{URL: ticket.URL, ExpiresAt: ticket.ExpiresAt})
}

// ─────────────────────────────────────────────────────────────
// 身份与参数
// ─────────────────────────────────────────────────────────────

// requireIdempotencyKey 校验幂等键。
//
// 复用 `platform/idempotency.ValidateKey`（`^[A-Za-z0-9_-]{16,128}$`），
// 而不是在本包再写一份正则：两处正则一旦漂移，同一条键会在「演练」通过、
// 在「资金类」被拒，而这种差异只有在生产上才会被发现。
func requireIdempotencyKey(key string) error {
	return idempotency.ValidateKey(key)
}

// adminID 返回当前管理员 ID。
//
// 先校验令牌端（防装配层漏套中间件时 client 令牌混入），再解析 subject。
// 解析失败一律 403——**不得回退到 0**：0 在后台任务里是「系统主体」。
func (h *Handler) adminID(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	if err := authz.RequireType(c, authz.TypAdmin); err != nil {
		return 0, err
	}
	id, perr := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if perr != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID")
	}
	return id, nil
}

// actor 构造后台任务发起方。
func (h *Handler) actor(ctx context.Context) (background.Actor, error) {
	id, err := h.adminID(ctx)
	if err != nil {
		return background.Actor{}, err
	}
	return background.Actor{Type: background.ActorAdmin, ID: id}, nil
}

// pathID 解析路径里的 `{id}`（正整数）。
//
// 非法 ID 返回 404 而不是 422：路径参数是资源标识，格式错与不存在在
// 「取不到这个资源」这一点上对外同形。与 `finance.positiveUint64`
// （422）的口径不同，因为这里没有任何需要用户「改参数」的语义。
func pathID(r *http.Request) (uint64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, "id"))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, ErrBackupNotFound
	}
	return id, nil
}

// decodeBody 解码**必填**请求体。
func decodeBody[T any](w http.ResponseWriter, r *http.Request) (*T, error) {
	var dst T
	if err := httpx.DecodeJSON(w, r, &dst, maxBodyBytes); err != nil {
		return nil, err
	}
	return &dst, nil
}

// decodeOptionalBody 解码**可省略**请求体。
//
// 契约里 `adminCreateDatabaseBackup` 的 requestBody 是 `required: false`，
// 客户端可以不发 body。`httpx.DecodeJSON` 对空 body 会返回「请求体格式错误」
// （io.EOF 被归一成 422），因此这里先判空：空 body 直接返回零值。
//
// 判空用 ContentLength == 0 再补一次 Read：分块传输（chunked）下
// ContentLength 是 -1，必须实际读一次才知道是否为空。
func decodeOptionalBody[T any](w http.ResponseWriter, r *http.Request) (*T, error) {
	var zero T
	if r.Body == nil || r.ContentLength == 0 {
		return &zero, nil
	}
	if r.ContentLength < 0 {
		// chunked：读一个字节判断。读到 EOF 表示空 body。
		var probe [1]byte
		n, err := io.ReadFull(r.Body, probe[:])
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, errs.New(errs.CodePLTValidationFailed, "读取请求体失败").
				WithCause(err)
		}
		if n == 0 {
			return &zero, nil
		}
		// 非空：把读出的字节与剩余 body 拼回去再交给 DecodeJSON。
		r.Body = io.NopCloser(io.MultiReader(strings.NewReader(string(probe[:n])), r.Body))
	}
	var dst T
	if err := httpx.DecodeJSON(w, r, &dst, maxBodyBytes); err != nil {
		return nil, err
	}
	return &dst, nil
}

// ─────────────────────────────────────────────────────────────
// 错误出口
// ─────────────────────────────────────────────────────────────

// writeProblem 把领域错误映射为 problem+json。
//
// 唯一出口：所有错误都经 `errs.WriteProblem`（禁止手写错误 JSON）。
func (h *Handler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrBackupNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "备份任务不存在或尚未生成文件"))
	case errors.Is(err, ErrConflict):
		// 409 用 IDN_CONFLICT（「当前状态不允许该操作」）：errs 码表不在本批
		// 边界内，而该码的语义与状态码恰好是这里需要的。detail 保留具体原因
		// （例如「尚未通过完整性校验」），前端据此给出下一步提示。
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict, conflictDetail(err)))
	case errors.Is(err, ErrDownloadUnavailable):
		// 装配缺口：不是客户端的问题，也不是数据问题。detail 明说「未装配」，
		// 让运维一眼看出「不是备份坏了，是下载通道还没接」。
		slog.ErrorContext(r.Context(), "database backup download unavailable",
			slog.String("path", r.URL.Path),
			slog.String("error", err.Error()))
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, ""))
	default:
		errs.WriteProblem(w, r, err)
	}
}

// conflictDetail 提取 409 的具体原因。
//
// `fmt.Errorf("%w: 具体原因", ErrConflict)` 的 Error() 是
// `database: 当前状态不允许该操作: 具体原因`。给客户端的 detail 只保留
// 冒号后的部分（前缀是实现细节），没有具体原因时用哨兵默认文案。
func conflictDetail(err error) string {
	msg := err.Error()
	marker := ErrConflict.Error() + ": "
	if i := strings.Index(msg, marker); i >= 0 {
		if rest := strings.TrimSpace(msg[i+len(marker):]); rest != "" {
			return rest
		}
	}
	return "当前状态不允许该操作"
}
