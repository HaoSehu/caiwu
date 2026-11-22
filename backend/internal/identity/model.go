// Package identity 是身份域：会员账号、管理员与 RBAC、会员等级、实名状态与登录审计。
//
// # 域边界
//
// 本域拥有 10 张 `identity_*` 表：
//
//	identity_users / identity_user_accounts / identity_user_notifications
//	identity_admin_users / identity_roles / identity_admin_user_roles
//	identity_admin_login_logs / identity_member_levels
//	identity_member_level_group_discounts / identity_verification_histories
//
// 不得 import 其它业务域（finance / billing / catalog / marketing …）。
// 只依赖标准库、`internal/platform`、`internal/platform/contract` 与 `db/gen`。
// 跨域引用一律**只存 ID**：`promotion_ambassador_id`（marketing）、
// `marketing_product_group_id`（marketing）都可能指向已删除的行，消费方不得
// 假设「有 ID 就一定有实体」。
//
// 但有一处不能只做「存 ID」：**会话吊销**。禁用用户/改密必须让该主体全部令牌
// 立即失效，本域只定义 `SessionRevoker` 接口，实现在 platform/authz，由 cmd/
// 注入——依赖倒置不降低安全语义（见 user.go）。
//
// # 核心不变量（违反即生产事故）
//
//  1. **口令校验必须按存储内容的形态选校验器，不能用一种试所有**。
//     `identity_users.password_hash` 同时存在三种形态：bcrypt（`$2y$`/`$2a$`/`$2b$`）、
//     ZJMF 迁移遗留的 `###`+32 位 md5、以及历史异常值。三者互不兼容：
//     把 `###…` 丢给 bcrypt 会让这批用户**永远登不上**，把 bcrypt 哈希交给 md5
//     比较则永远不等。`password_algo` 列只是**观测标签**，不得参与鉴权判定——
//     ETL 贴错标就会锁死用户（PASSWORD-HASH.md D-2）。判定逻辑集中在 password.go。
//  2. **禁用用户必须让全部会话失效**，不是踢掉一个 token。单 jti 吊销只能覆盖
//     调用方手里那一个 claims，其它设备上的令牌仍可用到过期（红队 H-3）。
//  3. 金额一律 `int64` 分，禁 `float`；折扣比例用万分比 `int32` 表达
//     （9000 = 九折 = 保留 90%），二者互斥且由 Apply 的校验保证。
//  4. 时间字段用 `*time.Time` 表示「DB 为 NULL」。零值时间（0001-01-01）与 NULL
//     语义不同：前者会被当成真实时刻参与「最近登录」排序与过期判断。回读时不得
//     把 NULL 伪造成迁移时刻或 Unix 纪元。
//  5. 错误码只用已登记的 `IDN_*` 与 `PLT_*`。入参/状态冲突用
//     `PLT_VALIDATION_FAILED`（422），与 catalog/provisioning 一致；把入参错误
//     报成 `IDN_FORBIDDEN` 会让客户端误判成权限问题而不再纠正参数。
package identity

