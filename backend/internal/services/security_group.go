package services

// 安全组与安全组规则（本批 5 条端点）：
//
//	GET    /client/services/{id}/security_groups                       clientListServiceSecurityGroups
//	POST   /client/services/{id}/security_groups                       clientCreateServiceSecurityGroup
//	POST   /client/services/{id}/security_groups/{gid}/apply           clientApplyServiceSecurityGroup
//	GET    /client/services/{id}/security_groups/{gid}/rules           clientListSecurityGroupRules
//	POST   /client/services/{id}/security_groups/{gid}/rules           clientCreateSecurityGroupRule
//
// # 数据真源：完全在上游
//
// 新库与旧库**都没有安全组表**（QUEUE 的「services 剩余 18 个端点」条目已记录）。
// 因此本文件不写任何表、不缓存任何副本：每次请求都实时读上游。这也决定了
// 「归属校验」必须靠上游列表做——没有本地索引可查。
//
// # 双层归属校验（本批最关键的安全不变量）
//
//	第一层：服务属于当前会员（loadOwn，越权 → 404）
//	第二层：**安全组属于该服务**（gid 必须出现在该服务主机的安全组列表里）
//
// 第二层不能省：上游的安全组 ID 是全局的，只校验第一层时，任何登录用户只要
// 猜到一个 ID 就能查看/新增/应用别人服务的规则（旧系统的
// `assertSecurityGroupVisibleToCurrentHost` 做的正是这件事）。列表拉取失败时
// **不执行**：无法确认归属即不能操作。
//
// # 与旧系统的差异（migration 规则要求显式记录）
//
//   - 旧系统安全组走「抓取上游自定义模块 HTML 表格 + 提交表单」两条链路
//     （`ServiceSecurityGroupService` 的 DOMXPath 解析）。本实现改调结构化 JSON：
//     HTML 解析对上游模板改版零容忍，且要区分 native/custom 两种模式。
//   - 旧系统「服务不支持安全组」时返回 `supported:false` 的**伪成功**。本实现
//     没有这个分支：拿不到上游数据就是 502/503，不会把「读失败」伪装成
//     「这个服务没有安全组」。
//   - 旧系统 apply 在 native 模式下走 `runtime.applySecurityGroup`，custom 模式
//     走表单提交。本实现只有一条路径（结构化 JSON），两条路径的语义差异
//     （`can_create=false` 等）随 HTML 解析一起消失。
//
// # 变更类操作
//
// create / apply / createRule 三个动作都会改变上游状态，因此：
//  1. 必须带 `Idempotency-Key` 并透传给 `plugincall`（网络超时后重试由插件侧去重）；
//  2. 调插件**之前**先落一行证据链（`provisioning_service_provision_attempts`，
//     attempt_status=recorded），调完 CAS 成 success/failed。
//     先落库再调用的理由见 power.go 文件头：调用成功但记录失败是最坏组合，
//     而「证据停在 recorded」可被排障回放。
//
// # 鉴权与错误
//
// 身份只从 claims 取（HTTP 层），越权与不存在对外同形（404）。插件错误按
// plugincall 的四个哨兵映射：未配置 503 / 凭据不可用 500 / 上游故障 502 /
// 上游拒绝 409（「组名已存在」「组正在使用」都是当前状态冲突，不是参数格式错）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// 上游调用超时（查询类短、变更类长；分档理由见 plugincall.DefaultTimeout）。
const (
	// sgQueryTimeout 拉列表/规则的上限。用户正盯着界面等。
	sgQueryTimeout = 10 * time.Second
	// sgMutateTimeout 建组/建规则/应用的上限。上游要写防火墙配置并回读。
	sgMutateTimeout = 30 * time.Second
)

// 插件侧路径模板。
//
// 与 `power.go` / `vnc_nat.go` 同族：同一批上游插件的路由前缀是
// `/v1/hosts/{hostId}`。集中成常量而不是散在调用处——上游改版时只改一处。
//
// **为什么是 `/security_groups` 而不是旧系统的 `func=...` 表单**：旧系统通过
// 自定义模块 HTML 提交 `{func: "createSecurityGroup", ...}`，那套接口没有版本
// 约定。本实现按结构化 REST 调；上游插件需要实现对应路径（已登记
// coordinatorTodo，属部署侧契约，不是本域能单方面决定的）。
const (
	securityGroupsPathFmt     = "/v1/hosts/%s/security_groups"
	securityGroupApplyPathFmt = "/v1/hosts/%s/security_groups/%s/apply"
	securityRulesPathFmt      = "/v1/hosts/%s/security_groups/%s/rules"
)

// 方向、协议、动作闭集（与契约 `SecurityGroupRuleInput` 的 enum 逐字一致）。
//
// tcp/udp 复用 vnc_nat.go 的 `ProtocolTCP` / `ProtocolUDP`：同一份上游对
// 「协议」只有一套写法，两份常量会在某次修改后分叉。
const (
	// DirectionIngress 入方向。
	DirectionIngress = "ingress"
	// DirectionEgress 出方向。
	DirectionEgress = "egress"

	// sgProtocolICMP ICMP（无端口语义，端口字段通常填 any）。
	sgProtocolICMP = "icmp"
	// sgProtocolAny 全部协议。
	sgProtocolAny = "any"

	// RuleActionAllow 允许。
	RuleActionAllow = "allow"
	// RuleActionDeny 拒绝。
	RuleActionDeny = "deny"
	// sgPortRangeAny 表示全部端口。
	sgPortRangeAny = "any"
)

// 文本上限（契约 maxLength）。
const (
	maxSecurityGroupNameRunes        = 64
	maxSecurityGroupDescriptionRunes = 255
	maxSecurityRuleDescriptionRunes  = 255
	maxPortRangeLen                  = 16
	maxCIDRLen                       = 43
	maxGroupIDLen                    = 64
)

