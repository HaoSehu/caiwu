// 开放 API 的短信只读投影（消息批次 / 签名 / 资源包）。
//
// # 为什么复用 client 端的读服务
//
// `MessageReadService` / `SignatureService.ListOwn` / `PackageService.ListOwn`
// 都强制以 userID 限定范围，并且**已把内部 id 转成对外字符串、号码只给脱敏值**。
// 开放端点与会员端看到的是同一种数据，只是鉴权不同（HMAC vs JWT）——
// 因此直接复用，不另写一套查询（另写会漂移，例如漏掉「号码只下发脱敏值」）。
//
// # 与 client 端的一处差异
//
// client 端响应里有 `signature_id` / `template_id` 等内部 ID 字段。开放端
// **保留**它们：集成商需要用它们关联自己的发送记录，而它们本就是调用方
// 自己的 ID（不含他人信息）。这与「不下发他人 ID」的原则不冲突。
package sms

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// OpenSmsHandler 提供开放 API 的短信只读端点。
type OpenSmsHandler struct {
	messages   *MessageReadService
	signatures *SignatureService
	packages   *PackageService
}

// NewOpenSmsHandler 构造。三个读服务都必须存在（任一缺失该端点就没数据来源）。
func NewOpenSmsHandler(messages *MessageReadService, signatures *SignatureService,
	packages *PackageService) (*OpenSmsHandler, error) {
	switch {
	case messages == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: OpenSmsHandler 需要 MessageReadService")
	case signatures == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: OpenSmsHandler 需要 SignatureService")
	case packages == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: OpenSmsHandler 需要 PackageService")
	}
	return &OpenSmsHandler{messages: messages, signatures: signatures, packages: packages}, nil
}

// MountOpen 注册开放 API 的短信路由。
func (h *OpenSmsHandler) MountOpen(r chi.Router) {
	r.Get("/open/sms/messages", h.handleListMessages)
	r.Get("/open/sms/messages/{message_id}", h.handleGetMessage)
	r.Get("/open/sms/signatures", h.handleListSignatures)
	r.Get("/open/sms/packages", h.handleListPackages)
}

// openSmsUserID 取 HMAC 身份里的归属用户。
func openSmsUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	ident, ok := apauth.OpenIdentityFrom(r.Context())
	if !ok || ident.UserID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "鉴权上下文缺失"))
		return 0, false
	}
	return ident.UserID, true
}

// handleListMessages 处理 GET /open/sms/messages。
func (h *OpenSmsHandler) handleListMessages(w http.ResponseWriter, r *http.Request) {
	userID, ok := openSmsUserID(w, r)
	if !ok {
		return
	}
	req, err := httpx.ParsePage(r, openSmsDefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	list, total, err := h.messages.List(r.Context(), userID, "",
		nil, nil, req.PageSize, (req.Page-1)*req.PageSize)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(req, int(total), list, r))
}

