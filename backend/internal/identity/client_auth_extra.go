// client_auth_extra.go —— 会员认证**剩余端点**的领域层与 HTTP 适配层。
//
// # 覆盖范围（api/openapi.yaml 里 x-implemented: false 的 13 个 auth operation）
//
//	POST  /api/v1/client/auth/token/refresh                    clientRefreshToken
//	POST  /api/v1/client/auth/login/code                       clientLoginByCode
//	POST  /api/v1/client/auth/register                         clientRegister
//	POST  /api/v1/client/auth/password/reset                   clientResetPassword
//	PATCH /api/v1/client/auth/me/phone                         clientChangePhone
//	PATCH /api/v1/client/auth/me/email                         clientChangeEmail
//	GET   /api/v1/client/auth/me/notification_preferences      clientGetNotificationPreferences
//	PATCH /api/v1/client/auth/me/notification_preferences      clientUpdateNotificationPreferences
//	GET   /api/v1/client/auth/me/alipay_account                clientGetAlipayAccount
//	PATCH /api/v1/client/auth/me/alipay_account                clientUpdateAlipayAccount
//	POST  /api/v1/client/auth/codes/sms                        clientSendSmsCode
//	POST  /api/v1/client/auth/codes/email                      clientSendEmailCode
//	GET   /api/v1/client/auth/captcha/config                   clientGetCaptchaConfig
//
// # 为什么是独立 Handler，而不是往 identity.Handler 加方法
//
// 与 ticket.ExtraHandler / billing.AdminExtraHandler 同一先例：本批次允许改动的
// 文件只有本文件与 cmd/adapter/identity_auth_extra.go，`http.go` 只读。因此这里
// 提供 `AuthExtraHandler` + `MountPublicExtra` / `MountClientExtra`，由装配层在既有
// `MountPublic` / `MountClient` 之外**追加**一次挂载（路径不重叠，chi 不会冲突）。
//
// 身份解析与错误映射**全部复用** `Handler`（`clientUserID` / `issueToken` /
// `writeError`）：「claims 缺失一律 401、主体非法 403、绝不回退 0」的口径必须
// 全域一致，复制一份实现迟早漂移。
//
// # 四条安全红线（本文件是它们的执行点）
//
//  1. **验证码校验失败与「验证码不存在」返回同一错误**。三者（码值错 / 不存在 /
//     过期 / 已消费 / 尝试超限）在服务层一律归一为 `ErrVerificationCodeInvalid`，
//     传输层再重写成**同一条**固定 detail 的 422。任何分支给不同 detail，
//     都会让「这个号码最近有没有发过码」变成可探测信号。
//  2. **凭据永不出现在响应与日志里**。口令只以 `[]byte` 传给 `PasswordVerifier`；
//     验证码明文只在 `VerificationCodeVerifier.Verify` 的入参里出现一次，
//     错误与 cause 均不含明文；刷新令牌只进响应体，不进日志与错误文本。
//  3. **手机号 / 邮箱对外只回脱敏值**（`138****5678` / `ab***@example.com`）；
//     完整 PII 只在服务端内存里用于「与当前绑定值比较」。
//  4. **刷新令牌必须校验有效期且未撤销**。轮换顺序固定为「解析 → 查撤销（含主体
//     水位）→ 主体可用 → 作废旧 jti → 签发新令牌」，任一步失败对外都是同一条 401。
//
// # 发码为什么是「接口 + 显式拒绝」
//
// 发短信/邮件需要上游投递驱动，本仓库没有可用实现（`sms` 与 `notification` 域
// 只有数据面与计费面）。两个端点照样挂载并做**完整入参校验**，随后返回明确的
// 「未接入」422 —— 而不是伪造 202：伪造成功会让用户拿着不存在的验证码反复重试，
// 故障现场远离真正原因（与 ticket 上传端点同一裁决）。
//
// # 刷新令牌的实现选择
//
// `platform/authz` 的编解码器只接受 typ ∈ {admin, client}，不能签发 refresh 类型；
// 本文件因此自带一个**域名分离**的紧凑令牌编解码器（[HMACRefreshTokenCodec]）：
// HMAC 密钥由 JWT secret 派生（`sha256(secret || "\x00identity-refresh-v1")`），
// 载荷 typ 固定为 `refresh`。三个后果都是刻意的：
//
//   - access token 无法当 refresh 用（密钥不同 + typ 不同）；
//   - refresh token 无法当 access 用（authz 拒绝未知 typ，且密钥不同）；
//   - 吊销复用 authz 的既有列表（主体水位 + jti），不需要新存储。
//
// 已知限制：轮换的「查撤销」与「作废旧 jti」是两次存储往返，极端并发下同一
// 刷新令牌可能换出两组新令牌。原子化需要存储侧的消费语义（Redis SETNX），
// 见文件末尾 TODO REFRESH-ATOMIC。
package identity

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/contract"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// 请求体上限（字段都是短文本；更大的体积只可能是攻击流量）。
const (
	// authCodeBodyLimit 覆盖「目标账号 + 渠道 + 验证码 + 可选口令」。
	authCodeBodyLimit = 8 << 10
	// authShortBodyLimit 覆盖通知偏好 / 支付宝账号这类小对象。
	authShortBodyLimit = 8 << 10
	// maxRefreshTokenLen 是刷新令牌的入参长度上限（在任何解码之前检查）。
	//
	// 刷新是**公开端点**：不设上限时攻击者可用接近 MaxHeaderBytes 的 body
	// 迫使每次请求分配数 MB 做 base64 解码 + JSON 展开，零成本放大。
	maxRefreshTokenLen = 4096
)

// 验证码用途（与 openapi `clientSendSmsCode.purpose` / `clientSendEmailCode.purpose`
// 枚举逐字一致）。用途参与挑战行的匹配，写错一个字就等于永远校验不通过。
const (
	PurposeLogin         = "login"
	PurposeRegister      = "register"
	PurposeResetPassword = "reset_password"
	PurposeBindPhone     = "bind_phone"
	PurposeBindEmail     = "bind_email"
)

// 验证码渠道（openapi `channel` 枚举）。
const (
	ChannelSMS   = "sms"
	ChannelEmail = "email"
)

// 对外固定文案。
const (
	// detailRefreshRejected 是刷新失败的唯一说明（不区分令牌不存在 / 已撤销 /
	// 已过期 / 用户已删除）：任何差异都会变成令牌状态探测接口。
	detailRefreshRejected = "刷新令牌无效或已失效"
	// detailCodeRejected 是验证码校验失败的唯一说明（防枚举红线）。
	detailCodeRejected = "验证码错误或已过期"
	// detailCredentialRejected 是「当前口令错误」的说明。
	detailCredentialRejected = "口令错误"
	// detailCodeSenderUnwired 是发码能力缺失的说明（显式拒绝，不伪造成功）。
	detailCodeSenderUnwired = "验证码发送尚未接入：本版本没有短信/邮件投递驱动，发码通道未开放"
)

// 安全审计动作标识（`domain.verb` 形式，与 platform/audit 的 Action 约定一致）。
const (
	ActionSecurityPhoneUpdate   = "security.phone.update"
	ActionSecurityEmailUpdate   = "security.email.update"
	ActionSecurityPasswordReset = "security.password.reset"
	ActionSecurityAlipayUpdate  = "security.alipay.update"
	ActionSecurityCodeLogin     = "security.login.code"
	ActionSecurityRegister      = "security.register"
)

// 通知偏好的事件键（**闭集**，与 identity_users 的 7 个开关一一对应）。
//
// 对外用短名而不是列名：契约里 key 是「消息场景」，不是数据库列名。
// 未知 key 一律 422（而不是静默丢弃）：静默丢弃会让「我关掉了营销通知」
// 变成一条永远不生效也永远报错不了的操作。
const (
	ToggleLoginEmail     = "login_email"
	ToggleLogin          = "login"
	ToggleLoginLocation  = "login_location"
	TogglePasswordChange = "password_change"
	TogglePhoneChange    = "phone_change"
	ToggleEmailChange    = "email_change"
	ToggleMarketing      = "marketing"
)

// notificationToggleColumns 是「事件键 → 列名」的唯一定义处。
//
// 顺序即 SQL 列顺序：GetClientNotificationPreferences /
// UpdateClientNotificationPreferences 的 SELECT / SET 顺序必须与它一致。
var notificationToggleColumns = []struct {
	key string
	col string
}{
	{ToggleLoginEmail, "login_email_alert"},
	{ToggleLogin, "login_notify"},
	{ToggleLoginLocation, "login_location_alert"},
	{TogglePasswordChange, "password_change_alert"},
	{TogglePhoneChange, "phone_change_alert"},
	{ToggleEmailChange, "email_change_alert"},
	{ToggleMarketing, "marketing_alert"},
}

// ─────────────────────────────────────────────────────────────────────────
// 领域错误（哨兵）
// ─────────────────────────────────────────────────────────────────────────

var (
	// ErrVerificationCodeInvalid 是验证码校验的**唯一**失败错误。
	//
	// 覆盖：不存在 / 已过期 / 已消费 / 尝试次数超限 / 码值不匹配。
	// 合并成一个是硬要求（防枚举）：分开回显等于给出「这个号码最近发过码」
	// 与「码对不对」两个探测维度。
	ErrVerificationCodeInvalid = errors.New("identity: 验证码无效")

	// ErrAccountTaken 登录账号已被占用（uk_account 1062）。
	ErrAccountTaken = errors.New("identity: 登录账号已被占用")
	// ErrPhoneTaken 手机号已被其他账号绑定（无 DB 唯一索引，应用层判重）。
	ErrPhoneTaken = errors.New("identity: 手机号已被其他账号绑定")
	// ErrEmailTaken 邮箱已被其他账号绑定（同上）。
	ErrEmailTaken = errors.New("identity: 邮箱已被其他账号绑定")

	// ErrRefreshTokenInvalid 是刷新令牌的**唯一**失败错误
	// （含解析失败 / 过期 / 已撤销 / 主体不存在）。
	ErrRefreshTokenInvalid = errors.New("identity: 刷新令牌无效")

	// ErrInviteCodeNotFound 邀请码不存在（注册时给 422，而不是静默忽略）。
	ErrInviteCodeNotFound = errors.New("identity: 邀请码不存在")

	// ErrAuthCapabilityUnwired 表示某项外部能力（短信/邮件投递）尚未接入。
	// 传输层据此返回明确的 422，而不是伪造成功。
	ErrAuthCapabilityUnwired = errors.New("identity: 该能力尚未接入")
)

// ─────────────────────────────────────────────────────────────────────────
// 领域模型
// ─────────────────────────────────────────────────────────────────────────

// NotificationChannels 是对外契约里的渠道总开关。
//
// **本系统没有按渠道的存储列**，三个值由既有列派生（见
// [DeriveNotificationChannels]）：
//
//	InApp 恒为 true：站内消息中心没有用户级开关
//	Email      ← login_email_alert（唯一的邮件渠道开关）
//	SMS   恒为 true：验证码与安全类短信不受偏好控制（关掉就无法登录/改密）
//
// PATCH 时把 InApp / SMS 改成 false 会被**明确拒绝**（422），而不是假装写成功——
// 「保存成功但刷新后又变回去」是最难排查的一类缺陷。
type NotificationChannels struct {
	InApp bool
	Email bool
	SMS   bool
}

// DeriveNotificationChannels 由既有列派生渠道视图。
func DeriveNotificationChannels(loginEmailAlert bool) NotificationChannels {
	return NotificationChannels{InApp: true, Email: loginEmailAlert, SMS: true}
}

// NotificationPreferences 是会员通知偏好。
//
// EventToggles 的 key 必须是 notificationToggleColumns 里的闭集，且**总是完整**：
// 读取时返回全部 7 项，写入时调用方先把「只改一项」合并成完整快照。
type NotificationPreferences struct {
	Channels     NotificationChannels
	EventToggles map[string]bool
}

// Clone 深拷贝（map 是引用类型，DTO 映射与写回都会改它）。
func (p NotificationPreferences) Clone() NotificationPreferences {
	out := p
	out.EventToggles = make(map[string]bool, len(p.EventToggles))
	for k, v := range p.EventToggles {
		out.EventToggles[k] = v
	}
	return out
}

// AlipayAccount 是支付宝收款账号的**内部**视图（含明文，禁止透出）。
type AlipayAccount struct {
	// Account 明文账号；nil 或空串表示未绑定。
	Account *string
	// RealName 收款人姓名明文；空串表示未填写。
	RealName string
	// UpdatedAt 是最近一次资料更新时间（契约里 updated_at 的来源）。
	UpdatedAt *time.Time
}

// Bound 报告是否已填写收款账号。
//
// 契约的 `verified` 字段映射到这里。旧系统 `hasBoundAlipayAccount()` 要求
// 账号与姓名都非空——那是因为旧更新接口同时收 `real_name`。**新契约的
// `AlipayAccount` 没有明文姓名字段**（只有一个只读的 `real_name_masked`），
// 若仍要求姓名非空，用户通过本端点填完账号后 `verified` 会永远是 false，
// 前端只能显示「未绑定」——这比放宽口径更误导。
//
// 因此这里只判账号非空，并在 TODO ALIPAY-REAL-NAME 里登记剩余缺口：
// 真正打款还依赖 `identity_users.alipay_real_name`（提现链路读它），
// 该列当前无法经会员端写入。
func (a *AlipayAccount) Bound() bool {
	if a == nil || a.Account == nil {
		return false
	}
	return strings.TrimSpace(*a.Account) != ""
}

// AlipayAccountView 是**脱敏**的对外视图。
type AlipayAccountView struct {
	AccountMasked  string
	RealNameMasked string
	Verified       bool
	UpdatedAt      *time.Time
}

