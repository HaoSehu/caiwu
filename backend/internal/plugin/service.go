package plugin

// 插件注册表 / 配置 / 运行时日志的用例层。
//
// 本文件只做「读 + 校验 + 状态机」，不出现 SQL：持久化经 Repository /
// Writer 两个接口注入，由 `cmd/adapter/plugin.go` 实现。这样单测可以用内存
// 替身驱动，而适配器只负责形状转换与事务边界。
//
// # 错误分层
//
//   - 入参错误统一用 `PLT_VALIDATION_FAILED`（422），与 catalog/provisioning 一致；
//   - 「插件不存在」用 `PLT_NOT_FOUND`（404）——本域尚未在 platform/errs
//     登记 `PLG_*` 码表（该文件不在本批写入范围），而 404 的语义是通用的；
//   - 「同域已有启用插件」用域哨兵 `ErrDomainConflict`，由 HTTP 层输出 409
//     （P L G 码表登记后应替换，见 http.go 的本地码注释）；
//   - 其余内部错误透传，由 errs.From 归一为 PLT_INTERNAL。
//
// 把「填错」报成 404 会让客户端以为资源被删了；把「状态冲突」报成 422
// 会让客户端提示「改个字段重试」——而真正的解法是先去停用另一个插件。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Repository 是插件域**只读**的持久化契约。
//
// 适配器必须实现的语义（写进接口，避免每个调用方各自记住）：
//   - List 无数据时返回空切片（非 nil），按 (domain ASC, slug ASC) 排序；
//   - GetByID 无行时返回 ErrNotFound，**不要**返回 (nil, nil)；
//   - GetConfig 无行时返回 (nil, nil)——「从未保存过配置」是合法状态；
//   - ListRuntimeLogs / CountRuntimeLogs 必须使用**同一套过滤条件**，
//     否则分页元数据与实际条数不符。
type Repository interface {
	// List 按功能域列出插件；domain 为空串表示不过滤。
	List(ctx context.Context, domain string) ([]Plugin, error)
	// GetByID 按主键读插件（含停用；详情/配置/写路径的前置读取都走它）。
	GetByID(ctx context.Context, id uint64) (*Plugin, error)
	// GetConfig 读配置的可展示部分；无行返回 (nil, nil)。
	GetConfig(ctx context.Context, pluginID uint64) (*Config, error)
	// ListRuntimeLogs 分页读运行时日志。
	ListRuntimeLogs(ctx context.Context, q RuntimeLogQuery, limit, offset int32) ([]RuntimeLog, error)
	// CountRuntimeLogs 统计符合过滤条件的日志总数。
	CountRuntimeLogs(ctx context.Context, q RuntimeLogQuery) (int64, error)
}

// Writer 是插件域**写入**的持久化契约。
//
// 拆成独立接口而不是塞进 Repository：只读装配（例如未来给站点端出插件清单）
// 不该被迫注入写入能力。
type Writer interface {
	// InTx 在同一事务内执行 fn；fn 拿到的 ctx 绑定该事务，
	// 因此 LockPlugin 的行锁在整个 fn 期间有效。
	InTx(ctx context.Context, fn func(ctx context.Context) error) error
	// LockPlugin 在事务内按主键读插件并加行锁；无行返回 ErrNotFound。
	LockPlugin(ctx context.Context, id uint64) (*Plugin, error)
	// FindEnabledInDomain 取同域内**另一条**已启用插件；无则不返回错误，
	// 返回 (nil, nil)。excludeID 是当前插件 ID。
	FindEnabledInDomain(ctx context.Context, domain string, excludeID uint64) (*Plugin, error)
	// UpdateStatus 落库启停状态；now 由调用方给定（便于测试与一致的
	// updated_at/enabled_at 语义）。enabledAt / disabledAt 传 nil 表示不改该列。
	UpdateStatus(ctx context.Context, id uint64, status Status, enabledAt, disabledAt *time.Time, actorID uint64, now time.Time) error
	// SaveNonSecretConfig 写入非敏感配置与凭据存在性投影（不触碰密文列）。
	SaveNonSecretConfig(ctx context.Context, pluginID uint64, values map[string]any, secretConfigured map[string]bool, actorID uint64, now time.Time) error
}

