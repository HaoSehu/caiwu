package settings

// 本文件是「系统设置」三个管理端端点的领域模型与校验规则。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET /api/v1/admin/settings                            adminListSettings
//	PUT /api/v1/admin/settings                            adminUpdateSettings
//	PUT /api/v1/admin/settings/{group}/secrets/{key}      adminUpdateSettingSecret
//
// 三者都以 `platform_settings`（迁移 000041）为唯一存储：按
// `(group_key, item_key)` 唯一键保存键值对，`item_value` 是 TEXT。
//
// # 安全边界（本域最重要的一段）
//
// 设置里混着**明文配置**（站点名、开关）与**凭据**（支付私钥、短信密钥、
// 邮箱口令）。因此：
//
//  1. 敏感项的**明文永不出现在任何响应里**——列表只回 `value_preview`
//     （有值即 `******`）与 `configured`，`value` 为 null；
//  2. 敏感项的写入**只走 secrets 端点**，且写入前必须加密（`enc:` 前缀，
//     与旧 Laravel `Crypt::encryptString` 的信封一致）；`adminUpdateSettings`
//     收到非空敏感值时直接 422，不静默改存明文；
//  3. 空字符串的敏感值在批量更新里表示「保留旧值」（旧系统语义）：
//     管理端表单会把未改动的密码字段回传空串，若当成「清空」，
//     一次普通保存就会把线上支付密钥抹掉。
//
// 域层**没有解密能力**：`SecretCipher` 只有 `Encrypt`。这不是遗漏——
// 拿不到解密就造不出「顺手回显明文」的实现，接口层面的能力裁剪比约定更可靠。
//
// # 分组白名单
//
// `group_key` 是可枚举的字符串，但只有一组已知分组有确定语义（默认值、
// 字段白名单、校验规则）。未知分组分两种：
//
//   - 库里已有行 → 视为真实分组，按「无默认值、无附加校验」处理；
//   - 库里没有任何行，且不在已知分组里 → **404**。这既挡住了「把任意键
//     塞进设置表」的写入面，也让调用方一眼看出是写错了分组名
//     （旧系统对未知分组静默返回空列表，运营只能靠猜）。
//
// # 为什么不在这里做「插件接管」判定
//
// 旧系统的 `SettingService` 会把插件接管的键（`sms_access_key`、
// `alipay_private_key` 等）从管理端保存中过滤掉，交给插件自己写。Go 侧的
// 插件运行时尚未接管这些键（插件域还没有写设置的能力），因此本域：
//
//   - 敏感键**允许经 secrets 端点写入**——否则这些配置在 Go 侧没有落点；
//   - 列表里照常隐藏明文。
//
// 插件接管落地后，应改为「接管组拒绝写入」，而不是两边都能写
// （已记入 coordinatorTodo）。

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// 列宽上限（与 000041 的 DDL 对齐）。
const (
	// MaxGroupKeyLen 是 `group_key VARCHAR(50)` 的长度上限。
	MaxGroupKeyLen = 50
	// MaxItemKeyLen 是 `item_key VARCHAR(100)` 的长度上限。
	MaxItemKeyLen = 100
	// MaxValueLen 是单条设置值的长度上限。
	//
	// `item_value` 是 TEXT（64 KiB 字节），这里按**字符**取 16384：
	// 一段中文明文最多 3 字节/字，16384 字 = 48 KiB，仍在 TEXT 容量内且
	// 留出编码余量。契约对 secrets 端点声明的 maxLength 是 4096，
	// 那个更严格的上限由 HTTP 层单独校验。
	MaxValueLen = 16384
	// MaxSecretLen 是 secrets 端点单值上限（契约 maxLength: 4096）。
	MaxSecretLen = 4096
)

// ─────────────────────────────────────────────────────────────
// 哨兵错误
// ─────────────────────────────────────────────────────────────

// ErrGroupNotFound 表示设置分组不存在（对外 404）。
//
// 判定口径见文件头「分组白名单」：未知分组且库里没有任何行才算不存在。
var ErrGroupNotFound = errors.New("settings: 设置分组不存在")

// ErrSecretKeyNotFound 表示给定键不是可写的敏感项（对外 404）。
//
// 为什么不是 422：键名是**路径资源标识**，写错键名与「没有这个资源」
// 对客户端是同一件事（都得换成正确的键重发）。旧系统用 42200 表达
// 「敏感配置不存在」，新契约只声明了 403，本实现按全局语义取 404。
var ErrSecretKeyNotFound = errors.New("settings: 敏感配置不存在")

