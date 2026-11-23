package services

// VNC 票据与 NAT 转发规则的 HTTP 层。
//
// # 为什么不并入 http.go 的 MountClient
//
// 与 power_http.go 同一理由：`cmd/api/routes.go` 的 `apiRoutes` 表是路由的
// **唯一清单**，装配后 `verifyRouteTable` 用 chi.Walk 双向核对，漂移即启动
// 失败。本批硬规则禁止改 `cmd/api/routes.go`，因此这四条路由放进独立的
// `MountClientVncNat`：协调者把四条表行补进 `apiRoutes`（wired=true）并调用
// 本方法即可上线。在此之前若误挂进 `MountClient`，进程会在启动期 panic。
//
// # 状态码口径
//
//   - 200：取票成功 / 规则列表 / 规则列表（删除后不再返回规则，走 204）；
//   - 201：规则已创建（附 Location）；
//   - 204：规则已删除；
//   - 404：服务不存在 / 不属于当前会员 / **规则不存在或不属于该服务**；
//   - 409：服务状态不允许该动作（含未绑定上游、上游拒绝）；
//   - 422：入参非法（协议/端口/IP）、缺 Idempotency-Key；
//   - 502：上游不可达（网络/超时/5xx/响应不合约定）；
//   - 503：服务没有上游插件目标（缺绑定或 base_url）；
//   - 500：凭据取不到等**我方**问题。
//
// # 票据的安全头
//
// VNC 票据是短期凭证：响应必须带 `Cache-Control: no-store`（与改密端点
// 同口径）。否则中间缓存、浏览器历史或共享代理都可能把它留存下来。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// natRulePathParam 是 chi 路由里的规则 ID 参数名（与 spec 一致）。
const natRulePathParam = "rule_id"

// 请求体上限。
const (
	// createNatRuleBodyLimit 是建规则请求体上限（协议 + 两个端口 + 可选 IP）。
	createNatRuleBodyLimit int64 = 4 << 10
)

