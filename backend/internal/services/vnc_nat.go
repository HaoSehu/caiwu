package services

// 本文件实现 **VNC 一次性票据** 与 **NAT 转发规则** 两组端点（本批 4 条）：
//
//	GET    /client/services/{id}/vnc_ticket          clientGetServiceVncTicket
//	GET    /client/services/{id}/nat_rules           clientListServiceNatRules
//	POST   /client/services/{id}/nat_rules           clientCreateServiceNatRule
//	DELETE /client/services/{id}/nat_rules/{rule_id} clientDeleteServiceNatRule
//
// # 与 power.go 的关系
//
// 执行链路同构，因此**复用同一套鉴权与上游抽象**：
//
//	读服务 → 归属校验 → 状态门槛 → ResolveTarget（服务→插件/主机）
//	→ plugincall.Client.Do → 解析响应
//
// 不再另造 `PluginCaller` 之类的中间接口：`power.go` 已经把
// `UpstreamTargetReader` + `*plugincall.Client` 这对组合落地并有测试，
// 两份“调用上游”的抽象会让凭据隔离与错误分类各写一遍，必然漂移。
//
// 本文件因此直接 import `internal/platform/plugincall`（platform 层，
// 不是业务域，域隔离规则允许），并**绝不**自建 `http.Client`：
// 凭据附加、响应体上限、错误分类、RFC3986 编码全在 plugincall 里。
//
// # 业务不变量
//
//  1. VNC 票据是**短期凭证**：HTTP 层必须 `Cache-Control: no-store`，
//     不进日志、不进审计、不进证据链。
//  2. NAT 规则在本地**没有任何表**（新旧库都没有）——真源完全在上游。
//     本域不落副本，因此不存在「本地与上游不一致」的同步问题。
//  3. 删除前必须**先拉列表确认规则属于该服务**：上游规则 ID 是全局的，
//     直接按 ID 删会让登录用户删掉别人的端口映射（越权写入）。
//     列表拉取失败时**不删**——无法校验归属即不能执行。
//  4. 变更类（建/删）必须带 `IdempotencyKey` 并透传给 plugincall。
//
// # 与旧系统的差异（migration 规则要求显式记录）
//
//   - 旧系统 NAT 通过**抓取上游自定义模块 HTML 表格**得到规则
//     （`ServiceNatService` 的 DOMXPath 解析）。本实现改调结构化 JSON：
//     HTML 解析对上游模板改版零容忍，而 JSON 接口不会因为多一个 `<div>` 就崩。
//   - 旧系统「服务不支持 NAT」时返回 `supported:false` 的**伪成功**。本实现
//     返回 409——「没有这项能力」与「有但当前为空」必须可区分。
//   - 旧系统 VNC 返回 noVNC 中转 URL + Redis 票据（`ServiceVncService`）。
//     本实现只签发上游票据；relay/noVNC 那一层需要 Redis 键空间与前端约定，
//     属独立批次（已登记 coordinatorTodo）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// 上游调用超时（查询类短、变更类长）。
const (
	// vncQueryTimeout 取票据的上限。
	//
	// 10s：取票是同步查询，用户正盯着界面等。超过 10s 的等待体验上等同于失败。
	vncQueryTimeout = 10 * time.Second
	// natQueryTimeout 拉规则列表的上限。
	natQueryTimeout = 10 * time.Second
	// natMutateTimeout 建/删规则的上限。
	//
	// 30s：上游要写防火墙配置并回读，比纯查询慢一个量级。
	natMutateTimeout = 30 * time.Second
	// defaultVncTicketTTL 是上游未声明票据有效期时的**保守假设**。
	//
	// 不是「上游承诺的有效期」：上游没给就不存在承诺。给 60 秒的理由是
	// 前端需要知道「什么时候该重新取票」，而永不过期的票据等于长期凭证。
	defaultVncTicketTTL = 60 * time.Second
)

// 端口闭集（契约 `NatRule` 的 minimum/maximum）。
const (
	minTCPPort = 1
	maxTCPPort = 65535
)

// 协议闭集（契约 `NatRule.protocol` 的 enum）。
const (
	ProtocolTCP = "tcp"
	ProtocolUDP = "udp"
)

// ── 上游路径 ───────────────────────────────────────────────────────────

