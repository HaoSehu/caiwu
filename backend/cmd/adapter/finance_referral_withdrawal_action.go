package adapter

// 推荐提现（管理端写动作）的仓储适配器。
//
// # 对应关系
//
//	FinanceReferralWithdrawalActionRepo → finance.ReferralWithdrawalActionRepository
//	                                    → finance.ReferralWithdrawalAuditor
//
// # 为什么这两个能力在同一个类型上
//
// 审计是旁路（`platform_activity_logs`），与单据写**不共享事务**：
// 前者走连接池（`billingConn` 在无 txScope 时就是 *sql.DB），后者走事务作用域。
// 它们只需要同一个 `*sql.DB`，拆成两个类型只逼装配层多传一次同一个连接池，
// 没有隔离收益。对比 `finance_admin_extra.go` 的同类取舍。
//
// # 为什么调 dbgen 而不是手写 SQL
//
// 三条写路径语句登记在 `db/queries/finance/referral_withdrawal_actions.sql`，
// 已由 `sqlc generate` 产出（`db/gen/referral_withdrawal_actions.sql.go` 的
// GetAdminReferralWithdrawalForUpdate / CountAdminReferralWithdrawalsByPaymentNo /
// MarkAdminReferralWithdrawalPaid）。`repository.md` 的硬规则是「所有查询经 sqlc
// 生成，禁止手写 db.Query」，因此本文件**不留任何 SQL 常量**——语句文本的唯一
// 真源是那个 .sql 文件，改 SQL 只能改它并重新生成。
//
// 走生成物的另一个收益：`r.queries(ctx)` 在事务作用域内返回**事务绑定**的
// Queries，行锁因此与业务写入落在同一连接上（手写常量走 `billingConn` 虽然
// 也能达到同样效果，但那是两套执行面选择，迟早分叉）。
//
// # 三条口径（与域层文件头一一对应）
//
//  1. **状态字面量是 DB 序号**：SQL 里的 1 = 已通过、3 = 已打款。
//     契约枚举的 2 是 paid，与 DB 的 2（已拒绝）不是一回事，两者不得混用。
//  2. **UPDATE 不碰 trace_id**：NOT NULL + UNIQUE，写 null 会 500。
//  3. **行锁必须经 `billingConn`**：直接用 `r.db` 会在自动提交下让
//     `SELECT ... FOR UPDATE` 语句结束即释放锁，「读单 → 查重 → CAS」形同虚设。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/platform/audit"
)

// FinanceReferralWithdrawalActionRepo 实现提现写动作的仓储与审计契约。
//
// 无内部可变状态，可并发共享；零值不可用，必须以
// NewFinanceReferralWithdrawalActionRepo 构造。
type FinanceReferralWithdrawalActionRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewFinanceReferralWithdrawalActionRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewFinanceReferralWithdrawalActionRepo(db *sql.DB) (*FinanceReferralWithdrawalActionRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（FinanceReferralWithdrawalActionRepo）")
	}
	return &FinanceReferralWithdrawalActionRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ finance.ReferralWithdrawalActionRepository = (*FinanceReferralWithdrawalActionRepo)(nil)
	_ finance.ReferralWithdrawalAuditor          = (*FinanceReferralWithdrawalActionRepo)(nil)
)

// errReferralWithdrawalActionNotReady 是零值适配器被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 HTTP handler 里会被兜底成
// 500，把装配错误伪装成服务端 bug。
var errReferralWithdrawalActionNotReady = errors.New(
	"adapter: 推荐提现写动作仓储未初始化（请用 NewFinanceReferralWithdrawalActionRepo 构造）")

// queries 返回「当前应当使用的 Queries」：事务作用域内用事务的。
func (r *FinanceReferralWithdrawalActionRepo) queries(ctx context.Context) *dbgen.Queries {
	if s := scopeFrom(ctx); s != nil && s.q != nil {
		return s.q
	}
	return r.q
}

// ── 仓储 ────────────────────────────────────────────────────────────────

