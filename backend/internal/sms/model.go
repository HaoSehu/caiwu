package sms

// 本文件是 sms 域的**领域模型基础**（纯数据、状态枚举与不变量）。
//
// # 域边界
//
// 不 import 其它业务域（finance / billing / identity …），只依赖标准库与
// `internal/platform`。跨域引用一律「只存 ID」：
//   - `user_id` → identity_users.id
//   - `pricing_rule_id` → sms_pricing_rules.id（域内表，这里只存 ID）
//   - 现金余额由装配层注入的 `BalanceReader` 读取（finance 域的读数），
//     本域不 import finance。
//
// # 状态值域的唯一真源
//
// 枚举值**逐字取自** `db/migrations/000019_sms.up.sql` 的列注释：
//
//	sms_accounts.status          active / suspended
//	sms_accounts.billing_status  ok / insufficient
//	sms_signatures.status        draft / pending / approved / rejected / offline
//
// 其中 `pending` 与 `api/openapi.yaml` 的 `SmsReviewStatus`（`pending_review`）
// 不一致。处理方式与 content 域「契约漂移」先例一致：**领域模型保留库值**，
// 由 DTO 层显式做一次映射（`SignatureStatus.ContractValue`），而不是让库值
// 迁就契约、或让两个拼写同时出现在领域里。契约的 `billing_status` 枚举
// （active / suspended / observation）与库里的 ok / insufficient 也不是同一
// 语义——见 `AccountOverview` 的 TODO(contract)。
//
// # 脱敏
//
// 手机号最多只以 `138****5678` 形式出现。`MaskPhone` 是唯一的脱敏实现，
// 适配器读 `identity_users.phone_masked` 后仍会再过一次它：脱敏列一旦被
// 脏数据写入完整号码，这里就是最后一道闸。
//
// # 金额
//
// 本域只有两处金额：`price_per_message_cents`（分/条）与 `balance_cents`
// （现金余额，分）。一律 `int64`，禁 float；与资源包的「条数」是两套量纲，
// 任何把两者相加/相比的代码都是错的。

import (
	"errors"
	"strings"
	"time"
)

// ─────────────────────────────────────────────────────────────
// 状态枚举
// ─────────────────────────────────────────────────────────────

// AccountStatus 是租户短信账户的状态（`sms_accounts.status`）。
type AccountStatus string

const (
	// AccountStatusActive 正常。
	AccountStatusActive AccountStatus = "active"
	// AccountStatusSuspended 停用。
	AccountStatusSuspended AccountStatus = "suspended"
)

// Valid 报告状态是否是库注释登记过的取值。
//
// 未知值不会被静默折叠：调用方（适配器）对未知值原样透传，
// 由展示层决定如何呈现——把脏数据猜成某个合法状态会让排障失去线索。
func (s AccountStatus) Valid() bool {
	switch s {
	case AccountStatusActive, AccountStatusSuspended:
		return true
	default:
		return false
	}
}

// BillingStatus 是计费状态（`sms_accounts.billing_status`）。
type BillingStatus string

const (
	// BillingStatusOK 正常。
	BillingStatusOK BillingStatus = "ok"
	// BillingStatusInsufficient 欠费。
	BillingStatusInsufficient BillingStatus = "insufficient"
)

// Valid 报告计费状态是否是库注释登记过的取值。
func (s BillingStatus) Valid() bool {
	switch s {
	case BillingStatusOK, BillingStatusInsufficient:
		return true
	default:
		return false
	}
}

// SignatureStatus 是签名的平台侧状态（`sms_signatures.status`）。
//
// 状态机（不可跳级，见旧库 SmsSignatureService 的文件头注释）：
//
//	draft ──submit──▶ pending ──通过──▶ approved ──下线──▶ offline（终态）
//	                     └──驳回──▶ rejected ──重新提交──▶ pending
//
// 修改名称/内容必须把状态打回 `pending` 并清空审核记录——否则改完名还能
// 拿旧审核结论发送（C-SMS-004）。
type SignatureStatus string

const (
	// SignatureDraft 草稿。
	SignatureDraft SignatureStatus = "draft"
	// SignaturePending 审核中（契约里叫 `pending_review`）。
	SignaturePending SignatureStatus = "pending"
	// SignatureApproved 审核通过。
	SignatureApproved SignatureStatus = "approved"
	// SignatureRejected 驳回。
	SignatureRejected SignatureStatus = "rejected"
	// SignatureOffline 已下线（终态，只能新建）。
	SignatureOffline SignatureStatus = "offline"
)

// Valid 报告状态是否是库注释登记过的取值。
func (s SignatureStatus) Valid() bool {
	switch s {
	case SignatureDraft, SignaturePending, SignatureApproved, SignatureRejected, SignatureOffline:
		return true
	default:
		return false
	}
}

