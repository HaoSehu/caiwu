package adapter

// referral 域的只读仓储适配器（第 1 批）。
//
// # 对应关系
//
//	ReferralReadRepo → referral.RewardRepository
//	                 → referral.LedgerRepository
//	                 → referral.WithdrawalRepository
//	                 → referral.AdminAggregateRepository
//
// 四者都只依赖 `*sql.DB` + `dbgen`，合并到同一个类型可减少装配层的 nil 判断
// （同 SMSReadRepo 的理由）。第 2 批的提现写入与 `referral_accounts` 仓储
// 会各自独立成类型（依赖不同：一个要事务/行锁，一个要 finance 的行锁记账）。
//
// # 列裁剪与脱敏（本文件最重要的两条约束）
//
//   - 提现列表**不 SELECT `account_name`**：完整姓名不进入 Go 内存。
//     `account_no` 会进入内存，但**只用于 `identity.MaskAccount` 脱敏**，
//     脱敏结果才是 `referral.Withdrawal.AlipayAccountMasked`；
//     原始账号不进领域模型、不进响应。
//   - 奖励列表的 `referee_masked` 来自 `ListReferredEmailsByUserIDs` +
//     `identity.MaskEmail`。**脱敏算法只有 identity 的一份实现**：
//     本文件不自写掩码，避免与写入路径分叉出两套结果。
//
// `referral_read_test.go` 用三重断言钉死这两条（SQL 文本、结构体字段、JSON 输出）。
//
// # 为什么 COUNT 与 LIST 分别走生成方法
//
// sqlc 把 `CountRewardsByReferrer` / `ListRewardsByReferrer` 生成成两个独立方法，
// WHERE 是否一致靠**写 SQL 时逐字复制**保证（本文件无法校验）。
// `db/queries/referral/referral.sql` 的注释已写明这条约定；
// 测试用 sqlmock 分别断言两者的参数顺序，至少能拦住「参数传错」这一类。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/referral"
)

// errReferralReadRepoNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP handler
// 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var errReferralReadRepoNotReady = errors.New(
	"adapter: referral 只读仓储未初始化（请用 NewReferralReadRepo 构造）")

// ReferralReadRepo 实现 referral 域的奖励/流水/提现只读契约与 admin 全站聚合。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewReferralReadRepo 构造。
type ReferralReadRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewReferralReadRepo 构造只读仓储；nil DB 直接拒绝（fail-closed）。
func NewReferralReadRepo(db *sql.DB) (*ReferralReadRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（ReferralReadRepo）")
	}
	return &ReferralReadRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ referral.RewardRepository         = (*ReferralReadRepo)(nil)
	_ referral.LedgerRepository         = (*ReferralReadRepo)(nil)
	_ referral.WithdrawalRepository     = (*ReferralReadRepo)(nil)
	_ referral.AdminAggregateRepository = (*ReferralReadRepo)(nil)
)

