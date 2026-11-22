// Package upstream 是上游供应商域：供应商主数据 +「供应商 × 插件 × 环境」绑定。
//
// # 域边界
//
// 本域拥有两张表（000013_upstream.up.sql）：
//   - upstream_suppliers：供应商编码、联系方式、启用状态、排序；
//   - upstream_supplier_plugin_bindings：供应商接入哪个插件、在哪个环境、
//     路由优先级、连通性检查结果与**加密凭据**。
//
// 不得 import 其它业务域（catalog / provisioning / plugin / identity …），
// 只依赖标准库、`internal/platform` 与 `db/gen`。跨域引用一律只存 ID、不建 FK：
//   - PluginID → plugin 域插件。插件被归档后绑定仍必须可读（管理员要能看到
//     「曾经绑过什么、为什么停用」），建 FK 还会让插件启停与迁移顺序互相牵连。
//   - CreatedBy / UpdatedBy → identity 域 admin id，只有审计价值。
//
// 反向引用不在本域：catalog 的 `catalog_product_upstream_bindings` 保存的是
// 本域绑定 ID（`supplier_plugin_binding_id`），由 catalog 自己维护，本域不读它。
//
// 本域**没有**任何金额列：供应商余额由上游实时返回（C-UPS-003），落库快照很
// 快过期，反而会让运营据此做出错误决策。二期若引入余额快照，一律
// `*_cents BIGINT` 整数分，禁 DECIMAL / float（SCHEMA-DESIGN §0 原则 2）。
//
// # 核心不变量
//
//  1. `code` 全局唯一（uk_code）：同一个上游被注册成两个供应商后，商品绑定会
//     分散到两条供应商记录上，余额、可用性与连通状态各自为政，事后无法判断
//     哪条是真的。写入方必须先查重（见 SupplierService.EnsureCodeAvailable），
//     并靠数据库唯一键兜住并发窗口。
//  2. 停用供应商 = `status=0`，**不是软删**。两张表都没有 deleted_at，本包也
//     不提供删除能力：历史绑定、商品映射与订单快照仍引用该供应商。停用只阻止
//     **新增**使用，不级联停用既有绑定——在线服务仍要同步状态与续费。
//  3. 绑定唯一键是 (supplier_id, plugin_id, environment)。重复绑定会让
//     「按 provider 选一个可用绑定」退化成随机选择，开通可能写到账号 A 或 B，
//     而我方数据无法自证该退哪一个。
//  4. 凭据列 `secret_json` 只存**密文**（旧 Laravel Crypt 信封 / 新 cw1 信封），
//     本包既不解析也不记录其内容；nil 表示「尚未配置」。已配置但打不开必须
//     fail-fast，禁止回写 NULL 或空串——那会让「本来没配置」与「配置坏了」
//     再也无法区分（ENCRYPTED-SECRETS §1.3 D1、P0 R-23）。
//  5. 时间字段一律指针：nil 表示旧库该列本来就是 NULL，与零值时间语义不同，
//     迁移与回读都不得把 NULL 伪造成迁移时刻。
//  6. 入参错误统一用 `PLT_VALIDATION_FAILED`（422），与 catalog/provisioning
//     一致；`UPS_*` 只覆盖业务语义（供应商不存在 / 绑定已存在）。把「填错」
//     报成 UPS_SUPPLIER_NOT_FOUND 会让客户端误以为资源被删了。
package upstream

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 本域仓储与服务共用的哨兵错误。
//
// 用哨兵而不是直接抛业务码：仓储适配器只应该知道「没有这一行」「唯一键冲突」
// 这类存储事实，HTTP 语义（404/409）由服务层决定。测试也能用 errors.Is
// 精确断言原因，而不必比对文案。
var (
	// ErrSupplierNotFound 表示供应商不存在（仓储无行）。
	ErrSupplierNotFound = errors.New("upstream: 供应商不存在")
	// ErrBindingNotFound 表示供应商插件绑定不存在。
	ErrBindingNotFound = errors.New("upstream: 供应商插件绑定不存在")
	// ErrBindingExists 表示同一 (supplier, plugin, environment) 已有绑定。
	ErrBindingExists = errors.New("upstream: 供应商插件绑定已存在")
)

// EnvironmentProduction 是绑定的默认运行环境。
//
// 旧列默认值是 'production'（000013 头部第 9 条）；绑定未显式指定环境时必须
// 落到这个值，而不是空串——空串会成为第三个「隐形环境」，让唯一键失效。
const EnvironmentProduction = "production"

