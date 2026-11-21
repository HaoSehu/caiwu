package referral

// 本文件是 referral 域的领域模型与**契约映射**。
//
// # 为什么映射集中在一个文件
//
// 本域有三套互不相同的词表，任何一处按序号硬编码都会静默错位：
//
//	奖励状态：DB 0/1/2          ↔ 契约 frozen / released / cancelled
//	提现状态：DB 0/1/2/3/4      ↔ 契约 pending / approved / paid / rejected / failed
//	流水事件：DB 6 个词          ↔ 契约 6 个词，**两边不对称**
//
// 提现状态尤其危险：DB 的 2 是「已拒绝」，契约序号 2 是 `paid`。
// 按序号直传会把「拒绝」渲染成「已打款」——资金语义完全反了。
// 所以本文件只提供**按名字**的映射函数，且**不允许**任何 `switch status` 直接
// 返回值给传输层（调用方必须经过 `withdrawalStatusToAPI`）。
//
// # 流水事件的非对称
//
// 契约 6 个：reward_frozen / reward_released / withdrawal_requested /
//            withdrawal_paid / withdrawal_rejected / adjustment
// DB 6 个：  reward_frozen / reward_released / reward_reversed /
//            withdraw_apply / withdraw_approved / withdraw_rejected
//
// 可一一对应的四组：
//
//	reward_frozen        ↔ reward_frozen
//	reward_released      ↔ reward_released
//	withdrawal_requested ↔ withdraw_apply
//	withdrawal_paid      ↔ withdraw_approved
//	withdrawal_rejected  ↔ withdraw_rejected
//
// **两边各有一个孤儿**：
//
//   - DB `reward_reversed`（退款触发奖励反转）：契约没有对应枚举。
//     它是真实存在的资金事件（旧库 6 行数据里可能有），丢弃会让「奖励被回退」
//     这件事在客户端完全不可见，对账时也查不到。因此映射为 `adjustment`
//     —— 契约里 `adjustment` 的语义就是「余额被调整」，是唯一语义兼容的落点。
//   - 契约 `adjustment` 也可能来自 DB 之外的调整（例如未来的人工调整）。
//     反向映射时 `adjustment` 没有 DB 对应词，按 `reward_reversed` 处理是错的，
//     所以反向映射表**只用于筛选**，且不包含 `adjustment`
//     （筛 `adjustment` 时上层会拼「全部事件」而不是一个不存在的词）。
//
// 这两条取舍在任务报告里已登记为「需产品裁决」，当前实现按上述语义兼容方案落地。

import (
	"errors"
	"strconv"
	"time"
)

// ErrWithdrawalNotFound 表示提现单不存在或不属于当前用户。
//
// 越权与不存在同形（404）：区分它们等于承认「这个单号存在但不是你的」，
// 会把提现单 ID 变成可枚举资源。
var ErrWithdrawalNotFound = errors.New("referral: 提现单不存在")

// ─────────────────────────────────────────────────────────────
// 奖励状态
// ─────────────────────────────────────────────────────────────

// 奖励状态的 DB 取值（000021_referral.up.sql 的 ck_reward_status）。
const (
	rewardStatusFrozenDB    int8 = 0
	rewardStatusReleasedDB  int8 = 1
	rewardStatusCancelledDB int8 = 2
)

// 奖励状态的契约取值（openapi ReferralReward.status）。
const (
	RewardStatusFrozen    = "frozen"
	RewardStatusReleased  = "released"
	RewardStatusCancelled = "cancelled"
)

// rewardStatusToAPI 是 DB → 契约。
//
// 映射表里查不到时**原样返回 DB 值的字符串**（不是空串、不是 frozen）：
// 历史数据可能有 3 之类的未知状态，编造一个看似合理的状态会让运营
// 把「数据异常」当成「状态正常」。
var rewardStatusToAPI = map[int8]string{
	rewardStatusFrozenDB:    RewardStatusFrozen,
	rewardStatusReleasedDB:  RewardStatusReleased,
	rewardStatusCancelledDB: RewardStatusCancelled,
}

// rewardStatusFilterDB 是契约筛选值 → DB 值。
//
// 未知筛选值返回 ok=false（由 handler 转 422），不返回零值：
// 返回 0 会让「筛 cancelled」静默变成「筛 frozen」，是最难发现的一类错。
var rewardStatusFilterDB = map[string]int8{
	RewardStatusFrozen:    rewardStatusFrozenDB,
	RewardStatusReleased:  rewardStatusReleasedDB,
	RewardStatusCancelled: rewardStatusCancelledDB,
}