// ErrGroupReadOnly 表示分组由插件接管，管理端不可写（对外 409）。
//
// 409 而非 403：调用方的身份与权限都没问题，是**这个分组的写入口**关着。
// 403 会让前端把它当成「账号缺权限」去提示重新登录。
var ErrGroupReadOnly = errors.New("settings: 该设置分组由插件托管，管理端不可写")

// errInvalid 是本域的 422 工厂。
//
// 统一走 `errs` 而不是自定义错误类型：HTTP 层只调用 `errs.WriteProblem`，
// 任何非 `*errs.Error` 都会被归一成 500——参数错误报成服务端 bug 会让前端
// 反复重试一条永远失败的请求。
func errInvalid(field, detail string) error {
	return errs.New(errs.CodePLTValidationFailed, detail).
		WithFields(errs.FieldError{Field: field, Message: detail})
}

// keyPattern 是分组键与条目键的字符集约束。
//
// 只允许「小写字母开头，其后小写字母/数字/下划线」：键名会进 SQL 参数
// （不存在注入），但也会出现在错误文案与审计里；限制字符集让「键名里
// 混入控制字符/引号」这类脏数据在入口就被挡掉。
var keyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// ─────────────────────────────────────────────────────────────
// 敏感键
// ─────────────────────────────────────────────────────────────

// sensitiveKeys 是可经 secrets 端点写入、且列表中必须脱敏的键。
//
// 词表照抄旧系统 `App\Models\Setting::SENSITIVE_KEYS`：
// 它是**历史数据的口径**——库里这些键的值已经是 `enc:` 密文，
// 换一份词表会让旧密文按明文回显，等于一次凭据泄露。
var sensitiveKeys = map[string]struct{}{
	"verification_key":    {},
	"email_password":      {},
	"sms_access_key":      {},
	"sms_secret_key":      {},
	"geetest_captcha_key": {},
	"alipay_private_key":  {},
	"alipay_public_key":   {},
}

// IsSensitiveKey 报告某个条目键是否为敏感项。
func IsSensitiveKey(key string) bool {
	_, ok := sensitiveKeys[strings.TrimSpace(key)]
	return ok
}

// ─────────────────────────────────────────────────────────────
// 已知分组
// ─────────────────────────────────────────────────────────────

// 已知分组名。**只登记有确定语义的组**：新增组必须同时给出默认值或校验
// 规则，否则它只是「库里恰好有一行」的普通分组。
const (
	GroupSystem              = "system"
	GroupBasic               = "basic"
	GroupAccountPolicy       = "account_policy"
	GroupAutomation          = "automation"
	GroupLogArchive          = "log_archive"
	GroupReferral            = "referral"
	GroupNotification        = "notification"
	GroupTrafficPackage      = "traffic_package"
	GroupTrafficPackageItems = "traffic_package_catalog"
	// GroupMessageLimit 是插件接管的组（旧系统 PLUGIN_OWNED_SETTING_GROUPS）。
	GroupMessageLimit = "message_limit"
)

// knownGroups 是**允许写入**的分组闭集（加上「库里已有行」的未知分组）。
var knownGroups = map[string]struct{}{
	GroupSystem:              {},
	GroupBasic:               {},
	GroupAccountPolicy:       {},
	GroupAutomation:          {},
	GroupLogArchive:          {},
	GroupReferral:            {},
	GroupNotification:        {},
	GroupTrafficPackage:      {},
	GroupTrafficPackageItems: {},
	GroupMessageLimit:        {},
}

// IsKnownGroup 报告分组是否在已知闭集内。
func IsKnownGroup(group string) bool {
	_, ok := knownGroups[strings.TrimSpace(group)]
	return ok
}

// pluginOwnedGroups 是插件接管的组：管理端**只读**，写入一律拒绝。
var pluginOwnedGroups = map[string]struct{}{
	GroupMessageLimit: {},
}

// IsPluginOwnedGroup 报告分组是否由插件接管（管理端不可写）。
func IsPluginOwnedGroup(group string) bool {
	_, ok := pluginOwnedGroups[strings.TrimSpace(group)]
	return ok
}

// pluginSettingKeys 是各分组里由插件接管的键：列表不展示、保存时过滤。
//
// 与旧系统 `SettingService::PLUGIN_SETTING_KEYS` 逐字一致。
var pluginSettingKeys = map[string]map[string]struct{}{
	GroupSystem: {
		"captcha_enabled": {}, "captcha_driver": {},
		"geetest_enabled": {}, "geetest_captcha_id": {}, "geetest_captcha_key": {},
	},
	"payment": {
		"alipay_enabled": {}, "alipay_name": {}, "alipay_app_id": {},
		"alipay_private_key": {}, "alipay_public_key": {},
	},
	GroupNotification: {
		"email_host": {}, "email_port": {}, "email_username": {}, "email_password": {},
		"email_from_name": {}, "email_encryption": {}, "email_timeout_seconds": {},
		"sms_driver": {}, "sms_provider": {}, "sms_access_key": {}, "sms_secret_key": {},
		"sms_sign_name": {}, "sms_template_code": {},
		// 全局「允许租户提交短信模板」开关（0/1）。
		// 与 `sms_accounts.allow_template_submit`（逐租户，null=跟随平台）配合：
		// 平台关掉后所有租户都提交不了，租户级值只能进一步收紧、不能放宽。
		"sms_allow_template_submit": {},
	},
	"verification": {
		"verification_driver": {}, "verification_api": {}, "verification_key": {},
		"verification_biz_code": {}, "free_attempts": {}, "retry_fee": {},
	},
}