// 端口范围闭集。
const (
	minSecurityPort = 1
	maxSecurityPort = 65535
)

// ── 领域模型 ───────────────────────────────────────────────────────────

// SecurityGroup 是一个安全组（契约 `SecurityGroup` 的领域表示）。
//
// `ID` 沿用上游的字符串形态：上游可能用自增整数或 UUID，对外契约一律字符串
// （避免 JS 精度丢失），内部不做数值解释。
type SecurityGroup struct {
	ID          string
	Name        string
	Description *string
	// Applied 报告该组是否已应用到当前服务的主机。
	Applied bool
	// RuleCount 是规则条数；上游未给出时为 0（契约 minimum 0）。
	RuleCount int32
}

// SecurityGroupRule 是一条安全组规则（契约 `SecurityGroupRule`）。
type SecurityGroupRule struct {
	ID          string
	Direction   string
	Protocol    string
	PortRange   string
	CIDR        string
	Action      string
	Description *string
}

// ErrSecurityGroupNotFound 表示安全组不存在或不属于该服务。
//
// 对外 **404**：越权与不存在同形，不泄露「这个组存在但不是你的」。
var ErrSecurityGroupNotFound = errors.New("services: 安全组不存在或不属于当前服务")

// ── 入参 ───────────────────────────────────────────────────────────────

// ListSecurityGroupsInput 是安全组列表的入参。
type ListSecurityGroupsInput struct {
	ServiceID uint64
	UserID    uint64
}

// CreateSecurityGroupInput 是建组入参。
type CreateSecurityGroupInput struct {
	ServiceID   uint64
	UserID      uint64
	Name        string
	Description *string
	// IdempotencyKey 由 HTTP 层从 `Idempotency-Key` 头取得并校验。
	IdempotencyKey string
}

// ApplySecurityGroupInput 是应用安全组的入参。
type ApplySecurityGroupInput struct {
	ServiceID      uint64
	UserID         uint64
	GroupID        string
	IdempotencyKey string
}

// ListSecurityGroupRulesInput 是规则列表入参。
type ListSecurityGroupRulesInput struct {
	ServiceID uint64
	UserID    uint64
	GroupID   string
}

// CreateSecurityGroupRuleInput 是建规则入参。
type CreateSecurityGroupRuleInput struct {
	ServiceID      uint64
	UserID         uint64
	GroupID        string
	Direction      string
	Protocol       string
	PortRange      string
	CIDR           string
	Action         string
	Description    *string
	IdempotencyKey string
}

// ── 用例 ───────────────────────────────────────────────────────────────

// SecurityGroupDeps 是安全组用例的构造参数。
type SecurityGroupDeps struct {
	Services ServiceRepository
	Targets  UpstreamTargetReader
	Recorder OperationRecorder
	Client   *plugincall.Client
	Clock    Clock
}

// SecurityGroupUseCase 执行安全组相关读写。
type SecurityGroupUseCase struct {
	services ServiceRepository
	targets  UpstreamTargetReader
	recorder OperationRecorder
	client   *plugincall.Client
	clock    Clock
}

// NewSecurityGroupUseCase 构造；任一依赖为 nil 直接拒绝（fail-closed）。
//
// Recorder 必填的理由：三个变更动作必须先留证据再调用。允许 nil 会让
// 「调用成功但没有任何记录」成为可能，而安全组变更直接影响实例可达性，
// 事后追查「谁在什么时候放开了 22 端口」只能靠证据链。
func NewSecurityGroupUseCase(deps *SecurityGroupDeps) (*SecurityGroupUseCase, error) {
	switch {
	case deps == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: SecurityGroupDeps 不能为 nil")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case deps.Targets == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpstreamTargetReader 不能为 nil（安全组无上游目标）")
	case deps.Recorder == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: OperationRecorder 不能为 nil（安全组变更必须留证据）")
	case deps.Client == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: plugincall.Client 不能为 nil（安全组需要调用上游插件）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &SecurityGroupUseCase{
		services: deps.Services,
		targets:  deps.Targets,
		recorder: deps.Recorder,
		client:   deps.Client,
		clock:    clock,
	}, nil
}

// List 返回某服务的全部安全组（已应用的排在前面）。
func (u *SecurityGroupUseCase) List(ctx context.Context, in *ListSecurityGroupsInput) ([]SecurityGroup, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	_, target, err := u.resolve(ctx, in.ServiceID, in.UserID, "读取安全组")
	if err != nil {
		return nil, err
	}
	return u.fetchGroups(ctx, target)
}

