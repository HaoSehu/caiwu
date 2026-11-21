package identity

// 会员 API 密钥（开放 API 的签名凭据）的 HTTP 层。
//
// # 与本文件之外的分层关系
//
// 表 `identity_api_keys` 存两样东西：对外公开的 `api_id`（AKID + base62）
// 与 `secret_ciphertext`（密文）。**密文永不出库**——列表查询里就不选它，
// 创建接口也只在响应中返回一次明文，之后无法取回。
//
// # 读路径与写路径的依赖是分开的
//
//   - `HandlerDeps.APIKeys`（只读 + 状态切换）支撑 list / disable / enable；
//   - `HandlerDeps.APIKeyAdmin`（写契约 + 加密器）支撑 create / update /
//     delete / call_logs。
//
// 分成两个可选依赖而不是合并成一个：密钥的读路径早已接线并在用，
// 写路径依赖「加密能力」这件额外的事。合并会让「加密器没配好」
// 把已经可用的列表页一起关掉。
//
// # 领域规则都在 apikey_service.go
//
// 本文件只做「解析请求 → 调服务 → 写响应」：配额、归一化、密钥生成、
// 越权判定全部在服务层，且那层不 import net/http。

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// APIKey 是一把会员 API 密钥的**只读投影**（不含密文）。
type APIKey struct {
	ID         uint64
	UserID     uint64
	Name       string
	ApiID      string
	SecretHint string
	Scopes     json.RawMessage
	// AllowedIPs 逗号/换行分隔的 IP 白名单；空串表示不限制。
	AllowedIPs         string
	RateLimitPerMinute uint16
	ExpiresAt          *time.Time
	LastUsedAt         *time.Time
	DisabledAt         *time.Time
	CreatedAt          *time.Time
}

// APIKeyRepository 是密钥的持久化契约（只读 + 状态切换）。
//
// 创建与密文读写**不在本接口里**：它们需要密钥管理，属于另一批工作。
// 接口留白而不是留一个会 panic 的方法，能让「还没实现」在编译期可见。
type APIKeyRepository interface {
	// ListByUser 分页列出某用户的密钥（不含密文），返回同条件的总数。
	ListByUser(ctx context.Context, userID uint64, limit, offset int32) ([]APIKey, int64, error)
	// SetDisabled 切换禁用状态；disabled=true 时写当前时间，false 时置 NULL。
	//
	// 实现必须**同时带 user_id 条件**：否则一次越权的 ID 猜测就能禁用他人密钥。
	// 返回影响行数，0 表示该用户下没有这把密钥。
	SetDisabled(ctx context.Context, userID, keyID uint64, disabled bool) (int64, error)
}

// apikeyDTO 是密钥的对外表示（与 spec 的 ApiKey 对齐）。
type apikeyDTO struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	ApiID       string   `json:"api_id"`
	Scopes      []string `json:"scopes"`
	IPAllowlist []string `json:"ip_allowlist"`
	Enabled     bool     `json:"enabled"`
	LastUsedAt  *string  `json:"last_used_at"`
	ExpiresAt   *string  `json:"expires_at"`
	CreatedAt   *string  `json:"created_at"`
}

// newAPIKeyDTO 把投影映射为 DTO。
//
// `enabled` 是**派生值**：未禁用且未过期。过期但未禁用的密钥同样不可用，
// 若只按 disabled_at 判断，前端会显示一把「启用中」但实际验签失败的密钥。
func newAPIKeyDTO(k *APIKey, now time.Time) apikeyDTO {
	enabled := k.DisabledAt == nil
	if enabled && k.ExpiresAt != nil && !k.ExpiresAt.After(now) {
		enabled = false
	}

	var scopes []string
	if len(k.Scopes) > 0 {
		// 解析失败时返回空数组而不是报错：一条坏数据不该让整页 500。
		if err := json.Unmarshal(k.Scopes, &scopes); err != nil {
			scopes = nil
		}
	}
	if scopes == nil {
		scopes = []string{}
	}

	return apikeyDTO{
		ID:          idString(k.ID),
		Name:        k.Name,
		ApiID:       k.ApiID,
		Scopes:      scopes,
		IPAllowlist: splitIPList(k.AllowedIPs),
		Enabled:     enabled,
		LastUsedAt:  formatTimePtr(k.LastUsedAt),
		ExpiresAt:   formatTimePtr(k.ExpiresAt),
		CreatedAt:   formatTimePtr(k.CreatedAt),
	}
}

