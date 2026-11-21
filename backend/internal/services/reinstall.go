package services

// 重装系统：可重装镜像列表（clientListServiceReinstallOptions）与
// 执行重装（clientCreateServiceReinstallation）。
//
// # 为什么这两个端点能实现
//
// 它们与电源/改密同构：真正的副作用在上游插件，本地只需要
//
//	读服务 → 校验归属 → 校验状态 → 解析上游目标（插件 + 主机）
//	→ 调插件 → 记录证据链
//
// 传输层（用哪个插件、base_url、凭据、响应体上限、错误分类）全部由
// `internal/platform/plugincall` 与 `cmd/adapter` 承担，本文件只表达业务不变量。
//
// # 执行重装是**破坏性**操作，三道闸门缺一不可
//
//  1. **归属**：`loadOwn` 先读后判，越权一律 404（不泄露存在性）。
//  2. **状态**：只有运行中（active）的服务允许重装。暂停/开通中/异常/已终止
//     一律 409——旧系统 `ServiceTransformService::canExecuteConsoleActions`
//     同样只放行 ACTIVE（它显式排除 PENDING/SUSPENDED/TERMINATED/ABNORMAL）。
//     对已终止的机器重装等于让终态资源复活；对开通中的机器重装则是与开通
//     流程抢同一台主机。
//  3. **幂等键**：必须带 `Idempotency-Key` 并透传给插件。没有它，
//     网络超时后的重试会变成「装一遍、响应丢了、再装一遍」——用户的数据
//     被反复清空，而每次调用都"成功"。
//
// 另外复用 `ActionGuard`（与电源动作同一个槽位）：同一服务不允许同时跑
// 两个控制台动作。重装与开机并发时，上游会先受理开机、再被重装重启，
// 用户看到的结果与操作顺序无关，排障时也无从判断。
//
// # 列表不缓存（本批刻意不做）
//
// 镜像清单不常变，但缓存要回答「按什么键失效」「插件换绑后旧缓存怎么办」
// 「多实例如何一致」。先做对再做快：等这些问题的答案稳定后再加缓存，
// 而不是现在用一个 7 天 TTL 把「镜像已下架但用户还能选」的问题藏起来。
//
// # 契约里暂不支持的字段（显式拒绝，不静默丢弃）
//
// 契约 `clientCreateServiceReinstallation` 声明了 `root_password` 与
// `ssh_key_id`，但上游插件协议（旧 `ProvidesConsoleRuntime::reinstall`）
// 只接受 `os_id` 一个参数。把它们收下却不转发，会让用户以为「我用这个密码
// 重装了」，然后在登录时发现密码根本不对——比拒绝更糟。因此本层对这两个
// 字段**显式 422**，等插件协议支持后再放开（见 coordinatorTodo）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// 上游调用参数。
const (
	// reinstallQueryTimeout 查询类动作（取镜像列表）的上限。
	reinstallQueryTimeout = 10 * time.Second
	// reinstallCallTimeout 变更类动作（执行重装）的上限。
	//
	// 60 秒：`plugincall` 的注释建议「重装/迁移类 60s+」。重装在多数上游是
	// 「受理即返回」，60 秒足够覆盖一次慢往返；再长会让用户对着转圈等待。
	reinstallCallTimeout = 60 * time.Second
	// reinstallActionTTL 是控制台动作槽位的租约。
	//
	// 比调用超时多 60 秒：调用返回后还要落证据、写响应，槽位必须活到那时；
	// 但也不宜过长——进程崩溃留下的槽位会堵住用户。
	reinstallActionTTL = 120 * time.Second
)

// reinstallPathFmt 是上游重装模块路径（与旧系统一致：GET 取清单、PUT 执行共用）。
const reinstallPathFmt = "/v1/hosts/%s/module/reinstall"

// OsImage.family 的闭集（契约 enum）。
const (
	// OSFamilyLinux Linux 系。
	OSFamilyLinux = "linux"
	// OSFamilyWindows Windows 系。
	OSFamilyWindows = "windows"
	// OSFamilyOther 其它/无法判定。
	//
	// 未知一律落这里，**不猜**：把 CentOS 猜成 windows 会让前端筛选错误，
	// 而 other 只是「未分类」，用户仍能从名字认出镜像。
	OSFamilyOther = "other"
)

// OsImage.arch 的闭集（契约 enum）。
const (
	OSArchX8664 = "x86_64"
	OSArchARM64 = "arm64"
)

// OsImage 是一个可重装镜像（契约 `OsImage` 的领域表示）。
//
// `Version` / `Arch` 可空（契约里不是 required）：上游没给就不编造。
type OsImage struct {
	ID      string
	Name    string
	Family  string
	Version string
	Arch    string
}

// ── 可重装镜像列表 ─────────────────────────────────────────────────────