// Create 建一个安全组并返回上游确认后的对象。
func (u *SecurityGroupUseCase) Create(ctx context.Context, in *CreateSecurityGroupInput) (*SecurityGroup, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	name, err := validateSecurityGroupName(in.Name)
	if err != nil {
		return nil, err
	}
	description, err := validateDescription("description", in.Description, maxSecurityGroupDescriptionRunes)
	if err != nil {
		return nil, err
	}
	if err := requireIdempotencyKey(in.IdempotencyKey, "创建安全组"); err != nil {
		return nil, err
	}

	svc, target, err := u.resolve(ctx, in.ServiceID, in.UserID, "创建安全组")
	if err != nil {
		return nil, err
	}

	body := map[string]any{"name": name}
	if description != nil {
		body["description"] = *description
	}

	now := u.clock().UTC()
	opID, err := u.recorder.Start(ctx, &OperationRecord{
		ServiceID:   svc.ID,
		BindingID:   target.BindingID,
		PluginID:    target.Config.ID,
		ProviderKey: target.ProviderKey,
		Action:      "security_group.create",
		AttemptedAt: now,
		// **只记组名与是否有描述**：组描述可能含客户业务信息，证据链一旦落库
		// 就改不回来（与批量主机名审计同口径）。
		RequestMeta: sgRequestMeta(target.HostID, map[string]any{
			"name":     name,
			"has_desc": description != nil,
		}),
	})
	if err != nil {
		return nil, fmt.Errorf("services: 写入建组证据失败: %w", err)
	}

	resp, callErr := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID:       target.Config.ID,
		Method:         "POST",
		Path:           fmt.Sprintf(securityGroupsPathFmt, target.HostID),
		Body:           body,
		Timeout:        sgMutateTimeout,
		IdempotencyKey: in.IdempotencyKey,
	})
	if callErr != nil {
		finishAttempt(ctx, u.recorder, opID, attemptFailed, sgPluginErrorCode(callErr), "上游建组失败", u.clock())
		return nil, callErr
	}
	group, perr := parseSingleSecurityGroup(resp.Body)
	if perr != nil {
		// 上游 2xx 但内容不合约定：建组**可能已经成功**，不能返回 nil 让前端
		// 以为没建（用户会再建一次，撞上「组名已存在」）。
		finishAttempt(ctx, u.recorder, opID, attemptFailed, "response_unreadable",
			"上游建组响应不合约定", u.clock())
		return nil, fmt.Errorf("%w: 建组后响应缺少 id/name", plugincall.ErrUpstreamUnavailable)
	}
	finishAttempt(ctx, u.recorder, opID, attemptSuccess, "", "", u.clock())
	return group, nil
}

// Apply 把安全组应用到服务实例（变更类，带幂等键）。
//
// 先做第二层归属校验再调用：应用别人服务的组等于改写对方防火墙。
func (u *SecurityGroupUseCase) Apply(ctx context.Context, in *ApplySecurityGroupInput) (*ServiceOperation, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	groupID, err := normalizeGroupID(in.GroupID)
	if err != nil {
		return nil, err
	}
	if err := requireIdempotencyKey(in.IdempotencyKey, "应用安全组"); err != nil {
		return nil, err
	}

	svc, target, err := u.resolve(ctx, in.ServiceID, in.UserID, "应用安全组")
	if err != nil {
		return nil, err
	}
	if err := u.assertGroupOwned(ctx, target, groupID); err != nil {
		return nil, err
	}

	now := u.clock().UTC()
	opID, err := u.recorder.Start(ctx, &OperationRecord{
		ServiceID:   svc.ID,
		BindingID:   target.BindingID,
		PluginID:    target.Config.ID,
		ProviderKey: target.ProviderKey,
		Action:      "security_group.apply",
		AttemptedAt: now,
		RequestMeta: sgRequestMeta(target.HostID, map[string]any{"group_id": groupID}),
	})
	if err != nil {
		return nil, fmt.Errorf("services: 写入应用安全组证据失败: %w", err)
	}

	_, callErr := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID:       target.Config.ID,
		Method:         "POST",
		Path:           fmt.Sprintf(securityGroupApplyPathFmt, target.HostID, groupID),
		Body:           map[string]any{"group_id": groupID},
		Timeout:        sgMutateTimeout,
		IdempotencyKey: in.IdempotencyKey,
	})
	if callErr != nil {
		finishAttempt(ctx, u.recorder, opID, attemptFailed, sgPluginErrorCode(callErr), "上游应用安全组失败", u.clock())
		return nil, callErr
	}
	finishAttempt(ctx, u.recorder, opID, attemptSuccess, "", "", u.clock())

	// 202 语义：上游已受理，**不代表规则已全部生效**。status 恒 pending，
	// 写成 succeeded 会让前端停止轮询（与 power.go 同口径）。
	message := "安全组应用指令已发送"
	return &ServiceOperation{
		ID:        opID,
		Action:    "security_group.apply",
		Status:    "pending",
		Actor:     "client",
		Message:   &message,
		StartedAt: &now,
		CreatedAt: now,
	}, nil
}

// ListRules 返回某安全组的规则。
func (u *SecurityGroupUseCase) ListRules(ctx context.Context, in *ListSecurityGroupRulesInput) ([]SecurityGroupRule, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	groupID, err := normalizeGroupID(in.GroupID)
	if err != nil {
		return nil, err
	}
	_, target, err := u.resolve(ctx, in.ServiceID, in.UserID, "读取安全组规则")
	if err != nil {
		return nil, err
	}
	if err := u.assertGroupOwned(ctx, target, groupID); err != nil {
		return nil, err
	}
	return u.fetchRules(ctx, target, groupID)
}