// IsPluginSettingKey 报告某分组下的某个键是否由插件接管。
func IsPluginSettingKey(group, key string) bool {
	set, ok := pluginSettingKeys[strings.TrimSpace(group)]
	if !ok {
		return false
	}
	_, hit := set[strings.TrimSpace(key)]
	return hit
}

// notificationTemplateKeyPattern 匹配「通知模板正文」类键（`notification` 组）。
//
// 这类键由通知模板端点维护（`/admin/notification/templates`），
// 塞进普通设置保存会与模板服务各写一份、迟早分叉。
var notificationTemplateKeyPattern = regexp.MustCompile(
	`^(email_template_(subject|content|css|enabled)|sms_template_(content|provider_template_id|enabled))_.+$`)

// IsNotificationTemplateSettingKey 报告是否为通知模板正文键。
func IsNotificationTemplateSettingKey(group, key string) bool {
	return strings.TrimSpace(group) == GroupNotification &&
		notificationTemplateKeyPattern.MatchString(strings.TrimSpace(key))
}

// ─────────────────────────────────────────────────────────────
// 默认值
// ─────────────────────────────────────────────────────────────

// defaultItem 是一条分组的默认项。
type defaultItem struct {
	Key   string
	Value string
}

// groupDefaults 是列表接口在「库里还没有行」时回显的默认值。
//
// 与旧系统 `SettingService::getGroupFallbackSettings` 对齐：
// **只有这四个组有列表默认值**。其它组（如 `automation`）的默认值只用于
// 服务端校验（`automationDefaults`），不下发——旧系统同样如此，
// 管理端表单自己带着默认值，服务端多下发一份只会制造两份真理。
var groupDefaults = map[string][]defaultItem{
	GroupAccountPolicy: {
		{Key: "require_verification", Value: "0"},
		{Key: "require_phone", Value: "0"},
		{Key: "require_email", Value: "0"},
	},
	GroupLogArchive: {
		{Key: "retention_days", Value: "30"},
		{Key: "file_retention_days", Value: "180"},
		{Key: "pt_archiver_binary", Value: "/usr/bin/pt-archiver"},
		{Key: "pt_archiver_defaults_file", Value: "/etc/caiwu/pt-archiver.cnf"},
		{Key: "concurrency", Value: "2"},
		{Key: "batch_size", Value: "1000"},
		{Key: "sleep_seconds", Value: "1"},
	},
	GroupTrafficPackage: {
		{Key: "traffic_package_enabled", Value: "1"},
		{Key: "traffic_package_display_threshold_percent", Value: "0"},
		{Key: "traffic_package_button_text", Value: "购买流量包"},
		{Key: "traffic_package_option_field", Value: "flow_limit"},
		{Key: "traffic_package_option_keyword", Value: "流量"},
		{Key: "traffic_package_allow_choice_mode", Value: "1"},
		{Key: "traffic_package_allow_quantity_mode", Value: "1"},
	},
}

// automationDefaults 是 `automation` 组的校验基线（不用于列表回显）。
//
// 值取自旧系统 `SettingService::defaultAutomationConfig`：校验「执行周期 +
// 执行时间」时必须知道**当前**值，而当前值可能来自默认值（库里没行）。
var automationDefaults = map[string]string{
	"expire_suspend_enabled":          "1",
	"expire_suspend_after_days":       "0",
	"expire_suspend_notify_enabled":   "1",
	"expire_unsuspend_notify_enabled": "1",
	"expire_terminate_enabled":        "0",
	"expire_terminate_after_days":     "7",

	"service_lifecycle_schedule_mode": "every_fifteen_minutes",
	"service_lifecycle_schedule_time": "00:00:00",

	"renew_notice_enabled":                "1",
	"renew_create_invoice_enabled":        "1",
	"invoice_unpaid_reminder_enabled":     "1",
	"invoice_unpaid_before_due_days":      "1",
	"invoice_unpaid_second_reminder_days": "0",
	"invoice_overdue_reminder_days":       "1,3,5",

	"billing_maintenance_schedule_mode": "hourly",
	"billing_maintenance_schedule_time": "00:00:00",

	"ticket_auto_close_enabled":       "1",
	"ticket_auto_close_after_hours":   "48",
	"ticket_auto_close_schedule_mode": "hourly",
	"ticket_auto_close_schedule_time": "00:00:00",

	"pending_order_cleanup_enabled":    "1",
	"pending_recharge_cleanup_enabled": "1",
	"order_cleanup_schedule_mode":      "every_fifteen_minutes",
	"order_cleanup_schedule_time":      "00:00:00",
}

