package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/finance"
)

// FinanceLotRepo 实现 finance.FundingLotRepository。
//
// # 为什么必须有它
//
// `finance.LotService` 要求四件事，缺一都会让账务恒等式（Σ 批次剩余 = 账户余额）
// 在某个并发场景下断裂：
//
//  1. **Insert 撞 `entry_id` 唯一键必须报错**：一个入账台账行只能产生一个批次。
//     若重试或并发 `CreateLot` 静默写了两条批次，同一笔钱会被 FIFO 消费两次。
//  2. **ListForFIFO 必须 `FOR UPDATE`**：出账要锁住这些批次，直到消费映射
//     （`finance_consumptions`）写完；否则两个并发出账各自读到同一份剩余，
//     都以为够扣。
//  3. **FIFO 按主键升序**：历史回放存在空 `created_at`（旧系统迁移），
//     按时间排序会把批次顺序排乱。
//  4. **UpdateRemaining 必须是 CAS**：带 `expectedRemaining` 的
//     `WHERE remaining_cents = ?` 才能在「读 → 算 → 写」之间发现并发改动。
//
// # 为什么所有 SQL 都走 billingConn
//
// 本适配器的方法会被 `RunInTx` 的回调调用（退款把「退款单 + 余额 + 台账 + 批次」
// 放在同一事务里）。`billingConn` 从 ctx 取当前事务的连接；若直接用 `r.db`，
// 写入走自动提交 —— `FOR UPDATE` 的行锁在语句结束即释放，事务回滚时本文件的
// 写入也不会回滚。这是 `billing_tx.go` 定下的全局约定，不另建连接入口。
type FinanceLotRepo struct {
	db *sql.DB
}

// NewFinanceLotRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewFinanceLotRepo(db *sql.DB) (*FinanceLotRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceLotRepo{db: db}, nil
}

// errFinanceLotRepoNotReady 是零值适配器（绕过构造函数）被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 会被 handler 兜底成 500，
// 把装配错误伪装成服务端 bug。
var errFinanceLotRepoNotReady = errors.New(
	"adapter: 资金批次仓储未初始化（请用 NewFinanceLotRepo 构造）")

// 编译期断言：本适配器满足 finance 的批次仓储契约。
var _ finance.FundingLotRepository = (*FinanceLotRepo)(nil)

// ── 唯一键冲突的可区分错误 ──────────────────────────────────────────
//
// `finance_funding_lots` 上有两个唯一键（迁移 000001 + 000002）：
//
//	uk_lot_no  —— 批次号生成器异常（几乎不可能是调用方输入问题）
//	uk_entry   —— 该入账台账行已建过批次（幂等重试的正常路径）
//
// 两者的处置完全不同：前者是 bug，后者应让调用方**识别出「已建过」并放弃本次
// 重试**。若都笼统归到 500，调用方只能无脑重试，于是重复写批次的窗口一直开着。
//
// 域内目前没有对应哨兵（`internal/finance/lot.go` 只要求「返回唯一键错误」），
// 而本批不允许改 `internal/`，因此哨兵放在适配器包：调用方用
// `errors.Is(err, ErrFundingLotEntryTaken)` 判断，同时错误链里仍保留
// 原始 1062，便于日志定位。
var (
	// ErrFundingLotEntryTaken 表示该入账台账行已经建过资金批次。
	ErrFundingLotEntryTaken = errors.New("adapter: 该入账台账行已建过资金批次（entry_id 唯一）")
	// ErrFundingLotNoTaken 表示批次号重复（生成器缺陷，非业务输入问题）。
	ErrFundingLotNoTaken = errors.New("adapter: 资金批次号已存在（批次号生成器异常）")
)

// 唯一键标识。用常量而不是字面量，避免解析逻辑与断言散落。
const (
	lotDupKeyEntry = "entry"
	lotDupKeyLotNo = "lot_no"
	lotDupKeyOther = "other"
)