// 插件侧路径模板。
//
// 与 `power.go` 的 `/v1/hosts/{host}/module/...` 同族：同一批上游插件
// （HostingPanelApi 驱动）的路由前缀是 `/v1/hosts/{hostId}`。路径在这里
// 集中成常量而不是散在调用处——上游改版时只改一处。
const (
	vncTicketPathFmt = "/v1/hosts/%s/vnc_ticket"
	natRulesPathFmt  = "/v1/hosts/%s/nat_rules"
	natRulePathFmt   = "/v1/hosts/%s/nat_rules/%s"
)

// ── VNC 票据 ───────────────────────────────────────────────────────────

// VncTicket 是一次性 VNC 票据。
//
// `Ticket` 是**短期凭证**：HTTP 层必须以 `Cache-Control: no-store` 下发，
// 且不得进日志、不得进审计。
type VncTicket struct {
	// Ticket 是票据原文。
	Ticket string
	// ExpiresAt 是票据过期时刻（UTC）。
	//
	// 上游未声明时由本层按 defaultVncTicketTTL 推算——那是「本平台的保守
	// 假设」，不是上游承诺。前端据此决定何时重新取票。
	ExpiresAt time.Time
	// UpstreamDeclared 报告 ExpiresAt 是否来自上游声明（false = 本层推算）。
	UpstreamDeclared bool
}

// VncTicketDeps 是 VNC 票据用例的构造参数。
type VncTicketDeps struct {
	Services ServiceRepository
	Targets  UpstreamTargetReader
	Client   *plugincall.Client
	Clock    Clock
}

// VncTicketUseCase 签发 VNC 票据。
type VncTicketUseCase struct {
	services ServiceRepository
	targets  UpstreamTargetReader
	client   *plugincall.Client
	clock    Clock
}

// NewVncTicketUseCase 构造；任一依赖为 nil 直接拒绝（fail-closed）。
func NewVncTicketUseCase(deps *VncTicketDeps) (*VncTicketUseCase, error) {
	switch {
	case deps == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: VncTicketDeps 不能为 nil")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case deps.Targets == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpstreamTargetReader 不能为 nil（VNC 票据无上游目标）")
	case deps.Client == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: plugincall.Client 不能为 nil（VNC 票据需要调用上游插件）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &VncTicketUseCase{
		services: deps.Services,
		targets:  deps.Targets,
		client:   deps.Client,
		clock:    clock,
	}, nil
}

// Issue 为当前会员的服务签发一张 VNC 票据。
func (u *VncTicketUseCase) Issue(ctx context.Context, serviceID, userID uint64) (*VncTicket, error) {
	svc, err := loadOwn(ctx, u.services, serviceID, userID)
	if err != nil {
		return nil, err
	}
	// 暂停态仍允许 VNC：欠费停服时用户最需要进去备份数据。
	// 开通中 / 已终止 / 异常一律拒绝——那三种状态下上游通常没有可连的控制台，
	// 且契约对该端点声明了 409「服务状态不允许 VNC」。
	if !consoleReachable(svc.Status) {
		return nil, errStateConflict(fmt.Sprintf(
			"服务当前状态为 %s，不允许打开 VNC 控制台", svc.Status))
	}

	target, err := requiredTarget(ctx, u.targets, svc.ID)
	if err != nil {
		return nil, err
	}

	resp, err := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		Method:   "GET",
		Path:     fmt.Sprintf(vncTicketPathFmt, target.HostID),
		Timeout:  vncQueryTimeout,
	})
	if err != nil {
		return nil, err
	}

	ticket, perr := parseVncTicket(resp.Body, u.clock().UTC())
	if perr != nil {
		// 上游 200 但内容不合约定：按「上游不可达」暴露（502）。
		// **不返回空票据**——前端拿着空串去连 relay 只会看到一片黑屏，
		// 而那时没有任何线索指向「上游少了个字段」。
		slog.WarnContext(ctx, "services: 上游 VNC 票据响应不合约定",
			slog.Uint64("service_id", svc.ID),
			slog.Int("status", resp.StatusCode),
			slog.String("error", perr.Error()))
		return nil, fmt.Errorf("%w: 响应缺少 ticket 字段", plugincall.ErrUpstreamUnavailable)
	}
	return ticket, nil
}