// ─────────────────────────────────────────────────────────────
// 提现状态
// ─────────────────────────────────────────────────────────────

// 提现状态的 DB 取值（000021:169-171 的列注释与 ck_withdrawal_status）。
//
// **注意 2 是「已拒绝」而 3 是「已打款」**：与契约枚举顺序完全不同。
const (
	withdrawalStatusPendingDB  int8 = 0
	withdrawalStatusApprovedDB int8 = 1
	withdrawalStatusRejectedDB int8 = 2
	withdrawalStatusPaidDB     int8 = 3
	withdrawalStatusFailedDB   int8 = 4
)

// 提现状态的契约取值（openapi ReferralWithdrawal.status）。
const (
	WithdrawalStatusPending  = "pending"
	WithdrawalStatusApproved = "approved"
	WithdrawalStatusPaid     = "paid"
	WithdrawalStatusRejected = "rejected"
	WithdrawalStatusFailed   = "failed"
)

// withdrawalStatusToAPI 是 DB → 契约（**按名字，不按序号**）。
var withdrawalStatusToAPI = map[int8]string{
	withdrawalStatusPendingDB:  WithdrawalStatusPending,
	withdrawalStatusApprovedDB: WithdrawalStatusApproved,
	withdrawalStatusRejectedDB: WithdrawalStatusRejected,
	withdrawalStatusPaidDB:     WithdrawalStatusPaid,
	withdrawalStatusFailedDB:   WithdrawalStatusFailed,
}

// withdrawalStatusFilterDB 是契约筛选值 → DB 值。
var withdrawalStatusFilterDB = map[string]int8{
	WithdrawalStatusPending:  withdrawalStatusPendingDB,
	WithdrawalStatusApproved: withdrawalStatusApprovedDB,
	WithdrawalStatusPaid:     withdrawalStatusPaidDB,
	WithdrawalStatusRejected: withdrawalStatusRejectedDB,
	WithdrawalStatusFailed:   withdrawalStatusFailedDB,
}

// ─────────────────────────────────────────────────────────────
// 流水事件类型
// ─────────────────────────────────────────────────────────────

// 流水的 DB 事件词（000021:66 的列注释）。
const (
	eventRewardFrozenDB    = "reward_frozen"
	eventRewardReleasedDB  = "reward_released"
	eventRewardReversedDB  = "reward_reversed"
	eventWithdrawApplyDB   = "withdraw_apply"
	eventWithdrawApproveDB = "withdraw_approved"
	eventWithdrawRejectDB  = "withdraw_rejected"
)

// 流水的契约类型词（openapi ReferralLedgerEntry.type）。
const (
	LedgerTypeRewardFrozen      = "reward_frozen"
	LedgerTypeRewardReleased    = "reward_released"
	LedgerTypeWithdrawalRequest = "withdrawal_requested"
	LedgerTypeWithdrawalPaid    = "withdrawal_paid"
	LedgerTypeWithdrawalReject  = "withdrawal_rejected"
	LedgerTypeAdjustment        = "adjustment"
)

// ledgerTypeToAPI 是 DB 事件 → 契约类型。
//
// `reward_reversed` → `adjustment`：契约无该枚举，把它丢弃会让「奖励被回退」
// 在客户端彻底不可见（详见本文件头「流水事件的非对称」）。
var ledgerTypeToAPI = map[string]string{
	eventRewardFrozenDB:    LedgerTypeRewardFrozen,
	eventRewardReleasedDB:  LedgerTypeRewardReleased,
	eventRewardReversedDB:  LedgerTypeAdjustment,
	eventWithdrawApplyDB:   LedgerTypeWithdrawalRequest,
	eventWithdrawApproveDB: LedgerTypeWithdrawalPaid,
	eventWithdrawRejectDB:  LedgerTypeWithdrawalReject,
}

