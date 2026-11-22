package adapter

// 资金**读路径**与退款单写入的 SQL 执行测试（补充 TEST-ADAPTER-1 的覆盖面）。
//
// 这些用例的断言重心与 sqlmock_test.go 相同：SQL 文本、参数顺序、扫描目标
// 三者一致；但对象是流水查询（用户端/管理端流水列表）与 finance_refunds 写入。
//
// 流水列表最容易被「静默算错」的地方是 `change_cents` 的**符号**：
// 取绝对值或错位到 balance_after，页面显示的收入/支出就整体反了，
// 而类型检查与字符串包含断言都不会变红。

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
)

// TestSQLLedgerQueryCountThenList 列表与计数必须用**同一组过滤参数**。
func TestSQLLedgerQueryCountThenList(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewFinanceLedgerQueryRepo(db)
	if err != nil {
		t.Fatal(err)
	}

	uid := sql.NullInt64{Int64: 508, Valid: true}
	cash := sql.NullString{String: "cash", Valid: true}
	cons := sql.NullString{String: "consumption", Valid: true}
	mock.ExpectQuery("SELECT COUNT(*) FROM finance_ledger_entries WHERE (? IS NULL OR user_id = ?)").
		WithArgs(uid, uid, cash, cash, cons, cons,
			sql.NullString{}, sql.NullString{},
			sql.NullInt64{}, sql.NullInt64{},
			sql.NullTime{}, sql.NullTime{},
			sql.NullTime{}, sql.NullTime{}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery("SELECT id, entry_no, account_id, user_id, account_type, event_type, change_cents, balance_after_cents, currency, source_type, source_id, origin_type, origin_id, funding_lot_id, operator_type, operator_id, operator_name, remark, trace_id, created_at FROM finance_ledger_entries WHERE").
		WithArgs(uid, uid, cash, cash, cons, cons,
			sql.NullString{}, sql.NullString{},
			sql.NullInt64{}, sql.NullInt64{},
			sql.NullTime{}, sql.NullTime{},
			sql.NullTime{}, sql.NullTime{},
			int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "entry_no", "account_id", "user_id", "account_type", "event_type",
			"change_cents", "balance_after_cents", "currency",
			"source_type", "source_id", "origin_type", "origin_id", "funding_lot_id",
			"operator_type", "operator_id", "operator_name", "remark", "trace_id", "created_at",
		}).AddRow(
			uint64(901), "FL-901", int64(42), uint64(508), "cash", "consumption",
			int64(-3000), int64(7000), "CNY",
			"billing_invoice_payment", nil, nil, nil, nil,
			"system", nil, nil, "", nil, testTime,
		))

	entries, total, err := repo.Query(context.Background(), &finance.LedgerQuery{
		UserID: 508, AccountType: "cash", EventType: finance.EventConsumption, Limit: 20,
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if total != 1 || len(entries) != 1 {
		t.Fatalf("total=%d len=%d，期望 1/1", total, len(entries))
	}
	e := entries[0]
	if e.ID != 901 || e.AccountID == nil || *e.AccountID != 42 {
		t.Fatalf("主键/账户映射错误: %+v", e)
	}
	// 负数变动必须原样保留：取绝对值会让「支出」在列表里显示成收入。
	if e.ChangeCents != -3000 || e.BalanceAfterCents != 7000 {
		t.Fatalf("金额映射错误（符号/列错位？）: change=%d balance_after=%d",
			e.ChangeCents, e.BalanceAfterCents)
	}
	if e.SourceType != "billing_invoice_payment" || e.OperatorType != "system" {
		t.Fatalf("来源/操作人映射错误: %+v", e)
	}
	if e.SourceID != nil || e.OriginID != nil || e.FundingLotID != nil || e.OperatorID != nil {
		t.Fatalf("NULL 可空 ID 必须映射为 nil: %+v", e)
	}
	if e.EventType != finance.EventConsumption || e.Currency != finance.CurrencyCNY {
		t.Fatalf("枚举映射错误: %+v", e)
	}
	mustMet(t, mock)
}

// TestSQLLedgerQueryEmptyReturnsEmptySlice 无数据必须返回**空切片**（不是 nil）：
// JSON 里 `[]` 与 `null` 是两种形状，前端会当成两种状态。
func TestSQLLedgerQueryEmptyReturnsEmptySlice(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLedgerQueryRepoMust(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM finance_ledger_entries").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))

	entries, total, err := repo.Query(context.Background(), &finance.LedgerQuery{Limit: 20})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if total != 0 {
		t.Fatalf("total = %d，期望 0", total)
	}
	if entries == nil || len(entries) != 0 {
		t.Fatalf("必须返回非 nil 的空切片，实际 %#v", entries)
	}
	// total==0 时不得再发列表查询（mock 里没有第二条期望，多发即失败）。
	mustMet(t, mock)
}

// TestSQLLedgerPageArgsBounds 分页参数越界必须在拼 SQL 前拒绝。
//
// LIMIT/OFFSET 走 MySQL 协议的 int32：越界会被驱动拒绝或静默截断，
// 后者表现为翻页结果莫名重复/跳过。
func TestSQLLedgerPageArgsBounds(t *testing.T) {
	cases := []struct {
		name          string
		limit, offset int
		wantErr       bool
	}{
		{"limit=0", 0, 0, true},
		{"limit 负", -1, 0, true},
		{"offset 负", 1, -1, true},
		{"limit 超 int32", math.MaxInt32 + 1, 0, true},
		{"offset 超 int32", 1, math.MaxInt32 + 1, true},
		{"上边界", 1, math.MaxInt32, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := ledgerPageArgs(c.limit, c.offset)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v，期望报错=%v", err, c.wantErr)
			}
		})
	}
}

