// Package provisioning 是履约域：开通 / 续费 / 升降配 / 流量包的上游执行与证据链。
//
// # 域边界
//
// 本域**不拥有**服务实例。服务的生命周期、开通租约、开通累计次数都在 catalog 域
// （`catalog_services.provision_lease_*` / `provision_attempts`，见 DOMAIN-MODEL §3.2）；
// 本域只负责「去上游执行一次履约，并把这次执行留成证据」：
//   - 三张 `provisioning_*` 表：尝试证据 / 连接快照 / 运行态快照；
//   - 状态机 + 租约 + 幂等键由 catalog 承载，本包**不得另造一套**，
//     否则同一服务会出现两个互相矛盾的「当前状态」。
//
// 不得 import 其它业务域（catalog / billing / finance / upstream / plugin …），
// 只依赖标准库、`internal/platform` 与 `db/gen`。跨域引用一律**只存 ID、不建 FK**：
//   - service_id → catalog 域 catalog_services.id
//   - service_upstream_binding_id → catalog 域 catalog_service_upstream_bindings.id
//   - plugin_id → plugin 域 plugin_integration_plugins.id
//
// 迁移里一个 FK 都没有，孤儿行由应用层与 ETL 校验；因此读到的跨域 ID 可能指向
// 已不存在的行，消费方不得假设「有 ID 就一定有对应实体」。
//
// # 核心不变量
//
//  1. 证据链 append-only：`ProvisionAttempt` 只增不改不删（迁移文件头第 3 节）。
//     仓储只暴露 Insert，且撤销 DB 用户的 UPDATE/DELETE 权限；本包不提供
//     「修改历史尝试」的能力。
//  2. 尝试不是状态机：**不得**用「最后一条 attempt 的状态」推导服务状态。
//     上游可能超时后成功，证据链与业务状态天然可短暂不一致；业务结论以
//     catalog 状态机 + 幂等键为准。
//  3. 时间字段一律用指针：`nil` 表示「旧库该列本来就是 NULL」，与零值时间语义不同；
//     迁移与回读都不得把 NULL 伪造成迁移时刻或 Unix 纪元。
//  4. 金额：本域三张表当前**没有**金额列。二期若引入计费相关快照，一律
//     `int64` 分（字段后缀 `Cents`），禁 `float`。
//  5. 凭据：`ConnectionSnapshot.SecretEncrypted` 是 cw1 信封**密文**，禁止当明文用；
//     nil = 尚未配置凭据，非空但过短 = 损坏态（迁移的 CHECK 也会拒绝）。
//     凭据的长期归宿是 `platform_secrets`，届时本列可迁空。
//  6. 校验错误用平台的 `PLT_VALIDATION_FAILED`（HTTP 422），与 catalog/billing 一致；
//     `PRV_*` 码只覆盖业务失败（PRV_PROVISION_FAILED / PRV_BINDING_UNRESOLVED /
//     PRV_ATTEMPT_NOT_FOUND），把入参错误报成它们会得到 500/409，误导重试策略。
package provisioning

