package adapter

// 退款运营闭环仓储（TestSQL 系列的一部分）。
//
// # 为什么要单独执行这些 SQL
//
// `TransitionState` 的 CAS 前置条件（`AND requires_refund_state = ?`）是
// 「两个运营同时认领同一张账单」的唯一防线。旧测试用 `strings.Count(sql, "?")`
// 断言占位符个数——如果两个 `?` 互换位置（state 与 from 对调），
// 计数仍然是 4，字符串断言全绿，但 CAS 语义已经反了。
//
// 这里用 sqlmock 的 `WithArgs` 钉死**参数顺序**，并让
// `scanWorkflowInvoice` 的 25 列扫描顺序被真实结果集走一遍。

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/billing"
)

func newBillingRefundWorkflowRepoMust(t *testing.T, db *sql.DB) *BillingRefundWorkflowRepo {
	t.Helper()
	r, err := NewBillingRefundWorkflowRepo(db)
	if err != nil {
		t.Fatalf("NewBillingRefundWorkflowRepo: %v", err)
	}
	return r
}

// TestSQLRefundWorkflowListByStateScanOrder 枚举 + 25 列扫描。
func TestSQLRefundWorkflowListByStateScanOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRefundWorkflowRepoMust(t, db)

	mock.ExpectQuery("SELECT id, invoice_no, user_id, order_id, origin_invoice_id, product_id, type, status, currency, billing_cycle, quantity, amount_cents, discount_cents, member_discount_cents, payable_cents, paid_cents, refund_cents, due_at, paid_at, cancelled_at, fulfillment_pending, requires_refund, requires_refund_state, created_at, updated_at FROM billing_invoices WHERE requires_refund_state = ? ORDER BY id ASC LIMIT ?").
		WithArgs("flagged", int32(50)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "invoice_no", "user_id", "order_id", "origin_invoice_id", "product_id",
			"type", "status", "currency", "billing_cycle", "quantity",
			"amount_cents", "discount_cents", "member_discount_cents",
			"payable_cents", "paid_cents", "refund_cents",
			"due_at", "paid_at", "cancelled_at",
			"fulfillment_pending", "requires_refund", "requires_refund_state",
			"created_at", "updated_at",
		}).AddRow(
			uint64(9), "INV-9", uint64(508), int64(3), nil, int64(11),
			"new", "paid", "CNY", "monthly", int64(2),
			int64(9000), int64(0), int64(0),
			int64(9000), int64(9000), int64(0),
			nil, testTime, nil,
			int8(1), int8(1), "flagged",
			testTime, testTime,
		))

	list, err := repo.ListByState(context.Background(), billing.RefundStateFlagged, 50)
	if err != nil {
		t.Fatalf("ListByState: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("条数 = %d，期望 1", len(list))
	}
	inv := list[0]
	if inv.ID != 9 || inv.InvoiceNo != "INV-9" || inv.UserID != 508 {
		t.Fatalf("主键区映射错误: %+v", inv)
	}
	if inv.OrderID == nil || *inv.OrderID != 3 || inv.ProductID == nil || *inv.ProductID != 11 {
		t.Fatalf("可空 ID 映射错误: order=%v product=%v", inv.OrderID, inv.ProductID)
	}
	if inv.OriginInvoiceID != nil {
		t.Fatalf("NULL origin_invoice_id 应为 nil，实际 %v", *inv.OriginInvoiceID)
	}
	// 三个金额列相邻且同为 int64：错位只会算错钱。
	if inv.PayableCents != 9000 || inv.PaidCents != 9000 || inv.RefundCents != 0 {
		t.Fatalf("资金列映射错误: %+v", inv)
	}
	if inv.Quantity != 2 || !inv.FulfillmentPending || !inv.RequiresRefund {
		t.Fatalf("数量/标记映射错误: %+v", inv)
	}
	if inv.RequiresRefundState != billing.RefundStateFlagged {
		t.Fatalf("状态 = %q，期望 flagged", inv.RequiresRefundState)
	}
	mustMet(t, mock)
}

// TestSQLRefundWorkflowTransitionArgs **CAS 参数顺序**：to、note、id、from。
//
// 若 from 与 to 对调，SQL 的 WHERE 会拿「目标状态」去匹配「当前状态」，
// CAS 恒不命中（运营永远认领失败），而占位符计数断言仍然通过。
func TestSQLRefundWorkflowTransitionArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRefundWorkflowRepoMust(t, db)

	mock.ExpectExec("UPDATE billing_invoices SET requires_refund_state = ?, requires_refund_note = COALESCE(NULLIF(?, ''), requires_refund_note), updated_at = UTC_TIMESTAMP(3) WHERE id = ? AND requires_refund_state = ?").
		WithArgs("in_progress", "admin#7 认领", uint64(9), "flagged").
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.TransitionState(context.Background(), 9,
		billing.RefundStateFlagged, billing.RefundStateInProgress, "admin#7 认领")
	if err != nil {
		t.Fatalf("TransitionState: %v", err)
	}
	if n != 1 {
		t.Fatalf("受影响行数 = %d，期望 1", n)
	}
	mustMet(t, mock)
}

// TestSQLRefundWorkflowTransitionCASMiss 0 行表示已被别人改过，必须原样返回 0
// （服务层据此返回并发冲突，而不是静默成功）。
func TestSQLRefundWorkflowTransitionCASMiss(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRefundWorkflowRepoMust(t, db)

	mock.ExpectExec("UPDATE billing_invoices SET requires_refund_state = ?").
		WillReturnResult(sqlmock.NewResult(0, 0))

	n, err := repo.TransitionState(context.Background(), 9,
		billing.RefundStateFlagged, billing.RefundStateInProgress, "")
	if err != nil || n != 0 {
		t.Fatalf("CAS 未命中应返回 (0, nil)，实际 (%d, %v)", n, err)
	}
	mustMet(t, mock)
}

// TestSQLRefundWorkflowCountByState 统计必须按 state 而不是布尔 flag。
func TestSQLRefundWorkflowCountByState(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRefundWorkflowRepoMust(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM billing_invoices WHERE requires_refund_state = ?").
		WithArgs("in_progress").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))

	n, err := repo.CountByState(context.Background(), billing.RefundStateInProgress)
	if err != nil || n != 3 {
		t.Fatalf("CountByState = (%d, %v)，期望 (3, nil)", n, err)
	}
	mustMet(t, mock)
}

// TestSQLRefundWorkflowRejectsZeroLimit 上限为 0 会让 SQL 返回空集，
// 看起来像「没有待处理账单」——必须在拼 SQL 前拒绝。
func TestSQLRefundWorkflowRejectsZeroLimit(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRefundWorkflowRepoMust(t, db)

	if _, err := repo.ListByState(context.Background(), billing.RefundStateFlagged, 0); err == nil {
		t.Fatal("limit=0 必须拒绝")
	}
	mustMet(t, mock) // 不得发 SQL
}