// 列宽上限（与 000013_upstream.up.sql 对齐）。
//
// 同一字段的字节/字符计数口径问题见 runeLen。
const (
	maxSupplierNameLen    = 120
	maxSupplierCodeLen    = 50
	maxContactNameLen     = 60
	maxContactPhoneLen    = 30
	maxContactEmailLen    = 100
	maxWebsiteLen         = 255
	maxSupplierNotesLen   = 4000
	maxSupplierSortOrder  = 999999
	maxProviderKeyLen     = 120
	maxEnvironmentLen     = 30
	maxBaseURLLen         = 255
	maxAccountNameLen     = 120
	maxCheckStatusLen     = 30
	maxCheckErrorLen      = 500
	maxSupplierKeywordLen = 120
)

// SupplierStatus 是供应商的启用状态，对应 `status TINYINT`（0=停用 1=启用）。
//
// 用枚举而不是裸 int8：状态会参与「能否新增绑定」的判断，把 2 当成启用
// 等于允许向一个语义未知的供应商写入真实凭据。
type SupplierStatus uint8

const (
	// SupplierDisabled 停用：仍可读、仍可被历史绑定引用，但不能新增使用。
	SupplierDisabled SupplierStatus = 0
	// SupplierEnabled 启用。
	SupplierEnabled SupplierStatus = 1
)

// 状态中文文案。供应商与绑定共用同一套 0/1 语义，集中成常量，
// 避免两处 Label 各写一份后逐渐分叉（例如一边改成「已停用」）。
const (
	labelDisabled = "停用"
	labelEnabled  = "启用"
	labelUnknown  = "未知"
)

// Valid 报告状态是否是合法取值。
func (s SupplierStatus) Valid() bool {
	switch s {
	case SupplierDisabled, SupplierEnabled:
		return true
	default:
		return false
	}
}

// Label 返回中文文案，供错误信息与日志使用。
func (s SupplierStatus) Label() string {
	switch s {
	case SupplierDisabled:
		return labelDisabled
	case SupplierEnabled:
		return labelEnabled
	default:
		return labelUnknown
	}
}

// SupplierStatusFromDB 把库里的状态值转为领域状态。
//
// 独立成函数而非裸转换：表上有 CHECK(status IN (0,1))，读到其它值说明约束被
// 绕过或数据被手工改过。此时必须显式报错让运维核查，不能默默当成停用——
// 那会让一条脏数据从后台「凭空消失」而无人知晓。
func SupplierStatusFromDB(status int8) (SupplierStatus, error) {
	switch status {
	case 0:
		return SupplierDisabled, nil
	case 1:
		return SupplierEnabled, nil
	default:
		return 0, errs.Newf(errs.CodePLTInternal,
			"upstream_suppliers.status 出现非法值 %d（只允许 0/1），数据需要人工核查", status)
	}
}

// Supplier 是供应商的对外视图。
//
// 可空列用指针区分「未填写」（nil）与「填写为空串」：旧库两种写法都有，
// 而空串会让唯一性/展示逻辑出现「看起来是空、实际有值」的分支。
type Supplier struct {
	ID           uint64
	Name         string
	Code         string
	ContactName  *string
	ContactPhone *string
	ContactEmail *string
	Website      *string
	Status       SupplierStatus
	SortOrder    int32
	Notes        *string
	CreatedAt    *time.Time
	UpdatedAt    *time.Time
}

// Enabled 报告供应商是否启用。
func (s *Supplier) Enabled() bool { return s != nil && s.Status == SupplierEnabled }

// Validate 校验供应商**即将写入**的自洽性（不含跨行唯一性检查）。
//
// 不校验 ID：新建时 ID 尚为 0，这是正常状态；ID 的合法性由服务层的
// validateSupplierID 负责。编码唯一性必须查库（GetByCode + uk_code），
// 这里只校验格式。
func (s *Supplier) Validate() error {
	if err := validateRequiredText("供应商 name", s.Name, maxSupplierNameLen); err != nil {
		return err
	}
	if err := validateSupplierCode(s.Code); err != nil {
		return err
	}
	if err := validateOptionalText("contact_name", s.ContactName, maxContactNameLen); err != nil {
		return err
	}
	if err := validatePhone(s.ContactPhone); err != nil {
		return err
	}
	if err := validateEmail(s.ContactEmail); err != nil {
		return err
	}
	if err := validateOptionalURL("website", s.Website, maxWebsiteLen); err != nil {
		return err
	}
	if !s.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"供应商状态非法：%d（只允许 0=停用/1=启用）", s.Status)
	}
	if s.SortOrder < 0 || s.SortOrder > maxSupplierSortOrder {
		return errs.Newf(errs.CodePLTValidationFailed,
			"供应商 sort_order 超出范围：%d（只允许 0..%d）", s.SortOrder, maxSupplierSortOrder)
	}
	if err := validateOptionalText("notes", s.Notes, maxSupplierNotesLen); err != nil {
		return err
	}
	return nil
}