// 分页约定：默认 20、上限 100，与 API-DESIGN §1.2 一致。
const (
	defaultRuntimeLogPageSize int32 = 20
	maxRuntimeLogPageSize     int32 = 100
)

// int32 饱和上限，避免 int64→int32 静默回绕成负偏移。
const (
	maxRuntimeLogTotalPages int32 = 1<<31 - 1
	maxRuntimeLogOffset     int64 = 1<<31 - 1
)

// Service 是插件域的用例层。
//
// 所有方法对零值 Service 都返回明确的内部错误而不是 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
type Service struct {
	repo   Repository
	writer Writer
	clock  func() time.Time
	// tasks 是后台任务能力；nil 表示未装配（升级/扫描端点会拒绝）。
	// 其余五个端点不依赖它，见 WithTasks。
	tasks Tasks
	// dispatch 是任务执行调度器；nil 时回落到 goDispatch。
	// 测试替换它即可同步地断言执行体的行为，不必等协程。
	dispatch func(func())
}

// NewService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造——漏注入属于装配错误，
// 必须在启动阶段暴露。writer 允许为 nil（只读装配场景），
// 但写方法会返回明确的「未装配」错误而不是 panic。
//
// opts 是可选装配项（WithTasks）。它们的错误同样在构造阶段返回：
// 把装配问题推迟到第一个请求，会让「升级端点 500」看起来像运行时故障。
func NewService(repo Repository, writer Writer, opts ...Option) (*Service, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"plugin: Repository 不能为 nil（服务装配缺失）")
	}
	s := &Service{repo: repo, writer: writer, clock: time.Now, dispatch: goDispatch}
	for _, opt := range opts {
		if opt == nil {
			// nil Option 只可能是拼装代码里的「条件注入」写错（例如
			// `if cfg.Enabled { opts = append(opts, ...) }` 掉了 else）。
			// 放行会让一个本该生效的装配项静默缺失。
			return nil, errs.New(errs.CodePLTInternal,
				"plugin: NewService 收到 nil Option")
		}
		if err := opt(s); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// ready 校验服务已正确构造。
func (s *Service) ready() error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"plugin: Service 未初始化（必须用 NewService 构造）")
	}
	return nil
}

// writerReady 校验写能力已装配。
func (s *Service) writerReady() error {
	if err := s.ready(); err != nil {
		return err
	}
	if s.writer == nil {
		return errs.New(errs.CodePLTInternal,
			"plugin: Writer 未装配（本实例只读，不能执行写操作）")
	}
	return nil
}

// ── 读 ────────────────────────────────────────────────────────────────

// configConfigured 判定「配置是否已配置过」。
//
// 语义：有配置行，且（非敏感值存在 或 任一条凭据已配置）。
// 空 JSON 对象与「从未保存」等价——旧系统以 `has_secret_values` 为准，
// 这里加上非敏感值是为了「只填了非敏感项的插件」也能显示已配置。
//
// 放在服务层而不是 HTTP 层：它是**判定规则**，不是展示映射；
// 列表与详情两条路径必须用同一条规则，否则同一插件在两个页面显示不同状态。
func configConfigured(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	if len(cfg.Values) > 0 {
		return true
	}
	for _, ok := range cfg.SecretConfigured {
		if ok {
			return true
		}
	}
	return false
}

// Summary 是插件 + 其配置状态的组合视图。
//
// 列表端点需要 `config_configured`，它来自配置行而非注册表行。
// 若让 HTTP 层自己去查配置，等于把「列表要查几张表」的知识泄漏到传输层；
// 因此服务层提供这个组合视图，一次返回。
type Summary struct {
	Plugin Plugin
	// ConfigConfigured 表示该插件已有配置（非敏感值或任一凭据已配置）。
	ConfigConfigured bool
}

