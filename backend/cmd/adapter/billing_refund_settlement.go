package adapter

// 退款单的跨域写入（方案 A′）。
//
// # 为什么退款单由本文件写，而不是 billing 或 finance 单方面写
//
// 退款事实横跨两个域：
//   - **退款单**（`finance_refunds`）归 finance
//   - **账单状态**（`billing_invoices.status/refund_cents/requires_refund_state`）归 billing
//
// 两者必须在**同一个事务**里完成，否则会留下
// 「钱退了、账单还是 paid」（履约逻辑会把已退款账单再开通）或
// 「账单 refunded、钱没退」的半完成状态。
//
// 而域隔离禁止 billing import finance、也禁止 finance import billing。
// 只有装配层（`cmd/adapter`）能同时看到两边——所以编排放在这里。
//
// # 与 finance.RefundSettlement 的分工
//
// 本文件负责**账单侧**：行锁、状态复核、CAS 推进。
// 资金侧（退款单 + 余额 + 台账 + 批次）全部委托 `finance.RefundSettlement.Settle`。
// 本文件**不碰任何资金表**——那是 finance 域的实现细节。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/platform/errs"
)

// RefundSettlementAdapter 实现 billing.RefundRepository 的写路径。
//
// 它同时持有 finance 的结算能力与 billing 的连接池：
// 前者负责资金，后者负责账单。两者在同一个 `*sql.Tx` 里。
type RefundSettlementAdapter struct {
	db         *sql.DB
	settlement *finance.RefundSettlement
	txRunner   billing.TxRunner
}

// NewRefundSettlementAdapter 构造。
//
// 三项都拒绝 nil：缺 txRunner 就没法保证「账单与资金同事务」，
// 缺 settlement 就没法入账，缺 db 就没法读账单。
func NewRefundSettlementAdapter(
	db *sql.DB,
	settlement *finance.RefundSettlement,
	txRunner billing.TxRunner,
) (*RefundSettlementAdapter, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	if settlement == nil {
		return nil, errors.New("adapter: finance.RefundSettlement 不能为 nil（否则退款不入账）")
	}
	if txRunner == nil {
		return nil, errors.New("adapter: billing.TxRunner 不能为 nil（否则账单与资金无法同事务）")
	}
	return &RefundSettlementAdapter{db: db, settlement: settlement, txRunner: txRunner}, nil
}

// 编译期断言：满足 billing 的退款持久化契约。
var _ billing.RefundRepository = (*RefundSettlementAdapter)(nil)

// SumRefundedForInvoice 返回某账单**已完成**退款的累计金额。
//
// **数据源是 `finance_refunds`**（退款单的唯一权威表），不是 billing 自己的表。
// 只统计 `status='completed'`：处理中/失败的退款不占用可退额度。
func (a *RefundSettlementAdapter) SumRefundedForInvoice(ctx context.Context, invoiceID uint64) (int64, error) {
	if a == nil || a.db == nil {
		return 0, errors.New("adapter: 退款适配器未初始化")
	}
	if invoiceID == 0 {
		return 0, errors.New("adapter: invoiceID 不能为 0")
	}

	var sum sql.NullInt64
	err := billingConn(ctx, a.db).QueryRowContext(ctx, sumRefundedSQL, invoiceID).Scan(&sum)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计账单 %d 已退金额失败: %w", invoiceID, err)
	}
	// 无退款记录时 SUM 返回 NULL
	if !sum.Valid {
		return 0, nil
	}
	return sum.Int64, nil
}

// sumRefundedSQL 只统计 completed 状态。
//
// `invoice_id` 可空（手工退款可不关联账单），这里按非空匹配。
const sumRefundedSQL = `
SELECT COALESCE(SUM(amount_cents), 0)
FROM finance_refunds
WHERE invoice_id = ? AND status = 'completed'`

