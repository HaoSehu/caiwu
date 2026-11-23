package services

// 安全组与安全组规则的 HTTP 层（5 条端点）。
//
// # 为什么不并入 http.go 的 MountClient
//
// 与 power_http.go / vnc_nat_http.go 同一理由：`cmd/api/routes.go` 的
// `apiRoutes` 表是路由的**唯一清单**，装配后 `verifyRouteTable` 用 chi.Walk
// 双向核对，漂移即启动失败。本批硬规则禁止改 `cmd/api/routes.go`，因此这五条
// 路由放进独立的 `MountClientSecurityGroup`：协调者把五条表行补进 `apiRoutes`
// （wired=true）并调用本方法即可上线。在此之前若误挂进 `MountClient`，
// 进程会在启动期 panic。
//
// # 状态码口径（与 spec 逐条对应）
//
//	GET  security_groups             200 / 404 / 422 / 502 / 503
//	POST security_groups             201 + Location / 409 / 422 / 502 / 503
//	POST security_groups/{gid}/apply 202 + ServiceOperation / 404 / 409 / 422 / 502 / 503
//	GET  .../{gid}/rules             200 / 404 / 422 / 502 / 503
//	POST .../{gid}/rules             201 + Location / 404 / 409 / 422 / 502 / 503
//
// 401（无令牌）与 403（跨端令牌）由本层 `clientUserID` 统一给出。
//
// 409 的来源有两类，都符合「当前状态不允许该操作」：
//   - 服务状态不允许（终止/开通中/异常）；
//   - 上游拒绝（组名已存在、组正在使用、规则冲突）。
//
// # 响应形状
//
// 列表端点返回**数组本身**，由 `httpx.WriteJSON` 包成 `{code,message,data:[...]}`，
// 与契约 `properties.data.type: array` 逐字对应。**不要**再套一层
// `{data: ...}`，那会产生 `{"data":{"data":[...]}}`（见 http.go 文件头的响应约定）。
//
// # 安全组 ID 的转义
//
// `{gid}` 会拼进插件侧 URL。`plugincall` 只对 query 做编码，不对 path 转义，
// 因此**域层 `normalizeGroupID` 的白名单校验是唯一防线**（拒绝 `/`、`..` 等）。
// 本层只做「取参数 + 交给域层」，不在这里另写一套校验。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// securityGroupPathParam 是 chi 路由里的安全组 ID 参数名（与 spec 的 `gid` 一致）。
const securityGroupPathParam = "gid"

// securityRulePathParam 是规则 ID 的路径参数名。
const securityRulePathParam = "rule_id"

// 请求体上限。
const (
	// createSecurityGroupBodyLimit 是建组请求体上限（名称 + 描述）。
	createSecurityGroupBodyLimit int64 = 4 << 10
	// createSecurityRuleBodyLimit 是建规则请求体上限（5 个短字段 + 描述）。
	createSecurityRuleBodyLimit int64 = 8 << 10
)

// SecurityGroupHandlerDeps 是安全组 handler 的依赖集合。
//
// 全部必填（fail-closed）：缺任一项都属于装配错误。
type SecurityGroupHandlerDeps struct {
	SecurityGroups *SecurityGroupUseCase
	ClaimsFrom     func(ctx context.Context) (*authz.Claims, bool)
}

// SecurityGroupHandler 承载安全组与规则端点。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewSecurityGroupHandler 构造。
type SecurityGroupHandler struct {
	groups     *SecurityGroupUseCase
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// resolver 决定「本次操作的归属用户」从哪来（JWT 或 HMAC）。
	// nil 时回落 claimsFrom（会员端默认）。
	resolver      UserResolver
}

// NewSecurityGroupHandler 构造。
func NewSecurityGroupHandler(deps SecurityGroupHandlerDeps) (*SecurityGroupHandler, error) {
	switch {
	case deps.SecurityGroups == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.SecurityGroups 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &SecurityGroupHandler{groups: deps.SecurityGroups,
		resolver: ClaimsUserResolver(deps.ClaimsFrom), claimsFrom: deps.ClaimsFrom}, nil
}

// MountClientSecurityGroup 注册安全组路由（装配层负责套 requireAuth(client)）。
//
// 与 `MountClient` 分开的理由见文件头。
//
// 路由次序无关：`/security_groups` 与 `/security_groups/{gid}/rules` 是 chi
// radix 树上的不同深度，不会互相遮蔽。
func (h *SecurityGroupHandler) MountClientSecurityGroup(r chi.Router) {
	r.Get("/client/services/{id}/security_groups", h.handleListSecurityGroups)
	r.Post("/client/services/{id}/security_groups", h.handleCreateSecurityGroup)
	r.Post("/client/services/{id}/security_groups/{gid}/apply", h.handleApplySecurityGroup)
	r.Get("/client/services/{id}/security_groups/{gid}/rules", h.handleListSecurityGroupRules)
	r.Post("/client/services/{id}/security_groups/{gid}/rules", h.handleCreateSecurityGroupRule)
}

// ── DTO ────────────────────────────────────────────────────────────────

// securityGroupDTO 是契约 `SecurityGroup` 的对外表示。
type securityGroupDTO struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
	Applied     bool    `json:"applied"`
	RuleCount   int32   `json:"rule_count"`
}