import (
	"errors"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 各字段的长度上限，与迁移里的列宽一一对应。
//
// 集中成常量而不是散落字面量：校验逻辑与 DDL 一旦漂移，写入会在 DB 层被截断
// （MySQL 非严格模式）或被拒绝（严格模式），两种结果都比在入口处 422 更难查。
const (
	maxAccountLen          = 191 // identity_users.account / email
	maxDisplayNameLen      = 64
	maxPhoneLen            = 32
	maxRealNameLen         = 50
	maxVerificationMessage = 255
	maxAdminUsernameLen    = 50 // identity_admin_users.username
	maxAdminNicknameLen    = 50
	maxAdminEmailLen       = 100
	maxRoleNameLen         = 50 // identity_roles.name
	maxRoleLabelLen        = 100
	maxPermissionCodeLen   = 64
	maxRolePermissions     = 128 // 与 platform/authz 的 maxScopes 对齐（见 AdminRole.Validate）
	maxLoginSnapshotLen    = 64  // 审计快照列 username/nickname/role_name 均为 VARCHAR(64)
	maxIPLen               = 45  // IPv6 文本最长 45 字节
	maxBrowserLen          = 64
	maxOperatingSystemLen  = 64
	// 注：`failure_reason` 列宽 VARCHAR(32) 不设常量。该列是**闭集枚举**
	// （FailureReason 是闭集枚举，最长取值 `invalid_credentials` 19 字符），
	// Valid() 已保证不会写入超长值；再加一道长度校验是永远不可达的死代码，
	// 而不可达的校验会让人误以为「这里有被验证过的防护」。
	ratioScale int32 = 10000
)

// UserStatus 是会员启用状态，与 `identity_users.status` 对应。
type UserStatus int8

const (
	// UserDisabled 已禁用：登录返回 IDN_ACCOUNT_DISABLED，且全部会话必须被吊销。
	UserDisabled UserStatus = 0
	// UserActive 正常。
	UserActive UserStatus = 1
)

// Valid 报告状态是否合法。
func (s UserStatus) Valid() bool {
	switch s {
	case UserDisabled, UserActive:
		return true
	}
	return false
}

// CustomerType 是客户类型，决定控制台菜单下发（C-IDN-021）。
//
// 取值受迁移 CHECK 约束（三选一）；用自定义类型而非裸 string，
// 让「多打一个字母的 customer_type」在入口处就被拦住。
type CustomerType string

const (
	// CustomerPersonal 个人客户
	CustomerPersonal CustomerType = "personal"
	// CustomerEnterprise 企业客户
	CustomerEnterprise CustomerType = "enterprise"
	// CustomerChannel 渠道客户
	CustomerChannel CustomerType = "channel"
)

// Valid 报告客户类型是否合法。
func (t CustomerType) Valid() bool {
	switch t {
	case CustomerPersonal, CustomerEnterprise, CustomerChannel:
		return true
	}
	return false
}

// VerificationStatus 是实名认证状态，与 `identity_users.verification_status` 对应。
//
// 旧库用独立的 `is_verified` 布尔列表达「是否已认证」，迁移把它收敛成单一状态列；
// 两者若并存就会出现「is_verified=1 但 verification_status=0」这类自相矛盾的行，
// 因此 ETL 必须校验一致性，运行期只认本列。
type VerificationStatus int8

const (
	// VerificationNone 未提交实名认证
	VerificationNone VerificationStatus = 0
	// VerificationPending 认证中（已提交，等待渠道回调）
	VerificationPending VerificationStatus = 1
	// VerificationVerified 已认证（终态）
	VerificationVerified VerificationStatus = 2
	// VerificationFailed 认证失败，可重新提交
	VerificationFailed VerificationStatus = 3
)

// Valid 报告状态是否合法。
func (s VerificationStatus) Valid() bool {
	switch s {
	case VerificationNone, VerificationPending, VerificationVerified, VerificationFailed:
		return true
	}
	return false
}

// CanTransitionTo 是实名状态机的唯一判定入口。
//
// 为什么必须有状态机而不是「随便写」：认证结果来自**外部渠道回调**，回调会重试、
// 会乱序、也可能被伪造。没有转换约束时，一条迟到的「失败」回调能把已认证用户
// 打回失败态，进而影响提现与实名相关能力。
//
// 允许的转换（箭头即唯一合法方向）：
//
//	未提交(0) → 认证中(1)
//	认证中(1) → 已认证(2) | 失败(3)
//	失败(3)   → 认证中(1)        // 重新提交
//
// `已认证(2)` 是终态：要降级必须走管理端显式的「撤销认证」流程（另一条带审计的
// 路径），不在本状态机里悄悄发生。同态转换也返回 false——重复提交同一条回调
// 属于调用方缺陷，静默接受会掩盖重放问题；幂等应由调用方按 certify_id 去重。
func (s VerificationStatus) CanTransitionTo(next VerificationStatus) bool {
	switch s {
	case VerificationNone:
		return next == VerificationPending
	case VerificationPending:
		return next == VerificationVerified || next == VerificationFailed
	case VerificationFailed:
		return next == VerificationPending
	case VerificationVerified:
		return false
	}
	return false
}

// AdminStatus 是管理员启用状态，与 `identity_admin_users.status` 对应。
type AdminStatus int8

const (
	// AdminDisabled 已禁用：登录返回 IDN_ACCOUNT_DISABLED，权限判定一律拒绝。
	AdminDisabled AdminStatus = 0
	// AdminEnabled 正常。
	AdminEnabled AdminStatus = 1
)

// Valid 报告状态是否合法。
func (s AdminStatus) Valid() bool {
	switch s {
	case AdminDisabled, AdminEnabled:
		return true
	}
	return false
}

// MemberLevelStatus 是会员等级启用状态。
type MemberLevelStatus int8

const (
	// MemberLevelDisabled 已停用：不再对新订单生效，存量订阅保持原样。
	MemberLevelDisabled MemberLevelStatus = 0
	// MemberLevelEnabled 启用。
	MemberLevelEnabled MemberLevelStatus = 1
)

// Valid 报告状态是否合法。
func (s MemberLevelStatus) Valid() bool {
	switch s {
	case MemberLevelDisabled, MemberLevelEnabled:
		return true
	}
	return false
}

// PasswordAlgo 是 `identity_users.password_algo` 的取值——**写入时的观测标签**。
//
// 硬规则（PASSWORD-HASH.md D-2）：**鉴权判定只看内容，不看本列**。
// 本列只服务于三件事：迁移普查、残留告警、运营筛选。ETL 贴错标时以内容为准，
// 记 `password_algo_mismatch` 计数，但不自动改列（否则会掩盖 ETL 缺陷）。
//
// 取值受迁移 CHECK 约束（bcrypt / legacy_zjmf_md5），所以这里只有两个值：
// 设计文档建议扩展出 `unknown`，但那需要改平台迁移文件，不在本域范围内；
// 未识别的存量行在写路径上保持原标签不变。
type PasswordAlgo string

const (
	// PasswordAlgoBcrypt bcrypt 族（$2y$/$2a$/$2b$），新系统写入的唯一形态
	PasswordAlgoBcrypt PasswordAlgo = "bcrypt"
	// PasswordAlgoLegacyZJMFMD5 ZJMF 迁移遗留的 `###`+md5
	//
	// 编译器与 linter 说明（G101 的启发式按「变量名含 password/secret + 字符串
	// 字面量」判定硬编码凭据）：这里是**枚举取值**，与迁移 CHECK 的字符串一致，
	// 不是凭据；改成常量拼接只会让取值在 DDL 与本文件之间更难核对。
	PasswordAlgoLegacyZJMFMD5 PasswordAlgo = "legacy_zjmf_md5" //nolint:gosec // G101 误报：枚举取值，非凭据
)

// Valid 报告标签是否是迁移允许的取值。
func (a PasswordAlgo) Valid() bool {
	switch a {
	case PasswordAlgoBcrypt, PasswordAlgoLegacyZJMFMD5:
		return true
	}
	return false
}

// ConsistentWith 报告标签与实测格式是否一致，**只用于告警计数**。
//
// 不参与任何鉴权分支：即便本方法返回 false，校验仍按实测格式进行。
func (a PasswordAlgo) ConsistentWith(f PasswordFormat) bool {
	switch a {
	case PasswordAlgoBcrypt:
		return f == FormatBcrypt
	case PasswordAlgoLegacyZJMFMD5:
		return f == FormatLegacyZJMFMD5
	}
	return false
}

// LoginStatus 是管理员登录审计的结果列（`identity_admin_login_logs.status`）。
type LoginStatus uint8

const (
	// LoginFailed 登录失败
	LoginFailed LoginStatus = 0
	// LoginSuccess 登录成功
	LoginSuccess LoginStatus = 1
)

// Valid 报告结果是否合法。
func (s LoginStatus) Valid() bool {
	switch s {
	case LoginFailed, LoginSuccess:
		return true
	}
	return false
}

// FailureReason 是管理员登录失败的原因，取值来自迁移列注释。
//
// 三个值：invalid_credentials / account_disabled / mfa_invalid。对外响应永远是
// 统一的「账号或口令错误」，原因只进审计表——把「账号不存在」「口令错」
// 「账号禁用」「动态码错」分别回显给调用方，等于给出账号枚举与状态探测接口。
type FailureReason string

const (
	// FailureNone 无失败原因（登录成功时为空串）
	FailureNone FailureReason = ""
	// FailureInvalidCredentials 账号不存在 / 口令错误 / 存储值不可用，
	// 三者对外同形，审计里也只归成这一类，避免审计表本身泄露账号是否存在。
	//
	// 编译器与 linter 说明同 PasswordAlgoLegacyZJMFMD5：G101 的启发式把「含
	// credential 的字符串」当成硬编码凭据，此处是审计表 failure_reason 列的枚举取值。
	FailureInvalidCredentials FailureReason = "invalid_credentials" //nolint:gosec // G101 误报：枚举取值，非凭据
	// FailureAccountDisabled 账号已被禁用（口令正确时才记录，否则仍记
	// invalid_credentials，避免「猜对禁用账号的口令」被发现）。
	FailureAccountDisabled FailureReason = "account_disabled"
	// FailureMFAInvalid 双因素第二步失败：挑战过期/已消费/环境不符/动态码或恢复码错误。
	//
	// 四种情况合并成一个取值是刻意的（与旧库 `AdminLoginLog::REASON_MFA_INVALID`
	// 一致）：分开记会让审计表本身变成「攻击者猜对了哪一步」的结果集。
	// 列宽 VARCHAR(32) 足够（`mfa_invalid` 11 字符）。
	FailureMFAInvalid FailureReason = "mfa_invalid"
)

// Valid 报告失败原因是否是迁移允许的取值。
func (r FailureReason) Valid() bool {
	switch r {
	case FailureNone, FailureInvalidCredentials, FailureAccountDisabled, FailureMFAInvalid:
		return true
	}
	return false
}

// DiscountType 是会员等级折扣的类型。
//
// 旧库用一个 DECIMAL 列承载两种语义（保留比例 / 固定减免），金额列被
// 「禁 float」红线禁止，因此按类型拆成两列，二者互斥。
type DiscountType int8

const (
	// DiscountRetainRatio 保留比例：价格为原价的 ratio_bp/10000（9000 = 九折）
	DiscountRetainRatio DiscountType = 1
	// DiscountFixedAmount 固定减免：价格为原价减去 amount_cents，最低到 0
	DiscountFixedAmount DiscountType = 2
)

// Valid 报告折扣类型是否合法。
func (t DiscountType) Valid() bool {
	switch t {
	case DiscountRetainRatio, DiscountFixedAmount:
		return true
	}
	return false
}

// 领域内「找不到」哨兵错误。
//
// 用哨兵而不是业务错误码：仓储层是持久化契约，不该知道 HTTP 语义；
// 服务层据此决定对外是 404 还是按「账号或口令错误」统一处理。
var (
	// ErrUserNotFound 会员不存在（含软删）
	ErrUserNotFound = errors.New("identity: 会员不存在")
	// ErrAdminNotFound 管理员不存在
	ErrAdminNotFound = errors.New("identity: 管理员不存在")
	// ErrRoleNotFound 角色不存在
	ErrRoleNotFound = errors.New("identity: 角色不存在")
	// ErrAdminUsernameTaken 管理员登录账号已被占用（唯一键 uk_username 冲突）。
	//
	// 与 ErrAdminNotFound 一样是**仓储层哨兵**：持久化层只知道「唯一键冲突」，
	// 由服务层翻译成 409（IDN_CONFLICT）。放在这里而不是让适配器直接造业务错误，
	// 是为了让「适配器不 import errs 的码表」这条边界保持成立。
	ErrAdminUsernameTaken = errors.New("identity: 管理员登录账号已被占用")
	// ErrMemberLevelNotFound 会员等级不存在
	ErrMemberLevelNotFound = errors.New("identity: 会员等级不存在")
	// ErrDiscountNotFound 该等级在指定营销组下没有折扣配置
	ErrDiscountNotFound = errors.New("identity: 会员等级折扣未配置")
	// ErrPasswordRehashConflict 惰性重哈希的 CAS 失败（期间被并发改密/删除）。
	//
	// **不是登录失败**：调用方只记日志与指标，不能让登录回滚（PASSWORD-HASH D-4）。
	ErrPasswordRehashConflict = errors.New("identity: 口令重哈希 CAS 冲突，已放弃本次重哈希")
)

// User 是会员账号的完整视图（含 PII）。
//
// 只有管理端与登录流程可以持有它；列表接口必须使用脱敏视图
// （`phone_masked`），否则一条列表查询就把全量手机号泄露给前端缓存。
type User struct {
	ID uint64
	// Account 是登录账号（手机号/邮箱/用户名三合一），唯一
	Account string
	// PasswordHash 是原始存储值，**禁止写入日志**（弱哈希可离线爆破）
	PasswordHash string
	// PasswordAlgo 是观测标签，不参与鉴权
	PasswordAlgo PasswordAlgo
	// Email / Phone 为 nil 表示 SQL NULL；空串表示「已设置但为空」。
	// 二者在「软删释放唯一性」的逻辑里语义不同，不能合并。
	Email        *string
	Phone        *string
	PhoneMasked  *string
	DisplayName  string
	CustomerType CustomerType
	// MemberLevelID 为 nil 表示未分级（不是 0 级）
	MemberLevelID *uint64
	Company       string
	RealName      string
	// IDCardEncrypted 是加密存储的证件号密文，禁当明文用
	IDCardEncrypted     *string
	VerificationStatus  VerificationStatus
	VerificationMessage string
	VerifiedAt          *time.Time
	ReferralCode        *string
	ReferrerUserID      *uint64
	// TotalSalesCents 是累计消费（分），推荐业绩口径
	TotalSalesCents int64
	Status          UserStatus
	LastLoginIP     *string
	LastLoginAt     *time.Time
	// DeletedAt 非 nil 即软删：账号不可登录，且 account 唯一性已释放
	DeletedAt *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// IsDeleted 报告会员是否已软删。
func (u *User) IsDeleted() bool { return u != nil && u.DeletedAt != nil }

// Validate 校验会员行的结构合法性（入口与回读共用）。
func (u *User) Validate() error {
	if u == nil {
		return errs.New(errs.CodePLTValidationFailed, "会员不能为 nil")
	}
	if u.ID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	if strings.TrimSpace(u.Account) == "" {
		return errs.New(errs.CodePLTValidationFailed, "登录账号不能为空")
	}
	if utf8.RuneCountInString(u.Account) > maxAccountLen {
		return errs.Newf(errs.CodePLTValidationFailed, "登录账号超长（上限 %d）", maxAccountLen)
	}
	if u.PasswordHash == "" {
		// 空哈希是数据损坏：登录必然失败，且会让「存储值不可用」告警长期漂红。
		return errs.Newf(errs.CodePLTValidationFailed, "会员 %d 的口令哈希为空（数据损坏）", u.ID)
	}
	if !u.PasswordAlgo.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "password_algo 非法：%q", u.PasswordAlgo)
	}
	if !u.CustomerType.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "customer_type 非法：%q", u.CustomerType)
	}
	if !u.VerificationStatus.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "verification_status 非法：%d", u.VerificationStatus)
	}
	if !u.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "status 非法：%d", u.Status)
	}
	if u.TotalSalesCents < 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "累计消费不能为负：%d 分", u.TotalSalesCents)
	}
	if u.Email != nil && utf8.RuneCountInString(*u.Email) > maxAccountLen {
		return errs.Newf(errs.CodePLTValidationFailed, "邮箱超长（上限 %d）", maxAccountLen)
	}
	if u.Phone != nil && utf8.RuneCountInString(*u.Phone) > maxPhoneLen {
		return errs.Newf(errs.CodePLTValidationFailed, "手机号超长（上限 %d）", maxPhoneLen)
	}
	if u.RealName != "" && utf8.RuneCountInString(u.RealName) > maxRealNameLen {
		return errs.Newf(errs.CodePLTValidationFailed, "实名姓名超长（上限 %d）", maxRealNameLen)
	}
	if u.VerificationMessage != "" && utf8.RuneCountInString(u.VerificationMessage) > maxVerificationMessage {
		return errs.Newf(errs.CodePLTValidationFailed, "认证说明超长（上限 %d）", maxVerificationMessage)
	}
	return nil
}