// List 返回插件清单（含每个插件的配置状态）。
//
// domain 为空串表示全部；非闭集取值返回 422 而不是「空列表」——
// 拼错域名的运营需要看到「这个域不存在」，而不是以为该域没有插件。
func (s *Service) List(ctx context.Context, domain string) ([]Summary, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	domain = strings.TrimSpace(domain)
	if domain != "" && !IsValidDomain(domain) {
		return nil, invalidDomain(domain)
	}
	plugins, err := s.repo.List(ctx, domain)
	if err != nil {
		return nil, fmt.Errorf("plugin: 列出插件失败: %w", err)
	}
	if plugins == nil {
		// 适配器违约（返回 nil）时对外仍然要是 `[]`，不是 null。
		return []Summary{}, nil
	}
	out := make([]Summary, 0, len(plugins))
	for i := range plugins {
		cfg, err := s.repo.GetConfig(ctx, plugins[i].ID)
		if err != nil {
			return nil, fmt.Errorf("plugin: 读取插件 %d 配置失败: %w", plugins[i].ID, err)
		}
		out = append(out, Summary{
			Plugin:           plugins[i],
			ConfigConfigured: configConfigured(cfg),
		})
	}
	return out, nil
}

// GetConfig 返回插件的配置视图（字段清单 + 已配置状态 + 非敏感值）。
//
// 字段来自 `config_schema_json`，值来自 `config_json` 与 `has_secret_json`
// 投影。敏感字段的 ValuePreview **恒为 nil**：本批没有解密能力，
// 伪造一个预览等于欺骗运营（包注释不变量 2）。
func (s *Service) GetConfig(ctx context.Context, pluginID uint64) (*ConfigView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	plugin, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	cfg, err := s.repo.GetConfig(ctx, pluginID)
	if err != nil {
		return nil, fmt.Errorf("plugin: 读取插件 %d 配置失败: %w", pluginID, err)
	}
	return buildConfigView(plugin, cfg), nil
}

// ConfigView 是配置端点对外返回的完整视图。
type ConfigView struct {
	PluginID uint64
	Fields   []ConfigField
}

// buildConfigView 把插件 schema + 配置值合成字段视图。
func buildConfigView(plugin *Plugin, cfg *Config) *ConfigView {
	if plugin == nil {
		return &ConfigView{Fields: []ConfigField{}}
	}
	view := &ConfigView{PluginID: plugin.ID, Fields: []ConfigField{}}
	schema := parseConfigSchema(plugin.ConfigSchema)
	if len(schema) == 0 {
		return view
	}

	var values map[string]any
	var secrets map[string]bool
	if cfg != nil {
		values = cfg.Values
		secrets = cfg.SecretConfigured
	}

	view.Fields = make([]ConfigField, 0, len(schema))
	for _, item := range schema {
		field := ConfigField{Key: item.Key, Label: item.Label, Secret: item.Secret}
		if item.Secret {
			field.Configured = secrets[item.Key]
			// 敏感字段的预览恒为 nil（无解密能力，且不该伪造）。
			field.ValuePreview = nil
			view.Fields = append(view.Fields, field)
			continue
		}
		if v, ok := values[item.Key]; ok && !isBlankValue(v) {
			field.Configured = true
			preview := previewValue(v)
			field.ValuePreview = &preview
		}
		view.Fields = append(view.Fields, field)
	}
	return view
}

// RuntimeLogPage 是运行时日志的分页结果。
//
// 不复用其它域的 Page 类型：跨域 import 被域隔离硬规则禁止。
type RuntimeLogPage struct {
	Items      []RuntimeLog
	Total      int64
	Page       int32
	PageSize   int32
	TotalPages int32
}

