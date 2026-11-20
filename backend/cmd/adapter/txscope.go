package adapter

import (
	"context"
	"database/sql"

	"caiwu/reconstruction/db/gen"
)

// txScope 是「当前事务」的载体。
//
// # 为什么需要它
//
// `finance.AccountRepository.InTx` 的契约是：
//
//	InTx(ctx, fn) —— fn 里通过**同一个仓储**发出的查询必须走同一事务，
//	这样 `SELECT … FOR UPDATE` 的行锁才能一直持有到提交。
//
// 但 `fn` 只收到一个 `context.Context`。若不在 ctx 上带事务句柄，
// fn 里的 `r.q.GetAccountForUpdate(...)` 仍走 `*sql.DB`（自动提交），
// **行锁在语句结束时立即释放**——整个「行锁 + CAS」的保护就是空的。
//
// 所以用 ctx 值传递把「当前事务的 Queries」带下去：
// 适配器的方法都先查 `scopeFrom(ctx)`，有就用事务内 Queries，没有才用 DB。
type txScope struct {
	tx *sql.Tx
	q  *dbgen.Queries
}

// txScopeKey 是 ctx 里存 txScope 的键。
//
// 用未导出的空结构体类型：包外无法构造同名键，避免被误覆盖。
type txScopeKey struct{}

// withTxScope 把事务作用域挂到 ctx 上。
func withTxScope(ctx context.Context, s *txScope) context.Context {
	return context.WithValue(ctx, txScopeKey{}, s)
}

// scopeFrom 取出 ctx 上的事务作用域；没有则返回 nil。
func scopeFrom(ctx context.Context) *txScope {
	if s, ok := ctx.Value(txScopeKey{}).(*txScope); ok {
		return s
	}
	return nil
}

// q 返回「当前应当使用的 Queries」：在事务内就用事务的，否则用 DB 的。
//
// **所有适配器方法都必须经过它**，而不是直接用 r.q。
// 这是行锁能生效的唯一前提。
func (r *FinanceAccountRepo) queries(ctx context.Context) *dbgen.Queries {
	if s := scopeFrom(ctx); s != nil {
		return s.q
	}
	return r.q
}