// LoginAllowed 报告该会员当前是否允许登录。
//
// 分开返回两种码而不是统一 401：禁用是**账号状态**（403，客户端应提示联系客服），
// 软删是**主体不存在**（401，客户端应回登录页）。把两者混成一个码会让用户
// 在「账号被禁用」时反复重试口令。
func (u *User) LoginAllowed() error {
	if u == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "账号或口令错误")
	}
	if u.IsDeleted() {
		return errs.New(errs.CodeIDNUnauthenticated, "账号或口令错误")
	}
	if u.Status != UserActive {
		return errs.New(errs.CodeIDNAccountDisabled, "")
	}
	return nil
}

// AdminUser 是管理员账号视图。
type AdminUser struct {
	ID uint64
	// Username 全局唯一；登录后作为审计快照写入
	Username     string
	PasswordHash string
	// RoleID 是主角色。多角色绑定在 identity_admin_user_roles，
	// 旧库 `role_id` 与关联表并存，读权限时两者都必须考虑（见 admin.go）。
	RoleID       uint64
	Nickname     string
	Email        *string
	Status       AdminStatus
	MFAEnabled   bool
	MFAEnabledAt *time.Time
	LastLoginAt  *time.Time
	LastLoginIP  *string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Validate 校验管理员行的结构合法性。
func (a *AdminUser) Validate() error {
	if a == nil {
		return errs.New(errs.CodePLTValidationFailed, "管理员不能为 nil")
	}
	if a.ID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "管理员 ID 不能为 0")
	}
	if strings.TrimSpace(a.Username) == "" {
		return errs.New(errs.CodePLTValidationFailed, "管理员账号不能为空")
	}
	if utf8.RuneCountInString(a.Username) > maxAdminUsernameLen {
		return errs.Newf(errs.CodePLTValidationFailed, "管理员账号超长（上限 %d）", maxAdminUsernameLen)
	}
	if a.PasswordHash == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "管理员 %d 的口令哈希为空（数据损坏）", a.ID)
	}
	if a.RoleID == 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "管理员 %d 未绑定角色", a.ID)
	}
	if !a.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "管理员状态非法：%d", a.Status)
	}
	if utf8.RuneCountInString(a.Nickname) > maxAdminNicknameLen {
		return errs.Newf(errs.CodePLTValidationFailed, "管理员昵称超长（上限 %d）", maxAdminNicknameLen)
	}
	if a.Email != nil && utf8.RuneCountInString(*a.Email) > maxAdminEmailLen {
		return errs.Newf(errs.CodePLTValidationFailed, "管理员邮箱超长（上限 %d）", maxAdminEmailLen)
	}
	// MFAEnabled 与 MFAEnabledAt 必须一致：前者是后者的派生值（见适配器的
	// identityAdminToDomain）。两者不符会让登录主路径与 MFA 用例读到不同的
	// 「这个账号开没开双因素」——那正是「跳过第二步直接登录」的入口。
	if a.MFAEnabled != (a.MFAEnabledAt != nil) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"管理员 %d 的 MFA 状态自相矛盾（enabled=%t, enabled_at 非空=%t）",
			a.ID, a.MFAEnabled, a.MFAEnabledAt != nil)
	}
	return nil
}