// CreateRule 往安全组里新增一条规则。
func (u *SecurityGroupUseCase) CreateRule(ctx context.Context, in *CreateSecurityGroupRuleInput) (*SecurityGroupRule, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	groupID, err := normalizeGroupID(in.GroupID)
	if err != nil {
		return nil, err
	}
	direction, err := normalizeDirection(in.Direction)
	if err != nil {
		return nil, err
	}
	protocol, err := normalizeRuleProtocol(in.Protocol)
	if err != nil {
		return nil, err
	}
	portRange, err := validatePortRange(in.PortRange)
	if err != nil {
		return nil, err
	}
	cidr, err := validateCIDR(in.CIDR)
	if err != nil {
		return nil, err
	}
	action, err := normalizeRuleAction(in.Action)
	if err != nil {
		return nil, err
	}
	description, err := validateDescription("description", in.Description, maxSecurityRuleDescriptionRunes)
	if err != nil {
		return nil, err
	}
	if err := requireIdempotencyKey(in.IdempotencyKey, "新增安全组规则"); err != nil {
		return nil, err
	}

	svc, target, err := u.resolve(ctx, in.ServiceID, in.UserID, "新增安全组规则")
	if err != nil {
		return nil, err
	}
	if err := u.assertGroupOwned(ctx, target, groupID); err != nil {
		return nil, err
	}

	body := map[string]any{
		"direction":  direction,
		"protocol":   protocol,
		"port_range": portRange,
		"cidr":       cidr,
		"action":     action,
	}
	if description != nil {
		body["description"] = *description
	}

	now := u.clock().UTC()
	opID, err := u.recorder.Start(ctx, &OperationRecord{
		ServiceID:   svc.ID,
		BindingID:   target.BindingID,
		PluginID:    target.Config.ID,
		ProviderKey: target.ProviderKey,
		Action:      "security_rule.create",
		AttemptedAt: now,
		RequestMeta: sgRequestMeta(target.HostID, map[string]any{
			"group_id":   groupID,
			"direction":  direction,
			"protocol":   protocol,
			"port_range": portRange,
			"cidr":       cidr,
			"action":     action,
		}),
	})
	if err != nil {
		return nil, fmt.Errorf("services: 写入建规则证据失败: %w", err)
	}

	resp, callErr := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID:       target.Config.ID,
		Method:         "POST",
		Path:           fmt.Sprintf(securityRulesPathFmt, target.HostID, groupID),
		Body:           body,
		Timeout:        sgMutateTimeout,
		IdempotencyKey: in.IdempotencyKey,
	})
	if callErr != nil {
		finishAttempt(ctx, u.recorder, opID, attemptFailed, sgPluginErrorCode(callErr), "上游建规则失败", u.clock())
		return nil, callErr
	}
	rule, perr := parseSingleSecurityRule(resp.Body)
	if perr != nil {
		finishAttempt(ctx, u.recorder, opID, attemptFailed, "response_unreadable",
			"上游建规则响应不合约定", u.clock())
		return nil, fmt.Errorf("%w: 建规则后响应缺少 id", plugincall.ErrUpstreamUnavailable)
	}
	finishAttempt(ctx, u.recorder, opID, attemptSuccess, "", "", u.clock())
	return rule, nil
}

// DeleteSecurityGroupRuleInput 是删除规则的入参。
type DeleteSecurityGroupRuleInput struct {
	ServiceID      uint64
	UserID         uint64
	GroupID        string
	RuleID         string
	IdempotencyKey string
}

// DeleteRule 删除一条安全组规则。
//
// 与 CreateRule 同一条链路：读服务 → 归属校验 → 解析上游目标 → 留证据 → 调上游。
// **必须先 `assertGroupOwned`**：只校验服务归属不够——用户可以拿自己服务下的
// 任意 group_id 去删别人组的规则，如果上游按 group_id 授权的话。
func (u *SecurityGroupUseCase) DeleteRule(ctx context.Context, in *DeleteSecurityGroupRuleInput) error {
	if in == nil {
		return errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	groupID, err := normalizeGroupID(in.GroupID)
	if err != nil {
		return err
	}
	ruleID, err := normalizeGroupID(in.RuleID) // 规则 ID 与组 ID 同一字符集
	if err != nil {
		return errs.New(errs.CodePLTValidationFailed, "规则 ID 非法").
			WithFields(errs.FieldError{Field: "rule_id", Message: "非法"})
	}
	if err := requireIdempotencyKey(in.IdempotencyKey, "删除安全组规则"); err != nil {
		return err
	}

	svc, target, err := u.resolve(ctx, in.ServiceID, in.UserID, "删除安全组规则")
	if err != nil {
		return err
	}
	if err := u.assertGroupOwned(ctx, target, groupID); err != nil {
		return err
	}

	now := u.clock().UTC()
	opID, err := u.recorder.Start(ctx, &OperationRecord{
		ServiceID:   svc.ID,
		BindingID:   target.BindingID,
		PluginID:    target.Config.ID,
		ProviderKey: target.ProviderKey,
		Action:      "security_rule.delete",
		AttemptedAt: now,
		RequestMeta: sgRequestMeta(target.HostID, map[string]any{
			"group_id": groupID, "rule_id": ruleID,
		}),
	})
	if err != nil {
		return fmt.Errorf("services: 写入删规则证据失败: %w", err)
	}

	_, callErr := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID:       target.Config.ID,
		Method:         "DELETE",
		Path:           fmt.Sprintf(securityRulesPathFmt+"/%s", target.HostID, groupID, ruleID),
		Timeout:        sgMutateTimeout,
		IdempotencyKey: in.IdempotencyKey,
	})
	if callErr != nil {
		finishAttempt(ctx, u.recorder, opID, attemptFailed, sgPluginErrorCode(callErr), "上游删规则失败", u.clock())
		return callErr
	}
	finishAttempt(ctx, u.recorder, opID, attemptSuccess, "", "", u.clock())
	return nil
}

// ── 内部：解析服务与上游目标 ───────────────────────────────────────────

// resolve 做「读服务 → 归属校验 → 状态门槛 → 解析上游目标」四步。
//
// 状态门槛用 `consoleReachable`（运行中 / 已暂停）：安全组是救火通道，
// 欠费停服时用户最需要放宽端口把数据取出来。终止/开通中/异常一律 409。
func (u *SecurityGroupUseCase) resolve(
	ctx context.Context, serviceID, userID uint64, action string,
) (*Service, *UpstreamTarget, error) {
	svc, err := loadOwn(ctx, u.services, serviceID, userID)
	if err != nil {
		return nil, nil, err
	}
	if !consoleReachable(svc.Status) {
		return nil, nil, errStateConflict(fmt.Sprintf(
			"服务当前状态为 %s，不允许%s", svc.Status, action))
	}
	target, err := u.targets.ResolveTarget(ctx, svc.ID)
	if err != nil {
		return nil, nil, err
	}
	if target == nil || target.Config == nil || strings.TrimSpace(target.HostID) == "" {
		return nil, nil, ErrUpstreamNotConfigured
	}
	return svc, target, nil
}

