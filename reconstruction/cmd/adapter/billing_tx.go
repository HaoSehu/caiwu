package adapter

// billing 域的事务边界。
//
// # 为什么需要
//
// `billing.PlaceOrderService` 要求「订单 + 账单」同事务，
// `billing.ActivateService` 要求「重读账单（行锁）+ 开通 + 清标记」同一事务
// （`InvoiceFreshReader.GetForUpdate` 的 FOR UPDATE 只有在事务内才持有到提交）。
//
// # 事务如何传到适配器
//
// `RunInTx` 的回调只收到 `context.Context`，因此沿用 `txscope.go` 的既有约定：
// 把本次事务的 `*sql.Tx` 挂到 ctx 上，适配器用 `billingConn` 取「当前连接」。
// **所有手写 SQL 都必须经 billingConn**，否则 fn 里的查询走的是自动提交连接，
// 行锁在语句结束即释放——「重读 → 开通」的保护就形同虚设。
//
// 复用 `txScope` 而不是另建一套：同一个事务可能同时被 finance 与 billing 的
// 适配器使用（如退款同时动台账与账单），两套上下文会让其中一方看不到事务。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/billing"
)

// billingQuerier 是 *sql.DB 与 *sql.Tx 的公共执行面。
type billingQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// billingConn 返回「当前应当使用的连接」：事务内用事务，否则用连接池。
func billingConn(ctx context.Context, db *sql.DB) billingQuerier {
	if s := scopeFrom(ctx); s != nil && s.tx != nil {
		return s.tx
	}
	return db
}

// BillingTxRunner 把 `*sql.DB` 适配成 `billing.TxRunner`。
type BillingTxRunner struct {
	db *sql.DB
}

// NewBillingTxRunner 构造事务执行器；nil DB 直接拒绝（fail-closed）。
func NewBillingTxRunner(db *sql.DB) (*BillingTxRunner, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingTxRunner{db: db}, nil
}

// 编译期断言。
var _ billing.TxRunner = (*BillingTxRunner)(nil)

// RunInTx 在一个事务内执行 fn。
//
// 提交/回滚策略与 `FinanceAccountRepo.InTx` 一致：
//   - fn 出错 → 回滚，回滚失败并入错误（连接可能已损坏，这个信息不能丢）；
//   - 提交失败 → 直接返回；
//   - 提交成功后再 Rollback 一次清理（database/sql 推荐做法，返回 ErrTxDone 属正常）。
func (r *BillingTxRunner) RunInTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if r == nil || r.db == nil {
		return errBillingAdapterNotReady
	}
	if fn == nil {
		return errors.New("adapter: RunInTx 的回调不能为 nil")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启 billing 事务失败: %w", err)
	}
	// 事务作用域同时带上 Queries：sqlc 生成的查询（CountOrdersByUser 等）
	// 若在同一事务内被调用，也需要走事务连接。
	scope := &txScope{tx: tx, q: dbgen.New(tx)}
	fnErr := fn(withTxScope(ctx, scope))

	if fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚 billing 事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交 billing 事务失败: %w", cerr)
	}
	if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
		return fmt.Errorf("adapter: 提交后清理 billing 事务失败: %w", rbErr)
	}
	return nil
}
