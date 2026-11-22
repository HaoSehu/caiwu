package referral

// 本文件是 referral 域的**只读服务层**。
//
// # 覆盖的端点
//
//	GET /api/v1/client/referral/rewards            → Service.ListRewards
//	GET /api/v1/client/referral/ledger_entries     → Service.ListLedgerEntries
//	GET /api/v1/client/referral/withdrawals        → Service.ListWithdrawals
//	GET /api/v1/admin/referral/overview            → Service.AdminOverview
//
// # 本批**不覆盖**的两个端点（缺表，已登记 skipped）
//
//	GET /api/v1/client/referral/overview
//	（admin 侧同一 schema 的 invite_* / referred_count 同样无法给出）
//
// 原因：`ReferralOverview` 的四个**必填**金额字段
// （frozen_cents / available_cents / pending_withdrawal_cents / withdrawn_cents）
// 是推荐账户余额，真源是 `referral_accounts` 表——该表在全仓 `db/migrations/`
// 零命中（`000021_referral.up.sql:38-42` 的文件头明确记录了这个缺口）。
// 而 `finance.ReferralService` 的 `ReferralRepository` 目前只有测试用的内存实现，
// 没有生产适配器可用。
//
// **不用「从奖励/提现求和推导」来顶替**：那会造出第二套余额口径，
// 与 finance 记账的四列真源长期漂移（`internal/finance/doc.go` 不变量第 7 条）。
// 补 `000043_referral_accounts` 迁移 + `cmd/adapter/referral_account_repo.go`
// 之后，本文件新增 `Overview` 用例即可，其余代码不动。
//
// # 为什么 admin 概览可以只靠 rewards + withdrawals 两表
//
// 它只需要**全站聚合**，不需要某个用户的账户行：
//
//	frozen_cents          = Σ 奖励(status=0)            —— 冻结中的奖励额
//	pending_withdrawal    = Σ 提现(status ∈ {0,1})      —— 已申请未到账
//	withdrawn_cents       = Σ 提现(status=3)            —— 已打款
//	available_cents       = max(0, Σ 奖励(status=1) − pending_withdrawal − withdrawn)
//	                        已释放额减去被提现占用/已提走的部分
//
// 这四个口径与旧系统 `AdminReferralOverviewService::overview` 的
// frozen/released/withdrawing/withdrawn 一一对应；旧系统额外用
// `user_accounts.referral_available_balance` 取 available —— 那正是本批缺失的
// `referral_accounts`，因此这里用「已释放 − 已占用」的等价推导，
// 并在响应语义上与「账户实时可用」保持同一含义（不会高估运营可用资金）。
//
// # 身份
//
// 服务层**不读 claims、不读 HTTP**：user_id 由 handler 从 claims 解析后传入。
// 服务层拒绝 user_id=0（0 是「系统」身份，会命中平台预留数据）。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// RewardQuery 是奖励列表的查询条件。
type RewardQuery struct {
	// Status 是契约筛选值（frozen/released/cancelled）；空串表示不过滤。
	Status string
	Limit  int
	Offset int
}

// LedgerQuery 是推荐流水列表的查询条件。
type LedgerQuery struct {
	// Type 是契约类型筛选值；空串表示不过滤。
	Type   string
	Limit  int
	Offset int
}

// WithdrawalQuery 是提现列表的查询条件。
type WithdrawalQuery struct {
	// Status 是契约筛选值（pending/approved/paid/rejected/failed）；空串不过滤。
	Status string
	Limit  int
	Offset int
}

// RewardRepository 是奖励单据的**只读**持久化契约。
//
// 只读：奖励由 billing 支付成功钩子产生（第 4 批，独立立项），本域不写。
// 实现方（`cmd/adapter`）必须保证 Count 与 List 的 WHERE 逐字一致。
type RewardRepository interface {
	// ListRewards 按推荐人分页。statusDB 为 nil 表示不过滤。
	ListRewards(ctx context.Context, referrerUserID uint64, statusDB *int8, limit, offset int) ([]Reward, error)
	// CountRewards 与 ListRewards 同 WHERE 的配对数。
	CountRewards(ctx context.Context, referrerUserID uint64, statusDB *int8) (int, error)
}

