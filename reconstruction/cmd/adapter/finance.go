package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/finance"
)

// FinanceAccountRepo 把 `dbgen.Queries` 适配成 `finance.AccountRepository`。
//
// **只做形状转换与事务边界**：余额是否够、能不能扣由 finance 域判断。
type FinanceAccountRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewFinanceAccountRepo 构造适配器。
//
// 需要 `*sql.DB` 是为了实现 `InTx`——`dbgen.Queries` 不暴露底层连接，
// 而事务必须由 `*sql.Tx` 派生新的 Queries。
func NewFinanceAccountRepo(db *sql.DB) (*FinanceAccountRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceAccountRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：本适配器满足 finance 的仓储契约。
var _ finance.AccountRepository = (*FinanceAccountRepo)(nil)

// GetByUser 读账户（不加锁）。
func (r *FinanceAccountRepo) GetByUser(ctx context.Context, userID uint64, currency finance.Currency) (*finance.Account, error) {
	row, err := r.queries(ctx).GetAccountByUser(ctx, dbgen.GetAccountByUserParams{
		UserID:   userID,
		Currency: string(currency),
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 转成域哨兵：调用方需要区分「账户还没建」与「查询失败」
			return nil, finance.ErrAccountNotFound
		}
		return nil, fmt.Errorf("adapter: 查询账户失败: %w", err)
	}
	return toFinanceAccount(&row), nil
}

// createAccountSQL 幂等开户：撞 `uk_user_currency` 时静默跳过。
//
// 用 `INSERT IGNORE` 而不是「先查后插 + 唯一键报错重读」：并发开户时
// 两个请求都在查空之后插入，后者必然撞键。让 DB 的唯一键做仲裁，
// 应用层只负责回读结果——少一次「捕获错误再分类」的脆弱路径。
//
// **可用 `INSERT IGNORE` 的前提**：本表除主键/唯一键外没有其它会被静默
// 忽略的错误（如 NOT NULL 缺值）。这里列全了全部非默认列，缺值情况不会出现；
// 若将来加 NOT NULL 无默认值的列，这条语句会变成静默写入失败，必须同步复核。
const createAccountSQL = `
INSERT IGNORE INTO finance_accounts (user_id, currency, available_cents, frozen_cents, version)
VALUES (?, ?, 0, 0, 0)`

// Create 幂等开户：已存在则返回既有账户，否则插入零余额账户并读回。
//
// **必须回读而不是自己拼 Account**：自增 ID 与 DB 默认值（created_at 等）
// 只有库知道；拼一个内存对象返回会给调用方一个「看起来有 ID 但库里对不上」
// 的账户，后续 ApplyDeltaWithLock 会用错 ID 更新到别的行。
func (r *FinanceAccountRepo) Create(ctx context.Context, userID uint64, currency finance.Currency) (*finance.Account, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("adapter: DB 未初始化（请用 NewFinanceAccountRepo 构造）")
	}
	if userID == 0 {
		return nil, errors.New("adapter: 开户必须带 user_id")
	}
	if !currency.Valid() {
		return nil, fmt.Errorf("adapter: 不支持的币种 %q", currency)
	}
	// 走 billingConn 而不是 r.q：开户可能在事务内被调用（如注册 + 开户同事务），
	// 此时必须落到同一个连接上，否则事务回滚时账户行仍在。
	if _, err := billingConn(ctx, r.db).ExecContext(ctx, createAccountSQL,
		userID, string(currency)); err != nil {
		return nil, fmt.Errorf("adapter: 开户失败（user=%d currency=%s）: %w", userID, currency, err)
	}
	// 无论本次是「新插入」还是「撞键跳过」，回读都能拿到权威行。
	row, err := r.queries(ctx).GetAccountByUser(ctx, dbgen.GetAccountByUserParams{
		UserID:   userID,
		Currency: string(currency),
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 开户后回读账户失败（user=%d）: %w", userID, err)
	}
	return toFinanceAccount(&row), nil
}

// GetForUpdate 行锁读，**必须在事务内调用**。
//
// 这是 `SELECT … FOR UPDATE`，行锁在事务结束时释放。
// 若在 autocommit 下调用，锁会在语句结束时立即释放——
// 这正是 finance 域要求 `ApplyDeltaWithLock` 必须收 `TxContext` 的原因。
func (r *FinanceAccountRepo) GetForUpdate(ctx context.Context, userID uint64, currency finance.Currency) (*finance.Account, error) {
	row, err := r.queries(ctx).GetAccountForUpdate(ctx, dbgen.GetAccountForUpdateParams{
		UserID:   userID,
		Currency: string(currency),
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, finance.ErrAccountNotFound
		}
		return nil, fmt.Errorf("adapter: 行锁读账户失败: %w", err)
	}
	return toFinanceAccount(&row), nil
}

// UpdateWithVersion 以乐观锁更新余额。
//
// **CAS 语义**：仅当 DB 中 `version = a.Version - 1` 时才更新。
// 返回受影响行数：0 表示版本已被别人改过。
func (r *FinanceAccountRepo) UpdateWithVersion(ctx context.Context, a *finance.Account) (int64, error) {
	if a == nil {
		return 0, errors.New("adapter: 账户不能为 nil")
	}
	res, err := r.queries(ctx).UpdateAccountWithVersion(ctx, dbgen.UpdateAccountWithVersionParams{
		AvailableCents: a.AvailableCents,
		FrozenCents:    a.FrozenCents,
		// 域模型在调用前已把 Version 自增；DB 里存的仍是**旧**值，
		// 所以 CAS 的期望值是 a.Version-1。
		Version: a.Version - 1,
		ID:      a.ID,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 更新账户失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取受影响行数失败: %w", err)
	}
	return affected, nil
}

// InTx 在一个事务内执行 fn。
//
// 用 `*sql.Tx` 构造一个**绑定该事务的 Queries**，这样 fn 里通过本适配器
// 发出的查询都走同一事务——行锁才真正生效。
func (r *FinanceAccountRepo) InTx(ctx context.Context, fn func(ctx context.Context) error) error {
	// **先查 nil**：零值适配器（如测试里 &FinanceAccountRepo{}）调用本方法
	// 会因 r.db 为 nil 而 panic——而 panic 在 HTTP handler 里会变成 500，
	// 把「装配错误」伪装成「服务端 bug」。
	if r.db == nil {
		return errors.New("adapter: DB 未初始化（请用 NewFinanceAccountRepo 构造）")
	}
	if fn == nil {
		return errors.New("adapter: InTx 的回调不能为 nil")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启事务失败: %w", err)
	}
	// fn 拿到的 ctx 必须绑定到本事务：用事务内 Queries 的适配器
	// 覆盖 context 上的「当前事务」语义——见 txScope。
	scope := &txScope{tx: tx, q: dbgen.New(tx)}
	fnErr := fn(withTxScope(ctx, scope))

	if fnErr != nil {
		// 回滚并**把回滚失败并入错误**：回滚本身失败说明连接可能已损坏，
		// 这个信息不能让调用方丢掉（但主错误仍是 fnErr）。
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚事务失败: %w", rbErr))
		}
		return fnErr
	}

	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交事务失败: %w", cerr)
	}
	// 提交成功后**仍需 Rollback** —— 这是 database/sql 的推荐做法：
	// Commit 已成功时 Rollback 返回 ErrTxDone，无害；但若 Commit 内部
	// 已经出错却没返回（罕见），Rollback 能兜住。
	if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
		return fmt.Errorf("adapter: 提交后清理事务失败: %w", rbErr)
	}
	return nil
}

// toFinanceAccount 把 sqlc 行转成域模型。
//
// **只做字段搬运，不做业务判断**——阈值、可用性由域决定。
func toFinanceAccount(row *dbgen.FinanceAccount) *finance.Account {
	return &finance.Account{
		ID:             row.ID,
		UserID:         row.UserID,
		Currency:       finance.Currency(row.Currency),
		AvailableCents: row.AvailableCents,
		FrozenCents:    row.FrozenCents,
		Version:        row.Version,
	}
}