// ReinstallOptionsDeps 是列表用例的构造参数。
type ReinstallOptionsDeps struct {
	Services ServiceRepository
	Targets  UpstreamTargetReader
	Client   *plugincall.Client
	Clock    Clock
}

// ReinstallOptionsUseCase 读可重装镜像列表。
type ReinstallOptionsUseCase struct {
	services ServiceRepository
	targets  UpstreamTargetReader
	client   *plugincall.Client
	clock    Clock
}

// NewReinstallOptionsUseCase 构造；任一依赖为 nil 直接拒绝（fail-closed）。
func NewReinstallOptionsUseCase(deps *ReinstallOptionsDeps) (*ReinstallOptionsUseCase, error) {
	switch {
	case deps == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ReinstallOptionsDeps 不能为 nil")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case deps.Targets == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpstreamTargetReader 不能为 nil（重装镜像无上游目标）")
	case deps.Client == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: plugincall.Client 不能为 nil（重装镜像需要调用上游插件）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &ReinstallOptionsUseCase{
		services: deps.Services,
		targets:  deps.Targets,
		client:   deps.Client,
		clock:    clock,
	}, nil
}

// List 返回该服务可重装的镜像列表。
//
// 读路径**不校验服务状态**（与旧系统 `getReinstallOptionsForUser` 一致）：
// 已暂停的机器明天可能恢复，先把可选项展示出来不会造成任何副作用；
// 真正的状态闸门在执行重装那一步。但归属仍必须校验——镜像清单本身
// 不值钱，值与不值钱不是不校验归属的理由。
func (u *ReinstallOptionsUseCase) List(ctx context.Context, serviceID, userID uint64) ([]OsImage, error) {
	svc, err := loadOwn(ctx, u.services, serviceID, userID)
	if err != nil {
		return nil, err
	}
	target, err := resolveConsoleTarget(ctx, u.targets, svc.ID)
	if err != nil {
		return nil, err
	}

	resp, err := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		Method:   "GET",
		Path:     fmt.Sprintf(reinstallPathFmt, target.HostID),
		Timeout:  reinstallQueryTimeout,
	})
	if err != nil {
		return nil, err
	}

	images, skipped, perr := parseOsImages(resp.Body)
	if perr != nil {
		// 上游 200 但形状不合约定：按「上游不可达」暴露（502）。
		// **不返回空列表**——前端会把它渲染成「这台机器没有可重装的系统」，
		// 而真正原因是插件少给了字段，没有任何线索指向那里。
		slog.WarnContext(ctx, "services: 上游重装镜像响应不合约定",
			slog.Uint64("service_id", svc.ID),
			slog.Int("status", resp.StatusCode),
			slog.String("error", perr.Error()))
		return nil, fmt.Errorf("%w: 重装镜像响应不合约定", plugincall.ErrUpstreamUnavailable)
	}
	if skipped > 0 {
		// 单条坏数据跳过而不是整页失败：运营仍能看到其余镜像；
		// 但必须留下可观测的痕迹，否则「少了一个镜像」永远无人发现。
		slog.WarnContext(ctx, "services: 重装镜像列表存在字段不合法的条目",
			slog.Uint64("service_id", svc.ID),
			slog.Int("skipped", skipped))
	}
	return images, nil
}