// ledgerTypeFilterDB 是契约筛选值 → DB 事件词集合。
//
// 为什么是「集合」而不是单值：
//
//   - `adjustment` 在 DB 侧可能对应 `reward_reversed`，也可能对应将来的人工调整
//     事件（本域尚未产生）。用集合让以后新增调整类事件时只改这一张表。
//   - 其余五者都是 1:1，但仍统一用切片形态，避免调用方写两套分支。
//
// **`adjustment` 只映射 `reward_reversed`**：不扩大成「全部事件」——
// 那会让「筛 adjustment」返回所有流水，筛选形同虚设。
var ledgerTypeFilterDB = map[string][]string{
	LedgerTypeRewardFrozen:      {eventRewardFrozenDB},
	LedgerTypeRewardReleased:    {eventRewardReleasedDB},
	LedgerTypeWithdrawalRequest: {eventWithdrawApplyDB},
	LedgerTypeWithdrawalPaid:    {eventWithdrawApproveDB},
	LedgerTypeWithdrawalReject:  {eventWithdrawRejectDB},
	LedgerTypeAdjustment:        {eventRewardReversedDB},
}

// LedgerFilterEvents 把契约的流水类型筛选值解析成 DB 事件词集合。
//
// 返回空切片 + ok=true 表示「无筛选」（上层不传 type）。未知值返回 ok=false。
func LedgerFilterEvents(apiType string) (events []string, ok bool) {
	if apiType == "" {
		return nil, true
	}
	evs, found := ledgerTypeFilterDB[apiType]
	if !found {
		return nil, false
	}
	return evs, true
}

// ─────────────────────────────────────────────────────────────
// 领域模型
// ─────────────────────────────────────────────────────────────

// Reward 是一条推荐奖励（`referral_referral_rewards` 的展示投影）。
//
// **不含金额比率以外的资金字段**：奖励金额是单据快照，实际余额在 finance。
type Reward struct {
	ID uint64
	// ReferredUserID 被推荐人（identity 域主键，仅存 ID）。
	ReferredUserID uint64
	// RefereeMasked 被推荐人脱敏邮箱；空串表示未取到或该用户无邮箱。
	//
	// **脱敏只能由 adapter 的 MaskEmail 做一份**：读路径重算会与写入路径分叉。
	RefereeMasked     string
	OrderAmountCents  int64
	RewardRateBps     uint32
	RewardAmountCents int64
	// Status 是契约状态值（已从 DB 序号映射）。
	Status string
	// AvailableAt 冻结期满可释放时间；nil 表示未设。
	AvailableAt *time.Time
	// ReleasedAt 实际释放时间；nil 表示尚未释放。
	ReleasedAt *time.Time
	CreatedAt  time.Time
}

// LedgerEntry 是一条推荐账户流水（`referral_referral_account_logs` 的展示投影）。
//
// 四列快照原样来自 DB（000021:88 已定义语义为「事件后余额」），
// 本域**不重算**：重算会与对账脚本的结果漂移。
type LedgerEntry struct {
	ID uint64
	// Type 是契约类型值（已从 DB 事件词映射）。
	Type        string
	ChangeCents int64
	// BalanceAfterCents 取四列快照中与事件子账户对应的那一列：
	//
	//	reward_frozen                 → frozen_cents
	//	reward_released / reversed    → available_cents
	//	withdraw_apply                → pending_withdrawal_cents
	//	withdraw_approved             → withdrawn_cents
	//	withdraw_rejected             → available_cents
	//
	// 旧系统 `resolveReferralAccountTypeAndBalance` 用同一套映射
	// （ReferralService.php:2322-2333）。
	BalanceAfterCents int64
	CreatedAt         time.Time
}

// Withdrawal 是一条提现单（`referral_referral_withdrawals` 的展示投影）。
//
// **金额是「申请额」，不是到账额**：手续费/汇损不在本域建模。
type Withdrawal struct {
	ID          uint64
	AmountCents int64
	// Method 收款方式：balance / alipay（DB 有 CHECK 约束，本域不重判）。
	Method string
	// AlipayAccountMasked 收款账号脱敏值；method=balance 或账号为空时为空串。
	//
	// 完整账号（`account_no`）只在 adapter 内用于脱敏，**不进入本结构体**。
	AlipayAccountMasked string
	// Status 是契约状态值（已从 DB 序号映射）。
	Status string
	// RejectReason 驳回原因。
	//
	// **映射说明**：DB 没有独立 `reject_reason` 列（000021 未建），
	// 旧系统把驳回原因写进 `remark`。因此本字段取 `remark`——
	// 这是「契约有、schema 无」的已知缺口，已在任务报告 needsMigration 登记；
	// 补列后只需改 adapter 的映射，不改本结构体。
	RejectReason string
	// VoucherNo 打款凭证号（DB `payment_no`）；空串表示未回填。
	VoucherNo string
	// ReviewerName 审核人名称（DB `operator`）；空串表示无。
	//
	// **不是姓名，是操作人标识**：旧系统 operator 存 client/admin/system
	// 或管理员用户名。契约字段名是 reviewer_name，但 DB 无独立姓名快照列。
	ReviewerName string
	CreatedAt    time.Time
	// PaidAt 实际打款时间；nil 表示未打款。
	PaidAt *time.Time
}