// BindingStatus 是供应商插件绑定的启用状态（0=停用 1=启用）。
//
// 与 catalog 的 UpstreamBinding.Status 不同，这里保留强类型：本域是状态的
// **写入方**，新写入必须显式给出 0/1；读取历史行时由 BindingStatusFromDB
// 做一次显式转换，未知值报内部错误而不是按默认值处理。
type BindingStatus uint8

const (
	// BindingDisabled 绑定停用：路由时不会选中它。
	BindingDisabled BindingStatus = 0
	// BindingEnabled 绑定启用。
	BindingEnabled BindingStatus = 1
)

// Valid 报告绑定状态是否是合法取值。
func (s BindingStatus) Valid() bool {
	switch s {
	case BindingDisabled, BindingEnabled:
		return true
	default:
		return false
	}
}

// Label 返回中文文案。
func (s BindingStatus) Label() string {
	switch s {
	case BindingDisabled:
		return labelDisabled
	case BindingEnabled:
		return labelEnabled
	default:
		return labelUnknown
	}
}

// BindingStatusFromDB 把库里的状态值转为领域状态。
func BindingStatusFromDB(status uint8) (BindingStatus, error) {
	switch status {
	case 0:
		return BindingDisabled, nil
	case 1:
		return BindingEnabled, nil
	default:
		return 0, errs.Newf(errs.CodePLTInternal,
			"upstream_supplier_plugin_bindings.status 出现非法值 %d（只允许 0/1），数据需要人工核查", status)
	}
}

// CheckStatus 是一次连通性检查的结果。
//
// 迁移里该列是 VARCHAR(30) 且**有意不加 CHECK**（历史可能含其它词），
// 所以本类型用于**写入**：新代码只允许 success/failed，与旧
// AdminConfigurationV2QueryService::recordSupplierConnectionCheck 的实际写入一致。
// 回读历史行不得调用 Known 做准入判断。
type CheckStatus string

const (
	// CheckSuccess 检查通过。
	CheckSuccess CheckStatus = "success"
	// CheckFailed 检查失败。
	CheckFailed CheckStatus = "failed"
)

// Known 报告结果是否属于当前允许写入的两值。
func (c CheckStatus) Known() bool {
	switch c {
	case CheckSuccess, CheckFailed:
		return true
	default:
		return false
	}
}

// SupplierPluginBinding 是「供应商 × 插件 × 环境」绑定。
//
// 这是路由上游调用的唯一输入：插件按 PluginID 找执行器，按 SupplierID 找
// 账号与凭据，按 Environment 区分生产/沙箱。任一字段错位都会让开通落到
// 错误的账号上，因此写入前必须完整校验。
type SupplierPluginBinding struct {
	ID uint64
	// SupplierID 是域内 FK（upstream_suppliers.id，ON DELETE RESTRICT）。
	SupplierID uint64
	// PluginID 是 plugin 域插件 ID；跨域只存 ID，不建 FK（见包注释）。
	PluginID uint64
	// ProviderKey 是上游 provider 标识，闭集由 ProviderRegistry::keys() 提供。
	ProviderKey string
	// Environment 运行环境：production / sandbox / ...（一个插件可按环境多绑）。
	Environment string
	Status      BindingStatus
	// Priority 是同 provider 下的路由优先级，数值大优先。
	Priority int32
	// BaseURL 是上游 API 基地址。生产环境要求 HTTPS 由部署配置约束（旧实现
	// 只在 local 环境放行 http），域层只拒绝非 http(s)、无主机与内嵌账号。
	BaseURL *string
	// AccountName 是上游账号名（明文标识，非密钥）。
	AccountName *string
	// ConfigJSON 是非敏感插件配置（legacy_supplier_code 等），必须是合法 JSON。
	ConfigJSON json.RawMessage
	// SecretEncrypted 是**整块密文**（Laravel Crypt / cw1 信封），禁止明文。
	// nil = 尚未配置凭据；非 nil 时本包原样保存、从不解析或打日志。
	SecretEncrypted *string
	// HasSecretJSON 是「各密钥键是否存在」的派生投影，只含布尔，不含密文。
	HasSecretJSON json.RawMessage
	LastCheckedAt *time.Time
	// LastCheckStatus 是最近检查结果；写入路径只允许 success/failed。
	LastCheckStatus *string
	// LastCheckError 是失败摘要，不含凭据（应用截断 500）。
	LastCheckError *string
	CreatedBy      *uint64
	UpdatedBy      *uint64
	CreatedAt      *time.Time
	UpdatedAt      *time.Time
}