// splitIPList 把逗号/换行分隔的白名单切成数组；空串返回空数组（不是 null）。
func splitIPList(raw string) []string {
	out := []string{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	}) {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// formatTimePtr 把时间指针格式化为 RFC 3339；nil 保持 nil。
func formatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// ── 路由 ────────────────────────────────────────────────────────────────

// mountAPIKeyRoutes 注册会员端密钥路由。
//
// 独立函数而不是塞进 MountClient：密钥能力是**可选**的（repo 为 nil 时不挂载），
// 而 MountClient 里的认证路由是核心能力，缺了它整个控制台都不可用。
func (h *Handler) mountAPIKeyRoutes(r chi.Router) {
	if h.apiKeys == nil {
		return
	}
	r.Get("/client/api_keys", h.handleListAPIKeys)
	r.Post("/client/api_keys/{id}/disable", h.handleDisableAPIKey)
	r.Post("/client/api_keys/{id}/enable", h.handleEnableAPIKey)
	// 写路径（创建/更新/删除/调用记录）需要**另一组**依赖：仓储是写契约，
	// 另加密器。两者任一未接线时这四条不挂载——但读路径仍然可用，
	// 所以不能因为写侧的缺失把整个密钥能力一起关掉。
	if h.apiKeyAdmin == nil {
		return
	}
	r.Post("/client/api_keys", h.handleCreateAPIKey)
	r.Patch("/client/api_keys/{id}", h.handleUpdateAPIKey)
	r.Delete("/client/api_keys/{id}", h.handleDeleteAPIKey)
	r.Get("/client/api_keys/{id}/call_logs", h.handleListAPIKeyCallLogs)
}

// handleListAPIKeys 分页列出当前用户的密钥。
func (h *Handler) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	items, total, err := h.apiKeys.ListByUser(r.Context(), userID, clampToInt32(page.Limit()), clampToInt32(page.Offset()))
	if err != nil {
		h.writeError(w, r, errs.Newf(errs.CodePLTInternal, "读取密钥列表失败: %v", err))
		return
	}

	now := h.now()
	out := make([]apikeyDTO, 0, len(items))
	for i := range items {
		out = append(out, newAPIKeyDTO(&items[i], now))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, safeTotal(total), out, r))
}

// handleDisableAPIKey 禁用一个密钥。
func (h *Handler) handleDisableAPIKey(w http.ResponseWriter, r *http.Request) {
	h.setAPIKeyDisabled(w, r, true)
}

// handleEnableAPIKey 重新启用一个密钥。
func (h *Handler) handleEnableAPIKey(w http.ResponseWriter, r *http.Request) {
	h.setAPIKeyDisabled(w, r, false)
}

// setAPIKeyDisabled 是禁用/启用的共用实现。
//
// 越权的密钥 ID 返回 **404 而不是 403**：403 会泄露「这把密钥存在但不是你的」。
func (h *Handler) setAPIKeyDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	idText := chi.URLParam(r, "id")
	id, perr := strconv.ParseUint(idText, 10, 64)
	if perr != nil || id == 0 {
		h.writeError(w, r, errs.Newf(errs.CodePLTValidationFailed, "密钥 ID 非法: %q", idText))
		return
	}

	n, err := h.apiKeys.SetDisabled(r.Context(), userID, id, disabled)
	if err != nil {
		h.writeError(w, r, errs.Newf(errs.CodePLTInternal, "更新密钥状态失败: %v", err))
		return
	}
	if n == 0 {
		h.writeError(w, r, errs.New(errs.CodePLTNotFound, "密钥不存在"))
		return
	}
	httpx.NoContent(w)
}

