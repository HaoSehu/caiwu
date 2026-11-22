package adapter

// 推荐域的两个写路径适配器：
//
//	ReferralAccountRepo         → finance.ReferralRepository（四列余额 + 乐观锁）
//	ReferralWithdrawalActionRepo → finance.ReferralWithdrawalActionRepository
//	                              （提现单行锁读 / 凭证号查重 / CAS 打款）
//
// # 为什么两者都要严格走事务作用域
//
// 推荐余额与提现单是**两条独立的资金事实**，但它们的写路径都遵循同一个模式：
//
//	读当前值 → 业务判定 → 写新值
//
// 若「读」不在事务内（autocommit），锁在语句结束即释放，判定与写入之间
// 会被并发请求穿透：
//
//   - 余额：两个并发「提现申请」各自读到 available=100，各自判定足够，
//     各自扣减 → 总额凭空多出一笔（丢更新）；
//   - 提现单：两个并发「确认打款」各自查空 payment_no，各自通过 → 同一笔
//     支付流水被记到两张单上（重复打款）。
//
// 因此两个仓储的读方法在**没有事务作用域时一律 fail-closed**，而不是
// 静默降级成普通读——降级后接口签名不变、测试仍绿，只有并发下丢钱。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/finance"
)

// ─────────────────────────────────────────────────────────────
// 推荐账户余额（finance.ReferralRepository）
// ─────────────────────────────────────────────────────────────

// ReferralAccountRepo 实现 `finance.ReferralRepository`。
type ReferralAccountRepo struct {
	db *sql.DB
}

// NewReferralAccountRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewReferralAccountRepo(db *sql.DB) (*ReferralAccountRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ReferralAccountRepo{db: db}, nil
}

var _ finance.ReferralRepository = (*ReferralAccountRepo)(nil)

const referralAccountColumns = `id, user_id, frozen_cents, available_cents,
       pending_withdrawal_cents, withdrawn_cents, version, updated_at`

// GetByUser 读取推荐账户；不存在返回 `finance.ErrReferralAccountNotFound`。
func (r *ReferralAccountRepo) GetByUser(ctx context.Context, userID uint64) (*finance.ReferralAccount, error) {
	exec, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	row := exec.QueryRowContext(ctx,
		`SELECT `+referralAccountColumns+` FROM referral_accounts WHERE user_id = ?`, userID)
	acc, scanErr := scanReferralAccount(row)
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil, finance.ErrReferralAccountNotFound
		}
		return nil, fmt.Errorf("adapter: 读取推荐账户失败: %w", scanErr)
	}
	return acc, nil
}

// GetForUpdate 行锁读推荐账户，**必须在事务内**。
//
// 无事务作用域时返回错误而不是普通读：autocommit 下 `FOR UPDATE` 的锁
// 在语句结束即释放，整个「读-算-写」保护是空的（见文件头）。
func (r *ReferralAccountRepo) GetForUpdate(ctx context.Context, userID uint64) (*finance.ReferralAccount, error) {
	if scopeFrom(ctx) == nil {
		return nil, errors.New("adapter: 推荐账户行锁读必须在事务内（否则锁在语句结束时即释放）")
	}
	exec, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	row := exec.QueryRowContext(ctx,
		`SELECT `+referralAccountColumns+` FROM referral_accounts WHERE user_id = ? FOR UPDATE`, userID)
	acc, scanErr := scanReferralAccount(row)
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil, finance.ErrReferralAccountNotFound
		}
		return nil, fmt.Errorf("adapter: 行锁读取推荐账户失败: %w", scanErr)
	}
	return acc, nil
}

// EnsureAccount 幂等开户（uk_user + INSERT IGNORE）。
//
// 契约要求本方法可安全重复调用与并发调用：已存在即无副作用。
// 不需要事务作用域——单条 INSERT IGNORE 自身原子。
func (r *ReferralAccountRepo) EnsureAccount(ctx context.Context, userID uint64) error {
	if userID == 0 {
		return errors.New("adapter: userID 不能为 0")
	}
	exec, err := r.executor(ctx)
	if err != nil {
		return err
	}
	if _, eerr := exec.ExecContext(ctx,
		`INSERT IGNORE INTO referral_accounts (user_id, version) VALUES (?, 0)`, userID); eerr != nil {
		return fmt.Errorf("adapter: 推荐账户开户失败: %w", eerr)
	}
	return nil
}

// UpdateWithVersion 以乐观锁写回四列余额。
//
// 比对的是 **`a.Version - 1`**：调用方已把 Version 自增过，DB 里还是旧值。
// 写成比对 `a.Version` 会让每次更新都「成功但影响 0 行」，表现为静默丢更新。
func (r *ReferralAccountRepo) UpdateWithVersion(ctx context.Context, a *finance.ReferralAccount) (int64, error) {
	if a == nil {
		return 0, errors.New("adapter: UpdateWithVersion 的账户不能为 nil")
	}
	if a.Version == 0 {
		return 0, errors.New("adapter: UpdateWithVersion 要求 Version 已自增（当前为 0）")
	}
	exec, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	res, execErr := exec.ExecContext(ctx,
		`UPDATE referral_accounts
SET frozen_cents = ?, available_cents = ?, pending_withdrawal_cents = ?,
    withdrawn_cents = ?, version = ?
WHERE user_id = ? AND version = ?`,
		a.FrozenCents, a.AvailableCents, a.PendingWithdrawalCents, a.WithdrawnCents,
		a.Version, a.UserID, a.Version-1)
	if execErr != nil {
		return 0, fmt.Errorf("adapter: 更新推荐账户失败: %w", execErr)
	}
	n, rowsErr := res.RowsAffected()
	if rowsErr != nil {
		return 0, fmt.Errorf("adapter: 读取推荐账户更新行数失败: %w", rowsErr)
	}
	return n, nil
}

// InTx 在一个事务内执行 fn。
func (r *ReferralAccountRepo) InTx(ctx context.Context, fn func(context.Context) error) error {
	if fn == nil {
		return errors.New("adapter: InTx 的回调不能为 nil")
	}
	if scopeFrom(ctx) != nil {
		return fn(ctx)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启推荐账户事务失败: %w", err)
	}
	if fnErr := fn(withTxScope(ctx, &txScope{tx: tx, q: nil})); fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚推荐账户事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cErr := tx.Commit(); cErr != nil {
		return fmt.Errorf("adapter: 提交推荐账户事务失败: %w", cErr)
	}
	return nil
}

func (r *ReferralAccountRepo) executor(ctx context.Context) (identityExecer, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("adapter: 推荐账户仓储未初始化")
	}
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return nil, errIdentityScopeTxNil
		}
		return s.tx, nil
	}
	return r.db, nil
}

// scanReferralAccount 按 referralAccountColumns 的顺序扫描。
func scanReferralAccount(row identityScanner) (*finance.ReferralAccount, error) {
	var a finance.ReferralAccount
	if err := row.Scan(&a.ID, &a.UserID, &a.FrozenCents, &a.AvailableCents,
		&a.PendingWithdrawalCents, &a.WithdrawnCents, &a.Version, &a.UpdatedAt); err != nil {
		return nil, err
	}
	return &a, nil
}