// Overview 是推荐概览（openapi `ReferralOverview` 的响应载体）。
//
// **只有 admin 端使用本结构**（会员端 overview 因缺 `referral_accounts` 表
// 未实现，见 service.go 文件头）。四个金额字段在全站维度是「合计」，
// 对单个会员是「账户余额」——契约复用同一 schema，语义由端点决定。
type Overview struct {
	// InviteCode 邀请码；全站维度为空串。
	InviteCode string
	// InviteURL 邀请链接；全站维度为空串。
	InviteURL string
	// ReferredCount 已邀请人数；全站维度为 0。
	ReferredCount     int
	FrozenCents       int64
	AvailableCents    int64
	PendingWithdrawal int64
	WithdrawnCents    int64
	// TotalRewardCents 累计奖励（所有状态求和）。
	TotalRewardCents int64
}

// ─────────────────────────────────────────────────────────────
// 映射函数（供 adapter / http 层调用）
// ─────────────────────────────────────────────────────────────

// RewardStatusFromDB 把 DB 奖励状态映射为契约值。
//
// 未知值原样返回数字字符串（不编造状态，见 rewardStatusToAPI 注释）。
func RewardStatusFromDB(db int8) string {
	if v, ok := rewardStatusToAPI[db]; ok {
		return v
	}
	// 未知历史值：用十进制原样透出，让客户端与运营都能看出「这是异常数据」。
	return int8ToString(db)
}

// WithdrawalStatusFromDB 把 DB 提现状态映射为契约值。
//
// **必须用本函数**：DB 的 2/3 与契约枚举的 2/3 语义相反（拒绝 vs 打款），
// 任何按序号直传都会把资金语义读反。
func WithdrawalStatusFromDB(db int8) string {
	if v, ok := withdrawalStatusToAPI[db]; ok {
		return v
	}
	return int8ToString(db)
}

// ParseRewardStatusFilter 解析契约筛选值；未知值返回 ok=false。
func ParseRewardStatusFilter(api string) (db int8, ok bool) {
	if api == "" {
		return 0, true // 无筛选由调用方用 sql.NullInt16{Valid:false} 表达
	}
	v, found := rewardStatusFilterDB[api]
	return v, found
}

// ParseWithdrawalStatusFilter 解析契约筛选值；未知值返回 ok=false。
func ParseWithdrawalStatusFilter(api string) (db int8, ok bool) {
	if api == "" {
		return 0, true
	}
	v, found := withdrawalStatusFilterDB[api]
	return v, found
}

// LedgerTypeFromDB 把 DB 事件词映射为契约类型。
//
// 未知事件词**原样返回**：历史数据演进过（`reward_reversed` 就是后加的），
// 编造 `adjustment` 会让「未知事件」与「真实的调整」混为一谈。
func LedgerTypeFromDB(db string) string {
	if v, ok := ledgerTypeToAPI[db]; ok {
		return v
	}
	return db
}

// LedgerBalanceAfter 按事件类型从四列快照中挑出对应的「事件后余额」。
//
// 映射与旧系统 `resolveReferralAccountTypeAndBalance`（ReferralService.php:2322-2333）
// 逐条对应；未知事件回落到 available_cents（旧系统 default 分支同口径）。
func LedgerBalanceAfter(apiType string, frozen, available, pending, withdrawn int64) int64 {
	switch apiType {
	case LedgerTypeRewardFrozen:
		return frozen
	case LedgerTypeRewardReleased, LedgerTypeAdjustment:
		return available
	case LedgerTypeWithdrawalRequest:
		return pending
	case LedgerTypeWithdrawalPaid:
		return withdrawn
	case LedgerTypeWithdrawalReject:
		return available
	default:
		// 未知类型：与旧系统 default 一致，回落可提现余额。
		return available
	}
}

// int8ToString 把 int8 转十进制字符串。
//
// 单独成函数是为了让「未知状态透传」在两处（奖励/提现）保持同一形状。
func int8ToString(v int8) string { return strconv.FormatInt(int64(v), 10) }