// ready 报告适配器是否已构造。
func (r *ReferralReadRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errReferralReadRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 奖励
// ─────────────────────────────────────────────────────────────

// ListRewards 按推荐人分页；statusDB 为 nil 表示不过滤。
func (r *ReferralReadRepo) ListRewards(
	ctx context.Context, referrerUserID uint64, statusDB *int8, limit, offset int,
) ([]referral.Reward, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if referrerUserID == 0 {
		return nil, errors.New("adapter: 奖励列表必须带 referrer_user_id")
	}

	rows, err := r.q.ListRewardsByReferrer(ctx, dbgen.ListRewardsByReferrerParams{
		ReferrerUserID: referrerUserID,
		Status:         nullInt16FromPtr(statusDB),
		Limit:          int32Limit(limit),
		Offset:         int32Limit(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询推荐奖励失败: %w", err)
	}
	if len(rows) == 0 {
		return []referral.Reward{}, nil
	}

	// 批量取被推荐人邮箱（一次查询，避免 N+1）。
	ids := make([]uint64, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].ReferredUserID)
	}
	masked, err := r.maskedEmails(ctx, ids)
	if err != nil {
		return nil, err
	}

	out := make([]referral.Reward, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		out = append(out, referral.Reward{
			ID:                row.ID,
			ReferredUserID:    row.ReferredUserID,
			RefereeMasked:     masked[row.ReferredUserID],
			OrderAmountCents:  row.OrderAmountCents,
			RewardRateBps:     row.RewardRateBps,
			RewardAmountCents: row.RewardAmountCents,
			Status:            referral.RewardStatusFromDB(row.Status),
			AvailableAt:       nullTimeToPtr(row.AvailableAt),
			ReleasedAt:        nullTimeToPtr(row.ReleasedAt),
			CreatedAt:         nullTimeOrZero(row.CreatedAt),
		})
	}
	return out, nil
}

// CountRewards 与 ListRewards 同 WHERE 的配对数。
func (r *ReferralReadRepo) CountRewards(
	ctx context.Context, referrerUserID uint64, statusDB *int8,
) (int, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if referrerUserID == 0 {
		return 0, errors.New("adapter: 奖励计数必须带 referrer_user_id")
	}
	n, err := r.q.CountRewardsByReferrer(ctx, dbgen.CountRewardsByReferrerParams{
		ReferrerUserID: referrerUserID,
		Status:         nullInt16FromPtr(statusDB),
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计推荐奖励失败: %w", err)
	}
	return clampToInt(n), nil
}

// maskedEmails 批量取邮箱并脱敏。
//
// 返回 map[userID]maskedEmail；无邮箱的用户不在 map 里（取值为零值空串）。
// **查询失败不降级为空**：静默丢掉 mask 会让列表里出现一片空白，
// 而「为什么这个奖励没有推荐人邮箱」是没法从响应里区分的。
func (r *ReferralReadRepo) maskedEmails(ctx context.Context, ids []uint64) (map[uint64]string, error) {
	out := make(map[uint64]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.q.ListReferredEmailsByUserIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询被推荐人邮箱失败: %w", err)
	}
	for i := range rows {
		out[rows[i].ID] = identity.MaskEmail(rows[i].Email.String)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 推荐账户流水
// ─────────────────────────────────────────────────────────────

// ListLedgerEntries 按用户分页。
//
// **事件集合过滤**：sqlc 生成的是单值 `event_type` 过滤。本域契约的
// `adjustment` 目前只对应 `reward_reversed` 一个 DB 词，因此可以直接取
// 集合首元素；若将来一个契约类型对应多个 DB 词，必须改成 `IN (...)` 查询
// （**不要**在这里用循环 + 内存合并：那会破坏 LIMIT 语义）。
//
// 当前调用方（service）保证 `events` 长度为 0 或 1；
// 长度 >1 时本函数返回错误而不是静默只用一个——静默丢筛选条件
// 会让运营看到比预期多的数据且毫无提示。
func (r *ReferralReadRepo) ListLedgerEntries(
	ctx context.Context, userID uint64, events []string, limit, offset int,
) ([]referral.LedgerEntry, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 推荐流水必须带 user_id")
	}
	eventArg, err := singleEventArg(events)
	if err != nil {
		return nil, err
	}

	rows, err := r.q.ListAccountLogsByUser(ctx, dbgen.ListAccountLogsByUserParams{
		UserID:    userID,
		EventType: eventArg,
		Limit:     int32Limit(limit),
		Offset:    int32Limit(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询推荐流水失败: %w", err)
	}

	out := make([]referral.LedgerEntry, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		apiType := referral.LedgerTypeFromDB(row.EventType)
		out = append(out, referral.LedgerEntry{
			ID:          row.ID,
			Type:        apiType,
			ChangeCents: row.ChangeCents,
			// balance_after 从四列快照里按事件类型挑，不重算（见 model.go 注释）。
			BalanceAfterCents: referral.LedgerBalanceAfter(
				apiType, row.FrozenCents, row.AvailableCents,
				row.PendingWithdrawalCents, row.WithdrawnCents,
			),
			CreatedAt: row.CreatedAt,
		})
	}
	return out, nil
}

// CountLedgerEntries 与 List 同 WHERE 的配对数。
func (r *ReferralReadRepo) CountLedgerEntries(
	ctx context.Context, userID uint64, events []string,
) (int, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if userID == 0 {
		return 0, errors.New("adapter: 推荐流水计数必须带 user_id")
	}
	eventArg, err := singleEventArg(events)
	if err != nil {
		return 0, err
	}
	n, err := r.q.CountAccountLogsByUser(ctx, dbgen.CountAccountLogsByUserParams{
		UserID:    userID,
		EventType: eventArg,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计推荐流水失败: %w", err)
	}
	return clampToInt(n), nil
}

// singleEventArg 把事件集合转成单值 sql.NullString。
//
// 空集合 → 无效值（不过滤）；长度 1 → 该值；长度 >1 → 错误（见 ListLedgerEntries）。
func singleEventArg(events []string) (sql.NullString, error) {
	switch len(events) {
	case 0:
		return sql.NullString{}, nil
	case 1:
		return sql.NullString{String: events[0], Valid: true}, nil
	default:
		return sql.NullString{}, fmt.Errorf(
			"adapter: 流水事件筛选支持单值，收到 %d 个（需改用 IN 查询）", len(events))
	}
}

// ─────────────────────────────────────────────────────────────
// 提现
// ─────────────────────────────────────────────────────────────

// ListWithdrawals 按用户分页；statusDB 为 nil 表示不过滤。
func (r *ReferralReadRepo) ListWithdrawals(
	ctx context.Context, userID uint64, statusDB *int8, limit, offset int,
) ([]referral.Withdrawal, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 提现列表必须带 user_id")
	}
	rows, err := r.q.ListWithdrawalsByUser(ctx, dbgen.ListWithdrawalsByUserParams{
		UserID: userID,
		Status: nullInt16FromPtr(statusDB),
		Limit:  int32Limit(limit),
		Offset: int32Limit(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询提现记录失败: %w", err)
	}

	out := make([]referral.Withdrawal, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		out = append(out, referral.Withdrawal{
			ID:          row.ID,
			AmountCents: row.AmountCents,
			Method:      row.Method,
			// 脱敏走 identity.MaskAccount（与写入路径同一份实现）。
			// method=balance 时 account_no 为空 → 脱敏后仍为空 → DTO 输出 null。
			AlipayAccountMasked: maskWithdrawalAccount(row.Method, row.AccountNo),
			Status:              referral.WithdrawalStatusFromDB(row.Status),
			// reject_reason 映射自 remark（DB 无独立列，见 model.go 注释）。
			RejectReason: row.Remark.String,
			VoucherNo:    row.PaymentNo.String,
			ReviewerName: row.Operator.String,
			CreatedAt:    nullTimeOrZero(row.CreatedAt),
			PaidAt:       nullTimeToPtr(row.PaidAt),
		})
	}
	return out, nil
}

// CountWithdrawals 与 List 同 WHERE 的配对数。
func (r *ReferralReadRepo) CountWithdrawals(
	ctx context.Context, userID uint64, statusDB *int8,
) (int, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if userID == 0 {
		return 0, errors.New("adapter: 提现计数必须带 user_id")
	}
	n, err := r.q.CountWithdrawalsByUser(ctx, dbgen.CountWithdrawalsByUserParams{
		UserID: userID,
		Status: nullInt16FromPtr(statusDB),
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计提现记录失败: %w", err)
	}
	return clampToInt(n), nil
}

// maskWithdrawalAccount 只对支付宝方式脱敏。
//
// `method=balance`（转余额）没有收款账号，历史数据可能有残留值——
// 一律不展示：展示「余额方式的支付宝账号」没有任何业务含义，
// 反而会多一处 PII 暴露面。
func maskWithdrawalAccount(method, accountNo string) string {
	if method != "alipay" {
		return ""
	}
	return identity.MaskAccount(accountNo)
}

// ─────────────────────────────────────────────────────────────
// admin 全站聚合
//
// 三条聚合各一条语句。**不按 from/to 过滤**（契约声明了但实现不支持，
// handler 层已把非空 from/to 转成 422，见 referral.AdminOverview）。
// 手工 SQL：sqlc 的多状态条件聚合会生成一大串 interface{} 参数，
// 而这里的语句是**纯常量**（无用户输入），符合「禁止拼接用户输入」的红线。
// ─────────────────────────────────────────────────────────────

// adminRewardTotalsSQL 全站奖励按状态聚合。
//
// 用 CAST(... AS SIGNED) 让驱动把结果扫进 int64：
// 裸 SUM 在无行时返回 NULL，且 MySQL 的 SUM 返回 DECIMAL 类型，
// 扫进 int64 会因类型不匹配失败。
const adminRewardTotalsSQL = `
SELECT
  CAST(COALESCE(SUM(CASE WHEN status = 0 THEN reward_amount_cents ELSE 0 END), 0) AS SIGNED),
  CAST(COALESCE(SUM(CASE WHEN status = 1 THEN reward_amount_cents ELSE 0 END), 0) AS SIGNED),
  CAST(COALESCE(SUM(CASE WHEN status = 2 THEN reward_amount_cents ELSE 0 END), 0) AS SIGNED)
FROM referral_referral_rewards`

// AdminRewardTotals 返回全站奖励合计（按状态分列）。
func (r *ReferralReadRepo) AdminRewardTotals(ctx context.Context) (referral.AdminRewardTotals, error) {
	var out referral.AdminRewardTotals
	if err := r.ready(); err != nil {
		return out, err
	}
	err := r.db.QueryRowContext(ctx, adminRewardTotalsSQL).Scan(
		&out.FrozenCents, &out.ReleasedCents, &out.ReversedCents)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 聚合查询恒返回一行（无数据时是 0 行）；走到这里说明语句本身异常，
			// 按错误冒出而不是静默返回零值——那会让 admin 以为「全站没有奖励」。
			return referral.AdminRewardTotals{}, fmt.Errorf("adapter: 全站奖励聚合无返回行（语句异常）: %w", err)
		}
		return referral.AdminRewardTotals{}, fmt.Errorf("adapter: 全站奖励聚合失败: %w", err)
	}
	return out, nil
}

// adminWithdrawalTotalsSQL 全站提现按状态聚合。
const adminWithdrawalTotalsSQL = `
SELECT
  CAST(COALESCE(SUM(CASE WHEN status = 0 THEN amount_cents ELSE 0 END), 0) AS SIGNED),
  CAST(COALESCE(SUM(CASE WHEN status = 1 THEN amount_cents ELSE 0 END), 0) AS SIGNED),
  CAST(COALESCE(SUM(CASE WHEN status = 3 THEN amount_cents ELSE 0 END), 0) AS SIGNED),
  CAST(COALESCE(SUM(CASE WHEN status = 2 THEN amount_cents ELSE 0 END), 0) AS SIGNED),
  CAST(COALESCE(SUM(CASE WHEN status = 4 THEN amount_cents ELSE 0 END), 0) AS SIGNED)
FROM referral_referral_withdrawals`

// AdminWithdrawalTotals 返回全站提现合计（按状态分列）。
func (r *ReferralReadRepo) AdminWithdrawalTotals(ctx context.Context) (referral.AdminWithdrawalTotals, error) {
	var out referral.AdminWithdrawalTotals
	if err := r.ready(); err != nil {
		return out, err
	}
	err := r.db.QueryRowContext(ctx, adminWithdrawalTotalsSQL).Scan(
		&out.PendingCents, &out.ApprovedCents, &out.PaidCents,
		&out.RejectedCents, &out.FailedCents)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return referral.AdminWithdrawalTotals{}, fmt.Errorf("adapter: 全站提现聚合无返回行（语句异常）: %w", err)
		}
		return referral.AdminWithdrawalTotals{}, fmt.Errorf("adapter: 全站提现聚合失败: %w", err)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// nullInt16FromPtr 把可空 int8 筛选值转成 sql.NullInt16。
//
// 用 NullInt16 而不是 NullInt64：sqlc 生成的 status 参数是 sql.NullInt16
// （DB 列是 TINYINT）。类型不匹配无法传参。
func nullInt16FromPtr(v *int8) sql.NullInt16 {
	if v == nil {
		return sql.NullInt16{}
	}
	return sql.NullInt16{Int16: int16(*v), Valid: true}
}

// nullTimeToPtr 把 sql.NullTime 转成 *time.Time；无效值为 nil。
func nullTimeToPtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

// nullTimeOrZero 把 sql.NullTime 转成 time.Time；无效值返回零值。
//
// **只用于必填时间**（created_at）。可空时间必须用 nullTimeToPtr，
// 用零值冒充 null 会让「未打款」显示成「0001-01-01 已打款」。
func nullTimeOrZero(t sql.NullTime) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time
}

// int32Limit 把分页参数转成 int32（sqlc 生成物用 int32）。
//
// 负数/零回落成 0：LIMIT 0 返回空集，比让 DB 报语法错误更容易发现
// （service 层已用 httpx.ParsePage 保证 >=1，这里是纵深防御）。
func int32Limit(v int) int32 {
	if v <= 0 {
		return 0
	}
	const maxInt32 = int(1<<31 - 1)
	if v > maxInt32 {
		return int32(maxInt32)
	}
	return int32(v)
}

// clampToInt 把 int64 计数收敛到 int（防 32 位平台溢出）。
func clampToInt(n int64) int {
	const maxInt = int64(^uint(0) >> 1)
	if n <= 0 {
		return 0
	}
	if n > maxInt {
		return int(maxInt)
	}
	return int(n)
}