// Enabled 报告绑定是否启用。
func (b *SupplierPluginBinding) Enabled() bool { return b != nil && b.Status == BindingEnabled }

// HasSecret 报告绑定是否已配置凭据。
//
// **只看是否存在**，不尝试解密：nil 与非 nil 之间的区别是业务事实，
// 而「密文能否打开」只有在真正调用上游时才可判定，本层不得猜测。
func (b *SupplierPluginBinding) HasSecret() bool {
	return b != nil && b.SecretEncrypted != nil && *b.SecretEncrypted != ""
}

// Validate 校验绑定**即将写入**的自洽性（不含供应商/插件是否存在）。
//
// 不校验 ID：新建时 ID 为 0 是正常状态。
func (b *SupplierPluginBinding) Validate() error {
	if err := validateSupplierID(b.SupplierID); err != nil {
		return err
	}
	if b.PluginID == 0 {
		return errs.New(errs.CodePLTValidationFailed,
			"plugin_id 不能为 0（绑定必须指向一个插件；plugin 域只存 ID、不建 FK，故缺失不会被数据库拦住）")
	}
	if err := validateMachineKey("provider_key", b.ProviderKey, maxProviderKeyLen); err != nil {
		return err
	}
	if err := validateMachineKey("environment", b.Environment, maxEnvironmentLen); err != nil {
		return err
	}
	if !b.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"绑定状态非法：%d（只允许 0=停用/1=启用）", b.Status)
	}
	if b.Priority < 0 {
		return errs.Newf(errs.CodePLTValidationFailed,
			"绑定优先级不能为负：%d（数值大优先，0 表示最低）", b.Priority)
	}
	if err := validateOptionalURL("base_url", b.BaseURL, maxBaseURLLen); err != nil {
		return err
	}
	if err := validateOptionalText("account_name", b.AccountName, maxAccountNameLen); err != nil {
		return err
	}
	if err := validateJSONField("config_json", b.ConfigJSON); err != nil {
		return err
	}
	if err := validateOptionalText("last_check_status", b.LastCheckStatus, maxCheckStatusLen); err != nil {
		return err
	}
	if b.LastCheckStatus != nil && !CheckStatus(*b.LastCheckStatus).Known() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"last_check_status 非法：%q（写入只允许 success/failed）", *b.LastCheckStatus)
	}
	if err := validateOptionalText("last_check_error", b.LastCheckError, maxCheckErrorLen); err != nil {
		return err
	}
	if b.LastCheckError != nil && b.LastCheckStatus == nil {
		return errs.New(errs.CodePLTValidationFailed,
			"last_check_error 已填写但 last_check_status 为空：没有结果的错误摘要在排查时会误导")
	}
	if err := validateSecret(b.SecretEncrypted); err != nil {
		return err
	}
	if err := validateJSONField("has_secret_json", b.HasSecretJSON); err != nil {
		return err
	}
	if err := validateOptionalID("created_by", b.CreatedBy); err != nil {
		return err
	}
	if err := validateOptionalID("updated_by", b.UpdatedBy); err != nil {
		return err
	}
	return nil
}

// runeLen 按字符数计长。
//
// 单独成一个函数而不是各处 len()：VARCHAR(n) 在 utf8mb4 下按字符计，
// 用字节数会让一个中文关键字/名称被算成 3 倍长度而提前拒绝。
func runeLen(s string) int { return len([]rune(s)) }

// validateSupplierID 校验供应商 ID。
//
// 0 不是合法主键；把 0 当「未指定」放过去会让查询退化成全表扫描，或在
// 写入时触发 FK 错误并把真正的装配问题伪装成数据库错误。
func validateSupplierID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "供应商 ID 不能为 0")
	}
	return nil
}

