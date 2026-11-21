package services

// 电源动作（clientCreateServicePowerAction）与密码重置
// （clientResetServicePassword）两个**变更类**用例。
//
// # 为什么这两个放在一个文件
//
// 它们的执行链路完全同构：
//
//	读服务 → 校验归属 → 校验状态 → 解析上游目标（插件 + 主机）
//	→ 调插件 → 记录证据链
//
// 差别只在「调哪个上游路径、带什么体」。分成两个文件会让「状态门槛」
// 「证据链落点」「幂等键要求」各写两份，而这三条一旦漂移，就会出现
// 「开机要幂等键、改密不要」这种无法解释的不一致。
//
// # 变更类操作的两道闸门
//
//  1. **幂等键**：调用插件时必须带 `IdempotencyKey`。网络超时后重试，
//     插件侧要能识别「这是同一个请求」——否则会出现「关机成功了但响应丢了，
//     重试又关一次」，对电源是多余动作、对改密是「重试后新密码又变了」。
//     键由客户端提供（HTTP 层校验），域层只负责透传。
//  2. **证据链**：调插件**之前**先落一行 `provisioning_service_provision_attempts`
//     （attempt_status=recorded），调完再 CAS 成 success/failed。先落库再调用
//     的理由：调用成功但记录失败时，用户拿到 500 却已经关机了——那是最坏的
//     组合。先落库后调用，最坏情况是「证据行停在 recorded」，可被排障回放。
//
// # 并发（同一服务同时只允许一个电源动作）
//
// 契约明文：同一服务同时只允许一个电源动作，冲突返回 409。用 `ActionGuard`
// 表达，默认进程内实现；多实例部署必须换 Redis 实现（见 coordinatorTodo），
// 否则 N 个实例各自放行一个动作。
//
// # 密码
//
// 新密码明文**只在本次响应中出现一次**。本文件不记录、不写日志、不放进
// 证据链的 request_meta_json——证据链一旦落库就改不回来。
//
// # 密钥与错误
//
// 幂等键要求与 `handleCreateRenewal`（续费下单）同口径：缺键 422。
// 插件调用失败按哨兵映射：未配置 → 503、上游不可用 → 502、上游拒绝 → 422。

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// ── 动作枚举（契约闭集） ───────────────────────────────────────────────

// PowerAction 是契约 `clientCreateServicePowerAction` 的 action 枚举。
//
// **不直接透传上游的 on/off/reboot**：契约用 start/stop/restart/hard_stop，
// 上游用 on/off/reboot/hard_off。两套词汇的映射写在一处（UpstreamAction），
// 避免每个调用方各记一半。
type PowerAction string

const (
	// PowerStart 开机。
	PowerStart PowerAction = "start"
	// PowerStop 关机（软关）。
	PowerStop PowerAction = "stop"
	// PowerRestart 重启（软重启）。
	PowerRestart PowerAction = "restart"
	// PowerHardStop 强制关机。
	PowerHardStop PowerAction = "hard_stop"
)

// ParsePowerAction 解析并校验动作。
//
// 大小写与前后空白归一后再比对（` Stop ` 与 `stop` 等价）；闭集外的值一律
// 422——静默忽略会让「我发了 shutdown」变成一次无声的空操作。
func ParsePowerAction(raw string) (PowerAction, error) {
	switch PowerAction(strings.ToLower(strings.TrimSpace(raw))) {
	case PowerStart, PowerStop, PowerRestart, PowerHardStop:
		return PowerAction(strings.ToLower(strings.TrimSpace(raw))), nil
	default:
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"action 非法：%q（只允许 start / stop / restart / hard_stop）", raw).
			WithFields(errs.FieldError{
				Field:   "action",
				Message: "只允许 start / stop / restart / hard_stop",
			})
	}
}

