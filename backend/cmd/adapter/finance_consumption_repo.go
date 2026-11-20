package adapter

// finance 域消费映射（`finance_consumptions`）写路径适配器。
//
// # 为什么这张表不能省
//
// 一次出账会按 FIFO 从若干批次各扣一点。台账行只记「扣了多少」，
// 批次只记「还剩多少」，两者都回答不了**这笔钱具体来自哪几个批次**。
// `finance_consumptions` 就是那份血缘证据：`lot_id` + `entry_id` + 金额。
// 没有它，退款分摊（`finance_refund_allocations.consumption_id`）无处可挂，
// 「退款资金来源可说明」（C-FIN-017）也无从校验。
//
// # 事务
//
// 批次剩余扣减（`UpdateRemaining` 的 CAS）与本表的插入必须同生共死：
// 批次扣了而映射没写，`Σ 批次剩余` 与消费明细永久对不上，且没有任何行
// 能说明差额去哪了（见 docs/AUDIT-DEBT.md D-6）。
// 因此本文件所有 SQL **一律经 `billingConn(ctx, db)` 取连接**——
// 若直接用 `*sql.DB`，事务内的插入会走自动提交，事务回滚时它不会跟着回滚。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/finance"
)

// ErrConsumptionDuplicateKey 表示 `finance_consumptions` 唯一键冲突（MySQL 1062）。
//
// **必须可区分**：这张表除主键外没有任何业务唯一键，因此 1062 只可能来自
// 自增值被外部改动（或迁移脚本手工指定了 id）。它与「同一条消费已经写过」
// 完全无关——把它当幂等重放静默成功，会让调用方以为映射已落库，
// 而实际上这一笔出账的血缘证据是缺失的。调用方应把它当服务端异常上报，
// 不要当成可重试的幂等结果。
var ErrConsumptionDuplicateKey = errors.New(
	"adapter: 消费映射唯一键冲突（本表无业务唯一键，只能是主键自增值被外部修改）")

// FinanceConsumptionRepo 实现 `finance.ConsumptionRepository`。
type FinanceConsumptionRepo struct {
	db *sql.DB
}

// NewFinanceConsumptionRepo 构造消费映射仓储；nil DB 直接拒绝（fail-closed）。
func NewFinanceConsumptionRepo(db *sql.DB) (*FinanceConsumptionRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceConsumptionRepo{db: db}, nil
}

// 编译期断言：接口签名漂移会在编译期暴露，而不是等到装配时才 panic。
var _ finance.ConsumptionRepository = (*FinanceConsumptionRepo)(nil)