// permissionCodeRe 是权限码格式：`group.action` 或 `group:action`，全小写。
//
// 两种分隔符都必须接受，因为项目里**同时存在两种已落地的写法**：
//   - 管理端权限码沿用旧库 `AdminPermissions.php` 的 `user.manage` 风格
//     （`docs/API-DESIGN.md` D-2 明确记着「沿用 user.manage vs 改为
//     admin:user:manage」尚待裁决）；
//   - 客户端 scope 用 `invoice:read`（`API-DESIGN.md` §1.7 的载荷示例、
//     authz 的测试向量都是这个形状）。
//
// 在这一层替项目裁定命名会把「未决」变成既成事实；收敛到单一时只需要紧这里，
// 不必再去追每个角色数据。分隔符要求**整串一致**（全 `.` 或全 `:`）：
// 允许混写会让 `user:manage.read` 这种半改一半的历史数据蒙混过关，
// 而它既不匹配任何一侧的约定。
//
// 只做格式校验而不做白名单校验：权限目录由管理端维护，本域不该内置那 80 个码的
// 副本（副本一旦漂移，合法角色会被拒绝保存）。
var permissionCodeRe = regexp.MustCompile(
	`^[a-z][a-z0-9_]*(?:(?:\.[a-z][a-z0-9_]*)+|(?::[a-z][a-z0-9_]*)+)$`)

