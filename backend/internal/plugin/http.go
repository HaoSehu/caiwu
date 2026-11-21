package plugin

// 本文件是 plugin 域的管理端 HTTP 适配层。
//
// 职责边界（《重构任务文档》第二节）：**解析请求 → 调服务 → 写响应**。
// 这里不出现状态机、不访问仓储、不拼 SQL；单启用域互斥、配置分区、
// 分页归一化都在域服务里完成，本层只做传输层映射。
//
// 契约依据：`api/openapi.yaml`（adminListIntegrationPlugins 等 7 个 operation）
//   - 路由相对 `/api/v1` 挂载：`/admin/integration_plugins/*`
//   - 成功：`httpx.WriteJSON`（带 `{code,message,data}` 信封）
//   - 不分页集合（插件清单）用 `map[string]any{"data": items}`，
//     与 billing/finance 的同类端点一致
//   - 分页（运行时日志）用 `httpx.NewPage`，注意契约的 PagedEnvelope 是
//     `{data:[...], meta:{...}}`，而本仓统一信封是
//     `{data:{list:[...],...}, links:{...}}`——**以本仓信封为准**（API 契约规则
//     的「分页」小节是唯一真源），两者形状差异见 `docs/architecture/api-index.md`
//   - 错误：RFC 9457 application/problem+json（统一经 errs.WriteProblem）
//   - ID 对外字符串（避免 JS 精度丢失），内部 uint64
//   - 时间 RFC 3339（UTC）；空值 null
//
// # 身份边界
//
// 管理端身份**只**来自鉴权中间件写入 context 的 claims（经 Deps.ClaimsFrom
// 注入，与 upstream/finance 的注入方式一致）。claims 缺失返回 401，
// 令牌端不是 admin 返回 403；写操作的操作人 ID 取 claims.sub，
// 解析失败一律 403，**绝不回退成 0**——0 会写进 enabled_by / updated_by，
// 让「谁改的」变成一条无法追查的假记录。
//
// # 关于 409 的本地错误码
//
// 契约要求 adminUpdateIntegrationStatus 在单启用域冲突时返回 409。
// `platform/errs` 的错误码表不在本批写入范围，且 `CodePLG*` 一个都还没登记
// （`DomainPLG` 前缀已预留）。这里沿用 upstream/http.go:42-73 的既有做法：
// 码值放本地常量，响应体仍用导出的 `errs.Problem` 构造（不手写 JSON），
// 只在写出口按 409 输出。`platform/errs` 登记同名码后应删除本地的
// `CodePLGDomainConflict` 与 `writeProblemWithStatus` 的 409 分支。

import (
	"bytes"
	"context"
	"encoding/json"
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
)

const (
	// pathParamID 是 chi 路由里的 ID 参数名。
	pathParamID = "id"

	// maxPageParam 是 page 的上界。
	//
	// 服务层按 int32 计算 offset `(page-1)*page_size`；放任 page 取到 int32 上限
	// 会让乘法溢出成负数，SQL OFFSET 报错或返回错误数据。
	// 与服务层 maxRuntimeLogOffset 的保护互为兜底（两层都不信对方）。
	maxPageParam = math.MaxInt32/httpx.MaxPageSize + 1

	// maxBodyBytes 是请求体上限。
	//
	// 插件配置可以带整块 JSON 表单，但 1 MiB 已远超任何真实表单
	// （旧系统最大的 SMTP 多账号配置也只有几 KB）。超限返回 413，
	// 避免把大体积请求读进内存。
	maxBodyBytes = 1 << 20
)

// CodePLGDomainConflict 是「同域已有启用插件」的业务错误码（409）。
//
// 见文件头「关于 409 的本地错误码」。注意它的**前缀是 PLG**，
// 与 `internal/platform/errs` 预留的 `DomainPLG` 一致，登记时可原样搬过去。
const CodePLGDomainConflict errs.Code = "PLG_DOMAIN_CONFLICT"