// requiredTarget 解析服务的上游调用目标，把「空目标」归一成未配置。
//
// 与 power.go 的写法一致：target 或 host 缺失一律 `ErrUpstreamNotConfigured`
// （对外 503）——缺的是部署侧配置，重试不会好。
//
// 做成包级函数而不是各 UseCase 的方法：VNC 与 NAT 两个用例的解析规则必须
// **逐字一致**，两份实现迟早在「空 HostID 算不算配置」这种细节上分叉。
func requiredTarget(ctx context.Context, reader UpstreamTargetReader, serviceID uint64) (*UpstreamTarget, error) {
	target, err := reader.ResolveTarget(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.Config == nil || strings.TrimSpace(target.HostID) == "" {
		return nil, ErrUpstreamNotConfigured
	}
	return target, nil
}

// consoleReachable 报告该状态下是否允许访问上游控制台。
func consoleReachable(s ServiceStatus) bool {
	return s == StatusActive || s == StatusSuspended
}

// parseVncTicket 从上游响应体解析票据。
//
// 接受三种形状（不同插件的历史差异，由本函数消化而不是让调用方猜）：
//
//	{"ticket":"...","expires_at":"2026-11-22T10:00:00Z"}
//	{"data":{"ticket":"...","expires_in":60}}
//	{"token":"..."}                       // 老插件用 token 作为字段名
//
// 字段名同时接受 `ticket` / `token`，有效期接受 `expires_at`（RFC3339 或
// Unix 秒）/ `expires_in`（秒）。
//
// **只读这三个键**：上游响应里可能还有 relay 地址、账号、密码等，本层
// 一律不搬运——契约只声明 `ticket` + `expires_at` 两个字段。
func parseVncTicket(raw []byte, now time.Time) (*VncTicket, error) {
	if len(raw) == 0 {
		return nil, errors.New("响应体为空")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, errors.New("响应不是 JSON 对象")
	}
	// `{"data": {...}}` 信封：取内层再读一次。
	if inner, ok := top["data"]; ok {
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(inner, &nested); err == nil && len(nested) > 0 {
			top = nested
		}
	}

	ticket := firstJSONString(top, "ticket", "token")
	if ticket == "" {
		return nil, errors.New("响应缺少 ticket")
	}

	out := &VncTicket{Ticket: ticket, ExpiresAt: now.Add(defaultVncTicketTTL)}
	if ts, ok := parseJSONTimeField(top, "expires_at"); ok {
		out.ExpiresAt = ts
		out.UpstreamDeclared = true
	} else if secs, ok := parseJSONSeconds(top, "expires_in", "ttl"); ok {
		out.ExpiresAt = now.Add(time.Duration(secs) * time.Second)
		out.UpstreamDeclared = true
	}
	return out, nil
}

// ── NAT 规则 ───────────────────────────────────────────────────────────

// NatRule 是一条端口转发规则（契约 `NatRule` 的领域表示）。
//
// **本地无表**：`ID` 是上游的规则标识（对外用字符串，避免 JS 精度丢失），
// 本域不存副本。这也是「删除必须先拉列表」的原因——没有本地索引可查。
type NatRule struct {
	ID           string
	Protocol     string
	ExternalPort int32
	InternalPort int32
	InternalIP   *string
	CreatedAt    *time.Time
}

// NatRuleDeps 是 NAT 用例的构造参数。
type NatRuleDeps struct {
	Services ServiceRepository
	Targets  UpstreamTargetReader
	Client   *plugincall.Client
	Clock    Clock
}

// NatRuleUseCase 是 NAT 转发规则的用例。
type NatRuleUseCase struct {
	services ServiceRepository
	targets  UpstreamTargetReader
	client   *plugincall.Client
	clock    Clock
}

// NewNatRuleUseCase 构造；任一依赖为 nil 直接拒绝。
func NewNatRuleUseCase(deps *NatRuleDeps) (*NatRuleUseCase, error) {
	switch {
	case deps == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: NatRuleDeps 不能为 nil")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case deps.Targets == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpstreamTargetReader 不能为 nil（NAT 规则无上游目标）")
	case deps.Client == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: plugincall.Client 不能为 nil（NAT 规则需要调用上游插件）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &NatRuleUseCase{
		services: deps.Services,
		targets:  deps.Targets,
		client:   deps.Client,
		clock:    clock,
	}, nil
}

// CreateNatRuleInput 是建规则的入参（本域无金额）。
type CreateNatRuleInput struct {
	ServiceID    uint64
	UserID       uint64
	Protocol     string
	ExternalPort int32
	InternalPort int32
	InternalIP   *string
	// IdempotencyKey 由 HTTP 层从 `Idempotency-Key` 头取得并校验。
	//
	// **变更类动作必填**：网络超时后重试若不幂等，会出现「规则建好了但响应
	// 丢了，重试又建一条」，把端口占用两次（第二条必然失败，但用户会看到
	// 一条自己没建过的规则被算在配额里）。
	IdempotencyKey string
}

// DeleteNatRuleInput 是删规则的入参。
type DeleteNatRuleInput struct {
	ServiceID      uint64
	UserID         uint64
	RuleID         string
	IdempotencyKey string
}

// List 返回某服务的全部 NAT 规则。
//
// 返回**恒非 nil 的切片**：前端 `.map()` 不该需要判空。
func (u *NatRuleUseCase) List(ctx context.Context, serviceID, userID uint64) ([]NatRule, error) {
	svc, err := u.loadNatOwn(ctx, serviceID, userID)
	if err != nil {
		return nil, err
	}
	return u.fetchRules(ctx, svc.ID)
}

// fetchRules 拉一次上游规则列表（List 与 Delete 共用）。
func (u *NatRuleUseCase) fetchRules(ctx context.Context, serviceID uint64) ([]NatRule, error) {
	target, err := requiredTarget(ctx, u.targets, serviceID)
	if err != nil {
		return nil, err
	}
	resp, err := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		Method:   "GET",
		Path:     fmt.Sprintf(natRulesPathFmt, target.HostID),
		Timeout:  natQueryTimeout,
	})
	if err != nil {
		return nil, err
	}
	rules, skipped, perr := parseNatRules(resp.Body)
	if perr != nil {
		slog.WarnContext(ctx, "services: 上游 NAT 规则响应不合约定",
			slog.Uint64("service_id", serviceID),
			slog.Int("status", resp.StatusCode),
			slog.String("error", perr.Error()))
		return nil, fmt.Errorf("%w: 响应不是合法的规则列表", plugincall.ErrUpstreamUnavailable)
	}
	if skipped > 0 {
		// 单条坏数据跳过而不是整列表 502：一条协议写错的规则不该让用户
		// 看不到其余规则。但必须可观测——跳过意味着界面上「少了一条」。
		slog.WarnContext(ctx, "services: 上游 NAT 规则中有条目无法解析，已跳过",
			slog.Uint64("service_id", serviceID),
			slog.Int("skipped", skipped))
	}
	return rules, nil
}

