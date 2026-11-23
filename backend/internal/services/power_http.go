package services

// 电源动作与密码重置的 HTTP 层。
//
// # 为什么不并入 http.go 的 MountClient
//
// `cmd/api/routes.go` 的 `apiRoutes` 表是路由的**唯一清单**，装配完成后
// `verifyRouteTable` 会用 chi.Walk 双向核对，漂移即启动失败。本批硬规则
// 禁止改 `cmd/api/routes.go`，因此两条新路由放进独立的 `MountClientPower`：
// 协调者把两条表行补进 `apiRoutes`（`wired=true`）并调用本方法后即可上线。
// 在此之前，若误把这两条挂进 `MountClient`，进程会在启动期 panic。
//
// # 状态码口径
//
//   - 202：电源动作已受理（**不代表已完成**，前端继续轮询 power_state）；
//   - 200：改密完成，新密码明文只在此响应中出现一次；
//   - 409：同服务已有电源动作在执行 / 服务状态不允许；
//   - 422：action 非法、密码长度非法、缺 Idempotency-Key、上游拒绝请求；
//   - 502：上游不可达（网络/超时/5xx）；
//   - 503：插件目标未配置（服务没有上游绑定、绑定缺 base_url）；
//   - 500：凭据取不到、证据链写入失败等**我方**问题。
//
// 502/503 的码值放在本文件：`platform/errs` 没有这两个状态码的登记，而本批
// 不得改 platform（与 upstream/http_extra.go 的 `CodeUPSRemoteUnavailable`、
// plugin/http.go 的 `CodePLGDomainConflict` 同一做法）。协调者把码登记进
// `errs` 后，删除本地常量即可。

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// 本域的两个「状态码未在 errs 登记」的业务码。
const (
	// CodeSVCUpstreamNotConfigured 表示服务的上游插件目标未配置（503）。
	CodeSVCUpstreamNotConfigured errs.Code = "SVC_UPSTREAM_NOT_CONFIGURED"
	// CodeSVCUpstreamUnavailable 表示上游插件不可达（502）。
	CodeSVCUpstreamUnavailable errs.Code = "SVC_UPSTREAM_UNAVAILABLE"
)

// powerBodyLimit 是电源动作请求体上限（一个短枚举）。
const powerBodyLimit int64 = 2 << 10

// passwordResetBodyLimit 是改密请求体上限（username + password）。
const passwordResetBodyLimit int64 = 8 << 10

// PowerHandlerDeps 是这两个端点 handler 的依赖集合。
//
// 全部必填（fail-closed）：缺任一项都属于装配错误。
type PowerHandlerDeps struct {
	Power         *PowerUseCase
	PasswordReset *PasswordResetUseCase
	ClaimsFrom    func(ctx context.Context) (*authz.Claims, bool)
}

// PowerHandler 承载电源动作与改密两个端点。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewPowerHandler 构造。
type PowerHandler struct {
	power         *PowerUseCase
	passwordReset *PasswordResetUseCase
	claimsFrom    func(ctx context.Context) (*authz.Claims, bool)
	// resolver 决定「本次操作的归属用户」从哪来（JWT 或 HMAC）。
	// nil 时回落 claimsFrom（会员端默认）。
	resolver      UserResolver
}