// ── 写路径 ──────────────────────────────────────────────────────────────

// apiKeyBodyLimit 是密钥创建/更新请求体的上限。
//
// 最大合法载荷是 20 条 IP（契约 ip_allowlist maxItems）+ 名称 + scopes，
// 8 KiB 有三倍冗余；更大的体积只可能是攻击流量。
const apiKeyBodyLimit = 8 << 10

// createAPIKeyRequest 是创建请求体。
//
// # 为什么同时接受 mode 与 scopes
//
// 契约（openapi.yaml）要 `name + scopes`，旧控制台与前端只传 `mode`
// （read / readwrite，由后端展开成具体 scope 集合）。两套口径并存期里
// **都接受**：前端不传 scopes 时按 mode 展开，集成脚本传 scopes 则原样校验。
// 这比强行二选一安全——拒绝其中一种会让现有调用方在升级后立刻 422。
//
// IpAllowlist 与旧实现的 allowed_ips 也两者都收：契约是数组，
// 旧前端传的是换行分隔的整段文本（单个字符串元素）。
type createAPIKeyRequest struct {
	Name        string   `json:"name"`
	Mode        string   `json:"mode,omitempty"`
	Scopes      []string `json:"scopes,omitempty"`
	IPAllowlist []string `json:"ip_allowlist,omitempty"`
	AllowedIPs  *string  `json:"allowed_ips,omitempty"`
	// RateLimitPerMinute 未提供时为 0 → 服务层用默认值。
	RateLimitPerMinute int    `json:"rate_limit_per_minute,omitempty"`
	ExpiresAt          string `json:"expires_at,omitempty"`
}

// updateAPIKeyRequest 是更新请求体（全部字段可选，nil 表示不改）。
//
// **三个可清空字段都用双指针表达三态**（不传 / 传 null 清空 / 传值）：
//   - IpAllowlist：`*[]string`，指向 nil 切片 = 清空；
//   - AllowedIPs：`*string`，指向空串 = 清空；
//   - ExpiresAt：`*string`，指向空串 = 永不过期。
type updateAPIKeyRequest struct {
	Name               *string   `json:"name,omitempty"`
	Mode               *string   `json:"mode,omitempty"`
	Scopes             *[]string `json:"scopes,omitempty"`
	IPAllowlist        *[]string `json:"ip_allowlist,omitempty"`
	AllowedIPs         *string   `json:"allowed_ips,omitempty"`
	RateLimitPerMinute *int      `json:"rate_limit_per_minute,omitempty"`
	ExpiresAt          *string   `json:"expires_at,omitempty"`
}

// apiKeyCreatedDTO 是创建响应（列表字段 + 一次性明文）。
//
// 字段名同时保留旧实现的 `secret` 与契约的 `api_secret`：前者是前端
// `ApiKeyCreatedPayload` 与旧控制台实际读取的键，后者是 openapi.yaml 声明的。
// 两者都给，任何一侧的调用方都能工作；等契约收敛后删掉多余的那个。
// secret_once / secret_notice 是旧实现明确要求的「仅此一次」提示。
type apiKeyCreatedDTO struct {
	apikeyDTO
	Secret       string `json:"secret"`
	APISecret    string `json:"api_secret"`
	SecretOnce   bool   `json:"secret_once"`
	SecretNotice string `json:"secret_notice"`
}

// apiKeyCreatedNotice 是「明文仅此一次」的固定文案（与旧实现逐字一致）。
const apiKeyCreatedNotice = "API Key 仅在此处显示一次，请立即保存；关闭后无法再次查看，丢失只能删除重建。"