// Create 建一条 NAT 规则。
func (u *NatRuleUseCase) Create(ctx context.Context, in *CreateNatRuleInput) (*NatRule, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		// 域层再兜一次：HTTP 层已校验，这里防「将来新增调用方忘了传」。
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"NAT 规则变更必须提供 Idempotency-Key")
	}
	svc, err := u.loadNatOwn(ctx, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}

	protocol, err := normalizeNatProtocol(in.Protocol)
	if err != nil {
		return nil, err
	}
	if err := validatePort("external_port", in.ExternalPort); err != nil {
		return nil, err
	}
	if err := validatePort("internal_port", in.InternalPort); err != nil {
		return nil, err
	}
	internalIP, err := normalizeInternalIP(in.InternalIP)
	if err != nil {
		return nil, err
	}

	target, err := requiredTarget(ctx, u.targets, svc.ID)
	if err != nil {
		return nil, err
	}

	body := map[string]any{
		"protocol":      protocol,
		"external_port": in.ExternalPort,
		"internal_port": in.InternalPort,
	}
	if internalIP != nil {
		body["internal_ip"] = *internalIP
	}

	resp, err := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		Method:   "POST",
		Path:     fmt.Sprintf(natRulesPathFmt, target.HostID),
		Body:     body,
		Timeout:  natMutateTimeout,
		// 幂等键透传给插件：网络超时后的重试由插件侧去重。
		IdempotencyKey: in.IdempotencyKey,
	})
	if err != nil {
		return nil, err
	}

	rule, perr := parseSingleNatRule(resp.Body)
	if perr != nil {
		// 上游建成功了但响应读不懂：不能返回 nil 让前端以为没建。
		// 502 的语义是「结果未知，去上游核对」——这正是实情。
		slog.WarnContext(ctx, "services: 上游建 NAT 规则后响应不合约定",
			slog.Uint64("service_id", svc.ID),
			slog.Int("status", resp.StatusCode),
			slog.String("error", perr.Error()))
		return nil, fmt.Errorf("%w: 建规则后响应缺少 id", plugincall.ErrUpstreamUnavailable)
	}
	return rule, nil
}

