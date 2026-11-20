package identity

// 会员 API 密钥（开放 API 的签名凭据）的 HTTP 层。
//
// # 与本文件之外的分层关系
//
// 表 `identity_api_keys` 存两样东西：对外公开的 `api_id`（AKID + base62）
// 与 `secret_ciphertext`（密文）。**密文永不出库**——列表查询里就不选它，
// 创建接口也只在响应中返回一次明文，之后无法取回。
//
// # 为什么创建端点暂未实现
//
// 创建需要「生成密钥对 + 加密落库」，依赖 `platform/secrets` 的 cw1 信封
// 与密钥管理（尚未在 Go 侧实现）。硬做一个明文落库的版本，等于把密文列
// 降级成摆设——迁移里的 CHECK 约束也就失去意义。因此本文件只实现
// 读取与状态切换（禁用/启用），创建留 TODO 并返回明确的 501。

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
	ID        uint64
	UserID    uint64
	Name      string
	ApiID     string
	SecretHint string
	Scopes    json.RawMessage
	// AllowedIPs 逗号/换行分隔的 IP 白名单；空串表示不限制。
	AllowedIPs        string
	RateLimitPerMinute uint16
	ExpiresAt         *time.Time
	LastUsedAt        *time.Time
	DisabledAt        *time.Time
	CreatedAt         *time.Time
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

	now := time.Now().UTC()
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

// handleCreateAPIKey 创建密钥（暂未实现）。
//
// 返回 501 而不是 500：这是**已知的能力缺口**，不是故障。客户端据此
// 展示「暂不支持」，而不是按 500 无限重试。实现前提是 platform/secrets
// 的 cw1 信封与密钥管理落地。
func (h *Handler) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	h.writeError(w, r, errs.New(errs.CodePLTNotFound,
		"创建 API 密钥尚未实现：需要密钥加密能力（platform/secrets）"))
}