// VncNatHandlerDeps 是这两个端点 handler 的依赖集合。
//
// 全部必填（fail-closed）：缺任一项都属于装配错误。
type VncNatHandlerDeps struct {
	VncTicket  *VncTicketUseCase
	NatRules   *NatRuleUseCase
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// VncNatHandler 承载 VNC 票据与 NAT 规则端点。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewVncNatHandler 构造。
type VncNatHandler struct {
	vncTicket  *VncTicketUseCase
	natRules   *NatRuleUseCase
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// resolver 决定「本次操作的归属用户」从哪来（JWT 或 HMAC）。
	// nil 时回落 claimsFrom（会员端默认）。
	resolver      UserResolver
}

// NewVncNatHandler 构造。
func NewVncNatHandler(deps VncNatHandlerDeps) (*VncNatHandler, error) {
	switch {
	case deps.VncTicket == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.VncTicket 不能为 nil（handler 装配缺失）")
	case deps.NatRules == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.NatRules 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &VncNatHandler{
		vncTicket:  deps.VncTicket,
		natRules:   deps.NatRules,
		resolver:      ClaimsUserResolver(deps.ClaimsFrom),
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountClientVncNat 注册 VNC/NAT 路由（装配层负责套 requireAuth(client)）。
//
// 与 `MountClient` 分开的理由见文件头。
func (h *VncNatHandler) MountClientVncNat(r chi.Router) {
	r.Get("/client/services/{id}/vnc_ticket", h.handleGetVncTicket)
	r.Get("/client/services/{id}/nat_rules", h.handleListNatRules)
	r.Post("/client/services/{id}/nat_rules", h.handleCreateNatRule)
	r.Delete("/client/services/{id}/nat_rules/{rule_id}", h.handleDeleteNatRule)
}

// ── VNC 票据 ───────────────────────────────────────────────────────────

// vncTicketDTO 是契约 `clientGetServiceVncTicket` 的响应。
//
// `ticket` 是短期凭证：只在此响应中出现。
type vncTicketDTO struct {
	Ticket    string `json:"ticket"`
	ExpiresAt string `json:"expires_at"`
}

// handleGetVncTicket 取 VNC 一次性票据。
func (h *VncNatHandler) handleGetVncTicket(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	ticket, err := h.vncTicket.Issue(r.Context(), id, userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 短期凭证必须禁止缓存：中间代理、浏览器历史、共享设备都可能留存它。
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, vncTicketDTO{
		Ticket:    ticket.Ticket,
		ExpiresAt: ticket.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// ── NAT 规则 ───────────────────────────────────────────────────────────

// natRuleDTO 是契约 `NatRule` 的对外表示。
//
// ID 对外是十进制字符串（避免 JS 精度丢失）。
type natRuleDTO struct {
	ID           string  `json:"id"`
	Protocol     string  `json:"protocol"`
	ExternalPort int32   `json:"external_port"`
	InternalPort int32   `json:"internal_port"`
	InternalIP   *string `json:"internal_ip"`
	CreatedAt    *string `json:"created_at"`
}

// newNatRuleDTO 映射单条规则。
func newNatRuleDTO(rule *NatRule) natRuleDTO {
	return natRuleDTO{
		ID:           rule.ID,
		Protocol:     rule.Protocol,
		ExternalPort: rule.ExternalPort,
		InternalPort: rule.InternalPort,
		InternalIP:   rule.InternalIP,
		CreatedAt:    formatTimePtr(rule.CreatedAt),
	}
}

// handleListNatRules 返回 NAT 规则列表。
func (h *VncNatHandler) handleListNatRules(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	rules, err := h.natRules.List(r.Context(), id, userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]natRuleDTO, 0, len(rules))
	for i := range rules {
		out = append(out, newNatRuleDTO(&rules[i]))
	}
	// 契约响应形状是 `{data: [...]}`。成功信封 `{code,message,data}` 已由
	// WriteJSON 提供，这里直接给数组——**不要再套一层 data**（会变成
	// `{"data":{"data":[...]}}`，见 http.go 文件头的响应约定）。
	httpx.WriteJSON(w, http.StatusOK, out)
}

// createNatRuleRequest 是 POST /client/services/{id}/nat_rules 的请求体。
//
// 端口用 `int32` 并以指针区分「没传」与「传了 0」：契约里两者都是 required，
// 缺失时必须 422，而不是把 0 当成一个端口去校验（那样错误信息会指向
// 「端口超出范围」而不是「缺字段」）。
type createNatRuleRequest struct {
	Protocol     string  `json:"protocol"`
	ExternalPort *int32  `json:"external_port"`
	InternalPort *int32  `json:"internal_port"`
	InternalIP   *string `json:"internal_ip"`
}

// handleCreateNatRule 创建 NAT 规则。
func (h *VncNatHandler) handleCreateNatRule(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	// 幂等键先于 body 校验：缺键是变更类动作的第一道门，
	// 让它先于任何业务解析失败，可以避免「body 有问题时提示看不出缺键」。
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body createNatRuleRequest
	if derr := httpx.DecodeJSON(w, r, &body, createNatRuleBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	if body.ExternalPort == nil {
		errs.WriteProblem(w, r, missingField("external_port"))
		return
	}
	if body.InternalPort == nil {
		errs.WriteProblem(w, r, missingField("internal_port"))
		return
	}

	rule, err := h.natRules.Create(r.Context(), &CreateNatRuleInput{
		ServiceID:      id,
		UserID:         userID,
		Protocol:       body.Protocol,
		ExternalPort:   *body.ExternalPort,
		InternalPort:   *body.InternalPort,
		InternalIP:     body.InternalIP,
		IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	location := fmt.Sprintf("/api/v1/client/services/%d/nat_rules/%s", id, rule.ID)
	httpx.Created(w, location, newNatRuleDTO(rule))
}

// handleDeleteNatRule 删除 NAT 规则。
func (h *VncNatHandler) handleDeleteNatRule(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 删除是变更类动作，同样要求幂等键。
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	ruleID := strings.TrimSpace(chi.URLParam(r, natRulePathParam))
	if ruleID == "" {
		errs.WriteProblem(w, r, missingField(natRulePathParam))
		return
	}

	if derr := h.natRules.Delete(r.Context(), &DeleteNatRuleInput{
		ServiceID:      id,
		UserID:         userID,
		RuleID:         ruleID,
		IdempotencyKey: key,
	}); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	httpx.NoContent(w)
}

// missingField 构造「缺少必填字段」的 422。
func missingField(field string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "缺少 %s", field).
		WithFields(errs.FieldError{Field: field, Message: "必填"})
}

// ── 身份 ───────────────────────────────────────────────────────────────

// clientUserID 从 claims 解析当前会员 ID（与 http.go 共用同一实现）。
func (h *VncNatHandler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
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
// 顺序即优先级：域哨兵（404/409）→ 上游配置/故障 → 其余 500。
//
// 与 `PowerHandler.writeError` 的差别：本文件多一个 `ErrNatRuleNotFound`
// （404），且**不用** `plugincall.ErrUpstreamRejected` 的 422 分支——
// 建规则被上游拒绝（端口冲突/配额耗尽）在契约里是 **409**，不是 422：
// 「端口已被占用」是当前状态冲突，不是参数格式错。
func (h *VncNatHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrNatRuleNotFound):
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTNotFound, "端口转发规则不存在").WithCause(err))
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
		// 上游 4xx：建规则最常见的原因是端口冲突 / 配额耗尽 → 契约声明 409。
		errs.WriteProblem(w, r,
			errs.New(errs.CodeIDNConflict,
				"上游拒绝了请求（通常为端口冲突或配额耗尽）").WithCause(err))
	case errors.Is(err, plugincall.ErrCredentialUnavailable):
		// 凭据解密失败是**我方**配置问题：对外 500 且不外泄细节。
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTInternal, "上游凭据不可用").WithCause(err))
	default:
		// 域哨兵（ErrServiceNotFound / ErrNotOwned → 404）与已登记业务错误。
		errs.WriteProblem(w, r, translateErr(err))
	}
}