// AdminRole 是管理员角色及其权限码集合。
type AdminRole struct {
	ID uint64
	// Name 是角色标识（唯一、稳定，程序按它判断内置角色）
	Name string
	// Label 是显示名；为空时展示 Name
	Label       string
	Permissions []string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// DisplayName 返回展示名（Label 为空时退回 Name）。
func (r *AdminRole) DisplayName() string {
	if r == nil {
		return ""
	}
	if r.Label != "" {
		return r.Label
	}
	return r.Name
}

// HasPermission 报告角色是否含指定权限码。
//
// 空权限码一律返回 false：空串表示「未索取权限」，若返回 true，任何一次
// 漏传 scope 的调用都会变成超管。
func (r *AdminRole) HasPermission(code string) bool {
	if r == nil || code == "" {
		return false
	}
	for _, p := range r.Permissions {
		if p == code {
			return true
		}
	}
	return false
}

// Validate 校验角色行。
//
// 权限码数量上限与 platform/authz 的 maxScopes（128）对齐：权限码最终会被
// 塞进 JWT 的 scopes，而 authz 在签发时拒绝超过 128 个 scope。这里先拦，
// 是因为角色保存成功、登录时才失败会把运维引向完全错误的方向。
func (r *AdminRole) Validate() error {
	if r == nil {
		return errs.New(errs.CodePLTValidationFailed, "角色不能为 nil")
	}
	if r.ID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "角色 ID 不能为 0")
	}
	if strings.TrimSpace(r.Name) == "" {
		return errs.New(errs.CodePLTValidationFailed, "角色标识不能为空")
	}
	if utf8.RuneCountInString(r.Name) > maxRoleNameLen {
		return errs.Newf(errs.CodePLTValidationFailed, "角色标识超长（上限 %d）", maxRoleNameLen)
	}
	if utf8.RuneCountInString(r.Label) > maxRoleLabelLen {
		return errs.Newf(errs.CodePLTValidationFailed, "角色显示名超长（上限 %d）", maxRoleLabelLen)
	}
	if len(r.Permissions) > maxRolePermissions {
		return errs.Newf(errs.CodePLTValidationFailed,
			"权限码数量 %d 超过上限 %d（超过后 JWT 无法签发）", len(r.Permissions), maxRolePermissions)
	}
	seen := make(map[string]struct{}, len(r.Permissions))
	for _, code := range r.Permissions {
		// 超管通配 `*` 是合法取值（见 superAdminPermissionCode 与权限目录），
		// 但它不匹配 `group.action` 格式，必须在格式校验前单独放行。
		// ValidatePermissionCode 本身仍拒绝 `*`——它是格式校验，`*` 是特例，
		// 由调用方按业务放行，避免其它误用 `*` 的地方被悄悄接受。
		if code != superAdminPermissionCode {
			if err := ValidatePermissionCode(code); err != nil {
				return err
			}
		}
		if _, dup := seen[code]; dup {
			// 重复不静默去重：那会掩盖调用方的数据拼装缺陷，也会让「保存后
			// 权限数量变了」成为无法解释的灵异现象。
			return errs.Newf(errs.CodePLTValidationFailed, "权限码重复：%q", code)
		}
		seen[code] = struct{}{}
	}
	return nil
}