// newSecurityGroupDTO 映射单个安全组。
func newSecurityGroupDTO(g *SecurityGroup) securityGroupDTO {
	return securityGroupDTO{
		ID:          g.ID,
		Name:        g.Name,
		Description: g.Description,
		Applied:     g.Applied,
		RuleCount:   g.RuleCount,
	}
}

// securityGroupRuleDTO 是契约 `SecurityGroupRule` 的对外表示。
//
// 契约用 allOf 组合 `SecurityGroupRuleInput` 与 `{id}`，因此字段名与入参一致。
type securityGroupRuleDTO struct {
	ID          string  `json:"id"`
	Direction   string  `json:"direction"`
	Protocol    string  `json:"protocol"`
	PortRange   string  `json:"port_range"`
	CIDR        string  `json:"cidr"`
	Action      string  `json:"action"`
	Description *string `json:"description"`
}

// newSecurityGroupRuleDTO 映射单条规则。
func newSecurityGroupRuleDTO(r *SecurityGroupRule) securityGroupRuleDTO {
	return securityGroupRuleDTO{
		ID:          r.ID,
		Direction:   r.Direction,
		Protocol:    r.Protocol,
		PortRange:   r.PortRange,
		CIDR:        r.CIDR,
		Action:      r.Action,
		Description: r.Description,
	}
}

// ── 安全组列表 ─────────────────────────────────────────────────────────

// handleListSecurityGroups 返回服务的全部安全组。
func (h *SecurityGroupHandler) handleListSecurityGroups(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	groups, err := h.groups.List(r.Context(), &ListSecurityGroupsInput{
		ServiceID: id,
		UserID:    userID,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]securityGroupDTO, 0, len(groups))
	for i := range groups {
		out = append(out, newSecurityGroupDTO(&groups[i]))
	}
	// 契约形状是 `{data: [...]}`；成功信封已由 WriteJSON 提供（不要再套一层）。
	httpx.WriteJSON(w, http.StatusOK, out)
}

// ── 创建安全组 ─────────────────────────────────────────────────────────

// createSecurityGroupRequest 是 POST /client/services/{id}/security_groups 的请求体。
//
// `Name` 用值类型：契约必填，缺字段与空串都该 422，统一由域层校验给出字段级错误。
// `Description` 用指针：nil = 没传，与「传了空串」在展示上等价（都归一成 nil），
// 但用指针让「客户端显式传 null」也能被接受。
type createSecurityGroupRequest struct {
	Name        string  `json:"name"`
	Description *string `json:"description"`
}