// ListRuntimeLogs 分页返回插件运行时日志。
//
// 参数归一化在这里完成（不在 HTTP 层）：page < 1 归 1、page_size 越界归上限，
// 与其它域的服务层一致——HTTP 层只解析，不决定业务上限。
func (s *Service) ListRuntimeLogs(ctx context.Context, q RuntimeLogQuery, page, pageSize int32) (*RuntimeLogPage, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if _, err := s.getPlugin(ctx, q.PluginID); err != nil {
		return nil, err
	}
	if q.Status != nil && !q.Status.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"status 必须是 ok/failed/timeout 之一（实际 %q）", string(*q.Status)).
			WithFields(errs.FieldError{Field: "status", Message: "枚举取值不合法"})
	}

	page, pageSize = normalizePage(page, pageSize)
	offset := int64(page-1) * int64(pageSize)
	if offset > maxRuntimeLogOffset {
		offset = maxRuntimeLogOffset
	}

	total, err := s.repo.CountRuntimeLogs(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("plugin: 统计插件 %d 运行日志失败: %w", q.PluginID, err)
	}
	// pageSize 已被 normalizePage 夹在 1..100，offset 已按 maxRuntimeLogOffset
	// 截断，两者都落在 int32 内 —— 这里的转换是无损的。
	items, err := s.repo.ListRuntimeLogs(ctx, q, pageSize, clampInt32(offset))
	if err != nil {
		return nil, fmt.Errorf("plugin: 列出插件 %d 运行日志失败: %w", q.PluginID, err)
	}
	if items == nil {
		items = []RuntimeLog{}
	}
	// 摘要在这里派生（不在适配器）：它是领域展示规则，且必须对每条日志
	// 使用同一算法。适配器只负责把 request_meta_json 原文搬上来。
	for i := range items {
		if items[i].RequestDigest == "" {
			items[i].RequestDigest = digestOf(items[i].RequestMeta)
		}
		items[i].RequestMeta = nil
	}

	totalPages := int64(0)
	if pageSize > 0 {
		totalPages = (total + int64(pageSize) - 1) / int64(pageSize)
		if totalPages > int64(maxRuntimeLogTotalPages) {
			totalPages = int64(maxRuntimeLogTotalPages)
		}
	}
	return &RuntimeLogPage{
		Items:      items,
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: clampInt32(totalPages),
	}, nil
}

// normalizePage 归一化分页参数（page 至少 1，page_size 夹在 1..100）。
func normalizePage(page, pageSize int32) (normalizedPage, normalizedSize int32) {
	normalizedPage, normalizedSize = page, pageSize
	if normalizedPage < 1 {
		normalizedPage = 1
	}
	if normalizedSize < 1 {
		normalizedSize = defaultRuntimeLogPageSize
	}
	if normalizedSize > maxRuntimeLogPageSize {
		normalizedSize = maxRuntimeLogPageSize
	}
	return normalizedPage, normalizedSize
}

// clampInt32 把 int64 夹到 int32 范围后再转换（消除 G115 告警，
// 同时保证越界时是**饱和**而不是回绕成负数）。
func clampInt32(v int64) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}

// digestOf 计算入参摘要。
//
// 返回 16 位十六进制前缀而不是完整 64 位：摘要只用于「同一份入参」的
// 肉眼比对与日志串联，前缀足够区分，且短串更适合展示。
// 空入参返回空串（契约里 request_digest 是可选字段，空串由 DTO 渲染成省略）。
func digestOf(meta json.RawMessage) string {
	if len(meta) == 0 {
		return ""
	}
	sum := sha256.Sum256(meta)
	return hex.EncodeToString(sum[:8])
}

// ── 写：状态 ──────────────────────────────────────────────────────────