// UpstreamAction 返回上游插件使用的动作名（与旧系统一致）。
func (a PowerAction) UpstreamAction() string {
	switch a {
	case PowerStart:
		return "on"
	case PowerStop:
		return "off"
	case PowerRestart:
		return "reboot"
	case PowerHardStop:
		return "hard_off"
	default:
		return ""
	}
}

// Label 返回中文动作名（供回执展示与证据链摘要）。
func (a PowerAction) Label() string {
	switch a {
	case PowerStart:
		return "开机"
	case PowerStop:
		return "关机"
	case PowerRestart:
		return "重启"
	case PowerHardStop:
		return "强制关机"
	default:
		return string(a)
	}
}

// ── 跨域能力契约 ───────────────────────────────────────────────────────

// UpstreamTarget 是一次插件调用的目标。
//
// `Config` 由适配器从「服务 → 上游绑定 → 供应商插件绑定」解析而来；
// **不含凭据**：凭据由 `plugincall.SecretResolver` 在发请求时单独取。
type UpstreamTarget struct {
	// Config 是插件调用配置（ID/Key/BaseURL/Headers）。
	Config *plugincall.PluginConfig
	// HostID 是上游服务 ID（`catalog_service_upstream_bindings.upstream_service_id`）。
	HostID string
	// ProviderKey 是上游 provider 标识（证据链与日志用）。
	ProviderKey string
	// BindingID 是 `catalog_service_upstream_bindings.id`（可空）。
	BindingID *uint64
}

// ErrUpstreamNotConfigured 表示服务没有可用的上游插件目标。
//
// **对外 503**：缺的是部署侧配置（绑定/基地址），不是调用方参数，
// 也不是上游暂时故障。用 502 会诱导客户端重试一个永远失败的动作。
var ErrUpstreamNotConfigured = errors.New("services: 服务的上游插件目标未配置")

// UpstreamTargetReader 解析服务的上游调用目标。
//
// 实现方（`cmd/adapter`）必须：
//   - 服务没有任何上游绑定时返回 `ErrUpstreamNotConfigured`；
//   - 绑定缺 `base_url` 或 `upstream_service_id` 时返回 `ErrUpstreamNotConfigured`；
//   - **不解析、不记录任何凭据**（凭据走 plugincall 的 SecretResolver）。
type UpstreamTargetReader interface {
	ResolveTarget(ctx context.Context, serviceID uint64) (*UpstreamTarget, error)
}

// OperationRecord 是一条证据链写入。
//
// `RequestMeta` / `ResponseMeta` 是 JSON；**禁止**放密码明文或凭据。
type OperationRecord struct {
	ServiceID   uint64
	BindingID   *uint64
	PluginID    uint64
	ProviderKey string
	Action      string
	AttemptedAt time.Time
	RequestMeta []byte
	// ResponseMeta 在 Start 时为 nil，由 Finish 补。
	ResponseMeta []byte
}

// OperationRecorder 写开通尝试证据链（append-only）。
//
// Start 返回行主键（即对外的 operation id）；Finish 把 recorded 落成终态。
type OperationRecorder interface {
	Start(ctx context.Context, rec *OperationRecord) (uint64, error)
	Finish(ctx context.Context, id uint64, status string, errCode, errMessage *string, at time.Time) error
}

// 证据链的终态取值（与 provisioning 迁移头一致）。
const (
	attemptRecorded = "recorded"
	attemptSuccess  = "success"
	attemptFailed   = "failed"
)

// ── 并发闸门 ───────────────────────────────────────────────────────────

// ErrActionInProgress 表示同一服务已有电源动作在执行（对外 409）。
var ErrActionInProgress = errors.New("services: 该服务已有电源动作在执行")

// ActionGuard 是「同一服务同时只允许一个电源动作」的互斥闸门。
type ActionGuard interface {
	// Acquire 尝试占用服务槽位。ok=false 表示已被占用。
	// 返回的 release 必须被调用（defer），即使调用失败。
	Acquire(ctx context.Context, serviceID uint64, ttl time.Duration) (release func(), ok bool, err error)
}