// handleCreateSecurityGroup 创建安全组。
func (h *SecurityGroupHandler) handleCreateSecurityGroup(w http.ResponseWriter, r *http.Request) {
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

	var body createSecurityGroupRequest
	if derr := httpx.DecodeJSON(w, r, &body, createSecurityGroupBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	group, err := h.groups.Create(r.Context(), &CreateSecurityGroupInput{
		ServiceID:      id,
		UserID:         userID,
		Name:           body.Name,
		Description:    body.Description,
		IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	location := fmt.Sprintf("/api/v1/client/services/%d/security_groups/%s", id, group.ID)
	httpx.Created(w, location, newSecurityGroupDTO(group))
}

// ── 应用安全组 ─────────────────────────────────────────────────────────

// handleApplySecurityGroup 把安全组应用到实例（202 + ServiceOperation）。
func (h *SecurityGroupHandler) handleApplySecurityGroup(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	groupID := chi.URLParam(r, securityGroupPathParam)
	// 幂等键先于 gid 校验：两者的错误都是 422，但缺键是更根本的请求缺陷。
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	op, err := h.groups.Apply(r.Context(), &ApplySecurityGroupInput{
		ServiceID:      id,
		UserID:         userID,
		GroupID:        groupID,
		IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Accepted(w, newOperatingDTO(op))
}

// ── 规则列表 ───────────────────────────────────────────────────────────

// handleListSecurityGroupRules 返回某安全组的规则。
func (h *SecurityGroupHandler) handleListSecurityGroupRules(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	rules, err := h.groups.ListRules(r.Context(), &ListSecurityGroupRulesInput{
		ServiceID: id,
		UserID:    userID,
		GroupID:   chi.URLParam(r, securityGroupPathParam),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]securityGroupRuleDTO, 0, len(rules))
	for i := range rules {
		out = append(out, newSecurityGroupRuleDTO(&rules[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// ── 新增规则 ───────────────────────────────────────────────────────────

// createSecurityRuleRequest 是 POST .../security_groups/{gid}/rules 的请求体。
//
// 五个必填字段用值类型：契约 required，缺失与空串都该 422（由域层给出字段级错误）。
// `Action` 允许省略（契约 default: allow），因此空串是合法输入。
type createSecurityRuleRequest struct {
	Direction   string  `json:"direction"`
	Protocol    string  `json:"protocol"`
	PortRange   string  `json:"port_range"`
	CIDR        string  `json:"cidr"`
	Action      string  `json:"action"`
	Description *string `json:"description"`
}

// handleCreateSecurityGroupRule 往安全组里新增规则。
func (h *SecurityGroupHandler) handleCreateSecurityGroupRule(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	groupID := chi.URLParam(r, securityGroupPathParam)
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body createSecurityRuleRequest
	if derr := httpx.DecodeJSON(w, r, &body, createSecurityRuleBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	rule, err := h.groups.CreateRule(r.Context(), &CreateSecurityGroupRuleInput{
		ServiceID:      id,
		UserID:         userID,
		GroupID:        groupID,
		Direction:      body.Direction,
		Protocol:       body.Protocol,
		PortRange:      body.PortRange,
		CIDR:           body.CIDR,
		Action:         body.Action,
		Description:    body.Description,
		IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	location := fmt.Sprintf("/api/v1/client/services/%d/security_groups/%s/rules/%s", id, groupID, rule.ID)
	httpx.Created(w, location, newSecurityGroupRuleDTO(rule))
}

// handleDeleteSecurityGroupRule 处理 DELETE …/security_groups/{gid}/rules/{rule_id}。
func (h *SecurityGroupHandler) handleDeleteSecurityGroupRule(w http.ResponseWriter, r *http.Request) {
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
	if derr := h.groups.DeleteRule(r.Context(), &DeleteSecurityGroupRuleInput{
		ServiceID:      id,
		UserID:         userID,
		GroupID:        chi.URLParam(r, securityGroupPathParam),
		RuleID:         chi.URLParam(r, securityRulePathParam),
		IdempotencyKey: key,
	}); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── 身份 ───────────────────────────────────────────────────────────────

// clientUserID 从 claims 解析当前会员 ID（与 power_http.go 同口径）。
//
// 单独一份而不是复用既有 handler 的方法：四个 handler 类型互不引用，
// 而把本方法提取成包级函数需要改 http.go（不在本批的「只新增」偏好内）。
func (h *SecurityGroupHandler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	// 开放端在挂载时把解析器注入 context（只影响本次请求，
	// 不会把 client 端连带切成 HMAC 身份）。
	if res := resolverFrom(r.Context()); res != nil {
		return res(w, r)
	}
	if h.resolver != nil {
		return h.resolver(w, r)
	}
	claims, ok := h.claimsFrom(r.Context())
	if !ok || claims == nil || claims.Subject == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return 0, false
	}
	if err := authz.RequireType(claims, authz.TypClient); err != nil {
		errs.WriteProblem(w, r, err)
		return 0, false
	}
	userID, parseErr := strconv.ParseUint(strings.TrimSpace(claims.Subject), 10, 64)
	if parseErr != nil || userID == 0 {
		errs.WriteProblem(w, r,
			errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID"))
		return 0, false
	}
	return userID, true
}

// ── 错误映射 ───────────────────────────────────────────────────────────

// writeError 把用例错误映射为 RFC 9457 problem+json。
//
// 顺序即优先级：域哨兵（404/409）→ 上游配置/故障 → 其余 500。
//
// 与 `PowerHandler.writeError` 的差别：
//   - 多一个 `ErrSecurityGroupNotFound`（404）；
//   - `plugincall.ErrUpstreamRejected` 映射成 **409** 而不是 422：
//     建组/建规则被上游拒绝的典型原因是「名称已存在」「端口/网段冲突」，
//     那是当前状态冲突，改参数名重试也不会好。
func (h *SecurityGroupHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrSecurityGroupNotFound):
		// 越权与不存在同形：不泄露「这个组存在但属于别的服务」。
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTNotFound, "安全组不存在或不属于当前服务").WithCause(err))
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
		// 上游 4xx：名称已存在 / 组正在使用 / 规则冲突 → 契约声明 409。
		errs.WriteProblem(w, r,
			errs.New(errs.CodeIDNConflict,
				"上游拒绝了请求（通常为名称已存在、组正在使用或规则冲突）").WithCause(err))
	case errors.Is(err, plugincall.ErrCredentialUnavailable):
		// 凭据解密失败是**我方**配置问题：对外 500 且不外泄细节。
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTInternal, "上游凭据不可用").WithCause(err))
	default:
		// 域哨兵（ErrServiceNotFound / ErrNotOwned → 404）与已登记业务错误。
		errs.WriteProblem(w, r, translateErr(err))
	}
}