// ValidatePermissionCode 校验单个权限码。
func ValidatePermissionCode(code string) error {
	if code == "" {
		return errs.New(errs.CodePLTValidationFailed, "权限码不能为空")
	}
	if len(code) > maxPermissionCodeLen {
		return errs.Newf(errs.CodePLTValidationFailed, "权限码超长（上限 %d）：%q", maxPermissionCodeLen, code)
	}
	if !permissionCodeRe.MatchString(code) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"权限码格式非法：%q（要求 group.action，全小写）", code)
	}
	return nil
}

// MemberLevel 是会员等级。
type MemberLevel struct {
	ID        uint64
	Name      string
	Status    MemberLevelStatus
	Remark    *string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Validate 校验等级行。
func (l *MemberLevel) Validate() error {
	if l == nil {
		return errs.New(errs.CodePLTValidationFailed, "会员等级不能为 nil")
	}
	if l.ID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员等级 ID 不能为 0")
	}
	if strings.TrimSpace(l.Name) == "" {
		return errs.New(errs.CodePLTValidationFailed, "会员等级名称不能为空")
	}
	if !l.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "会员等级状态非法：%d", l.Status)
	}
	return nil
}

// Enabled 报告等级是否启用。
func (l *MemberLevel) Enabled() bool { return l != nil && l.Status == MemberLevelEnabled }