import (
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// AttemptAction 是一次履约尝试的动作，也就是「这次是谁触发的上游调用」。
//
// 迁移把该列定为 `VARCHAR(80)` 且有意不做枚举约束：旧库存量行可能带二期未知动作，
// 二期也还会新增（如 `suspend` / `unsuspend` / `reinstate`）。因此本类型**不是闭集**：
// 常量只覆盖当前已证实的四类，写入端允许其它非空值。
//
// 正因如此，方法叫 `Known()` 而不是 `Valid()`：`false` 只表示「尚未登记」，
// 不表示「非法」，调用方不得据此拒读历史行。
type AttemptAction string

const (
	// ActionProvision 新购开通（支付后首次履约）。
	ActionProvision AttemptAction = "provision"
	// ActionRenew 续费履约（旧 ServiceRenewService 的 RENEW_ATTEMPT_ACTION）。
	ActionRenew AttemptAction = "renew"
	// ActionUpgrade 升降配履约（旧 ServiceUpgradeService 的 UPGRADE_ATTEMPT_ACTION）。
	ActionUpgrade AttemptAction = "upgrade"
	// ActionTrafficPackage 流量包购买履约（旧 ServiceTrafficPackageService 直接复用了这个动作名）。
	ActionTrafficPackage AttemptAction = "traffic_package"
)

// Known 报告动作是否已在当前代码中登记。
//
// 只用于统计口径与告警分组：历史行或二期新动作返回 false 是正常现象，
// 不能据此把行判成脏数据（迁移刻意不加 CHECK 的理由与此相同）。
func (a AttemptAction) Known() bool {
	switch a {
	case ActionProvision, ActionRenew, ActionUpgrade, ActionTrafficPackage:
		return true
	default:
		return false
	}
}

// AttemptStatus 是一次履约尝试的结果。
//
// 值域来自旧迁移 2026_10_10_000005 的注释：{success, failed, recorded}。
// **迁移有意不加 CHECK，本类型也不提供强制转换函数**：
//   - 该值域只有一条注释作为证据，旧列既无 CHECK 也无默认值；
//   - 旧库存量数据可能已违反值域，加约束会让 ETL / 上线迁移直接失败；
//   - 读路径必须原样接受未知值（保留证据），只有**新写入**才要求三值之一。
//
// 三态的语义：
//   - `success`：上游已确认执行成功；
//   - `failed`：上游明确失败（或本地在调用前失败），可进入重试判定；
//   - `recorded`：请求已发出并已留证，但上游没有给出可判定的终态
//     （旧 `app/` 现有调用点只写 success/failed，`recorded` 是保留的第三态）。
//     它既不能当成功（会让重试逻辑跳过），也不能当失败（可能重复开通），
//     所以必须独立成值。
type AttemptStatus string

const (
	// AttemptSuccess 上游确认成功。
	AttemptSuccess AttemptStatus = "success"
	// AttemptFailed 明确失败。
	AttemptFailed AttemptStatus = "failed"
	// AttemptRecorded 已记录但无终态判定。
	AttemptRecorded AttemptStatus = "recorded"
)

// Valid 报告状态是否是当前登记的三个值之一。
//
// 只用于**写入前**自检。回读历史行不得调用它做准入判断：旧库可能存在
// 未知值，拒读会丢失证据，而证据链的价值恰恰在于「原样保留发生过什么」。
func (s AttemptStatus) Valid() bool {
	switch s {
	case AttemptSuccess, AttemptFailed, AttemptRecorded:
		return true
	default:
		return false
	}
}

// Succeeded 报告该状态能否视为成功终态。
//
// 只认 `success`：`recorded` 的上游结果未知，当成成功会掩盖「其实没开通」。
func (s AttemptStatus) Succeeded() bool { return s == AttemptSuccess }

// Retryable 报告自动重试流程是否可以据此行发起重试。
//
// 只有 `failed` 可以。`recorded` 的上游可能已经受理，自动重试可能导致重复开通；
// 是否重试仍须再由 catalog 的幂等键与租约判定，本方法只是第一道排除。
func (s AttemptStatus) Retryable() bool { return s == AttemptFailed }

// ProvisionAttempt 是一次履约尝试的证据（append-only）。
//
// 跨域字段全部可空：旧库 FK 为 ON DELETE SET NULL，且解析不到 provider/plugin
// 时写入路径也允许落空。因此 `ServiceID == nil` 是合法历史事实，不是脏数据。
type ProvisionAttempt struct {
	ID uint64
	// ServiceID 指向 catalog 域服务实例；nil 表示归属已丢失（旧 FK SET NULL）。
	ServiceID *uint64
	// ServiceUpstreamBindingID 指向 catalog 域上游绑定；nil 同上。
	ServiceUpstreamBindingID *uint64
	// PluginID 指向 plugin 域插件；nil 表示当时未解析出插件。
	PluginID *uint64
	// ProviderKey 上游 provider 标识（如 mcloud/zjmf）。
	ProviderKey *string
	// Action 触发来源（provision/renew/upgrade/traffic_package/…），非闭集。
	Action AttemptAction
	// Status 结果三态；写入端必须显式赋值（旧列无默认值）。
	Status AttemptStatus
	// TraceID 链路追踪号，用于与日志/账单串联。
	TraceID *string
	// RequestMeta 请求摘要（订单号、目标规格键等）。禁止写入凭据。
	RequestMeta json.RawMessage
	// ResponseMeta 响应摘要（上游实例/账单标识等）。禁止写入凭据。
	ResponseMeta json.RawMessage
	// ErrorCode 错误码（如 provision_failed）；旧写入端由 action + "_failed" 拼出。
	ErrorCode *string
	// ErrorMessage 错误摘要，最长 500 字符；不得含凭据明文。
	ErrorMessage *string
	// AttemptedAt 尝试发生时间；nil = 旧库 NULL，不得伪造成迁移时刻。
	AttemptedAt *time.Time
	CreatedAt   *time.Time
	UpdatedAt   *time.Time

	// AttemptNo 是本次尝试在该服务上的序号（从 1 起），**不是库列**。
	//
	// 次数真源在 catalog 域（`catalog_services.provision_attempts`）。本域若再落
	// 一列计数，两个计数器一旦漂移就无从判断谁对；而证据链自身按 ID 升序即可
	// 还原发生顺序。因此该字段只由服务层在「刚组装、尚未插入」时填入，
	// 供日志/告警引用；0 表示未知（历史行回读时恒为 0）。
	AttemptNo uint32
}

// Validate 校验一条**即将写入**的尝试记录。
//
// 不要求 ID 非零：证据行在 Insert 之前 ID 为 0，这是正常状态。
// 也不校验 AttemptNo：它是派生展示字段，不参与落库。
func (a *ProvisionAttempt) Validate() error {
	if a.ServiceID != nil {
		if err := validateServiceID(*a.ServiceID); err != nil {
			return err
		}
	}
	if err := validateOptionalID("service_upstream_binding_id", a.ServiceUpstreamBindingID); err != nil {
		return err
	}
	if err := validateOptionalID("plugin_id", a.PluginID); err != nil {
		return err
	}
	if err := validateOptionalText("provider_key", a.ProviderKey, 120); err != nil {
		return err
	}
	if a.Action == "" {
		return errs.New(errs.CodePLTValidationFailed, "开通尝试 action 不能为空（旧列 NOT NULL）")
	}
	if err := validateTextLength("action", string(a.Action), 80); err != nil {
		return err
	}
	// 新写入必须落在三值内。若二期新增状态，先加常量再放开——让未知值直接入库
	// 会让失败率统计静默漏算，比在写入点报错更难发现。
	if !a.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"开通尝试状态非法：%q（新写入只允许 success/failed/recorded；历史行回读不经过本校验）", a.Status)
	}
	if err := validateOptionalText("trace_id", a.TraceID, 64); err != nil {
		return err
	}
	if err := validateJSON("request_meta_json", a.RequestMeta); err != nil {
		return err
	}
	if err := validateJSON("response_meta_json", a.ResponseMeta); err != nil {
		return err
	}
	// 失败尝试必须带得上人能看懂的原因；成功尝试带 error_message 则是矛盾数据。
	switch a.Status {
	case AttemptFailed:
		if a.ErrorMessage == nil || *a.ErrorMessage == "" {
			return errs.New(errs.CodePLTValidationFailed, "失败尝试必须填写 error_message，否则无法排查")
		}
	case AttemptSuccess, AttemptRecorded:
		if a.ErrorMessage != nil && *a.ErrorMessage != "" {
			return errs.Newf(errs.CodePLTValidationFailed,
				"状态为 %q 的尝试不应携带 error_message（自相矛盾，会误导失败率统计）", a.Status)
		}
	}
	if err := validateOptionalText("error_code", a.ErrorCode, 80); err != nil {
		return err
	}
	if err := validateOptionalText("error_message", a.ErrorMessage, 500); err != nil {
		return err
	}
	return nil
}