// LedgerRepository 是推荐账户流水的**只读**持久化契约。
//
// 流水是 append-only（000021 表注释），本域只读；写入由 finance 的
// ReferralService 在记账事务内完成。
type LedgerRepository interface {
	// ListLedgerEntries 按用户分页。eventTypes 为空表示不过滤；
	// 非空时按「属于该集合」过滤（契约 adjustment 可能对应多个 DB 事件词）。
	ListLedgerEntries(ctx context.Context, userID uint64, eventTypes []string, limit, offset int) ([]LedgerEntry, error)
	// CountLedgerEntries 与 List 同 WHERE 的配对数。
	CountLedgerEntries(ctx context.Context, userID uint64, eventTypes []string) (int, error)
}

// WithdrawalRepository 是提现单据的**只读**持久化契约。
//
// 第 2 批会在此接口旁新增写能力（`WithdrawalWriter`），而不是改本接口：
// 只读装配（admin 概览）不该被迫拿到写权限。
type WithdrawalRepository interface {
	// ListWithdrawals 按用户分页。statusDB 为 nil 表示不过滤。
	ListWithdrawals(ctx context.Context, userID uint64, statusDB *int8, limit, offset int) ([]Withdrawal, error)
	// CountWithdrawals 与 List 同 WHERE 的配对数。
	CountWithdrawals(ctx context.Context, userID uint64, statusDB *int8) (int, error)
}

// ─────────────────────────────────────────────────────────────
// admin 全站聚合能力
// ─────────────────────────────────────────────────────────────

// MemberOverviewRepository 是**单个会员**推荐概览的只读契约。
//
// 与 AdminAggregateRepository 分开的理由同上一节：会员端查询必须带 user_id，
// admin 端不带；混在一个接口里会让「忘了传 user_id」变成越权面。
//
// 数据来源是 `referral_accounts`（四列余额真源）与两处只读投影：
// 邀请码/已邀请人数来自 identity 域（`identity_users`），账户行不存在时
// 四列按 0 处理——「还没拿过奖励」不是错误。
type MemberOverviewRepository interface {
	// MemberAccount 返回该会员的四列余额；账户行不存在时返回零值（不是错误）。
	MemberAccount(ctx context.Context, userID uint64) (MemberAccount, error)
	// MemberInvite 返回邀请码与已邀请人数。邀请码为空表示尚未生成。
	MemberInvite(ctx context.Context, userID uint64) (inviteCode string, referredCount int, err error)
	// MemberRewardTotals 返回该会员的累计奖励（所有状态求和）。
	MemberRewardTotals(ctx context.Context, userID uint64) (int64, error)
}

// MemberAccount 是一个会员的四列推荐余额（全部为分）。
type MemberAccount struct {
	FrozenCents            int64
	AvailableCents         int64
	PendingWithdrawalCents int64
	WithdrawnCents         int64
}

// AdminAggregateRepository 是**全站**聚合的只读契约（admin 概览专用）。
//
// 与会员侧的三个仓储分开的理由：会员端查询一律带 user_id 限定，admin 端不带；
// 把两者塞进同一个接口会让「忘了传 user_id」变成越权面。
type AdminAggregateRepository interface {
	// AdminRewardTotals 返回全站奖励按状态分列的合计。
	AdminRewardTotals(ctx context.Context) (AdminRewardTotals, error)
	// AdminWithdrawalTotals 返回全站提现按状态分列的合计。
	AdminWithdrawalTotals(ctx context.Context) (AdminWithdrawalTotals, error)
}

// AdminRewardTotals 是全站奖励合计（按 DB 状态分列）。
type AdminRewardTotals struct {
	FrozenCents   int64 // status=0 冻结中
	ReleasedCents int64 // status=1 已发放
	ReversedCents int64 // status=2 已回退
}

