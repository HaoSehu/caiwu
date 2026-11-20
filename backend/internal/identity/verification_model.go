// verification_model.go —— 会员实名认证（verification）的领域模型。
//
// 本文件只有纯数据与不变量，**不做 I/O**：
//
//	VerificationProfile   当前会员的实名快照（GET /client/verification）
//	VerificationFeeConfig 认证收费配置（GET /client/verification/fee_config）
//	VerificationSession   一次认证会话与它的七态状态机
//
// # 两条安全红线（在类型层面落地，而不是靠注释）
//
//  1. **证件号明文永不入库、永不进日志、永不回前端**。会话表只存提交时
//     计算好的掩码（`identity_verification_sessions.real_name_masked` /
//     `id_number_masked`）；当前 Go 侧没有解密设施，`identity_users.id_card_encrypted`
//     只能当作「已提交过」的存在性标记，不能当明文回显（见 admin_ops.go 同款注释）。
//  2. **越权访问与不存在同形**：会话查询/重启/关闭一律以 `(user_id, id)`
//     为条件，0 行即「不存在」，由 HTTP 层映射为 404。**不得**先查后判归属——
//     那会多出一个「存在但不是你的」分支，最终被写成 403 而泄露存在性。
//
// # 状态机
//
//	created → redirecting → pending → approved / rejected
//	created / redirecting / pending → expired
//	created / redirecting / pending → closed
//
// approved / rejected / expired / closed 是终态，不得再迁移；
// 重启（restart）**不**翻转旧会话状态，而是新建一条会话（见 verification_service.go）。
package identity

import (
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// VerificationSessionStatus 是认证会话状态。
//
// 与 openapi `VerificationSession.status` 的七个枚举值逐字一致；
// 与 `identity_verification_sessions.status` 的 CHECK 闭集一致。
type VerificationSessionStatus string

// 会话状态取值。
const (
	// SessionCreated 已创建（尚未向渠道发起或尚未生成跳转地址）
	SessionCreated VerificationSessionStatus = "created"
	// SessionRedirecting 已生成跳转地址，等待用户在渠道页完成认证
	SessionRedirecting VerificationSessionStatus = "redirecting"
	// SessionPending 渠道已受理，等待异步结果
	SessionPending VerificationSessionStatus = "pending"
	// SessionApproved 已通过（终态）
	SessionApproved VerificationSessionStatus = "approved"
	// SessionRejected 已驳回（终态）
	SessionRejected VerificationSessionStatus = "rejected"
	// SessionExpired 已过期（终态）
	SessionExpired VerificationSessionStatus = "expired"
	// SessionClosed 用户主动关闭（终态）
	SessionClosed VerificationSessionStatus = "closed"
)

// sessionStatuses 是状态闭集。
var sessionStatuses = map[VerificationSessionStatus]struct{}{
	SessionCreated: {}, SessionRedirecting: {}, SessionPending: {},
	SessionApproved: {}, SessionRejected: {}, SessionExpired: {}, SessionClosed: {},
}

// Valid 报告状态是否属于闭集。
func (s VerificationSessionStatus) Valid() bool { _, ok := sessionStatuses[s]; return ok }

// Terminal 报告是否为终态（不可再推进）。
func (s VerificationSessionStatus) Terminal() bool {
	switch s {
	case SessionApproved, SessionRejected, SessionExpired, SessionClosed:
		return true
	case SessionCreated, SessionRedirecting, SessionPending:
		return false
	}
	return false
}

// CanClose 报告当前状态是否允许用户主动关闭。
//
// 终态不可关闭：对已通过的会话「关闭」会让「认证结果」与「会话状态」
// 互相矛盾，前端无从判断到底认没认证成功。
func (s VerificationSessionStatus) CanClose() bool {
	switch s {
	case SessionCreated, SessionRedirecting, SessionPending:
		return true
	case SessionApproved, SessionRejected, SessionExpired, SessionClosed:
		return false
	}
	return false
}

// CanRestart 报告当前状态是否允许重启。
//
// 只允许从**失败**或**已关闭/已过期**重启：进行中的会话重启会留下两条
// 同时 pending 的会话，回调到达时无法判断该写哪一条。
//
// 已通过的会话由服务层在更早一步拒绝（「已完成实名认证」），语义比
// 「会话不可重启」更准确；这里仍把它判为不可重启，避免绕过服务层直接调用时出错。
func (s VerificationSessionStatus) CanRestart() bool {
	switch s {
	case SessionRejected, SessionClosed, SessionExpired:
		return true
	case SessionCreated, SessionRedirecting, SessionPending, SessionApproved:
		return false
	}
	return false
}

// VerificationSession 是一次实名认证会话。
//
// **不含证件号明文**：只有掩码。金额一律 int64 分。
type VerificationSession struct {
	ID     uint64
	UserID uint64
	// CustomerType 是提交时的客户类型快照（个人 / 企业）。
	CustomerType CustomerType
	// RealNameMasked / IDNumberMasked 是提交时算好的掩码，**明文不落库**。
	RealNameMasked string
	IDNumberMasked string
	CompanyName    string
	ContactPhone   string
	Status         VerificationSessionStatus
	Provider       string
	// ProviderRef 是渠道侧会话 ID（如 certify_id），排障用。
	ProviderRef *string
	RedirectURL *string
	// FeeCents 是本次认证的费用（分）；0 表示免费。
	FeeCents int64
	// InvoiceID 是收费生成的账单（billing 域），只存 ID。
	InvoiceID    *uint64
	RejectReason *string
	// IdempotencyKey 是创建时的幂等键；nil 表示该路径不要求幂等（如重启）。
	IdempotencyKey *string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	FinishedAt     *time.Time
}

// Validate 校验会话行的结构合法性（入口与回读共用）。
func (s *VerificationSession) Validate() error {
	if s == nil {
		return errs.New(errs.CodePLTValidationFailed, "认证会话不能为 nil")
	}
	if s.ID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "认证会话 ID 不能为 0")
	}
	if s.UserID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "认证会话的会员 ID 不能为 0")
	}
	if !s.CustomerType.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "认证会话的 customer_type 非法：%q", s.CustomerType)
	}
	if !s.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "认证会话状态非法：%q", s.Status)
	}
	if s.FeeCents < 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "认证费用不能为负：%d 分", s.FeeCents)
	}
	if s.Status.Terminal() && s.FinishedAt == nil {
		return errs.Newf(errs.CodePLTValidationFailed,
			"认证会话 %d 已是终态 %q 但没有完成时间（数据损坏）", s.ID, s.Status)
	}
	return nil
}