// assertGroupOwned 是第二层归属校验：gid 必须出现在该服务主机的安全组列表里。
//
// **列表拉取失败时直接上抛**（502/503）：无法确认归属就不能执行。
// 返回的错误保留原始哨兵，HTTP 层据此映射状态码。
func (u *SecurityGroupUseCase) assertGroupOwned(
	ctx context.Context, target *UpstreamTarget, groupID string,
) error {
	groups, err := u.fetchGroups(ctx, target)
	if err != nil {
		return err
	}
	for i := range groups {
		if groups[i].ID == groupID {
			return nil
		}
	}
	// 与「不存在」同形：不泄露「这个组存在但属于别的服务」。
	return ErrSecurityGroupNotFound
}

// fetchGroups 拉一次上游安全组列表（List / 归属校验共用）。
func (u *SecurityGroupUseCase) fetchGroups(
	ctx context.Context, target *UpstreamTarget,
) ([]SecurityGroup, error) {
	resp, err := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		Method:   "GET",
		Path:     fmt.Sprintf(securityGroupsPathFmt, target.HostID),
		Timeout:  sgQueryTimeout,
	})
	if err != nil {
		return nil, err
	}
	groups, skipped, perr := parseSecurityGroups(resp.Body)
	if perr != nil {
		// 上游 200 但内容不合约定：按「上游不可达」暴露（502）。
		// 不返回空列表——「读失败」伪装成「没有安全组」会让用户以为组被删了。
		return nil, fmt.Errorf("%w: 响应不是合法的安全组列表", plugincall.ErrUpstreamUnavailable)
	}
	if skipped > 0 {
		// 单条坏数据跳过而不是整列表 502：一条缺字段的组不该让其余组不可见。
		// 但必须可观测——跳过意味着界面上「少了一条」，用户会以为组被删了。
		slog.WarnContext(ctx, "services: 上游安全组列表中有条目无法解析，已跳过",
			slog.String("host_id", target.HostID),
			slog.Int("skipped", skipped))
	}
	sortGroups(groups)
	return groups, nil
}

// fetchRules 拉一次上游规则列表。
func (u *SecurityGroupUseCase) fetchRules(
	ctx context.Context, target *UpstreamTarget, groupID string,
) ([]SecurityGroupRule, error) {
	resp, err := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		Method:   "GET",
		Path:     fmt.Sprintf(securityRulesPathFmt, target.HostID, groupID),
		Timeout:  sgQueryTimeout,
	})
	if err != nil {
		return nil, err
	}
	rules, skipped, perr := parseSecurityRules(resp.Body)
	if perr != nil {
		return nil, fmt.Errorf("%w: 响应不是合法的规则列表", plugincall.ErrUpstreamUnavailable)
	}
	if skipped > 0 {
		slog.WarnContext(ctx, "services: 上游安全组规则中有条目无法解析，已跳过",
			slog.String("host_id", target.HostID),
			slog.String("group_id", groupID),
			slog.Int("skipped", skipped))
	}
	return rules, nil
}

// sortGroups 让列表次序稳定：已应用 → 名称 → ID。
//
// 上游顺序不保证。已应用排最前是产品语义：用户打开页面最想看的是
// 「现在生效的是哪个组」。名称用字节序：安全组名以 ASCII 为主，
// 中文名的字节序虽不等于拼音序，但至少是**确定的**，不会因上游返回顺序抖动。
func sortGroups(groups []SecurityGroup) {
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].Applied != groups[j].Applied {
			return groups[i].Applied
		}
		if groups[i].Name != groups[j].Name {
			return groups[i].Name < groups[j].Name
		}
		return groups[i].ID < groups[j].ID
	})
}

// ── 校验 ───────────────────────────────────────────────────────────────

// normalizeGroupID 校验路径里的安全组 ID。
//
// **必须在拼进 URL 前校验**：`plugincall` 不对 path 做转义（它只做 query 的
// RFC3986 编码），一个含 `/` 或 `..` 的 gid 会改写请求路径，把「读某组规则」
// 变成「打另一个上游端点」。闭集为字母/数字/下划线/点/连字符，长度 ≤64。
func normalizeGroupID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "安全组 ID 不能为空").
			WithFields(errs.FieldError{Field: "gid", Message: "必填"})
	}
	if len(id) > maxGroupIDLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"安全组 ID 过长：%d 字符，最多 %d", len(id), maxGroupIDLen).
			WithFields(errs.FieldError{Field: "gid", Message: fmt.Sprintf("最多 %d 个字符", maxGroupIDLen)})
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
		default:
			return "", errs.New(errs.CodePLTValidationFailed,
				"安全组 ID 含非法字符（只允许字母、数字、-、_、.）").
				WithFields(errs.FieldError{Field: "gid", Message: "含非法字符"})
		}
	}
	return id, nil
}

// validateSecurityGroupName 校验组名（必填，去空白，≤64 字符）。
func validateSecurityGroupName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "安全组名称不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "必填"})
	}
	if n := utf8.RuneCountInString(name); n > maxSecurityGroupNameRunes {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"安全组名称过长：%d 字符，最多 %d", n, maxSecurityGroupNameRunes).
			WithFields(errs.FieldError{
				Field:   "name",
				Message: fmt.Sprintf("最多 %d 个字符", maxSecurityGroupNameRunes),
			})
	}
	if hasControlRune(name) {
		return "", errs.New(errs.CodePLTValidationFailed, "安全组名称不能包含控制字符").
			WithFields(errs.FieldError{Field: "name", Message: "不能包含控制字符"})
	}
	return name, nil
}