// Delete 删除一条 NAT 规则。
//
// **先拉列表确认归属**：上游规则 ID 是全局的，若不校验，任何登录用户
// 只要猜到一个 ID 就能删别人的端口映射。列表拉取失败时**不删除**
// （无法校验归属 = 不能执行），错误原样上抛（502）。
func (u *NatRuleUseCase) Delete(ctx context.Context, in *DeleteNatRuleInput) error {
	if in == nil {
		return errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"NAT 规则变更必须提供 Idempotency-Key")
	}
	ruleID, err := normalizeRuleID(in.RuleID)
	if err != nil {
		return err
	}

	svc, err := u.loadNatOwn(ctx, in.ServiceID, in.UserID)
	if err != nil {
		return err
	}

	rules, err := u.fetchRules(ctx, svc.ID)
	if err != nil {
		return err
	}
	if !containsRule(rules, ruleID) {
		// 越权与不存在同形：不泄露「这条规则存在但不属于你」。
		return ErrNatRuleNotFound
	}

	target, err := requiredTarget(ctx, u.targets, svc.ID)
	if err != nil {
		return err
	}
	_, err = u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID:       target.Config.ID,
		Method:         "DELETE",
		Path:           fmt.Sprintf(natRulePathFmt, target.HostID, ruleID),
		Timeout:        natMutateTimeout,
		IdempotencyKey: in.IdempotencyKey,
	})
	return err
}

// loadNatOwn 是 NAT 三处入口共用的「读服务 + 归属校验 + 控制台状态校验」。
//
// 抽成方法而不是在三处各写一遍：状态门槛一旦漂移，就会出现
// 「列表能看、删除报 409」这种无法解释的不一致。
func (u *NatRuleUseCase) loadNatOwn(ctx context.Context, serviceID, userID uint64) (*Service, error) {
	svc, err := loadOwn(ctx, u.services, serviceID, userID)
	if err != nil {
		return nil, err
	}
	if !consoleReachable(svc.Status) {
		return nil, errStateConflict(fmt.Sprintf(
			"服务当前状态为 %s，不允许管理 NAT 转发", svc.Status))
	}
	return svc, nil
}

// ErrNatRuleNotFound 表示 NAT 规则不存在或不属于该服务。
//
// 对外 **404**：越权与不存在同形，不泄露「这条规则存在但不是你的」。
var ErrNatRuleNotFound = errors.New("services: NAT 规则不存在")

// ruleIDPattern 是规则 ID 的合法字符集。
//
// **这是安全边界，不是格式洁癖**：规则 ID 会被拼进上游 URL 路径
// （`/v1/hosts/{host}/nat_rules/{id}`）。允许 `/`、`..`、`?`、`#` 会让调用方
// 把删除请求指向另一个上游端点（例如 `/nat_rules/../../vnc_ticket`）。
// 上游响应里的 ID 本就不该含这些字符；含了说明上游数据异常，应当拒绝而不是
// 编码后照发（编码后的 `%2F` 在部分框架里仍会被再解码一次）。
var ruleIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// normalizeRuleID 归一并校验规则 ID（去空白 + 字符集 + 长度）。
func normalizeRuleID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "rule_id 不能为空").
			WithFields(errs.FieldError{Field: "rule_id", Message: "必填"})
	}
	if !ruleIDPattern.MatchString(trimmed) {
		return "", errs.New(errs.CodePLTValidationFailed,
			"rule_id 格式非法（只允许字母、数字、下划线、连字符，且以字母或数字开头）").
			WithFields(errs.FieldError{
				Field:   "rule_id",
				Message: "只允许字母、数字、下划线、连字符，且以字母或数字开头",
			})
	}
	return trimmed, nil
}

// containsRule 报告规则列表里是否有该 ID。
func containsRule(rules []NatRule, id string) bool {
	for _, r := range rules {
		if r.ID == id {
			return true
		}
	}
	return false
}