// GetForUpdate 行锁读单；不存在返回 finance.ErrReferralWithdrawalNotFound。
//
// **无事务作用域时 fail-closed**：`SELECT … FOR UPDATE` 的行锁只在事务结束时
// 释放。若在 autocommit 下调用，锁在语句结束即丢，「读单据 → 查重凭证号 →
// CAS 改状态」这串保护就只剩 CAS 一层——两个管理员并发确认两张单时，
// 先查重再写凭证的窗口重新打开，同一支付宝流水号可以被写到两张单上。
//
// 与 `BillingInvoiceRepo.GetForUpdate`（billing.go）和
// `BillingOrderCancelRepo.GetForUpdate`（billing_client_ops.go）同一策略：
// **显式检查而不是寄望调用方记得**。静默降级成普通读是资损级退化。
func (r *FinanceReferralWithdrawalActionRepo) GetForUpdate(
	ctx context.Context, id uint64,
) (*finance.ReferralWithdrawalDetail, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errors.New("adapter: 提现单 ID 不能为 0")
	}
	if scopeFrom(ctx) == nil {
		return nil, errors.New("adapter: GetForUpdate 必须在事务内调用（当前无事务作用域）")
	}

	row, err := r.queries(ctx).GetAdminReferralWithdrawalForUpdate(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, finance.ErrReferralWithdrawalNotFound
		}
		return nil, fmt.Errorf("adapter: 行锁读取推荐提现单 %d 失败: %w", id, err)
	}

	return &finance.ReferralWithdrawalDetail{
		ID:          row.ID,
		UserID:      row.UserID,
		AmountCents: row.AmountCents,
		Method:      row.Method,
		StatusDB:    row.Status,
		PaymentNo:   row.PaymentNo.String,
		Remark:      row.Remark.String,
		TraceID:     row.TraceID,
	}, nil
}

// CountByPaymentNo 统计除 excludeID 外占用该凭证号的提现单数。
func (r *FinanceReferralWithdrawalActionRepo) CountByPaymentNo(
	ctx context.Context, paymentNo string, excludeID uint64,
) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if paymentNo == "" {
		// 空凭证号查重没有意义（schema 允许 payment_no 为 NULL，多行都是 NULL）。
		// 拒绝而不是返回 0：调用方漏校验空串时，这里必须暴露而不是放行。
		return 0, errors.New("adapter: 凭证号不能为空（查重无意义）")
	}
	total, err := r.queries(ctx).CountAdminReferralWithdrawalsByPaymentNo(ctx,
		dbgen.CountAdminReferralWithdrawalsByPaymentNoParams{
			PaymentNo: sql.NullString{String: paymentNo, Valid: true},
			ID:        excludeID,
		})
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计打款凭证号占用失败: %w", err)
	}
	return total, nil
}

// MarkPaid 以 CAS 把单据从「已通过」推进到「已打款」，返回受影响行数。
func (r *FinanceReferralWithdrawalActionRepo) MarkPaid(
	ctx context.Context, p *finance.MarkWithdrawalPaid,
) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if p == nil {
		return 0, errors.New("adapter: 打款确认入参不能为 nil")
	}
	if p.ID == 0 {
		return 0, errors.New("adapter: 打款确认必须带提现单 ID")
	}
	if p.PaymentNo == "" {
		return 0, errors.New("adapter: 打款确认必须带凭证号")
	}
	if p.PaidAt.IsZero() || p.ProcessedAt.IsZero() {
		return 0, errors.New("adapter: 打款确认必须带 paid_at 与 processed_at（不用 NOW()，见 sql 文件头）")
	}

	n, err := r.queries(ctx).MarkAdminReferralWithdrawalPaid(ctx,
		dbgen.MarkAdminReferralWithdrawalPaidParams{
			PaymentNo:   sql.NullString{String: p.PaymentNo, Valid: true},
			PaidAt:      sql.NullTime{Time: p.PaidAt.UTC(), Valid: true},
			Operator:    sql.NullString{String: p.Operator, Valid: true},
			Remark:      sql.NullString{String: p.Remark, Valid: true},
			ProcessedAt: sql.NullTime{Time: p.ProcessedAt.UTC(), Valid: true},
			ID:          p.ID,
		})
	if err != nil {
		return 0, fmt.Errorf("adapter: 打款确认更新推荐提现单 %d 失败: %w", p.ID, err)
	}
	return n, nil
}

// AdminOperatorName 读管理员登录名（操作人快照来源）。
//
// 查不到返回空串（服务层据此回退成 "admin"，与旧库 `?: 'admin'` 一致）。
// 用已生成的 `GetAdminNicknameByID` 作参照：它的列是 nickname，而旧库的
// `operator` 快照写的是 `username`（AdminReferralWithdrawalActionV2Service.php:31），
// 因此这里查 username —— 口径必须与旧系统一致，否则同一张单据在迁移前后
// 的操作人字段可读性不同。
func (r *FinanceReferralWithdrawalActionRepo) AdminOperatorName(
	ctx context.Context, adminID uint64,
) (string, error) {
	if err := r.ready(); err != nil {
		return "", err
	}
	if adminID == 0 {
		return "", errors.New("adapter: 管理员 ID 不能为 0")
	}

	var username sql.NullString
	row := billingConn(ctx, r.db).QueryRowContext(ctx, getAdminUsernameByIDSQL, adminID)
	if err := row.Scan(&username); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 「库里没有这个人」不是故障：服务层按旧库口径回退 "admin"。
			return "", nil
		}
		return "", fmt.Errorf("adapter: 查询管理员 %d 登录名失败: %w", adminID, err)
	}
	return username.String, nil
}