// ContractValue 把库值映射为 `api/openapi.yaml` 的 `SmsReviewStatus`。
//
// 唯一不一致的是 pending → pending_review；其余逐字相同。未知值原样透传
// （与 resources 包的 `packageSourceCode` 同一策略）：历史数据可能有契约外
// 的状态，折叠成某个合法值会让「这条签名到底怎么了」不可解释。
func (s SignatureStatus) ContractValue() string {
	if s == SignaturePending {
		return "pending_review"
	}
	return string(s)
}

// ParseSignatureStatus 解析查询参数里的状态过滤值。
//
// 同时接受契约值（`pending_review`）与库值（`pending`）：前端按契约传参，
// 而运维脚本/旧控制台按库值传参；两者都映射到同一个领域状态，不做静默忽略。
func ParseSignatureStatus(raw string) (SignatureStatus, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "draft":
		return SignatureDraft, nil
	case "pending", "pending_review":
		return SignaturePending, nil
	case "approved":
		return SignatureApproved, nil
	case "rejected":
		return SignatureRejected, nil
	case "offline":
		return SignatureOffline, nil
	default:
		return "", errInvalidSignatureStatus
	}
}

// errInvalidSignatureStatus 表示状态过滤值不在闭集内。
var errInvalidSignatureStatus = errors.New("sms: 未登记的签名状态")

// ─────────────────────────────────────────────────────────────
// 领域错误
// ─────────────────────────────────────────────────────────────

// ErrAccountNotFound 表示该租户尚未开通短信账户。
//
// 这是**正常业务状态**（未购买/未开通），不是服务端故障：
// handler 映射为 404，响应里说明「尚未开通」，而不是伪造一个 0 余额账户。
var ErrAccountNotFound = errors.New("sms: 短信账户不存在")

// ErrSignatureNotFound 表示签名不存在**或不属于当前租户**。
//
// 两种情形刻意共用一个哨兵并一律映射 404：若用 403 区分，
// 攻击者就能凭状态码枚举他人签名主键是否存在。
var ErrSignatureNotFound = errors.New("sms: 签名不存在")

// ─────────────────────────────────────────────────────────────
// 聚合
// ─────────────────────────────────────────────────────────────

// Account 是租户短信账户（`sms_accounts` 的领域视图）。
//
// 只承载账户本身的配置；「还剩多少条」「本月用了多少」是**读时聚合**，
// 由 `AccountService.Overview` 组合 `AccountOverview`，不放进本结构——
// 账户行里没有这些列，放进来会让人误以为可以随手写回。
type Account struct {
	ID          uint64
	UserID      uint64
	Status      AccountStatus
	PaygEnabled bool
	// BillingStatus 计费状态：ok / insufficient。
	BillingStatus BillingStatus
	// PricingRuleID 绑定的租户专属单价规则；nil = 用全局阶梯。
	PricingRuleID *uint64
	// AllowChannelChoice 是否允许租户自选通道（默认关闭）。
	AllowChannelChoice bool
	// AllowTemplateSubmit 是否允许提交模板；nil = 跟随平台开关。
	AllowTemplateSubmit *bool
	// ObservationUntil 智能检查观察期截止；nil = 无观察期。
	ObservationUntil *time.Time
	// NotifyEmail 用量异常提醒收件邮箱。**PII：绝不进任何响应**，
	// 该列只允许在本域内部用于发送提醒。
	NotifyEmail string
	// CreatedAt 账户创建时间；库列可空，nil 表示历史行没有值。
	CreatedAt *time.Time
}

// PackageSummary 是资源包余量的聚合读数（由仓储一次聚合查询算出）。
//
// 这是**条数**，不是金额。
type PackageSummary struct {
	// AvailableRemaining 未过期且仍有剩余的条数之和（FEFO 口径：
	// 只按 `expires_at` 判断可用性，不看 status）。
	AvailableRemaining int64
}

// AccountOverview 是账户概览（`GET /client/sms/account` 的领域视图）。
//
// 字段口径：
//   - `PackageMessages` 资源包可用条数（`PackageSummary.AvailableRemaining`）
//   - `PaygAvailableMessages` 按量可发条数 = 现金余额 ÷ 单价（仅在
//     已开通按量、计费正常、单价 > 0 时计算，否则为 0）
//   - `AvailableMessages` 两者之和（契约 SmsAccount.available_messages）
//   - `UsedMessagesThisMonth` 本月按量扣费条数（`sms_payg_charges` 的
//     quantity 之和，status ∈ charged/waived；**不含资源包消耗**）
//   - `PricePerMessageCents` 对 1 条生效的单价（租户专属 > 全局阶梯 > 0）
//   - `BalanceCents` 现金账户可用余额（finance 域的读数，只读投影）
//
// TODO(contract): `api/openapi.yaml` 的 `SmsAccount.billing_status` 枚举写作
// `[active, suspended, observation]`，与库列 `ok / insufficient` 不是同一
// 语义（前者混入了账户状态与观察期概念）。本实现按**领域真源**输出
// `ok / insufficient`（旧控制台 `billing_status === 'insufficient'` 的判据
// 也依赖它）；契约枚举需在后续批次对齐，此处不做别名映射——同一语义出现
// 两种拼写会让前端按环境产生不同分支。
type AccountOverview struct {
	Account *Account
	// PackageMessages 资源包可用条数。
	PackageMessages int64
	// PaygAvailableMessages 按量可发条数（由余额与单价折算）。
	PaygAvailableMessages int64
	// AvailableMessages = PackageMessages + PaygAvailableMessages。
	AvailableMessages int64
	// UsedMessagesThisMonth 本月按量扣费条数。
	UsedMessagesThisMonth int64
	// PricePerMessageCents 单价（分/条）。
	PricePerMessageCents int64
	// BalanceCents 现金余额（分）。
	BalanceCents int64
}

