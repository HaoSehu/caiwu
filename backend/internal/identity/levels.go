// levels.go —— 会员等级、等级 × 营销组折扣与实名状态流转。
//
// 这一块看起来「只是配置数据」，但有两个容易写错的地方：
//
//  1. **折扣计算必须全程整数**。旧实现用 DECIMAL 承载两种语义（保留比例 /
//     固定减免），迁移把它拆成 `discount_ratio_bp`（万分比）与
//     `discount_amount_cents`（分）。任何一步转 float 都会在 1999×0.9 这类
//     算式上差 1 分，而订单与账单都已按分落库，差 1 分就是对不上的账。
//  2. **实名状态来自外部回调**，会重试、会乱序、也可能被伪造。状态机必须
//     拒绝「已认证 → 失败」这类回退，否则一条迟到回调就能把已认证用户打回
//     未认证，连带影响提现等依赖实名的能力。
package identity

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// LevelRepository 是会员等级与折扣的持久化契约。
type LevelRepository interface {
	// ListLevels 返回全部等级（含停用），顺序不限
	ListLevels(ctx context.Context) ([]MemberLevel, error)
	// GetLevel 按 ID 读取等级；不存在返回 ErrMemberLevelNotFound
	GetLevel(ctx context.Context, id uint64) (*MemberLevel, error)
	// ListDiscountsByLevel 返回某等级的全部折扣配置
	ListDiscountsByLevel(ctx context.Context, levelID uint64) ([]GroupDiscount, error)
	// GetDiscount 读取「等级 × 营销组」的唯一折扣；不存在返回 ErrDiscountNotFound
	GetDiscount(ctx context.Context, levelID, groupID uint64) (*GroupDiscount, error)
}

// LevelService 是会员等级与折扣的用例层。
type LevelService struct {
	repo LevelRepository
}

// NewLevelService 构造等级服务。
func NewLevelService(repo LevelRepository) (*LevelService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: LevelRepository 不能为 nil（服务装配缺失）")
	}
	return &LevelService{repo: repo}, nil
}

// ListEnabled 返回全部启用中的等级。
//
// **停用等级不出现在这里，但不会从存量用户身上消失**：停用只影响「新订单是否
// 还能享受该等级定价」，已分到该等级的用户仍保留 member_level_id，语义由
// 调用方（billing/catalog 的定价路径）决定。
func (s *LevelService) ListEnabled(ctx context.Context) ([]MemberLevel, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: LevelService 未初始化（必须用 NewLevelService 构造）")
	}
	all, err := s.repo.ListLevels(ctx)
	if err != nil {
		return nil, fmt.Errorf("identity: 读取会员等级失败: %w", err)
	}
	out := make([]MemberLevel, 0, len(all))
	for i := range all {
		if err := all[i].Validate(); err != nil {
			// 坏行不静默跳过：静默跳过会让「某个等级凭空消失」成为无法解释的现象，
			// 而等级影响定价，定价错乱的排查成本极高。
			return nil, err
		}
		if all[i].Enabled() {
			out = append(out, all[i])
		}
	}
	return out, nil
}

// PriceFor 计算某用户在指定营销组下的成交价（分）。
//
// 三种「无折扣」情形都返回原价 + 显式标记，而不是返回 error：
//
//	用户未分级 / 等级已停用 / 该营销组没有配置折扣
//
// 这些都是**正常业务状态**，不是错误；返回 error 会迫使每个调用方写一串
// `errors.Is` 判断，最终一定有人把「未分级」当成故障而阻止下单。
//
// 错误只保留给「数据本身不对」：等级行非法、折扣行形状违反 CHECK、
// 价格越界。
func (s *LevelService) PriceFor(ctx context.Context, user *User, marketingGroupID uint64,
	priceCents int64) (int64, error) {
	if s == nil || s.repo == nil {
		return 0, errs.New(errs.CodePLTInternal,
			"identity: LevelService 未初始化（必须用 NewLevelService 构造）")
	}
	if priceCents < 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "价格不能为负：%d 分", priceCents)
	}
	if user == nil {
		// 未登录用户的定价走原价：这是刻意的，不是遗漏
		return priceCents, nil
	}
	if user.MemberLevelID == nil || *user.MemberLevelID == 0 {
		return priceCents, nil
	}
	if marketingGroupID == 0 {
		// 营销组为 0 时无法定位折扣行；按原价处理，避免把「参数漏传」
		// 变成一次静默的打折（打折是不可逆的资金损失）。
		return priceCents, nil
	}
	level, err := s.repo.GetLevel(ctx, *user.MemberLevelID)
	if err != nil {
		if errors.Is(err, ErrMemberLevelNotFound) {
			// 等级被删除（迁移 FK 是 ON DELETE SET NULL，理论上不会出现；
			// 出现则说明有脏数据）。按原价处理并让调用方从返回的 error 链里
			// 判断——这里不能返回原价 + nil，否则数据问题永远无人发现。
			return 0, errs.Newf(errs.CodePLTNotFound,
				"会员 %d 的等级 %d 不存在（数据完整性缺陷）", user.ID, *user.MemberLevelID).
				WithCause(err)
		}
		return 0, fmt.Errorf("identity: 读取会员等级失败: %w", err)
	}
	// 内层用 vErr 而不是复用外层 err：外层 err 仍要在后面被 errors.Is 判断，
	// 遮蔽会让「哪个 err 才是当前的」变成阅读负担（govet shadow 也会报）。
	if vErr := level.Validate(); vErr != nil {
		return 0, vErr
	}
	if !level.Enabled() {
		return priceCents, nil
	}
	discount, err := s.repo.GetDiscount(ctx, level.ID, marketingGroupID)
	if err != nil {
		if errors.Is(err, ErrDiscountNotFound) {
			return priceCents, nil
		}
		return 0, fmt.Errorf("identity: 读取等级折扣失败: %w", err)
	}
	return discount.Apply(priceCents)
}