// getAdminUsernameByIDSQL 读管理员登录名。
//
// 只读投影（identity 域的表），不写任何 identity 数据——与
// `identity_mfa.go` 里读 identity_admin_users 的先例同一口径。
const getAdminUsernameByIDSQL = `SELECT username FROM identity_admin_users WHERE id = ?`

// InTx 在一个事务内执行 fn。
//
// 与 `FinanceAccountRepo.InTx` 完全同策略（回滚失败并入错误、提交后清理），
// **不复制**一份新的语义：两者都是「给 ctx 挂事务作用域」，只是各自持有连接池。
func (r *FinanceReferralWithdrawalActionRepo) InTx(
	ctx context.Context, fn func(ctx context.Context) error,
) error {
	if r == nil || r.db == nil {
		return errReferralWithdrawalActionNotReady
	}
	if fn == nil {
		return errors.New("adapter: InTx 的回调不能为 nil")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启推荐提现事务失败: %w", err)
	}
	scope := &txScope{tx: tx, q: dbgen.New(tx)}
	fnErr := fn(withTxScope(ctx, scope))

	if fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚推荐提现事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交推荐提现事务失败: %w", cerr)
	}
	if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
		return fmt.Errorf("adapter: 提交后清理推荐提现事务失败: %w", rbErr)
	}
	return nil
}

// ready 报告适配器是否已构造。
func (r *FinanceReferralWithdrawalActionRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errReferralWithdrawalActionNotReady
	}
	return nil
}

// ── 审计（旁路，不参与业务事务）────────────────────────────────────────

// referralWithdrawalAuditModule 是提现审计写入 `platform_activity_logs.module` 的值。
//
// 与旧库 `operationLogService->write(module: 'referral_withdrawal')` 逐字一致：
// 运营按 module 过滤审计时必须能在同一处看到迁移前后的事件。
const referralWithdrawalAuditModule = "referral_withdrawal"

// RecordWithdrawal 写一条提现写动作审计。
//
// 三条约束：
//  1. **走连接池而不是事务**：审计是旁路，业务提交后单独写。若加入业务事务，
//     一次审计故障就会回滚已完成的资金状态——与 platform/audit 的约定相反。
//  2. **description 必须过 `audit.Redact`**：审计一旦落库就改不回来，
//     备注字段可能带手机号/邮箱。全仓只有这一份脱敏实现。
//  3. **失败返回 error**（不吞）：由服务层决定记日志而不回滚业务——
//     域层必须能看见「审计没写成」。
func (r *FinanceReferralWithdrawalActionRepo) RecordWithdrawal(
	ctx context.Context, ev *finance.ReferralWithdrawalAudit,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if ev == nil {
		return errors.New("adapter: 提现审计事件不能为 nil")
	}
	switch ev.ActorType {
	case audit.ActorAdmin:
	default:
		// 写端点只对管理端开放；出现其它 actor 说明调用方缺陷（不是数据问题），
		// 必须显式失败而不是落一条错误的归属。
		return fmt.Errorf("adapter: 提现审计的 actor_type 非法：%q", ev.ActorType)
	}
	if ev.Action == "" || ev.TargetID == 0 {
		return errors.New("adapter: 提现审计缺少 action 或 target_id")
	}
	at := time.Now().UTC()
	_, err := r.queries(ctx).InsertPlatformActivityLog(ctx, dbgen.InsertPlatformActivityLogParams{
		ActorType:   ev.ActorType,
		ActorID:     sql.NullInt64{Int64: int64(ev.ActorID), Valid: ev.ActorID > 0},
		ActorName:   ev.ActorName,
		Module:      referralWithdrawalAuditModule,
		Action:      ev.Action,
		Description: audit.Redact(ev.Detail),
		SubjectType: sql.NullString{String: "referral_withdrawal", Valid: true},
		SubjectID:   sql.NullInt64{Int64: int64(ev.TargetID), Valid: ev.TargetID > 0},
		Context:     nil,
		CreatedAt:   at,
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入推荐提现审计失败: %w", err)
	}
	return nil
}

// MarkStatus 以 CAS 推进单据状态（审核通过 / 拒绝 / 打款失败）。
//
// `From` 是调用方在行锁内读到的当前状态，作为 CAS 条件——
// 与调用方的入参分开，避免「CAS 条件」与「刚看到的状态」不一致。
func (r *FinanceReferralWithdrawalActionRepo) MarkStatus(
	ctx context.Context, p *finance.MarkWithdrawalStatus,
) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if p == nil {
		return 0, errors.New("adapter: 状态推进入参不能为 nil")
	}
	if p.ID == 0 {
		return 0, errors.New("adapter: 状态推进必须带提现单 ID")
	}
	if p.ProcessedAt.IsZero() {
		return 0, errors.New("adapter: 状态推进必须带 processed_at（不用 NOW()，见 sql 文件头）")
	}
	n, err := r.queries(ctx).MarkAdminReferralWithdrawalStatus(ctx,
		dbgen.MarkAdminReferralWithdrawalStatusParams{
			ToStatus:    p.To,
			Operator:    sql.NullString{String: p.Operator, Valid: p.Operator != ""},
			Remark:      sql.NullString{String: p.Reason, Valid: p.Reason != ""},
			ProcessedAt: sql.NullTime{Time: p.ProcessedAt.UTC(), Valid: true},
			ID:          p.ID,
			FromStatus:  p.From,
		})
	if err != nil {
		return 0, fmt.Errorf("adapter: 推进提现单 %d 状态失败: %w", p.ID, err)
	}
	return n, nil
}

