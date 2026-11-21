// Package plugin 是插件运行时域（HTTP 路径段与 OpenAPI tag 记作
// `integration_plugins`，Go 包名取迁移前缀 `plugin`）。
//
// # 为什么包名是单数 plugin
//
// 迁移文件是 `db/migrations/000022_plugin.up.sql`，四张表统一前缀 `plugin_`；
// `docs/architecture/database-schema.md` 的域列直接写 `plugin`；
// `internal/platform/errs/errs.go` 已登记 `DomainPLG = "PLG" // plugin`；
// `cmd/api/routes.go` 的域清单同样把本域记作 `plugin`。
// `integration_plugins` 只是 HTTP 路径段与 OpenAPI tag 名，不是包名。
//
// # 域边界
//
// 本域拥有四张表（000022，本批只读写其中三张）：
//   - `plugin_integration_plugins`：插件注册表（标识、版本、清单指纹、启停状态）；
//   - `plugin_integration_plugin_configs`：插件配置（非敏感 JSON + **加密**凭据）；
//   - `plugin_integration_plugin_runtime_logs`：append-only 运行时日志；
//   - `plugin_integration_plugin_bindings`：业务绑定（本批端点用不到）。
//
// 不得 import 其它业务域，只依赖标准库与 `internal/platform`。跨域引用一律只存
// ID 不建 FK：`installed_by` / `enabled_by` / `updated_by` / `actor_id` 指向
// identity 域的 admin 用户，只有审计价值。
//
// # 核心不变量
//
//  1. **凭据永不出存储**。`secret_json` 是整块密文（旧 Laravel Crypt 信封 /
//     新 cw1 信封）。本包任何读路径都不返回密文，只返回
//     「是否已配置」（`has_secret_json` 布尔投影）与脱敏预览。
//     密文一旦离开服务端，就多一份可离线爆破的副本。
//  2. **本批不写凭据**。Go 侧当前没有任何加密实现（只有
//     `platform/apauth.CryptDecrypter` 的解密方向），把明文凭据写进
//     `secret_json` 是迁移列注释明令禁止的（「禁止明文」）。因此配置写入对
//     任何 `secret: true` 字段**显式 422 拒绝**，绝不静默丢弃——
//     静默丢弃会让管理员以为凭据已经保存成功。
//  3. **单启用域互斥**。captcha / verification / mail / sms 四个域同一时刻只能有
//     一个启用插件（旧 `PluginDomain::singleEnabledDomains`）。冲突返回 409，
//     不是 422：这不是「参数填错」，而是「当前状态不允许该操作」，
//     客户端应提示运营先停用另一个插件。
//  4. **状态枚举闭集**：`status` 只能是 0（停用）/1（启用），表上有
//     `ck_plugin_status` 兜底；本包把任何其它值按「停用」处理并在读路径拒绝。
//  5. **运行时日志状态需要映射**。契约 `PluginRuntimeLog.status` 的枚举是
//     ok/failed/timeout，而迁移列默认值与列注释是 `success/failed`
//     （旧系统只写这两个值）。存量 ETL 过来的行全是 `success`，直接透出即
//     违反契约枚举。本包在**读路径**做 `success → ok` 映射，
//     并在按状态筛选时同时匹配历史别名——不改表、不改历史数据。
//  6. **插件清单真源未裁决**。旧系统 list 的语义是「扫描 PHP 插件目录的
//     config.php 得到清单 → 与 DB 已安装行合并 → 磁盘丢失的追加
//     manifest_missing」。Go 侧既无插件目录、无 PLUGINS_PATH 配置、
//     也无 PHP 运行时。本批按「纯 DB 视图」实现：只返回已登记行，
//     `installed` 恒为 true。语义收窄已登记为已知差异（待架构裁决三选一：
//     纯 DB 视图 / 编译期注册表 / 文件系统清单目录）。
//  7. 时间字段一律指针：nil 表示旧库该列本来就是 NULL，与零值时间语义不同，
//     迁移与回读都不得把 NULL 伪造成迁移时刻。
package plugin

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// 本域仓储与服务共用的哨兵错误。
//
// 用哨兵而不是直接抛业务码：仓储适配器只应该知道「没有这一行」「状态不允许」
// 这类存储事实，HTTP 语义（404/409/422）由服务层决定。测试也能用 errors.Is
// 精确断言原因，而不必比对文案。
var (
	// ErrNotFound 表示插件不存在（仓储无行）。
	ErrNotFound = errors.New("plugin: 插件不存在")
	// ErrDomainConflict 表示同域已有另一个启用插件（单启用域互斥）。
	//
	// 409：当前状态不允许该操作（需要先停用另一个插件），不是参数填错。
	ErrDomainConflict = errors.New("plugin: 该功能域已有启用中的插件")
	// ErrSecretWriteUnsupported 表示提交内容包含凭据字段，而当前没有加密写入能力。
	//
	// 422：客户端可以纠正（去掉凭据字段），且必须让它知道凭据**没有**保存。
	ErrSecretWriteUnsupported = errors.New("plugin: 暂不支持写入加密凭据")
	// ErrConfigRequiredMissing 表示保存后仍缺必填配置项。
	ErrConfigRequiredMissing = errors.New("plugin: 插件配置缺少必填项")
	// ErrUnknownField 表示提交了 schema 里不存在的配置键。
	ErrUnknownField = errors.New("plugin: 配置键不在该插件的 schema 中")
	// ErrInvalidDomain 表示 domain 不在闭集内。
	ErrInvalidDomain = errors.New("plugin: 不支持的功能域")
)