// Deps 是 HTTP 层的依赖集合。
//
// 全部字段**必须非 nil**：缺任何一个都说明装配链断了，应在启动阶段失败，
// 而不是等第一个请求到来才 panic。
type Deps struct {
	// Service 提供读用例（清单 / 配置 / 运行时日志）。
	Service *Service
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 plugin 域的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errors.New("plugin: Deps.Service 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("plugin: Deps.ClaimsFrom 不能为 nil（否则无法取当前操作人）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册管理端路由（装配层负责套 `requireAuth(admin)`）。
//
// 本批注册 7 条：清单、配置读、配置写、状态写、运行日志、升级、扫描。
//
// 升级与扫描依赖后台任务能力（`WithTasks`）。**未装配时也会注册路由**，
// 由服务层返回 500 而不是让路径 404：路径在契约里已声明为 `x-implemented`，
// 404 会让客户端以为端点不存在而放弃重试；500 的 problem 正文会说明
// 「后台任务能力未装配」，指向真正的装配问题。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/integration_plugins", h.handleList)
	r.Get("/admin/integration_plugins/{id}/config", h.handleGetConfig)
	r.Put("/admin/integration_plugins/{id}/config", h.handleUpdateConfig)
	r.Put("/admin/integration_plugins/{id}/status", h.handleUpdateStatus)
	r.Get("/admin/integration_plugins/{id}/runtime_logs", h.handleListRuntimeLogs)
	r.Post("/admin/integration_plugins/{id}/upgrade", h.handleUpgrade)
	r.Post("/admin/integration_plugins/{id}/scans", h.handleScan)
}

// Routes 返回包含本域全部路由的子路由器（测试或整域一次性挂载用）。
//
// **不要**与 MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// ── 端点 ──────────────────────────────────────────────────────────────

// handleList 处理 GET /admin/integration_plugins。
//
// 契约的响应是 `{data: IntegrationPlugin[]}`（**非分页**），
// 故用 map 包一层 data，不套 httpx.NewPage。
func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	domain := strings.TrimSpace(r.URL.Query().Get("domain"))
	summaries, err := h.svc.List(r.Context(), domain)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	items := make([]integrationPluginDTO, 0, len(summaries))
	for i := range summaries {
		items = append(items, newIntegrationPluginDTO(&summaries[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": items})
}

// handleGetConfig 处理 GET /admin/integration_plugins/{id}/config。
func (h *Handler) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	view, err := h.svc.GetConfig(r.Context(), id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPluginConfigDTO(view))
}

// updateConfigRequest 是配置更新请求体。
//
// 契约要求 `values` 必填（`required: [values]`）。用 `json.RawMessage` 解码
// 先判「键存在」，再解成对象：`map[string]any` 的零值无法区分
// 「没传 values」与「values 是空对象」——前者是 422，后者是合法的清空操作。
type updateConfigRequest struct {
	Values json.RawMessage `json:"values"`
}

// handleUpdateConfig 处理 PUT /admin/integration_plugins/{id}/config。
func (h *Handler) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminID(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var req updateConfigRequest
	if decErr := decodeJSONBody(w, r, &req); decErr != nil {
		errs.WriteProblem(w, r, decErr)
		return
	}
	if len(req.Values) == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"缺少必填字段 values").
			WithFields(errs.FieldError{Field: "values", Message: "必填"}))
		return
	}
	var values map[string]any
	dec := json.NewDecoder(bytes.NewReader(req.Values))
	dec.UseNumber() // 保留数字精度：浮点会把大整数 ID/金额压成 1e+15
	if decErr := dec.Decode(&values); decErr != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"values 必须是 JSON 对象").
			WithFields(errs.FieldError{Field: "values", Message: "必须是对象"}))
		return
	}
	if values == nil {
		// `"values": null` 与「没传」同义：都当作缺少必填字段处理，
		// 而不是当成「清空全部配置」——后者会静默抹掉运营填过的所有值。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"values 不能为 null").
			WithFields(errs.FieldError{Field: "values", Message: "不能为 null"}))
		return
	}

	view, err := h.svc.UpdateConfig(r.Context(), id, values, adminID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPluginConfigDTO(view))
}

// updateStatusRequest 是启停请求体。
type updateStatusRequest struct {
	Enabled *bool `json:"enabled"`
}

// handleUpdateStatus 处理 PUT /admin/integration_plugins/{id}/status。
//
// 成功返回 204（无 body）：契约如此，且客户端只需要状态码。
func (h *Handler) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminID(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var req updateStatusRequest
	if decErr := decodeJSONBody(w, r, &req); decErr != nil {
		errs.WriteProblem(w, r, decErr)
		return
	}
	if req.Enabled == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"缺少必填字段 enabled").
			WithFields(errs.FieldError{Field: "enabled", Message: "必填"}))
		return
	}

	change, err := h.svc.UpdateStatus(r.Context(), id, *req.Enabled, adminID)
	if err != nil {
		if errors.Is(err, ErrDomainConflict) {
			h.writeDomainConflict(w, r, change)
			return
		}
		h.writeError(w, r, err)
		return
	}
	h.auditStatusChange(r.Context(), change, adminID)
	w.WriteHeader(http.StatusNoContent)
}