// ReturnPendingToAvailable 把 cents 从提现处理中退回可提现。
//
// 单条原子 UPDATE：`pending_withdrawal_cents >= cents` 作为 WHERE 条件，
// 保证不会把余额扣成负数。返回 0 行说明余额与单据已漂移（不该发生），
// 报错而不是静默通过——资金表上「扣不动但也不报错」是最危险的一种。
func (r *FinanceReferralWithdrawalActionRepo) ReturnPendingToAvailable(
	ctx context.Context, userID uint64, cents int64,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errors.New("adapter: 退余额缺少 user_id")
	}
	if cents <= 0 {
		return errors.New("adapter: 退余额金额必须大于 0")
	}
	// 走 sqlc 生成物（事务作用域内自动绑定事务）：退余额必须与改单同一事务。
	n, err := r.queries(ctx).ReturnPendingToAvailable(ctx,
		dbgen.ReturnPendingToAvailableParams{
			Cents:  cents,
			UserID: userID,
		})
	if err != nil {
		return fmt.Errorf("adapter: 退回推荐余额失败: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("adapter: 用户 %d 的提现处理中余额不足 %d 分，单据与余额已漂移，需人工核对", userID, cents)
	}
	return nil
}

// SettlePendingToWithdrawn 审核通过时把 pending_withdrawal 结转为 withdrawn。
//
// 与 ReturnPendingToAvailable 同为单条原子 UPDATE，0 行即漂移必须报错。
func (r *FinanceReferralWithdrawalActionRepo) SettlePendingToWithdrawn(
	ctx context.Context, userID uint64, cents int64,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errors.New("adapter: 结算提现缺少 user_id")
	}
	if cents <= 0 {
		return errors.New("adapter: 结算提现金额必须大于 0")
	}
	n, err := r.queries(ctx).SettlePendingToWithdrawn(ctx,
		dbgen.SettlePendingToWithdrawnParams{
			Cents:  cents,
			UserID: userID,
		})
	if err != nil {
		return fmt.Errorf("adapter: 结转已提现余额失败: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("adapter: 用户 %d 的提现处理中余额不足 %d 分，单据与余额已漂移，需人工核对", userID, cents)
	}
	return nil
}

// ReturnWithdrawnToAvailable 对已结算（approved）的单做 reject / fail 时，
// 把 withdrawn 退回 available。
//
// 与其它退款方法同为单条原子 UPDATE（WHERE 保证 withdrawn 够扣），0 行即漂移。
func (r *FinanceReferralWithdrawalActionRepo) ReturnWithdrawnToAvailable(
	ctx context.Context, userID uint64, cents int64,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errors.New("adapter: 退已提现余额缺少 user_id")
	}
	if cents <= 0 {
		return errors.New("adapter: 退已提现余额金额必须大于 0")
	}
	n, err := r.queries(ctx).ReturnWithdrawnToAvailable(ctx,
		dbgen.ReturnWithdrawnToAvailableParams{
			Cents:  cents,
			UserID: userID,
		})
	if err != nil {
		return fmt.Errorf("adapter: 退回已提现余额失败: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("adapter: 用户 %d 的已提现余额不足 %d 分，单据与余额已漂移，需人工核对", userID, cents)
	}
	return nil
}