// MemoryActionGuard 是**仅单实例可用**的闸门。
//
// 用 map + 过期时间而不是 sync.Mutex 按 ID 建锁：条目需要按 TTL 自动失效，
// 否则进程崩溃留下的「进行中」会永久堵住该服务。
//
// 每次占用生成一个**令牌**，释放时只删令牌匹配的那一条：TTL 到期后别人
// 重新占用，前一个持有者迟到的 release 不能把新持有者的槽位删掉。
type MemoryActionGuard struct {
	mu    sync.Mutex
	until map[uint64]time.Time
	token map[uint64]uint64
	seq   uint64
	clock Clock
}

// NewMemoryActionGuard 构造进程内闸门。
func NewMemoryActionGuard(clock Clock) *MemoryActionGuard {
	if clock == nil {
		clock = time.Now
	}
	return &MemoryActionGuard{
		until: map[uint64]time.Time{},
		token: map[uint64]uint64{},
		clock: clock,
	}
}

// Acquire 实现 ActionGuard。
func (g *MemoryActionGuard) Acquire(_ context.Context, serviceID uint64, ttl time.Duration) (func(), bool, error) {
	if g == nil || g.until == nil || g.token == nil {
		return nil, false, errors.New("services: ActionGuard 未初始化（请用 NewMemoryActionGuard 构造）")
	}
	if serviceID == 0 {
		return nil, false, errors.New("services: serviceID 不能为 0")
	}
	now := g.clock()
	g.mu.Lock()
	defer g.mu.Unlock()
	if exp, ok := g.until[serviceID]; ok && exp.After(now) {
		return nil, false, nil
	}
	g.seq++
	mine := g.seq
	g.until[serviceID] = now.Add(ttl)
	g.token[serviceID] = mine
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		// 只删令牌匹配的那一条：若 TTL 已过、别人重新占用，删掉会破坏他的互斥。
		if g.token[serviceID] != mine {
			return
		}
		delete(g.until, serviceID)
		delete(g.token, serviceID)
	}, true, nil
}

// ── 电源动作 ───────────────────────────────────────────────────────────

// powerActionTTL 是一次电源动作的闸门租约。
//
// 取 60 秒：上游受理是同步的，60 秒足够覆盖一次正常的插件往返；
// 取太长会让一次失败留下的槽位堵住用户一分钟。
const powerActionTTL = 60 * time.Second

// powerCallTimeout 是电源动作的插件调用超时。
//
// 变更类 30 秒（见 plugincall.DefaultTimeout 注释的分档建议）。
const powerCallTimeout = 30 * time.Second

// PowerInput 是电源动作入参。
type PowerInput struct {
	ServiceID      uint64
	UserID         uint64
	Action         string
	IdempotencyKey string
}

// ServiceOperation 是一次变更动作的对外回执（契约 `ServiceOperation`）。
type ServiceOperation struct {
	ID         uint64
	Action     string
	Status     string
	Actor      string
	Message    *string
	StartedAt  *time.Time
	FinishedAt *time.Time
	CreatedAt  time.Time
}

// PowerUseCase 执行电源动作。
type PowerUseCase struct {
	services ServiceRepository
	targets  UpstreamTargetReader
	recorder OperationRecorder
	client   *plugincall.Client
	guard    ActionGuard
	clock    Clock
}

// PowerDeps 是电源用例的构造参数。
type PowerDeps struct {
	Services ServiceRepository
	Targets  UpstreamTargetReader
	Recorder OperationRecorder
	Client   *plugincall.Client
	Guard    ActionGuard
	Clock    Clock
}