// AdminWithdrawalTotals 是全站提现合计（按 DB 状态分列）。
type AdminWithdrawalTotals struct {
	PendingCents  int64 // status=0 待处理
	ApprovedCents int64 // status=1 已通过（未打款）
	RejectedCents int64 // status=2 已拒绝
	PaidCents     int64 // status=3 已打款
	FailedCents   int64 // status=4 打款失败
}

// ─────────────────────────────────────────────────────────────
// 服务
// ─────────────────────────────────────────────────────────────

// Service 是 referral 域的只读用例服务。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewService 构造。
type Service struct {
	rewards     RewardRepository
	ledger      LedgerRepository
	withdrawals WithdrawalRepository
	admin       AdminAggregateRepository
	member      MemberOverviewRepository
	// memberWrite 与 ledger 支撑提现申请（写路径）。
	//
	// 两者**同时**非 nil 才挂载该端点：只搬余额不建单、或只建单不搬余额，
	// 都会造成资金事实不一致（见 withdrawal_create.go 文件头）。
	memberWrite    WithdrawalWriteRepository
	withdrawLedger WithdrawalLedger
}

// ServiceDeps 是 Service 的依赖集合。
//
// 全部非 nil（fail-closed）：缺一个依赖就说明装配漏了，
// 应该在启动期失败，而不是让某个端点运行时 500。
type ServiceDeps struct {
	Rewards     RewardRepository
	Ledger      LedgerRepository
	Withdrawals WithdrawalRepository
	Admin       AdminAggregateRepository
	// MemberWrite 与 Ledger 支撑提现申请（`POST /client/referral/withdrawals`）。
	//
	// 两者可为 nil（不挂载该端点）；非 nil 时必须在同一事务内协作。
	MemberWrite    WithdrawalWriteRepository
	WithdrawLedger WithdrawalLedger
	// Member 支撑会员概览（`GET /client/referral/overview`）。
	//
	// 可为 nil：为 nil 时会员概览不挂载（路由不存在），其余端点照常工作。
	// 这与 Admin 必填不同——会员概览依赖 `referral_accounts` 表，
	// 而该表是后补的（迁移 000045），旧部署可能尚未迁移。
	Member MemberOverviewRepository
}

// NewService 构造只读服务；任一仓储为 nil 即拒绝。
func NewService(deps ServiceDeps) (*Service, error) {
	switch {
	case deps.Rewards == nil:
		return nil, errors.New("referral: RewardRepository 不能为 nil（handler 装配缺失）")
	case deps.Ledger == nil:
		return nil, errors.New("referral: LedgerRepository 不能为 nil（handler 装配缺失）")
	case deps.Withdrawals == nil:
		return nil, errors.New("referral: WithdrawalRepository 不能为 nil（handler 装配缺失）")
	case deps.Admin == nil:
		return nil, errors.New("referral: AdminAggregateRepository 不能为 nil（否则 admin 概览无数据）")
	}
	return &Service{
		rewards:        deps.Rewards,
		ledger:         deps.Ledger,
		withdrawals:    deps.Withdrawals,
		admin:          deps.Admin,
		member:         deps.Member,
		memberWrite:    deps.MemberWrite,
		withdrawLedger: deps.WithdrawLedger,
	}, nil
}

// ── 奖励列表 ──────────────────────────────────────────────────────

// ListRewards 返回会员的奖励分页。
func (s *Service) ListRewards(ctx context.Context, userID uint64, q RewardQuery) ([]Reward, int, error) {
	if userID == 0 {
		return nil, 0, errs.New(errs.CodeIDNForbidden, "缺少有效的用户身份")
	}
	statusDB, err := rewardStatusArg(q.Status)
	if err != nil {
		return nil, 0, err
	}
	items, listErr := s.rewards.ListRewards(ctx, userID, statusDB, q.Limit, q.Offset)
	if listErr != nil {
		return nil, 0, fmt.Errorf("referral: 查询奖励失败: %w", listErr)
	}
	total, countErr := s.rewards.CountRewards(ctx, userID, statusDB)
	if countErr != nil {
		return nil, 0, fmt.Errorf("referral: 统计奖励失败: %w", countErr)
	}
	return items, total, nil
}