// ConnectionSnapshot 是服务的连接端点 + 加密凭据 + 最近探测时间。
//
// 每个 (service_id, connection_type) 只有一行（迁移唯一键），写入端用
// updateOrInsert 幂等落库；并发同步若绕过该唯一键会写出重复行。
type ConnectionSnapshot struct {
	ID uint64
	// ServiceID 指向 catalog 域服务实例（NOT NULL）。
	ServiceID uint64
	// ServiceUpstreamBindingID / PluginID 可空，理由同 ProvisionAttempt。
	ServiceUpstreamBindingID *uint64
	PluginID                 *uint64
	// ProviderKey 上游 provider 标识。
	ProviderKey *string
	// ConnectionType 连接类型；写入路径固定 `default`，保留多连接扩展位。
	// 空串没有业务含义（旧列 NOT NULL DEFAULT 'default'），写路径应拒绝。
	ConnectionType string
	// Hostname 连接主机名（非密钥，可明文）。
	Hostname *string
	// IPAddress 连接 IP 文本（含 IPv6，迁移列宽 120）。
	IPAddress *string
	// Port 连接端口。用 *uint32 保存 DB 的 INT UNSIGNED 全宽，
	// 避免 ETL 读到异常大值时溢出；写路径用 Validate 限定 1..65535。
	Port *uint32
	// ConnectionJSON 业务连接明细（assigned_ips/nat_* 等）。
	// **禁止出现明文凭据**：本域无法从任意 JSON 里可靠识别密码字段，
	// 摘除凭据是写入方的义务（旧 ServiceTransformService 已显式剔除）。
	ConnectionJSON json.RawMessage
	// SecretEncrypted 连接凭据的 cw1 信封密文（connection_secret / password 等）。
	//
	// **密文，禁止当明文用**：不得直接拼接、比较、写日志或返回给前端；
	// 必须经 platform 的加解密组件按 scope 解密。nil = 尚未配置凭据；
	// 非空但过短 = 损坏态（空串曾被旧系统当成「未配置」，新系统用 CHECK 物理拒绝）。
	SecretEncrypted []byte
	// HasSecretJSON 派生投影：各凭据键是否存在（只含布尔，不含密文）。
	HasSecretJSON json.RawMessage
	// CheckedAt 最近一次连接探测时间；nil = 从未探测。
	CheckedAt *time.Time
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

// HasSecret 报告该连接是否配置了凭据。
//
// 只看密文长度，不解密：调用方拿到 true 仍须走 Require/Optional 语义解密，
// 解密失败必须报错而不是当作「没配置」（ENCRYPTED-SECRETS D1~D4 的教训）。
func (c *ConnectionSnapshot) HasSecret() bool { return len(c.SecretEncrypted) > 0 }

// Validate 校验一条即将写入的连接快照。
func (c *ConnectionSnapshot) Validate() error {
	if err := validateServiceID(c.ServiceID); err != nil {
		return err
	}
	if err := validateOptionalID("service_upstream_binding_id", c.ServiceUpstreamBindingID); err != nil {
		return err
	}
	if err := validateOptionalID("plugin_id", c.PluginID); err != nil {
		return err
	}
	if err := validateOptionalText("provider_key", c.ProviderKey, 120); err != nil {
		return err
	}
	if c.ConnectionType == "" {
		return errs.New(errs.CodePLTValidationFailed, "connection_type 不能为空（唯一键 (service_id, connection_type) 的组成部分）")
	}
	if err := validateTextLength("connection_type", c.ConnectionType, 60); err != nil {
		return err
	}
	if err := validateOptionalText("hostname", c.Hostname, 255); err != nil {
		return err
	}
	if err := validateOptionalText("ip_address", c.IPAddress, 120); err != nil {
		return err
	}
	if c.Port != nil {
		// 0 与 >65535 都不是可连接的 TCP/UDP 端口；放过去只会在连接探测时
		// 得到“网络不通”的假象，掩盖真正的问题（端口写错）。
		if *c.Port == 0 || *c.Port > 65535 {
			return errs.Newf(errs.CodePLTValidationFailed, "连接端口非法：%d（合法范围 1..65535，未知请留 nil）", *c.Port)
		}
	}
	if err := validateJSON("connection_json", c.ConnectionJSON); err != nil {
		return err
	}
	// 与迁移 CHECK `OCTET_LENGTH(secret_encrypted) >= 40` 同值：
	// 空串/过短密文是损坏态，提前在模型层报错能指出是哪一行，
	// 而不是让 INSERT 以一条笼统的 CHECK 违反失败。
	if c.SecretEncrypted != nil && len(c.SecretEncrypted) < 40 {
		return errs.Newf(errs.CodePLTValidationFailed,
			"secret_encrypted 长度为 %d 字节，短于 cw1 信封下限 40（空串/截断是损坏态，未配置请用 nil）",
			len(c.SecretEncrypted))
	}
	if err := validateJSON("has_secret_json", c.HasSecretJSON); err != nil {
		return err
	}
	return nil
}

// RuntimeSnapshot 是上游同步回来的运行态快照（每服务一行，覆盖式更新）。
//
// 字段全部来自上游，**不做语义解释**：status_key 是上游自定义状态键，
// 不是本域枚举；把它翻译成 catalog ServiceStatus 是同步服务的职责，
// 在本模型里“顺便翻译”会把上游未知状态静默归零。
type RuntimeSnapshot struct {
	ID uint64
	// ServiceID 指向 catalog 域服务实例（NOT NULL）。
	ServiceID uint64
	// ServiceUpstreamBindingID / PluginID 可空，理由同 ProvisionAttempt。
	ServiceUpstreamBindingID *uint64
	PluginID                 *uint64
	// ProviderKey 上游 provider 标识。
	ProviderKey *string
	// StatusKey 上游状态键（如 running/suspended），非枚举：上游可自定义。
	StatusKey *string
	// StatusText 上游状态原文摘要，仅展示。
	StatusText *string
	// ResourceJSON 资源规格快照（CPU/内存/磁盘等）。
	ResourceJSON json.RawMessage
	// MetricsJSON 指标快照（带宽/流量等）。其中的用量数值不得写成 float；
	// 若二期需要计费，金额/用量一律整数最小单位。
	MetricsJSON json.RawMessage
	// SnapshotJSON 上游返回的完整运行态快照（排障用，可能含附加字段）。
	SnapshotJSON json.RawMessage
	// SyncedAt 最近同步时间；nil = 从未同步。
	SyncedAt  *time.Time
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

// Validate 校验一条即将写入的运行态快照。
func (r *RuntimeSnapshot) Validate() error {
	if err := validateServiceID(r.ServiceID); err != nil {
		return err
	}
	if err := validateOptionalID("service_upstream_binding_id", r.ServiceUpstreamBindingID); err != nil {
		return err
	}
	if err := validateOptionalID("plugin_id", r.PluginID); err != nil {
		return err
	}
	if err := validateOptionalText("provider_key", r.ProviderKey, 120); err != nil {
		return err
	}
	if err := validateOptionalText("status_key", r.StatusKey, 60); err != nil {
		return err
	}
	if err := validateOptionalText("status_text", r.StatusText, 120); err != nil {
		return err
	}
	if err := validateJSON("resource_json", r.ResourceJSON); err != nil {
		return err
	}
	if err := validateJSON("metrics_json", r.MetricsJSON); err != nil {
		return err
	}
	if err := validateJSON("snapshot_json", r.SnapshotJSON); err != nil {
		return err
	}
	return nil
}

// ErrAttemptNotFound 表示开通尝试记录不存在。
//
// 与 errs.CodePRVAttemptNotFound 配对：仓储层把哨兵翻译成 problem+json，
// 上层用 errors.Is 区分「确实没有（404）」与「查询失败（应重试）」。
// 证据链 append-only，正常业务里只有「查错了 ID」，没有「已删除」。
var ErrAttemptNotFound = errors.New("provisioning: 开通尝试记录不存在")

// validateServiceID 校验服务实例 ID（catalog 域 ID，只借用不 import）。
//
// 0 不是合法主键，且把 0 当「未指定」放过去会让查询退化成全表扫描。
func validateServiceID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "服务 ID 不能为 0")
	}
	return nil
}