// 功能域闭集（迁移 000022 的 `ck_plugin_domain` 与旧
// `PluginDomain::values()` 完全一致）。
const (
	// DomainPayment 支付网关。
	DomainPayment = "payment"
	// DomainVerification 实名/认证。
	DomainVerification = "verification"
	// DomainCaptcha 人机验证。
	DomainCaptcha = "captcha"
	// DomainMail 邮件。
	DomainMail = "mail"
	// DomainSMS 短信。
	DomainSMS = "sms"
	// DomainUpstream 上游服务器。
	DomainUpstream = "upstream"
	// DomainAddons 附加功能。
	DomainAddons = "addons"
)

// AllDomains 返回全部合法功能域（顺序与旧系统 values() 一致）。
func AllDomains() []string {
	return []string{
		DomainPayment, DomainVerification, DomainCaptcha,
		DomainMail, DomainSMS, DomainUpstream, DomainAddons,
	}
}

// IsValidDomain 报告 domain 是否是闭集内的取值。
func IsValidDomain(domain string) bool {
	for _, d := range AllDomains() {
		if d == domain {
			return true
		}
	}
	return false
}

// singleEnabledDomains 是「同一时刻只能启用一个插件」的功能域。
//
// 依据旧系统 `PluginDomain::singleEnabledDomains()`：
// 人机验证、实名认证、邮件、短信四个域一旦有两个插件同时启用，
// 运行时按 provider 选路就退化成随机选择（验证码发到哪个渠道、
// 短信走哪个通道都不可预期）。
func singleEnabledDomains() []string {
	return []string{DomainCaptcha, DomainVerification, DomainMail, DomainSMS}
}

// RequiresSingleEnabled 报告该功能域是否要求「同域单启用」。
func RequiresSingleEnabled(domain string) bool {
	for _, d := range singleEnabledDomains() {
		if d == domain {
			return true
		}
	}
	return false
}

// Status 是插件的启用状态，对应 `status TINYINT`（0=停用 1=启用）。
//
// 命名为 `Status` 与本仓既有先例一致（ticket.Status / upstream.SupplierStatus）：
// `Status Status` 的字段声明虽然略显重复，但跨包调用处 `plugin.Status` 自解释，
// 而 `plugin.PluginStatus` 会被 revive 判为 stutter。
//
// 用枚举而不是裸 uint8：状态会参与「能否启用」的判断，把 2 当成启用
// 等于允许一个语义未知的插件接收真实流量。
type Status uint8

const (
	// StatusDisabled 停用：仍可读、仍可被历史日志引用，但运行时不得调用。
	StatusDisabled Status = 0
	// StatusEnabled 启用。
	StatusEnabled Status = 1
)

// Valid 报告状态是否是合法取值。
func (s Status) Valid() bool { return s == StatusDisabled || s == StatusEnabled }