// InsertRefund 在**同一个事务**里完成：
//
//	账单行锁 → 复核 → 资金结算 → 账单状态 CAS
//
// **锁顺序固定为「账单行 → 账户行」**，与支付路径一致，避免死锁。
func (a *RefundSettlementAdapter) InsertRefund(ctx context.Context, rec *billing.RefundRecord) (uint64, error) {
	if rec == nil {
		return 0, errs.New(errs.CodePLTInternal, "adapter: 退款记录不能为 nil")
	}
	if rec.InvoiceID == 0 {
		return 0, errs.New(errs.CodeBILInvoiceStatusInvalid, "adapter: 退款必须关联账单")
	}

	var refundID uint64
	// 用 billing 的 TxRunner：它把 *sql.Tx 挂到 ctx（txScope），
	// finance 与 billing 两侧适配器都经 billingConn/ledgerExec 取到同一个事务。
	err := a.txRunner.RunInTx(ctx, func(txCtx context.Context) error {
		// ── 1. 账单行锁 + 读快照 ──
		inv, err := a.lockInvoiceForRefund(txCtx, rec.InvoiceID)
		if err != nil {
			return err
		}

		// ── 2. 复核（在锁内，防并发） ──
		if err := a.recheckRefundable(inv, rec); err != nil {
			return err
		}

		// ── 3. 资金结算（退款单 + 余额 + 台账 + 批次） ──
		//
		// **UserID 从账单行取**：`billing.RefundRecord` 没有 UserID 字段，
		// 而 `finance_refunds.user_id` 是 NOT NULL。第 1 步的行锁已经读到它，
		// 顺带完成状态复核，不额外查询。
		// **不传 Allocations**（FIN-REFUND-2）：
		//   - 余额支付的账单，其消费记录可分摊；
		//   - 第三方网关支付的账单没有 `finance_consumptions` 行（消费映射只在
		//     余额扣款时产生），此时「分摊为空」是真实事实，不是缺数据。
		//
		// `finance.RefundService.Create` 的契约是「分摊非空才校验合计」，
		// 因此这里留空不会被拒。**不得为了过校验而伪造分摊**——
		// 那会把「不知道资金来源」伪装成「资金可说明」，比留空危害更大。
		//
		//nolint:contextcheck // tx 由 asFinanceTx(txCtx) 派生（内部 context.WithValue），
		// 取消传播与 trace 链路都在；contextcheck 只认形参类型是 context.Context 的调用。
		id, serr := a.settlement.Settle(asFinanceTx(txCtx), &finance.RefundRequest{
			IdempotencyKey:  rec.IdempotencyKey,
			UserID:          inv.UserID,
			InvoiceID:       &rec.InvoiceID,
			AmountCents:     rec.AmountCents,
			Reason:          rec.Reason,
			OperatorID:      operatorPtr(rec.OperatorID),
			RefundableCents: inv.PayableCents - inv.RefundCents,
		})
		if serr != nil {
			return serr
		}
		refundID = id

		// ── 4. 账单状态 CAS ──
		return a.advanceInvoiceState(txCtx, rec)
	})
	if err != nil {
		return 0, err
	}
	return refundID, nil
}

// lockInvoiceForRefund 以 `SELECT ... FOR UPDATE` 锁住账单行。
//
// **必须 FOR UPDATE**：本函数返回的快照会用于「可退额度复核」，
// 不加锁的话两个并发退款会各自读到同一份快照并双双通过校验。
// 账单级 advisory lock（`LockManager`）只在单实例有效，多实例下靠不住。
func (a *RefundSettlementAdapter) lockInvoiceForRefund(ctx context.Context, invoiceID uint64) (*billing.Invoice, error) {
	row := billingConn(ctx, a.db).QueryRowContext(ctx, lockInvoiceForRefundSQL, invoiceID)

	var (
		inv       billing.Invoice
		status    string
		refundSt  string
		paidCents sql.NullInt64
	)
	err := row.Scan(&inv.ID, &inv.UserID, &status, &inv.PayableCents,
		&paidCents, &inv.RefundCents, &refundSt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errs.Newf(errs.CodeBILInvoiceNotFound, "账单 %d 不存在", invoiceID)
		}
		return nil, fmt.Errorf("adapter: 锁定账单 %d 失败: %w", invoiceID, err)
	}
	inv.Status = billing.InvoiceStatus(status)
	inv.RequiresRefundState = billing.RequiresRefundState(refundSt)
	if paidCents.Valid {
		inv.PaidCents = paidCents.Int64
	}
	return &inv, nil
}