// VerificationProfile 是会员当前实名状态的**脱敏**快照。
//
// 用于 GET /client/verification。姓名的脱敏值来自认证会话（提交时算好）；
// 没有会话的老用户只能拿到 nil —— 当前无解密设施，不能从密文推导掩码。
type VerificationProfile struct {
	Verified bool
	// CustomerType 是会员的客户类型（personal / enterprise / channel）。
	CustomerType CustomerType
	// RealNameMasked / IDNumberMasked 为 nil 表示「无可用掩码」。
	RealNameMasked *string
	IDNumberMasked *string
	CompanyName    *string
	VerifiedAt     *time.Time
	// LatestSessionID 是最近一次认证会话的 ID；nil 表示从未发起过。
	LatestSessionID *uint64
}

// VerificationFeeConfig 是认证收费配置（GET /client/verification/fee_config）。
//
// **金额一律 int64 分**。旧系统用 float（retry_fee / amount 为元），
// 迁移到 Go 后必须在读配置时一次性换算成分，禁止把 float 透传到响应。
type VerificationFeeConfig struct {
	// FeeCents 是每次认证的费用（分）；0 表示免费。
	FeeCents int64
	// Currency 固定 CNY（openapi const）。
	Currency string
	// FreeQuota 是免费次数（0 表示无免费额度）。
	FreeQuota int
	// Provider 是当前启用的认证服务商标识；空串表示未配置。
	Provider string
}

// Validate 校验收费配置的不变量。
func (c *VerificationFeeConfig) Validate() error {
	if c == nil {
		return errs.New(errs.CodePLTValidationFailed, "认证收费配置不能为 nil")
	}
	if c.FeeCents < 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "认证费用不能为负：%d 分", c.FeeCents)
	}
	if c.FreeQuota < 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "免费次数不能为负：%d", c.FreeQuota)
	}
	if c.Currency == "" {
		return errs.New(errs.CodePLTValidationFailed, "认证收费配置缺少币种")
	}
	return nil
}

// 会话创建请求的字段上限（与 openapi clientCreateVerificationSession 对齐）。
//
// 全部按 **rune** 计数：中文姓名按字符计，否则 22 个汉字就会被误拒。
const (
	maxVerificationRealNameRunes  = 64  // real_name.maxLength
	maxVerificationIDNumberRunes  = 64  // id_number.maxLength
	maxVerificationCompanyRunes   = 128 // company_name.maxLength
	maxVerificationPhoneRunes     = 32  // contact_phone 无 maxLength，按 E.164 留足余量
	minVerificationRealNameRunes  = 1
	minVerificationIDNumberRunes  = 6   // 下限只拦「明显为空/占位」，真实校验由渠道完成
	maxVerificationProviderIDRune = 100 // 对齐 provider_ref 列宽
)