// lotDuplicateKey 识别 1062 来自哪个唯一键。
//
// MySQL 的 1062 消息形如：
//
//	Duplicate entry '42' for key 'finance_funding_lots.uk_entry'
//
// 消息里的键名是唯一能区分两个唯一键的信息，故按子串匹配。
// 匹配不到返回 lotDupKeyOther —— 调用方仍会拿到可辨认的错误，而不是被吞成 500。
func lotDuplicateKey(err error) string {
	var myErr *mysql.MySQLError
	if !errors.As(err, &myErr) || myErr.Number != 1062 {
		return ""
	}
	switch {
	case strings.Contains(myErr.Message, "uk_entry"):
		return lotDupKeyEntry
	case strings.Contains(myErr.Message, "uk_lot_no"):
		return lotDupKeyLotNo
	default:
		return lotDupKeyOther
	}
}

// insertFundingLotSQL 插入一条资金批次。
//
// **不写 created_at**：列有 DB 默认值，由库生成。应用层传时间在多实例下会因
// 时钟偏差让「先发生的事后落库」；且 FIFO 按主键排序，时间列只用于审计追溯，
// 更应以 DB 时钟为准（与 `finance_ledger_repo.go` 的取舍一致）。
const insertFundingLotSQL = `
INSERT INTO finance_funding_lots
  (lot_no, account_id, user_id, entry_id,
   source_type, source_id, origin_type, origin_id,
   amount_cents, remaining_cents, data_quality)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// Insert 写入一个批次并返回新 ID。
//
// 金额区间的校验（非校准批次 remaining ∈ [0, amount]）由 `finance.LotService`
// 负责，本层只做「DB 写不进去就一定报错」的形状校验，避免重复两套规则。
func (r *FinanceLotRepo) Insert(ctx context.Context, l *finance.FundingLot) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errFinanceLotRepoNotReady
	}
	if l == nil {
		return 0, errors.New("adapter: 资金批次不能为 nil")
	}
	if l.AccountID == 0 || l.UserID == 0 {
		return 0, errors.New("adapter: 资金批次必须带 account_id 与 user_id")
	}
	if l.EntryID == 0 {
		return 0, errors.New("adapter: 资金批次必须带来源 entry_id（否则唯一约束失效）")
	}
	if l.LotNo == "" {
		// 空串会与其它空串批次号一起撞 uk_lot_no，且无法追溯是哪一笔入账。
		return 0, errors.New("adapter: lot_no 不能为空")
	}
	if l.DataQuality == "" {
		// 列默认值只在 INSERT 省略该列时生效；显式传空串会写入 ''，
		// 既不是 normal 也不是 calibration*，后续对账口径会漏掉这一行。
		return 0, errors.New("adapter: data_quality 不能为空（应由 LotService 归一为 normal）")
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertFundingLotSQL,
		l.LotNo,
		l.AccountID,
		l.UserID,
		l.EntryID,
		ledgerNullStr(l.SourceType),
		ledgerNullID(l.SourceID),
		ledgerNullStr(l.OriginType),
		ledgerNullID(l.OriginID),
		l.AmountCents,
		l.RemainingCents,
		l.DataQuality,
	)
	if err != nil {
		switch lotDuplicateKey(err) {
		case lotDupKeyEntry:
			// 两个 %w：调用方既能 errors.Is 到哨兵，也保留原始 1062 供日志排查。
			return 0, fmt.Errorf("%w: entry_id=%d: %w", ErrFundingLotEntryTaken, l.EntryID, err)
		case lotDupKeyLotNo:
			return 0, fmt.Errorf("%w: lot_no=%q: %w", ErrFundingLotNoTaken, l.LotNo, err)
		case lotDupKeyOther:
			return 0, fmt.Errorf("adapter: 资金批次遇到未知唯一键冲突（键名不在预期内）: %w", err)
		}
		return 0, fmt.Errorf("adapter: 插入资金批次失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取资金批次 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 插入资金批次后得到非法自增 ID %d", id)
	}
	return uint64(id), nil
}

// listLotsForFIFOSQL 按主键升序读取某账户仍有剩余的批次，并加行锁。
//
// `FOR UPDATE` 是必须的（`FundingLotRepository` 的契约）：出账流程要在
// 「读批次 → 扣剩余 → 写消费映射」之间保持锁，否则并发出账会各自读到同一份
// 剩余。`ORDER BY id` 而非 `created_at`：迁移期存在空时间，时间不可用于定序。
//
// 固定按主键序加锁还有第二个理由：多个并发出账对同一账户的批次加锁顺序一致，
// 不会出现 A 锁住批次 1 等 2、B 锁住批次 2 等 1 的交叉等待。
//
// `remaining_cents > 0` 与旧系统一致（SCHEMA-DESIGN §2.3 的 idx_fifo 正是为
// 这个条件设计）。注意其副作用：**负数校准批次不会出现在结果里**，
// 因此求和类校验**不能**用它（见 listAllLotsSQL 与 SumRemaining 的注释）。
const listLotsForFIFOSQL = `
SELECT id, lot_no, account_id, user_id, entry_id,
       source_type, source_id, origin_type, origin_id,
       amount_cents, remaining_cents, data_quality, created_at