// ─────────────────────────────────────────────────────────────
// 视图类型
// ─────────────────────────────────────────────────────────────

// Item 是契约 `SettingGroup.items[]` 的一条。
//
// `Value` 用 any：非敏感项回原始字符串，敏感项恒为 nil（契约要求
// 「敏感字段为 null」）。`ValuePreview` 用指针区分「没有预览」（nil，
// 省略）与「空串预览」（有配置项但值为空）。
type Item struct {
	Key          string  `json:"key"`
	Label        string  `json:"label,omitempty"`
	Secret       bool    `json:"secret"`
	Configured   bool    `json:"configured"`
	Value        any     `json:"value"`
	ValuePreview *string `json:"value_preview"`
}

// GroupView 是契约 `SettingGroup`。
type GroupView struct {
	Group string `json:"group"`
	Items []Item `json:"items"`
}

// Row 是仓储层返回的一行设置。
type Row struct {
	Key   string
	Value string
	// Exists 表示库里确有这一行（false 表示这是默认值补位）。
	Exists bool
}

// ─────────────────────────────────────────────────────────────
// 入参校验
// ─────────────────────────────────────────────────────────────

// NormalizeGroup 校验并归一化分组键。
func NormalizeGroup(raw string) (string, error) {
	group := strings.TrimSpace(raw)
	if group == "" {
		return "", errInvalid("group", "分组不能为空")
	}
	if len(group) > MaxGroupKeyLen {
		return "", errInvalid("group", fmt.Sprintf("分组长度最多 %d 个字符", MaxGroupKeyLen))
	}
	if !keyPattern.MatchString(group) {
		return "", errInvalid("group", "分组只能是小写字母开头的字母/数字/下划线")
	}
	return group, nil
}

// NormalizeKey 校验并归一化条目键。
func NormalizeKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", errInvalid("key", "设置键不能为空")
	}
	if len(key) > MaxItemKeyLen {
		return "", errInvalid("key", fmt.Sprintf("设置键长度最多 %d 个字符", MaxItemKeyLen))
	}
	if !keyPattern.MatchString(key) {
		return "", errInvalid("key", "设置键只能是小写字母开头的字母/数字/下划线")
	}
	return key, nil
}

// NormalizeValue 把 JSON 值转成落库字符串。
//
// 接受 string / bool / 数字（float64 或 int）。**拒绝** null、数组、对象：
// `item_value` 是标量列，把 JSON 结构塞进去会让读方各自解析、各写一套格式。
// 需要结构化配置时应当用**专门的键**（如 `traffic_package_catalog.items`
// 存 JSON 字符串），由前端显式序列化——那种情况在 JSON 里就是一个 string。
func NormalizeValue(raw any) (string, error) {
	switch v := raw.(type) {
	case string:
		if len([]rune(v)) > MaxValueLen {
			return "", errInvalid("values", fmt.Sprintf("设置值长度最多 %d 个字符", MaxValueLen))
		}
		return v, nil
	case bool:
		if v {
			return "1", nil
		}
		return "0", nil
	case float64:
		// JSON 数字都是 float64。整数值去掉小数点，避免 "1.000000" 这类噪声。
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "", errInvalid("values", "设置值不能是 NaN/Inf")
		}
		if v == math.Trunc(v) && math.Abs(v) <= 1<<53 {
			return strconv.FormatInt(int64(v), 10), nil
		}
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case int:
		return strconv.Itoa(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case nil:
		return "", errInvalid("values", "设置值不能为 null（清空请提交空字符串）")
	default:
		return "", errInvalid("values", "设置值只能是字符串、布尔或数字")
	}
}

// ParseBoolValue 把落库字符串解析为布尔（判定 `1/true/on` 为真）。
func ParseBoolValue(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

// IsEmptyValue 报告设置值是否「未配置」。
//
// 与旧系统 `hasSettingValue` 同口径：nil 与全空白都算未配置。
// 注意**密文非空**即为已配置——本域不解密，也不需要解密来回答这个问题。
func IsEmptyValue(raw string) bool {
	return strings.TrimSpace(raw) == ""
}