// validateBindingID 校验绑定 ID。
func validateBindingID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "供应商插件绑定 ID 不能为 0")
	}
	return nil
}

// validateSupplierCode 校验供应商标识编码。
//
// 字符集限定为字母/数字/`. _ -`：编码会进入 config_json 的
// legacy_supplier_code、日志与旧系统映射，空格、斜杠等字符会让这些消费方
// 各自做不同的转义，最终同一个上游被当成两家（不变量 1）。
func validateSupplierCode(code string) error {
	if code == "" {
		return errs.New(errs.CodePLTValidationFailed,
			"供应商 code 不能为空（它是上游标识的稳定键，缺失会让绑定无法回指历史数据）")
	}
	return validateMachineKey("code", code, maxSupplierCodeLen)
}

// validateMachineKey 校验一个「机器标识」字段。
//
// 统一要求首尾无空白、长度不超过列宽、只含字母/数字/`. _ -`。这些值会参与
// 唯一键比较与路由查找，任何不可见字符都会制造出「看起来一样、实际不同」
// 的键。
func validateMachineKey(field, value string, limit int) error {
	if value == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不能为空", field)
	}
	if strings.TrimSpace(value) != value {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 首尾不能有空白字符（会导致同一标识出现两种写法）", field)
	}
	if n := runeLen(value); n > limit {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 长度 %d 字符，超过上限 %d", field, n, limit)
	}
	for _, r := range value {
		if !isMachineKeyRune(r) {
			return errs.Newf(errs.CodePLTValidationFailed,
				"%s 含非法字符 %q（只允许字母、数字与 . _ -）", field, r)
		}
	}
	return nil
}

// isMachineKeyRune 报告字符是否属于机器标识允许的集合。
func isMachineKeyRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '.', r == '_', r == '-':
		return true
	default:
		return false
	}
}

// validateRequiredText 校验必填文本。
func validateRequiredText(field, value string, limit int) error {
	if value == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不能为空", field)
	}
	if strings.TrimSpace(value) != value {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 首尾不能有空白字符（否则同一名称会出现两种可见结果）", field)
	}
	if n := runeLen(value); n > limit {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 长度 %d 字符，超过上限 %d", field, n, limit)
	}
	return nil
}

// validateOptionalText 校验可空文本。
//
// 空串一律拒绝并要求用 nil 表达「未填写」：旧库两种写法混用，若新写入也允许
// 空串，「未配置」与「配置为空」会在展示与查询里分叉。
func validateOptionalText(field string, value *string, limit int) error {
	if value == nil {
		return nil
	}
	if *value == "" {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 为空时请使用 null，而不是空串（否则「未配置」与「配置为空」无法区分）", field)
	}
	return validateRequiredText(field, *value, limit)
}

// validatePhone 校验联系电话。
//
// 只做字符集与长度约束（数字、+、-、空格、括号）：号码格式按国家/运营商
// 差异极大，过严的正则会拒绝真实号码，而本字段只用于联系、不参与鉴权。
func validatePhone(value *string) error {
	if value == nil {
		return nil
	}
	if err := validateRequiredText("contact_phone", *value, maxContactPhoneLen); err != nil {
		return err
	}
	for _, r := range *value {
		ok := (r >= '0' && r <= '9') || r == '+' || r == '-' || r == ' ' || r == '(' || r == ')'
		if !ok {
			return errs.Newf(errs.CodePLTValidationFailed,
				"contact_phone 含非法字符 %q（只允许数字、+ - 空格与括号）", r)
		}
	}
	return nil
}

// validateEmail 校验联系邮箱。
//
// 不套用 net/mail.ParseAddress：它接受 "Name <a@b>" 这类带显示名的写法，
// 但本列要存的是可被程序直接使用的地址。错误信息不回显原值，避免 PII 进入
// 响应体与日志。
func validateEmail(value *string) error {
	if value == nil {
		return nil
	}
	s := *value
	if err := validateRequiredText("contact_email", s, maxContactEmailLen); err != nil {
		return err
	}
	if strings.Count(s, "@") != 1 {
		return errs.New(errs.CodePLTValidationFailed,
			"contact_email 格式不正确（需要 local@domain.tld 形式）")
	}
	local, domain, _ := strings.Cut(s, "@")
	if local == "" || domain == "" {
		return errs.New(errs.CodePLTValidationFailed,
			"contact_email 格式不正确（需要 local@domain.tld 形式）")
	}
	if strings.ContainsAny(s, " \t\r\n<>") {
		return errs.New(errs.CodePLTValidationFailed,
			"contact_email 格式不正确（不能含空白或尖括号）")
	}
	if !strings.Contains(domain, ".") ||
		strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") ||
		strings.HasPrefix(domain, "-") || strings.HasSuffix(domain, "-") {
		return errs.New(errs.CodePLTValidationFailed,
			"contact_email 格式不正确（需要 local@domain.tld 形式）")
	}
	return nil
}