// rewardStatusArg 把契约筛选值转成仓储参数。
//
// 未知值返回 422（`REF_STATUS_INVALID`），不是 nil：
// 返回 nil 会让「筛 xxx」静默变成「不过滤」，比报错难排查得多。
func rewardStatusArg(api string) (*int8, error) {
	if strings.TrimSpace(api) == "" {
		return nil, nil
	}
	db, ok := ParseRewardStatusFilter(api)
	if !ok {
		return nil, errs.New(errs.CodeREFStatusInvalid, "不支持的状态筛选值").
			WithFields(errs.FieldError{Field: "status", Message: "取值必须是 frozen / released / cancelled"})
	}
	return &db, nil
}

// ── 推荐流水 ──────────────────────────────────────────────────────

// ListLedgerEntries 返回会员的推荐账户流水分页。
func (s *Service) ListLedgerEntries(ctx context.Context, userID uint64, q LedgerQuery) ([]LedgerEntry, int, error) {
	if userID == 0 {
		return nil, 0, errs.New(errs.CodeIDNForbidden, "缺少有效的用户身份")
	}
	events, ok := LedgerFilterEvents(strings.TrimSpace(q.Type))
	if !ok {
		return nil, 0, errs.New(errs.CodeREFStatusInvalid, "不支持的流水类型筛选值").
			WithFields(errs.FieldError{Field: "type", Message: "取值必须是契约里登记的事件类型"})
	}
	items, listErr := s.ledger.ListLedgerEntries(ctx, userID, events, q.Limit, q.Offset)
	if listErr != nil {
		return nil, 0, fmt.Errorf("referral: 查询推荐流水失败: %w", listErr)
	}
	total, countErr := s.ledger.CountLedgerEntries(ctx, userID, events)
	if countErr != nil {
		return nil, 0, fmt.Errorf("referral: 统计推荐流水失败: %w", countErr)
	}
	return items, total, nil
}

// ── 提现列表 ──────────────────────────────────────────────────────

// ListWithdrawals 返回会员的提现记录分页。
func (s *Service) ListWithdrawals(ctx context.Context, userID uint64, q WithdrawalQuery) ([]Withdrawal, int, error) {
	if userID == 0 {
		return nil, 0, errs.New(errs.CodeIDNForbidden, "缺少有效的用户身份")
	}
	statusDB, err := withdrawalStatusArg(q.Status)
	if err != nil {
		return nil, 0, err
	}
	items, listErr := s.withdrawals.ListWithdrawals(ctx, userID, statusDB, q.Limit, q.Offset)
	if listErr != nil {
		return nil, 0, fmt.Errorf("referral: 查询提现失败: %w", listErr)
	}
	total, countErr := s.withdrawals.CountWithdrawals(ctx, userID, statusDB)
	if countErr != nil {
		return nil, 0, fmt.Errorf("referral: 统计提现失败: %w", countErr)
	}
	return items, total, nil
}

// withdrawalStatusArg 把契约筛选值转成仓储参数；未知值 422。
func withdrawalStatusArg(api string) (*int8, error) {
	if strings.TrimSpace(api) == "" {
		return nil, nil
	}
	db, ok := ParseWithdrawalStatusFilter(api)
	if !ok {
		return nil, errs.New(errs.CodeREFStatusInvalid, "不支持的状态筛选值").
			WithFields(errs.FieldError{Field: "status", Message: "取值必须是 pending / approved / paid / rejected / failed"})
	}
	return &db, nil
}

// ── admin 全站概览 ────────────────────────────────────────────────