// validateDescription 校验可空描述（去空白，空串 → nil，≤max 字符）。
//
// 空串归一为 nil 而不是保留空串：契约里 description 是 `['string','null']`，
// 「提交了空描述」与「没提交」在展示上没有区别，两种形态并存只会让前端
// 需要判两次空。
func validateDescription(field string, raw *string, maxRunes int) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	desc := strings.TrimSpace(*raw)
	if desc == "" {
		return nil, nil
	}
	if n := utf8.RuneCountInString(desc); n > maxRunes {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"%s 过长：%d 字符，最多 %d", field, n, maxRunes).
			WithFields(errs.FieldError{Field: field, Message: fmt.Sprintf("最多 %d 个字符", maxRunes)})
	}
	if hasControlRune(desc) {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "%s 不能包含控制字符", field).
			WithFields(errs.FieldError{Field: field, Message: "不能包含控制字符"})
	}
	return &desc, nil
}

// hasControlRune 报告字符串是否含控制字符。
func hasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// normalizeDirection 校验方向（ingress / egress）。
func normalizeDirection(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DirectionIngress, DirectionEgress:
		return strings.ToLower(strings.TrimSpace(raw)), nil
	default:
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"direction 非法：%q（只允许 ingress / egress）", raw).
			WithFields(errs.FieldError{Field: "direction", Message: "只允许 ingress / egress"})
	}
}

// normalizeRuleProtocol 校验协议（tcp / udp / icmp / any）。
func normalizeRuleProtocol(raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	switch p {
	case ProtocolTCP, ProtocolUDP, sgProtocolICMP, sgProtocolAny:
		return p, nil
	default:
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"protocol 非法：%q（只允许 tcp / udp / icmp / any）", raw).
			WithFields(errs.FieldError{Field: "protocol", Message: "只允许 tcp / udp / icmp / any"})
	}
}

// normalizeRuleAction 校验动作，空串按契约默认 `allow`。
func normalizeRuleAction(raw string) (string, error) {
	a := strings.ToLower(strings.TrimSpace(raw))
	switch a {
	case "":
		// 契约 default: allow。空串是「没传」，不是「传了非法值」。
		return RuleActionAllow, nil
	case RuleActionAllow, RuleActionDeny:
		return a, nil
	default:
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"action 非法：%q（只允许 allow / deny）", raw).
			WithFields(errs.FieldError{Field: "action", Message: "只允许 allow / deny"})
	}
}

// validatePortRange 校验端口范围。
//
// 接受：`any`、单个端口（`22`）、区间（`80-90`）。其余一律 422——
// 上游对非法端口字符串的处理各不相同（有的截断、有的开放全部端口），
// 让一个拼错的 `22,80` 静默变成「全放通」是灾难。
func validatePortRange(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "port_range 不能为空").
			WithFields(errs.FieldError{Field: "port_range", Message: "必填"})
	}
	if len(v) > maxPortRangeLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"port_range 过长：%d 字符，最多 %d", len(v), maxPortRangeLen).
			WithFields(errs.FieldError{Field: "port_range", Message: fmt.Sprintf("最多 %d 个字符", maxPortRangeLen)})
	}
	if v == sgPortRangeAny {
		return v, nil
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		start, serr := strconv.Atoi(strings.TrimSpace(v[:i]))
		end, eerr := strconv.Atoi(strings.TrimSpace(v[i+1:]))
		if serr != nil || eerr != nil || start < minSecurityPort || end > maxSecurityPort || start > end {
			return "", errs.Newf(errs.CodePLTValidationFailed,
				"port_range 非法：%q（应形如 22 / 80-90 / any，且 1 ≤ 起 ≤ 止 ≤ 65535）", raw).
				WithFields(errs.FieldError{Field: "port_range", Message: "应形如 22 / 80-90 / any"})
		}
		return fmt.Sprintf("%d-%d", start, end), nil
	}
	port, perr := strconv.Atoi(v)
	if perr != nil || port < minSecurityPort || port > maxSecurityPort {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"port_range 非法：%q（应形如 22 / 80-90 / any，且 1 ≤ 端口 ≤ 65535）", raw).
			WithFields(errs.FieldError{Field: "port_range", Message: "应形如 22 / 80-90 / any"})
	}
	return strconv.Itoa(port), nil
}

// validateCIDR 校验来源/目标网段。
//
// 接受 `10.0.0.0/8` 这类 CIDR 或单个 IP（`1.2.3.4`）。不接受 `any`：
// 契约描述是 CIDR，而 `any` 在不同上游语义不同（有的等于 0.0.0.0/0，
// 有的等于全部地址族）。让用户显式写 `0.0.0.0/0` 比猜测安全。
func validateCIDR(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "cidr 不能为空").
			WithFields(errs.FieldError{Field: "cidr", Message: "必填"})
	}
	if len(v) > maxCIDRLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"cidr 过长：%d 字符，最多 %d", len(v), maxCIDRLen).
			WithFields(errs.FieldError{Field: "cidr", Message: fmt.Sprintf("最多 %d 个字符", maxCIDRLen)})
	}
	if _, _, err := net.ParseCIDR(v); err == nil {
		return v, nil
	}
	if ip := net.ParseIP(v); ip != nil {
		return v, nil
	}
	return "", errs.Newf(errs.CodePLTValidationFailed,
		"cidr 不是合法的网段或 IP：%q（应形如 0.0.0.0/0 或 1.2.3.4）", raw).
		WithFields(errs.FieldError{Field: "cidr", Message: "必须是合法 CIDR 或 IP"})
}

// requireIdempotencyKey 校验变更类动作的幂等键（域层兜底）。
//
// HTTP 层已经校验过一次；这里防「将来新增调用方（内部脚本/定时任务）忘了传」。
func requireIdempotencyKey(key, action string) error {
	if strings.TrimSpace(key) == "" {
		return errs.Newf(errs.CodePLTIdempotencyKeyInvalid, "%s必须提供 Idempotency-Key", action)
	}
	return nil
}

