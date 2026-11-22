package finance

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ReferralAccount 是推荐奖励账户。
//
// **这是独立的资金真源**（P0 红队 B-3）：`user_accounts.referral_*` 四列
// 在旧系统由 `ReferralService` **直接 update**，不走 `FinanceAccountService`，
// 是并行的第四条资金写路径。新系统把它建成独立表，但**必须纳入同一套
// 锁 + version + 审计约束**，否则推荐余额会变成无保护的直写路径。
//
// 四个余额的语义（旧系统命名）：
//
//	frozen             冻结奖励（待解冻）
//	available          可提现
//	pending_withdrawal 提现处理中（已申请未到账）
//	withdrawn          已提现（终态）
//
// 迁移注意：旧系统这套路径用 `(float)` + `round(...,2)`（唯一反例），
// **ETL 必须走整数分**，不得沿用。
type ReferralAccount struct {
	ID                     uint64
	UserID                 uint64
	FrozenCents            int64
	AvailableCents         int64
	PendingWithdrawalCents int64
	WithdrawnCents         int64
	Version                uint64
	UpdatedAt              time.Time
}

// Total 返回四个余额之和（用于对账与守恒断言）。
//
// **溢出返回错误**：四列各自都可能接近 MaxInt64（各动作只保护自己那一列），
// 用裸 `+` 会静默回绕，让对账拿到一个错误的总数。
func (a *ReferralAccount) Total() (int64, error) {
	sum := a.FrozenCents
	for _, v := range []int64{a.AvailableCents, a.PendingWithdrawalCents, a.WithdrawnCents} {
		next, err := safeAdd(sum, v)
		if err != nil {
			return 0, fmt.Errorf("finance: 推荐账户四列合计溢出")
		}
		sum = next
	}
	return sum, nil
}

// ReferralRepository 是推荐账户的持久化契约。
type ReferralRepository interface {
	GetByUser(ctx context.Context, userID uint64) (*ReferralAccount, error)
	// GetForUpdate 行锁读，必须在事务内。
	GetForUpdate(ctx context.Context, userID uint64) (*ReferralAccount, error)
	// EnsureAccount 幂等开户：不存在即建（四列余额全 0），存在则无副作用。
	//
	// **这是返利钱能进来的前提**：`mutate` → `GetForUpdate` 在账户不存在时
	// 返回 ErrReferralAccountNotFound，而所有奖励入账都走 mutate。没有开户，
	// AddReward / Unfreeze 全部失败，提现链路无钱可提。
	EnsureAccount(ctx context.Context, userID uint64) error
	// UpdateWithVersion 以乐观锁更新：仅当 DB 中 version 等于 **a.Version-1**
	// （即调用方已自增后的前值）时才写入并保留 a.Version。
	// 返回受影响行数：0 表示 CAS 失败。
	//
	// 与 `AccountRepository.UpdateWithVersion` 同语义——实现方必须比对
	// `a.Version-1`，不能比对自增后的值，否则会静默丢更新而非返回 CAS 失败。
	UpdateWithVersion(ctx context.Context, a *ReferralAccount) (int64, error)
	InTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// ReferralAuditor 记录推荐余额变动（审计要求）。
//
// **四列资金变动必须留痕**：旧系统这条路径完全没有审计，
// 是「钱动了但无人知道」的典型。
type ReferralAuditor interface {
	Record(ctx context.Context, userID uint64, action string, before, after int64, note string) error
}

// ReferralAction 是推荐余额变动的动作类型（审计用）。
type ReferralAction string

const (
	// ActionRewardFrozen 奖励入冻结
	ActionRewardFrozen ReferralAction = "reward_frozen"
	// ActionUnfreeze 冻结 → 可提现
	ActionUnfreeze ReferralAction = "unfreeze"
	// ActionWithdrawRequest 发起提现（可提现 → 处理中）
	ActionWithdrawRequest ReferralAction = "withdraw_request"
	// ActionWithdrawSettled 提现到账（处理中 → 已提现）
	ActionWithdrawSettled ReferralAction = "withdraw_settled"
	// ActionWithdrawRejected 提现被拒（处理中 → 可提现）
	ActionWithdrawRejected ReferralAction = "withdraw_rejected"
)

// ReferralService 是推荐账户服务。
//
// 与 `AccountService` 同构：行锁 + version 乐观锁 + 有界重试 + 审计。
type ReferralService struct {
	repo          ReferralRepository
	auditor       ReferralAuditor
	maxCASRetries int
}

// NewReferralService 构造服务。
//
// **auditor 不得为 nil**：四列资金变动必须留痕（这是与旧系统的关键差异）。
func NewReferralService(repo ReferralRepository, auditor ReferralAuditor) (*ReferralService, error) {
	if repo == nil {
		return nil, errors.New("finance: ReferralRepository 不能为 nil")
	}
	if auditor == nil {
		return nil, errors.New("finance: ReferralAuditor 不能为 nil（推荐余额变动必须留痕）")
	}
	return &ReferralService{repo: repo, auditor: auditor, maxCASRetries: DefaultCASRetries}, nil
}

// Get 读推荐账户。
func (s *ReferralService) Get(ctx context.Context, userID uint64) (*ReferralAccount, error) {
	if userID == 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "userID 不能为 0")
	}
	return s.repo.GetByUser(ctx, userID)
}

