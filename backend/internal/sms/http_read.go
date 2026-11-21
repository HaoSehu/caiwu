// sms 只读端点的 HTTP 层：模板与消息。
//
// # 为什么单独一个文件而不是塞进 http.go
//
// `api.go` 的 `Handler` 负责账户与签名（5 个端点），本文件负责模板与消息
// （7 个端点）。两者依赖完全不同：
//
//   - 账户/签名依赖 `AccountService` / `SignatureService`；
//   - 模板/消息只依赖一个共用的只读仓储 `SMSReadRepo`。
//
// 塞进一个 Handler 会让「只想用消息查询」的装配也必须构造账户服务，
// 而账户服务还需要余额读取器——一个用不上的依赖。分开后，
// 装配层可以按端点分组决定注入什么。
//
// # 响应形状
//
// 列表用 `httpx.NewPage`（分页 + links）；聚合与「平台模板」这类
// **不分页集合**用 `map[string]any{"data": views}`——它们没有 total/page
// 的概念，套分页信封会让客户端误以为还有下一页。
package sms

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
)

// ReadDeps 是模板与消息 handler 的依赖。
type ReadDeps struct {
	Templates  *TemplateReadService
	Messages   *MessageReadService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// ReadHandler 是模板与消息的 7 个只读端点。
type ReadHandler struct {
	templates  *TemplateReadService
	messages   *MessageReadService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewReadHandler 构造；任一依赖为 nil 即拒绝（fail-closed）。
func NewReadHandler(deps ReadDeps) (*ReadHandler, error) {
	switch {
	case deps.Templates == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: TemplateReadService 不能为 nil")
	case deps.Messages == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: MessageReadService 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &ReadHandler{
		templates:  deps.Templates,
		messages:   deps.Messages,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountClient 注册 7 条只读路由。
//
// **注册顺序有讲究**：`/templates/platform` 与 `/messages/aggregates`
// 必须排在同组的 `{id}` 路由之前。chi 的 radix 树对静态段优先，
// 所以顺序只影响可读性——但把静态段写在前面能让「这里有个保留字」
// 更显眼，避免以后有人加 `/messages/{id}` 时误以为 `aggregates` 是 ID。
func (h *ReadHandler) MountClient(r chi.Router) {
	r.Get("/client/sms/templates/platform", h.listPlatformTemplates)
	r.Get("/client/sms/templates", h.listTemplates)
	r.Get("/client/sms/templates/{id}", h.getTemplate)

	r.Get("/client/sms/messages/aggregates", h.messageAggregates)
	r.Get("/client/sms/messages", h.listMessages)
	r.Get("/client/sms/messages/{id}", h.getMessage)
	r.Get("/client/sms/messages/{id}/recipients", h.listRecipients)
}

// ── 模板 ──────────────────────────────────────────────────────────

func (h *ReadHandler) listTemplates(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.subject(w, r)
	if !ok {
		return
	}
	page, err := httpx.ParsePage(r, 20, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	views, total, err := h.templates.List(r.Context(), userID,
		r.URL.Query().Get("status"), page.Limit(), page.Offset())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, int(total), views, r))
}

// listPlatformTemplates 返回平台预留模板（不分页）。
func (h *ReadHandler) listPlatformTemplates(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.subject(w, r); !ok {
		return
	}
	views, err := h.templates.ListPlatform(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 不分页集合：直接给 data，不套分页信封。
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": views})
}

func (h *ReadHandler) getTemplate(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.subject(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	view, err := h.templates.Get(r.Context(), userID, id)
	if err != nil {
		errs.WriteProblem(w, r, mapSMSError(err, ErrTemplateNotFound))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

// ── 消息 ──────────────────────────────────────────────────────────

func (h *ReadHandler) listMessages(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.subject(w, r)
	if !ok {
		return
	}
	page, err := httpx.ParsePage(r, 20, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	from, to, err := parseTimeRange(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	views, total, err := h.messages.List(r.Context(), userID,
		r.URL.Query().Get("status"), from, to, page.Limit(), page.Offset())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, int(total), views, r))
}

func (h *ReadHandler) getMessage(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.subject(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	view, err := h.messages.Get(r.Context(), userID, id)
	if err != nil {
		errs.WriteProblem(w, r, mapSMSError(err, ErrMessageNotFound))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

func (h *ReadHandler) listRecipients(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.subject(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, 50, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	views, total, err := h.messages.ListRecipients(r.Context(), userID, id,
		page.Limit(), page.Offset())
	if err != nil {
		errs.WriteProblem(w, r, mapSMSError(err, ErrMessageNotFound))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, int(total), views, r))
}

// messageAggregates 返回按维度聚合的计数（不分页）。
func (h *ReadHandler) messageAggregates(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.subject(w, r)
	if !ok {
		return
	}
	from, to, err := parseRequiredTimeRange(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	views, err := h.messages.Aggregates(r.Context(), userID, from, to,
		r.URL.Query().Get("group_by"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"data": views})
}

// ── 辅助 ──────────────────────────────────────────────────────────

// subject 取当前用户 ID；失败时已写响应，返回 ok=false。
//
// 复用 `requireClientUserID`（与 api.go 的 Handler 同一实现）：
// 身份解析若有两份代码，迟早在「sub 为 0 该 403 还是 422」这类细节上分叉。
func (h *ReadHandler) subject(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	return requireClientUserID(w, r, h.claimsFrom)
}

// pathID 解析路径里的 `{id}`。
//
// 非法格式返回 422（不是 404）：这是**参数格式错误**，客户端应当修正请求，
// 而不是以为资源不存在。与 open 端的口径不同——那里为了不泄露 ID 是否
// 存在而统一 404；这里是已认证的会员端，参数错误应当明确告知。
func pathID(r *http.Request) (uint64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, "id"))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "路径参数 id 必须是正整数").
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	return id, nil
}

// parseTimeRange 解析可选的 from/to。
//
// 两者都缺省时返回 (nil, nil)：列表端点允许不传时间范围。
// 只传一个也合法（开区间）。
func parseTimeRange(r *http.Request) (from, to *time.Time, err error) {
	q := r.URL.Query()
	if v := q.Get("from"); v != "" {
		t, perr := time.Parse(time.RFC3339, v)
		if perr != nil {
			return nil, nil, errs.Newf(errs.CodePLTValidationFailed,
				"from 不是合法的 RFC3339 时间: %q", v).
				WithFields(errs.FieldError{Field: "from", Message: "需为 RFC3339 格式"})
		}
		from = &t
	}
	if v := q.Get("to"); v != "" {
		t, perr := time.Parse(time.RFC3339, v)
		if perr != nil {
			return nil, nil, errs.Newf(errs.CodePLTValidationFailed,
				"to 不是合法的 RFC3339 时间: %q", v).
				WithFields(errs.FieldError{Field: "to", Message: "需为 RFC3339 格式"})
		}
		to = &t
	}
	return from, to, nil
}

// parseRequiredTimeRange 解析必填的 from/to（聚合端点用）。
//
// **必须报 422 而不是回退到零值时间**：零值时间会变成 0001 年，
// 查询返回空结果，客户端会以为「这段时间没有数据」而不是「参数错了」。
func parseRequiredTimeRange(r *http.Request) (from, to time.Time, err error) {
	fs, ts := r.URL.Query().Get("from"), r.URL.Query().Get("to")
	if fs == "" || ts == "" {
		return time.Time{}, time.Time{}, errs.New(errs.CodePLTValidationFailed,
			"from 与 to 均为必填").
			WithFields(errs.FieldError{Field: "from", Message: "必填"})
	}
	from, err = time.Parse(time.RFC3339, fs)
	if err != nil {
		return time.Time{}, time.Time{}, errs.Newf(errs.CodePLTValidationFailed,
			"from 不是合法的 RFC3339 时间: %q", fs).
			WithFields(errs.FieldError{Field: "from", Message: "需为 RFC3339 格式"})
	}
	to, err = time.Parse(time.RFC3339, ts)
	if err != nil {
		return time.Time{}, time.Time{}, errs.Newf(errs.CodePLTValidationFailed,
			"to 不是合法的 RFC3339 时间: %q", ts).
			WithFields(errs.FieldError{Field: "to", Message: "需为 RFC3339 格式"})
	}
	return from, to, nil
}

// mapSMSError 把领域哨兵错误映射为 404。
//
// 哨兵以外的错误原样返回：仓储故障必须表现成 5xx，
// 而不是被误映射成「资源不存在」（那会让集成商以为数据丢了）。
func mapSMSError(err, sentinel error) error {
	if errors.Is(err, sentinel) {
		return errs.New(errs.CodePLTNotFound, "资源不存在")
	}
	return err
}
