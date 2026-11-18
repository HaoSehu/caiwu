package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/finance"
)

// FinanceLedgerRepo 实现 finance.LedgerRepository。
//
// # 为什么必须存在
//
// `finance.LedgerService.Write` 要求一个 `LedgerRepository`。没有它，
// **任何资金变动都无法写台账** —— 于是「钱动了、台账没动」，
// 账户余额与流水合计对不上，对账时无法追溯是哪一笔。
//
// 这不是可选项：`AccountService.ApplyDeltaWithLock` 返回的 `AccountLock`
// 就是为「紧接着写台账」而设计的凭据。
type FinanceLedgerRepo struct {
	db *sql.DB
}

// NewFinanceLedgerRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewFinanceLedgerRepo(db *sql.DB) (*FinanceLedgerRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceLedgerRepo{db: db}, nil
}

var _ finance.LedgerRepository = (*FinanceLedgerRepo)(nil)

// insertLedgerSQL 插入一条台账行。
//
// **不写 created_at**：列有 DB 默认值，由库生成。应用层传时间在多实例下
// 会因时钟偏差让「先发生的事后落库」，破坏按时间排序的追溯。
const insertLedgerSQL = `
INSERT INTO finance_ledger_entries
  (entry_no, account_id, user_id, account_type, event_type,
   change_cents, balance_after_cents, currency,
   source_type, source_id, origin_type, origin_id,
   funding_lot_id, operator_type, operator_id, operator_name,
   remark, trace_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// Insert 插入一条台账行并返回新 ID。
//
// **必须由调用方在事务内、且持有账户行锁后调用**：这是
// `LedgerService.Write` 的契约（它要求 `*AccountLock` 作为参数）。
// 本层无法验证「是否持锁」，只能靠类型系统约束调用方。
func (r *FinanceLedgerRepo) Insert(ctx context.Context, e *finance.LedgerEntry) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errors.New("adapter: 台账适配器未初始化")
	}
	if e == nil {
		return 0, errors.New("adapter: 台账行不能为 nil")
	}
	if e.EntryNo == "" {
		return 0, errors.New("adapter: entry_no 不能为空（流水号必须唯一且可追溯）")
	}

	res, err := ledgerExec(ctx, r.db).ExecContext(ctx, insertLedgerSQL,
		e.EntryNo,
		ledgerNullID(e.AccountID),
		e.UserID,
		e.AccountType,
		string(e.EventType),
		e.ChangeCents,
		e.BalanceAfterCents,
		string(e.Currency),
		ledgerNullStr(e.SourceType),
		ledgerNullID(e.SourceID),
		ledgerNullStr(e.OriginType),
		ledgerNullID(e.OriginID),
		ledgerNullID(e.FundingLotID),
		ledgerNullStr(e.OperatorType),
		ledgerNullID(e.OperatorID),
		ledgerNullStr(e.OperatorName),
		e.Remark,
		ledgerNullStr(e.TraceID),
	)
	if err != nil {
		if isDuplicateKey(err) {
			// entry_no 唯一键冲突：流水号生成器有 bug，不是调用方输入错误。
			return 0, fmt.Errorf("adapter: 台账流水号 %q 重复（生成器异常）: %w", e.EntryNo, err)
		}
		return 0, fmt.Errorf("adapter: 插入台账行失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取台账行 ID 失败: %w", err)
	}
	return uint64(id), nil //nolint:gosec // LastInsertId 成功即为正
}

// lastBalanceSQL 读某账户最近一条台账的 balance_after。
//
// **表为空时返回无行**，由调用方决定怎么处理（通常是「首笔，无断言」）。
const lastBalanceSQL = `
SELECT balance_after_cents
FROM finance_ledger_entries
WHERE account_id = ? AND currency = ?
ORDER BY id DESC
LIMIT 1`

// LastBalance 返回某账户最近的 balance_after。
//
// 第二个返回值 ok=false 表示「没有历史台账」（首笔入账）。
//
// **调用方必须已持有该账户的行锁**：否则「读上一条 → 比较 → 插入」
// 是 TOCTOU，两个并发写者各自读到同一 prev 并都通过断言，
// 落库后台账链断裂且无人察觉（见 finance.LedgerRepository 的接口注释）。
func (r *FinanceLedgerRepo) LastBalance(ctx context.Context, accountID uint64, currency finance.Currency) (balance int64, ok bool, err error) {
	if r == nil || r.db == nil {
		return 0, false, errors.New("adapter: 台账适配器未初始化")
	}
	if accountID == 0 {
		return 0, false, errors.New("adapter: accountID 不能为 0")
	}

	err = ledgerExec(ctx, r.db).QueryRowContext(ctx, lastBalanceSQL, accountID, string(currency)).Scan(&balance)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("adapter: 读取账户 %d 最近余额失败: %w", accountID, err)
	}
	return balance, true, nil
}

// ── 小工具 ──────────────────────────────────────────────────────────

// nullUint64 把可空 ID 转成 sql.NullInt64。
//
// 0 视为「无值」：数据库里 0 不是合法的外键值，写成 0 会让
// 「按 account_id 聚合」把无主台账混进某个不存在的账户。
func ledgerNullID(v *uint64) sql.NullInt64 {
	if v == nil || *v == 0 {
		return sql.NullInt64{}
	}
	// uint64 → int64：这些是 DB 的 BIGINT UNSIGNED 主键，
	// 实际值远小于 MaxInt64。上界检查挡住脏数据，超界当 NULL 而不是回绕成负数。
	const maxInt64 = uint64(1)<<63 - 1
	if *v > maxInt64 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

// nullString 把空串视为 NULL。
func ledgerNullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// ledgerExec 返回「事务内连接或连接池」。
//
// 台账写入必须与账户余额变更在**同一事务**里——否则余额改了台账没写，
// 或台账写了余额没改，两种半完成状态都破坏对账恒等式。
// 事务由调用方经 txScope 注入（见 txscope.go）。
func ledgerExec(ctx context.Context, db *sql.DB) ledgerQuerier {
	if s := scopeFrom(ctx); s != nil && s.tx != nil {
		return s.tx
	}
	return db
}

// ledgerQuerier 是 *sql.DB 与 *sql.Tx 的公共读方法集。
type ledgerQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}