// NewAlipayAccountView 映射为脱敏视图。
//
// Verified 取 Bound()：契约没有「是否绑定」字段，Verified 是最接近的语义
// （旧系统的 is_bound）。改字段名会破坏前端解析，因此保留契约形状。
func NewAlipayAccountView(a *AlipayAccount) AlipayAccountView {
	if a == nil {
		return AlipayAccountView{}
	}
	raw := ""
	if a.Account != nil {
		raw = strings.TrimSpace(*a.Account)
	}
	return AlipayAccountView{
		AccountMasked:  MaskAccount(raw),
		RealNameMasked: MaskRealName(a.RealName),
		Verified:       a.Bound(),
		UpdatedAt:      a.UpdatedAt,
	}
}

// CreateClientUserInput 是注册建号的领域入参。
//
// **不含 UserID**：新用户 ID 由 DB 自增生成。Email / Phone 为 nil 表示该渠道
// 未绑定（sms 注册只有手机号，email 注册只有邮箱）。
type CreateClientUserInput struct {
	Account      string
	PasswordHash string
	PasswordAlgo PasswordAlgo
	Email        *string
	Phone        *string
	// PhoneMasked 与 Phone 同时给出：列表接口只读脱敏列。
	PhoneMasked  *string
	CustomerType CustomerType
	// ReferrerUserID 由邀请码解析；nil 表示无推荐关系。
	ReferrerUserID *uint64
	// ReferredAt 仅在 ReferrerUserID 非 nil 时写入。
	ReferredAt *time.Time
	CreatedAt  time.Time
}

// RegisterInput 是注册的领域入参。
type RegisterInput struct {
	Account      string
	Password     string
	Channel      string
	Code         string
	CustomerType CustomerType
	InviteCode   string
}

// Validate 校验注册入参（不含任何 DB 查询）。
func (in *RegisterInput) Validate() error {
	if in == nil {
		return errs.New(errs.CodePLTValidationFailed, "注册入参不能为 nil")
	}
	if err := validateAuthTarget(in.Account); err != nil {
		return err
	}
	if err := validateAuthChannel(in.Channel); err != nil {
		return err
	}
	// account 必须符合渠道形态：否则「往手机号发码、用邮箱注册」这类组合
	// 会写出一个「手机号列与 account 不一致」的账号，登录与找回全部错位。
	switch in.Channel {
	case ChannelSMS:
		if err := validatePhoneNumber(strings.TrimSpace(in.Account)); err != nil {
			return invalidField("account", "短信注册的账号必须是手机号")
		}
	case ChannelEmail:
		if err := validateEmailAddress(strings.TrimSpace(in.Account)); err != nil {
			return invalidField("account", "邮件注册的账号必须是邮箱")
		}
	}
	if err := ValidateNewPassword(in.Password); err != nil {
		// 补上字段定位：ValidateNewPassword 只给 detail（改密端点靠 DTO 字段名
		// 定位），注册请求体里同一段文案必须明确指向 password 字段。
		if e := errs.As(err); e != nil && len(e.Fields) == 0 {
			return errs.New(e.Code, e.Detail).WithFields(
				errs.FieldError{Field: "password", Message: e.Detail}).WithCause(e)
		}
		return err
	}
	if err := validateCodeShape(in.Code); err != nil {
		return err
	}
	if !in.CustomerType.Valid() || in.CustomerType == CustomerChannel {
		return invalidField("customer_type", "只支持 personal / enterprise")
	}
	if utf8.RuneCountInString(strings.TrimSpace(in.InviteCode)) > maxAccountLen {
		return invalidField("invite_code", "长度超出上限")
	}
	return nil
}

// RefreshToken 是一次签发的刷新令牌。
//
// Value 是下发给客户端的凭证，**禁止写入日志**。
type RefreshToken struct {
	Value     string
	Subject   string
	JTI       string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// CaptchaConfig 是人机验证的公开配置（openapi `CaptchaConfig`）。
type CaptchaConfig struct {
	Enabled  bool
	Provider string
	SiteKey  string
	Scenes   []string
}

// AuthSecurityEvent 是一条安全审计事件（不含 PII 与凭据）。
//
// Detail 由调用方组装，**禁止**写入手机号 / 邮箱 / 口令 / 验证码 / 令牌。
type AuthSecurityEvent struct {
	Action   string
	UserID   uint64
	ClientIP string
	Browser  string
	Detail   string
	At       time.Time
}

// ─────────────────────────────────────────────────────────────────────────
// 消费方接口（装配层注入）
// ─────────────────────────────────────────────────────────────────────────

// NotificationPreferenceStore 是通知偏好的读写能力。
type NotificationPreferenceStore interface {
	// GetPreferences 读某会员的偏好；会员不存在返回 ErrUserNotFound。
	GetPreferences(ctx context.Context, userID uint64) (*NotificationPreferences, error)
	// UpdatePreferences 全量写 7 个开关（调用方先合并成完整快照）。
	UpdatePreferences(ctx context.Context, userID uint64, p NotificationPreferences, at time.Time) error
}

// AlipayAccountStore 是支付宝收款账号的读写能力。
type AlipayAccountStore interface {
	GetAlipayAccount(ctx context.Context, userID uint64) (*AlipayAccount, error)
	// UpdateAlipayAccount 只改账号列；姓名不随本端点修改（见 SQL 注释：
	// 请求体里只有脱敏姓名，把 `张*` 写回姓名等于数据损坏）。
	UpdateAlipayAccount(ctx context.Context, userID uint64, account string, at time.Time) error
}

// UserByIDReader 是「按 ID 读取会员」的最小能力（*UserService 满足）。
//
// 单独定义而不是直接用 *UserService：换绑用例只需要「读一行会员」，
// 让它依赖完整服务会把登录/禁用/改密的能力一并拖进依赖图。
type UserByIDReader interface {
	Get(ctx context.Context, id uint64) (*User, error)
}

// ClientAccountStore 是「按 PII 定位会员 + 账号变更 + 建号 + 无口令改密」的持久化能力。
//
// 与 UserRepository 分开：后者是**登录可用性**契约（口令 CAS / 状态 / 最近登录），
// 本接口是**账号自助维护**契约（按手机号/邮箱定位、改绑、注册、重置）。
// 两者都落到 identity_users，但消费场景不同，合并会让任一方的扩展都要求改另一侧。
type ClientAccountStore interface {
	// FindUserByPhone / FindUserByEmail 返回完整会员（含口令哈希，改绑要校验）。
	// 不存在返回 ErrUserNotFound（软删同形）。
	FindUserByPhone(ctx context.Context, phone string) (*User, error)
	FindUserByEmail(ctx context.Context, email string) (*User, error)

	// CountUsersByPhone / CountUsersByEmail 统计占用数；excludeUserID 为 0 时不排除。
	CountUsersByPhone(ctx context.Context, phone string, excludeUserID uint64) (int64, error)
	CountUsersByEmail(ctx context.Context, email string, excludeUserID uint64) (int64, error)

	// LockUser 在**当前事务**内对会员行加锁；不存在返回 ErrUserNotFound。
	// 调用方必须保证随后的判重与 UPDATE 在同一事务里提交。
	LockUser(ctx context.Context, userID uint64) error

	// UpdatePhone / UpdateEmail 写新值；phone_masked 由调用方按同一口径算好传入。
	UpdatePhone(ctx context.Context, userID uint64, phone, masked string, at time.Time) error
	UpdateEmail(ctx context.Context, userID uint64, email string, at time.Time) error

	// InsertUser 建号，返回自增 ID；account 冲突返回 ErrAccountTaken。
	InsertUser(ctx context.Context, in CreateClientUserInput) (uint64, error)

	// ReferrerByCode 按邀请码反查推荐人；不存在返回 ErrInviteCodeNotFound。
	ReferrerByCode(ctx context.Context, code string) (uint64, error)

	// UpdatePasswordCAS 以旧哈希为条件写新哈希，返回受影响行数（0 = 并发改密）。
	UpdatePasswordCAS(ctx context.Context, userID uint64, oldHash, newHash string,
		algo PasswordAlgo, at time.Time) (int64, error)

	// TouchLogin 写最近登录信息（展示性字段，失败可忽略）。
	TouchLogin(ctx context.Context, userID uint64, clientIP string, at time.Time) error

	// InTx 在同一事务内执行 fn；改绑/注册的「判重 + 写」必须走它，
	// 否则行锁在语句结束时即释放，两个并发请求能同时通过判重。
	InTx(ctx context.Context, fn func(context.Context) error) error
}

// VerificationCodeVerifier 是验证码校验能力（HMAC 摘要 + 一次性消费）。
//
// 实现方要求（任何一条不满足都是漏洞）：
//   - 失败一律返回**包装了 ErrVerificationCodeInvalid** 的错误；
//     不得在错误文本里带明文码值或目标账号；
//   - 成功即消费（一次性）；失败重试超过上限后该挑战失效；
//   - 比对必须是常量时间；目标账号只以 HMAC 摘要参与查询（明文不落库）；
//   - 不接受「purpose 与渠道不匹配」的校验（sms 码不能用于 email 用途）。
type VerificationCodeVerifier interface {
	Verify(ctx context.Context, purpose, channel, target, code string, at time.Time) error
}

// VerificationCodeSender 是验证码的发送能力（短信 / 邮件投递）。
//
// **本仓库没有实现**：`sms` 与 `notification` 域只有数据面与计费面，没有投递
// 驱动。接口保留是为了让装配层「有就接」，未注入时端点显式返回「未接入」。
type VerificationCodeSender interface {
	SendCode(ctx context.Context, channel, target, purpose string) error
}

// RefreshTokenCodec 是刷新令牌的签发与解析能力。
//
// 实现方要求：
//   - 只接受 typ=refresh 的载荷（access token 必须被拒绝）；
//   - 算法固定、密钥不得硬编码；
//   - 解析失败的错误**不得回显令牌原文**，也不得对外区分「签名错 / 过期 /
//     结构错」—— 这些区分只允许出现在 cause 里。
type RefreshTokenCodec interface {
	IssueRefreshToken(ctx context.Context, subject string, at time.Time) (*RefreshToken, error)
	ParseRefreshToken(ctx context.Context, raw string, at time.Time) (*RefreshToken, error)
}

// RefreshRevocationChecker 是刷新令牌的撤销查询能力。
//
// 实现应复用 platform/authz 的吊销列表：把 Type 固定为 client，并把
// (jti, subject, issuedAt) 转成 authz.TokenRef。主体级水位因此对刷新令牌
// 同样生效——改密/禁用后旧 refresh token 立即失效。
type RefreshRevocationChecker interface {
	RevokedRefresh(ctx context.Context, jti, subject string, issuedAt time.Time) (bool, error)
}

// RefreshRevoker 是刷新令牌的单令牌吊销能力（轮换时作废旧令牌）。
type RefreshRevoker interface {
	// RevokeRefresh 按 jti 作废一把刷新令牌。
	//
	// 返回 `first` 表示本次是否**首次**作废该 jti。轮换用它实现原子消费：
	// 两个并发请求持同一把 refresh token 时，只有一个能拿到 `first=true`，
	// 另一个必须被拒绝——否则同一把令牌能换出两组凭据，重放检测失效，
	// 而且这个并发是攻击者可以主动制造的，不需要碰巧。
	RevokeRefresh(ctx context.Context, jti, subject string, expiresAt time.Time) (first bool, err error)
}

// AuthSecurityAuditor 是安全审计的写入能力。
//
// 装配层用 platform/audit 适配。**可为 nil**：未接线时安全操作仍会执行，
// 但会以 WARN 记一条「审计未接入」——这是显式降级，不是静默吞掉。
type AuthSecurityAuditor interface {
	RecordAuthSecurity(ctx context.Context, e *AuthSecurityEvent) error
}

// CaptchaConfigProvider 提供人机验证配置。
//
// **可为 nil**：本仓库没有 captcha 插件表，未注入时端点返回「禁用」
// （enabled=false, provider=none），这是契约允许的合法值。
type CaptchaConfigProvider interface {
	CaptchaConfig(ctx context.Context) (*CaptchaConfig, error)
}

// ─────────────────────────────────────────────────────────────────────────
// 服务：刷新令牌轮换
// ─────────────────────────────────────────────────────────────────────────

// RefreshTokenService 是刷新令牌的轮换用例。
//
// 无内部可变状态，可并发共享。
type RefreshTokenService struct {
	codec   RefreshTokenCodec
	checker RefreshRevocationChecker
	revoker RefreshRevoker
	users   UserByIDReader
	clock   func() time.Time
}

// NewRefreshTokenService 构造刷新服务。
//
// fail-closed：四个依赖缺任一都拒绝构造。缺 checker 会让「已撤销的令牌仍能换
// 新令牌」，缺 revoker 会让轮换后的旧令牌可无限重放——两者都不是可降级项。
func NewRefreshTokenService(codec RefreshTokenCodec, checker RefreshRevocationChecker,
	revoker RefreshRevoker, users UserByIDReader) (*RefreshTokenService, error) {
	switch {
	case codec == nil:
		return nil, errs.New(errs.CodePLTInternal, "identity: RefreshTokenCodec 不能为 nil")
	case checker == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: RefreshRevocationChecker 不能为 nil（否则已撤销的刷新令牌仍可用）")
	case revoker == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: RefreshRevoker 不能为 nil（否则轮换后的旧令牌可重放）")
	case users == nil:
		return nil, errs.New(errs.CodePLTInternal, "identity: 刷新服务需要按 ID 读取会员的能力")
	}
	return &RefreshTokenService{
		codec: codec, checker: checker, revoker: revoker, users: users, clock: time.Now,
	}, nil
}

// RefreshRotation 是一次成功轮换的输出。
type RefreshRotation struct {
	// User 是令牌主体对应的会员（状态已校验为正常）。
	User *User
	// Token 是新签发的刷新令牌。
	Token *RefreshToken
}

// Rotate 校验旧刷新令牌并轮换出新令牌。
//
// 顺序（不可调换）：
//
//	解析签名与声明 → 查撤销（含主体水位）→ 主体存在且状态正常 → 作废旧 jti
//
// 任何一步失败对外都是同一条 401（`IDN_UNAUTHENTICATED` + 固定 detail）：
// 区分「令牌过期」与「令牌已撤销」等于告诉攻击者手里这把是不是真的。
func (s *RefreshTokenService) Rotate(ctx context.Context, raw string) (*RefreshRotation, error) {
	if s == nil || s.codec == nil || s.checker == nil || s.revoker == nil || s.users == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: RefreshTokenService 未初始化（必须用 NewRefreshTokenService 构造）")
	}
	now := s.clock()
	token, err := s.codec.ParseRefreshToken(ctx, raw, now)
	if err != nil {
		// 解析失败的具体原因只进 cause（不含令牌原文）。
		return nil, errs.New(errs.CodeIDNUnauthenticated, detailRefreshRejected).WithCause(err)
	}

	revoked, rerr := s.checker.RevokedRefresh(ctx, token.JTI, token.Subject, token.IssuedAt)
	if rerr != nil {
		// 吊销列表不可用 → fail-closed（与 authz.Verify 同口径）。
		return nil, errs.New(errs.CodePLTInternal, "刷新令牌校验失败，请重试").WithCause(rerr)
	}
	if revoked {
		return nil, errs.New(errs.CodeIDNUnauthenticated, detailRefreshRejected)
	}

	userID, perr := parseRefreshSubject(token.Subject)
	if perr != nil {
		return nil, errs.New(errs.CodeIDNUnauthenticated, detailRefreshRejected).WithCause(perr)
	}
	user, uerr := s.users.Get(ctx, userID)
	if uerr != nil {
		if errors.Is(uerr, ErrUserNotFound) {
			return nil, errs.New(errs.CodeIDNUnauthenticated, detailRefreshRejected).WithCause(uerr)
		}
		return nil, uerr
	}
	// 禁用账号不再换发令牌（即便水位尚未覆盖到这把刷新令牌的签发时刻）。
	if lerr := user.LoginAllowed(); lerr != nil {
		return nil, lerr
	}

	// 先作废旧 jti，再签发新令牌：反过来会让「作废失败」留下两把可用令牌。
	//
	// **必须检查 first**（第 1 道审查 B-3）：`Revoke` 用 SETNX 语义，
	// 第二次作废同一 jti 会静默成功（条目已存在）。若不检查，两个并发请求
	// 都会以为作废成功并各自签发新令牌——同一把 refresh 换出两组凭据，
	// 重放检测归零。这个并发攻击者可以主动制造，不是「极端情况」。
	first, err := s.revoker.RevokeRefresh(ctx, token.JTI, token.Subject, token.ExpiresAt)
	if err != nil {
		return nil, errs.New(errs.CodePLTInternal, "刷新令牌轮换失败，请重试").WithCause(err)
	}
	if !first {
		// 已被别人消费：按「令牌无效」处理，与其它刷新失败同响应。
		return nil, errs.New(errs.CodeIDNUnauthenticated, detailRefreshRejected)
	}
	next, err := s.codec.IssueRefreshToken(ctx, token.Subject, now)
	if err != nil {
		return nil, errs.New(errs.CodePLTInternal, "签发刷新令牌失败").WithCause(err)
	}
	return &RefreshRotation{User: user, Token: next}, nil
}

