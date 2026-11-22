package adapter

// 推荐域第 2 批：会员概览的只读投影。
//
// # 对应关系
//
//	ReferralMemberOverviewRepo → referral.MemberOverviewRepository
//
// 与 `ReferralReadRepo` 分开成两个类型，理由见后者的文件头：本类型依赖
// `referral_accounts`（迁移 000045）与 identity 域的两处只读投影，
// 而那批端点不依赖它们。
//
// # 只读边界
//
// 三个方法都是纯读：
//
//	MemberAccount        读 referral_accounts（四列余额真源）
//	MemberInvite         读 identity_users 的 invite 相关列 + 被推荐人数
//	MemberRewardTotals   聚合 referral_referral_rewards
//
// **不写任何表**。余额的加减由 `finance.ReferralService` 在其事务内完成
// （`ReferralAccountRepo` 提供行锁与 CAS）；本文件只供展示。
//
// # 账户行不存在的处理
//
// `referral_accounts` 是「用时开户」：会员首次产生推荐奖励才有行。
// `MemberAccount` 在无行时返回**零值**而不是错误——见
// `referral.ErrReferralAccountNotFound` 的注释：还没拿过奖励的会员
// 打开推荐页不应看到「资源不存在」。
//
// # 为什么邀请码/人数要读 identity 域
//
// `invite_code` 与推荐关系都在 `identity_users`（referral_code /
// referrer_user_id）。这是**跨域只读投影**，按域隔离规则不进
// `db/queries/referral/`，在适配器里手写 SQL——先例是
// `cmd/adapter/identity_admin_staff.go` 读 identity_roles。
// 只取展示所需列，不读 email/phone 明文。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/referral"
)

// ReferralMemberOverviewRepo 实现 `referral.MemberOverviewRepository`。
type ReferralMemberOverviewRepo struct {
	db *sql.DB
}

// NewReferralMemberOverviewRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewReferralMemberOverviewRepo(db *sql.DB) (*ReferralMemberOverviewRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ReferralMemberOverviewRepo{db: db}, nil
}

var _ referral.MemberOverviewRepository = (*ReferralMemberOverviewRepo)(nil)

// ready 校验适配器已装配。
func (r *ReferralMemberOverviewRepo) ready() error {
	if r == nil || r.db == nil {
		return errors.New("adapter: 推荐会员概览仓储未初始化")
	}
	return nil
}

// MemberAccount 返回该会员的四列推荐余额。
//
// 无行时返回零值（不是错误）：账户是「用时开户」的，未开户等价于全零。
func (r *ReferralMemberOverviewRepo) MemberAccount(ctx context.Context, userID uint64) (referral.MemberAccount, error) {
	if err := r.ready(); err != nil {
		return referral.MemberAccount{}, err
	}
	var a referral.MemberAccount
	row := r.db.QueryRowContext(ctx,
		`SELECT frozen_cents, available_cents, pending_withdrawal_cents, withdrawn_cents
FROM referral_accounts WHERE user_id = ?`, userID)
	if err := row.Scan(&a.FrozenCents, &a.AvailableCents,
		&a.PendingWithdrawalCents, &a.WithdrawnCents); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 未开户：四列全零是正确语义，不是错误。
			return referral.MemberAccount{}, nil
		}
		return referral.MemberAccount{}, fmt.Errorf("adapter: 读取推荐账户失败: %w", err)
	}
	return a, nil
}

// MemberInvite 返回邀请码与已邀请人数。
//
// `referrer_user_id = userID` 的人数即「直接邀请」数（不含二级）。
// 邀请码为空串表示尚未生成（旧数据可能为 NULL）。
func (r *ReferralMemberOverviewRepo) MemberInvite(ctx context.Context, userID uint64) (string, int, error) {
	if err := r.ready(); err != nil {
		return "", 0, err
	}
	var code sql.NullString
	row := r.db.QueryRowContext(ctx,
		`SELECT referral_code FROM identity_users WHERE id = ? AND deleted_at IS NULL`, userID)
	if err := row.Scan(&code); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 会员不存在：上层已在鉴权阶段确保存在，这里防御性地返回空。
			return "", 0, nil
		}
		return "", 0, fmt.Errorf("adapter: 读取邀请码失败: %w", err)
	}

	var referred int
	countRow := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM identity_users WHERE referrer_user_id = ? AND deleted_at IS NULL`, userID)
	if err := countRow.Scan(&referred); err != nil {
		return "", 0, fmt.Errorf("adapter: 统计已邀请人数失败: %w", err)
	}
	return code.String, referred, nil
}

// MemberRewardTotals 返回该会员的累计奖励（所有状态求和）。
//
// 求和包含已回退（status=2）：它是「历史累计发放过多少」的口径，
// 与 `referral_accounts` 四列之和一致。若要「当前有效累计」，
// 应当在数据侧另加列，不在展示层猜。
func (r *ReferralMemberOverviewRepo) MemberRewardTotals(ctx context.Context, userID uint64) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	var total int64
	// 列名是 `reward_amount_cents`（000021 定义），不是 `amount_cents`：
	// 表里另有 `order_amount_cents`（被推荐人订单额），写错列名会以 1054 失败。
	row := r.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(reward_amount_cents), 0) FROM referral_referral_rewards WHERE referrer_user_id = ?`,
		userID)
	if err := row.Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计累计奖励失败: %w", err)
	}
	return total, nil
}
