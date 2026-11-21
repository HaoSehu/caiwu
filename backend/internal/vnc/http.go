// http.go —— VNC 票券兑换的 HTTP 适配层。
//
// 职责边界：**解析请求 → 调服务 → 写响应**。这里不判一次性、不算归属、
// 不碰存储；那些在 `store.go` 里。
//
// # 状态码口径（与契约 `clientRedeemVncTicket` 逐条对应）
//
//	200  兑换成功（VncConnection）
//	401  缺少认证信息
//	403  会员令牌端不符（admin 令牌混入）
//	404  票券不存在 / 非当前会员 / 形状不合法
//	410  票券曾签发但已过期或已被兑换
//	500  存储故障 / 载荷损坏
//
// # 为什么 404 覆盖「形状不合法」
//
// 形状校验（长度、字符集）是**便宜的拒绝**，但它不区分「格式错」与「不存在」。
// 若形状错报 422，攻击者就能用状态码差异探测「哪些字符串曾是合法票券的形态」
// ——虽然用处不大，但没有任何理由泄露这个区分，而 404 对客户端同样可操作
// （「重新获取一张票」）。
//
// # 安全响应头
//
// 200 必须带 `Cache-Control: no-store`：响应体里的 `token` 是一次性会话凭据，
// 浏览器历史、共享代理与前端缓存都不应留存。与 services 的取票端点同口径。
package vnc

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
)

// pathParamTicket 是 chi 路由里的票券参数名（与契约 `{ticket}` 一致）。
const pathParamTicket = "ticket"

// HandlerDeps 是兑换 handler 的依赖。
type HandlerDeps struct {
	// Redeem 必填。
	Redeem *RedeemService
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 VNC 兑换的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	redeem     *RedeemService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps HandlerDeps) (*Handler, error) {
	switch {
	case deps.Redeem == nil:
		return nil, errors.New("vnc: HandlerDeps.Redeem 不能为 nil（否则兑换无实现）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("vnc: HandlerDeps.ClaimsFrom 不能为 nil（否则无法确认票券归属）")
	}
	return &Handler{redeem: deps.Redeem, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClient 注册会员端路由（装配层负责套 requireAuth(manager, authz.TypClient)）。
//
// ⚠️ 协调者收口时三处一起改，缺任一处 `verifyRouteTable` 会在启动期 panic：
//
//  1. `cmd/api/routes.go` 的 `apiRoutes` 增加
//     `{http.MethodGet, "/client/vnc_tickets/{ticket}", authClient, "vnc", true, ""}`；
//  2. `mountAPIRoutes` 的会员端分组调用 `handlers.vnc.MountClient(r)`；
//  3. `probeCovered` 里同样调用一次。
//
// 另外 `api/openapi.yaml` 的 `clientRedeemVncTicket` 需改成 `x-implemented: true`
// （本批禁改 spec，由协调者统一收口）。
func (h *Handler) MountClient(r chi.Router) {
	r.Get("/client/vnc_tickets/{ticket}", h.handleRedeem)
}

// vncConnectionDTO 是 200 的响应体（契约 `VncConnection`）。
type vncConnectionDTO struct {
	RelayURL  string `json:"relay_url"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// handleRedeem 处理 GET /client/vnc_tickets/{ticket}。
//
// 顺序：鉴权 → 票券参数 → 兑换服务。
//
// 鉴权在最前：401/403 不能被任何后续错误掩盖，否则未认证调用方能靠错误码
// 差异探测路由是否存在。
func (h *Handler) handleRedeem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.clientUserID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	conn, err := h.redeem.Redeem(ctx, &RedeemRequest{
		Ticket: chi.URLParam(r, pathParamTicket),
		UserID: userID,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	// 一次性会话凭据：任何缓存都不应留存。
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, vncConnectionDTO{
		RelayURL:  conn.RelayURL,
		Token:     conn.Token,
		ExpiresAt: conn.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// clientUserID 返回会员端当前用户 ID（只从 claims 取）。
//
// 先校验令牌端（防止装配层漏套中间件时 admin 令牌混入），再解析 subject。
// 解析失败一律 403，**不得回退到 0**（0 在域层会被当成「无身份」）。
func (h *Handler) clientUserID(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	if terr := authz.RequireType(c, authz.TypClient); terr != nil {
		return 0, terr
	}
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID")
	}
	return id, nil
}

// writeError 把域错误映射为 RFC 9457 problem+json。
//
// 映射表：
//
//	ErrTicketNotFound      → 404（不存在、形状不合法、非本人，三者同形）
//	ErrTicketOwnerMismatch → 404（越权与不存在同形，硬规则）
//	ErrTicketGone          → 410（**不是** 404：客户端应重新获取而不是怀疑路径）
//	ErrTicketCorrupt       → 500（我们自己写坏了，必须让监控看到）
//	其余                    → errs.From 归一（存储故障 → 500）
//
// 410 走 `errs.Problem` 手工构造 + `errs.WriteProblem` 之外的出口：
// 错误码表里没有 410，`errs.WriteProblem` 会把未登记的码归一成 500。
// 这里沿用 `internal/upstream/http.go` 的 `writeProblemWithStatus` 先例
// （码值放本地、响应体仍用导出的 `errs.Problem`，不手写 JSON）。
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrTicketGone):
		writeProblemWithStatus(w, r, http.StatusGone, "票据已过期或已使用",
			"该 VNC 票据已过期或已被使用，请返回控制台重新获取")
		return
	case errors.Is(err, ErrTicketNotFound), errors.Is(err, ErrTicketOwnerMismatch):
		// **越权与不存在同形**：403 会泄露「这张票券确实存在过」。
		// 票券是 256 bit 随机值，枚举不可行；同形处理因此不削弱可用性。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "票据不存在或已失效"))
		return
	case errors.Is(err, ErrTicketCorrupt):
		// 500：载荷损坏是我方缺陷（写入形状与读取形状不一致），
		// 报 404 会让它长期无人发现。
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTInternal, "票据载荷损坏").WithCause(err))
		return
	}
	errs.WriteProblem(w, r, errs.From(err))
}

// localCodeTicketGone 是 410 的业务码（错误码表暂无 410 条目）。
//
// 为什么在域内定义而不是改 `platform/errs`：本批的写入范围不含 platform 层；
// 且错误码表要求「每个码唯一映射一个状态码」，加一个 410 码需要同时评估
// 是否与 `PLT_NOT_FOUND`（404）的语义边界冲突。协调者决定登记后，删除本常量
// 与 writeProblemWithStatus 的调用即可。
const localCodeTicketGone errs.Code = "VNC_TICKET_GONE"

// writeProblemWithStatus 用**指定状态码**输出 problem+json。
//
// 与 `internal/upstream/http.go` 的同名函数逐字同形（那是对「错误码表里没有的
// 状态码」的既有做法）：响应体仍是导出的 `errs.Problem`，只是状态码由调用方
// 给定——未登记的码经 `errs.WriteProblem` 会被归一成 500。
func writeProblemWithStatus(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	code := localCodeTicketGone
	p := errs.Problem{
		Type:      errs.ProblemTypeBase + "/" + strings.ToLower(strings.ReplaceAll(string(code), "_", "-")),
		Title:     title,
		Status:    status,
		Detail:    detail,
		Instance:  r.URL.Path,
		Code:      code,
		RequestID: errs.RequestIDFromContext(r.Context()),
	}

	attrs := []any{
		slog.String("code", string(code)),
		slog.Int("status", status),
		slog.String("path", r.URL.Path),
		slog.String("request_id", p.RequestID),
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