// normalizeNatProtocol 校验并归一协议。
func normalizeNatProtocol(raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	switch p {
	case ProtocolTCP, ProtocolUDP:
		return p, nil
	default:
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"protocol 非法：%q（只允许 tcp / udp）", raw).
			WithFields(errs.FieldError{Field: "protocol", Message: "只允许 tcp / udp"})
	}
}

// validatePort 校验端口范围。
//
// 契约的 minimum/maximum 是 1..65535。0 与负数都拒绝：0 在部分上游会被
// 解释成「随机分配」，而用户看到的规则与预期端口不符。
func validatePort(field string, port int32) error {
	if port < minTCPPort || port > maxTCPPort {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 超出范围：%d（只允许 %d..%d）", field, port, minTCPPort, maxTCPPort).
			WithFields(errs.FieldError{
				Field:   field,
				Message: fmt.Sprintf("只允许 %d..%d", minTCPPort, maxTCPPort),
			})
	}
	return nil
}

// normalizeInternalIP 校验可空的内网地址。
//
// 空串按「未指定」处理（返回 nil）：前端把可选输入框清空时提交的是 `""`，
// 那不是非法 IP，而是「不指定」。
func normalizeInternalIP(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, nil
	}
	if net.ParseIP(trimmed) == nil {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"internal_ip 不是合法的 IP 地址：%q", trimmed).
			WithFields(errs.FieldError{Field: "internal_ip", Message: "必须是合法 IPv4/IPv6 地址"})
	}
	return &trimmed, nil
}

// ── 上游响应解析 ───────────────────────────────────────────────────────

// parseNatRules 解析规则列表。
//
// 接受三种形状（不同插件的历史差异）：
//
//	[ {...}, {...} ]
//	{"data": [ {...} ]}
//	{"data": {"list": [ {...} ]}}
//
// 返回 `skipped` 是「字段不合法被跳过」的条数（调用方决定如何记日志）。
func parseNatRules(raw []byte) (rules []NatRule, skipped int, err error) {
	if len(raw) == 0 {
		return nil, 0, errors.New("响应体为空")
	}

	items, err := extractJSONArray(raw)
	if err != nil {
		return nil, 0, err
	}

	out := make([]NatRule, 0, len(items))
	for _, item := range items {
		rule, ok := decodeNatRule(item)
		if !ok {
			skipped++
			continue
		}
		out = append(out, *rule)
	}
	// 上游顺序不保证（有的插件按 id DESC 返回）。按外部端口升序，
	// 让同一份数据在两端呈现同样次序。
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ExternalPort != out[j].ExternalPort {
			return out[i].ExternalPort < out[j].ExternalPort
		}
		return out[i].ID < out[j].ID
	})
	return out, skipped, nil
}

// extractJSONArray 从响应体里找出数组（剥掉可能的 data / list 信封）。
func extractJSONArray(raw []byte) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err == nil {
		return items, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, errors.New("响应不是 JSON")
	}
	data, ok := envelope["data"]
	if !ok || len(data) == 0 {
		return nil, errors.New("响应不含 data")
	}
	if err := json.Unmarshal(data, &items); err == nil {
		return items, nil
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(data, &nested); err != nil {
		return nil, errors.New("响应不含数组")
	}
	listRaw := firstJSONValue(nested, "list", "items", "rules")
	if len(listRaw) == 0 {
		return nil, errors.New("响应不含数组")
	}
	if err := json.Unmarshal(listRaw, &items); err != nil {
		return nil, errors.New("list 不是数组")
	}
	return items, nil
}

// parseSingleNatRule 解析单条规则（建规则后的响应）。
func parseSingleNatRule(raw []byte) (*NatRule, error) {
	if len(raw) == 0 {
		return nil, errors.New("响应体为空")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, errors.New("响应不是 JSON 对象")
	}
	if data, ok := top["data"]; ok {
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(data, &nested); err == nil && len(nested) > 0 {
			top = nested
		}
	}
	rule, ok := decodeNatRuleMap(top)
	if !ok {
		return nil, errors.New("规则字段不合法")
	}
	return rule, nil
}

// decodeNatRule 把一条原始 JSON 解成领域规则；字段不合法返回 ok=false。
//
// **不折叠**未知协议：契约枚举是 tcp/udp，把 `icmp` 说成 `tcp` 会让用户
// 以为自己删的是 TCP 规则。跳过比编造安全。
func decodeNatRule(raw json.RawMessage) (*NatRule, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false
	}
	return decodeNatRuleMap(fields)
}