FROM finance_funding_lots
WHERE account_id = ? AND remaining_cents > 0
ORDER BY id ASC
FOR UPDATE`

// listAllLotsSQL 按主键升序读取某账户的**全部**批次（不加锁、不过滤剩余）。
//
// 与 FIFO 读的唯一差别：没有 `remaining_cents > 0`、没有 `FOR UPDATE`。
// 它服务的是**账务恒等式校验**（`Σ 批次剩余 == 账户余额`）：
// 负数校准批次的 remaining 必须计入求和，否则恒等式对迁移账户永远不成立
// （审计 FIN-LOT-2）。
//
// 不加锁：对账是只读的，加锁会与业务写互相阻塞；且对账允许读到
// 一致性快照之外的中间态（差异本来就该被发现）。
const listAllLotsSQL = `
SELECT id, lot_no, account_id, user_id, entry_id,
       source_type, source_id, origin_type, origin_id,
       amount_cents, remaining_cents, data_quality, created_at
FROM finance_funding_lots
WHERE account_id = ?
ORDER BY id ASC`

// financeLotRow 是 SELECT 结果的扫描载体，字段顺序与 SQL 列顺序一一对应。
type financeLotRow struct {
	ID             uint64
	LotNo          string
	AccountID      uint64
	UserID         uint64
	EntryID        uint64
	SourceType     sql.NullString
	SourceID       sql.NullInt64
	OriginType     sql.NullString
	OriginID       sql.NullInt64
	AmountCents    int64
	RemainingCents int64
	DataQuality    string
	CreatedAt      time.Time
}

// scan 按 listLotsForFIFOSQL 的列顺序填充；*sql.Row 与 *sql.Rows 都满足 billingScanner。
func (row *financeLotRow) scan(s billingScanner) error {
	return s.Scan(
		&row.ID, &row.LotNo, &row.AccountID, &row.UserID, &row.EntryID,
		&row.SourceType, &row.SourceID, &row.OriginType, &row.OriginID,
		&row.AmountCents, &row.RemainingCents, &row.DataQuality, &row.CreatedAt,
	)
}

// ListForFIFO 按主键升序返回该账户剩余为正的批次（行锁读）。
//
// **必须在事务内调用**：本层无法从 ctx 判断事务，`FOR UPDATE` 在自动提交下
// 不会报错、只会「锁了立刻放」，因此这条约束由调用方（出账编排）保证。
// 同包的 `RunInTx` 回调与 finance 的 `TxContext` 都走 `txScope`，经
// `billingConn` 取到的是同一个事务连接。
func (r *FinanceLotRepo) ListForFIFO(ctx context.Context, accountID uint64) ([]finance.FundingLot, error) {
	if r == nil || r.db == nil {
		return nil, errFinanceLotRepoNotReady
	}
	if accountID == 0 {
		return nil, errors.New("adapter: accountID 不能为 0")
	}
	return r.listLots(ctx, listLotsForFIFOSQL, accountID)
}

// ListAll 按主键升序返回该账户的全部批次（不加锁、不过滤剩余）。
//
// 供 `LotService.SumRemaining` 做账务恒等式校验：负数校准批次必须计入求和。
func (r *FinanceLotRepo) ListAll(ctx context.Context, accountID uint64) ([]finance.FundingLot, error) {
	if r == nil || r.db == nil {
		return nil, errFinanceLotRepoNotReady
	}
	if accountID == 0 {
		return nil, errors.New("adapter: accountID 不能为 0")
	}
	return r.listLots(ctx, listAllLotsSQL, accountID)
}

// listLots 是两种批次读取的公共扫描逻辑（仅 SQL 文本不同）。
func (r *FinanceLotRepo) listLots(ctx context.Context, query string, accountID uint64) ([]finance.FundingLot, error) {
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, query, accountID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取账户 %d 的资金批次失败: %w", accountID, err)
	}
	defer rows.Close()

	var out []finance.FundingLot
	for rows.Next() {
		var row financeLotRow
		if serr := row.scan(rows); serr != nil {
			return nil, fmt.Errorf("adapter: 解析账户 %d 的资金批次失败: %w", accountID, serr)
		}
		lot, cerr := row.toFundingLot()
		if cerr != nil {
			return nil, fmt.Errorf("adapter: 账户 %d 的批次 %d 数据异常: %w", accountID, row.ID, cerr)
		}
		out = append(out, *lot)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历账户 %d 的资金批次失败: %w", accountID, rerr)
	}
	return out, nil
}

// toFundingLot 把行转成域模型。
//
// 可空列的处理：`source_type/origin_type` 的 NULL 在业务上等价于空串
// （域模型这两个字段是非指针 string），直接取 `.String` 即可；
// 而 `source_id/origin_id` 是 *uint64，NULL 与 0 语义不同，必须经 nullUint64
// 转成 nil，不能把 NULL 伪造成 0（0 不是合法的 BIGINT UNSIGNED 主键）。
func (row *financeLotRow) toFundingLot() (*finance.FundingLot, error) {
	sourceID, err := nullUint64(row.SourceID)
	if err != nil {
		return nil, err
	}
	originID, err := nullUint64(row.OriginID)
	if err != nil {
		return nil, err
	}
	return &finance.FundingLot{
		ID:             row.ID,
		LotNo:          row.LotNo,
		AccountID:      row.AccountID,
		UserID:         row.UserID,
		EntryID:        row.EntryID,
		SourceType:     row.SourceType.String,
		SourceID:       sourceID,
		OriginType:     row.OriginType.String,
		OriginID:       originID,
		AmountCents:    row.AmountCents,
		RemainingCents: row.RemainingCents,
		DataQuality:    row.DataQuality,
		CreatedAt:      row.CreatedAt,
	}, nil
}

// updateLotRemainingSQL 以 CAS 方式更新批次剩余。
//
// 条件里的 `remaining_cents = ?` 就是乐观锁：只有调用方读到的旧值仍是库中值时
// 才写入，否则 0 行受影响，调用方必须整笔重试。
const updateLotRemainingSQL = `
UPDATE finance_funding_lots
SET remaining_cents = ?
WHERE id = ? AND remaining_cents = ?`

// UpdateRemaining 以乐观锁更新批次剩余，返回受影响行数。
//
// 返回 0 有两种可能：① 旧值已被并发改动（CAS 失败，调用方重试）；
// ② 新旧值相等（MySQL 默认只计「实际改变的行」）。`LotService.Allocate`
// 永远传入更小的剩余（take > 0），因此 0 只可能来自 ①。
func (r *FinanceLotRepo) UpdateRemaining(ctx context.Context, id uint64, expectedRemaining, newRemaining int64) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errFinanceLotRepoNotReady
	}
	if id == 0 {
		return 0, errors.New("adapter: 批次 ID 不能为 0")
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, updateLotRemainingSQL,
		newRemaining, id, expectedRemaining)
	if err != nil {
		return 0, fmt.Errorf(
			"adapter: CAS 更新批次 %d 剩余失败（期望 %d → %d）: %w",
			id, expectedRemaining, newRemaining, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取批次 %d 更新行数失败: %w", id, err)
	}
	return affected, nil
}