// handleListRuntimeLogs 处理 GET /admin/integration_plugins/{id}/runtime_logs。
func (h *Handler) handleListRuntimeLogs(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 排序白名单传空：契约的 adminListPluginRuntimeLogs **没有** sort 参数，
	// 而 SQL 的 ORDER BY 是写死的 (created_at DESC, id DESC)。若这里放行
	// `sort=created_at`，客户端会以为升序生效，实际拿到降序——静默给错顺序
	// 比 422 难查得多。
	preq, err := httpx.ParsePage(r, httpx.DefaultPageSize, map[string]bool{})
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	if preq.Page > maxPageParam {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTValidationFailed,
			"page 不能超过 %d", maxPageParam).
			WithFields(errs.FieldError{Field: "page", Message: "超出允许范围"}))
		return
	}

	query := RuntimeLogQuery{PluginID: id}
	if rawStatus := strings.TrimSpace(r.URL.Query().Get("status")); rawStatus != "" {
		status := RuntimeLogStatus(rawStatus)
		if !status.Valid() {
			errs.WriteProblem(w, r, errs.Newf(errs.CodePLTValidationFailed,
				"status 必须是 ok/failed/timeout 之一（实际 %q）", rawStatus).
				WithFields(errs.FieldError{Field: "status", Message: "枚举取值不合法"}))
			return
		}
		query.Status = &status
	}

	// 两处转换都是无损的：preq.Page 已被上一段限制在 maxPageParam 之内
	// （约 2.1e7，远小于 MaxInt32），preq.PageSize 被 ParsePage 限制在 1..100。
	page, err := h.svc.ListRuntimeLogs(r.Context(), query,
		int32(preq.Page), int32(preq.PageSize)) // #nosec G115 -- 见上一段的边界推导
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	items := make([]pluginRuntimeLogDTO, 0, len(page.Items))
	for i := range page.Items {
		items = append(items, newPluginRuntimeLogDTO(&page.Items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, int(page.Total), items, r))
}

// upgradeRequest 是升级请求体。
//
// 契约要求 `target_version` 必填、`maxLength: 32`。用指针区分
// 「没传」（422）与「传了空串」（也是 422，但字段级说明不同）。
type upgradeRequest struct {
	TargetVersion *string `json:"target_version"`
}

// handleUpgrade 处理 POST /admin/integration_plugins/{id}/upgrade。
//
// 202 + BackgroundTask：受理凭证，不是升级结果。客户端拿 `data.id` 轮询
// 任务状态。
//
// 响应直接用 `background.TaskView`（契约 BackgroundTask 的逐字形状），
// 不套本域的 DTO：升级任务的结果由后台写入，本域此刻能给出的字段
// 与 TaskView 完全相同，多包一层只会让客户端按端点分叉解析。
func (h *Handler) handleUpgrade(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminID(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	// 请求体是**必填**的（契约 requestBody.required: true）。
	// 空 body 由 decodeJSONBody 报 422；这里不需要额外判空。
	var req upgradeRequest
	if decErr := decodeJSONBody(w, r, &req); decErr != nil {
		errs.WriteProblem(w, r, decErr)
		return
	}
	if req.TargetVersion == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"缺少必填字段 target_version").
			WithFields(errs.FieldError{Field: "target_version", Message: "必填"}))
		return
	}

	task, err := h.svc.RequestUpgrade(r.Context(), id, *req.TargetVersion, adminID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	h.auditTaskRequest(r.Context(), "plugin.upgrade_requested", id, task, adminID)
	httpx.Accepted(w, task.View())
}