// GroupDiscount 是「会员等级 × 营销组」折扣。
//
// MarketingProductGroupID 指向 marketing 域，跨域只存 ID、不建 FK：
// 营销组被删后本行会变成孤儿，读路径必须容忍（调用方按 ID 匹配不到就是无折扣）。
type GroupDiscount struct {
	ID                      uint64
	MemberLevelID           uint64
	MarketingProductGroupID uint64
	Type                    DiscountType
	// RatioBp 是保留比例（万分比）；Type=1 时非 nil，Type=2 时必须为 nil
	RatioBp *int32
	// AmountCents 是固定减免（分）；Type=2 时非 nil，Type=1 时必须为 nil
	AmountCents *int64
}

// Validate 复刻迁移里的 CHECK 形状，供写路径在落库前自检。
//
// 为什么要在应用层再写一遍：CHECK 报错只给列名，而这里能说清「哪种折扣类型
// 该填哪一列」。两条路径都保留——DB 约束拦漏网写，应用层校验给人看。
func (d *GroupDiscount) Validate() error {
	if d == nil {
		return errs.New(errs.CodePLTValidationFailed, "折扣不能为 nil")
	}
	if d.MemberLevelID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "折扣缺少会员等级 ID")
	}
	if d.MarketingProductGroupID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "折扣缺少营销组 ID")
	}
	switch d.Type {
	case DiscountRetainRatio:
		if d.RatioBp == nil {
			return errs.New(errs.CodePLTValidationFailed, "保留比例折扣缺少 discount_ratio_bp")
		}
		if *d.RatioBp < 0 || *d.RatioBp > ratioScale {
			return errs.Newf(errs.CodePLTValidationFailed,
				"保留比例必须在 0..%d 之间（万分比）：%d", ratioScale, *d.RatioBp)
		}
		if d.AmountCents != nil {
			return errs.New(errs.CodePLTValidationFailed, "保留比例折扣不得同时填写固定减免金额")
		}
	case DiscountFixedAmount:
		if d.AmountCents == nil {
			return errs.New(errs.CodePLTValidationFailed, "固定减免折扣缺少 discount_amount_cents")
		}
		if *d.AmountCents < 0 {
			return errs.Newf(errs.CodePLTValidationFailed, "固定减免金额不能为负：%d 分", *d.AmountCents)
		}
		if d.RatioBp != nil {
			return errs.New(errs.CodePLTValidationFailed, "固定减免折扣不得同时填写保留比例")
		}
	default:
		return errs.Newf(errs.CodePLTValidationFailed, "折扣类型非法：%d", d.Type)
	}
	return nil
}

// Apply 计算折后价格（分）。
//
// 舍入规则固定为**四舍五入到分**（half up），全程整数：
//
//	折后 = (price * ratioBp + 5000) / 10000
//
// 不用 float：`0.9*1999` 这类算式在浮点下会得到 1799.0999999999999，
// 进账与对账就会差 1 分。整数加半再整除是确定性的，且与 PHP 侧
// `(int) round($price * $ratio / 10000)` 的期望一致。
func (d *GroupDiscount) Apply(priceCents int64) (int64, error) {
	if priceCents < 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "价格不能为负：%d 分", priceCents)
	}
	if err := d.Validate(); err != nil {
		return 0, err
	}
	return d.computePrice(priceCents)
}

// computePrice 是折后价的实际计算，**假定形状已由 Validate 校验过**。
//
// 拆出来的目的：让「形状校验」与「计价」各自可被独立驱动。校验通过后的
// 计价路径不该再重复一遍 nil 判断（重复的分支只会掩盖「哪一处才是真正的闸」），
// 但类型分发仍保留 default——见下方注释。
func (d *GroupDiscount) computePrice(priceCents int64) (int64, error) {
	switch d.Type {
	case DiscountRetainRatio:
		ratio := int64(*d.RatioBp)
		if ratio == 0 {
			return 0, nil
		}
		// 溢出闸：price*ratio + 5000 必须落在 int64 内。宁可拒绝，也不能让
		// 溢出后的负数价格进入订单（负价格会直接变成余额增加）。
		const half = int64(ratioScale) / 2
		if priceCents > (math.MaxInt64-half)/ratio {
			return 0, errs.Newf(errs.CodePLTValidationFailed,
				"价格 %d 分 × 比例 %d 超出可计算范围", priceCents, ratio)
		}
		return (priceCents*ratio + half) / int64(ratioScale), nil
	case DiscountFixedAmount:
		amount := *d.AmountCents
		if amount >= priceCents {
			// 减免额超过价格时按 0 收，不产生负价（负价 = 倒找钱）
			return 0, nil
		}
		return priceCents - amount, nil
	default:
		// 正常不可达（Validate 已拒绝未登记类型）。保留它并返回**内部错误**
		// 而不是静默返回 0：一旦将来有人放宽 Validate（例如为兼容新数据放行
		// 未知类型），这里会立刻以 500 暴露，而不是让「所有商品免费」上线。
		return 0, errs.Newf(errs.CodePLTInternal,
			"identity: 折扣类型 %d 通过校验后仍无法计价（Validate 与 computePrice 口径漂移）", d.Type)
	}
}