// mutate 是统一的状态迁移执行器：行锁 + CAS + 有界重试 + 审计。
//
// 所有推荐余额变动都必须经过这里，确保「锁 + version + 审计」三条约束
// 不会因为新增动作而被漏掉。
func (s *ReferralService) mutate(ctx context.Context, userID uint64, action ReferralAction, note string,
	apply func(a *ReferralAccount) (before, after int64, err error)) (*ReferralAccount, error) {

	if userID == 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "userID 不能为 0")
	}

	var result *ReferralAccount
	for attempt := 0; attempt <= s.maxCASRetries; attempt++ {
		err := s.repo.InTx(ctx, func(txCtx context.Context) error {
			acc, rerr := s.repo.GetForUpdate(txCtx, userID)
			if errors.Is(rerr, ErrReferralAccountNotFound) {
				// 首次入账：在同一事务内开户再重读，否则奖励无处可落。
				//
				// 开户必须在**本事务内**：并发首笔奖励时，两个事务都会走到这里，
				// EnsureAccount 是幂等的（uk_user + INSERT IGNORE），但只有先建
				// 的那一方能让 GetForUpdate 看到行；后到者在本事务的快照里可能
				// 仍看不到，此时返回 errCASRetry 让外层开新事务重来——
				// 新事务能看到已提交的账户。
				if eerr := s.repo.EnsureAccount(txCtx, userID); eerr != nil {
					return eerr
				}
				acc, rerr = s.repo.GetForUpdate(txCtx, userID)
				if errors.Is(rerr, ErrReferralAccountNotFound) {
					// 同事务内看不到别人刚提交的行（可重复读快照）：重试。
					return errCASRetry
				}
			}
			if rerr != nil {
				return rerr
			}
			before, after, aerr := apply(acc)
			if aerr != nil {
				return aerr
			}
			// 四列都必须非负（迁移文件 CHECK 的应用层对应）。
			//
			// 这是**兜底**而非主防线：各动作内部已校验「余额是否足够」，
			// 正常路径不会走到这里。保留它是因为：
			//   1. 新增动作若忘记校验余额，这条能挡住负值落库；
			//   2. 它是迁移文件 `ck_referral_nonneg` 的应用层对应，
			//      让「DB 拒绝」变成「应用层给出可读错误」。
			// 变异测试表明删掉它不会让现有用例变红——因为主防线仍在；
			// 这条的价值在于**防未来新增动作漏检**。
			if acc.FrozenCents < 0 || acc.AvailableCents < 0 ||
				acc.PendingWithdrawalCents < 0 || acc.WithdrawnCents < 0 {
				return errs.New(errs.CodeFINAmountInvalid, "推荐余额不能为负")
			}
			acc.Version++
			affected, uerr := s.repo.UpdateWithVersion(txCtx, acc)
			if uerr != nil {
				return uerr
			}
			if affected == 0 {
				return errCASRetry
			}
			// 审计在事务内：审计写失败则整笔回滚（不允许「钱变了但没留痕」）
			if aerr := s.auditor.Record(txCtx, userID, string(action), before, after, note); aerr != nil {
				return aerr
			}
			result = acc
			return nil
		})
		if err == nil {
			return result, nil
		}
		if errors.Is(err, errCASRetry) {
			continue
		}
		return nil, err
	}
	return nil, errs.New(errs.CodeFINConcurrentModified, "推荐账户并发修改次数超限，请重试")
}

