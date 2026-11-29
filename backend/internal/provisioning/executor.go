package provisioning

// 开通执行器：把「已付款的账单 → catalog 服务实例（status=provisioning）」
// 推进为「上游已执行 → status=active + expires_at + 首份快照」。
//
// # 为什么需要执行器
//
// `BillingProvisioner` 只负责在本地建实例（status=0 开通中）并写一条
// `recorded` 证据；它**不调上游**（billing 域不 import 任何插件/上游客户端）。
// 执行器是该证据的下一跳：按租约执行一次上游开通，并把结果写成证据与快照。
//
// # 执行顺序（不可调换）
//
//  1. 读服务；已是 active → 幂等返回（同一服务重复触发不重复开通）；
//  2. 抢租约（CAS）；抢不到返回 ErrLeaseBusy，不调上游；
//  3. 解析上游绑定；人工型直接落 recorded 证据转人工，**不调上游**；
//  4. 调上游（窄接口，注入实现）；
//  5. 写证据（append-only；失败必须带 error_message）；
//  6. 推进 catalog 状态与 expires_at；
//  7. 写首份连接 / 运行态快照；
//  8. 释放租约（defer）。
//
// 第 6 步失败不回滚第 5 步：证据记录的是「上游确实执行过」，状态推进失败
// 由下一次执行或人工修复；把成功证据改成失败反而丢失事实。
//
// # 域边界
//
// 本包不 import catalog/billing/plugin；服务状态、绑定解析、上游调用、快照
// 落库全部通过接口注入，由 `cmd/adapter` 桥接。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrManualProvision 表示商品是人工开通型：这是预期状态，不是错误。
var ErrManualProvision = errors.New("provisioning: 商品需人工开通")

// ErrBindingMissing 表示商品应有上游绑定但没有任何启用绑定（运营漏配）。
var ErrBindingMissing = errors.New("provisioning: 商品未配置上游绑定")

// ErrLeaseBusy 表示服务已被其他执行者租约占用。
var ErrLeaseBusy = errors.New("provisioning: 服务已被其他执行者加锁，跳过本次执行")

// ErrUpstreamUnavailable 表示上游执行器未配置（生产未接插件客户端）。
var ErrUpstreamUnavailable = errors.New("provisioning: 上游执行器未配置")

// ErrServiceNotProvisionable 表示服务状态不允许开通（已终止/已失败需人工重置）。
var ErrServiceNotProvisionable = errors.New("provisioning: 服务状态不允许开通")

// ServiceState 是执行器需要的最小服务视图（catalog 域投影）。
type ServiceState struct {
	ID           uint64
	UserID       uint64
	ProductID    uint64
	Status       string // provisioning/active/failed/suspended/terminated
	BillingCycle string
	ExpiresAt    *time.Time
}

// ServiceStateRepository 是服务状态与租约的写能力面。
type ServiceStateRepository interface {
	// GetForProvision 读服务；不存在返回 (nil, nil)。
	GetForProvision(ctx context.Context, serviceID uint64) (*ServiceState, error)
	// AcquireLease 以 CAS 抢占租约；返回是否抢到。
	AcquireLease(ctx context.Context, serviceID uint64, token string, until time.Time) (bool, error)
	// ReleaseLease 释放自己持有的租约（token 不匹配时不影响他人）。
	ReleaseLease(ctx context.Context, serviceID uint64, token string) error
	// MarkProvisioned 推进 status=active 并写 expires_at（CAS 由实现保证）。
	MarkProvisioned(ctx context.Context, serviceID uint64, expiresAt *time.Time) error
	// MarkFailed 推进 status=failed 并记录原因。
	MarkFailed(ctx context.Context, serviceID uint64, reason string) error
	// IncrementAttempts 递增 `provision_attempts` 并发回新值。
	IncrementAttempts(ctx context.Context, serviceID uint64) (uint32, error)
}

// AttemptRecorder 是证据链写入面（append-only）。
type AttemptRecorder interface {
	InsertAttempt(ctx context.Context, a *ProvisionAttempt) (uint64, error)
}

// SnapshotRecorder 是首份快照写入面。
type SnapshotRecorder interface {
	UpsertConnectionSnapshot(ctx context.Context, s *ConnectionSnapshot) error
	UpsertRuntimeSnapshot(ctx context.Context, s *RuntimeSnapshot) error
}