// Enabled 报告插件是否启用。
func (s Status) Enabled() bool { return s == StatusEnabled }

// Plugin 是插件注册表的一行（领域模型）。
//
// 字段与 `plugin_integration_plugins` 一一对应，但**不含** `provider_class`
// 与 `source_hash`：前者是旧 PHP 类名（新架构不再使用），后者是本批端点
// 不暴露的安装包摘要。把它们挡在领域模型外，避免 HTTP 层「顺手」多回显字段。
type Plugin struct {
	ID     uint64
	Domain string
	Slug   string
	// Code 对应库列 `plugin_key`（契约字段名 `code`）。
	Code    string
	Name    string
	Version string
	// ManifestHash 是旧清单 sha256 指纹；nil 表示未登记（旧库该列为 NULL）。
	ManifestHash *string
	// Capabilities 来自 `capabilities_json`（旧 config.php 的 capabilities）。
	Capabilities []string
	// ConfigSchema 是 `config_schema_json` 原文：配置端点据此派生字段清单。
	// 以原文而非解析后的结构保存，是因为它是插件的元数据快照，
	// 解析策略属于展示层（parseConfigSchema），不该在模型里固化。
	ConfigSchema json.RawMessage
	Status       Status
	InstalledAt  *time.Time
	EnabledAt    *time.Time
	DisabledAt   *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Config 是插件配置的**可安全展示**部分。
//
// 刻意不含 SecretEncrypted：密文不出存储（包注释不变量 1）。
// 「密钥配没配」由 SecretConfigured 回答。
type Config struct {
	PluginID uint64
	// Values 是 `config_json` 的非敏感配置项；nil 表示从未保存过。
	Values map[string]any
	// SecretConfigured 是 `has_secret_json` 的布尔投影（键 → 是否已配置）。
	SecretConfigured map[string]bool
	UpdatedAt        *time.Time
}

// ConfigField 是 `PluginConfig.fields[]` 的领域表示。
//
// 由插件的 `config_schema_json` + 当前配置值派生，不是独立存储。
type ConfigField struct {
	Key   string
	Label string
	// Secret 表示该字段是凭据（值永不回显）。
	Secret bool
	// Configured 表示该字段已有值（凭据看投影，非凭据看值是否非空）。
	Configured bool
	// ValuePreview 非敏感字段的明文；敏感字段恒为 nil（本批无法解密）。
	ValuePreview *string
}

// schemaItem 是 `config_schema_json` 数组的一个元素。
//
// 只声明本包用到的键；旧系统 schema 还含 options/default/visible_when 等，
// 它们是前端渲染用的，服务端不需要（也不需要校验其形状）。
type schemaItem struct {
	Key      string `json:"key"`
	Title    string `json:"title"`
	Label    string `json:"label"`
	Type     string `json:"type"`
	Secret   bool   `json:"secret"`
	Required bool   `json:"required"`
}

// displayOnlyTypes 是「只用于展示、不承载配置值」的 schema 元素类型。
//
// 旧系统 `PluginConfigRepository::isDisplayOnlySchemaItem` 明确排除
// notice / divider / readonly：它们没有值，若被当成配置项会让
// 「未配置」的判断永远为真，进而让必填校验误报。
var displayOnlyTypes = map[string]bool{
	"notice":   true,
	"divider":  true,
	"readonly": true,
}

// parseConfigSchema 解析 `config_schema_json`。
//
// 解析失败返回空切片而不是错误：schema 是插件自带的元数据，
// 它坏掉不应该让「读配置」整个 500——管理端至少还能看到空表单并重新安装插件。
// 但**合法 JSON 里的单个元素**要逐项校验：没有 key 的元素直接跳过。
func parseConfigSchema(raw json.RawMessage) []schemaItem {
	if len(raw) == 0 {
		return nil
	}
	var items []schemaItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	out := make([]schemaItem, 0, len(items))
	for _, it := range items {
		it.Key = strings.TrimSpace(it.Key)
		if it.Key == "" || displayOnlyTypes[it.Type] {
			continue
		}
		if strings.TrimSpace(it.Label) == "" {
			it.Label = strings.TrimSpace(it.Title)
		}
		if it.Label == "" {
			it.Label = it.Key
		}
		out = append(out, it)
	}
	return out
}

// ParseCapabilities 解析 `capabilities_json`。
//
// 非法 JSON 返回 nil（与「没有能力声明」同义）：能力清单只用于展示与
// 前端功能开关，解析失败不该让整个列表 500。
// 导出给适配器用（适配器只做形状转换，解析规则留在域内）。
func ParseCapabilities(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// RuntimeLogStatus 是运行时日志的结果状态（**契约枚举**：ok/failed/timeout）。
type RuntimeLogStatus string

const (
	// LogStatusOK 调用成功。
	LogStatusOK RuntimeLogStatus = "ok"
	// LogStatusFailed 调用失败。
	LogStatusFailed RuntimeLogStatus = "failed"
	// LogStatusTimeout 调用超时（新契约引入的语义，旧库没有）。
	LogStatusTimeout RuntimeLogStatus = "timeout"
)

// Valid 报告状态是否是契约枚举内的取值。
func (s RuntimeLogStatus) Valid() bool {
	return s == LogStatusOK || s == LogStatusFailed || s == LogStatusTimeout
}

// MapStoredStatus 把**库里的原始值**映射成契约枚举。
//
// 迁移 000022 的列默认值与列注释是 `success/failed`（旧系统只写这两个值），
// 而契约枚举是 ok/failed/timeout。存量 ETL 行全是 `success`，
// 直接透出会让前端生成的枚举类型对不上。
//
// 映射规则：
//   - `success` / `ok` → ok（历史别名向前兼容）
//   - `failed` / `fail` → failed
//   - `timeout` → timeout
//   - 其它未知值 → failed，并保持「未知不等于成功」的保守语义
//     （把未知值报成 ok 会让失败率统计偏低，掩盖真实故障）。
func MapStoredStatus(stored string) RuntimeLogStatus {
	switch strings.ToLower(strings.TrimSpace(stored)) {
	case "success", "ok":
		return LogStatusOK
	case "failed", "fail":
		return LogStatusFailed
	case "timeout":
		return LogStatusTimeout
	default:
		return LogStatusFailed
	}
}

// StoredStatusAliases 返回契约枚举在**库里的全部可能写法**（用于状态筛选）。
//
// 按状态筛选必须同时匹配历史别名，否则「只看成功」会漏掉 ETL 过来的
// `success` 行——那些行恰恰是最早的历史数据。
func StoredStatusAliases(s RuntimeLogStatus) []string {
	switch s {
	case LogStatusOK:
		return []string{"ok", "success"}
	case LogStatusFailed:
		return []string{"failed"}
	case LogStatusTimeout:
		return []string{"timeout"}
	default:
		return nil
	}
}

// RuntimeLog 是运行时日志的一行（领域模型）。
//
// 刻意不含 request_meta_json / response_meta_json 原文的**导出字段**：
// 契约只需要 request_digest（派生摘要），原文体量大且可能含业务数据。
// RequestMeta 是仓储到服务层的**内部搬运字段**（`json:"-"`，不出现在任何
// DTO 里），服务层用它派生摘要后立即清空——因此它必须留在模型上，
// 否则适配器只能把原文塞进 RequestDigest 再由服务层二次计算。
type RuntimeLog struct {
	ID     uint64
	Task   string
	Status RuntimeLogStatus
	// DurationMs nil 表示旧行没有记录耗时。
	DurationMs *int32
	// RequestDigest 是对入参摘要求 sha256 的十六进制串；空串表示没有入参摘要。
	RequestDigest string
	// Error 是异常摘要（写入时已脱敏）；nil 表示无异常信息。
	Error     *string
	CreatedAt time.Time

	// RequestMeta 是入参摘要原文（仅内部搬运，服务层消费后清空）。
	// json:"-" 保证它即使被误放进入 DTO 也不会序列化出去。
	RequestMeta json.RawMessage `json:"-"`
}

// RuntimeLogQuery 是运行时日志列表的查询条件。
type RuntimeLogQuery struct {
	PluginID uint64
	// Status nil 表示不按状态筛选。
	Status *RuntimeLogStatus
}