// TestSQLRefundRepoInsertArgs 退款单写入的参数顺序（idempotency_key 在最后）。
func TestSQLRefundRepoInsertArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceRefundRepoMust(t, db)

	operatorID := uint64(7)
	mock.ExpectExec("INSERT INTO finance_refunds (refund_no, user_id, invoice_id, amount_cents, status, reason, operator_id, idempotency_key) VALUES").
		WithArgs("RF-1", uint64(508), nil, int64(2000), "completed", "客户申请", operatorID, "idem-r-1").
		WillReturnResult(sqlmock.NewResult(501, 1))

	id, err := repo.Insert(context.Background(), &finance.Refund{
		RefundNo: "RF-1", UserID: 508, AmountCents: 2000,
		Status: finance.RefundCompleted, Reason: "客户申请",
		OperatorID: &operatorID, IdempotencyKey: "idem-r-1",
	})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id != 501 {
		t.Fatalf("退款单 ID = %d，期望 501", id)
	}
	mustMet(t, mock)
}

// TestSQLRefundRepoDuplicateKeyClassification 两个唯一键含义相反，必须分别映射：
// uk_user_idem = 幂等重放；uk_refund_no = 服务端单号生成器缺陷。
//
// 把后者误报成幂等重放，会让上层拿陈旧退款单当「本次已退」而跳过入账。
func TestSQLRefundRepoDuplicateKeyClassification(t *testing.T) {
	cases := []struct {
		name    string
		message string
		want    error
	}{
		{"幂等键冲突", "Duplicate entry '508-idem-x' for key 'finance_refunds.uk_user_idem'", ErrRefundIdempotencyConflict},
		{"单号冲突", "Duplicate entry 'RF-1' for key 'finance_refunds.uk_refund_no'", ErrRefundNoTaken},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, mock := newMockDB(t)
			repo := newFinanceRefundRepoMust(t, db)
			mock.ExpectExec("INSERT INTO finance_refunds").
				WillReturnError(&mysql.MySQLError{Number: 1062, Message: c.message})

			_, err := repo.Insert(context.Background(), &finance.Refund{
				RefundNo: "RF-1", UserID: 508, AmountCents: 100,
				Status: finance.RefundCompleted, IdempotencyKey: "idem-x",
			})
			if !errors.Is(err, c.want) {
				t.Fatalf("应映射为 %v，实际 %v", c.want, err)
			}
			mustMet(t, mock)
		})
	}
}

// TestSQLRefundRepoRejectsEmptyIdempotencyKey 空幂等键必须拒绝且不发 SQL。
func TestSQLRefundRepoRejectsEmptyIdempotencyKey(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceRefundRepoMust(t, db)

	_, err := repo.Insert(context.Background(), &finance.Refund{
		RefundNo: "RF-1", UserID: 508, AmountCents: 100, Status: finance.RefundCompleted,
	})
	if err == nil {
		t.Fatal("空幂等键必须拒绝（uk_user_idem 对多行 NULL 不生效，重放会重复退款）")
	}
	mustMet(t, mock) // 不得发出任何 SQL
}