const lockInvoiceForRefundSQL = `
SELECT id, user_id, status, payable_cents, paid_cents, refund_cents, requires_refund_state
FROM billing_invoices
WHERE id = ?
FOR UPDATE`

// recheckRefundable 在行锁内复核可退额度。
//
// **这是防「换 key 再退一次」的最后一道闸**：
// 幂等键只能防同一 key 重复提交，防不住攻击者换一个 key 再来。
func (a *RefundSettlementAdapter) recheckRefundable(inv *billing.Invoice, rec *billing.RefundRecord) error {
	// 只有已支付的账单可退。refunded 的再退一次 = 重复退款。
	//
	// **显式列出全部状态**（.golangci.yml 的 exhaustive 不认 default）：
	// 将来 InvoiceStatus 加了新值，编译器会在这里提醒补分支，
	// 而不是让新状态悄悄落进「不可退」。
	switch inv.Status {
	case billing.InvoicePaid:
		// 正常路径
	case billing.InvoiceUnpaid:
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %d 尚未支付，不能退款", inv.ID)
	case billing.InvoiceCancelled:
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %d 已取消，不能退款", inv.ID)
	case billing.InvoiceRefunded:
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %d 已是 refunded 状态，不能再次退款", inv.ID)
	default:
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %d 状态为 %s，只有已支付的账单可退款", inv.ID, inv.Status)
	}

	// 可退额度 = 应付 - 已退。用减法而不是加法比较，避免溢出。
	remaining := inv.PayableCents - inv.RefundCents
	if remaining < 0 {
		// 已退超过应付：数据损坏，继续算会让额度校验形同虚设
		return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"账单 %d 已退 %d 超过应付 %d（数据异常，需人工核查）",
			inv.ID, inv.RefundCents, inv.PayableCents)
	}
	if rec.AmountCents > remaining {
		return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"退款 %d 超过账单 %d 的剩余可退额度 %d", rec.AmountCents, inv.ID, remaining)
	}
	return nil
}