// insertConsumptionSQL 插入一条消费映射。
//
// **不写 created_at**：列有 DB 默认值 `CURRENT_TIMESTAMP(3)`。
// 应用层传时间在多实例下会因时钟偏差让「先发生的扣减后落库」，
// 按时间回放血缘关系时顺序就错了（与 finance_ledger_repo 同一条理由）。
//
// 列顺序与下面 ExecContext 的参数严格一一对应，改动必须两边同时改。
const insertConsumptionSQL = `
INSERT INTO finance_consumptions
  (account_id, user_id, lot_id, entry_id, source_type, source_id,
   amount_cents, restored_cents, refunded_cents, restored_entry_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// Insert 写入一条消费映射并返回新 ID。
//
// **调用方必须已持有该账户的行锁，且在同一个事务里**：
// 本表记录的是「刚才从批次扣掉的那部分钱」，批次扣减与这条记录拆成两个事务，
// 任何一步失败都会留下「扣了钱没有血缘」或「有血缘没扣钱」。
// `ConsumptionRepository` 的签名只收 `ctx`，本层无法证明持锁，
// 只能靠 `billingConn` 保证「若调用方开了事务，这次写入就在事务里」。
func (r *FinanceConsumptionRepo) Insert(ctx context.Context, c *finance.Consumption) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errFinanceConsumptionRepoNotReady
	}
	if c == nil {
		return 0, errors.New("adapter: 消费映射不能为 nil")
	}
	// 四个外键/归属列都是 NOT NULL：缺任何一个，插入后这行要么指向不存在的
	// 账户/批次/台账行（被外键拦下），要么成为无法按用户归集的孤儿数据。
	if c.AccountID == 0 || c.UserID == 0 {
		return 0, errors.New("adapter: 消费映射必须带 account_id 与 user_id")
	}
	if c.LotID == 0 {
		return 0, errors.New("adapter: 消费映射必须带 lot_id（钱来自哪个批次）")
	}
	if c.EntryID == 0 {
		return 0, errors.New("adapter: 消费映射必须带 entry_id（对应哪一笔出账台账）")
	}
	// 消费额必须为正：负值会让「从批次扣钱」变成「往批次加钱」，
	// 而批次剩余只能由 UpdateRemaining 的 CAS 路径改动。
	if c.AmountCents <= 0 {
		return 0, fmt.Errorf("adapter: 消费金额必须大于 0（分），实际 %d", c.AmountCents)
	}
	if c.RestoredCents < 0 || c.RefundedCents < 0 {
		return 0, fmt.Errorf("adapter: 已回补/已追认退款不能为负（restored=%d, refunded=%d）",
			c.RestoredCents, c.RefundedCents)
	}
	// 与迁移里的 `ck_cons_amounts`（restored + refunded <= amount）同口径。
	// **用减法而不是相加**：两个 MaxInt64 相加会回绕成负数并「通过」检查，
	// 减法在各自已与 amount 比较后不会溢出。
	if c.RefundedCents > c.AmountCents ||
		c.RestoredCents > c.AmountCents-c.RefundedCents {
		return 0, fmt.Errorf(
			"adapter: 已回补 %d + 已追认退款 %d 超过消费额 %d（会触犯 ck_cons_amounts）",
			c.RestoredCents, c.RefundedCents, c.AmountCents)
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertConsumptionSQL,
		c.AccountID,
		c.UserID,
		c.LotID,
		c.EntryID,
		ledgerNullStr(c.SourceType),
		ledgerNullID(c.SourceID),
		c.AmountCents,
		c.RestoredCents,
		c.RefundedCents,
		ledgerNullID(c.RestoredEntryID),
	)
	if err != nil {
		switch {
		case isDuplicateKey(err):
			return 0, fmt.Errorf("adapter: 插入消费映射（批次 %d，台账行 %d）唯一键冲突: %w",
				c.LotID, c.EntryID, ErrConsumptionDuplicateKey)
		case isForeignKeyViolation(err):
			return 0, classifyConsumptionForeignKey(err, c)
		default:
			return 0, fmt.Errorf("adapter: 插入消费映射失败: %w", err)
		}
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取消费映射 ID 失败: %w", err)
	}
	return uint64(id), nil //nolint:gosec // LastInsertId 成功时必然 > 0，不会回绕
}

// classifyConsumptionForeignKey 把 MySQL 1452 落到具体的外键上。
//
// 表上只有 `fk_cons_lot` 与 `fk_cons_entry` 两个外键。两者指向完全不同的表，
// 混报成「外键约束失败」会让排查方向跑偏：批次不存在通常是装配/迁移顺序错了，
// 台账行不存在则意味着出账台账根本没写成功（顺序被改坏）。
func classifyConsumptionForeignKey(err error, c *finance.Consumption) error {
	var myErr *mysql.MySQLError
	msg := ""
	if errors.As(err, &myErr) {
		msg = myErr.Message
	}

	switch {
	case strings.Contains(msg, "fk_cons_lot"):
		return fmt.Errorf("adapter: 消费映射引用的批次 %d 不存在: %w", c.LotID, err)
	case strings.Contains(msg, "fk_cons_entry"):
		// 出账台账行必须先于消费映射落库：反过来写会让「钱从哪来」失去凭据。
		return fmt.Errorf("adapter: 消费映射引用的出账台账行 %d 不存在（台账行必须先落库）: %w",
			c.EntryID, err)
	default:
		// 新增外键后未经本函数适配时走到这里。保留原始错误，便于按约束名定位。
		return fmt.Errorf("adapter: 消费映射外键约束失败: %w", err)
	}
}

// errFinanceConsumptionRepoNotReady 表示零值适配器（绕过构造函数）调用方法。
//
// 返回错误而不是让 nil 指针 panic：panic 会被 handler 兜底成 500，
// 把装配错误伪装成服务端 bug，排查方向直接跑偏。
var errFinanceConsumptionRepoNotReady = errors.New(
	"adapter: 消费映射适配器未初始化（请用 NewFinanceConsumptionRepo 构造）")