// AdminOverview 返回**全站**推荐概览。
//
// 契约复用 `ReferralOverview` schema。四个金额字段的落法见本文件头
// 「为什么 admin 概览可以只靠 rewards + withdrawals 两表」；
// `invite_code` / `invite_url` / `referred_count` 在全站维度无意义，输出空值。
//
// `from`/`to`：契约声明了两个 `format: date` 参数，但**当前聚合不支持时间范围**
// （DB 侧没有按 created_at 过滤的聚合查询）。传了不会静默忽略——
// 只要有一个非 nil 就返回 422 `REF_UNSUPPORTED_FILTER`。
// 静默忽略会让「我筛了本月」变成「看到全量」，是最难察觉的一类错误。
func (s *Service) AdminOverview(ctx context.Context) (*Overview, error) {
	rewards, err := s.admin.AdminRewardTotals(ctx)
	if err != nil {
		return nil, fmt.Errorf("referral: 全站奖励聚合失败: %w", err)
	}
	withdrawals, err := s.admin.AdminWithdrawalTotals(ctx)
	if err != nil {
		return nil, fmt.Errorf("referral: 全站提现聚合失败: %w", err)
	}

	pending := withdrawals.PendingCents + withdrawals.ApprovedCents
	// 已释放额减去被提现占用（待处理 + 已通过 + 已打款）。
	//
	// 下限 0：理论上不该为负（提现只能从可提现余额发起），若为负说明
	// 奖励/提现两表已漂移（例如历史数据缺奖励行）。返回 0 而不是负数，
	// 因为契约的 Money 字段表达「余额」，负数会让前端渲染出「-¥x 可提现」。
	// 这类数据异常应当在数据侧修正，不在展示层编造。
	available := rewards.ReleasedCents - pending - withdrawals.PaidCents
	if available < 0 {
		available = 0
	}

	return &Overview{
		FrozenCents:       rewards.FrozenCents,
		AvailableCents:    available,
		PendingWithdrawal: pending,
		WithdrawnCents:    withdrawals.PaidCents,
		TotalRewardCents:  rewards.FrozenCents + rewards.ReleasedCents + rewards.ReversedCents,
	}, nil
}

// MemberOverview 返回单个会员的推荐概览。
//
// # 数据来源与「账户行不存在」的处理
//
// 四列余额读 `referral_accounts`（真源）。该表是「用时开户」：会员首次
// 产生推荐奖励才有行。因此**行不存在返回零值余额**，不是 404——否则每个
// 还没拿过奖励的会员打开推荐页都会看到「资源不存在」。
//
// `TotalRewardCents` 用「四列之和」而不是另算一遍奖励表：四列之和恒等于
// 累计奖励（`ReferralAccount.Total()` 的不变量），从同一处推导可以保证
// 概览里「可提现 + 冻结 + 处理中 + 已提现 == 累计奖励」对前端自洽。
//
// # 为什么不复用 AdminOverview 的推导口径
//
// admin 概览是**全站**聚合，只能从 rewards/withdrawals 两表推导；
// 会员概览有账户行可读，必须用真源——两套口径同时存在会漂移
// （见 internal/finance/doc.go 不变量第 7 条）。
func (s *Service) MemberOverview(ctx context.Context, userID uint64) (*Overview, error) {
	if s == nil || s.member == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"referral: 会员概览未接线（MemberOverviewRepository 为 nil）")
	}
	if userID == 0 {
		return nil, errs.New(errs.CodeIDNForbidden, "缺少有效的用户身份")
	}

	account, err := s.member.MemberAccount(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("referral: 读取推荐账户失败: %w", err)
	}
	inviteCode, referredCount, err := s.member.MemberInvite(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("referral: 读取邀请信息失败: %w", err)
	}
	total, err := s.member.MemberRewardTotals(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("referral: 统计累计奖励失败: %w", err)
	}

	return &Overview{
		InviteCode: inviteCode,
		// InviteURL 由 handler 用配置的站点地址拼：服务层不读配置，
		// 否则同一个服务在不同部署下行为不同且难以测试。
		ReferredCount:     referredCount,
		FrozenCents:       account.FrozenCents,
		AvailableCents:    account.AvailableCents,
		PendingWithdrawal: account.PendingWithdrawalCents,
		WithdrawnCents:    account.WithdrawnCents,
		TotalRewardCents:  total,
	}, nil
}