// NewPowerUseCase 构造；任一依赖为 nil 直接拒绝（fail-closed）。
func NewPowerUseCase(deps *PowerDeps) (*PowerUseCase, error) {
	switch {
	case deps == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: PowerDeps 不能为 nil")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case deps.Targets == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpstreamTargetReader 不能为 nil（电源动作无上游目标）")
	case deps.Recorder == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: OperationRecorder 不能为 nil（变更动作必须留证据）")
	case deps.Client == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: plugincall.Client 不能为 nil（电源动作需要调用上游插件）")
	case deps.Guard == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ActionGuard 不能为 nil（并发闸门缺失）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &PowerUseCase{
		services: deps.Services,
		targets:  deps.Targets,
		recorder: deps.Recorder,
		client:   deps.Client,
		guard:    deps.Guard,
		clock:    clock,
	}, nil
}

// Execute 执行电源动作并返回受理回执。
//
// 返回 202 语义：上游已受理，**不代表已开机/关机完成**。因此回执的
// status 恒为 `pending`——把「已受理」写成 `succeeded` 会让前端停止轮询。
func (u *PowerUseCase) Execute(ctx context.Context, in *PowerInput) (*ServiceOperation, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	action, err := ParsePowerAction(in.Action)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		// 域层兜底：HTTP 层已拒绝，但直接调用方（内部脚本）也可能漏传。
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"电源动作必须提供 Idempotency-Key")
	}
	svc, err := loadOwn(ctx, u.services, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	if svc.Status != StatusActive {
		return nil, errStateConflict(fmt.Sprintf(
			"服务当前状态为 %s，不允许执行电源动作", svc.Status))
	}

	release, ok, err := u.guard.Acquire(ctx, svc.ID, powerActionTTL)
	if err != nil {
		return nil, fmt.Errorf("services: 占用电源动作槽位失败: %w", err)
	}
	if !ok {
		return nil, ErrActionInProgress
	}
	defer release()

	target, err := u.targets.ResolveTarget(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.Config == nil || strings.TrimSpace(target.HostID) == "" ||
		strings.TrimSpace(target.Config.BaseURL) == "" {
		// 空 base_url 在 plugincall 里是 ErrPluginNotConfigured（同样是 503 语义），
		// 但在这里拦下能省一次无意义的上游尝试，也让错误原因更靠前。
		return nil, ErrUpstreamNotConfigured
	}

	now := u.clock().UTC()
	// 先落证据再调用：见文件头「证据链」。
	opID, err := u.recorder.Start(ctx, &OperationRecord{
		ServiceID:   svc.ID,
		BindingID:   target.BindingID,
		PluginID:    target.Config.ID,
		ProviderKey: target.ProviderKey,
		Action:      "power." + string(action),
		AttemptedAt: now,
		RequestMeta: powerRequestMeta(action, target.HostID),
	})
	if err != nil {
		return nil, fmt.Errorf("services: 写入电源动作证据失败: %w", err)
	}

	_, callErr := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		Method:   "PUT",
		Path:     fmt.Sprintf("/v1/hosts/%s/module/%s", target.HostID, action.UpstreamAction()),
		Body:     map[string]any{"action": action.UpstreamAction()},
		Timeout:  powerCallTimeout,
		// 幂等键透传给插件：网络超时后的重试由插件侧去重。
		IdempotencyKey: in.IdempotencyKey,
	})
	if callErr != nil {
		finishAttempt(ctx, u.recorder, opID, attemptFailed, *pluginErrorCode(callErr), "上游电源动作失败", u.clock())
		return nil, callErr
	}
	finishAttempt(ctx, u.recorder, opID, attemptSuccess, "", "", u.clock())
	message := action.Label() + "指令已发送"
	return &ServiceOperation{
		ID:        opID,
		Action:    string(action),
		Status:    "pending",
		Actor:     "client",
		Message:   &message,
		StartedAt: &now,
		CreatedAt: now,
	}, nil
}