// resolveConsoleTarget 解析服务的上游调用目标（列表/执行共用）。
//
// 与 power.go / vnc_nat.go 同口径：target 或 host 缺失一律
// `ErrUpstreamNotConfigured`（对外 503）——缺的是部署侧配置，重试不会好。
func resolveConsoleTarget(ctx context.Context, targets UpstreamTargetReader, serviceID uint64) (*UpstreamTarget, error) {
	target, err := targets.ResolveTarget(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if target == nil || target.Config == nil || strings.TrimSpace(target.HostID) == "" {
		return nil, ErrUpstreamNotConfigured
	}
	return target, nil
}

// ── 执行重装 ───────────────────────────────────────────────────────────

// ReinstallInput 是执行重装的入参。
//
// `RootPassword` / `SSHKeyID` 只用于**显式拒绝**：上游协议暂不接受它们，
// 收下不转发就是伪造成功（见文件头）。
type ReinstallInput struct {
	ServiceID uint64
	UserID    uint64
	// ImageID 是可选镜像标识（上游侧 `os_id`）。
	ImageID string
	// RootPassword 非空即拒绝（422）。
	RootPassword string
	// SSHKeyID 非 nil 且非空即拒绝（422）；nil / null 表示不指定。
	SSHKeyID       *string
	IdempotencyKey string
}

// ReinstallDeps 是执行重装用例的构造参数。
type ReinstallDeps struct {
	Services ServiceRepository
	Targets  UpstreamTargetReader
	Recorder OperationRecorder
	Client   *plugincall.Client
	Guard    ActionGuard
	Clock    Clock
}

// ReinstallUseCase 执行重装。
type ReinstallUseCase struct {
	services ServiceRepository
	targets  UpstreamTargetReader
	recorder OperationRecorder
	client   *plugincall.Client
	guard    ActionGuard
	clock    Clock
}

// NewReinstallUseCase 构造；任一依赖为 nil 直接拒绝（fail-closed）。
func NewReinstallUseCase(deps *ReinstallDeps) (*ReinstallUseCase, error) {
	switch {
	case deps == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ReinstallDeps 不能为 nil")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case deps.Targets == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: UpstreamTargetReader 不能为 nil（重装无上游目标）")
	case deps.Recorder == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: OperationRecorder 不能为 nil（重装必须留证据）")
	case deps.Client == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: plugincall.Client 不能为 nil（重装需要调用上游插件）")
	case deps.Guard == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ActionGuard 不能为 nil（并发闸门缺失）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &ReinstallUseCase{
		services: deps.Services,
		targets:  deps.Targets,
		recorder: deps.Recorder,
		client:   deps.Client,
		guard:    deps.Guard,
		clock:    clock,
	}, nil
}

// Execute 执行重装并返回受理回执。
//
// 返回 202 语义：上游已受理，**不代表重装完成**（机器还要重启、分区、装系统）。
// 因此回执 status 恒为 `pending`——写成 succeeded 会让前端停止轮询。
func (u *ReinstallUseCase) Execute(ctx context.Context, in *ReinstallInput) (*ServiceOperation, error) {
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "入参不能为 nil")
	}
	imageID := strings.TrimSpace(in.ImageID)
	if imageID == "" {
		return nil, errs.New(errs.CodePLTValidationFailed, "缺少 image_id").
			WithFields(errs.FieldError{Field: "image_id", Message: "必填"})
	}
	// 显式拒绝暂不支持的字段（见文件头「不静默丢弃」）。
	if in.RootPassword != "" {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"上游插件协议暂不支持自定义 root 密码，请省略 root_password").
			WithFields(errs.FieldError{
				Field:   "root_password",
				Message: "暂不支持，请省略该字段（重装后可用密码重置端点设置）",
			})
	}
	if in.SSHKeyID != nil && strings.TrimSpace(*in.SSHKeyID) != "" {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"上游插件协议暂不支持指定 SSH 密钥，请省略 ssh_key_id").
			WithFields(errs.FieldError{
				Field:   "ssh_key_id",
				Message: "暂不支持，请省略该字段",
			})
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		// 域层兜底：HTTP 层已拒绝，但直接调用方（内部脚本）也可能漏传。
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"执行重装必须提供 Idempotency-Key")
	}

	svc, err := loadOwn(ctx, u.services, in.ServiceID, in.UserID)
	if err != nil {
		return nil, err
	}
	// 只有运行中的服务允许重装（见文件头第 2 条闸门）。
	if svc.Status != StatusActive {
		return nil, errStateConflict(fmt.Sprintf(
			"服务当前状态为 %s，不允许重装系统", svc.Status))
	}

	release, ok, err := u.guard.Acquire(ctx, svc.ID, reinstallActionTTL)
	if err != nil {
		return nil, fmt.Errorf("services: 占用控制台动作槽位失败: %w", err)
	}
	if !ok {
		return nil, ErrActionInProgress
	}
	defer release()

	target, err := resolveConsoleTarget(ctx, u.targets, svc.ID)
	if err != nil {
		return nil, err
	}

	now := u.clock().UTC()
	// 先落证据再调用：调用成功但记录失败时，用户拿到 500 却已经重装了——
	// 那是最坏的组合。先落库后调用，最坏情况是「证据行停在 recorded」，可回放。
	opID, err := u.recorder.Start(ctx, &OperationRecord{
		ServiceID:   svc.ID,
		BindingID:   target.BindingID,
		PluginID:    target.Config.ID,
		ProviderKey: target.ProviderKey,
		Action:      "reinstall",
		AttemptedAt: now,
		RequestMeta: reinstallRequestMeta(target.HostID, imageID),
	})
	if err != nil {
		return nil, fmt.Errorf("services: 写入重装证据失败: %w", err)
	}

	_, callErr := u.client.Do(ctx, target.Config, &plugincall.Request{
		PluginID: target.Config.ID,
		// 上游协议是 PUT（旧 `ProvidesConsoleRuntime::reinstall` 走
		// `$runtime->put(.../module/reinstall)`），与对外契约的 POST 无关。
		Method: "PUT",
		Path:   fmt.Sprintf(reinstallPathFmt, target.HostID),
		// 上游只接受 os_id 一个字段（旧 PHP 同样只发它）。
		Body: map[string]any{"os_id": imageID},
		// 幂等键透传给插件：网络超时后的重试由插件侧去重。
		IdempotencyKey: in.IdempotencyKey,
		Timeout:        reinstallCallTimeout,
	})
	if callErr != nil {
		finishAttempt(ctx, u.recorder, opID, attemptFailed, *pluginErrorCode(callErr), "上游重装系统失败", u.clock())
		return nil, callErr
	}
	finishAttempt(ctx, u.recorder, opID, attemptSuccess, "", "", u.clock())

	message := "重装系统任务已提交"
	return &ServiceOperation{
		ID:        opID,
		Action:    "reinstall",
		Status:    "pending",
		Actor:     "client",
		Message:   &message,
		StartedAt: &now,
		CreatedAt: now,
	}, nil
}

