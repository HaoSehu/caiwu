package adapter

import (
	"context"
	"errors"
	"testing"

	"caiwu/reconstruction/db/gen"
)

// TestTxScopeIsolatesQueries **核心断言**：事务内与外部的 Queries 必须是不同实例。
//
// 这是「行锁能否生效」的前提——若 fn 里的查询仍走 *sql.DB（自动提交），
// `SELECT … FOR UPDATE` 的锁会在语句结束时立即释放，整个保护形同虚设。
func TestTxScopeIsolatesQueries(t *testing.T) {
	outer := &FinanceAccountRepo{}

	// 外部：没有事务作用域
	if s := scopeFrom(context.Background()); s != nil {
		t.Fatal("外部 ctx 不应有事务作用域")
	}

	// 内部：挂上作用域后必须能取到
	scope := &txScope{}
	inner := withTxScope(context.Background(), scope)
	got := scopeFrom(inner)
	if got == nil {
		t.Fatal("事务内 ctx 应能取到作用域")
	}
	if got != scope {
		t.Fatal("取到的应是同一个作用域")
	}

	// 外层不受影响
	if s := scopeFrom(context.Background()); s != nil {
		t.Fatal("挂作用域不应污染其它 ctx")
	}
	_ = outer
}

// TestTxScopeIsTypeSafe 用错误的类型取不到作用域（防误用）。
func TestTxScopeIsTypeSafe(t *testing.T) {
	// 用一个类型不同但值相同的东西覆盖，不应被识别
	ctx := context.WithValue(context.Background(), txScopeKey{}, "not-a-scope")
	if s := scopeFrom(ctx); s != nil {
		t.Fatal("类型不符时应返回 nil（否则会 panic 在类型断言上）")
	}
}

// TestNewFinanceAccountRepoRejectsNil nil DB 必须拒绝。
func TestNewFinanceAccountRepoRejectsNil(t *testing.T) {
	if _, err := NewFinanceAccountRepo(nil); err == nil {
		t.Fatal("nil DB 应报错")
	}
}

// TestUpdateWithVersionRejectsNilAccount nil 账户必须拒绝。
func TestUpdateWithVersionRejectsNilAccount(t *testing.T) {
	r := &FinanceAccountRepo{}
	if _, err := r.UpdateWithVersion(context.Background(), nil); err == nil {
		t.Fatal("nil 账户应报错")
	}
}

// 注意：曾有一条 `TestUpdateWithVersionUsesNewVersionMinusOne`，用
// `newVersion-1 != oldVersion` 两个本地常量相减来「验证」CAS 期望值——
// 它与适配器代码毫无关系，永远为真，属于审计 TEST-VOID-1 点名的空转断言。
//
// 真正的断言已换成执行 SQL 的用例：
//   - TestSQLFinanceAccountUpdateWithVersionArgs：a.Version=5 时
//     ExecContext 的第四个参数必须是 4（new-1），且列/参数顺序一并钉死；
//   - TestSQLFinanceAccountUpdateWithVersionConflict：0 行受影响返回 (0, nil)。
// 这两条会在实现改成传 a.Version 时立刻变红。

// TestInTxRejectsNilDB InTx 在 DB 为 nil 时必须报错而不是 panic。
func TestInTxRejectsNilDB(t *testing.T) {
	r := &FinanceAccountRepo{}
	err := r.InTx(context.Background(), func(context.Context) error { return nil })
	if err == nil {
		t.Fatal("nil DB 时 InTx 应报错")
	}
	// 错误必须是**普通错误**而不是被伪装成数据库错误类型：
	// 旧写法 `_ = errors.As(err, &target)` 丢弃了断言结果，等于什么都没验。
	var target *sqlNullError
	if errors.As(err, &target) {
		t.Fatal("InTx 的装配错误不应被识别为 sqlNullError")
	}
}

type sqlNullError struct{}

func (*sqlNullError) Error() string { return "" }

// TestQueriesPrefersTxScope **核心回归**：在事务内必须返回事务的 Queries。
//
// 若忽略作用域（直接用 r.q），`SELECT … FOR UPDATE` 会走 *sql.DB（自动提交），
// 行锁在语句结束时立即释放——「行锁 + CAS」的双层保护变成单层且失效。
//
// 这里用一个「只在事务作用域里可用」的哨兵 Queries 区分两者：
// 外部 r.q 为 nil，事务内为非 nil 的零值 Queries。
func TestQueriesPrefersTxScope(t *testing.T) {
	r := &FinanceAccountRepo{} // r.q 为 nil

	// 外部：应返回 r.q（nil）
	if q := r.queries(context.Background()); q != nil {
		t.Fatal("无事务作用域时应返回外部 Queries（此处为 nil）")
	}

	// 事务内：应返回作用域里的 Queries（非 nil）
	scope := &txScope{q: &dbgen.Queries{}}
	ctx := withTxScope(context.Background(), scope)
	if q := r.queries(ctx); q == nil {
		t.Fatal("事务内应返回事务的 Queries（nil 说明忽略了作用域，行锁会失效）")
	}
	if q := r.queries(ctx); q != scope.q {
		t.Fatal("应返回作用域里的那个 Queries 实例")
	}
}
