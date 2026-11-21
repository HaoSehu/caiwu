package adapter

// 推荐提现（管理端审批队列）的只读仓储适配器。
//
// # 对应关系
//
//	FinanceReferralWithdrawalRepo → finance.ReferralWithdrawalRepository
//
// SQL 全部来自 `db/queries/finance/referral_withdrawals.sql` 的 sqlc 生成物
// （`db/gen/referral_withdrawals.sql.go`）。本文件只做形状转换与执行面选择，
// 不手写 SQL。
//
// # 为什么本批只有只读
//
// approve / reject / payment_confirmations / payment_failures 四个写端点都要改
// `referral_referral_accounts` 的四列余额，而**该表在 db/migrations 全目录不存在**
// （000021_referral.up.sql:38-42 记录了缺口）。没有真源表就没有行锁、
// 没有 version 乐观锁、没有四列非负 CHECK——写端点只能做到「改单据状态」，
// 那样用户会看到「已通过」而可提现余额分毫未动，是明确的资金事故。
// 缺口按任务报告 needsMigration 逐列登记，本文件不实现写路径。
//
// # 两条口径（与 internal/finance/referral_withdrawal.go 保持一致）
//
//  1. **状态只能按名字映射**：本文件收到的 `statusDB` 已是 DB 序号
//     （由域层 `ReferralWithdrawalStatusDBValue` 翻译），**不要在这里再映射一次**。
//     两处映射一旦分叉，契约的 paid(=3) 与 DB 的 rejected(=2) 会静默互换。
//  2. **account_no 只用于脱敏**：`identity.MaskAccount` 是全仓唯一一份脱敏实现，
//     经 `maskWithdrawalAccount`（定义在 `referral_read.go`，会员端与管理端共用
//     同一份函数，保证两端结果逐字相同）。原始账号不进 `finance.ReferralWithdrawal`，
//     更不进响应。method=balance 时一律不展示账号（理由与 referral 域同：
//     余额方式没有收款账号，历史残留值没有展示意义）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/finance"
)

// FinanceReferralWithdrawalRepo 实现 finance.ReferralWithdrawalRepository。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewFinanceReferralWithdrawalRepo 构造。
type FinanceReferralWithdrawalRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewFinanceReferralWithdrawalRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewFinanceReferralWithdrawalRepo(db *sql.DB) (*FinanceReferralWithdrawalRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（FinanceReferralWithdrawalRepo）")
	}
	return &FinanceReferralWithdrawalRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ finance.ReferralWithdrawalRepository = (*FinanceReferralWithdrawalRepo)(nil)

// ready 报告适配器是否已构造。
func (r *FinanceReferralWithdrawalRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errors.New("adapter: 推荐提现仓储未初始化（请用 NewFinanceReferralWithdrawalRepo 构造）")
	}
	return nil
}

// queries 返回「当前应当使用的 Queries」：事务作用域内用事务的。
//
// 列表是只读的，理论上可以直连；但写端点落地后同一个仓储要参与
// 「读单据 → 改余额 → 写流水」的事务，届时必须走 scopeFrom。
// 现在就用同一口径，避免将来漏改。
func (r *FinanceReferralWithdrawalRepo) queries(ctx context.Context) *dbgen.Queries {
	if s := scopeFrom(ctx); s != nil && s.q != nil {
		return s.q
	}
	return r.q
}

// List 返回一页提现单与总数；statusDB 为 nil 表示不过滤。
func (r *FinanceReferralWithdrawalRepo) List(
	ctx context.Context, statusDB *int8, limit, offset int,
) ([]finance.ReferralWithdrawal, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	if limit <= 0 {
		return nil, 0, errors.New("adapter: 提现列表必须带正数 limit")
	}

	rows, err := r.queries(ctx).ListAdminReferralWithdrawals(ctx,
		dbgen.ListAdminReferralWithdrawalsParams{
			Status: nullInt16FromPtr(statusDB),
			Limit:  int32Limit(limit),
			Offset: int32Limit(offset),
		})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询推荐提现列表失败: %w", err)
	}

	total, err := r.queries(ctx).CountAdminReferralWithdrawals(ctx, nullInt16FromPtr(statusDB))
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计推荐提现列表失败: %w", err)
	}

	out := make([]finance.ReferralWithdrawal, 0, len(rows))
	for i := range rows {
		out = append(out, toFinanceReferralWithdrawal(
			rows[i].ID, rows[i].UserID, rows[i].AmountCents, rows[i].Method,
			rows[i].AccountNo, rows[i].Status, rows[i].PaymentNo,
			rows[i].Remark, rows[i].Operator, rows[i].PaidAt, rows[i].CreatedAt,
		))
	}
	return out, total, nil
}

// Get 已在接口中移除（本批只交付列表）。原因：`db/queries/finance/referral_withdrawals.sql`
// 只登记了列表与计数两条语句，没有单条查询；用一个「总是返回错误」的方法占位，
// 只会让调用方以为能力已就绪。写端点落地时一并补 `GetReferralWithdrawalByID` +
// sqlc generate + 本方法，三件事必须同批完成。

// toFinanceReferralWithdrawal 把生成物的一行转成域模型。
//
// 参数逐个传入而不是直接收 `dbgen.ListAdminReferralWithdrawalsRow`：
// 域模型映射与 sqlc 生成物的类型解耦，将来单条查询生成不同的 Row 类型时
// 可以直接复用同一份映射（两块各写一遍迟早出现「列表脱敏了、详情没脱敏」）。
func toFinanceReferralWithdrawal(
	id, userID uint64,
	amountCents int64,
	method, accountNo string,
	status int8,
	paymentNo, remark, operator sql.NullString,
	paidAt, createdAt sql.NullTime,
) finance.ReferralWithdrawal {
	return finance.ReferralWithdrawal{
		ID:          id,
		UserID:      userID,
		AmountCents: amountCents,
		Method:      method,
		// 脱敏走 identity.MaskAccount（与会员端同一份实现，见 referral_read.go）。
		AlipayAccountMasked: maskWithdrawalAccount(method, accountNo),
		Status:              finance.ReferralWithdrawalStatusFromDB(status),
		// reject_reason 映射自 remark：DB 没有独立列（000021 未建），
		// 旧系统同样把驳回原因写进 remark（ReferralService.php:1479）。
		RejectReason: remark.String,
		VoucherNo:    paymentNo.String,
		ReviewerName: operator.String,
		CreatedAt:    nullTimeOrZero(createdAt),
		PaidAt:       nullTimeToPtr(paidAt),
	}
}
