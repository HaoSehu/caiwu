package adapter

// finance 域流水查询适配器。
//
// # 为什么单独一个类型
//
// `finance.AccountRepository`（资金写路径）与 `finance.LedgerQueryRepository`
// （只读流水）依赖同一张连接，但方法集完全不同；后者没有任何事务/加锁语义
// ——台账是 append-only，读路径不需要 `txScope`，也不该诱使调用方以为
// 这里的查询会参与某个事务。因此不复用 `FinanceAccountRepo`。
//
// # 归属过滤的安全性
//
// `LedgerQuery.UserID` 为 0 时本层会把它翻译成 SQL NULL（管理端全站视图）。
// **用户端越权防护不在本层**：`finance.LedgerQueryService.QueryClient` 会把
// 服务端从 JWT 取到的 userID 强制写进查询条件，任何调用方传的值都会被覆盖。
// 适配器若自行「猜一个默认用户」反而会和那条强制覆盖形成两套真相。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/finance"
)

// errFinanceLedgerReposNotReady 表示零值适配器（绕过构造函数）调用方法。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 handler 里会被兜底成 500，
// 把装配错误伪装成服务端 bug。
var errFinanceLedgerReposNotReady = errors.New(
	"adapter: finance 流水查询适配器未初始化（请用 NewFinanceLedgerQueryRepo 构造）")

// FinanceLedgerQueryRepo 把 `dbgen.Queries` 适配成 `finance.LedgerQueryRepository`。
type FinanceLedgerQueryRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewFinanceLedgerQueryRepo 构造流水查询适配器；nil DB 直接拒绝（fail-closed）。
func NewFinanceLedgerQueryRepo(db *sql.DB) (*FinanceLedgerQueryRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceLedgerQueryRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：适配器必须真的满足域仓储契约（漏方法在编译期就暴露）。
var _ finance.LedgerQueryRepository = (*FinanceLedgerQueryRepo)(nil)

// Query 按条件分页查询流水，并返回同条件的总数。
//
// 分页参数已由 `finance.LedgerQueryService.query` 归一（limit 1..100、offset >= 0），
// 但本适配器也可能被装配层或测试直接调用，因此仍做一次范围检查：把越界值交给
// MySQL 只会得到一条带 SQL 语句的驱动报错，排查成本远高于在边界处直接拒绝。
//
// 列表与计数**必须使用同一组过滤参数**：两次调用各拼一次参数，只要有一处漏传，
// 分页就会表现成「最后一页之后仍显示有数据」。
func (r *FinanceLedgerQueryRepo) Query(ctx context.Context, q *finance.LedgerQuery) ([]finance.LedgerEntry, int64, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, 0, errFinanceLedgerReposNotReady
	}
	if q == nil {
		return nil, 0, fmt.Errorf("adapter: 流水查询条件不能为 nil")
	}
	lim, off, err := ledgerPageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}

	// 过滤条件在这里只构造一次：列表与计数共用，避免两处漂移。
	userID := sql.NullInt64{}
	if q.UserID != 0 {
		if q.UserID > math.MaxInt64 {
			return nil, 0, fmt.Errorf("adapter: 用户 ID %d 超出 BIGINT 有符号上限", q.UserID)
		}
		userID = sql.NullInt64{Int64: int64(q.UserID), Valid: true}
	}
	sourceID, err := nullInt64FromU64Ptr(q.SourceID)
	if err != nil {
		return nil, 0, err
	}
	filter := dbgen.CountLedgerEntriesParams{
		UserID:      userID,
		AccountType: nullStringFromString(q.AccountType),
		EventType:   nullStringFromString(string(q.EventType)),
		SourceType:  nullStringFromString(q.SourceType),
		SourceID:    sourceID,
		CreatedFrom: nullTimeFromPtr(q.From),
		CreatedTo:   nullTimeFromPtr(q.To),
	}
	total, err := r.q.CountLedgerEntries(ctx, filter)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计流水失败: %w", err)
	}
	if total == 0 {
		// 空切片而不是 nil：JSON 的 `[]` 与 `null` 对前端是两种形状。
		return []finance.LedgerEntry{}, 0, nil
	}

	rows, err := r.q.ListLedgerEntries(ctx, dbgen.ListLedgerEntriesParams{
		UserID:      filter.UserID,
		AccountType: filter.AccountType,
		EventType:   filter.EventType,
		SourceType:  filter.SourceType,
		SourceID:    filter.SourceID,
		CreatedFrom: filter.CreatedFrom,
		CreatedTo:   filter.CreatedTo,
		Limit:       lim,
		Offset:      off,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询流水失败: %w", err)
	}
	out := make([]finance.LedgerEntry, 0, len(rows))
	for i := range rows {
		entry, convErr := financeLedgerEntryFromRow(&rows[i])
		if convErr != nil {
			return nil, 0, convErr
		}
		out = append(out, *entry)
	}
	return out, total, nil
}