// UpdateStatus 启用或停用插件。
//
// 语义（逐条对应契约与旧系统）：
//   - 插件不存在 → 404；
//   - 目标状态与当前一致 → 幂等成功（不写库、不报错）；
//   - 启用且该域要求单启用 → 同域已有别的启用插件时 409；
//   - 停用不做级联（绑定表不在本批端点范围，已知差异）；
//   - 审计由装配层注入的 audit.Recorder 完成（本方法只返回变更前后的状态，
//     见 StatusChange），因为域不得直接依赖 platform/audit 之外的写实现。
func (s *Service) UpdateStatus(ctx context.Context, id uint64, enabled bool, actorID uint64) (*StatusChange, error) {
	if err := s.writerReady(); err != nil {
		return nil, err
	}
	target := StatusDisabled
	if enabled {
		target = StatusEnabled
	}

	change := &StatusChange{PluginID: id}
	err := s.writer.InTx(ctx, func(ctx context.Context) error {
		current, err := s.writer.LockPlugin(ctx, id)
		if err != nil {
			return err
		}
		if current == nil {
			return ErrNotFound
		}
		change.Plugin = current
		change.Previous = current.Status
		change.Current = target
		if current.Status == target {
			// 幂等：不写库、不刷时间戳。管理端批量重放不该产生数据脏写。
			change.Noop = true
			return nil
		}

		if target == StatusEnabled && RequiresSingleEnabled(current.Domain) {
			other, err := s.writer.FindEnabledInDomain(ctx, current.Domain, current.ID)
			if err != nil {
				return fmt.Errorf("plugin: 查询同域启用插件失败: %w", err)
			}
			if other != nil {
				change.Conflict = other
				return ErrDomainConflict
			}
		}

		now := s.clock().UTC()
		var enabledAt, disabledAt *time.Time
		if target == StatusEnabled {
			enabledAt = &now
		} else {
			disabledAt = &now
		}
		if err := s.writer.UpdateStatus(ctx, id, target, enabledAt, disabledAt, actorID, now); err != nil {
			return fmt.Errorf("plugin: 更新插件 %d 状态失败: %w", id, err)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, errs.Newf(errs.CodePLTNotFound, "插件 %d 不存在", id).WithCause(err)
		}
		if errors.Is(err, ErrDomainConflict) {
			return change, err
		}
		return nil, err
	}
	return change, nil
}

// StatusChange 描述一次启停变更的结果，供 HTTP 层写审计。
//
// 域层不直接写审计：审计的持久化是平台能力（`platform/audit` 的 Writer），
// 由装配层注入。这里把变更事实交出去，HTTP 层据此记一条
// `plugin.status_changed`。
type StatusChange struct {
	PluginID uint64
	// Plugin 是变更后的插件行（Noop 时即当前行）。
	Plugin *Plugin
	// Previous / Current 是变更前后的状态。
	Previous Status
	Current  Status
	// Noop 表示目标状态与当前一致（未写库）。
	Noop bool
	// Conflict 非 nil 时是阻止启用的那个「同域已启用插件」。
	Conflict *Plugin
}

// ── 写：配置 ──────────────────────────────────────────────────────────

// UpdateConfig 保存非敏感配置项。
//
// **凭据写入被显式拒绝（422）**：Go 侧没有加密实现，把明文写进
// `secret_json` 是迁移注释明令禁止的。静默丢弃更糟——管理员会以为凭据
// 已保存，直到运行时鉴权失败才发现。
//
// 提交里**带空值的凭据键**按「不修改」处理（前端会把整个表单回传，
// 空值是常态）；非空值才拒绝。
func (s *Service) UpdateConfig(ctx context.Context, pluginID uint64, values map[string]any, actorID uint64) (*ConfigView, error) {
	if err := s.writerReady(); err != nil {
		return nil, err
	}
	plugin, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	schema := parseConfigSchema(plugin.ConfigSchema)
	if len(schema) == 0 {
		// schema 为空的插件（旧系统「清单丢失」的行）没有可填字段：
		// 任何提交都是未知键，直接 422 并说明原因。
		return nil, errs.New(errs.CodePLTValidationFailed,
			"该插件没有可配置的字段（config_schema 为空）").
			WithCause(ErrUnknownField)
	}

	existing, err := s.repo.GetConfig(ctx, pluginID)
	if err != nil {
		return nil, fmt.Errorf("plugin: 读取插件 %d 配置失败: %w", pluginID, err)
	}

	merged := map[string]any{}
	secretConfigured := map[string]bool{}
	if existing != nil {
		for k, v := range existing.Values {
			merged[k] = v
		}
		for k, v := range existing.SecretConfigured {
			secretConfigured[k] = v
		}
	}

	// 逐键分流：schema 决定「是不是凭据」，库里的类型决定「存的什么」。
	byKey := make(map[string]schemaItem, len(schema))
	for _, item := range schema {
		byKey[item.Key] = item
	}

	unknown := make([]string, 0)
	secretTouched := make([]string, 0)
	for rawKey, rawValue := range values {
		key := strings.TrimSpace(rawKey)
		item, ok := byKey[key]
		if !ok {
			unknown = append(unknown, rawKey)
			continue
		}
		if item.Secret {
			if isBlankValue(rawValue) {
				// 空值 = 不修改（前端整表回传的常态），沿用现有投影。
				continue
			}
			secretTouched = append(secretTouched, key)
			continue
		}
		merged[key] = rawValue
	}

	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"存在不认识的配置键：%s", strings.Join(unknown, ", ")).
			WithFields(errs.FieldError{Field: "values", Message: "包含 schema 之外的键"}).
			WithCause(ErrUnknownField)
	}
	if len(secretTouched) > 0 {
		sort.Strings(secretTouched)
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"暂不支持保存加密凭据（%s）：当前版本没有凭据加密写入能力，"+
				"请先在旧系统保存，或等待凭据存储迁移完成",
			strings.Join(secretTouched, ", ")).
			WithFields(errs.FieldError{
				Field:   "values",
				Message: "包含凭据字段，本版本无法保存",
			}).
			WithCause(ErrSecretWriteUnsupported)
	}

	// 必填校验基于「合并后」的值：只提交部分字段时，未提交的沿用旧值，
	// 不能因为「本次没传」就判定缺失。
	if missing := missingRequired(schema, merged, secretConfigured); len(missing) > 0 {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"插件配置缺少必填项：%s", strings.Join(missing, ", ")).
			WithFields(errs.FieldError{Field: "values", Message: "必填项缺失"}).
			WithCause(ErrConfigRequiredMissing)
	}

	now := s.clock().UTC()
	if saveErr := s.writer.SaveNonSecretConfig(ctx, pluginID, merged, secretConfigured, actorID, now); saveErr != nil {
		return nil, fmt.Errorf("plugin: 保存插件 %d 配置失败: %w", pluginID, saveErr)
	}

	// 回读一次而不是手工拼装：`config_json` 的实际落库形态（键顺序、
	// 数字精度）由数据库决定，回读才能保证响应与下一次读取一致。
	saved, err := s.repo.GetConfig(ctx, pluginID)
	if err != nil {
		return nil, fmt.Errorf("plugin: 回读插件 %d 配置失败: %w", pluginID, err)
	}
	return buildConfigView(plugin, saved), nil
}