// handleGetMessage 处理 GET /open/sms/messages/{message_id}。
func (h *OpenSmsHandler) handleGetMessage(w http.ResponseWriter, r *http.Request) {
	userID, ok := openSmsUserID(w, r)
	if !ok {
		return
	}
	raw := chi.URLParam(r, "message_id")
	id, err := parseUintParam(raw)
	if err != nil {
		// 非法格式与不存在同响应，避免探测「路径模式存在」。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "短信批次不存在"))
		return
	}
	view, err := h.messages.Get(r.Context(), userID, id)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIfSms(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

// handleListSignatures 处理 GET /open/sms/signatures。
func (h *OpenSmsHandler) handleListSignatures(w http.ResponseWriter, r *http.Request) {
	userID, ok := openSmsUserID(w, r)
	if !ok {
		return
	}
	req, err := httpx.ParsePage(r, openSmsDefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	page, err := h.signatures.ListOwn(r.Context(), userID, nil,
		int32(req.Page), int32(req.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(req, int(page.Total), page.Items, r))
}

// handleListPackages 处理 GET /open/sms/packages。
func (h *OpenSmsHandler) handleListPackages(w http.ResponseWriter, r *http.Request) {
	userID, ok := openSmsUserID(w, r)
	if !ok {
		return
	}
	req, err := httpx.ParsePage(r, openSmsDefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	page, err := h.packages.ListOwn(r.Context(), userID, int32(req.Page), int32(req.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(req, int(page.Total), page.Items, r))
}

// openSmsDefaultPageSize 是开放 API 短信列表的默认页大小。
const openSmsDefaultPageSize = 15

// parseUintParam 解析路径里的十进制 ID。
func parseUintParam(raw string) (uint64, error) {
	if raw == "" {
		return 0, errs.New(errs.CodePLTNotFound, "资源不存在")
	}
	var v uint64
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, errs.New(errs.CodePLTNotFound, "资源不存在")
		}
		v = v*10 + uint64(c-'0')
	}
	if v == 0 {
		return 0, errs.New(errs.CodePLTNotFound, "资源不存在")
	}
	return v, nil
}

// notFoundIfSms 把域内的「不存在」映射成 404。
//
// 开放端统一 404（与「不存在」同形），避免让集成商从状态码区分
// 「这个 ID 存在但不是你的」与「没有这个 ID」。
func notFoundIfSms(err error) error {
	if err == nil {
		return nil
	}
	if e := errs.As(err); e != nil && e.Code == errs.CodePLTNotFound {
		return err
	}
	return errs.New(errs.CodePLTNotFound, "短信批次不存在").WithCause(err)
}

// ── 业务发送（POST /open/sms/messages）────────────────────────────────

// openSendBody 是契约 `openSendSms` 的请求体。
type openSendBody struct {
	SignatureID  string   `json:"signature_id"`
	TemplateID   *string  `json:"template_id,omitempty"`
	PhoneNumbers []string `json:"phone_numbers"`
	Content      string   `json:"content"`
}

// MountOpenSend 注册业务发送路由。
//
// 与只读投影分开：它需要 `SendMessageService`（计费 + 投递），
// 而只读投影只需要读服务。装配时两者可能一个有一个没有。
func (h *OpenSmsHandler) MountOpenSend(r chi.Router, send *SendMessageService) {
	// **send 为 nil 时也要注册**：路由表里这条是 `wired=true`，
// 键缺失会让启动失败（键失配）。而「没配短信网关」是部署配置问题，
// 不是代码缺陷——应回 503 并说明缺什么，而不是让整个 API 起不来。
	if send == nil {
		r.Post("/open/sms/messages", func(w http.ResponseWriter, r *http.Request) {
			errs.WriteProblem(w, r, errs.New(errs.CodePLTNotImplemented,
				"业务发送未接入：需同时配置 SMS_GATEWAY_URL（上游网关）与 APP_KEY"+
					"（号码加密与哈希）。本请求未做任何修改。"))
		})
		return
	}
	// **不用 `r.With(...)` 注入**：`chi.Walk` 返回的是未套中间件的裸 handler，
	// 开放路由装配正是靠 Walk 取 handler（见 openapi_wiring.go 的 openRealHandlers），
	// 因此 context 注入在真实链路上会丢失（表现为「发送能力未装配」）。
	// 改为把 service 直接绑进闭包，不依赖中间件。
	r.Post("/open/sms/messages", func(w http.ResponseWriter, req *http.Request) {
		h.handleSendMessageWith(w, req, send)
	})
}

// sendCtxKey 是 context 里存 SendMessageService 的键。
type sendCtxKey struct{}

func withSendService(s *SendMessageService) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sendCtxKey{}, s)))
		})
	}
}

// handleSendMessage 处理 POST /open/sms/messages。
func (h *OpenSmsHandler) handleSendMessageWith(w http.ResponseWriter, r *http.Request,
	send *SendMessageService) {
	userID, ok := openSmsUserID(w, r)
	if !ok {
		return
	}
	if send == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotImplemented, "发送能力未装配"))
		return
	}

	var body openSendBody
	if err := httpx.DecodeJSON(w, r, &body, 1<<20); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	sigID, err := parseUintParam(body.SignatureID)
	if err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "signature_id 非法"))
		return
	}
	var tplID *uint64
	if body.TemplateID != nil && *body.TemplateID != "" {
		id, perr := parseUintParam(*body.TemplateID)
		if perr != nil {
			errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "template_id 非法"))
			return
		}
		tplID = &id
	}

	batchID, serr := send.Send(r.Context(), userID, SendMessageInput{
		SignatureID:    sigID,
		TemplateID:     tplID,
		PhoneNumbers:   body.PhoneNumbers,
		Content:        body.Content,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
	})
	if serr != nil {
		errs.WriteProblem(w, r, MapSendError(serr))
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{
		"id":     formatOpenID(batchID),
		"status": "accepted",
	})
}

// MapSendError 把发送错误翻成对外的 HTTP 语义。
//
// 三类不同的用户动作：资源/余额不足是 409（充值或买包），账户停用是 403，
// 签名/模板未审核是 422（去提审）。混成 500 只会让人来问。
func MapSendError(err error) error {
	switch {
	case errors.Is(err, ErrIdempotencyConflict):
		// 契约 409：同一 Idempotency-Key 用于了不同内容。这是调用方错误
		// （重试时改了内容），不是服务故障——不映射就会归一成 500。
		return errs.New(errs.CodeFINIdempotencyConflict,
			"同一 Idempotency-Key 已用于不同的请求内容").WithCause(err)
	case errors.Is(err, ErrInsufficientBalance), errors.Is(err, ErrNoPackAndPaygDisabled):
		return errs.New(errs.CodeFINInsufficientBalance, "短信条数不足，请充值或购买资源包").WithCause(err)
	case errors.Is(err, ErrAccountNotReady):
		return errs.New(errs.CodeIDNForbidden, "短信账户不可用").WithCause(err)
	case errors.Is(err, ErrSignatureNotApproved):
		return errs.New(errs.CodePLTValidationFailed, "签名未通过审核").WithCause(err)
	case errors.Is(err, ErrTemplateNotApproved):
		return errs.New(errs.CodePLTValidationFailed, "模板未通过审核").WithCause(err)
	default:
		return err
	}
}

// formatOpenID 把内部 ID 转成对外字符串。
func formatOpenID(v uint64) string { return strconv.FormatUint(v, 10) }