// finishAttempt 把证据行落成终态。
//
// 上游动作已经发生（或已经失败），此时把「证据更新失败」当作整个请求失败
// 会让客户端以为动作没执行而重试——那正是幂等键要防的重复动作。因此更新
// 失败**不改变返回结果**，但仍必须可观测（记录到调用方的日志由 adapter 负责）。
func finishAttempt(ctx context.Context, rec OperationRecorder, id uint64, status string,
	errCode, errMessage string, at time.Time) {
	if id == 0 || rec == nil {
		return
	}
	var code, msg *string
	if errCode != "" {
		code = &errCode
	}
	if errMessage != "" {
		msg = &errMessage
	}
	// 故意丢弃：见上，证据更新失败不改变已发生的上游事实。
	_ = rec.Finish(ctx, id, status, code, msg, at)
}

// powerRequestMeta 构造证据链的请求摘要（**不含凭据**）。
func powerRequestMeta(action PowerAction, hostID string) []byte {
	return []byte(fmt.Sprintf(`{"host_id":%q,"action":%q}`, hostID, string(action)))
}

// pluginErrorCode 把插件错误归类成证据链的 error_code。
//
// 只做粗分（未配置/不可用/被拒），详细原因由日志与响应 detail 承担。
func pluginErrorCode(err error) *string {
	code := "upstream_error"
	switch {
	case errors.Is(err, plugincall.ErrPluginNotConfigured):
		code = "plugin_not_configured"
	case errors.Is(err, plugincall.ErrCredentialUnavailable):
		code = "credential_unavailable"
	case errors.Is(err, plugincall.ErrUpstreamUnavailable):
		code = "upstream_unavailable"
	case errors.Is(err, plugincall.ErrUpstreamRejected):
		code = "upstream_rejected"
	}
	return &code
}

// ── 密码重置 ───────────────────────────────────────────────────────────

// 密码长度约束（契约 password minLength 8 / maxLength 64；username maxLength 64）。
const (
	minPasswordLen  = 8
	maxPasswordLen  = 64
	maxUsernameLen  = 64
	passwordCallTO  = 30 * time.Second
	generatedPwLen  = 16
	passwordCharset = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
)

// PasswordResetInput 是改密入参。
type PasswordResetInput struct {
	ServiceID      uint64
	UserID         uint64
	Username       string
	Password       string
	IdempotencyKey string
}

// PasswordReset 是改密结果（明文只在此出现一次）。
type PasswordReset struct {
	Username string
	Password string
}

// PasswordResetUseCase 执行密码重置。
type PasswordResetUseCase struct {
	services ServiceRepository
	targets  UpstreamTargetReader
	recorder OperationRecorder
	client   *plugincall.Client
	clock    Clock
}

// PasswordResetDeps 是改密用例的构造参数。
type PasswordResetDeps struct {
	Services ServiceRepository
	Targets  UpstreamTargetReader
	Recorder OperationRecorder
	Client   *plugincall.Client
	Clock    Clock
}

// NewPasswordResetUseCase 构造；任一依赖为 nil 直接拒绝。
func NewPasswordResetUseCase(deps *PasswordResetDeps) (*PasswordResetUseCase, error) {
	switch {
	case deps == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: PasswordResetDeps 不能为 nil")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case deps.Targets == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpstreamTargetReader 不能为 nil（改密无上游目标）")
	case deps.Recorder == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: OperationRecorder 不能为 nil（改密必须留证据）")
	case deps.Client == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: plugincall.Client 不能为 nil（改密需要调用上游插件）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &PasswordResetUseCase{
		services: deps.Services,
		targets:  deps.Targets,
		recorder: deps.Recorder,
		client:   deps.Client,
		clock:    clock,
	}, nil
}