// reinstallRequestMeta 构造证据链的请求摘要（**不含任何凭据/密码**）。
func reinstallRequestMeta(hostID, imageID string) []byte {
	return []byte(fmt.Sprintf(`{"host_id":%q,"image_id":%q}`, hostID, imageID))
}

// ── 上游响应解析 ───────────────────────────────────────────────────────

// parseOsImages 解析「可重装镜像」响应。
//
// 接受三种形状（不同插件的历史差异，由本函数消化而不是让调用方猜）：
//
//	{"os":[{"os_id":"1","name":"CentOS 7","group_name":"Linux"}], "os_group":[...]}
//	{"data": {"os":[...]}}
//	[{"os_id":"1","name":"..."}]
//
// 返回的 `skipped` 是「字段不合法被跳过」的条数（调用方负责记日志）。
func parseOsImages(raw []byte) (images []OsImage, skipped int, err error) {
	if len(raw) == 0 {
		return nil, 0, errors.New("响应体为空")
	}
	items, err := extractOsImageItems(raw)
	if err != nil {
		return nil, 0, err
	}
	out := make([]OsImage, 0, len(items))
	for _, item := range items {
		img, ok := decodeOsImage(item)
		if !ok {
			skipped++
			continue
		}
		out = append(out, *img)
	}
	return out, skipped, nil
}

// extractOsImageItems 从响应体里找出镜像数组（剥掉可能的 data 信封）。
func extractOsImageItems(raw []byte) ([]json.RawMessage, error) {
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
			top = nested
		}
	}
	listRaw := firstJSONValue(top, "os", "images", "list", "items")
	if len(listRaw) == 0 {
		return nil, errors.New("响应不含镜像数组")
	}
	if err := json.Unmarshal(listRaw, &items); err != nil {
		return nil, errors.New("镜像列表不是数组")
	}
	return items, nil
}

// decodeOsImage 把一条原始 JSON 解成领域镜像；关键字段缺失返回 ok=false。
//
// `id` 与 `name` 是契约 required：缺任何一个，这个条目对前端就没有意义
// （无法选中、无法展示），跳过比补默认值安全。
func decodeOsImage(raw json.RawMessage) (*OsImage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false
	}
	id := firstJSONString(fields, "os_id", "image_id", "id")
	name := firstJSONString(fields, "name", "os_name", "title")
	if id == "" || name == "" {
		return nil, false
	}
	img := &OsImage{
		ID:   id,
		Name: name,
		// 先看显式 family 键，再看旧系统的 group_name（"Linux"/"Windows"
		// 这类分组名就是天然的 family 来源）。
		Family: normalizeOSFamily(
			firstJSONString(fields, "family", "os_family", "type", "kind"),
			firstJSONString(fields, "group_name", "group"),
		),
	}
	if v := firstJSONString(fields, "version", "os_version"); v != "" {
		img.Version = v
	}
	img.Arch = normalizeOSArch(firstJSONString(fields, "arch", "architecture"))
	return img, true
}

// normalizeOSFamily 把候选值归一到契约闭集。
//
// **只认明确的 linux/windows 标记，其余一律 other**：group_name 可能是
// "CentOS 7" 这种发行版名，把它猜成 linux 在多数情况下对，但一旦上游把
// FreeBSD 也归进同名分组，前端就会用错图标与提示。other 是契约自带的
// catch-all，用它表达「未分类」是诚实的。
func normalizeOSFamily(candidates ...string) string {
	for _, raw := range candidates {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case OSFamilyLinux:
			return OSFamilyLinux
		case OSFamilyWindows, "win":
			return OSFamilyWindows
		}
	}
	return OSFamilyOther
}

// normalizeOSArch 把架构归一；未知返回空串（契约里 arch 不是 required，
// 空串在 DTO 层会被省略）。
func normalizeOSArch(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case OSArchX8664, "x86-64", "amd64", "x64":
		return OSArchX8664
	case OSArchARM64, "aarch64":
		return OSArchARM64
	default:
		return ""
	}
}