// LoginEnv 是登录请求的客户端环境，用于审计与管理端快照。
type LoginEnv struct {
	ClientIP        string
	Browser         string
	OperatingSystem string
}

// Validate 校验客户端环境字段长度（审计列宽都很小，超长会被 DB 拒绝）。
func (e LoginEnv) Validate() error {
	if len(e.ClientIP) > maxIPLen {
		return errs.Newf(errs.CodePLTValidationFailed, "客户端 IP 超长（上限 %d）", maxIPLen)
	}
	if utf8.RuneCountInString(e.Browser) > maxBrowserLen {
		return errs.Newf(errs.CodePLTValidationFailed, "浏览器标识超长（上限 %d）", maxBrowserLen)
	}
	if utf8.RuneCountInString(e.OperatingSystem) > maxOperatingSystemLen {
		return errs.Newf(errs.CodePLTValidationFailed, "操作系统标识超长（上限 %d）", maxOperatingSystemLen)
	}
	return nil
}

// AdminLoginLog 是一条管理员登录尝试审计。
//
// AdminUserID 为 nil 表示「未知账号尝试」。迁移刻意不建 FK：审计行不能被
// 管理员删除阻塞，删除管理员后审计仍须可读（快照列保存了当时的账号/昵称/角色）。
type AdminLoginLog struct {
	ID              uint64
	AdminUserID     *uint64
	Username        string
	Nickname        string
	RoleName        string
	Status          LoginStatus
	FailureReason   FailureReason
	ClientIP        string
	Browser         string
	OperatingSystem string
	LoggedAt        time.Time
}

// Validate 校验审计行。
func (l *AdminLoginLog) Validate() error {
	if l == nil {
		return errs.New(errs.CodePLTValidationFailed, "登录审计不能为 nil")
	}
	if strings.TrimSpace(l.Username) == "" {
		return errs.New(errs.CodePLTValidationFailed, "审计缺少登录账号快照")
	}
	if utf8.RuneCountInString(l.Username) > maxLoginSnapshotLen {
		return errs.Newf(errs.CodePLTValidationFailed, "审计账号快照超长（上限 %d）", maxLoginSnapshotLen)
	}
	if utf8.RuneCountInString(l.Nickname) > maxLoginSnapshotLen {
		return errs.Newf(errs.CodePLTValidationFailed, "审计昵称快照超长（上限 %d）", maxLoginSnapshotLen)
	}
	if utf8.RuneCountInString(l.RoleName) > maxLoginSnapshotLen {
		return errs.Newf(errs.CodePLTValidationFailed, "审计角色快照超长（上限 %d）", maxLoginSnapshotLen)
	}
	if !l.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "审计登录结果非法：%d", l.Status)
	}
	if !l.FailureReason.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "审计失败原因非法：%q", l.FailureReason)
	}
	switch l.Status {
	case LoginSuccess:
		if l.FailureReason != FailureNone {
			return errs.Newf(errs.CodePLTValidationFailed,
				"登录成功时不得记录失败原因：%q", l.FailureReason)
		}
	case LoginFailed:
		if l.FailureReason == FailureNone {
			return errs.New(errs.CodePLTValidationFailed, "登录失败时必须记录失败原因")
		}
	}
	if len(l.ClientIP) > maxIPLen {
		return errs.Newf(errs.CodePLTValidationFailed, "审计 IP 超长（上限 %d）", maxIPLen)
	}
	if utf8.RuneCountInString(l.Browser) > maxBrowserLen {
		return errs.Newf(errs.CodePLTValidationFailed, "审计浏览器标识超长（上限 %d）", maxBrowserLen)
	}
	if utf8.RuneCountInString(l.OperatingSystem) > maxOperatingSystemLen {
		return errs.Newf(errs.CodePLTValidationFailed, "审计操作系统标识超长（上限 %d）", maxOperatingSystemLen)
	}
	if l.LoggedAt.IsZero() {
		// 零值时间会被 MySQL 以严格模式拒绝，且让「按时间倒序」的审计查询失真
		return errs.New(errs.CodePLTValidationFailed, "审计缺少登录时刻")
	}
	return nil
}