// AddReward 把奖励计入冻结。
func (s *ReferralService) AddReward(ctx context.Context, userID uint64, cents int64, note string) (*ReferralAccount, error) {
	if cents <= 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "奖励金额必须大于 0")
	}
	return s.mutate(ctx, userID, ActionRewardFrozen, note, func(a *ReferralAccount) (int64, int64, error) {
		before := a.FrozenCents
		a.FrozenCents += cents
		if a.FrozenCents < before {
			return 0, 0, errs.New(errs.CodeFINBalanceOverflow, "冻结余额溢出")
		}
		return before, a.FrozenCents, nil
	})
}

// Unfreeze 把冻结转为可提现。
func (s *ReferralService) Unfreeze(ctx context.Context, userID uint64, cents int64, note string) (*ReferralAccount, error) {
	if cents <= 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "解冻金额必须大于 0")
	}
	return s.mutate(ctx, userID, ActionUnfreeze, note, func(a *ReferralAccount) (int64, int64, error) {
		if a.FrozenCents < cents {
			return 0, 0, errs.Newf(errs.CodeFINAmountInvalid,
				"冻结余额不足（有 %d，需 %d）", a.FrozenCents, cents)
		}
		before := a.AvailableCents
		a.FrozenCents -= cents
		a.AvailableCents += cents
		if a.AvailableCents < before {
			return 0, 0, errs.New(errs.CodeFINBalanceOverflow, "可提现余额溢出")
		}
		return before, a.AvailableCents, nil
	})
}

// RequestWithdrawal 发起提现（可提现 → 处理中）。
func (s *ReferralService) RequestWithdrawal(ctx context.Context, userID uint64, cents int64, note string) (*ReferralAccount, error) {
	if cents <= 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "提现金额必须大于 0")
	}
	return s.mutate(ctx, userID, ActionWithdrawRequest, note, func(a *ReferralAccount) (int64, int64, error) {
		if a.AvailableCents < cents {
			return 0, 0, errs.Newf(errs.CodeFINAmountInvalid,
				"可提现余额不足（有 %d，需 %d）", a.AvailableCents, cents)
		}
		before := a.PendingWithdrawalCents
		a.AvailableCents -= cents
		a.PendingWithdrawalCents += cents
		if a.PendingWithdrawalCents < before {
			return 0, 0, errs.New(errs.CodeFINBalanceOverflow, "提现处理中余额溢出")
		}
		return before, a.PendingWithdrawalCents, nil
	})
}

// SettleWithdrawal 提现到账（处理中 → 已提现）。
func (s *ReferralService) SettleWithdrawal(ctx context.Context, userID uint64, cents int64, note string) (*ReferralAccount, error) {
	if cents <= 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "到账金额必须大于 0")
	}
	return s.mutate(ctx, userID, ActionWithdrawSettled, note, func(a *ReferralAccount) (int64, int64, error) {
		if a.PendingWithdrawalCents < cents {
			return 0, 0, errs.Newf(errs.CodeFINAmountInvalid,
				"提现处理中余额不足（有 %d，需 %d）", a.PendingWithdrawalCents, cents)
		}
		before := a.WithdrawnCents
		a.PendingWithdrawalCents -= cents
		a.WithdrawnCents += cents
		if a.WithdrawnCents < before {
			return 0, 0, errs.New(errs.CodeFINBalanceOverflow, "已提现余额溢出")
		}
		return before, a.WithdrawnCents, nil
	})
}

// RejectWithdrawal 提现被拒（处理中 → 可提现）。
func (s *ReferralService) RejectWithdrawal(ctx context.Context, userID uint64, cents int64, note string) (*ReferralAccount, error) {
	if cents <= 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "退回金额必须大于 0")
	}
	return s.mutate(ctx, userID, ActionWithdrawRejected, note, func(a *ReferralAccount) (int64, int64, error) {
		if a.PendingWithdrawalCents < cents {
			return 0, 0, errs.Newf(errs.CodeFINAmountInvalid,
				"提现处理中余额不足（有 %d，需 %d）", a.PendingWithdrawalCents, cents)
		}
		before := a.AvailableCents
		a.PendingWithdrawalCents -= cents
		a.AvailableCents += cents
		if a.AvailableCents < before {
			return 0, 0, errs.New(errs.CodeFINBalanceOverflow, "可提现余额溢出")
		}
		return before, a.AvailableCents, nil
	})
}