// missingRequired 返回必填但未配置的字段键（已排序，便于稳定文案）。
func missingRequired(schema []schemaItem, values map[string]any, secrets map[string]bool) []string {
	missing := make([]string, 0)
	for _, item := range schema {
		if !item.Required {
			continue
		}
		if item.Secret {
			if !secrets[item.Key] {
				missing = append(missing, item.Key)
			}
			continue
		}
		if isBlankValue(values[item.Key]) {
			missing = append(missing, item.Key)
		}
	}
	sort.Strings(missing)
	return missing
}

// ── 内部 ──────────────────────────────────────────────────────────────

// getPlugin 按 ID 读插件并把「无行」翻译成 404。
func (s *Service) getPlugin(ctx context.Context, id uint64) (*Plugin, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "插件 ID 必须是正整数").
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	p, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, errs.Newf(errs.CodePLTNotFound, "插件 %d 不存在", id).WithCause(err)
		}
		return nil, fmt.Errorf("plugin: 读取插件 %d 失败: %w", id, err)
	}
	if p == nil {
		// 适配器违约（返回 nil, nil）时不能把 nil 透出去：调用方会解引用 panic。
		return nil, errs.Newf(errs.CodePLTNotFound, "插件 %d 不存在", id)
	}
	return p, nil
}

// invalidDomain 构造功能域不合法错误（422，带合法取值清单）。
func invalidDomain(domain string) error {
	return errs.Newf(errs.CodePLTValidationFailed,
		"不支持的功能域 %q（合法取值：%s）", domain, strings.Join(AllDomains(), "/")).
		WithFields(errs.FieldError{Field: "domain", Message: "不在闭集内"}).
		WithCause(ErrInvalidDomain)
}

// isBlankValue 报告配置值是否「视为未填写」。
//
// 与旧系统 `PluginConfigRepository::isBlankConfigValue` 的判定一致：
// nil / 空串 / 空数组 / 空对象都算未填写。注意 **false 与 0 不算空**——
// 布尔开关的 false 与数值 0 是有效配置值。
func isBlankValue(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(t) == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	default:
		return false
	}
}

// previewValue 把非敏感配置值渲染成短字符串预览。
//
// 对象/数组用 JSON 原文（截断到 200 字节以免把长 JSON 塞进列表）；
// 其它类型用 fmt.Sprint。不在此处脱敏：非敏感字段本来就是可回显的，
// 真正的 PII 脱敏发生在审计与日志层（platform/audit.Redact）。
func previewValue(v any) string {
	var s string
	switch t := v.(type) {
	case string:
		s = t
	case json.Number:
		s = t.String()
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			s = fmt.Sprint(v)
		} else {
			s = string(raw)
		}
	}
	return truncateBytes(s, 200)
}

// truncateBytes 按字节截断并追加省略号标记（不切断多字节字符）。
func truncateBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	// 退到最近的 UTF-8 字符边界，避免产生非法字节序列。
	cut := limit
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}