// decodeNatRuleMap 从已解码的字段表构造规则。
func decodeNatRuleMap(fields map[string]json.RawMessage) (*NatRule, bool) {
	id := firstJSONString(fields, "id", "rule_id")
	if id == "" {
		return nil, false
	}
	proto, ok := natProtocolFrom(fields)
	if !ok {
		return nil, false
	}
	extPort, ok := firstJSONPort(fields, "external_port", "ext_port")
	if !ok {
		return nil, false
	}
	intPort, ok := firstJSONPort(fields, "internal_port", "int_port")
	if !ok {
		return nil, false
	}

	rule := &NatRule{
		ID:           id,
		Protocol:     proto,
		ExternalPort: extPort,
		InternalPort: intPort,
	}
	if ip := firstJSONString(fields, "internal_ip", "int_ip", "internal_address"); ip != "" {
		rule.InternalIP = &ip
	}
	if ts, ok := parseJSONTimeField(fields, "created_at"); ok {
		rule.CreatedAt = &ts
	}
	return rule, true
}

// natProtocolFrom 取协议并归一。
func natProtocolFrom(fields map[string]json.RawMessage) (string, bool) {
	raw := strings.ToLower(firstJSONString(fields, "protocol", "proto"))
	switch raw {
	case ProtocolTCP, ProtocolUDP:
		return raw, true
	default:
		return "", false
	}
}

// firstJSONPort 取第一个合法的端口字段。
func firstJSONPort(fields map[string]json.RawMessage, keys ...string) (int32, bool) {
	for _, k := range keys {
		v, ok := fields[k]
		if !ok {
			continue
		}
		// 上游可能把端口写成数字或字符串（表单抓取时代遗留）。
		var n int64
		if err := json.Unmarshal(v, &n); err == nil {
			if n >= minTCPPort && n <= maxTCPPort {
				return int32(n), true
			}
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			if parsed, perr := strconv.ParseInt(strings.TrimSpace(s), 10, 32); perr == nil &&
				parsed >= minTCPPort && parsed <= maxTCPPort {
				return int32(parsed), true
			}
		}
	}
	return 0, false
}

// firstJSONString 取第一个非空字符串字段（去空白）。
//
// 数字形态（上游用自增主键作 id）也接受，转成十进制字符串——契约对外
// 一律字符串，避免 JS 精度丢失。
func firstJSONString(fields map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		v, ok := fields[k]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
			continue
		}
		var n json.Number
		if nerr := json.Unmarshal(v, &n); nerr == nil {
			if trimmed := strings.TrimSpace(n.String()); trimmed != "" && trimmed != "null" {
				return trimmed
			}
		}
	}
	return ""
}

// firstJSONValue 取第一个存在的原始值。
func firstJSONValue(fields map[string]json.RawMessage, keys ...string) json.RawMessage {
	for _, k := range keys {
		if v, ok := fields[k]; ok && len(v) > 0 {
			return v
		}
	}
	return nil
}

// parseJSONTimeField 解析时间字段（RFC3339 或 Unix 秒/毫秒）。
func parseJSONTimeField(fields map[string]json.RawMessage, key string) (time.Time, bool) {
	raw, ok := fields[key]
	if !ok || len(raw) == 0 {
		return time.Time{}, false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if t, perr := time.Parse(time.RFC3339, strings.TrimSpace(s)); perr == nil {
			return t.UTC(), true
		}
		return time.Time{}, false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
		// 13 位以上按毫秒解释（11 位以上的数只可能是毫秒/微秒，取最常见的一种）。
		if n > 1e11 {
			return time.UnixMilli(n).UTC(), true
		}
		return time.Unix(n, 0).UTC(), true
	}
	return time.Time{}, false
}

// parseJSONSeconds 解析「秒数」字段（如 expires_in）。
func parseJSONSeconds(fields map[string]json.RawMessage, keys ...string) (int64, bool) {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok || len(raw) == 0 {
			continue
		}
		var n int64
		if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
			return n, true
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if parsed, perr := strconv.ParseInt(strings.TrimSpace(s), 10, 64); perr == nil && parsed > 0 {
				return parsed, true
			}
		}
	}
	return 0, false
}