// sgRequestMeta 构造证据链的请求摘要（**不含凭据、不含描述文本**）。
func sgRequestMeta(hostID string, fields map[string]any) []byte {
	payload := make(map[string]any, len(fields)+1)
	payload["host_id"] = hostID
	for k, v := range fields {
		payload[k] = v
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		// 序列化失败只会发生在不可序列化的类型上，而这里全是 string/bool，
		// 属于编程错误；返回一个最小合法 JSON 比返回 nil（证据链缺摘要）可观测。
		return []byte(fmt.Sprintf(`{"host_id":%q}`, hostID))
	}
	return buf
}

// sgPluginErrorCode 把插件错误归类成证据链的 error_code（字符串形态）。
//
// `power.go` 的 `pluginErrorCode` 返回 `*string`（OperationRecorder.Finish 的
// 可空参数）；`finishAttempt` 收的是值类型并在空串时转 nil。本函数居中转换，
// 避免每个调用点各写一次解引用与 nil 判断。
func sgPluginErrorCode(err error) string {
	if code := pluginErrorCode(err); code != nil {
		return *code
	}
	return "upstream_error"
}

// ── 上游响应解析 ───────────────────────────────────────────────────────

// parseSecurityGroups 解析安全组列表。
//
// 接受的上游形状（由本函数消化差异，调用方不猜）：
//
//	[ {...}, {...} ]
//	{"data": [ {...} ]}
//	{"data": {"list": [ {...} ]}}
//	{"list": [...]} / {"security_groups": [...]} / {"groups": [...]}
//
// 返回 `skipped` 是「字段不合法被跳过」的条数。
func parseSecurityGroups(raw []byte) (groups []SecurityGroup, skipped int, err error) {
	if len(raw) == 0 {
		return nil, 0, errors.New("响应体为空")
	}
	items, err := extractObjectList(raw, "list", "items", "security_groups", "groups")
	if err != nil {
		return nil, 0, err
	}
	out := make([]SecurityGroup, 0, len(items))
	for _, item := range items {
		g, ok := decodeSecurityGroup(item)
		if !ok {
			skipped++
			continue
		}
		out = append(out, *g)
	}
	return out, skipped, nil
}

// parseSingleSecurityGroup 解析单组（建组后的响应）。
func parseSingleSecurityGroup(raw []byte) (*SecurityGroup, error) {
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
			// `{"data":{"group":{...}}}` 与 `{"data":{...}}` 都接受。
			if inner := firstJSONValue(nested, "group", "security_group"); len(inner) > 0 {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal(inner, &obj); err == nil && len(obj) > 0 {
					nested = obj
				}
			}
			top = nested
		}
	}
	g, ok := decodeSecurityGroupMap(top)
	if !ok {
		return nil, errors.New("安全组字段不合法（缺 id 或 name）")
	}
	return g, nil
}

// parseSecurityRules 解析规则列表。
func parseSecurityRules(raw []byte) (rules []SecurityGroupRule, skipped int, err error) {
	if len(raw) == 0 {
		return nil, 0, errors.New("响应体为空")
	}
	items, err := extractObjectList(raw, "list", "items", "rules")
	if err != nil {
		return nil, 0, err
	}
	out := make([]SecurityGroupRule, 0, len(items))
	for _, item := range items {
		r, ok := decodeSecurityRule(item)
		if !ok {
			skipped++
			continue
		}
		out = append(out, *r)
	}
	return out, skipped, nil
}

// parseSingleSecurityRule 解析单条规则（建规则后的响应）。
func parseSingleSecurityRule(raw []byte) (*SecurityGroupRule, error) {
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
			if inner := firstJSONValue(nested, "rule"); len(inner) > 0 {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal(inner, &obj); err == nil && len(obj) > 0 {
					nested = obj
				}
			}
			top = nested
		}
	}
	r, ok := decodeSecurityRuleMap(top)
	if !ok {
		return nil, errors.New("规则字段不合法")
	}
	return r, nil
}

// extractObjectList 从响应体里找出对象数组（剥掉 data / list / 具名键信封）。
func extractObjectList(raw []byte, keys ...string) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err == nil {
		return items, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, errors.New("响应不是 JSON")
	}
	if data, ok := top["data"]; ok && len(data) > 0 {
		if err := json.Unmarshal(data, &items); err == nil {
			return items, nil
		}
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(data, &nested); err == nil {
			if v := firstJSONValue(nested, keys...); len(v) > 0 {
				if err := json.Unmarshal(v, &items); err == nil {
					return items, nil
				}
			}
		}
	}
	if v := firstJSONValue(top, keys...); len(v) > 0 {
		if err := json.Unmarshal(v, &items); err == nil {
			return items, nil
		}
	}
	return nil, errors.New("响应不含数组")
}

// decodeSecurityGroup 把一条原始 JSON 解成领域组。
func decodeSecurityGroup(raw json.RawMessage) (*SecurityGroup, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false
	}
	return decodeSecurityGroupMap(fields)
}

// decodeSecurityGroupMap 从已解码的字段表构造组。
//
// id 与 name 缺一即判不合法：契约两者都 required，用空串占位会让前端
// 渲染出一个点不动的条目，比直接少一条更难排障。
func decodeSecurityGroupMap(fields map[string]json.RawMessage) (*SecurityGroup, bool) {
	id := firstJSONString(fields, "id", "group_id", "security_group_id")
	if id == "" {
		return nil, false
	}
	name := firstJSONString(fields, "name", "group_name", "title")
	if name == "" {
		return nil, false
	}
	g := &SecurityGroup{ID: id, Name: name}
	if desc := firstJSONString(fields, "description", "remark", "notes"); desc != "" {
		g.Description = &desc
	}
	if applied, ok := firstJSONBool(fields, "applied", "is_applied"); ok {
		g.Applied = applied
	}
	if n, ok := firstJSONCount(fields, "rule_count", "rules_count", "rule_num"); ok {
		g.RuleCount = n
	}
	return g, true
}