// VerificationRepository 是实名认证状态的持久化契约。
type VerificationRepository interface {
	// Get 读取会员；不存在返回 ErrUserNotFound
	Get(ctx context.Context, id uint64) (*User, error)
	// TransitionVerification 以**当前状态**为条件原子推进实名状态
	// （`WHERE id=? AND verification_status=?`），返回受影响行数。
	//
	// 条件更新而不是「读-判-写」：回调并发到达时，两条都读到 Pending 会让
	// 「已认证」与「失败」各自写一次，最终结果取决于谁后落库——这正是
	// 状态机要防的事。CAS 失败方必须重读后再判，不得覆盖。
	TransitionVerification(ctx context.Context, userID uint64, from, to VerificationStatus,
		message string) (int64, error)
}

// VerificationService 是实名认证状态流转的用例层。
type VerificationService struct {
	repo VerificationRepository
}

// NewVerificationService 构造实名服务。
func NewVerificationService(repo VerificationRepository) (*VerificationService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationRepository 不能为 nil（服务装配缺失）")
	}
	return &VerificationService{repo: repo}, nil
}

// Transition 推进实名状态。
//
// 拒绝路径（全部返回 PLT_VALIDATION_FAILED，而不是静默成功）：
//   - 会员不存在 / 已软删
//   - 非法状态值（超出 0..3）
//   - 状态机不允许的转换（含「已认证 → 任何状态」与同态重复回调）
//   - CAS 失败（并发回调抢先写入）
//
// 为什么同态回调要拒绝：渠道重试同一结果时会被当成「无变化」而反复落库，
// 掩盖「回调被重放」这一安全信号。幂等应由调用方按 certify_id 去重，
// 而不是让状态层默默接受重复写入。
func (s *VerificationService) Transition(ctx context.Context, userID uint64,
	to VerificationStatus, message string) error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: VerificationService 未初始化（必须用 NewVerificationService 构造）")
	}
	if userID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	if !to.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "目标实名状态非法：%d", to)
	}
	if to == VerificationNone {
		// 0 是「从未提交」的初始态，不是可写入的中间态。允许回调写回 0
		// 等于给外部渠道一个「抹掉实名历史」的能力。
		return errs.New(errs.CodePLTValidationFailed,
			"不允许把实名状态写回「未认证」（初始态不可由回调设置）")
	}
	if len([]rune(message)) > maxVerificationMessage {
		return errs.Newf(errs.CodePLTValidationFailed,
			"认证说明超长（上限 %d）", maxVerificationMessage)
	}
	user, err := s.repo.Get(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err)
		}
		return fmt.Errorf("identity: 查询会员失败: %w", err)
	}
	if user.IsDeleted() {
		return errs.New(errs.CodePLTNotFound, "会员不存在")
	}
	from := user.VerificationStatus
	if !from.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"会员 %d 的当前实名状态非法：%d（数据损坏）", userID, from)
	}
	if !from.CanTransitionTo(to) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"实名状态不能从 %d 转换到 %d", from, to)
	}
	rows, err := s.repo.TransitionVerification(ctx, userID, from, to, message)
	if err != nil {
		return fmt.Errorf("identity: 推进实名状态失败: %w", err)
	}
	if rows == 0 {
		return errs.New(errs.CodePLTValidationFailed,
			"实名状态已被并发回调修改，请重新读取后再处理")
	}
	return nil
}