// ResolvedBinding 是「商品 → 上游」解析结果（catalog 域的脱敏投影）。
type ResolvedBinding struct {
	BindingID         uint64
	PluginID          uint64
	ProviderKey       string
	UpstreamProductID string
	AutoSetup         bool
}

// BindingResolver 解析开通使用的上游绑定。
type BindingResolver interface {
	// Resolve 返回绑定；人工型返回 ErrManualProvision，
	// 未配置返回 ErrBindingMissing，多个启用绑定同样返回 ErrBindingMissing
	// （歧义不可自动挑一个）。
	Resolve(ctx context.Context, productID uint64) (*ResolvedBinding, error)
}

// UpstreamProvisionRequest 是一次上游开通请求（不含凭据；凭据由上游实现自行解析）。
type UpstreamProvisionRequest struct {
	ServiceID         uint64
	UserID            uint64
	ProductID         uint64
	PluginID          uint64
	ProviderKey       string
	UpstreamProductID string
	BillingCycle      string
}

// UpstreamProvisionResult 是上游开通结果。
type UpstreamProvisionResult struct {
	UpstreamServiceID string
	Hostname          string
	IPAddress         string
	Port              uint32
	ConnectionJSON    json.RawMessage
	RuntimeJSON       json.RawMessage
	StatusKey         string
	ExpiresAt         *time.Time
	ResponseMeta      json.RawMessage
}

// UpstreamExecutor 是上游开通的窄接口；未配置时返回 ErrUpstreamUnavailable。
type UpstreamExecutor interface {
	Provision(ctx context.Context, in UpstreamProvisionRequest) (*UpstreamProvisionResult, error)
}

// ExecOutcome 是一次执行的结果分类。
type ExecOutcome string

const (
	// OutcomeProvisioned 上游执行成功，服务已 active 并写快照。
	OutcomeProvisioned ExecOutcome = "provisioned"
	// OutcomeManual 人工开通型，已落 recorded 证据，等待人工接手。
	OutcomeManual ExecOutcome = "manual"
	// OutcomeAlreadyActive 服务已 active，幂等返回。
	OutcomeAlreadyActive ExecOutcome = "already_active"
)

// ExecResult 是执行结果。
type ExecResult struct {
	ServiceID uint64
	Outcome   ExecOutcome
	AttemptID uint64
	ExpiresAt *time.Time
}

// Executor 执行一次开通。
type Executor struct {
	states    ServiceStateRepository
	attempts  AttemptRecorder
	snapshots SnapshotRecorder
	bindings  BindingResolver
	upstream  UpstreamExecutor
	leaseTTL  time.Duration
	now       func() time.Time
}

// NewExecutor 构造；依赖全 fail-closed。
func NewExecutor(
	states ServiceStateRepository,
	attempts AttemptRecorder,
	snapshots SnapshotRecorder,
	bindings BindingResolver,
	upstream UpstreamExecutor,
) (*Executor, error) {
	switch {
	case states == nil:
		return nil, errors.New("provisioning: ServiceStateRepository 不能为 nil")
	case attempts == nil:
		return nil, errors.New("provisioning: AttemptRecorder 不能为 nil（证据链不可缺）")
	case snapshots == nil:
		return nil, errors.New("provisioning: SnapshotRecorder 不能为 nil")
	case bindings == nil:
		return nil, errors.New("provisioning: BindingResolver 不能为 nil")
	case upstream == nil:
		return nil, errors.New("provisioning: UpstreamExecutor 不能为 nil（未配置请用显式桩）")
	}
	return &Executor{
		states: states, attempts: attempts, snapshots: snapshots,
		bindings: bindings, upstream: upstream,
		leaseTTL: 5 * time.Minute,
		now:      func() time.Time { return time.Now().UTC() },
	}, nil
}