// handleScan 处理 POST /admin/integration_plugins/{id}/scans。
//
// 契约没有请求体（无 requestBody 声明）。仍然**不读取** body：
// 读一个未声明的 body 只会让客户端以为它传的参数生效了。
// 多余的 body 被忽略是 HTTP 的常态（服务端不读即可），不算静默失败。
func (h *Handler) handleScan(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminID(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	task, err := h.svc.RequestScan(r.Context(), id, adminID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	h.auditTaskRequest(r.Context(), "plugin.scan_requested", id, task, adminID)
	httpx.Accepted(w, task.View())
}

// auditTaskRequest 记录一条「异步任务已受理」审计。
//
// 与 auditStatusChange 同一过渡口径（结构化日志，等审计表接线后替换）：
// 受理本身不改变业务数据，但它决定了「谁在什么时候要求升级/扫描」——
// 篡改告警追责时这是唯一的时间线起点。
//
// 同样**不影响业务结果**：任务已受理，记日志失败只记错误，不把 202 变成 500。
func (h *Handler) auditTaskRequest(ctx context.Context, action string, pluginID uint64, task *background.Task, adminID uint64) {
	var taskID uint64
	var kind string
	if task != nil {
		taskID, kind = task.ID, string(task.Kind)
	}
	slog.InfoContext(ctx, action,
		slog.String("action", action),
		slog.String("actor_type", "admin"),
		slog.Uint64("actor_id", adminID),
		slog.Uint64("plugin_id", pluginID),
		slog.Uint64("task_id", taskID),
		slog.String("kind", kind),
		slog.String("result", "accepted"),
		slog.String("request_id", errs.RequestIDFromContext(ctx)),
	)
}

// ── 响应 DTO ──────────────────────────────────────────────────────────

// integrationPluginDTO 对应契约 `IntegrationPlugin`。
//
// 注意字段命名映射（与库列不同）：
//   - `code` ← `plugin_key`
//   - `config_configured` ← 配置行存在且（有非敏感值 或 任一凭据已配置）
type integrationPluginDTO struct {
	ID               string   `json:"id"`
	Code             string   `json:"code"`
	Name             string   `json:"name"`
	Version          string   `json:"version"`
	Capabilities     []string `json:"capabilities"`
	Installed        bool     `json:"installed"`
	Enabled          bool     `json:"enabled"`
	ManifestHash     string   `json:"manifest_hash,omitempty"`
	ConfigConfigured bool     `json:"config_configured"`
	UpdatedAt        string   `json:"updated_at,omitempty"`
}

// newIntegrationPluginDTO 把领域插件 + 配置状态映射为响应 DTO。
func newIntegrationPluginDTO(sum *Summary) integrationPluginDTO {
	p := &sum.Plugin
	dto := integrationPluginDTO{
		ID:           formatID(p.ID),
		Code:         p.Code,
		Name:         p.Name,
		Version:      p.Version,
		Capabilities: p.Capabilities,
		// installed 恒 true：本批是纯 DB 视图（没有磁盘清单可比对），
		// 能出现在清单里的行都意味着「已登记」。语义收窄见包注释不变量 6。
		Installed:        true,
		Enabled:          p.Status.Enabled(),
		ConfigConfigured: sum.ConfigConfigured,
		UpdatedAt:        p.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if p.ManifestHash != nil {
		dto.ManifestHash = *p.ManifestHash
	}
	if dto.Capabilities == nil {
		dto.Capabilities = []string{}
	}
	return dto
}

// pluginConfigDTO 对应契约 `PluginConfig`。
type pluginConfigDTO struct {
	PluginID string                 `json:"plugin_id"`
	Fields   []pluginConfigFieldDTO `json:"fields"`
}

// pluginConfigFieldDTO 对应契约 `PluginConfig.fields[]`。
type pluginConfigFieldDTO struct {
	Key          string  `json:"key"`
	Label        string  `json:"label,omitempty"`
	Secret       bool    `json:"secret"`
	Configured   bool    `json:"configured"`
	ValuePreview *string `json:"value_preview"`
}

// newPluginConfigDTO 把配置视图映射为响应 DTO。
func newPluginConfigDTO(view *ConfigView) pluginConfigDTO {
	fields := make([]pluginConfigFieldDTO, 0, len(view.Fields))
	for i := range view.Fields {
		f := view.Fields[i]
		fields = append(fields, pluginConfigFieldDTO{
			Key:          f.Key,
			Label:        f.Label,
			Secret:       f.Secret,
			Configured:   f.Configured,
			ValuePreview: f.ValuePreview,
		})
	}
	return pluginConfigDTO{PluginID: formatID(view.PluginID), Fields: fields}
}

// pluginRuntimeLogDTO 对应契约 `PluginRuntimeLog`。
//
// 字段映射：
//   - `task` ← `action`（库列名与契约字段名不同）
//   - `status` 是契约枚举 ok/failed/timeout（服务层已从 success 映射过来）
//   - `request_digest` 是服务层对 request_meta_json 求的 sha256 前缀
type pluginRuntimeLogDTO struct {
	ID            string  `json:"id"`
	Task          string  `json:"task,omitempty"`
	Status        string  `json:"status"`
	DurationMs    *int32  `json:"duration_ms,omitempty"`
	RequestDigest string  `json:"request_digest,omitempty"`
	Error         *string `json:"error"`
	CreatedAt     string  `json:"created_at"`
}

// newPluginRuntimeLogDTO 把领域日志映射为响应 DTO。
func newPluginRuntimeLogDTO(log *RuntimeLog) pluginRuntimeLogDTO {
	dto := pluginRuntimeLogDTO{
		ID:            formatID(log.ID),
		Task:          log.Task,
		Status:        string(log.Status),
		DurationMs:    log.DurationMs,
		RequestDigest: log.RequestDigest,
		Error:         log.Error,
		CreatedAt:     log.CreatedAt.UTC().Format(time.RFC3339),
	}
	return dto
}

// ── 身份 ──────────────────────────────────────────────────────────────

// claims 取当前请求的已校验 claims。
func (h *Handler) claims(ctx context.Context) (*authz.Claims, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return c, nil
}

// requireAdmin 校验管理端令牌（读路径只需要端别正确，不需要操作人 ID）。
func (h *Handler) requireAdmin(ctx context.Context) error {
	c, err := h.claims(ctx)
	if err != nil {
		return err
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// adminID 返回当前管理员 ID（写路径用于审计与操作人字段）。
//
// 主体无法解析为数字时返回 403 而不是 0：0 会写进 enabled_by / updated_by，
// 让「谁改的」变成一条无法追查的假记录。
func (h *Handler) adminID(ctx context.Context) (uint64, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return 0, err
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

// auditStatusChange 记录一条启停审计。
//
// # 为什么是结构化日志而不是数据库
//
// `platform_activity_logs` 表存在（000041:43），但**没有任何 Go 侧查询与
// Writer 实现**；`cmd/adapter/billing_auditor.go` 的 SlogAuditor 已确立
// 「审计先写结构化日志、等审计表接线后替换」的过渡口径。
// 本批沿用同一口径，并在任务卡登记为已知缺口（与 QUEUE.md 的 BLOCKED 条目一致）。
//
// 审计写入**不影响业务结果**：状态已提交，记日志失败只记错误，
// 不把 204 变成 500——否则运营会以为没生效而重试。
func (h *Handler) auditStatusChange(ctx context.Context, change *StatusChange, adminID uint64) {
	if change == nil || change.Noop {
		return
	}
	var domain, slug string
	if change.Plugin != nil {
		domain, slug = change.Plugin.Domain, change.Plugin.Slug
	}
	slog.InfoContext(ctx, "plugin.status_changed",
		slog.String("action", "plugin.status_changed"),
		slog.String("actor_type", "admin"),
		slog.Uint64("actor_id", adminID),
		slog.Uint64("plugin_id", change.PluginID),
		slog.String("domain", domain),
		slog.String("slug", slug),
		slog.Int("from_status", int(change.Previous)),
		slog.Int("to_status", int(change.Current)),
		slog.String("result", "success"),
		slog.String("request_id", errs.RequestIDFromContext(ctx)),
	)
}

// ── 错误出口 ──────────────────────────────────────────────────────────

// writeError 是本域唯一的错误出口。
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "插件不存在"))
	case errors.Is(err, ErrSecretWriteUnsupported):
		// 正常路径不会走到这里：服务层已经构造了带字段说明的 422。
		// 保留兜底是为了「消息丢了也不能变成 500」。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"暂不支持写入加密凭据（当前版本没有凭据加密写入能力）"))
	case errors.Is(err, ErrConfigRequiredMissing):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"插件配置缺少必填项"))
	case errors.Is(err, ErrUnknownField):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"配置键不在该插件的 schema 中"))
	case errors.Is(err, ErrInvalidDomain):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"不支持的功能域"))
	case errors.Is(err, ErrDomainConflict):
		// writeDomainConflict 需要 change 对象；走到这里说明调用方漏了处理。
		// **不要**先 w.WriteHeader 再调 WriteProblem：后者会再写一次头，
		// 第二次是无效的（net/http 会记 "superfluous response.WriteHeader"）。
		writeProblemWithStatus(w, r,
			errs.New(CodePLGDomainConflict,
				"该功能域已有启用中的插件，请先停用后再启用其他插件"),
			http.StatusConflict, "该功能域已有启用中的插件")
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// writeDomainConflict 输出单启用域冲突（409）。
func (h *Handler) writeDomainConflict(w http.ResponseWriter, r *http.Request, change *StatusChange) {
	detail := "该功能域已有启用中的插件，请先停用后再启用其他插件"
	if change != nil && change.Conflict != nil {
		name := change.Conflict.Name
		if strings.TrimSpace(name) == "" {
			name = change.Conflict.Slug
		}
		detail = "当前功能域已启用「" + name + "」，请先停用后再启用其他插件"
	}
	e := errs.New(CodePLGDomainConflict, detail)
	writeProblemWithStatus(w, r, e, http.StatusConflict, "该功能域已有启用中的插件")
}

