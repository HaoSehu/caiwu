// verification_http.go —— 会员实名认证的 HTTP 适配层。
//
// 职责边界与本域 http.go 完全一致：**解析请求 → 调服务 → 写响应**。
// 这里不判状态机、不算免费额度、不拼 SQL：
//
//   - 「已认证 / 进行中会话 / 终态不可关闭」由 verification_service.go 判定；
//   - 「会话属于当前用户」由仓储的 `(user_id, id)` 条件保证；
//   - 金额是 int64 分，DTO 原样输出（openapi `Money` = integer）。
//
// # 身份来源
//
// 六个端点全部要求 client 令牌：用户 ID **只从 claims 取**
// （`VerificationHandler.clientUserID`），绝不读查询参数或请求体里的 `user_id`。
// 请求体由 `httpx.DecodeJSON` 解析，未知字段（含误传的 user_id）会被直接
// 拒绝成 422，而不是静默忽略。
//
// # 越权与不存在的同形处理
//
// 按 ID 的会话端点对「不存在」与「不属于当前用户」都返回 **404**
// （`PLT_NOT_FOUND`），不返回 403——后者会泄露「这条会话存在」。
//
// # 为什么是独立的 VerificationHandler，而不是往 identity.Handler 加方法
//
// `identity.Handler` 的依赖集合由 `HandlerDeps` 固定（http.go），新增依赖
// 会改动 http.go 与全部既有测试的装配。实名认证是一个可独立开关的能力
// （与 API 密钥先例一致：repo 未接线时不挂路由），把依赖收在自己的构造器里，
// 装配层可以「有就挂、没有就不挂」，不必为了启用它去改 http.go。
//
// # 路由挂载
//
// 本文件提供 `VerificationHandler.MountClient`。当前批次按任务边界**不改**
// cmd/api/routes.go，接线由主协调者统一完成。
package identity

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/idempotency"
)

// maxVerificationBodyLimit 是创建会话请求体的上限。
//
// 字段合计远小于 2KB（姓名 64 + 证件号 64 + 公司 128 + 手机 32 字符），
// 4KB 留足多字节编码余量；更大的体积只可能是攻击流量。
const maxVerificationBodyLimit = 4 << 10

// 路由路径（相对 /api/v1，与 openapi 路径逐字一致）。
const (
	verificationPath           = "/client/verification"
	verificationFeeConfigPath  = "/client/verification/fee_config"
	verificationSessionsPath   = "/client/verification/sessions"
	verificationSessionByID    = "/client/verification/sessions/{id}"
	verificationSessionRestart = "/client/verification/sessions/{id}/restart"
	verificationSessionClose   = "/client/verification/sessions/{id}/close"
	// verificationSessionLocationPfx 是新建会话的 Location 前缀。
	verificationSessionLocationPfx = "/api/v1" + verificationSessionsPath + "/"
)

