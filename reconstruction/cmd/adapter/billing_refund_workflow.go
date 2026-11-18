package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/billing"
)

// BillingRefundWorkflowRepo 实现 billing.RefundWorkflowRepository。
//
// 运营闭环（认领 → 退款 → 核销）需要按 `requires_refund_state` 枚举账单，
// 并用 CAS 推进状态。这里刻意**不复用** BillingInvoiceRepo 的通用更新：
// 闭环迁移带 `from` 前置条件（乐观锁），通用更新是覆盖写；
// 混用会让两个运营同时处理同一张账单时都"成功"，于是同一张账单被退两次。
type BillingRefundWorkflowRepo struct {
	db *sql.DB
}

// NewBillingRefundWorkflowRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewBillingRefundWorkflowRepo(db *sql.DB) (*BillingRefundWorkflowRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingRefundWorkflowRepo{db: db}, nil
}

var _ billing.RefundWorkflowRepository = (*BillingRefundWorkflowRepo)(nil)

// listByStateSQL 按状态枚举待处理账单。
//
// **只看 state，不看布尔 flag**：flag 是历史遗留的粗粒度标记，
// state 才是权威（见迁移 000010 第 368 行的注释）。
//
// 列顺序与 scanWorkflowInvoice 逐一对应。
const listByStateSQL = `
SELECT id, invoice_no, user_id, order_id, origin_invoice_id, product_id,
       type, status, currency, billing_cycle, quantity,
       amount_cents, discount_cents, member_discount_cents,
       payable_cents, paid_cents, refund_cents,
       due_at, paid_at, cancelled_at,
       fulfillment_pending, requires_refund, requires_refund_state,
       created_at, updated_at
FROM billing_invoices
WHERE requires_refund_state = ?
ORDER BY id ASC
LIMIT ?`

// ListByState 按 `requires_refund_state` 枚举。
func (r *BillingRefundWorkflowRepo) ListByState(ctx context.Context, state billing.RequiresRefundState, limit int32) ([]billing.Invoice, error) {
	if limit <= 0 {
		return nil, errors.New("adapter: 枚举上限必须大于 0")
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listByStateSQL, string(state), limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 按状态 %q 枚举账单失败: %w", state, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]billing.Invoice, 0, limit)
	for rows.Next() {
		inv, err := scanWorkflowInvoice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历账单行失败: %w", err)
	}
	return out, nil
}

// scanWorkflowInvoice 按 listByStateSQL 的列顺序扫描一行。
func scanWorkflowInvoice(rows *sql.Rows) (*billing.Invoice, error) {
	var (
		inv            billing.Invoice
		orderID        sql.NullInt64
		originID       sql.NullInt64
		productID      sql.NullInt64
		quantity       sql.NullInt64
		dueAt          sql.NullTime
		paidAt         sql.NullTime
		cancelledAt    sql.NullTime
		fulfillPending int8
		requiresRefund int8
		refundState    string
		createdAt      time.Time
		updatedAt      time.Time
	)
	if err := rows.Scan(
		&inv.ID, &inv.InvoiceNo, &inv.UserID, &orderID, &originID, &productID,
		&inv.Type, &inv.Status, &inv.Currency, &inv.BillingCycle, &quantity,
		&inv.AmountCents, &inv.DiscountCents, &inv.MemberDiscountCents,
		&inv.PayableCents, &inv.PaidCents, &inv.RefundCents,
		&dueAt, &paidAt, &cancelledAt,
		&fulfillPending, &requiresRefund, &refundState,
		&createdAt, &updatedAt,
	); err != nil {
		return nil, fmt.Errorf("adapter: 扫描账单行失败: %w", err)
	}

	// 可空 BIGINT → *uint64：负值与 0 都视为无引用（非法的外键值）
	inv.OrderID = safePositiveToUint64(orderID.Int64)
	inv.OriginInvoiceID = safePositiveToUint64(originID.Int64)
	inv.ProductID = safePositiveToUint64(productID.Int64)

	// quantity 在库内是 UNSIGNED INT，域模型是 uint32
	if quantity.Valid && quantity.Int64 > 0 {
		inv.Quantity = uint32(quantity.Int64) //nolint:gosec // 已断言 >0 且列类型决定上界远小于 MaxUint32
	}

	inv.DueAt = nullTimePtr(dueAt)
	inv.PaidAt = nullTimePtr(paidAt)
	inv.CancelledAt = nullTimePtr(cancelledAt)

	inv.FulfillmentPending = fulfillPending != 0
	inv.RequiresRefund = requiresRefund != 0
	inv.RequiresRefundState = billing.RequiresRefundState(refundState)
	inv.CreatedAt = createdAt
	inv.UpdatedAt = updatedAt
	return &inv, nil
}

// transitionStateSQL 是 CAS 状态推进，同时把处理依据写进
// `requires_refund_note`。
//
// **`AND requires_refund_state = ?` 是唯一的安全保证**：
// 少了它，两个运营同时点「认领」都会返回成功。
//
// **note 必须一起写**：`billing_invoices.requires_refund_note`
// （迁移 000010 第 374 行）是运营认领/冲抵/清除的**唯一事后解释**
// （谁、为什么）。此前该参数被 `_ = note` 丢弃，审计线索永久丢失
// （审计条目 CONTRACT-NOTE-1 / BE-REFUND-NOTE-DROPPED）。
//
// `COALESCE(NULLIF(?, ”), requires_refund_note)`：note 为空时保留原值，
// 不让一次不带说明的推进把上一步的依据清掉（例如认领写了原因，
// 后续自动推进到 resolved 时没有 note，不应抹掉认领理由）。
const transitionStateSQL = `
UPDATE billing_invoices
SET requires_refund_state = ?,
    requires_refund_note  = COALESCE(NULLIF(?, ''), requires_refund_note),
    updated_at            = UTC_TIMESTAMP(3)
WHERE id = ? AND requires_refund_state = ?`

// TransitionState 以 CAS 推进状态，返回受影响行数（0 = 已被别人改过）。
//
// note 是本次推进的处理依据（operator id + 说明），写入
// `requires_refund_note`；为空时保留库内原值（见 transitionStateSQL 注释）。
func (r *BillingRefundWorkflowRepo) TransitionState(ctx context.Context, invoiceID uint64, from, to billing.RequiresRefundState, note string) (int64, error) {
	if invoiceID == 0 {
		return 0, errors.New("adapter: invoiceID 不能为 0")
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, transitionStateSQL,
		string(to), note, invoiceID, string(from))
	if err != nil {
		return 0, fmt.Errorf("adapter: 推进账单 %d 状态（%s→%s）失败: %w", invoiceID, from, to, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取受影响行数失败: %w", err)
	}
	return n, nil
}

// countByStateSQL 统计某状态的账单数（供告警与门禁）。
const countByStateSQL = `
SELECT COUNT(*) FROM billing_invoices WHERE requires_refund_state = ?`

// CountByState 统计某状态的数量。
func (r *BillingRefundWorkflowRepo) CountByState(ctx context.Context, state billing.RequiresRefundState) (int64, error) {
	var n int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, countByStateSQL, string(state)).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计状态 %q 失败: %w", state, err)
	}
	return n, nil
}