// writeProblemWithStatus 按指定状态码输出 RFC 9457 problem+json。
//
// 只服务于「errs 表里尚未登记状态码」的码（当前仅 PLG_DOMAIN_CONFLICT）。
// 仍用导出的 errs.Problem 构造响应体，不手写 JSON；日志字段与
// errs.WriteProblem 保持一致，避免这条路径的错误在可观测性上变成黑盒。
// 与 upstream/http.go 的同名函数重复是**有意的**：域之间不得互相 import，
// 而把它放 platform 需要改 platform（不在本批范围）。协调者收口时可上提。
func writeProblemWithStatus(w http.ResponseWriter, r *http.Request, e *errs.Error, status int, title string) {
	p := errs.Problem{
		Type:      errs.ProblemTypeBase + "/" + strings.ToLower(strings.ReplaceAll(string(e.Code), "_", "-")),
		Title:     title,
		Status:    status,
		Detail:    e.Detail,
		Instance:  r.URL.Path,
		Code:      e.Code,
		RequestID: errs.RequestIDFromContext(r.Context()),
		Errors:    e.Fields,
	}

	attrs := []any{
		slog.String("code", string(e.Code)),
		slog.Int("status", status),
		slog.String("path", r.URL.Path),
		slog.String("request_id", p.RequestID),
	}
	if cause := e.Cause(); cause != nil {
		attrs = append(attrs, slog.String("cause", cause.Error()))
	}
	if status >= http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "request failed", attrs...)
	} else {
		slog.WarnContext(r.Context(), "request rejected", attrs...)
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	if encErr := json.NewEncoder(w).Encode(p); encErr != nil {
		slog.ErrorContext(r.Context(), "write problem body failed",
			slog.String("error", encErr.Error()))
	}
}