// Execute 执行一次开通。
//
// 返回的业务错误（ErrManualProvision / ErrBindingMissing / ErrLeaseBusy /
// ErrUpstreamUnavailable）都已在证据或状态里留痕，调用方按需告警即可。
func (e *Executor) Execute(ctx context.Context, serviceID uint64) (*ExecResult, error) {
	if serviceID == 0 {
		return nil, errors.New("provisioning: serviceID 不能为 0")
	}
	svc, err := e.states.GetForProvision(ctx, serviceID)
	if err != nil {
		return nil, fmt.Errorf("provisioning: 读取服务 %d 失败: %w", serviceID, err)
	}
	if svc == nil {
		return nil, fmt.Errorf("provisioning: 服务 %d 不存在", serviceID)
	}
	if svc.Status == "active" {
		return &ExecResult{ServiceID: serviceID, Outcome: OutcomeAlreadyActive, ExpiresAt: svc.ExpiresAt}, nil
	}
	if svc.Status != "provisioning" && svc.Status != "failed" {
		return nil, fmt.Errorf("%w：当前状态 %q", ErrServiceNotProvisionable, svc.Status)
	}

	token, err := leaseToken()
	if err != nil {
		return nil, err
	}
	now := e.now()
	acquired, err := e.states.AcquireLease(ctx, serviceID, token, now.Add(e.leaseTTL))
	if err != nil {
		return nil, fmt.Errorf("provisioning: 抢占服务 %d 租约失败: %w", serviceID, err)
	}
	if !acquired {
		return nil, ErrLeaseBusy
	}
	defer func() {
		// 释放失败不回传：主结果已产生，租约到期会自动失效；
		// 把释放失败升级成业务失败会让调用方误以为开通失败而重试。
		_ = e.states.ReleaseLease(ctx, serviceID, token)
	}()

	binding, err := e.bindings.Resolve(ctx, svc.ProductID)
	if err != nil {
		switch {
		case errors.Is(err, ErrManualProvision):
			attemptID, aerr := e.attempts.InsertAttempt(ctx, &ProvisionAttempt{
				ServiceID:   &serviceID,
				Action:      ActionProvision,
				Status:      AttemptRecorded,
				AttemptedAt: &now,
			})
			if aerr != nil {
				return nil, fmt.Errorf("provisioning: 人工型服务写证据失败: %w", aerr)
			}
			return &ExecResult{ServiceID: serviceID, Outcome: OutcomeManual, AttemptID: attemptID}, nil
		case errors.Is(err, ErrBindingMissing):
			return nil, e.fail(ctx, svc, nil, "provision_binding_missing", err.Error())
		default:
			return nil, fmt.Errorf("provisioning: 解析服务 %d 的上游绑定失败: %w", serviceID, err)
		}
	}

	upstreamResult, uerr := e.upstream.Provision(ctx, UpstreamProvisionRequest{
		ServiceID:         serviceID,
		UserID:            svc.UserID,
		ProductID:         svc.ProductID,
		PluginID:          binding.PluginID,
		ProviderKey:       binding.ProviderKey,
		UpstreamProductID: binding.UpstreamProductID,
		BillingCycle:      svc.BillingCycle,
	})
	if uerr != nil {
		return nil, e.fail(ctx, svc, binding, "provision_failed", uerr.Error())
	}
	if upstreamResult == nil {
		return nil, e.fail(ctx, svc, binding, "provision_failed", "上游未返回结果（实现违约）")
	}

	expiresAt := upstreamResult.ExpiresAt
	if expiresAt == nil {
		expiresAt = expiresAtFrom(now, svc.BillingCycle)
	}

	// 先推进状态，再写证据：状态推进失败时证据不能记 success，
	// 否则「证据说成功、服务仍开通中」会被下一次重试当成已完成。
	if err := e.states.MarkProvisioned(ctx, serviceID, expiresAt); err != nil {
		return nil, e.fail(ctx, svc, binding, "provision_state_failed", err.Error())
	}

	if _, err := e.states.IncrementAttempts(ctx, serviceID); err != nil {
		return nil, fmt.Errorf("provisioning: 服务 %d 状态已推进但尝试计数失败: %w", serviceID, err)
	}

	requestMeta, _ := json.Marshal(map[string]any{
		"service_id":          serviceID,
		"product_id":          svc.ProductID,
		"upstream_product_id": binding.UpstreamProductID,
	})
	attemptID, aerr := e.attempts.InsertAttempt(ctx, &ProvisionAttempt{
		ServiceID:                &serviceID,
		ServiceUpstreamBindingID: &binding.BindingID,
		PluginID:                 &binding.PluginID,
		ProviderKey:              strPtr(binding.ProviderKey),
		Action:                   ActionProvision,
		Status:                   AttemptSuccess,
		RequestMeta:              requestMeta,
		ResponseMeta:             upstreamResult.ResponseMeta,
		AttemptedAt:              &now,
	})
	if aerr != nil {
		return nil, fmt.Errorf("provisioning: 服务 %d 已开通但证据写入失败，需人工补记: %w", serviceID, aerr)
	}

	// 快照失败不回滚开通：服务已 active，快照由 sync 兜底刷新。
	if serr := e.writeSnapshots(ctx, svc, binding, upstreamResult, now); serr != nil {
		return &ExecResult{ServiceID: serviceID, Outcome: OutcomeProvisioned, AttemptID: attemptID, ExpiresAt: expiresAt},
			fmt.Errorf("provisioning: 服务 %d 已开通但首份快照写入失败（等待 sync 补写）: %w", serviceID, serr)
	}
	return &ExecResult{ServiceID: serviceID, Outcome: OutcomeProvisioned, AttemptID: attemptID, ExpiresAt: expiresAt}, nil
}