// TestSQLRefundRepoAllocationArgs 分摊写入的参数顺序与外键归类。
func TestSQLRefundRepoAllocationArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceRefundRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_refund_allocations (refund_id, consumption_id, amount_cents) VALUES").
		WithArgs(uint64(501), uint64(11), int64(300)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	if _, err := repo.InsertAllocation(context.Background(), &finance.RefundAllocation{
		RefundID: 501, ConsumptionID: 11, AmountCents: 300,
	}); err != nil {
		t.Fatalf("InsertAllocation: %v", err)
	}

	mock.ExpectExec("INSERT INTO finance_refund_allocations").
		WillReturnError(&mysql.MySQLError{Number: 1452, Message: "fk_alloc_consumption"})
	_, err := repo.InsertAllocation(context.Background(), &finance.RefundAllocation{
		RefundID: 501, ConsumptionID: 987654, AmountCents: 300,
	})
	if err == nil || !strings.Contains(err.Error(), "消费记录") {
		t.Fatalf("消费记录缺失必须单独指出（FIN-REF-2），实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLBillingInvoiceListingScanOrder 列表查询与详情共用同一份列集与扫描顺序。
func TestSQLBillingInvoiceListingScanOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingInvoiceRepoMust(t, db)

	mock.ExpectQuery("FROM billing_invoices WHERE user_id = ? ORDER BY id DESC LIMIT ? OFFSET ?").
		WithArgs(uint64(508), int32(20), int32(0)).
		WillReturnRows(billingInvoiceTestRow())

	list, err := repo.ListByUser(context.Background(), 508, "", true, 20, 0)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("列表条数 = %d，期望 1", len(list))
	}
	if list[0].PayableCents != 10500 || list[0].PaidCents != 9800 ||
		list[0].RefundCents != 2000 || list[0].AmountCents != 12000 {
		t.Fatalf("列表映射错误（与详情共用列集，错位会一起错）: %+v", list[0])
	}
	mustMet(t, mock)
}

// 本文件用到的构造辅助。
func newFinanceLedgerQueryRepoMust(t *testing.T, db *sql.DB) *FinanceLedgerQueryRepo {
	t.Helper()
	r, err := NewFinanceLedgerQueryRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceLedgerQueryRepo: %v", err)
	}
	return r
}

func newFinanceRefundRepoMust(t *testing.T, db *sql.DB) *FinanceRefundRepo {
	t.Helper()
	r, err := NewFinanceRefundRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceRefundRepo: %v", err)
	}
	return r
}

// ── 列表 / 计数 / 聚合（此前全部 0% 覆盖） ─────────────────────────────

// TestSQLBillingOrderListAndCount 订单列表与计数。
//
// 两处都必须经 billingConn：`PlaceOrderService` 在事务里写订单后立即统计，
// 若计数走另一条连接，事务内会读到「尚未提交」的旧值。
func TestSQLBillingOrderListAndCount(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingOrderRepoMust(t, db)

	mock.ExpectQuery("FROM billing_orders WHERE user_id = ? ORDER BY id DESC LIMIT ? OFFSET ?").
		WithArgs(uint64(508), int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "order_no", "user_id", "product_id", "type", "status", "currency",
			"amount_cents", "discount_cents", "member_discount_cents",
			"paid_cents", "refund_cents", "billing_cycle", "quantity",
			"product_snapshot", "service_id", "paid_at", "refunded_at", "cancelled_at", "created_at",
		}).AddRow(
			uint64(3), "ORD-3", uint64(508), int64(9), "new", "refunded", "CNY",
			int64(12000), int64(0), int64(0),
			int64(12000), int64(3000), "monthly", uint32(1),
			[]byte(`{"sku":"sms"}`), nil, testTime, testTime, nil, testTime,
		))
	mock.ExpectQuery("SELECT COUNT(*) FROM billing_orders WHERE user_id = ?").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	list, err := repo.ListByUser(context.Background(), 508, "", true, 20, 0)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if len(list) != 1 || list[0].RefundCents != 3000 || list[0].Status != billing.OrderRefunded {
		t.Fatalf("订单列表映射错误: %+v", list)
	}
	total, err := repo.CountByUser(context.Background(), 508)
	if err != nil || total != 1 {
		t.Fatalf("CountByUser = (%d, %v)，期望 (1, nil)", total, err)
	}
	mustMet(t, mock)
}

// TestSQLBillingInvoiceListVariants 按订单 / 待退款 两种列表 + 计数。
func TestSQLBillingInvoiceListVariants(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingInvoiceRepoMust(t, db)

	mock.ExpectQuery("FROM billing_invoices WHERE order_id = ? ORDER BY id").
		WithArgs(sql.NullInt64{Int64: 3, Valid: true}).
		WillReturnRows(billingInvoiceTestRow())
	mock.ExpectQuery("FROM billing_invoices WHERE requires_refund_state = 'flagged' ORDER BY requires_refund_at ASC LIMIT ?").
		WithArgs(int32(50)).
		WillReturnRows(billingInvoiceTestRow())
	mock.ExpectQuery("SELECT COUNT(*) FROM billing_invoices WHERE user_id = ?").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(2)))

	byOrder, err := repo.ListByOrder(context.Background(), 3)
	if err != nil || len(byOrder) != 1 {
		t.Fatalf("ListByOrder = (%d 条, %v)", len(byOrder), err)
	}
	flagged, err := repo.ListRequiringRefund(context.Background(), 50)
	if err != nil || len(flagged) != 1 {
		t.Fatalf("ListRequiringRefund = (%d 条, %v)", len(flagged), err)
	}
	// 筛选条件必须写死在 SQL 里（按 state 而非布尔 flag），读回来的状态即证据。
	if flagged[0].RequiresRefundState != billing.RefundStateFlagged {
		t.Fatalf("待退款列表的状态 = %q", flagged[0].RequiresRefundState)
	}
	total, err := repo.CountByUser(context.Background(), 508)
	if err != nil || total != 2 {
		t.Fatalf("CountByUser = (%d, %v)，期望 (2, nil)", total, err)
	}
	mustMet(t, mock)
}