// ── 请求解析 ──────────────────────────────────────────────────────────

// decodeJSONBody 解码 JSON 请求体（限制体积、拒绝未知字段）。
//
// 拒绝未知字段的原因：配置写入是**破坏性**的（会覆盖 config_json），
// 客户端拼错字段名却收到 200 会让运营以为改成功了。
// 但插件配置的值本身是自由 JSON，所以只在**顶层请求对象**上禁止未知字段。
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		switch {
		case errors.As(err, &maxErr):
			return errs.Newf(errs.CodePLTPayloadTooLarge, "请求体超过 %d 字节", maxBodyBytes)
		case errors.Is(err, io.EOF):
			return errs.New(errs.CodePLTValidationFailed, "请求体不能为空").
				WithFields(errs.FieldError{Field: "body", Message: "不能为空"})
		default:
			return errs.Newf(errs.CodePLTValidationFailed, "请求体不是合法 JSON：%v", err).
				WithFields(errs.FieldError{Field: "body", Message: "JSON 解析失败"})
		}
	}
	// 拒绝 body 之后的多余内容（`{}{}` 这类），避免客户端以为两份都生效。
	if dec.More() {
		return errs.New(errs.CodePLTValidationFailed, "请求体包含多余的 JSON 值").
			WithFields(errs.FieldError{Field: "body", Message: "只能有一个 JSON 对象"})
	}
	return nil
}

// pathID 解析路径上的插件 ID（chi 参数名 `id`）。
func pathID(r *http.Request) (uint64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, pathParamID))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, "插件 ID 必须是正整数").
			WithFields(errs.FieldError{Field: pathParamID, Message: "必须是正整数"})
	}
	return id, nil
}

// formatID 把内部 uint64 ID 渲染成十进制字符串（避免 JS 精度丢失）。
func formatID(id uint64) string { return strconv.FormatUint(id, 10) }