// apiCallLogDTO 是调用记录的对外表示。
//
// 同时给 `ip_address`（旧实现/前端字段名）与 `ip`（契约字段名）：
// 与创建响应的双键同理，避免任一侧读不到。
type apiCallLogDTO struct {
	ID           string  `json:"id"`
	Method       string  `json:"method"`
	Path         string  `json:"path"`
	Status       int16   `json:"status"`
	BusinessCode int32   `json:"business_code"`
	IPAddress    string  `json:"ip_address"`
	IP           string  `json:"ip"`
	DurationMs   uint32  `json:"duration_ms"`
	RequestID    string  `json:"request_id"`
	CreatedAt    *string `json:"created_at"`
}

// newAPICallLogDTO 把投影映射为 DTO。
func newAPICallLogDTO(log *APICallLog) apiCallLogDTO {
	return apiCallLogDTO{
		ID:           idString(log.ID),
		Method:       log.Method,
		Path:         log.Path,
		Status:       log.Status,
		BusinessCode: log.BusinessCode,
		IPAddress:    log.IPAddress,
		IP:           log.IPAddress,
		DurationMs:   log.DurationMs,
		RequestID:    log.RequestID,
		CreatedAt:    formatTimePtr(log.CreatedAt),
	}
}

// handleCreateAPIKey 处理 POST /client/api_keys。
//
// 成功返回 201 + Location；明文只在此响应体里出现一次。
func (h *Handler) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body createAPIKeyRequest
	if derr := httpx.DecodeJSON(w, r, &body, apiKeyBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}

	in, ierr := buildAPIKeyCreateInput(body)
	if ierr != nil {
		h.writeError(w, r, ierr)
		return
	}
	created, cerr := h.apiKeyAdmin.Create(r.Context(), userID, in)
	if cerr != nil {
		h.writeError(w, r, cerr)
		return
	}

	dto := apiKeyCreatedDTO{
		apikeyDTO:    newAPIKeyDTO(&created.Key, h.now()),
		Secret:       created.Secret,
		APISecret:    created.Secret,
		SecretOnce:   true,
		SecretNotice: apiKeyCreatedNotice,
	}
	httpx.Created(w, "/api/v1/client/api_keys/"+idString(created.Key.ID), dto)
}

// handleUpdateAPIKey 处理 PATCH /client/api_keys/{id}。
func (h *Handler) handleUpdateAPIKey(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	id, perr := pathID(r)
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}
	var body updateAPIKeyRequest
	if derr := httpx.DecodeJSON(w, r, &body, apiKeyBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	patch, berr := buildAPIKeyPatch(body)
	if berr != nil {
		h.writeError(w, r, berr)
		return
	}
	key, uerr := h.apiKeyAdmin.Update(r.Context(), userID, id, patch)
	if uerr != nil {
		h.writeError(w, r, uerr)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAPIKeyDTO(&key, h.now()))
}

// handleDeleteAPIKey 处理 DELETE /client/api_keys/{id}。
func (h *Handler) handleDeleteAPIKey(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	id, perr := pathID(r)
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}
	if derr := h.apiKeyAdmin.Delete(r.Context(), userID, id); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	httpx.NoContent(w)
}

// handleListAPIKeyCallLogs 处理 GET /client/api_keys/{id}/call_logs。
//
// **先按归属校验密钥，再分页查日志**：密钥不存在要稳定 404，
// 而不是返回一页空列表（那会让调用方以为密钥从未被调用）。
func (h *Handler) handleListAPIKeyCallLogs(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	id, perr := pathID(r)
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}
	page, pgErr := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if pgErr != nil {
		h.writeError(w, r, pgErr)
		return
	}
	page = clampPage(page)

	items, total, lerr := h.apiKeyAdmin.ListCallLogs(
		r.Context(), userID, id, clampToInt32(page.Limit()), clampToInt32(page.Offset()))
	if lerr != nil {
		h.writeError(w, r, lerr)
		return
	}
	out := make([]apiCallLogDTO, 0, len(items))
	for i := range items {
		out = append(out, newAPICallLogDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, safeTotal(total), out, r))
}