// ─────────────────────────────────────────────────────────────────────────
// 刷新令牌编解码（域名分离的 HS256 紧凑令牌）
// ─────────────────────────────────────────────────────────────────────────

// 刷新令牌的固定参数（与 platform/authz 的 access token 对齐但不共享）。
const (
	refreshAlg      = "HS256"
	refreshHeader   = "JWT"
	refreshTyp      = "refresh"
	refreshKeyLabel = "identity-refresh-v1"
	// minRefreshSecretLen 与 authz 的 minSecretLen 一致：32 字节。
	minRefreshSecretLen = 32
	// minRefreshTokenTTL / maxRefreshTokenTTL 是有效期的合理区间。
	minRefreshTokenTTL = time.Hour
	maxRefreshTokenTTL = 90 * 24 * time.Hour
)

// HMACRefreshTokenCodec 是本仓库的刷新令牌编解码器。
//
// 无内部可变状态，可并发共享；零值不可用，必须用 [NewHMACRefreshTokenCodec]。
type HMACRefreshTokenCodec struct {
	key    []byte
	issuer string
	ttl    time.Duration
	clock  func() time.Time
}

// NewHMACRefreshTokenCodec 构造编解码器。
//
// key 由调用方传入 JWT secret；本构造器**自行派生**刷新专用密钥
// （`HMAC-SHA256(secret, label)`），因此 access token 与 refresh token 的
// 签名密钥不同：任何一侧的 typ 检查被绕过时仍有第二道防线。
//
// nil clock 视为配置错误（不静默回退：那会让「本想注入固定时钟却传了 nil」
// 的测试在生产语义下悄悄通过）。
func NewHMACRefreshTokenCodec(secret, issuer string, ttl time.Duration,
	clock func() time.Time) (*HMACRefreshTokenCodec, error) {
	if len(secret) < minRefreshSecretLen {
		return nil, fmt.Errorf("identity: 刷新令牌密钥至少 %d 字节（当前 %d）",
			minRefreshSecretLen, len(secret))
	}
	if strings.TrimSpace(issuer) == "" {
		return nil, errors.New("identity: 刷新令牌 issuer 不能为空")
	}
	if ttl < minRefreshTokenTTL || ttl > maxRefreshTokenTTL {
		return nil, fmt.Errorf("identity: 刷新令牌有效期 %v 超出 %v..%v 区间",
			ttl, minRefreshTokenTTL, maxRefreshTokenTTL)
	}
	if clock == nil {
		return nil, errors.New("identity: 刷新令牌时钟不能为 nil")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	if _, err := mac.Write([]byte{0}); err != nil {
		return nil, fmt.Errorf("identity: 派生刷新令牌密钥失败: %w", err)
	}
	if _, err := mac.Write([]byte(refreshKeyLabel)); err != nil {
		return nil, fmt.Errorf("identity: 派生刷新令牌密钥失败: %w", err)
	}
	return &HMACRefreshTokenCodec{
		key: mac.Sum(nil), issuer: issuer, ttl: ttl, clock: clock,
	}, nil
}

// refreshClaims 是刷新令牌载荷。
//
// 字段名与 authz.Claims 有意区分（typ 固定 refresh，且没有 scopes）：
// 两个载荷结构互换会被 typ 检查拦住，而字段差异让「误用」在日志里一眼可见。
type refreshClaims struct {
	Subject   string `json:"sub"`
	Type      string `json:"typ"`
	ID        string `json:"jti"`
	Issuer    string `json:"iss"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
}

// refreshHeaderJSON 是固定头部（字段顺序固定，保证签名字节可复现）。
type refreshHeaderJSON struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

// IssueRefreshToken 签发刷新令牌。
func (c *HMACRefreshTokenCodec) IssueRefreshToken(_ context.Context, subject string,
	at time.Time) (*RefreshToken, error) {
	if c == nil || len(c.key) == 0 || c.clock == nil {
		return nil, errors.New("identity: HMACRefreshTokenCodec 未初始化（必须用 NewHMACRefreshTokenCodec 构造）")
	}
	if subject == "" || len(subject) > maxAccountLen {
		return nil, errors.New("identity: 刷新令牌的 subject 非法")
	}
	now := at
	if now.IsZero() {
		now = c.clock()
	}
	jti, err := newRefreshJTI()
	if err != nil {
		return nil, err
	}
	claims := refreshClaims{
		Subject: subject, Type: refreshTyp, ID: jti, Issuer: c.issuer,
		IssuedAt: now.Unix(), ExpiresAt: now.Add(c.ttl).Unix(),
	}
	hb, err := json.Marshal(refreshHeaderJSON{Alg: refreshAlg, Typ: refreshHeader})
	if err != nil {
		return nil, fmt.Errorf("identity: 序列化刷新令牌头部失败: %w", err)
	}
	pb, err := json.Marshal(claims)
	if err != nil {
		return nil, fmt.Errorf("identity: 序列化刷新令牌载荷失败: %w", err)
	}
	signingInput := b64(hb) + "." + b64(pb)
	return &RefreshToken{
		Value:     signingInput + "." + b64(c.sign(signingInput)),
		Subject:   subject,
		JTI:       jti,
		IssuedAt:  now,
		ExpiresAt: time.Unix(claims.ExpiresAt, 0).UTC(),
	}, nil
}

// ParseRefreshToken 校验并解析刷新令牌。
//
// 所有失败都返回包装了 [ErrRefreshTokenInvalid] 的错误；具体原因只进错误文本的
// 内部细节（不含令牌原文），由上层统一映射为 401。
func (c *HMACRefreshTokenCodec) ParseRefreshToken(_ context.Context, raw string,
	at time.Time) (*RefreshToken, error) {
	if c == nil || len(c.key) == 0 || c.clock == nil {
		return nil, errors.New("identity: HMACRefreshTokenCodec 未初始化（必须用 NewHMACRefreshTokenCodec 构造）")
	}
	if len(raw) == 0 || len(raw) > maxRefreshTokenLen {
		// 不回显长度以外的一切（长度本身不是秘密，但原文绝不能进错误）。
		return nil, fmt.Errorf("%w: 令牌长度非法", ErrRefreshTokenInvalid)
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: 令牌段数不是 3", ErrRefreshTokenInvalid)
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("%w: 头部不是合法 base64url", ErrRefreshTokenInvalid)
	}
	var h refreshHeaderJSON
	if err := json.Unmarshal(headerRaw, &h); err != nil {
		return nil, fmt.Errorf("%w: 头部不是合法 JSON", ErrRefreshTokenInvalid)
	}
	// 算法由服务端固定：none / RS* / HS512 一律拒绝（防算法混淆）。
	if h.Alg != refreshAlg || h.Typ != refreshHeader {
		return nil, fmt.Errorf("%w: 不接受的头部", ErrRefreshTokenInvalid)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("%w: 签名不是合法 base64url", ErrRefreshTokenInvalid)
	}
	if !hmac.Equal(sig, c.sign(parts[0]+"."+parts[1])) {
		return nil, fmt.Errorf("%w: 签名不匹配", ErrRefreshTokenInvalid)
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: 载荷不是合法 base64url", ErrRefreshTokenInvalid)
	}
	if len(payloadRaw) > 4096 {
		return nil, fmt.Errorf("%w: 载荷超长", ErrRefreshTokenInvalid)
	}
	var claims refreshClaims
	if err := json.Unmarshal(payloadRaw, &claims); err != nil {
		return nil, fmt.Errorf("%w: 载荷不是合法 JSON", ErrRefreshTokenInvalid)
	}
	now := at
	if now.IsZero() {
		now = c.clock()
	}
	if err := c.validateClaims(&claims, now); err != nil {
		return nil, err
	}
	return &RefreshToken{
		Value:     raw,
		Subject:   claims.Subject,
		JTI:       claims.ID,
		IssuedAt:  time.Unix(claims.IssuedAt, 0).UTC(),
		ExpiresAt: time.Unix(claims.ExpiresAt, 0).UTC(),
	}, nil
}

// validateClaims 校验载荷语义。
func (c *HMACRefreshTokenCodec) validateClaims(cl *refreshClaims, now time.Time) error {
	if cl.Subject == "" || len(cl.Subject) > maxAccountLen {
		return fmt.Errorf("%w: subject 非法", ErrRefreshTokenInvalid)
	}
	// **必须是 refresh**：这一条是 access / refresh 不可互换的核心。
	if cl.Type != refreshTyp {
		return fmt.Errorf("%w: typ 不是 refresh", ErrRefreshTokenInvalid)
	}
	if !validRefreshJTI(cl.ID) {
		return fmt.Errorf("%w: jti 非法", ErrRefreshTokenInvalid)
	}
	if cl.Issuer != c.issuer {
		return fmt.Errorf("%w: issuer 不匹配", ErrRefreshTokenInvalid)
	}
	if cl.ExpiresAt <= cl.IssuedAt {
		return fmt.Errorf("%w: exp 不晚于 iat", ErrRefreshTokenInvalid)
	}
	// 容忍签发方与本机 60 秒偏差（与 authz 的 clockSkew 同口径）。
	if cl.IssuedAt > now.Add(60*time.Second).Unix() {
		return fmt.Errorf("%w: iat 超前", ErrRefreshTokenInvalid)
	}
	if now.Unix() >= cl.ExpiresAt {
		return fmt.Errorf("%w: 已过期", ErrRefreshTokenInvalid)
	}
	return nil
}

// sign 计算签名。
func (c *HMACRefreshTokenCodec) sign(signingInput string) []byte {
	mac := hmac.New(sha256.New, c.key)
	// hash.Hash.Write 文档保证永不返回错误。
	_, _ = mac.Write([]byte(signingInput))
	return mac.Sum(nil)
}

// b64 是 JWS 要求的无填充 base64url。
func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// newRefreshJTI 生成 128 bit 随机 jti（crypto/rand，禁止 math/rand）。
func newRefreshJTI() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("identity: 生成刷新令牌 jti 失败: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// validRefreshJTI 校验 jti 字符集（它会被拼进 Redis key）。
func validRefreshJTI(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// ─────────────────────────────────────────────────────────────────────────
// 服务：验证码登录 / 注册 / 重置口令 / 换绑
// ─────────────────────────────────────────────────────────────────────────

// ClientAuthService 是会员认证自助用例层。
//
// 无内部可变状态，可并发共享；零值不可用，必须用 [NewClientAuthService] 构造。
type ClientAuthService struct {
	accounts  ClientAccountStore
	byID      UserByIDReader
	codes     VerificationCodeVerifier
	passwords *PasswordVerifier
	revoker   SessionRevoker
	clock     func() time.Time
}

// NewClientAuthService 构造用例服务。
//
// fail-closed：注册会建号、重置会改密、换绑会写 PII，缺任一依赖都不允许构造。
func NewClientAuthService(accounts ClientAccountStore, byID UserByIDReader,
	codes VerificationCodeVerifier, passwords *PasswordVerifier,
	revoker SessionRevoker) (*ClientAuthService, error) {
	switch {
	case accounts == nil:
		return nil, errs.New(errs.CodePLTInternal, "identity: ClientAccountStore 不能为 nil")
	case byID == nil:
		return nil, errs.New(errs.CodePLTInternal, "identity: 按 ID 读取会员的能力不能为 nil")
	case codes == nil:
		return nil, errs.New(errs.CodePLTInternal, "identity: VerificationCodeVerifier 不能为 nil")
	case passwords == nil:
		return nil, errs.New(errs.CodePLTInternal, "identity: PasswordVerifier 不能为 nil")
	case revoker == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: SessionRevoker 不能为 nil（重置口令后必须吊销全部会话）")
	}
	return &ClientAuthService{
		accounts: accounts, byID: byID, codes: codes,
		passwords: passwords, revoker: revoker, clock: time.Now,
	}, nil
}

// WithClientAuthClock 替换时钟（只应在测试中使用）。
func WithClientAuthClock(now func() time.Time) func(*ClientAuthService) {
	return func(s *ClientAuthService) {
		if now != nil {
			s.clock = now
		}
	}
}

// NewClientAuthServiceWith 是带可选配置的构造器（测试用）。
func NewClientAuthServiceWith(accounts ClientAccountStore, byID UserByIDReader,
	codes VerificationCodeVerifier, passwords *PasswordVerifier, revoker SessionRevoker,
	opts ...func(*ClientAuthService)) (*ClientAuthService, error) {
	s, err := NewClientAuthService(accounts, byID, codes, passwords, revoker)
	if err != nil {
		return nil, err
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// LoginByCode 用验证码登录。
//
// 防枚举：**先校验验证码、再查账号**；即使验证码有效，账号不存在也返回与
// 「验证码错误」同形的 401。顺序上先验码还有一个副作用：账号存在时不会多出
// 一次 DB 往返，时间差本身不再是探测信号。
func (s *ClientAuthService) LoginByCode(ctx context.Context, target, channel, code string,
	env LoginEnv) (*User, error) {
	if ss := s.ready(); ss != nil {
		return nil, ss
	}
	if err := validateAuthTarget(target); err != nil {
		return nil, err
	}
	if err := validateAuthChannel(channel); err != nil {
		return nil, err
	}
	if err := validateCodeShape(code); err != nil {
		return nil, err
	}
	// 目标必须是该渠道的合法形态：否则「手机号栏填邮箱」这类输入会去查一个
	// 永远不可能命中的列，最终表现为「验证码永远错误」，与真正的码错误混淆。
	switch channel {
	case ChannelSMS:
		if err := validatePhoneNumber(target); err != nil {
			return nil, err
		}
	case ChannelEmail:
		if err := validateEmailAddress(target); err != nil {
			return nil, err
		}
	}
	if err := s.codes.Verify(ctx, PurposeLogin, channel, target, code, s.clock()); err != nil {
		return nil, codeVerificationError(err)
	}

	user, ferr := s.findByChannel(ctx, channel, target)
	if ferr != nil {
		if errors.Is(ferr, ErrUserNotFound) {
			// 与「验证码错误」同形：统一走 codeVerificationError，不能因为
			// 码对就暴露账号不存在（连 detail 与字段错误清单都必须一致）。
			return nil, codeVerificationError(
				fmt.Errorf("%w: 目标账号不存在", ErrVerificationCodeInvalid))
		}
		return nil, ferr
	}
	// 状态判定放在验证码之后（与口令登录同口径：不让不知道验证码的人
	// 确认「这个账号存在且被禁用」）。
	if lerr := user.LoginAllowed(); lerr != nil {
		return nil, lerr
	}
	// 最近登录是展示性字段：写失败不影响登录结论。
	_ = s.accounts.TouchLogin(ctx, user.ID, env.ClientIP, s.clock())
	return user, nil
}

// Register 用验证码注册并建号。
//
// 顺序：语法校验 → 验证码（消费）→ 邀请码 → 事务内判重 → 建号。
// 验证码放在占用检查**之前**：否则任何人都能用 409 探测某手机号是否已注册。
// 注册成功后的 409（account 已存在）是 openapi 明确要求的，属于注册功能固有
// 的信息披露，与发码链路的防枚举目标不同。
func (s *ClientAuthService) Register(ctx context.Context, in RegisterInput) (*User, error) {
	if ss := s.ready(); ss != nil {
		return nil, ss
	}
	if err := in.Validate(); err != nil {
		return nil, err
	}
	account := strings.TrimSpace(in.Account)
	if err := s.codes.Verify(ctx, PurposeRegister, in.Channel, account, in.Code, s.clock()); err != nil {
		return nil, codeVerificationError(err)
	}

	passwordHash, herr := s.passwords.Hash([]byte(in.Password))
	if herr != nil {
		return nil, herr
	}

	var referrerID *uint64
	if code := strings.TrimSpace(in.InviteCode); code != "" {
		id, rerr := s.accounts.ReferrerByCode(ctx, code)
		if rerr != nil {
			if errors.Is(rerr, ErrInviteCodeNotFound) {
				return nil, invalidField("invite_code", "邀请码不存在")
			}
			return nil, rerr
		}
		referrerID = &id
	}

	now := s.clock()
	customerType := in.CustomerType
	if customerType == "" {
		// 领域层兜底默认值：HTTP 层已把缺省填成 personal，但服务也可以被
		// 装配层直接调用；零值会让 CHECK 约束在 DB 层才报错，错误信息远离真正原因。
		customerType = CustomerPersonal
	}
	input := CreateClientUserInput{
		Account:        account,
		PasswordHash:   passwordHash,
		PasswordAlgo:   PasswordAlgoBcrypt,
		CustomerType:   customerType,
		ReferrerUserID: referrerID,
		CreatedAt:      now,
	}
	if referrerID != nil {
		referredAt := now
		input.ReferredAt = &referredAt
	}
	// 渠道决定绑哪个 PII 列：sms 注册只有手机号，email 注册只有邮箱。
	switch in.Channel {
	case ChannelSMS:
		masked := MaskPhoneNumber(account)
		input.Phone = &account
		input.PhoneMasked = &masked
	case ChannelEmail:
		input.Email = &account
	}

	var created *User
	err := s.accounts.InTx(ctx, func(txCtx context.Context) error {
		// 判重必须在事务内。**判重不是并发保证**——两个并发注册各自「查到
		// 没有」再插入仍会双双成功，真正的并发兜底是 000047 加的
		// uk_phone_unique / uk_email_unique（1062 → ErrPhoneTaken/ErrEmailTaken）。
		// 这里的预检只为给出更友好的字段级错误，不承担正确性。
		if terr := s.ensureContactFree(txCtx, in.Channel, account, 0); terr != nil {
			return terr
		}
		id, ierr := s.accounts.InsertUser(txCtx, input)
		if ierr != nil {
			if errors.Is(ierr, ErrAccountTaken) {
				return errs.New(errs.CodePLTValidationFailed, "该账号已被注册").
					WithFields(errs.FieldError{Field: "account", Message: "已被注册"}).
					WithCause(ierr)
			}
			// 并发注册同号/同邮箱：DB 唯一键拦下后，对外口径必须与预检一致
			// （422 + 对应字段），否则同一业务结果会出现两种状态码。
			if errors.Is(ierr, ErrPhoneTaken) || errors.Is(ierr, ErrEmailTaken) {
				return contactTakenProblem("", ierr)
			}
			return ierr
		}
		customerType := in.CustomerType
		if customerType == "" {
			customerType = CustomerPersonal
		}
		created = &User{
			ID: id, Account: account, PasswordHash: passwordHash,
			PasswordAlgo: PasswordAlgoBcrypt, CustomerType: customerType,
			Phone: input.Phone, PhoneMasked: input.PhoneMasked, Email: input.Email,
			VerificationStatus: VerificationNone, Status: UserActive,
			ReferrerUserID: referrerID, CreatedAt: now, UpdatedAt: now,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// ChangePhone 换绑手机（校验当前口令 + 新号码验证码后写库）。
func (s *ClientAuthService) ChangePhone(ctx context.Context, userID uint64,
	phone, code string, currentPassword []byte) (*User, error) {
	if ss := s.ready(); ss != nil {
		return nil, ss
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	next := strings.TrimSpace(phone)
	if err := validatePhoneNumber(next); err != nil {
		return nil, err
	}
	if err := validateCodeShape(code); err != nil {
		return nil, err
	}
	user, err := s.loadForContactChange(ctx, userID)
	if err != nil {
		return nil, err
	}
	if err := s.verifyCurrentPassword(user, currentPassword); err != nil {
		return nil, err
	}
	// 验证码校验放在口令之后：口令是可离线爆破的静态凭据，先卡它更省资源；
	// 且「口令错」与「验证码错」是两个不同的 422 字段，顺序不影响防枚举
	// （换绑是已认证操作，账号是否存在对调用方已知）。
	if err := s.codes.Verify(ctx, PurposeBindPhone, ChannelSMS, next, code, s.clock()); err != nil {
		return nil, codeVerificationError(err)
	}

	now := s.clock()
	masked := MaskPhoneNumber(next)
	err = s.accounts.InTx(ctx, func(txCtx context.Context) error {
		if lerr := s.accounts.LockUser(txCtx, userID); lerr != nil {
			if errors.Is(lerr, ErrUserNotFound) {
				return errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(lerr)
			}
			return lerr
		}
		if uerr := s.ensureContactFree(txCtx, ChannelSMS, next, userID); uerr != nil {
			return uerr
		}
		// 预检之后的并发窗口由 uk_phone_unique（000047）兜底：两个用户同时
		// 改绑同一号码，后提交者在此拿到 ErrPhoneTaken。对外仍是 422 占用，
		// 与预检命中时完全同形。
		if uerr := s.accounts.UpdatePhone(txCtx, userID, next, masked, now); uerr != nil {
			if errors.Is(uerr, ErrPhoneTaken) {
				return contactTakenProblem(ChannelSMS, uerr)
			}
			return uerr
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	user.Phone = &next
	user.PhoneMasked = &masked
	user.UpdatedAt = now
	return user, nil
}

// ChangeEmail 换绑邮箱（同 ChangePhone，渠道换成 email）。
func (s *ClientAuthService) ChangeEmail(ctx context.Context, userID uint64,
	email, code string, currentPassword []byte) (*User, error) {
	if ss := s.ready(); ss != nil {
		return nil, ss
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	next := strings.TrimSpace(email)
	if err := validateEmailAddress(next); err != nil {
		return nil, err
	}
	if err := validateCodeShape(code); err != nil {
		return nil, err
	}
	user, err := s.loadForContactChange(ctx, userID)
	if err != nil {
		return nil, err
	}
	if err := s.verifyCurrentPassword(user, currentPassword); err != nil {
		return nil, err
	}
	if err := s.codes.Verify(ctx, PurposeBindEmail, ChannelEmail, next, code, s.clock()); err != nil {
		return nil, codeVerificationError(err)
	}

	now := s.clock()
	err = s.accounts.InTx(ctx, func(txCtx context.Context) error {
		if lerr := s.accounts.LockUser(txCtx, userID); lerr != nil {
			if errors.Is(lerr, ErrUserNotFound) {
				return errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(lerr)
			}
			return lerr
		}
		if uerr := s.ensureContactFree(txCtx, ChannelEmail, next, userID); uerr != nil {
			return uerr
		}
		// 同 ChangePhone：uk_email_unique（000047）兜并发改绑同一邮箱。
		if uerr := s.accounts.UpdateEmail(txCtx, userID, next, now); uerr != nil {
			if errors.Is(uerr, ErrEmailTaken) {
				return contactTakenProblem(ChannelEmail, uerr)
			}
			return uerr
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	user.Email = &next
	user.UpdatedAt = now
	return user, nil
}

// ResetPassword 凭验证码重置口令，并吊销该会员全部会话。
//
// 失败同形：验证码无效与账号不存在都返回 `PLT_VALIDATION_FAILED` + 固定 detail
// （`detailCodeRejected`）。CAS 0 行表示并发改密，返回 422 让用户重新发起，
// **不得**重试覆盖（重试等于把并发方的修改抹掉）。
// ResetPassword 重置口令并吊销该用户全部会话。
//
// 返回被重置的用户 ID：安全审计必须记录「重置了谁的密码」，
// 只记脱敏 target 时运维无法把事件关联到具体账号。
func (s *ClientAuthService) ResetPassword(ctx context.Context, target, channel, code,
	newPassword string) (uint64, error) {
	if ss := s.ready(); ss != nil {
		return 0, ss
	}
	if err := validateAuthTarget(target); err != nil {
		return 0, err
	}
	if err := validateAuthChannel(channel); err != nil {
		return 0, err
	}
	if err := validateCodeShape(code); err != nil {
		return 0, err
	}
	if err := ValidateNewPassword(newPassword); err != nil {
		return 0, err
	}
	switch channel {
	case ChannelSMS:
		if err := validatePhoneNumber(target); err != nil {
			return 0, err
		}
	case ChannelEmail:
		if err := validateEmailAddress(target); err != nil {
			return 0, err
		}
	}
	if err := s.codes.Verify(ctx, PurposeResetPassword, channel, target, code, s.clock()); err != nil {
		return 0, codeVerificationError(err)
	}

	user, ferr := s.findByChannel(ctx, channel, target)
	if ferr != nil {
		if errors.Is(ferr, ErrUserNotFound) {
			// 与「验证码错误」同形（见 LoginByCode 的同款注释）。
			return 0, codeVerificationError(
				fmt.Errorf("%w: 目标账号不存在", ErrVerificationCodeInvalid))
		}
		return 0, ferr
	}
	newHash, herr := s.passwords.Hash([]byte(newPassword))
	if herr != nil {
		return 0, herr
	}
	rows, uerr := s.accounts.UpdatePasswordCAS(ctx, user.ID, user.PasswordHash, newHash,
		PasswordAlgoBcrypt, s.clock())
	if uerr != nil {
		return 0, uerr
	}
	if rows == 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, "口令已被并发修改，请重新发起重置")
	}
	// 重置口令 = 退出所有设备（与 ChangePassword 同口径）。
	if rerr := s.revoker.RevokeAllSessions(ctx, contract.PrincipalClient,
		formatSubject(user.ID)); rerr != nil {
		return 0, errs.New(errs.CodePLTInternal,
			"口令已重置，但会话吊销失败，请立即重试吊销").WithCause(rerr)
	}
	return user.ID, nil
}

// ready 报告服务是否已正确构造；nil 表示可用。
func (s *ClientAuthService) ready() error {
	if s == nil || s.accounts == nil || s.byID == nil || s.codes == nil ||
		s.passwords == nil || s.revoker == nil || s.clock == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: ClientAuthService 未初始化（必须用 NewClientAuthService 构造）")
	}
	return nil
}

// loadForContactChange 读取待换绑的会员并校验状态。
//
// 状态判定放在口令校验之前：换绑是已认证操作，禁用账号不该再消耗一次 bcrypt。
// 软删账号按「不存在」处理（404），与其它自助端点同口径。
func (s *ClientAuthService) loadForContactChange(ctx context.Context, userID uint64) (*User, error) {
	user, err := s.byID.Get(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err)
		}
		return nil, err
	}
	if user.IsDeleted() {
		return nil, errs.New(errs.CodePLTNotFound, "会员不存在")
	}
	if user.Status != UserActive {
		return nil, errs.New(errs.CodeIDNAccountDisabled, "")
	}
	return user, nil
}

// verifyCurrentPassword 校验当前口令，失败统一 422。
// VerifyAlipayChangeCredentials 校验修改支付宝收款账号的二次验证因子。
//
// # 为什么必须有（第 1 道审查 B-5）
//
// 支付宝账号是**资金打款目标**：一旦被改，后续退款会打到别人账上。
// 旧系统要求 password + code 双因子；只凭一个有效的 access token 就能改，
// 等于把「偷到会话」升级成「偷走退款」。
//
// 当前实现校验 `current_password`（不依赖发码链路，立即可用）。
// 验证码因子待 `purpose=bind_alipay` 的发码能力落地后叠加——
// 契约 `AlipayAccountUpdate` 已把 `code` 标为必填，两者的取舍见该 schema 注释。
//
// 用户不存在时返回与「口令错」同形的错误：本方法是已认证操作，
// 但用户可能在会话有效期内被删除，此时不该泄露「账号已不存在」。
func (s *ClientAuthService) VerifyAlipayChangeCredentials(ctx context.Context,
	userID uint64, currentPassword []byte) error {
	if ss := s.ready(); ss != nil {
		return ss
	}
	if userID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	user, err := s.byID.Get(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return errs.New(errs.CodeIDNUnauthenticated, detailCredentialRejected)
		}
		return err
	}
	if err := user.LoginAllowed(); err != nil {
		return err
	}
	return s.verifyCurrentPassword(user, currentPassword)
}

func (s *ClientAuthService) verifyCurrentPassword(user *User, current []byte) error {
	if len(current) == 0 {
		return invalidField("password", "不能为空")
	}
	if len(current) > maxPlaintextBytes {
		return invalidField("password", "口令过长")
	}
	verdict, verifyErr := s.passwords.Verify(user.PasswordHash, current)
	if !verdict.OK {
		return errs.New(errs.CodePLTValidationFailed, detailCredentialRejected).
			WithFields(errs.FieldError{Field: "password", Message: "口令错误"}).
			WithCause(verifyErr)
	}
	return nil
}

// ensureContactFree 检查手机号/邮箱是否已被其他账号占用。
func (s *ClientAuthService) ensureContactFree(ctx context.Context, channel, value string,
	excludeID uint64) error {
	var (
		n   int64
		err error
	)
	switch channel {
	case ChannelSMS:
		n, err = s.accounts.CountUsersByPhone(ctx, value, excludeID)
	case ChannelEmail:
		n, err = s.accounts.CountUsersByEmail(ctx, value, excludeID)
	default:
		return validateAuthChannel(channel)
	}
	if err != nil {
		return err
	}
	if n > 0 {
		return contactTakenProblem(channel, nil)
	}
	return nil
}

// contactOccupiedDetail 是联系方式被占用时的对外文案。
//
// 契约是 409 Conflict；platform/errs 暂无对应 IDN 码，用 422 + 明确 detail
// （与 ChangePassword「当前口令错误」同口径：入参性问题不报成 403）。
//
// **并发路径与预检路径共用这一条**：用户看到的结果不该因为「恰好撞上并发」
// 而从 422 变成 500。cause 传的是不含 PII 的哨兵错误。
const contactOccupiedDetail = "该联系方式已被其他账号绑定"

// contactTakenProblem 构造「手机号/邮箱已被占用」的 422。
//
// channel 决定字段名；cause 非 nil 时并入错误链（只含哨兵，不含 PII）。
// 并发兜底路径没有 channel 上下文，由 cause 推断渠道。
func contactTakenProblem(channel string, cause error) error {
	if channel == "" && cause != nil {
		if errors.Is(cause, ErrEmailTaken) {
			channel = ChannelEmail
		} else {
			channel = ChannelSMS
		}
	}
	e := errs.New(errs.CodePLTValidationFailed, contactOccupiedDetail).
		WithFields(errs.FieldError{Field: contactField(channel), Message: "已被占用"})
	if cause != nil {
		e = e.WithCause(cause)
	}
	return e
}

// findByChannel 按渠道查找会员。
func (s *ClientAuthService) findByChannel(ctx context.Context, channel, target string) (*User, error) {
	switch channel {
	case ChannelSMS:
		return s.accounts.FindUserByPhone(ctx, target)
	case ChannelEmail:
		return s.accounts.FindUserByEmail(ctx, target)
	default:
		return nil, validateAuthChannel(channel)
	}
}

// ─────────────────────────────────────────────────────────────────────────
// 入参校验与脱敏（包内共用）
// ─────────────────────────────────────────────────────────────────────────

// parseRefreshSubject 把**刷新令牌载荷**的 sub 解析为 uint64 用户 ID。
//
// 与 http.go 的 subjectID / verification_http.go 的 parseSubjectID 分开：那两个
// 面向 authz.Claims 且失败按 403 处理；这里面向公开刷新端点，失败必须是 401
// （把「令牌主体坏了」报成权限问题会让客户端不去重新登录）。
//
// 名字带 Refresh 前缀避免与既有函数重名（Go 包内不允许同名函数）。
func parseRefreshSubject(sub string) (uint64, error) {
	v := strings.TrimSpace(sub)
	if v == "" || len(v) > maxAccountLen {
		return 0, errors.New("identity: 令牌主体非法")
	}
	var out uint64
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c < '0' || c > '9' {
			return 0, errors.New("identity: 令牌主体不是数字")
		}
		out = out*10 + uint64(c-'0')
		if out > (1<<63)-1 {
			return 0, errors.New("identity: 令牌主体超出范围")
		}
	}
	if out == 0 {
		return 0, errors.New("identity: 令牌主体为 0")
	}
	return out, nil
}

// validateAuthTarget 校验「手机号或邮箱」目标的通用语法。
func validateAuthTarget(raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return invalidField("target", "不能为空")
	}
	if utf8.RuneCountInString(v) > maxAccountLen {
		return invalidField("target", "长度超出上限")
	}
	return nil
}

// validateAuthChannel 校验验证码渠道。
func validateAuthChannel(channel string) error {
	switch channel {
	case ChannelSMS, ChannelEmail:
		return nil
	}
	return invalidField("channel", "只支持 sms / email")
}

// validateCodeShape 校验验证码的形态（4–8 位数字，与 openapi pattern 一致）。
//
// 只校验形态，不校验正确性：正确性由 VerificationCodeVerifier 判定，
// 且失败必须与「不存在」同形。
func validateCodeShape(code string) error {
	v := strings.TrimSpace(code)
	if n := len(v); n < 4 || n > 8 {
		return invalidField("code", "必须是 4–8 位数字")
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return invalidField("code", "必须是 4–8 位数字")
		}
	}
	return nil
}

// validatePhoneNumber 校验中国大陆手机号（openapi pattern `^1[3-9][0-9]{9}$`）。
func validatePhoneNumber(v string) error {
	if len(v) != 11 {
		return invalidField("phone", "必须是 11 位手机号")
	}
	if v[0] != '1' || v[1] < '3' || v[1] > '9' {
		return invalidField("phone", "手机号格式不正确")
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return invalidField("phone", "手机号格式不正确")
		}
	}
	return nil
}

// maxEmailRunes 对齐 identity_users.email 的 VARCHAR(191)。
const maxEmailRunes = 191

// validateEmailAddress 校验邮箱格式。
//
// 不套 net/mail.ParseAddress（理由见 upstream/model.go 的 validateEmail）：
// 它接受 `Name <a@b>` 这类带显示名的写法，而本列要存的是可直接使用的地址。
func validateEmailAddress(v string) error {
	if v == "" {
		return invalidField("email", "不能为空")
	}
	if utf8.RuneCountInString(v) > maxEmailRunes {
		return invalidField("email", "长度超出上限")
	}
	if strings.Count(v, "@") != 1 {
		return invalidField("email", "格式不正确（需要 local@domain.tld）")
	}
	local, domain, _ := strings.Cut(v, "@")
	if local == "" || domain == "" || !strings.Contains(domain, ".") {
		return invalidField("email", "格式不正确（需要 local@domain.tld）")
	}
	if strings.ContainsAny(v, " \t\r\n<>") {
		return invalidField("email", "不能含空白或尖括号")
	}
	if strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") ||
		strings.Contains(domain, "..") {
		return invalidField("email", "格式不正确（域名不合法）")
	}
	return nil
}

// contactField 返回渠道对应的字段名（用于 422 的字段定位）。
func contactField(channel string) string {
	if channel == ChannelEmail {
		return "email"
	}
	return "phone"
}

// codeVerificationError 把验证码校验失败归一为**唯一**的对外错误（防枚举）。
//
// 非 ErrVerificationCodeInvalid 的错误（如存储故障）原样上抛——那不是「码不对」，
// 把它伪装成 422 会让真正的故障消失在用户重试里。
func codeVerificationError(err error) error {
	if errors.Is(err, ErrVerificationCodeInvalid) {
		return errs.New(errs.CodePLTValidationFailed, detailCodeRejected).
			WithFields(errs.FieldError{Field: "code", Message: detailCodeRejected}).
			WithCause(err)
	}
	return err
}

// ─────────────────────────────────────────────────────────────────────────
// 验证码摘要（HMAC）与通知偏好键序
//
// 这两组导出符号给 cmd/adapter 的验证码适配器与偏好读写用：适配器不 import
// 数据库之外的任何实现细节，只消费这里定义的**唯一口径**，避免「Go 侧按 A
// 顺序写、SQL 侧按 B 顺序读」这类静默串列。
// ─────────────────────────────────────────────────────────────────────────

// NotificationToggleKeys 返回通知偏好的 7 个事件键，**顺序即 SQL 列顺序**。
//
// 返回副本而不是直接暴露内部切片：调用方 append / 排序不会污染这份唯一定义。
func NotificationToggleKeys() []string {
	out := make([]string, len(notificationToggleColumns))
	for i := range notificationToggleColumns {
		out[i] = notificationToggleColumns[i].key
	}
	return out
}

// NotificationToggleIndex 返回某事件键在 SQL 列顺序里的下标；未知键返回 -1。
//
// 适配器按「SELECT 扫描到 [7]bool 后，用本函数把列值搬回 map」使用它，
// 因此键序与列序的对应关系只有本文件这一处定义。
func NotificationToggleIndex(key string) int {
	for i := range notificationToggleColumns {
		if notificationToggleColumns[i].key == key {
			return i
		}
	}
	return -1
}

// CodeSecrets 是验证码 HMAC 的密钥材料。
//
// 单独定义类型而不是直接用 []byte：它会被传进适配器并被长期持有，
// 用命名类型能让「这里要的是验证码密钥」在签名上一眼可见。
//
// 由 [NewCodeSecrets] 构造；零值不可用（Key 为空时摘要会变成固定值，
// 任何人都能算出 code_hash，防爆破整条链路作废）。
type CodeSecrets struct {
	// Key 是 HMAC 密钥（至少 32 字节，与旧系统 app.key 的长度要求一致）。
	Key []byte
}

// minCodeSecretLen 是验证码 HMAC 密钥的最小长度。
const minCodeSecretLen = 32

// NewCodeSecrets 由原始密钥材料派生验证码专用密钥。
//
// 派生方式与刷新令牌一致（`HMAC-SHA256(secret, 0x00 || label)`）：同一个
// JWT secret 派生多把用途不同的密钥，任一把泄露都不等于其它用途被攻破。
func NewCodeSecrets(secret string) (*CodeSecrets, error) {
	if len(secret) < minCodeSecretLen {
		return nil, fmt.Errorf("identity: 验证码密钥至少 %d 字节（当前 %d）",
			minCodeSecretLen, len(secret))
	}
	mac := hmac.New(sha256.New, []byte(secret))
	if _, err := mac.Write([]byte{0}); err != nil {
		return nil, fmt.Errorf("identity: 派生验证码密钥失败: %w", err)
	}
	if _, err := mac.Write([]byte(codeKeyLabel)); err != nil {
		return nil, fmt.Errorf("identity: 派生验证码密钥失败: %w", err)
	}
	return &CodeSecrets{Key: mac.Sum(nil)}, nil
}

// codeKeyLabel 是验证码密钥的派生子标签（与刷新令牌的标签不同）。
const codeKeyLabel = "identity-verification-code-v1"

// CodeDigest 计算 HMAC-SHA256 摘要（十六进制小写）。
//
// 参数按 parts 顺序拼接，**用 `:` 分隔**：调用方必须逐字沿用旧系统
// VerificationChallengeService 的三种拼法，否则与存量挑战行对不上：
//
//	CodeDigest(s, purpose, method, target) → target_hash
//	CodeDigest(s, challengeID, code)       → code_hash
//	CodeDigest(s, binding)                 → binding_hash
//
// 传入不可用密钥时返回**空串**：调用方（适配器）在构造期已保证 secrets 非 nil
// 且 Key 非空，走到空串只可能是装配漂移，此时摘要恒不匹配 → 校验恒失败
// （fail-closed，而不是放行）。
func CodeDigest(s *CodeSecrets, parts ...string) string {
	if s == nil || len(s.Key) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, s.Key)
	for i, p := range parts {
		if i > 0 {
			// Write 永不返回错误（hash.Hash 的文档保证），显式判空仅为满足 errcheck。
			_, _ = mac.Write([]byte{':'})
		}
		_, _ = mac.Write([]byte(p))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// DigestEqual 以**常量时间**比较两个十六进制摘要。
//
// 用 hmac.Equal 而不是 `==`：字符串比较在首个不同字节就返回，时间差足以让
// 攻击者逐字节猜出正确摘要。两侧长度不同时 hmac.Equal 立即返回 false
// （长度本身不是秘密：摘要固定 64 个十六进制字符）。
func DigestEqual(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

// MaskPhoneNumber 手机号脱敏：保留前 3 后 4。
//
// 与旧系统 NotificationService::maskPhone 同口径；长度 ≤7 时整体打码
// （「前 3 后 4」在短号上会覆盖全部字符，等于没脱敏）。
func MaskPhoneNumber(phone string) string {
	digits := onlyDigits(phone)
	switch {
	case digits == "":
		return ""
	case len(digits) <= 7:
		return strings.Repeat("*", len(digits))
	default:
		return digits[:3] + "****" + digits[len(digits)-4:]
	}
}

// MaskEmail 邮箱脱敏：本地部分保留前 2 位，其余补 `*`。
//
//	"ab@example.com"    → "a*@example.com"   （本地部分 ≤2 位时保留首字符）
//	"alice@example.com" → "al***@example.com"
func MaskEmail(email string) string {
	e := strings.TrimSpace(email)
	local, domain, ok := strings.Cut(e, "@")
	if !ok || local == "" || domain == "" {
		return ""
	}
	runes := []rune(local)
	if len(runes) <= 2 {
		return string(runes[:1]) + "*@" + domain
	}
	return string(runes[:2]) + strings.Repeat("*", len(runes)-2) + "@" + domain
}

// MaskAccount 支付宝账号脱敏：邮箱形态走 MaskEmail，其余按「前 3 后 4」。
func MaskAccount(account string) string {
	v := strings.TrimSpace(account)
	if v == "" {
		return ""
	}
	if strings.Contains(v, "@") {
		return MaskEmail(v)
	}
	return MaskPhoneNumber(v)
}

// onlyDigits 取出字符串里的数字字符。
func onlyDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// ─────────────────────────────────────────────────────────────────────────
// HTTP 层
// ─────────────────────────────────────────────────────────────────────────

// AuthExtraDeps 是认证剩余端点 HTTP 层的依赖集合。
//
// 必填：Base（复用身份解析与错误映射）。
// 其余按能力注入：**nil 的能力不挂载对应路由**（apiKeys 先例），
// 唯一例外是发码两条——它们**总是挂载**并返回明确的「未接入」422。
type AuthExtraDeps struct {
	// Base 是既有 Handler（提供 claims / 令牌签发 / writeError）。
	Base *Handler
	// Auth 是验证码登录 / 注册 / 重置 / 换绑用例层。
	Auth *ClientAuthService
	// Refresh 是刷新令牌轮换用例层。
	Refresh *RefreshTokenService
	// RefreshTokens 用于在验证码登录 / 注册成功时**签发**刷新令牌。
	// 为 nil 时响应里不含 refresh_token（契约里它是可选字段）。
	RefreshTokens RefreshTokenCodec
	// Prefs 通知偏好读写。
	Prefs NotificationPreferenceStore
	// Alipay 支付宝收款账号读写。
	Alipay AlipayAccountStore
	// CodeSender 验证码投递（当前无实现；nil 时端点显式拒绝）。
	CodeSender VerificationCodeSender
	// Captcha 人机验证配置（nil 时返回禁用状态）。
	Captcha CaptchaConfigProvider
	// Auditor 安全审计（nil 时以 WARN 记录「未接入」）。
	Auditor AuthSecurityAuditor
	// Clock 用于令牌过期时刻与审计时间（nil 时用 time.Now）。
	Clock func() time.Time
}

// AuthExtraHandler 是认证剩余端点的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 [NewAuthExtraHandler] 构造。
type AuthExtraHandler struct {
	base          *Handler
	auth          *ClientAuthService
	refresh       *RefreshTokenService
	refreshTokens RefreshTokenCodec
	prefs         NotificationPreferenceStore
	alipay        AlipayAccountStore
	codeSender    VerificationCodeSender
	captcha       CaptchaConfigProvider
	auditor       AuthSecurityAuditor
	clock         func() time.Time
}

// NewAuthExtraHandler 构造处理器；Base 为 nil 即拒绝（fail-closed）。
func NewAuthExtraHandler(deps AuthExtraDeps) (*AuthExtraHandler, error) {
	if deps.Base == nil {
		return nil, errors.New("identity: AuthExtraDeps.Base 不能为 nil（否则无法解析身份与映射错误）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &AuthExtraHandler{
		base:          deps.Base,
		auth:          deps.Auth,
		refresh:       deps.Refresh,
		refreshTokens: deps.RefreshTokens,
		prefs:         deps.Prefs,
		alipay:        deps.Alipay,
		codeSender:    deps.CodeSender,
		captcha:       deps.Captcha,
		auditor:       deps.Auditor,
		clock:         clock,
	}, nil
}

// MountPublicExtra 注册公开路由（**不得**套鉴权中间件）。
//
// 装配层必须在与 `MountPublic` 同一个匿名分组上调用。
func (h *AuthExtraHandler) MountPublicExtra(r chi.Router) {
	if h.refresh != nil {
		r.Post("/client/auth/token/refresh", h.handleRefreshToken)
	}
	if h.auth != nil {
		r.Post("/client/auth/login/code", h.handleLoginByCode)
		r.Post("/client/auth/register", h.handleRegister)
		r.Post("/client/auth/password/reset", h.handleResetPassword)
	}
	// 发码两条**总是挂载**：payload 合法时返回明确的「未接入」，
	// 而不是让客户端拿到一个 404 去猜这个端点是否存在。
	r.Post("/client/auth/codes/sms", h.handleSendSmsCode)
	r.Post("/client/auth/codes/email", h.handleSendEmailCode)
	r.Get("/client/auth/captcha/config", h.handleCaptchaConfig)
}

// MountClientExtra 注册会员端路由。
//
// 装配层必须在**已套 requireAuth(manager, authz.TypClient)** 的分组上调用。
func (h *AuthExtraHandler) MountClientExtra(r chi.Router) {
	if h.auth != nil {
		r.Patch("/client/auth/me/phone", h.handleChangePhone)
		r.Patch("/client/auth/me/email", h.handleChangeEmail)
	}
	if h.prefs != nil {
		r.Get("/client/auth/me/notification_preferences", h.handleGetNotificationPreferences)
		r.Patch("/client/auth/me/notification_preferences", h.handleUpdateNotificationPreferences)
	}
	if h.alipay != nil {
		r.Get("/client/auth/me/alipay_account", h.handleGetAlipayAccount)
		r.Patch("/client/auth/me/alipay_account", h.handleUpdateAlipayAccount)
	}
}

// ── 公开端点 ────────────────────────────────────────────────────────────

// clientRefreshTokenRequest 是刷新请求体（openapi clientRefreshToken）。
type clientRefreshTokenRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// handleRefreshToken 处理 POST /client/auth/token/refresh（公开）。
//
// 不读 claims：刷新本身就是「用旧凭据换新凭据」，此时 access token 可能已过期。
func (h *AuthExtraHandler) handleRefreshToken(w http.ResponseWriter, r *http.Request) {
	// **刷新端点必须限流**：它无鉴权即可调用（令牌本身就是凭据），
	// 且每次尝试都是一次「猜令牌」+ 一次（命中时的）轮换。
	// 复用 base 的 allowAuth（与 /client/auth/login 同一个 AuthAttempt 桶口径），
	// 不另建桶——同一个攻击面用同一份预算更简单，也不会互相放大。
	if !h.base.allowAuth(w, r, "client-refresh") {
		return
	}
	var body clientRefreshTokenRequest
	if err := httpx.DecodeJSON(w, r, &body, authCodeBodyLimit); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	raw := strings.TrimSpace(body.RefreshToken)
	if raw == "" {
		// 契约 minLength: 32；空串与「令牌无效」同形（都 401 固定文案）。
		h.writeRefreshFailure(w, r, ErrRefreshTokenInvalid)
		return
	}
	if len(raw) < 32 || len(raw) > maxRefreshTokenLen {
		h.writeRefreshFailure(w, r, ErrRefreshTokenInvalid)
		return
	}

	rotated, err := h.refresh.Rotate(r.Context(), raw)
	if err != nil {
		if e := errs.As(err); e != nil && e.Code == errs.CodeIDNUnauthenticated {
			h.writeRefreshFailure(w, r, err)
			return
		}
		h.base.writeError(w, r, err)
		return
	}
	token, err := h.base.issueToken(rotated.User.ID, authz.TypClient, nil)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newTokenPairDTO(token, rotated.Token))
}

// writeRefreshFailure 是刷新失败的**唯一**出口（防令牌状态枚举）。
func (h *AuthExtraHandler) writeRefreshFailure(w http.ResponseWriter, r *http.Request, err error) {
	h.base.writeError(w, r,
		errs.New(errs.CodeIDNUnauthenticated, detailRefreshRejected).WithCause(err))
}

// clientLoginByCodeRequest 是验证码登录请求体（openapi clientLoginByCode）。
type clientLoginByCodeRequest struct {
	Target  string `json:"target"`
	Channel string `json:"channel"`
	Code    string `json:"code"`
}

// handleLoginByCode 处理 POST /client/auth/login/code（公开）。
func (h *AuthExtraHandler) handleLoginByCode(w http.ResponseWriter, r *http.Request) {
	var body clientLoginByCodeRequest
	if err := httpx.DecodeJSON(w, r, &body, authCodeBodyLimit); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	user, err := h.auth.LoginByCode(r.Context(), strings.TrimSpace(body.Target),
		strings.TrimSpace(body.Channel), body.Code, loginEnvFrom(r))
	if err != nil {
		h.writeCodeAuthFailure(w, r, err)
		return
	}
	h.audit(r, ActionSecurityCodeLogin, user.ID, "channel="+strings.TrimSpace(body.Channel))
	h.writeLoginTokens(w, r, user, http.StatusOK, "")
}

// clientRegisterRequest 是注册请求体（openapi clientRegister）。
type clientRegisterRequest struct {
	Account      string `json:"account"`
	Password     string `json:"password"`
	Channel      string `json:"channel"`
	Code         string `json:"code"`
	CustomerType string `json:"customer_type"`
	InviteCode   string `json:"invite_code"`
}

// handleRegister 处理 POST /client/auth/register（公开）。
//
// 成功 201 + Location（API-DESIGN §1.1：创建必须附 Location）。
func (h *AuthExtraHandler) handleRegister(w http.ResponseWriter, r *http.Request) {
	var body clientRegisterRequest
	if err := httpx.DecodeJSON(w, r, &body, authCodeBodyLimit); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	customerType := CustomerType(strings.TrimSpace(body.CustomerType))
	if body.CustomerType == "" {
		customerType = CustomerPersonal // openapi default: personal
	}
	if len(body.Password) > maxPlaintextBytes {
		h.base.writeError(w, r, invalidField("password", "口令过长"))
		return
	}
	user, err := h.auth.Register(r.Context(), RegisterInput{
		Account:      body.Account,
		Password:     body.Password,
		Channel:      strings.TrimSpace(body.Channel),
		Code:         body.Code,
		CustomerType: customerType,
		InviteCode:   body.InviteCode,
	})
	if err != nil {
		h.writeCodeAuthFailure(w, r, err)
		return
	}
	h.audit(r, ActionSecurityRegister, user.ID, "customer_type="+string(user.CustomerType))
	h.writeLoginTokens(w, r, user, http.StatusCreated, "/api/v1/client/auth/me")
}

// clientResetPasswordRequest 是重置口令请求体（openapi clientResetPassword）。
type clientResetPasswordRequest struct {
	Target      string `json:"target"`
	Channel     string `json:"channel"`
	Code        string `json:"code"`
	NewPassword string `json:"new_password"`
}

// handleResetPassword 处理 POST /client/auth/password/reset（公开）。
//
// 成功 204：口令已重置，全部会话已吊销（客户端应回登录页）。
func (h *AuthExtraHandler) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	var body clientResetPasswordRequest
	if err := httpx.DecodeJSON(w, r, &body, authCodeBodyLimit); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	if len(body.NewPassword) > maxPlaintextBytes {
		h.base.writeError(w, r, invalidField("new_password", "口令过长"))
		return
	}
	userID, err := h.auth.ResetPassword(r.Context(), strings.TrimSpace(body.Target),
		strings.TrimSpace(body.Channel), body.Code, body.NewPassword)
	if err != nil {
		h.writeCodeAuthFailure(w, r, err)
		return
	}
	// 审计必须记到具体账号：只记脱敏 target 时，运维无法把事件关联到人。
	h.audit(r, ActionSecurityPasswordReset, userID, "channel="+strings.TrimSpace(body.Channel))
	httpx.NoContent(w)
}

// clientSendCodeRequest 是发码请求体（sms / email 两个 operation 共形）。
//
// 两个渠道各有一个字段名（phone / email），这里都收下，由渠道决定用哪个：
// 客户端按 spec 发哪个字段都可以，但**渠道与字段必须匹配**（见 validateSendCode）。
type clientSendCodeRequest struct {
	Phone   string         `json:"phone"`
	Email   string         `json:"email"`
	Purpose string         `json:"purpose"`
	Captcha *captchaAnswer `json:"captcha,omitempty"`
}

// sendCodePurposes 是各渠道允许的用途（与 openapi 枚举逐字一致）。
//
// 顺序敏感：PurposeBindPhone 只在 sms 下合法，PurposeBindEmail 只在 email 下合法。
var sendCodePurposes = map[string]map[string]bool{
	ChannelSMS: {
		PurposeLogin: true, PurposeRegister: true,
		PurposeResetPassword: true, PurposeBindPhone: true,
	},
	ChannelEmail: {
		PurposeLogin: true, PurposeRegister: true,
		PurposeResetPassword: true, PurposeBindEmail: true,
	},
}

// handleSendSmsCode 处理 POST /client/auth/codes/sms（公开）。
func (h *AuthExtraHandler) handleSendSmsCode(w http.ResponseWriter, r *http.Request) {
	h.handleSendCode(w, r, ChannelSMS)
}

// handleSendEmailCode 处理 POST /client/auth/codes/email（公开）。
func (h *AuthExtraHandler) handleSendEmailCode(w http.ResponseWriter, r *http.Request) {
	h.handleSendCode(w, r, ChannelEmail)
}

// handleSendCode 是发码的共用实现。
//
// 顺序：**先做完整入参校验**（格式错误就是字段级 422），再判断投递能力是否注入。
// 反过来会让所有格式错误都被「未接入」掩盖，客户端永远修不好请求。
//
// 故意**不**区分「账号是否存在」（旧系统在 login/reset 用途下对不存在的账号
// 静默成功）：真正的发送实现接入时必须在发送前做那层判断，且响应与此处同形。
func (h *AuthExtraHandler) handleSendCode(w http.ResponseWriter, r *http.Request, channel string) {
	var body clientSendCodeRequest
	if err := httpx.DecodeJSON(w, r, &body, authCodeBodyLimit); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	target, err := validateSendCode(&body, channel)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	if h.codeSender == nil {
		// **不伪造 202**：没有投递驱动时说「已受理」，用户会拿着一个永远收不到
		// 的验证码反复重试，而现场（投递缺口）离用户看到的错误最远。
		h.base.writeError(w, r, errs.New(errs.CodePLTValidationFailed,
			detailCodeSenderUnwired).WithCause(ErrAuthCapabilityUnwired))
		return
	}
	if err := h.codeSender.SendCode(r.Context(), channel, target, strings.TrimSpace(body.Purpose)); err != nil {
		if errors.Is(err, ErrAuthCapabilityUnwired) {
			h.base.writeError(w, r, errs.New(errs.CodePLTValidationFailed,
				detailCodeSenderUnwired).WithCause(err))
			return
		}
		h.base.writeError(w, r, errs.New(errs.CodePLTInternal,
			"验证码发送失败，请稍后重试").WithCause(err))
		return
	}
	httpx.Accepted(w, map[string]string{"status": "accepted"})
}

// validateSendCode 校验发码请求并返回目标值。
func validateSendCode(body *clientSendCodeRequest, channel string) (string, error) {
	purpose := strings.TrimSpace(body.Purpose)
	if purpose == "" {
		return "", invalidField("purpose", "不能为空")
	}
	allowed, ok := sendCodePurposes[channel]
	if !ok {
		return "", invalidField("channel", "只支持 sms / email")
	}
	if !allowed[purpose] {
		return "", invalidField("purpose", "该渠道不支持此用途")
	}
	if channel == ChannelSMS {
		phone := strings.TrimSpace(body.Phone)
		if phone == "" {
			return "", invalidField("phone", "不能为空")
		}
		if err := validatePhoneNumber(phone); err != nil {
			return "", err
		}
		return phone, nil
	}
	email := strings.TrimSpace(body.Email)
	if email == "" {
		return "", invalidField("email", "不能为空")
	}
	if err := validateEmailAddress(email); err != nil {
		return "", err
	}
	return email, nil
}

// captchaConfigDTO 对齐 openapi `CaptchaConfig`（required: enabled, provider）。
type captchaConfigDTO struct {
	Enabled  bool     `json:"enabled"`
	Provider string   `json:"provider"`
	SiteKey  string   `json:"site_key,omitempty"`
	Scenes   []string `json:"scenes,omitempty"`
}

// handleCaptchaConfig 处理 GET /client/auth/captcha/config（公开）。
//
// 未注入 provider 时返回**禁用状态**（enabled=false, provider=none）：
// 这是契约允许的合法值，也是「本部署没有人机验证」的真实表达。
func (h *AuthExtraHandler) handleCaptchaConfig(w http.ResponseWriter, r *http.Request) {
	cfg := &CaptchaConfig{Enabled: false, Provider: "none"}
	if h.captcha != nil {
		got, err := h.captcha.CaptchaConfig(r.Context())
		if err != nil {
			h.base.writeError(w, r, errs.New(errs.CodePLTInternal,
				"读取人机验证配置失败").WithCause(err))
			return
		}
		if got != nil {
			cfg = got
		}
	}
	provider := strings.TrimSpace(cfg.Provider)
	if !cfg.Enabled || provider == "" {
		httpx.WriteJSON(w, http.StatusOK, captchaConfigDTO{
			Enabled: false, Provider: "none", Scenes: []string{},
		})
		return
	}
	scenes := cfg.Scenes
	if scenes == nil {
		scenes = []string{}
	}
	httpx.WriteJSON(w, http.StatusOK, captchaConfigDTO{
		Enabled: true, Provider: provider, SiteKey: cfg.SiteKey, Scenes: scenes,
	})
}

// ── 会员端端点 ──────────────────────────────────────────────────────────

// clientChangePhoneRequest 是换绑手机请求体（openapi clientChangePhone）。
type clientChangePhoneRequest struct {
	Phone    string `json:"phone"`
	Code     string `json:"code"`
	Password string `json:"password"`
}

// handleChangePhone 处理 PATCH /client/auth/me/phone。
func (h *AuthExtraHandler) handleChangePhone(w http.ResponseWriter, r *http.Request) {
	// 换绑需要「当前口令 + 验证码」双凭据，是可被离线/在线爆破的口令校验点，
	// 与登录同口径限流。
	if !h.base.allowAuth(w, r, "client-change-phone") {
		return
	}
	userID, err := h.base.clientUserID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	var body clientChangePhoneRequest
	if derr := httpx.DecodeJSON(w, r, &body, authCodeBodyLimit); derr != nil {
		h.base.writeError(w, r, derr)
		return
	}
	if len(body.Password) > maxPlaintextBytes {
		h.base.writeError(w, r, invalidField("password", "口令过长"))
		return
	}
	user, err := h.auth.ChangePhone(r.Context(), userID, body.Phone, body.Code,
		[]byte(body.Password))
	if err != nil {
		h.writeCodeAuthFailure(w, r, err)
		return
	}
	// 审计只记动作与脱敏后的新值，**不记旧值**（旧值同样是 PII）。
	h.audit(r, ActionSecurityPhoneUpdate, user.ID, "phone="+MaskPhoneNumber(derefString(user.Phone)))
	httpx.NoContent(w)
}

// clientChangeEmailRequest 是换绑邮箱请求体（openapi clientChangeEmail）。
type clientChangeEmailRequest struct {
	Email    string `json:"email"`
	Code     string `json:"code"`
	Password string `json:"password"`
}

// handleChangeEmail 处理 PATCH /client/auth/me/email。
func (h *AuthExtraHandler) handleChangeEmail(w http.ResponseWriter, r *http.Request) {
	// 同 handleChangePhone：口令校验点必须限流。
	if !h.base.allowAuth(w, r, "client-change-email") {
		return
	}
	userID, err := h.base.clientUserID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	var body clientChangeEmailRequest
	if derr := httpx.DecodeJSON(w, r, &body, authCodeBodyLimit); derr != nil {
		h.base.writeError(w, r, derr)
		return
	}
	if len(body.Password) > maxPlaintextBytes {
		h.base.writeError(w, r, invalidField("password", "口令过长"))
		return
	}
	user, err := h.auth.ChangeEmail(r.Context(), userID, body.Email, body.Code,
		[]byte(body.Password))
	if err != nil {
		h.writeCodeAuthFailure(w, r, err)
		return
	}
	h.audit(r, ActionSecurityEmailUpdate, user.ID, "email="+MaskEmail(derefString(user.Email)))
	httpx.NoContent(w)
}

// notificationChannelsDTO 对齐 openapi `NotificationPreferences.channels`。
//
// 三个字段都是 required：缺任一个前端会按 undefined 处理并显示成「关闭」。
type notificationChannelsDTO struct {
	InApp bool `json:"inapp"`
	Email bool `json:"email"`
	SMS   bool `json:"sms"`
}

// notificationChannelsPatch 是 PATCH 请求里的渠道对象。
//
// **三个字段都用指针**：openapi 把它们标成 required，但 DecodeJSON 不强制，
// 若用值类型，「只发 email」的请求会把 inapp / sms 解析成 false，进而被
// 「不能关闭站内信/短信」的校验拒绝——用户明明没碰这两个开关。
// nil 表示「该字段未提供」，合并时沿用当前值。
type notificationChannelsPatch struct {
	InApp *bool `json:"inapp"`
	Email *bool `json:"email"`
	SMS   *bool `json:"sms"`
}

// notificationPreferencesDTO 对齐 openapi `NotificationPreferences`。
type notificationPreferencesDTO struct {
	Channels     notificationChannelsDTO `json:"channels"`
	EventToggles map[string]bool         `json:"event_toggles,omitempty"`
}

// newNotificationPreferencesDTO 把领域偏好映射为响应体（event_toggles 总是完整）。
func newNotificationPreferencesDTO(p *NotificationPreferences) notificationPreferencesDTO {
	dto := notificationPreferencesDTO{
		Channels: notificationChannelsDTO{
			InApp: p.Channels.InApp, Email: p.Channels.Email, SMS: p.Channels.SMS,
		},
		EventToggles: make(map[string]bool, len(notificationToggleColumns)),
	}
	for _, t := range notificationToggleColumns {
		dto.EventToggles[t.key] = p.EventToggles[t.key]
	}
	return dto
}

// handleGetNotificationPreferences 处理 GET /client/auth/me/notification_preferences。
func (h *AuthExtraHandler) handleGetNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	userID, err := h.base.clientUserID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	prefs, err := h.prefs.GetPreferences(r.Context(), userID)
	if err != nil {
		h.writeStoreFailure(w, r, err, "读取通知偏好失败")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newNotificationPreferencesDTO(prefs))
}

// clientUpdateNotificationPreferencesRequest 是通知偏好更新体。
//
// 与 openapi `NotificationPreferences` 同形。EventToggles 用 map（缺失与空对象
// 都表示「不改事件开关」），channels 用指针字段（见 notificationChannelsPatch）。
type clientUpdateNotificationPreferencesRequest struct {
	Channels     *notificationChannelsPatch `json:"channels,omitempty"`
	EventToggles map[string]bool            `json:"event_toggles,omitempty"`
}

// handleUpdateNotificationPreferences 处理 PATCH /client/auth/me/notification_preferences。
//
// 两步：读当前偏好 → 合并请求 → 全量写回。读-改-写在这里安全，因为
// 「通知偏好」是低冲突的个人设置，且写的是完整快照（不会覆盖成半份）。
func (h *AuthExtraHandler) handleUpdateNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	userID, err := h.base.clientUserID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	var body clientUpdateNotificationPreferencesRequest
	if derr := httpx.DecodeJSON(w, r, &body, authShortBodyLimit); derr != nil {
		h.base.writeError(w, r, derr)
		return
	}
	// 先校验请求形状（未知事件键 / 试图关掉站内信与短信），再读库：
	// 非法请求不该产生一次 DB 往返。
	overrides, verr := parsePreferencePatch(&body)
	if verr != nil {
		h.base.writeError(w, r, verr)
		return
	}

	current, err := h.prefs.GetPreferences(r.Context(), userID)
	if err != nil {
		h.writeStoreFailure(w, r, err, "读取通知偏好失败")
		return
	}
	merged := current.Clone()
	for k, v := range overrides {
		merged.EventToggles[k] = v
	}
	// 渠道总开关与事件开关必须自洽：email 渠道的开关就是 login_email 事件。
	merged.Channels = DeriveNotificationChannels(merged.EventToggles[ToggleLoginEmail])

	if err := h.prefs.UpdatePreferences(r.Context(), userID, merged, h.clock()); err != nil {
		h.writeStoreFailure(w, r, err, "保存通知偏好失败")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newNotificationPreferencesDTO(&merged))
}

// parsePreferencePatch 校验并展开 PATCH 请求。
//
// 拒绝的四类输入（都是「假装成功」会埋雷的）：
//   - 未知事件键：静默丢弃会让用户以为设置生效；
//   - 显式 inapp=false：没有用户级站内信开关（存储里不存在这一列）；
//   - 显式 sms=false：验证码与安全短信不受偏好控制；
//   - channels.email 与 event_toggles.login_email 同时给出且矛盾。
//
// 未提供的字段一律**沿用当前值**（见 handler 的合并逻辑），因此
// `{"channels":{"email":false}}` 不会连带把 inapp / sms 判成 false。
func parsePreferencePatch(body *clientUpdateNotificationPreferencesRequest) (map[string]bool, error) {
	known := make(map[string]struct{}, len(notificationToggleColumns))
	for _, t := range notificationToggleColumns {
		known[t.key] = struct{}{}
	}
	overrides := make(map[string]bool, len(body.EventToggles))
	for k, v := range body.EventToggles {
		if _, ok := known[k]; !ok {
			return nil, invalidField("event_toggles", "包含未知的事件键")
		}
		overrides[k] = v
	}
	if body.Channels != nil {
		if body.Channels.InApp != nil && !*body.Channels.InApp {
			return nil, invalidField("channels.inapp",
				"站内消息无法关闭（本系统没有该开关）")
		}
		if body.Channels.SMS != nil && !*body.Channels.SMS {
			return nil, invalidField("channels.sms",
				"短信渠道无法关闭（验证码与安全提醒依赖它）")
		}
		if body.Channels.Email != nil {
			emailToggle := *body.Channels.Email
			if prev, ok := overrides[ToggleLoginEmail]; ok && prev != emailToggle {
				return nil, invalidField("channels.email",
					"与 event_toggles.login_email 冲突")
			}
			overrides[ToggleLoginEmail] = emailToggle
		}
	}
	if len(overrides) == 0 {
		return nil, invalidField("body", "至少提供一个可修改字段")
	}
	return overrides, nil
}

// alipayAccountDTO 对齐 openapi `AlipayAccount`。
//
// 三个字段都可能为 null：未绑定时 account / real_name_masked / updated_at
// 都是 nil，verified 是 false。**永不回明文账号**。
type alipayAccountDTO struct {
	Account        *string `json:"account"`
	RealNameMasked *string `json:"real_name_masked"`
	Verified       bool    `json:"verified"`
	UpdatedAt      *string `json:"updated_at"`
}

// newAlipayAccountDTO 把脱敏视图映射为响应体。
func newAlipayAccountDTO(v AlipayAccountView) alipayAccountDTO {
	dto := alipayAccountDTO{Verified: v.Verified, UpdatedAt: optTimeValue(v.UpdatedAt)}
	if v.AccountMasked != "" {
		masked := v.AccountMasked
		dto.Account = &masked
	}
	if v.RealNameMasked != "" {
		masked := v.RealNameMasked
		dto.RealNameMasked = &masked
	}
	return dto
}

// handleGetAlipayAccount 处理 GET /client/auth/me/alipay_account。
func (h *AuthExtraHandler) handleGetAlipayAccount(w http.ResponseWriter, r *http.Request) {
	userID, err := h.base.clientUserID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	acct, err := h.alipay.GetAlipayAccount(r.Context(), userID)
	if err != nil {
		h.writeStoreFailure(w, r, err, "读取支付宝账号失败")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAlipayAccountDTO(NewAlipayAccountView(acct)))
}

// clientUpdateAlipayAccountRequest 是支付宝账号更新体。
//
// 与 openapi `AlipayAccount` **同形**：客户端可能把 GET 的响应原样回传，
// 因此 response-only 的三个字段（real_name_masked / verified / updated_at）
// 必须被接受，但**全部忽略**——特别是 real_name_masked，把它写回姓名列
// 等于用 `张*` 覆盖真实姓名（数据损坏）。
type clientUpdateAlipayAccountRequest struct {
	Account         *string `json:"account,omitempty"`
	CurrentPassword string  `json:"current_password,omitempty"`
	RealNameMasked  *string `json:"real_name_masked,omitempty"`
	Verified        *bool   `json:"verified,omitempty"`
	UpdatedAt       *string `json:"updated_at,omitempty"`
}

// handleUpdateAlipayAccount 处理 PATCH /client/auth/me/alipay_account。
//
// # 必须二次验证（第 1 道审查 B-5）
//
// 支付宝账号是**资金打款目标**：改掉它，后续退款就打到别人账上。
// 只凭一个有效 access token 就能改，等于把「偷到会话」升级成「偷走退款」。
// 契约 `AlipayAccountUpdate` 已把二次验证因子加入请求体，此处强制校验。
//
// 当前校验 `current_password`（不依赖发码链路）。验证码因子待
// `purpose=bind_alipay` 的发码能力落地后叠加。
func (h *AuthExtraHandler) handleUpdateAlipayAccount(w http.ResponseWriter, r *http.Request) {
	userID, err := h.base.clientUserID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	var body clientUpdateAlipayAccountRequest
	if derr := httpx.DecodeJSON(w, r, &body, authShortBodyLimit); derr != nil {
		h.base.writeError(w, r, derr)
		return
	}
	// **先校验二次验证因子，再校验账号格式**：
	// 反过来的话，攻击者能拿「格式错误 vs 通过校验」的差异探测出
	// 「这个 session 已经通过了口令校验」——虽然信息量很小，
	// 但没有理由把顺序做成先验证目标值。
	if verr := h.auth.VerifyAlipayChangeCredentials(r.Context(), userID,
		[]byte(body.CurrentPassword)); verr != nil {
		h.base.writeError(w, r, verr)
		return
	}
	if body.Account == nil {
		h.base.writeError(w, r, invalidField("account", "不能为空"))
		return
	}
	account := strings.TrimSpace(*body.Account)
	if verr := validateAlipayAccount(account); verr != nil {
		h.base.writeError(w, r, verr)
		return
	}
	now := h.clock()
	if err := h.alipay.UpdateAlipayAccount(r.Context(), userID, account, now); err != nil {
		h.writeStoreFailure(w, r, err, "保存支付宝账号失败")
		return
	}
	h.audit(r, ActionSecurityAlipayUpdate, userID, "account="+MaskAccount(account))

	acct, err := h.alipay.GetAlipayAccount(r.Context(), userID)
	if err != nil {
		h.writeStoreFailure(w, r, err, "读取支付宝账号失败")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAlipayAccountDTO(NewAlipayAccountView(acct)))
}

// maxAlipayAccountRunes 对齐 identity_users.alipay_account 的 VARCHAR(254)。
const maxAlipayAccountRunes = 254

// validateAlipayAccount 校验收款账号：手机号或邮箱二选一。
//
// 只接受这两种形态：支付宝账号理论上还支持淘宝会员名，但旧系统提现打款
// 只按手机号/邮箱匹配（ReferralService 的 account_no 用法），收窄能挡掉
// 明显的脏数据；需要放宽时改这一处即可。
func validateAlipayAccount(account string) error {
	if account == "" {
		return invalidField("account", "不能为空")
	}
	if utf8.RuneCountInString(account) > maxAlipayAccountRunes {
		return invalidField("account", "长度超出上限")
	}
	if strings.Contains(account, "@") {
		if err := validateEmailAddress(account); err != nil {
			return invalidField("account", "支付宝账号格式不正确")
		}
		return nil
	}
	if err := validatePhoneNumber(account); err != nil {
		return invalidField("account", "支付宝账号必须是手机号或邮箱")
	}
	return nil
}

// ── 内部工具 ────────────────────────────────────────────────────────────

// writeCodeAuthFailure 是验证码相关端点的错误出口。
//
// 只做一件事：把「验证码无效」的语义固化在 422 + 固定 detail 上（防枚举）。
// 其余错误（口令错、账号禁用、仓储故障）原样交给 writeError。
func (h *AuthExtraHandler) writeCodeAuthFailure(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrVerificationCodeInvalid) {
		h.base.writeError(w, r, codeVerificationError(err))
		return
	}
	h.base.writeError(w, r, err)
}

// writeStoreFailure 把仓储层的「不存在」映射为 404，其余归一为 500。
//
// 不把 err 的文本放进 detail：仓储错误可能带表名/列名（实现细节）。
func (h *AuthExtraHandler) writeStoreFailure(w http.ResponseWriter, r *http.Request,
	err error, detail string) {
	if errors.Is(err, ErrUserNotFound) {
		h.base.writeError(w, r,
			errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err))
		return
	}
	h.base.writeError(w, r, errs.New(errs.CodePLTInternal, detail).WithCause(err))
}

// writeLoginTokens 写出 TokenPair（含可选的 refresh_token）。
//
// location 非空时按 201 + Location 输出（注册）；否则按 200 输出（登录）。
func (h *AuthExtraHandler) writeLoginTokens(w http.ResponseWriter, r *http.Request,
	user *User, status int, location string) {
	token, err := h.base.issueToken(user.ID, authz.TypClient, nil)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	var refresh *RefreshToken
	if h.refreshTokens != nil {
		rt, rerr := h.refreshTokens.IssueRefreshToken(r.Context(),
			idString(user.ID), h.clock())
		if rerr != nil {
			// 刷新令牌签不出来时**不降级**为「只有 access token」：
			// 客户端会把「有 refresh 字段的契约」当成可靠续期渠道，
			// 静默缺字段只会在 15 分钟后变成一次莫名其妙的 401。
			h.base.writeError(w, r,
				errs.New(errs.CodePLTInternal, "签发刷新令牌失败").WithCause(rerr))
			return
		}
		refresh = rt
	}
	dto := newTokenPairDTO(token, refresh)
	if location != "" {
		httpx.Created(w, location, dto)
		return
	}
	httpx.WriteJSON(w, status, dto)
}

// tokenPairDTO 对齐 openapi `TokenPair`。
//
// refresh_token 带 omitempty：未注入 RefreshTokens 时字段缺省（契约里它可选）。
type tokenPairDTO struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
}

// newTokenPairDTO 映射签发结果。
func newTokenPairDTO(t *authz.IssuedToken, refresh *RefreshToken) tokenPairDTO {
	dto := tokenPairDTO{
		AccessToken: t.Value,
		TokenType:   labelTokenBearer,
		ExpiresIn:   tokenExpiresIn(t.Claims),
	}
	if refresh != nil {
		dto.RefreshToken = refresh.Value
	}
	return dto
}

// audit 写一条安全审计；未接入审计时以 WARN 显式告警（不静默吞掉）。
//
// 审计失败**不影响**业务结论：这些操作已经落库，把「审计写失败」报成 500
// 会让用户以为操作没生效而重复提交（例如重复注册）。
func (h *AuthExtraHandler) audit(r *http.Request, action string, userID uint64, detail string) {
	if h.auditor == nil {
		// 未接入审计时，至少让日志能回答两个问题：
		//   「是谁」「做了什么」。缺 user_id 的告警在生产上无法追查——
		//   而这正是审计未接线的降级期最需要的信息。
		slog.WarnContext(r.Context(), "identity: 安全审计未接入，事件未落库",
			slog.String("action", action),
			slog.String("user_id", strconv.FormatUint(userID, 10)),
			slog.String("detail", detail),
			slog.String("request_id", errs.RequestIDFromContext(r.Context())))
		return
	}
	env := loginEnvFrom(r)
	ev := &AuthSecurityEvent{
		Action:   action,
		UserID:   userID,
		ClientIP: env.ClientIP,
		Browser:  env.Browser,
		Detail:   detail,
		At:       h.clock().UTC(),
	}
	if err := h.auditor.RecordAuthSecurity(r.Context(), ev); err != nil {
		slog.ErrorContext(r.Context(), "identity: 安全审计写入失败",
			slog.String("action", action),
			slog.String("request_id", errs.RequestIDFromContext(r.Context())),
			slog.String("error", err.Error()))
	}
}

// derefString 解引用可空字符串；nil 返回空串。
func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// 编译期断言：HMACRefreshTokenCodec 满足本文件声明的编解码契约。
var _ RefreshTokenCodec = (*HMACRefreshTokenCodec)(nil)

// TODO REFRESH-ATOMIC：轮换的「查撤销 + 作废旧 jti」是两次存储往返，
// 极端并发下同一刷新令牌可能换出两组新令牌。原子化需要在 RefreshRevoker
// 的存储实现里提供 SETNX 语义（「首次作废成功才算数」），届时 Rotate 改为
// 「先作废、后签发」，并在作废失败（已被他人作废）时返回 401。
//
// TODO ALIPAY-REAUTH：openapi `clientUpdateAlipayAccount` 的请求体是
// `AlipayAccount`，**没有验证因子字段**，但契约描述要求「修改需二次验证」。
// 当前实现只写审计不校验因子；补齐需要契约增加 password / code 字段。
//
// TODO ALIPAY-REAL-NAME：`identity_users.alipay_real_name` 是提现打款的收款人
// 姓名，新契约没有明文姓名字段，因此会员端无法写入它。提现链路必须容忍该列
// 为空（或由实名流程回填），否则「填了账号却打不了款」会在提现时才暴露。
//
// TODO REFRESH-LOGIN：口令登录（http.go 的 handleClientLogin）只签发 access
// token，其 TokenPair 不含 refresh_token。验证码登录与注册已带刷新令牌；
// 口令登录需要在 http.go 里补一次 RefreshTokenCodec 调用（本批次该文件只读）。