// fail 写一条失败证据、推进 failed 状态，并返回包装后的业务错误。
func (e *Executor) fail(ctx context.Context, svc *ServiceState, binding *ResolvedBinding, code, message string) error {
	now := e.now()
	attempt := &ProvisionAttempt{
		ServiceID:    &svc.ID,
		Action:       ActionProvision,
		Status:       AttemptFailed,
		ErrorCode:    strPtr(code),
		ErrorMessage: strPtr(message),
		AttemptedAt:  &now,
	}
	if binding != nil {
		attempt.ServiceUpstreamBindingID = &binding.BindingID
		attempt.PluginID = &binding.PluginID
		attempt.ProviderKey = strPtr(binding.ProviderKey)
	}
	if _, err := e.attempts.InsertAttempt(ctx, attempt); err != nil {
		return fmt.Errorf("provisioning: 服务 %d 开通失败且证据写入失败，需人工补记: %w", svc.ID, errors.Join(errors.New(message), err))
	}
	if err := e.states.MarkFailed(ctx, svc.ID, message); err != nil {
		return fmt.Errorf("provisioning: 服务 %d 开通失败且状态推进失败: %w", svc.ID, errors.Join(errors.New(message), err))
	}
	return fmt.Errorf("provisioning: 服务 %d 开通失败: %s", svc.ID, message)
}

// writeSnapshots 写首份连接与运行态快照。
func (e *Executor) writeSnapshots(ctx context.Context, svc *ServiceState, binding *ResolvedBinding, res *UpstreamProvisionResult, now time.Time) error {
	provider := strPtr(binding.ProviderKey)
	bindingID := &binding.BindingID
	pluginID := &binding.PluginID
	connection := &ConnectionSnapshot{
		ServiceID:                svc.ID,
		ServiceUpstreamBindingID: bindingID,
		PluginID:                 pluginID,
		ProviderKey:              provider,
		ConnectionType:           "default",
		Hostname:                 optionalStr(res.Hostname),
		IPAddress:                optionalStr(res.IPAddress),
		Port:                     optionalPort(res.Port),
		ConnectionJSON:           res.ConnectionJSON,
		CheckedAt:                &now,
	}
	if err := e.snapshots.UpsertConnectionSnapshot(ctx, connection); err != nil {
		return fmt.Errorf("连接快照: %w", err)
	}
	runtime := &RuntimeSnapshot{
		ServiceID:                svc.ID,
		ServiceUpstreamBindingID: bindingID,
		PluginID:                 pluginID,
		ProviderKey:              provider,
		StatusKey:                optionalStr(res.StatusKey),
		ResourceJSON:             res.RuntimeJSON,
		MetricsJSON:              res.RuntimeJSON,
		SnapshotJSON:             res.RuntimeJSON,
		SyncedAt:                 &now,
	}
	if err := e.snapshots.UpsertRuntimeSnapshot(ctx, runtime); err != nil {
		return fmt.Errorf("运行态快照: %w", err)
	}
	return nil
}

// expiresAtFrom 按计费周期计算到期时间；onetime 无到期时间。
func expiresAtFrom(now time.Time, cycle string) *time.Time {
	var out time.Time
	switch cycle {
	case "monthly":
		out = now.AddDate(0, 1, 0)
	case "quarterly":
		out = now.AddDate(0, 3, 0)
	case "annually", "yearly":
		out = now.AddDate(1, 0, 0)
	case "onetime":
		return nil
	default:
		// 未知周期不猜：一个月是最小常见周期，但宁可不写到期时间，
		// 也不能把半年/两年错算成一个月（会提前停服）。
		return nil
	}
	return &out
}

func leaseToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("provisioning: 生成租约令牌失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optionalStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optionalPort(p uint32) *uint32 {
	if p == 0 {
		return nil
	}
	return &p
}