// advanceInvoiceState 在同事务内推进账单状态。
//
// 两件事可独立发生（见 RefundRecord 字段注释）：
//   - MarkInvoiceRefunded：status='refunded' + refund_cents 累加
//   - ClearRequiresRefundState：requires_refund_state 按 CAS 推进
//
// **任一受影响 0 行都要回滚**：那说明状态已被别人改过，
// 退款不能单方面成立（钱已经退了，账单状态没跟上 = 数据不一致）。
func (a *RefundSettlementAdapter) advanceInvoiceState(ctx context.Context, rec *billing.RefundRecord) error {
	if rec.MarkInvoiceRefunded {
		res, err := billingConn(ctx, a.db).ExecContext(ctx, markInvoiceRefundedSQL,
			rec.AmountCents, rec.InvoiceID)
		if err != nil {
			return fmt.Errorf("adapter: 标记账单 %d 已退款失败: %w", rec.InvoiceID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("adapter: 读取受影响行数失败: %w", err)
		}
		if n == 0 {
			return errs.Newf(errs.CodeFINConcurrentModified,
				"账单 %d 状态已被其它操作修改，退款已回滚", rec.InvoiceID)
		}
		// **同步推进订单状态**（BIL-ORDER-2 的退款半边）：只把账单置为 refunded
		// 会让订单永久停在 paid、refund_cents 恒为 0，管理端按订单聚合的对账失真。
		// 同一事务内完成，CAS 条件 `o.status='paid'` 保证不会把已取消订单改回 refunded。
		if oerr := markOrderRefundedByInvoice(ctx, billingConn(ctx, a.db), rec.InvoiceID); oerr != nil {
			return oerr
		}
	}

	if rec.ClearRequiresRefundState {
		// CAS：前置状态由调用方指定（`StateFrom`）。
		// 为空时表示「不校验前置状态」——只用于账单从未打标的普通退款，
		// 但此时仍要求当前状态不是 already resolved（否则重复清除）。
		from := string(rec.StateFrom)
		if from == "" {
			from = string(billing.RefundStateFlagged)
		}
		// note 与状态同事务写入：退款原因（含操作人）是事后审计的唯一依据，
		// 此前 `_ = note` 丢弃导致「为什么这张单被退款」永久不可还原
		// （审计条目 CONTRACT-NOTE-1 / BE-REFUND-NOTE-DROPPED）。
		// 为空时保留库内原值，避免把认领阶段写下的依据抹掉。
		res, err := billingConn(ctx, a.db).ExecContext(ctx, resolveRefundStateSQL,
			rec.Reason, rec.InvoiceID, from)
		if err != nil {
			return fmt.Errorf("adapter: 清除账单 %d 的退款标记失败: %w", rec.InvoiceID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("adapter: 读取受影响行数失败: %w", err)
		}
		if n == 0 {
			return errs.Newf(errs.CodeFINConcurrentModified,
				"账单 %d 的退款状态已不是 %s（可能被其它操作修改），退款已回滚", rec.InvoiceID, from)
		}
	}
	return nil
}

// markOrderRefundedByInvoice 把账单所属订单推进到 refunded 并同步已退快照。
//
// 与支付路径的 markOrderPaidByInvoice 对称：账单是资金真源，订单是购买契约。
// 只推进账单会让订单永久停在 paid，按订单聚合的对账失真（BIL-ORDER-2）。
//
// `refund_cents` 从该订单全部账单重新聚合（一个订单可能多张账单）。
// 条件 `o.status IN ('paid','pending')`：pending 订单也可能被直接退掉
// （未付款却先退了预授权/补偿），两种都应推进到 refunded；
// cancelled 的订单不覆盖（取消是终态）。
const markOrderRefundedByInvoiceSQL = `
UPDATE billing_orders o
JOIN billing_invoices i ON i.order_id = o.id
SET o.status = 'refunded',
    o.refund_cents = (
      SELECT COALESCE(SUM(p.refund_cents), 0) FROM billing_invoices p WHERE p.order_id = o.id
    ),
    o.refunded_at = UTC_TIMESTAMP(3),
    o.updated_at = UTC_TIMESTAMP(3)
WHERE i.id = ? AND i.status = 'refunded' AND o.status IN ('paid', 'pending')`

// markOrderRefundedByInvoice 执行订单退款推进。
//
// 受影响 0 行不算错误：订单可能已被取消（终态）、或账单没挂订单
// （手工账单/补差账单）。两者都不是「退款失败」，退款本身已由账单 CAS 保证。
func markOrderRefundedByInvoice(ctx context.Context, conn billingQuerier, invoiceID uint64) error {
	if _, err := conn.ExecContext(ctx, markOrderRefundedByInvoiceSQL, invoiceID); err != nil {
		return fmt.Errorf("adapter: 账单 %d 推进所属订单为已退款失败: %w", invoiceID, err)
	}
	return nil
}

// markInvoiceRefundedSQL 把账单标记为已退款并累加已退金额。
// **带 status='paid' 前置条件**：多一层保护，即使前面的复核被绕过，
// 也不会把一张 cancelled 的账单改成 refunded。
const markInvoiceRefundedSQL = `
UPDATE billing_invoices
SET status = 'refunded',
    refund_cents = refund_cents + ?,
    refunded_at = UTC_TIMESTAMP(3),
    updated_at = UTC_TIMESTAMP(3)
WHERE id = ? AND status = 'paid'`

// resolveRefundStateSQL 以 CAS 把待退款状态推进到 resolved，并记录退款原因。
//
// `requires_refund_note` 写退款原因（含操作人，由上层拼好）：
// 它是运营事后核对「为什么这张单被退款」的唯一依据；
// 为空时保留原值（认领阶段已写下的处理依据不应被无关推进覆盖）。
const resolveRefundStateSQL = `
UPDATE billing_invoices
SET requires_refund_state = 'resolved',
    requires_refund_note  = COALESCE(NULLIF(?, ''), requires_refund_note),
    updated_at            = UTC_TIMESTAMP(3)
WHERE id = ? AND requires_refund_state = ?`

// operatorPtr 把 0 视为「系统发起」→ nil。
//
// `finance_refunds.operator_id` 可空：NULL 表示系统动作，
// 0 会让「按操作人统计」把系统动作混进某个不存在的管理员。
func operatorPtr(id uint64) *uint64 {
	if id == 0 {
		return nil
	}
	return &id
}