// CreateVerificationSessionInput 是创建认证会话的领域入参。
//
// **不含 UserID 字段**：用户身份只来自 claims，由服务方法显式传参。
// 请求体里即便带了 user_id 也会被 HTTP 层以未知字段拒绝（DecodeJSON 禁止未知字段）。
type CreateVerificationSessionInput struct {
	CustomerType CustomerType
	// RealName / IDNumber 是**明文**，只在内存里用于计算掩码与渠道对接，
	// 落库前必须经 [MaskRealName] / [MaskIDNumber] 处理。
	RealName     string
	IDNumber     string
	CompanyName  string
	ContactPhone string
	// IdempotencyKey 由 HTTP 层从 Idempotency-Key 头解析并校验格式。
	IdempotencyKey string
}

// Validate 校验创建请求。
//
// 校验顺序固定为「类型 → 长度 → 业务联动」，让 422 的字段清单稳定可预期。
func (in *CreateVerificationSessionInput) Validate() error {
	if in == nil {
		return errs.New(errs.CodePLTValidationFailed, "创建认证会话的入参不能为 nil")
	}
	if !in.CustomerType.Valid() || in.CustomerType == CustomerChannel {
		return errs.Newf(errs.CodePLTValidationFailed,
			"customer_type 只支持 personal / enterprise：%q", in.CustomerType)
	}

	realName := strings.TrimSpace(in.RealName)
	if n := utf8.RuneCountInString(realName); n < minVerificationRealNameRunes {
		return errs.New(errs.CodePLTValidationFailed, "real_name 不能为空").
			WithFields(errs.FieldError{Field: "real_name", Message: "不能为空"})
	} else if n > maxVerificationRealNameRunes {
		return errs.Newf(errs.CodePLTValidationFailed, "real_name 超长（上限 %d）", maxVerificationRealNameRunes).
			WithFields(errs.FieldError{Field: "real_name", Message: "长度超出上限"})
	}

	idNumber := strings.TrimSpace(in.IDNumber)
	if n := utf8.RuneCountInString(idNumber); n < minVerificationIDNumberRunes {
		return errs.New(errs.CodePLTValidationFailed, "id_number 不能为空或过短").
			WithFields(errs.FieldError{Field: "id_number", Message: "不能为空或过短"})
	} else if n > maxVerificationIDNumberRunes {
		return errs.Newf(errs.CodePLTValidationFailed, "id_number 超长（上限 %d）", maxVerificationIDNumberRunes).
			WithFields(errs.FieldError{Field: "id_number", Message: "长度超出上限"})
	}

	if n := utf8.RuneCountInString(in.CompanyName); n > maxVerificationCompanyRunes {
		return errs.Newf(errs.CodePLTValidationFailed, "company_name 超长（上限 %d）", maxVerificationCompanyRunes).
			WithFields(errs.FieldError{Field: "company_name", Message: "长度超出上限"})
	}
	if n := utf8.RuneCountInString(in.ContactPhone); n > maxVerificationPhoneRunes {
		return errs.Newf(errs.CodePLTValidationFailed, "contact_phone 超长（上限 %d）", maxVerificationPhoneRunes).
			WithFields(errs.FieldError{Field: "contact_phone", Message: "长度超出上限"})
	}

	// 企业实名必须有企业名称：否则渠道无法完成企业核验，
	// 用户付了费也一定失败。放在这里拦，比等渠道回调失败后再退款便宜得多。
	if in.CustomerType == CustomerEnterprise && strings.TrimSpace(in.CompanyName) == "" {
		return errs.New(errs.CodePLTValidationFailed, "企业实名必须提供 company_name").
			WithFields(errs.FieldError{Field: "company_name", Message: "企业实名必填"})
	}
	return nil
}

// MaskRealName 计算姓名的脱敏形式：首尾各留 1 字，中间按字符数补 `*`。
//
//	"张三"       → "张*"
//	"欧阳修文"   → "欧**文"
//	"李"         → "*"
//	""           → ""
//
// 与旧系统 maskName（VerificationService.php:845-857）同口径：
// 单字姓名整体打码，避免「只留 1 字」在单字姓名上等于泄露全名。
func MaskRealName(name string) string {
	name = strings.TrimSpace(name)
	runes := []rune(name)
	switch len(runes) {
	case 0:
		return ""
	case 1:
		return "*"
	case 2:
		return string(runes[0]) + "*"
	default:
		return string(runes[0]) + strings.Repeat("*", len(runes)-2) + string(runes[len(runes)-1])
	}
}

// MaskIDNumber 计算证件号的脱敏形式：保留前 4 后 4，中间按字符数补 `*`。
//
//	"110101199001011234" → "1101**********1234"
//
// 长度不足 8 位时整体打码（与旧系统 maskIdCard 同口径）：
// 少于 8 位时「前 4 后 4」会覆盖全部字符，等于没脱敏。
func MaskIDNumber(id string) string {
	id = strings.TrimSpace(id)
	runes := []rune(id)
	n := len(runes)
	if n == 0 {
		return ""
	}
	if n < 8 {
		return strings.Repeat("*", n)
	}
	return string(runes[:4]) + strings.Repeat("*", n-8) + string(runes[n-4:])
}