// VerificationHandlerDeps 是实名认证 HTTP 层的依赖集合。
//
// 全部非 nil：缺任何一环都应启动失败，而不是运行时降级。
type VerificationHandlerDeps struct {
	// Flow 是会话生命周期用例层。
	Flow *VerificationFlowService
	// ClaimsFrom 读取中间件写入 context 的已校验 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// VerificationHandler 是实名认证端点的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewVerificationHandler 构造。
type VerificationHandler struct {
	flow       *VerificationFlowService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewVerificationHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewVerificationHandler(deps VerificationHandlerDeps) (*VerificationHandler, error) {
	switch {
	case deps.Flow == nil:
		return nil, errors.New("identity: VerificationHandlerDeps.Flow 不能为 nil（否则实名端点无实现）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("identity: VerificationHandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &VerificationHandler{flow: deps.Flow, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClient 注册会员端实名认证路由。
//
// 装配层必须在**已套 requireAuth(manager, authz.TypClient)** 的分组上调用。
// 不要挂到公开路由组：实名状态与证件掩码是账户隐私。
func (h *VerificationHandler) MountClient(r chi.Router) {
	r.Get(verificationPath, h.handleGetVerification)
	r.Get(verificationFeeConfigPath, h.handleGetFeeConfig)
	r.Post(verificationSessionsPath, h.handleCreateSession)
	r.Get(verificationSessionByID, h.handleGetSession)
	r.Post(verificationSessionRestart, h.handleRestartSession)
	r.Post(verificationSessionClose, h.handleCloseSession)
}

// ── DTO ─────────────────────────────────────────────────────────────────

// verificationStatusDTO 对齐 openapi `VerificationStatus`。
//
// 可选字段**显式输出 null**（不带 omitempty）：openapi 声明为
// `type: [string, 'null']`，前端按「字段存在 + 值为 null」判定。
type verificationStatusDTO struct {
	Verified        bool    `json:"verified"`
	CustomerType    string  `json:"customer_type"`
	RealNameMasked  *string `json:"real_name_masked"`
	IDNumberMasked  *string `json:"id_number_masked"`
	CompanyName     *string `json:"company_name"`
	VerifiedAt      *string `json:"verified_at"`
	LatestSessionID *string `json:"latest_session_id"`
}

// newVerificationStatusDTO 把领域快照映射为响应体。
func newVerificationStatusDTO(p *VerificationProfile) verificationStatusDTO {
	dto := verificationStatusDTO{
		Verified:       p.Verified,
		CustomerType:   string(p.CustomerType),
		RealNameMasked: p.RealNameMasked,
		IDNumberMasked: p.IDNumberMasked,
		CompanyName:    p.CompanyName,
		VerifiedAt:     formatTimePtr(p.VerifiedAt),
	}
	if p.LatestSessionID != nil {
		id := idString(*p.LatestSessionID)
		dto.LatestSessionID = &id
	}
	return dto
}

// verificationFeeConfigDTO 对齐 openapi `VerificationFeeConfig`。
type verificationFeeConfigDTO struct {
	FeeCents  int64  `json:"fee_cents"`
	Currency  string `json:"currency"`
	FreeQuota int    `json:"free_quota"`
	Provider  string `json:"provider,omitempty"`
}

// verificationSessionDTO 对齐 openapi `VerificationSession`。
//
// `fee_cents` 用 `omitempty`：Money 为整数，0 值省略（与 spec 一致）。
type verificationSessionDTO struct {
	ID           string  `json:"id"`
	Status       string  `json:"status"`
	Provider     string  `json:"provider,omitempty"`
	RedirectURL  *string `json:"redirect_url"`
	FeeCents     int64   `json:"fee_cents,omitempty"`
	InvoiceID    *string `json:"invoice_id"`
	RejectReason *string `json:"reject_reason"`
	CreatedAt    string  `json:"created_at"`
	FinishedAt   *string `json:"finished_at"`
}

// newVerificationSessionDTO 把会话映射为响应体。
func newVerificationSessionDTO(s *VerificationSession) verificationSessionDTO {
	dto := verificationSessionDTO{
		ID:           idString(s.ID),
		Status:       string(s.Status),
		Provider:     s.Provider,
		RedirectURL:  s.RedirectURL,
		FeeCents:     s.FeeCents,
		RejectReason: s.RejectReason,
		CreatedAt:    formatRFC3339(s.CreatedAt),
		FinishedAt:   formatTimePtr(s.FinishedAt),
	}
	if s.InvoiceID != nil {
		id := idString(*s.InvoiceID)
		dto.InvoiceID = &id
	}
	return dto
}

// verificationCreateRequest 是创建会话的请求体（openapi
// `clientCreateVerificationSession`）。
//
// 字段名用 snake_case；**没有 user_id**——身份只来自 claims。
type verificationCreateRequest struct {
	CustomerType string `json:"customer_type"`
	RealName     string `json:"real_name"`
	IDNumber     string `json:"id_number"`
	CompanyName  string `json:"company_name"`
	ContactPhone string `json:"contact_phone"`
}

// ── Handlers ────────────────────────────────────────────────────────────

// handleGetVerification 处理 GET /client/verification。
func (h *VerificationHandler) handleGetVerification(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	profile, err := h.flow.Verification(r.Context(), userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newVerificationStatusDTO(profile))
}

// handleGetFeeConfig 处理 GET /client/verification/fee_config。
//
// 仍要求 client 身份（openapi 该 operation 未标 security: []）：
// 收费配置是业务参数，公开出去等于把定价暴露给匿名爬虫。
func (h *VerificationHandler) handleGetFeeConfig(w http.ResponseWriter, r *http.Request) {
	if _, err := h.clientUserID(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	cfg, err := h.flow.FeeConfig(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, verificationFeeConfigDTO{
		FeeCents:  cfg.FeeCents,
		Currency:  cfg.Currency,
		FreeQuota: cfg.FreeQuota,
		Provider:  cfg.Provider,
	})
}

// handleCreateSession 处理 POST /client/verification/sessions。
//
// 成功 201 + `Location`（API-DESIGN §1.1：创建必须附 Location）。
// 幂等重放返回 200（不是 201）：本次没有新建资源，另附
// `Idempotent-Replay: true`。
func (h *VerificationHandler) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	key := strings.TrimSpace(r.Header.Get(idempotency.KeyHeader))
	if verr := idempotency.ValidateKey(key); verr != nil {
		h.writeError(w, r, verr)
		return
	}

	var body verificationCreateRequest
	if err := httpx.DecodeJSON(w, r, &body, maxVerificationBodyLimit); err != nil {
		h.writeError(w, r, err)
		return
	}

	created, replay, err := h.flow.CreateSession(r.Context(), userID,
		&CreateVerificationSessionInput{
			CustomerType:   CustomerType(body.CustomerType),
			RealName:       body.RealName,
			IDNumber:       body.IDNumber,
			CompanyName:    body.CompanyName,
			ContactPhone:   body.ContactPhone,
			IdempotencyKey: key,
		})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	dto := newVerificationSessionDTO(created)
	location := verificationSessionLocationPfx + dto.ID
	if replay {
		w.Header().Set(idempotency.ReplayHeader, "true")
		httpx.WriteJSON(w, http.StatusOK, dto)
		return
	}
	httpx.Created(w, location, dto)
}

// handleGetSession 处理 GET /client/verification/sessions/{id}。
func (h *VerificationHandler) handleGetSession(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	sessionID, err := verificationPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	session, err := h.flow.Session(r.Context(), userID, sessionID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newVerificationSessionDTO(session))
}

// handleRestartSession 处理 POST /client/verification/sessions/{id}/restart。
//
// 成功 202（异步受理）：重启只是新建了一条会话，真正的认证仍由
// 第三方渠道异步完成（openapi 该 operation 的响应码即 202）。
func (h *VerificationHandler) handleRestartSession(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	sessionID, err := verificationPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	session, err := h.flow.RestartSession(r.Context(), userID, sessionID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	dto := newVerificationSessionDTO(session)
	w.Header().Set("Location", verificationSessionLocationPfx+dto.ID)
	httpx.Accepted(w, dto)
}

// handleCloseSession 处理 POST /client/verification/sessions/{id}/close。
func (h *VerificationHandler) handleCloseSession(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	sessionID, err := verificationPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.flow.CloseSession(r.Context(), userID, sessionID); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ── 身份与错误映射 ──────────────────────────────────────────────────────

// clientUserID 返回 client 端当前用户 ID。
//
// 与 `Handler.clientUserID` 同语义（缺失 claims → 401；角色不符 → 403；
// 主体非法 → 403），但不复用其方法：那个是本类型的兄弟类型上的私有方法。
// 把这条规则写两遍是可接受的——它只有 8 行，而跨类型的复用需要把
// `Handler` 抽出一个基类，代价更大。
func (h *VerificationHandler) clientUserID(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, detailMissingAuth)
	}
	if terr := authz.RequireType(c, authz.TypClient); terr != nil {
		return 0, terr
	}
	id, err := parseSubjectID(c)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// writeError 把服务层错误映射为 RFC 9457 problem+json。
//
// 与 `Handler.writeError` 同口径：业务错误按其错误码原样输出；
// 会员不存在 → 404。所有出口都经 errs.WriteProblem，禁止手写错误 JSON。
func (h *VerificationHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrUserNotFound), errors.Is(err, ErrVerificationSessionNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "资源不存在").WithCause(err))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// parseSubjectID 把 claims.sub 解析为 uint64 用户 ID（0 视为非法）。
func parseSubjectID(c *authz.Claims) (uint64, error) {
	if c == nil {
		return 0, errs.New(errs.CodeIDNForbidden, errorDetailBadSubject)
	}
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, errorDetailBadSubject)
	}
	return id, nil
}

// verificationPathID 解析路径参数 `{id}`（正整数）。
func verificationPathID(r *http.Request) (uint64, error) {
	return positiveUint64(chi.URLParam(r, pathParamID), pathParamID)
}

// ── 辅助 ────────────────────────────────────────────────────────────────

// formatRFC3339 格式化时间（UTC，RFC 3339）。
//
// 不能复用 formatTimePtr：它接受 *time.Time；本函数用于非可空字段。
func formatRFC3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// 契约差异记录（**有意为之，必须同步给主协调者**）：
//
// openapi 对 create（clientCreateVerificationSession）与 restart/close 的
// 冲突响应声明的是 409，而本实现的冲突（已完成认证 / 已有进行中会话 /
// 终态不可关闭）返回 422；越权（404）已对齐。当前 `internal/platform/errs`
// 的错误码表**没有通用 409 码**（409 只挂在 FIN_*/BIL_*/CAT_*/UPS_* 等
// 域专属码上），而规范禁止借用其它域的错误码（「禁止把下游错误包成上游
// 错误码」）。因此冲突统一落在 `PLT_VALIDATION_FAILED`（422）。
//
// 收敛方式（需主协调者决策，二选一）：
//  1. 在 errs 增加通用码 `CodePLTConflict`(409) 并保持 openapi 的 409；
//  2. 保持 422，把 openapi 的冲突响应改为 UnprocessableEntity。
//
// 在任一决策落地前，前端应按 4xx 统一处理冲突，而不是硬判 409。