// buildAPIKeyCreateInput 把请求体转换成服务层输入。
//
// 时间解析在这里完成（HTTP 层负责「字符串 → 值」），服务层只接受已解析的时间。
func buildAPIKeyCreateInput(body createAPIKeyRequest) (APIKeyCreateInput, error) {
	in := APIKeyCreateInput{
		Name:               body.Name,
		Mode:               APIKeyScopeMode(strings.TrimSpace(body.Mode)),
		Scopes:             body.Scopes,
		RateLimitPerMinute: body.RateLimitPerMinute,
	}
	// ip_allowlist（数组）与 allowed_ips（整段文本）合并：两者同时出现时
	// 取并集，而不是让其中一个静默覆盖另一个。
	ips := append([]string{}, body.IPAllowlist...)
	if body.AllowedIPs != nil {
		ips = append(ips, *body.AllowedIPs)
	}
	in.AllowIPs = ips

	expiresAt, err := parseAPIKeyExpiresAt(body.ExpiresAt, false)
	if err != nil {
		return APIKeyCreateInput{}, err
	}
	in.ExpiresAt = expiresAt
	return in, nil
}

// buildAPIKeyPatch 把更新请求体转换成增量 patch。
//
// 三态语义见 updateAPIKeyRequest 的注释。
func buildAPIKeyPatch(body updateAPIKeyRequest) (APIKeyPatch, error) {
	var patch APIKeyPatch

	if body.Name != nil {
		patch.Name = body.Name
	}
	if body.Scopes != nil {
		v := *body.Scopes
		patch.Scopes = &v
	} else if body.Mode != nil {
		// 只传 mode 时按模板展开（与创建一致的兼容口径）。
		template, ok := apiKeyScopesByMode[APIKeyScopeMode(strings.TrimSpace(*body.Mode))]
		if !ok {
			return APIKeyPatch{}, invalidField("mode", "只支持 read / readwrite")
		}
		v := append([]string{}, template...)
		patch.Scopes = &v
	}
	// IP 白名单：显式提交任一形态都视为「要改」；值为空即清空。
	if body.IPAllowlist != nil || body.AllowedIPs != nil {
		var ips []string
		if body.IPAllowlist != nil {
			ips = append(ips, *body.IPAllowlist...)
		}
		if body.AllowedIPs != nil {
			ips = append(ips, *body.AllowedIPs)
		}
		if ips == nil {
			ips = []string{}
		}
		patch.AllowIPs = &ips
	}
	if body.RateLimitPerMinute != nil {
		patch.RateLimitPerMinute = body.RateLimitPerMinute
	}
	if body.ExpiresAt != nil {
		expiresAt, err := parseAPIKeyExpiresAt(*body.ExpiresAt, true)
		if err != nil {
			return APIKeyPatch{}, err
		}
		patch.ExpiresAt = &expiresAt
	}
	return patch, nil
}

// parseAPIKeyExpiresAt 解析 RFC 3339 时间；空串 → nil（永不过期）。
//
// allowNilClear 区分「创建时未提供」（omitempty 后天然是空串）与
// 「更新时显式清空」——两者都返回 nil，但语义不同由调用方结构体承载，
// 这里不需要额外分支，保留参数只为让调用点自解释。
//
// **只接受 RFC 3339**：旧实现用 `Carbon::parse`，能接受 "2026-01-01"、
// "tomorrow"、"next monday" 等自由格式。放开到那种程度意味着要复刻一整套
// 自然语言解析，且解析结果依赖服务器时区；契约里该字段是 date-time。
func parseAPIKeyExpiresAt(raw string, allowNilClear bool) (*time.Time, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil, invalidField("expires_at", "必须是 RFC 3339 时间（如 2026-12-31T23:59:59Z）")
	}
	_ = allowNilClear
	utc := t.UTC()
	return &utc, nil
}