// Reset 重置密码并返回新密码。
//
// 未提供密码时由服务端生成（契约「留空则由服务端生成」）。生成必须在调用
// 上游之前完成：把空串发给上游，部分插件会自行生成但**不回传**，用户就
// 永远不知道新密码是什么。
func (u *PasswordResetUseCase) Reset(ctx context.Context, in *PasswordResetInput) (*PasswordReset, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	username := strings.TrimSpace(in.Username)
	if username == "" {
		return nil, errs.New(errs.CodePLTValidationFailed, "username 不能为空").
			WithFields(errs.FieldError{Field: "username", Message: "必填"})
	}
	if utf8.RuneCountInString(username) > maxUsernameLen {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"username 过长：%d 字符，最多 %d", utf8.RuneCountInString(username), maxUsernameLen).
			WithFields(errs.FieldError{Field: "username", Message: "最多 64 个字符"})
	}
	password := in.Password
	if password != "" {
		if n := utf8.RuneCountInString(password); n < minPasswordLen || n > maxPasswordLen {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"password 长度必须在 %d..%d 之间（当前 %d）", minPasswordLen, maxPasswordLen, n).
				WithFields(errs.FieldError{
					Field:   "password",
					Message: fmt.Sprintf("长度必须在 %d..%d 之间", minPasswordLen, maxPasswordLen),
				})
		}
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"密码重置必须提供 Idempotency-Key")
	}
	svc, err := loadOwn(ctx, u.services, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	if svc.Status != StatusActive {
		return nil, errStateConflict(fmt.Sprintf(
			"服务当前状态为 %s，不允许重置密码", svc.Status))
	}

	target, err := u.targets.ResolveTarget(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.Config == nil || strings.TrimSpace(target.HostID) == "" ||
		strings.TrimSpace(target.Config.BaseURL) == "" {
		// 空 base_url 在 plugincall 里是 ErrPluginNotConfigured（同样是 503 语义），
		// 但在这里拦下能省一次无意义的上游尝试，也让错误原因更靠前。
		return nil, ErrUpstreamNotConfigured
	}

	generated := false
	if password == "" {
		password, err = generatePassword(generatedPwLen)
		if err != nil {
			return nil, err
		}
		generated = true
	}

	now := u.clock().UTC()
	opID, err := u.recorder.Start(ctx, &OperationRecord{
		ServiceID:   svc.ID,
		BindingID:   target.BindingID,
		PluginID:    target.Config.ID,
		ProviderKey: target.ProviderKey,
		Action:      "password.reset",
		AttemptedAt: now,
		// **只记录是否由服务端生成**，绝不含密码本身。
		RequestMeta: []byte(fmt.Sprintf(
			`{"host_id":%q,"username":%q,"generated":%t}`, target.HostID, username, generated)),
	})
	if err != nil {
		return nil, fmt.Errorf("services: 写入改密证据失败: %w", err)
	}

	_, callErr := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID:       target.Config.ID,
		Method:         "PUT",
		Path:           fmt.Sprintf("/v1/hosts/%s/module/repassword", target.HostID),
		Body:           map[string]any{"password": password},
		Timeout:        passwordCallTO,
		IdempotencyKey: in.IdempotencyKey,
	})
	if callErr != nil {
		finishAttempt(ctx, u.recorder, opID, attemptFailed, *pluginErrorCode(callErr), "上游改密失败", u.clock())
		return nil, callErr
	}
	finishAttempt(ctx, u.recorder, opID, attemptSuccess, "", "", u.clock())
	return &PasswordReset{Username: username, Password: password}, nil
}

// generatePassword 生成不含易混字符的随机密码。
//
// 用 crypto/rand 而不是 math/rand：密码会在上游生效，可预测的随机数等于
// 把主机交给攻击者。字符集剔除了 0/O/1/l/I，避免用户抄错而反复重置。
func generatePassword(n int) (string, error) {
	if n <= 0 {
		return "", errors.New("services: 密码长度必须为正")
	}
	out := make([]byte, n)
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("services: 生成随机密码失败（熵源不可用）: %w", err)
	}
	for i := range out {
		out[i] = passwordCharset[int(buf[i])%len(passwordCharset)]
	}
	return string(out), nil
}