// TestSQLBillingPaymentListAndSum 支付列表（12 列扫描，含 payment_no）与成功金额聚合。
func TestSQLBillingPaymentListAndSum(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingPaymentRepoMust(t, db)

	mock.ExpectQuery("FROM billing_payments WHERE invoice_id = ? ORDER BY id").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "payment_no", "user_id", "invoice_id", "gateway_key", "payment_type", "amount_cents",
			"currency", "status", "gateway_trade_no", "paid_at", "created_at",
		}).
			AddRow(uint64(12), "PY-A", uint64(508), int64(5), "alipay", "alipay",
				int64(4000), "CNY", "succeeded", "GW-1", testTime, testTime).
			AddRow(uint64(13), "PY-B", uint64(508), int64(5), "wechat", "wechat",
				int64(6000), "CNY", "cancelled", nil, nil, testTime))
	mock.ExpectQuery("SELECT COALESCE(SUM(amount_cents), 0) FROM billing_payments WHERE invoice_id = ? AND status = 'succeeded'").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(int64(4000)))

	list, err := repo.ListByInvoice(context.Background(), 5)
	if err != nil {
		t.Fatalf("ListByInvoice: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("支付条数 = %d，期望 2", len(list))
	}
	if list[0].AmountCents != 4000 || list[0].Status != billing.PaymentSucceeded {
		t.Fatalf("第 1 条映射错误: %+v", list[0])
	}
	// cancelled 必须映射回域模型的 failed，且 NULL paid_at 映射为 nil。
	if list[1].Status != billing.PaymentFailed || list[1].PaidAt != nil {
		t.Fatalf("第 2 条映射错误: %+v", list[1])
	}
	sum, err := repo.SumSucceededForInvoice(context.Background(), 5)
	if err != nil || sum != 4000 {
		t.Fatalf("SumSucceededForInvoice = (%d, %v)，期望 (4000, nil)", sum, err)
	}
	mustMet(t, mock)
}

// TestSQLBillingListsReturnEmptySlice 空结果必须是空切片（JSON [] 而不是 null）。
func TestSQLBillingListsReturnEmptySlice(t *testing.T) {
	db, mock := newMockDB(t)
	orders := newBillingOrderRepoMust(t, db)

	mock.ExpectQuery("FROM billing_orders WHERE user_id = ? ORDER BY id DESC").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "order_no", "user_id", "product_id", "type", "status", "currency",
			"amount_cents", "discount_cents", "member_discount_cents",
			"paid_cents", "refund_cents", "billing_cycle", "quantity",
			"product_snapshot", "service_id", "paid_at", "refunded_at", "cancelled_at", "created_at",
		}))

	list, err := orders.ListByUser(context.Background(), 508, "", true, 20, 0)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if list == nil || len(list) != 0 {
		t.Fatalf("必须返回非 nil 空切片，实际 %#v", list)
	}
	mustMet(t, mock)
}

// TestSQLBillingListSortOrderApplied sort=created_at 必须真正改变 ORDER BY。
//
// 契约声明支持 sort（created_at/id），旧实现解析后丢弃、恒 ORDER BY id DESC
// （CONTRACT-SORT-IGNORED-04）。此用例钉死白名单排序真正生效。
func TestSQLBillingListSortOrderApplied(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingOrderRepoMust(t, db)

	mock.ExpectQuery("FROM billing_orders WHERE user_id = ? ORDER BY created_at ASC LIMIT ? OFFSET ?").
		WithArgs(uint64(508), int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "order_no", "user_id", "product_id", "type", "status", "currency",
			"amount_cents", "discount_cents", "member_discount_cents",
			"paid_cents", "refund_cents", "billing_cycle", "quantity",
			"product_snapshot", "service_id", "paid_at", "refunded_at", "cancelled_at", "created_at",
		}))

	if _, err := repo.ListByUser(context.Background(), 508, "created_at", false, 20, 0); err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	mustMet(t, mock)
}