// decodeSecurityRule 把一条原始 JSON 解成领域规则；字段不合法返回 ok=false。
//
// **不折叠**未知方向/协议：把 `icmp` 说成 `tcp` 会让用户以为自己看的是
// TCP 规则。跳过或拒绝都比编造安全。
func decodeSecurityRule(raw json.RawMessage) (*SecurityGroupRule, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false
	}
	return decodeSecurityRuleMap(fields)
}

// decodeSecurityRuleMap 从已解码的字段表构造规则。
func decodeSecurityRuleMap(fields map[string]json.RawMessage) (*SecurityGroupRule, bool) {
	id := firstJSONString(fields, "id", "rule_id")
	if id == "" {
		return nil, false
	}
	direction, ok := directionFromUpstream(firstJSONString(fields, "direction", "dir"))
	if !ok {
		return nil, false
	}
	protocol, ok := ruleProtocolFromUpstream(firstJSONString(fields, "protocol", "proto"))
	if !ok {
		return nil, false
	}
	portRange := firstJSONString(fields, "port_range", "port", "ports")
	if portRange == "" {
		portRange = joinPortFields(fields)
	}
	if portRange == "" {
		return nil, false
	}
	cidr := firstJSONString(fields, "cidr", "ip", "source_ip", "remote_ip", "source")
	if cidr == "" {
		cidr = joinIPFields(fields)
	}
	if cidr == "" {
		return nil, false
	}
	action, ok := ruleActionFromUpstream(firstJSONString(fields, "action", "policy"))
	if !ok {
		return nil, false
	}

	r := &SecurityGroupRule{
		ID:        id,
		Direction: direction,
		Protocol:  protocol,
		PortRange: portRange,
		CIDR:      cidr,
		Action:    action,
	}
	if desc := firstJSONString(fields, "description", "remark", "notes"); desc != "" {
		r.Description = &desc
	}
	return r, true
}

// directionFromUpstream 归一上游的方向写法。
//
// 旧上游用 `in` / `out`（见旧系统 `normalizeSecurityRuleItem` 的
// direction_label 映射），部分新插件用 ingress/egress。两种都接受。
func directionFromUpstream(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DirectionIngress, "in", "inbound":
		return DirectionIngress, true
	case DirectionEgress, "out", "outbound":
		return DirectionEgress, true
	default:
		return "", false
	}
}

// ruleProtocolFromUpstream 归一上游的协议写法。
//
// `all` / `ip` 是部分插件对「全部协议」的写法，统一映射到契约的 `any`。
func ruleProtocolFromUpstream(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ProtocolTCP:
		return ProtocolTCP, true
	case ProtocolUDP:
		return ProtocolUDP, true
	case sgProtocolICMP, "icmpv6":
		return sgProtocolICMP, true
	case sgProtocolAny, "all", "ip":
		return sgProtocolAny, true
	default:
		return "", false
	}
}

// ruleActionFromUpstream 归一上游的动作写法（accept/drop 是 iptables 用语）。
func ruleActionFromUpstream(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		// 上游没给：按契约默认 allow（不是编造，是契约明文 default）。
		return RuleActionAllow, true
	case RuleActionAllow, "accept", "pass":
		return RuleActionAllow, true
	case RuleActionDeny, "drop", "reject", "block":
		return RuleActionDeny, true
	default:
		return "", false
	}
}

// joinPortFields 把 start_port/end_port 合成契约的 port_range。
func joinPortFields(fields map[string]json.RawMessage) string {
	start, okStart := firstJSONIntValue(fields, "start_port", "port_start")
	end, okEnd := firstJSONIntValue(fields, "end_port", "port_end")
	switch {
	case okStart && okEnd && start == end:
		return strconv.FormatInt(start, 10)
	case okStart && okEnd:
		return fmt.Sprintf("%d-%d", start, end)
	case okStart:
		return strconv.FormatInt(start, 10)
	case okEnd:
		return strconv.FormatInt(end, 10)
	default:
		return ""
	}
}

// joinIPFields 把 start_ip/end_ip 合成契约的 cidr 字段。
func joinIPFields(fields map[string]json.RawMessage) string {
	start := firstJSONString(fields, "start_ip", "ip_start")
	end := firstJSONString(fields, "end_ip", "ip_end")
	switch {
	case start != "" && end != "" && start == end:
		return start
	case start != "" && end != "":
		return start + "-" + end
	case start != "":
		return start
	default:
		return end
	}
}

// firstJSONBool 取第一个布尔字段（接受 bool / 0/1 / "true"/"1"）。
func firstJSONBool(fields map[string]json.RawMessage, keys ...string) (bool, bool) {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok || len(raw) == 0 {
			continue
		}
		var b bool
		if err := json.Unmarshal(raw, &b); err == nil {
			return b, true
		}
		var n int64
		if err := json.Unmarshal(raw, &n); err == nil {
			return n != 0, true
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "true", "1", "yes", "on":
				return true, true
			case "false", "0", "no", "off":
				return false, true
			}
		}
	}
	return false, false
}

// firstJSONCount 取第一个非负整数字段（负数与非法值视为「未给出」）。
func firstJSONCount(fields map[string]json.RawMessage, keys ...string) (int32, bool) {
	n, ok := firstJSONIntValue(fields, keys...)
	if !ok || n < 0 || n > 1<<31-1 {
		return 0, false
	}
	return int32(n), true
}

// firstJSONIntValue 取第一个整数字段（数字或数字字符串）。
func firstJSONIntValue(fields map[string]json.RawMessage, keys ...string) (int64, bool) {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok || len(raw) == 0 {
			continue
		}
		var n int64
		if err := json.Unmarshal(raw, &n); err == nil {
			return n, true
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if parsed, perr := strconv.ParseInt(strings.TrimSpace(s), 10, 64); perr == nil {
				return parsed, true
			}
		}
	}
	return 0, false
}