// validateOptionalID 校验可空的跨域 ID。
//
// nil 合法（旧库 FK SET NULL 的历史事实）；但**非 nil 的 0 必须拒绝**：
// sql.NullInt64 转换时很容易把 NULL 变成 0，静默放行会让“无绑定”变成
// 一个指向不存在的 0 号行的假引用，后续按 binding_id 关联永远查不到。
func validateOptionalID(field string, id *uint64) error {
	if id == nil {
		return nil
	}
	if *id == 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不能为 0（未知请留 nil）", field)
	}
	return nil
}

// validateTextLength 校验字符串的**字符数**是否超过列宽。
//
// 用 rune 数而非字节数：MySQL VARCHAR(n) 按字符计数，按字节校验会把
// 正常的中文摘要误判为超长。旧写入端用 mb_substr 静默截断，
// 新系统改为拒绝——截断会切掉错误信息里最关键的尾部。
func validateTextLength(field, value string, maxRunes int) error {
	if n := utf8.RuneCountInString(value); n > maxRunes {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 长度 %d 字符，超过上限 %d", field, n, maxRunes)
	}
	return nil
}

// validateOptionalText 校验可空字符串的列宽。
func validateOptionalText(field string, value *string, maxRunes int) error {
	if value == nil {
		return nil
	}
	return validateTextLength(field, *value, maxRunes)
}

// validateJSON 校验 json.RawMessage 是合法 JSON。
//
// MySQL 的 JSON 列会拒绝非法 JSON，但报错发生在 INSERT 时且不带字段语义；
// 在模型层提前检查，才能把「哪个字段写坏了」说清楚。len == 0 视为未填。
func validateJSON(field string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	if !json.Valid(raw) {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不是合法 JSON（MySQL JSON 列会拒绝写入）", field)
	}
	return nil
}