// validateOptionalURL 校验可空 URL 字段（website / base_url）。
//
// 与旧 UpsertSupplierRequest 的规则保持一致的部分：只允许 http(s)、必须有主机、
// 禁止把账号密码内嵌在地址里（会随日志与错误响应泄漏）。旧实现还有
// 「内网/保留地址」限制，那属于部署策略（不同环境白名单不同），不放进领域模型。
func validateOptionalURL(field string, value *string, limit int) error {
	if value == nil {
		return nil
	}
	if err := validateOptionalText(field, value, limit); err != nil {
		return err
	}
	u, err := url.Parse(*value)
	if err != nil {
		// 不拼接原始错误：出错字符串可能回显带账号信息的 URL。
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不是合法 URL", field)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 只允许 http/https，当前为 %q", field, u.Scheme)
	}
	if u.Host == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 缺少主机名", field)
	}
	if u.User != nil {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 禁止内嵌账号密码（会随日志与错误响应泄漏）", field)
	}
	return nil
}

// validateSecret 校验凭据密文列。
//
// 只做「看起来像不像被原样保存」的检查：非 nil 时不能是空白串（空串会被
// HasSecret 与旧读取逻辑当成「已配置但内容为空」），也不能首尾带空白
// （说明写入前被 trim 过或拼接出错）。内容本身一律当作不透明密文，不解析、
// 不比对格式——解密失败的判定只能发生在真正使用凭据的调用点。
func validateSecret(value *string) error {
	if value == nil {
		return nil
	}
	if strings.TrimSpace(*value) == "" {
		return errs.New(errs.CodePLTValidationFailed,
			"secret_json 不能是空串或纯空白：未配置请用 null；空串会被误判为「已配置」")
	}
	if strings.TrimSpace(*value) != *value {
		return errs.New(errs.CodePLTValidationFailed,
			"secret_json 首尾含空白字符：密文必须原样保存，trim 后的密文无法解密")
	}
	// 只存密文红线：拒绝明文。凭据信封是 Laravel Crypt / cw1 的
	// `{iv,value,mac}` JSON 结构（见 cmd/adapter/plugin_secret.go）。
	// 这里校验它确实是该结构，挡住「把明文 api_key 原样传进来」——
	// 否则明文会落库，违反「secret_json 只存密文」（UPS-CREATE-NO-ENCRYPT）。
	var env struct {
		IV    string `json:"iv"`
		Value string `json:"value"`
		MAC   string `json:"mac"`
	}
	if err := json.Unmarshal([]byte(*value), &env); err != nil ||
		env.IV == "" || env.Value == "" || env.MAC == "" {
		return errs.New(errs.CodePLTValidationFailed,
			"secret_json 必须是已加密的信封（{iv,value,mac} JSON），不接受明文；请在客户端加密后再提交").
			WithFields(errs.FieldError{Field: "secret_json", Message: "必须是加密信封，禁止明文"})
	}
	return nil
}

// validateJSONField 校验 JSON 列格式。
//
// nil 合法（列可空）；非 nil 必须是完整 JSON 对象/数组。允许 null 字面量会让
// json.Valid 通过但后续解析得到 nil 指针，形同未写，故额外拒绝 "null"。
func validateJSONField(field string, raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	if !json.Valid(raw) {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不是合法 JSON", field)
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return errs.Newf(errs.CodePLTValidationFailed,
			"%s 为 JSON null 时请直接留空（nil），不要写 null 字面量", field)
	}
	return nil
}

// validateOptionalID 校验可空主键（审计字段）。
func validateOptionalID(field string, id *uint64) error {
	if id == nil {
		return nil
	}
	if *id == 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不能为 0（未知请留 nil）", field)
	}
	return nil
}