// financeLedgerEntryFromRow 把台账行搬成域模型。
//
// **只做字段搬运**：金额原样（int64 分，可负）、NULL ↔ nil、枚举强转。
// 不做事件类型白名单校验——那属于写入侧（ledger.go），读到一个历史遗留的
// 未知类型时应当如实回显并让运营看到，而不是在列表页整页报错。
func financeLedgerEntryFromRow(row *dbgen.FinanceLedgerEntry) (*finance.LedgerEntry, error) {
	accountID, err := nullUint64(row.AccountID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 台账 %d 的 account_id: %w", row.ID, err)
	}
	sourceID, err := nullUint64(row.SourceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 台账 %d 的 source_id: %w", row.ID, err)
	}
	originID, err := nullUint64(row.OriginID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 台账 %d 的 origin_id: %w", row.ID, err)
	}
	fundingLotID, err := nullUint64(row.FundingLotID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 台账 %d 的 funding_lot_id: %w", row.ID, err)
	}
	operatorID, err := nullUint64(row.OperatorID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 台账 %d 的 operator_id: %w", row.ID, err)
	}
	return &finance.LedgerEntry{
		ID:                row.ID,
		EntryNo:           row.EntryNo,
		AccountID:         accountID,
		UserID:            row.UserID,
		AccountType:       row.AccountType,
		EventType:         finance.EventType(row.EventType),
		ChangeCents:       row.ChangeCents,
		BalanceAfterCents: row.BalanceAfterCents,
		Currency:          finance.Currency(row.Currency),
		SourceType:        row.SourceType.String,
		SourceID:          sourceID,
		OriginType:        row.OriginType.String,
		OriginID:          originID,
		FundingLotID:      fundingLotID,
		OperatorType:      row.OperatorType.String,
		OperatorID:        operatorID,
		OperatorName:      row.OperatorName.String,
		Remark:            row.Remark,
		TraceID:           row.TraceID.String,
		CreatedAt:         row.CreatedAt,
	}, nil
}

// ledgerPageArgs 把分页参数收敛为 SQL 的 int32。
//
// LIMIT/OFFSET 在 MySQL 协议里是 32 位有符号：越界值要么被驱动拒绝，要么被
// 静默截断成另一个偏移量（翻页结果莫名其妙地重复/跳过）。这里显式报错。
// 比较写成 `> math.MaxInt32` 是 gosec G115 能识别的守卫形式，转换因此可被
// 静态证明不会截断。
func ledgerPageArgs(limit, offset int) (lim, off int32, err error) {
	if limit <= 0 {
		return 0, 0, fmt.Errorf("adapter: 流水分页 limit 必须为正，实际 %d", limit)
	}
	if offset < 0 {
		return 0, 0, fmt.Errorf("adapter: 流水分页 offset 不能为负，实际 %d", offset)
	}
	if limit > math.MaxInt32 {
		return 0, 0, fmt.Errorf("adapter: 流水分页 limit 超出 int32 上限，实际 %d", limit)
	}
	if offset > math.MaxInt32 {
		return 0, 0, fmt.Errorf("adapter: 流水分页 offset 超出 int32 上限，实际 %d", offset)
	}
	return int32(limit), int32(offset), nil
}

// nullStringFromString 把「空串表示不过滤」翻译成 SQL NULL。
//
// 用空串而不用 NULL 当「不过滤」会让 `account_type = ”` 这种条件永远查不到行，
// 看起来像数据丢了；相反，空串本身也不是任何列的合法取值（迁移里的取值是
// cash / referral / …），因此这里把两者统一成「不过滤」。
func nullStringFromString(v string) sql.NullString {
	if v == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: v, Valid: true}
}

// nullInt64FromU64Ptr 把可空无符号 ID 转成 sql.NullInt64（nil → SQL NULL）。
//
// 用有符号列承接：`BIGINT UNSIGNED` 在驱动里的可空形态就是 sql.NullInt64，
// 而实际业务 ID 远小于 MaxInt64。**超过 MaxInt64 必须报错**：静默当 NULL 会让
// 「按某笔业务追溯流水」退化成全表查询，看起来像筛选条件没生效。
func nullInt64FromU64Ptr(v *uint64) (sql.NullInt64, error) {
	if v == nil {
		return sql.NullInt64{}, nil
	}
	if *v > math.MaxInt64 {
		return sql.NullInt64{}, fmt.Errorf("adapter: ID %d 超出 BIGINT 有符号上限，无法作为查询条件", *v)
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}, nil
}

// nullTimeFromPtr 把可空时间转成 sql.NullTime（nil → SQL NULL）。
func nullTimeFromPtr(v *time.Time) sql.NullTime {
	if v == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *v, Valid: true}
}