// NewPowerHandler 构造。
func NewPowerHandler(deps PowerHandlerDeps) (*PowerHandler, error) {
	switch {
	case deps.Power == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.Power 不能为 nil（handler 装配缺失）")
	case deps.PasswordReset == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.PasswordReset 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &PowerHandler{
		power:         deps.Power,
		passwordReset: deps.PasswordReset,
		resolver:      ClaimsUserResolver(deps.ClaimsFrom),
		claimsFrom:    deps.ClaimsFrom,
	}, nil
}

// MountClientPower 注册电源/改密路由（装配层负责套 requireAuth(client)）。
//
// 与 `MountClient` 分开的理由见文件头。
func (h *PowerHandler) MountClientPower(r chi.Router) {
	r.Post("/client/services/{id}/power_actions", h.handleCreatePowerAction)
	r.Post("/client/services/{id}/password_resets", h.handleResetPassword)
}

// ── 电源动作 ───────────────────────────────────────────────────────────

// powerActionRequest 是 POST /client/services/{id}/power_actions 的请求体。
//
// `Action` 用值类型并显式判空：契约 required，缺字段与空串都该 422。
type powerActionRequest struct {
	Action string `json:"action"`
}

// handleCreatePowerAction 执行电源动作。
func (h *PowerHandler) handleCreatePowerAction(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 幂等键先于 body 校验：缺键是变更类动作的第一道门。
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body powerActionRequest
	if derr := httpx.DecodeJSON(w, r, &body, powerBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	op, err := h.power.Execute(r.Context(), &PowerInput{
		ServiceID:      id,
		UserID:         userID,
		Action:         body.Action,
		IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Accepted(w, newOperatingDTO(op))
}

// serviceOperationDTO 是契约 `ServiceOperation` 的对外表示。
type serviceOperationDTO struct {
	ID         string  `json:"id"`
	Action     string  `json:"action"`
	Status     string  `json:"status"`
	Actor      string  `json:"actor"`
	Message    *string `json:"message"`
	StartedAt  *string `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
	CreatedAt  string  `json:"created_at"`
}

// newOperatingDTO 映射受理回执。
//
// ID 对外是十进制字符串（避免 JS 精度丢失），时间 RFC 3339。
func newOperatingDTO(op *ServiceOperation) serviceOperationDTO {
	return serviceOperationDTO{
		ID:         strconv.FormatUint(op.ID, 10),
		Action:     op.Action,
		Status:     op.Status,
		Actor:      op.Actor,
		Message:    op.Message,
		StartedAt:  formatTimePtr(op.StartedAt),
		FinishedAt: formatTimePtr(op.FinishedAt),
		CreatedAt:  op.CreatedAt.UTC().Format(timeRFC3339),
	}
}

// ── 密码重置 ───────────────────────────────────────────────────────────

// passwordResetRequest 是 POST /client/services/{id}/password_resets 的请求体。
type passwordResetRequest struct {
	Username string `json:"username"`
	// Password 留空表示由服务端生成（契约原文）。用值类型即可：
	// 「没传」与「传了空串」在契约里语义相同。
	Password string `json:"password"`
}

// passwordResetDTO 是改密的对外表示（明文只出现一次）。
type passwordResetDTO struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// handleResetPassword 重置服务密码。
func (h *PowerHandler) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body passwordResetRequest
	if derr := httpx.DecodeJSON(w, r, &body, passwordResetBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	res, err := h.passwordReset.Reset(r.Context(), &PasswordResetInput{
		ServiceID:      id,
		UserID:         userID,
		Username:       body.Username,
		Password:       body.Password,
		IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 明文密码**不进日志、不进缓存头**：响应体是它唯一的出口。
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, passwordResetDTO{Username: res.Username, Password: res.Password})
}

// ── 身份 ───────────────────────────────────────────────────────────────

// clientUserID 从 claims 解析当前会员 ID（与 http.go 共用同一实现）。
func (h *PowerHandler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	// 开放端在挂载时把解析器注入 context（只影响本次请求，
	// 不会把 client 端连带切成 HMAC 身份）。
	if res := resolverFrom(r.Context()); res != nil {
		return res(w, r)
	}
	if h.resolver != nil {
		return h.resolver(w, r)
	}
	return requireClientUserID(w, r, h.claimsFrom)
}

// ── 错误映射 ───────────────────────────────────────────────────────────

// writeError 把用例错误映射为 RFC 9457 problem+json。
//
// 顺序即优先级：并发冲突 → 上游配置/故障 → 域哨兵（404/422/409）→ 其余 500。
func (h *PowerHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrActionInProgress):
		errs.WriteProblem(w, r, errStateConflict("该服务已有电源动作在执行，请稍后再试"))
	case errors.Is(err, ErrUpstreamNotConfigured),
		errors.Is(err, plugincall.ErrPluginNotConfigured):
		writeProblemWithStatus(w, r,
			errs.New(CodeSVCUpstreamNotConfigured,
				"该服务未配置可用的上游插件（缺少上游绑定或 base_url），请联系运维核对").
				WithCause(err),
			http.StatusServiceUnavailable, "上游插件未配置")
	case errors.Is(err, plugincall.ErrUpstreamUnavailable):
		writeProblemWithStatus(w, r,
			errs.New(CodeSVCUpstreamUnavailable,
				"上游插件暂不可达（网络/超时/上游 5xx），请稍后重试").
				WithCause(err),
			http.StatusBadGateway, "上游插件不可达")
	case errors.Is(err, plugincall.ErrUpstreamRejected):
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTValidationFailed,
				"上游插件拒绝了请求（通常为参数或实例状态不匹配）").WithCause(err))
	case errors.Is(err, plugincall.ErrCredentialUnavailable):
		// 凭据解密失败是**我方**配置问题：对外 500 且不外泄细节。
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTInternal, "上游凭据不可用").WithCause(err))
	default:
		// 域哨兵（ErrServiceNotFound / ErrNotOwned → 404）与已登记业务错误。
		errs.WriteProblem(w, r, translateErr(err))
	}
}

// writeProblemWithStatus 按指定状态码输出 problem+json。
//
// 与 plugin/http.go、upstream/http_extra.go 的同名函数重复是**有意的**：
// 域之间不得互相 import，而把它提到 platform 需要改 platform（不在本批范围）。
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

// 时间格式：契约（OpenAPI `format: date-time`）要求 RFC 3339。
const timeRFC3339 = time.RFC3339