// Signature 是租户/平台短信签名（`sms_signatures` 的领域视图）。
//
// 发送侧可用集合 = `status=approved` 且上游签名信息非空；最后一条不能省：
// 上游可能只有签名文案（历史 MC 云）而没有 ID，只认 ID 会把已经报备成功的
// 签名判成不可发。`ProviderSignID` / `ProviderSignName` 两者任一非空即
// 视为「已回填上游」。
type Signature struct {
	ID     uint64
	UserID uint64
	// IsPlatform 平台预留签名（user_id=0，全租户可选用）。
	IsPlatform bool
	// Name 签名原文（可含【】〖〗）。
	Name string
	// NormalizedName 归一化签名（去括号与空白），发送按它匹配；
	// 也是「同租户同名互斥」的唯一键组成部分。
	NormalizedName string
	// Status 平台侧状态（发送侧只认它）。
	Status SignatureStatus
	// ChannelType 短信通道类型：personal / enterprise；空 = 未填写。
	ChannelType string
	// SignType 签名类型：app / website / other；空 = 未填写。
	SignType string
	// Remark 申请备注（资质说明）；契约里以 `source_proof` 下发。
	Remark string
	// RejectReason 驳回原因。
	RejectReason string
	// ProviderSignID 上游签名 ID，审核通过后回填。
	ProviderSignID string
	// ProviderSignName 上游签名名称快照。
	ProviderSignName string
	// ProviderStatus 上游审核状态：pending / approved / rejected / deleted / failed。
	ProviderStatus string
	// IsDefault 是否该租户默认签名（发送未指定时使用）。
	IsDefault bool
	// UsageCount 累计使用条数（仅展示）。
	UsageCount int64
	// SubmittedAt 最近一次提交审核时间；nil = 从未提交。
	SubmittedAt *time.Time
	// ReviewedAt 审核时间；nil = 未审核。
	ReviewedAt *time.Time
	// CreatedAt 创建时间；库列可空。
	CreatedAt *time.Time
}

// Sendable 报告该签名当前能否用于发送。
//
// 判据与旧库 `SmsSignature::isSendable` 逐条一致：
//  1. 平台状态必须是 approved；
//  2. 上游签名信息（ID 或名称）必须非空——平台通过不等于上游有该签名；
//  3. 上游状态不能是 pending / failed / rejected / deleted
//     （上游审核中或失败时，本地 approved 只是中间态）。
func (s *Signature) Sendable() bool {
	if s.Status != SignatureApproved {
		return false
	}
	if strings.TrimSpace(s.ProviderSignID) == "" && strings.TrimSpace(s.ProviderSignName) == "" {
		return false
	}
	switch s.ProviderStatus {
	case "pending", "failed", "rejected", "deleted":
		return false
	default:
		return true
	}
}

// UserBrief 是签名审核列表里展示的会员摘要（PII 已脱敏）。
//
// 只允许携带 `phone_masked`，**不携带**完整手机号、邮箱明文或口令哈希。
type UserBrief struct {
	ID           uint64
	Account      string
	DisplayName  string
	PhoneMasked  string
	CustomerType string
}

// ─────────────────────────────────────────────────────────────
// 脱敏
// ─────────────────────────────────────────────────────────────

// MaskPhone 把手机号脱敏为「前 3 + **** + 后 4」。
//
// 幂等：对已脱敏值（`138****5678`）再调用一次结果不变，因此可以在
// 「适配器读库」与「DTO 映射」两处都调用而不产生叠加。
//
// 长度不足 8 的值（既不像手机号也不是已脱敏形式）整体打码：
// 返回原文可能泄露短号码，返回空串会让排障失去「这里有个值」的线索。
func MaskPhone(raw string) string {
	phone := strings.TrimSpace(raw)
	if phone == "" {
		return ""
	}
	runes := []rune(phone)
	if len(runes) <= 7 {
		return strings.Repeat("*", len(runes))
	}
	return string(runes[:3]) + "****" + string(runes[len(runes)-4:])
}
