package adapter

// 客户端计费补全仓储的 sqlmock 单测（billing_client_ops.go / billing_create_bridges.go）。
//
// # 为什么这些用例必须存在
//
// 本批新增的写路径全部是「带前置条件的 UPDATE」：条件写错一个，
// 就是「取消了一张已收款的账单」或「取消了一个已付款订单的挂单」。
// 服务层测试用的是内存替身，它无法证明 SQL 里的 WHERE 真的写了那些条件——
// 这里用 sqlmock 的**片段匹配**把条件逐条钉死在 SQL 文本上。
//
// 覆盖的核心风险：
//   - 取消账单的 SQL 漏掉 `paid_cents = 0` → 已收款账单可被取消；
//   - 取消订单的 SQL 漏掉 `NOT EXISTS (paid/refunded)` → 毁掉已付款契约；
//   - 级联取消账单时误伤已付/已退账单；
//   - 明细写入参数顺序错位 → 金额列串行（单价写成小计等）；
//   - 幂等结果解析失败却退化成「重新下单」。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 构造 ────────────────────────────────────────────────────────────────

func TestClientOpsAdaptersRejectNilDB(t *testing.T) {
	if _, err := NewBillingInvoiceCancelRepo(nil); err == nil {
		t.Fatal("NewBillingInvoiceCancelRepo(nil) 必须拒绝")
	}
	if _, err := NewBillingOrderCancelRepo(nil); err == nil {
		t.Fatal("NewBillingOrderCancelRepo(nil) 必须拒绝")
	}
	if _, err := NewBillingInvoiceItemRepo(nil); err == nil {
		t.Fatal("NewBillingInvoiceItemRepo(nil) 必须拒绝")
	}
	if _, err := NewBillingCreateIdempotency(nil); err == nil {
		t.Fatal("NewBillingCreateIdempotency(nil) 必须拒绝")
	}
	if _, err := NewCatalogPricerRepo(nil); err == nil {
		t.Fatal("NewCatalogPricerRepo(nil) 必须拒绝")
	}
	if _, err := NewBillingCouponResolver(nil); err == nil {
		t.Fatal("NewBillingCouponResolver(nil) 必须拒绝")
	}
}

// ── 账单取消 SQL ────────────────────────────────────────────────────────

// TestSQLCancelUnpaidInvoiceConditions 取消账单的三个前置条件必须同时出现在 SQL 里。
func TestSQLCancelUnpaidInvoiceConditions(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewBillingInvoiceCancelRepo(db)
	if err != nil {
		t.Fatalf("NewBillingInvoiceCancelRepo: %v", err)
	}

	mock.ExpectExec("UPDATE billing_invoices SET status = 'cancelled', cancelled_at = ?, updated_at = ? WHERE id = ? AND status = 'unpaid' AND paid_cents = 0 AND cancelled_at IS NULL").
		WithArgs(testTime, testTime, uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.CancelUnpaidInvoice(context.Background(), 11, testTime)
	if err != nil {
		t.Fatalf("CancelUnpaidInvoice: %v", err)
	}
	if n != 1 {
		t.Fatalf("影响行数应为 1，实际 %d", n)
	}
	mustMet(t, mock)
}

// TestSQLCancelUnpaidInvoiceCASMiss 0 行原样返回（服务层据此报并发冲突）。
func TestSQLCancelUnpaidInvoiceCASMiss(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingInvoiceCancelRepo(db)

	mock.ExpectExec("UPDATE billing_invoices SET status = 'cancelled'").
		WithArgs(testTime, testTime, uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	n, err := repo.CancelUnpaidInvoice(context.Background(), 11, testTime)
	if err != nil {
		t.Fatalf("CAS 未命中不应报错: %v", err)
	}
	if n != 0 {
		t.Fatalf("影响行数应为 0，实际 %d", n)
	}
	mustMet(t, mock)
}

// TestSQLCancelPendingOrderOfInvoiceGuards 挂单取消必须排除「有已付/已退账单」的订单。
func TestSQLCancelPendingOrderOfInvoiceGuards(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingInvoiceCancelRepo(db)

	mock.ExpectExec("UPDATE billing_orders o JOIN billing_invoices i ON i.order_id = o.id SET o.status = 'cancelled'").
		WithArgs(testTime, uint64(11), uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.CancelPendingOrderOfInvoice(context.Background(), 11, testTime)
	if err != nil {
		t.Fatalf("CancelPendingOrderOfInvoice: %v", err)
	}
	if n != 1 {
		t.Fatalf("影响行数应为 1，实际 %d", n)
	}
	// 片段匹配只能证明「语句被调用、参数顺序正确」；
	// 条件文本用下面的静态断言钉死（sqlmock 的 matcher 是子串匹配，
	// 匹配成功不代表整条语句完整——漏掉一部分条件仍会「通过」）。
	mustMet(t, mock)
}

// TestCancelPendingOrderSQLContainsGuards 静态校验条件文本（防有人「简化」WHERE）。
func TestCancelPendingOrderSQLContainsGuards(t *testing.T) {
	required := []string{
		"o.status = 'pending'",
		"NOT EXISTS",
		"i2.status IN ('paid','refunded')",
	}
	for _, frag := range required {
		if !strings.Contains(cancelPendingOrderOfInvoiceSQL, frag) {
			t.Fatalf("取消挂单 SQL 缺少前置条件 %q", frag)
		}
	}
}

// TestCancelPendingOrderByOrderSQLContainsGuards 订单侧取消同样必须排除已付/已退账单。
func TestCancelPendingOrderByOrderSQLContainsGuards(t *testing.T) {
	required := []string{
		"o.status = 'pending'",
		"NOT EXISTS",
		"i.status IN ('paid','refunded')",
	}
	for _, frag := range required {
		if !strings.Contains(cancelPendingOrderSQL, frag) {
			t.Fatalf("订单取消 SQL 缺少前置条件 %q", frag)
		}
	}
}

// TestCancelUnpaidInvoicesOfOrderSQLContainsGuards 级联取消不得波及已付/已退账单。
func TestCancelUnpaidInvoicesOfOrderSQLContainsGuards(t *testing.T) {
	required := []string{
		"WHERE order_id = ?",
		"status = 'unpaid'",
		"paid_cents = 0",
	}
	for _, frag := range required {
		if !strings.Contains(cancelUnpaidInvoicesOfOrderSQL, frag) {
			t.Fatalf("级联取消 SQL 缺少前置条件 %q", frag)
		}
	}
}

// TestSQLCountPendingPayments 待支付单计数的两条语句（按账单 / 按订单）。
func TestSQLCountPendingPayments(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingInvoiceCancelRepo(db)

	mock.ExpectQuery("SELECT COUNT(*) FROM billing_payments WHERE invoice_id = ? AND status = 'pending'").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(int64(2)))
	n, err := repo.CountPendingForInvoice(context.Background(), 11)
	if err != nil || n != 2 {
		t.Fatalf("按账单计数应为 2，实际 %d / %v", n, err)
	}

	mock.ExpectQuery("SELECT COUNT(*) FROM billing_payments p JOIN billing_invoices i ON i.id = p.invoice_id").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(int64(1)))
	n, err = repo.CountPendingForOrder(context.Background(), 7)
	if err != nil || n != 1 {
		t.Fatalf("按订单计数应为 1，实际 %d / %v", n, err)
	}
	mustMet(t, mock)
}

// TestSQLGetInvoiceForReadNotFound 账单不存在 → billing.ErrInvoiceNotFound。
func TestSQLGetInvoiceForReadNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingInvoiceCancelRepo(db)

	mock.ExpectQuery("FROM billing_invoices WHERE id = ?").
		WithArgs(uint64(404)).
		WillReturnError(sql.ErrNoRows)

	_, err := repo.GetInvoiceForRead(context.Background(), 404)
	if !errors.Is(err, billing.ErrInvoiceNotFound) {
		t.Fatalf("应返回 ErrInvoiceNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLGetPaymentForReadNotFound 支付不存在 → billing.ErrPaymentNotFound（不是 (nil,nil)）。
func TestSQLGetPaymentForReadNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingInvoiceCancelRepo(db)

	mock.ExpectQuery("FROM billing_payments WHERE id = ?").
		WithArgs(uint64(404)).
		WillReturnError(sql.ErrNoRows)

	_, err := repo.GetPaymentForRead(context.Background(), 404)
	if !errors.Is(err, billing.ErrPaymentNotFound) {
		t.Fatalf("应返回 ErrPaymentNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── 订单取消 ────────────────────────────────────────────────────────────

// TestOrderCancelGetForUpdateRequiresTx 无事务作用域时必须拒绝（行锁会失效）。
func TestOrderCancelGetForUpdateRequiresTx(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewBillingOrderCancelRepo(db)

	if _, err := repo.GetForUpdate(context.Background(), 7); err == nil {
		t.Fatal("无事务作用域时 GetForUpdate 必须报错")
	}
}

// TestSQLCancelPendingOrderArgs 订单侧取消的参数顺序：时间、订单。
//
// **这条用例是补漏**：原先只测了「SQL 文本含哪些条件」的静态断言，
// 没有断言实参个数，于是 `CancelPendingOrder` 多传了一个 orderID
// （SQL 只有 2 个占位符，实参给了 3 个）一路绿到线上。
// MySQL 驱动遇到「实参多于占位符」会直接报错，等于取消订单永远 500。
// 因此这里必须用 sqlmock 断言实参**逐个**比对，而不是只匹配 SQL 前缀。
func TestSQLCancelPendingOrderArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingOrderCancelRepo(db)

	mock.ExpectExec("UPDATE billing_orders o SET o.status = 'cancelled', o.cancelled_at = ?, o.updated_at = UTC_TIMESTAMP(3) WHERE o.id = ? AND o.status = 'pending'").
		WithArgs(testTime, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.CancelPendingOrder(context.Background(), 7, testTime)
	if err != nil || n != 1 {
		t.Fatalf("应影响 1 行，实际 %d / %v", n, err)
	}
	mustMet(t, mock)
}

// TestSQLCancelPendingOrderCASMiss 0 行原样返回（服务层据此报并发冲突）。
func TestSQLCancelPendingOrderCASMiss(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingOrderCancelRepo(db)

	mock.ExpectExec("UPDATE billing_orders o SET o.status = 'cancelled'").
		WithArgs(testTime, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	n, err := repo.CancelPendingOrder(context.Background(), 7, testTime)
	if err != nil {
		t.Fatalf("CAS 未命中不应报错: %v", err)
	}
	if n != 0 {
		t.Fatalf("影响行数应为 0，实际 %d", n)
	}
	mustMet(t, mock)
}

// TestSQLCancelUnpaidInvoicesOfOrderArgs 级联取消的参数顺序：时间、时间、订单。
func TestSQLCancelUnpaidInvoicesOfOrderArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingOrderCancelRepo(db)

	mock.ExpectExec("UPDATE billing_invoices SET status = 'cancelled', cancelled_at = ?, updated_at = ? WHERE order_id = ? AND status = 'unpaid' AND paid_cents = 0").
		WithArgs(testTime, testTime, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 2))

	n, err := repo.CancelUnpaidInvoicesOfOrder(context.Background(), 7, testTime)
	if err != nil || n != 2 {
		t.Fatalf("应影响 2 行，实际 %d / %v", n, err)
	}
	mustMet(t, mock)
}

// ── 账单明细 ────────────────────────────────────────────────────────────

// TestSQLInsertItemsArgs 明细写入的**参数顺序**必须与列序一致。
//
// 串列是这个方法最危险的缺陷：单价写进小计、小计写进单价，金额看起来
// 「有值」但账实不符，且不会有任何报错。
func TestSQLInsertItemsArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingInvoiceItemRepo(db)

	meta := json.RawMessage(`{"billing_cycle":"monthly"}`)
	mock.ExpectExec("INSERT INTO billing_invoice_items (invoice_id, item_name, item_type, quantity, unit_price_cents, discount_amount_cents, line_amount_cents, meta_json) VALUES").
		WithArgs(uint64(88), "云主机 S", "normal", uint32(3), int64(5000), int64(0), int64(15000), []byte(meta)).
		WillReturnResult(sqlmock.NewResult(1, 1))

	err := repo.InsertItems(context.Background(), 88, []billing.InvoiceItem{{
		InvoiceID: 88, Name: "云主机 S", Type: "normal", Quantity: 3,
		UnitPriceCents: 5000, DiscountAmountCents: 0, LineAmountCents: 15000, Meta: meta,
	}})
	if err != nil {
		t.Fatalf("InsertItems: %v", err)
	}
	mustMet(t, mock)
}

// TestInsertItemsRejectsCrossInvoice 明细的 invoice_id 与目标账单不一致必须拒绝。
func TestInsertItemsRejectsCrossInvoice(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewBillingInvoiceItemRepo(db)

	err := repo.InsertItems(context.Background(), 88, []billing.InvoiceItem{{
		InvoiceID: 99, Name: "x", Type: "normal", Quantity: 1, LineAmountCents: 1,
	}})
	if err == nil {
		t.Fatal("跨账单明细必须拒绝（否则会写进错误的账单）")
	}
}

// TestInsertItemsRejectsEmptyAndInvalidMeta 空明细与非法 meta 都必须拒绝。
func TestInsertItemsRejectsEmptyAndInvalidMeta(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewBillingInvoiceItemRepo(db)

	if err := repo.InsertItems(context.Background(), 88, nil); err == nil {
		t.Fatal("空明细必须拒绝")
	}
	err := repo.InsertItems(context.Background(), 88, []billing.InvoiceItem{{
		Name: "x", Type: "normal", Quantity: 1, LineAmountCents: 1, Meta: []byte(`{bad`),
	}})
	if err == nil {
		t.Fatal("非法 meta JSON 必须拒绝")
	}
}

// ── 下单幂等 ────────────────────────────────────────────────────────────

// TestCreateIdempotencyReplay 已完成记录的重放必须解出账单 ID。
//
// `FinanceOperationRepo.Begin` 是「先 INSERT，撞唯一键再回读」：
// 因此重放场景要先让 INSERT 报 1062，再让回读返回既有记录。
func TestCreateIdempotencyReplay(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewFinanceOperationRepo(db)
	svc, err := finance.NewOperationService(repo)
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	guard, err := NewBillingCreateIdempotency(svc)
	if err != nil {
		t.Fatalf("NewBillingCreateIdempotency: %v", err)
	}

	mock.ExpectExec("INSERT INTO finance_operations").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})
	mock.ExpectQuery("FROM finance_operations WHERE scope = ? AND actor_type = ? AND actor_id = ? AND request_key = ?").
		WithArgs(createInvoiceScope, "client", uint64(508), "create-key-00000001").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "scope", "actor_type", "actor_id", "request_key", "request_hash",
			"status", "result_json", "error_message", "trace_id", "created_at", "finished_at",
		}).AddRow(uint64(5), createInvoiceScope, "client", uint64(508), "create-key-00000001",
			"1c56db3b6be102647afbe20c974afc0c6d67cccc0dde17781b664e453be73b6a", "succeeded",
			[]byte(`{"invoice_id":88}`), nil, nil, testTime, testTime))

	token, replay, err := guard.Begin(context.Background(), "create-key-00000001",
		[]byte(`{"items":[]}`), 508)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if replay == nil || replay.InvoiceID != 88 {
		t.Fatalf("应重放账单 88，实际 token=%d replay=%+v", token, replay)
	}
	mustMet(t, mock)
}

// TestCreateIdempotencyConflictOnDifferentPayload 同键异内容必须 409（不得重放）。
func TestCreateIdempotencyConflictOnDifferentPayload(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewFinanceOperationRepo(db)
	svc, err := finance.NewOperationService(repo)
	if err != nil {
		t.Fatalf("NewOperationService: %v", err)
	}
	guard, _ := NewBillingCreateIdempotency(svc)

	mock.ExpectExec("INSERT INTO finance_operations").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})
	mock.ExpectQuery("FROM finance_operations WHERE scope = ? AND actor_type = ? AND actor_id = ? AND request_key = ?").
		WithArgs(createInvoiceScope, "client", uint64(508), "create-key-00000001").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "scope", "actor_type", "actor_id", "request_key", "request_hash",
			"status", "result_json", "error_message", "trace_id", "created_at", "finished_at",
		}).AddRow(uint64(5), createInvoiceScope, "client", uint64(508), "create-key-00000001",
			"a-different-hash", "succeeded", []byte(`{"invoice_id":1}`), nil, nil, testTime, testTime))

	_, _, berr := guard.Begin(context.Background(), "create-key-00000001",
		[]byte(`{"items":[]}`), 508)
	if berr == nil {
		t.Fatal("同键异内容必须报冲突")
	}
	var e *errs.Error
	if !errors.As(berr, &e) || e.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("应为 FIN_IDEMPOTENCY_CONFLICT，实际 %v", berr)
	}
	mustMet(t, mock)
}

// TestCreateIdempotencySucceedWritesResult 成功结果必须是可解析的 invoice_id JSON。
func TestCreateIdempotencySucceedWritesResult(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewFinanceOperationRepo(db)
	svc, _ := finance.NewOperationService(repo)
	guard, _ := NewBillingCreateIdempotency(svc)

	mock.ExpectExec("UPDATE finance_operations SET status = ?, result_json = ?, error_message = ?, finished_at = UTC_TIMESTAMP(3) WHERE id = ? AND status = 'processing'").
		WithArgs("succeeded", []byte(`{"invoice_id":88}`), nil, uint64(5)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := guard.Succeed(context.Background(), 5, 88); err != nil {
		t.Fatalf("Succeed: %v", err)
	}
	mustMet(t, mock)
}

// TestDecodeCreateReplayRejectsBadPayload 结果缺失/非法必须报错（不得退化成重新下单）。
func TestDecodeCreateReplayRejectsBadPayload(t *testing.T) {
	if _, err := decodeCreateReplay(nil); err == nil {
		t.Fatal("空结果必须报错")
	}
	if _, err := decodeCreateReplay([]byte(`{}`)); err == nil {
		t.Fatal("缺 invoice_id 必须报错")
	}
	if _, err := decodeCreateReplay([]byte(`not json`)); err == nil {
		t.Fatal("非法 JSON 必须报错")
	}
	if id, err := decodeCreateReplay([]byte(`{"invoice_id":7}`)); err != nil || id != 7 {
		t.Fatalf("合法结果应解出 7，实际 %d / %v", id, err)
	}
}

// ── 商品定价 ────────────────────────────────────────────────────────────

// TestParsePricingCents 定价 JSON 的三种异常都必须报错（不得跳过）。
func TestParsePricingCents(t *testing.T) {
	if _, err := parsePricingCents(json.RawMessage(`{"monthly":9900,"annually":99000}`)); err != nil {
		t.Fatalf("合法定价不应报错: %v", err)
	}
	if _, err := parsePricingCents(json.RawMessage(`{"weekly":100}`)); err == nil {
		t.Fatal("未知周期必须报错")
	}
	if _, err := parsePricingCents(json.RawMessage(`{"monthly":-1}`)); err == nil {
		t.Fatal("负价必须报错")
	}
	if _, err := parsePricingCents(json.RawMessage(`{"monthly":"9900"}`)); err == nil {
		t.Fatal("字符串价格必须报错（金额一律整数分）")
	}
	if m, err := parsePricingCents(nil); err != nil || len(m) != 0 {
		t.Fatalf("空定价应为空 map，实际 %v / %v", m, err)
	}
}

// TestSQLCatalogPricerOffSale 下架商品必须拒绝下单。
func TestSQLCatalogPricerOffSale(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewCatalogPricerRepo(db)

	mock.ExpectQuery("FROM catalog_products WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(501)).
		WillReturnRows(catalogProductRows().AddRow(
			uint64(501), "下架机", nil, nil, "vps", "default", nil, nil, nil, nil,
			[]byte(`{"monthly":5000}`), int64(0), nil, nil, int32(-1), int8(0), int32(0), int8(0), nil, nil))

	_, err := repo.Price(context.Background(), 501, "monthly", 1)
	if err == nil {
		t.Fatal("下架商品必须拒绝下单")
	}
	mustMet(t, mock)
}

// TestSQLCatalogPricerMissingCycle 周期未定价必须拒绝（不得回退到别的周期）。
func TestSQLCatalogPricerMissingCycle(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewCatalogPricerRepo(db)

	mock.ExpectQuery("FROM catalog_products WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(501)).
		WillReturnRows(catalogProductRows().AddRow(
			uint64(501), "云主机", nil, nil, "vps", "default", nil, nil, nil, nil,
			[]byte(`{"monthly":5000}`), int64(0), nil, nil, int32(-1), int8(1), int32(0), int8(0), nil, nil))

	_, err := repo.Price(context.Background(), 501, "annually", 1)
	if err == nil {
		t.Fatal("未定价周期必须拒绝")
	}
	mustMet(t, mock)
}

// TestSQLCatalogPricerSuccess 正常定价：返回单价与快照。
func TestSQLCatalogPricerSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewCatalogPricerRepo(db)

	mock.ExpectQuery("FROM catalog_products WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(501)).
		WillReturnRows(catalogProductRows().AddRow(
			uint64(501), "云主机", nil, nil, "vps", "default", nil, nil, nil, nil,
			[]byte(`{"monthly":5000}`), int64(0), nil, nil, int32(-1), int8(1), int32(0), int8(0), nil, nil))

	priced, err := repo.Price(context.Background(), 501, "monthly", 2)
	if err != nil {
		t.Fatalf("Price: %v", err)
	}
	if priced.UnitPriceCents != 5000 || priced.Name != "云主机" {
		t.Fatalf("定价映射错误: %+v", priced)
	}
	if len(priced.Snapshot) == 0 || !json.Valid(priced.Snapshot) {
		t.Fatalf("快照必须是合法非空 JSON，实际 %s", priced.Snapshot)
	}
	var snap map[string]any
	if jerr := json.Unmarshal(priced.Snapshot, &snap); jerr != nil {
		t.Fatalf("解析快照: %v", jerr)
	}
	if snap["billing_cycle"] != "monthly" {
		t.Fatalf("快照必须冻结计费周期，实际 %v", snap["billing_cycle"])
	}
	if snap["unit_price_cents"] != float64(5000) {
		t.Fatalf("快照必须冻结单价，实际 %v", snap["unit_price_cents"])
	}
	mustMet(t, mock)
}

// ── 优惠券 ──────────────────────────────────────────────────────────────

// TestSQLCouponResolveSuccess 可用券：字段映射到 billing.Coupon。
func TestSQLCouponResolveSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingCouponResolver(db)

	mock.ExpectQuery("FROM billing_user_coupons uc JOIN billing_coupons c ON c.id = uc.coupon_id").
		WithArgs(uint64(9), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"status", "reserved_until", "id", "name", "code", "discount_type",
			"discount_value_cents", "discount_percent_bp", "min_amount_cents",
			"max_discount_amount_cents", "first_order_only", "coupon_status",
			"deleted_at", "starts_at", "expires_at",
		}).AddRow(int8(1), nil, uint64(3), "满减券", "SAVE10", "fixed",
			int64(1000), nil, int64(0), nil, false, int8(1), nil, nil, nil))

	res, err := repo.Resolve(context.Background(), 9, 508)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Coupon.DiscountValueCents != 1000 || res.Code != "SAVE10" {
		t.Fatalf("券映射错误: %+v", res)
	}
	if len(res.Snapshot) == 0 || !json.Valid(res.Snapshot) {
		t.Fatal("券使用快照必须是合法 JSON")
	}
	mustMet(t, mock)
}

// TestSQLCouponResolveUsedIsRejected 已使用/已回收的券必须拒绝。
func TestSQLCouponResolveUsedIsRejected(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingCouponResolver(db)

	mock.ExpectQuery("FROM billing_user_coupons uc").
		WithArgs(uint64(9), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"status", "reserved_until", "id", "name", "code", "discount_type",
			"discount_value_cents", "discount_percent_bp", "min_amount_cents",
			"max_discount_amount_cents", "first_order_only", "coupon_status",
			"deleted_at", "starts_at", "expires_at",
		}).AddRow(int8(2), nil, uint64(3), "已用券", "USED", "fixed",
			int64(1000), nil, int64(0), nil, false, int8(1), nil, nil, nil))

	if _, err := repo.Resolve(context.Background(), 9, 508); err == nil {
		t.Fatal("已使用的券必须拒绝")
	}
	mustMet(t, mock)
}

// TestSQLCouponResolveReservedIsRejected 被其他订单占用的券必须拒绝。
func TestSQLCouponResolveReservedIsRejected(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingCouponResolver(db)
	repo.now = func() time.Time { return testTime }

	future := testTime.Add(time.Hour)
	mock.ExpectQuery("FROM billing_user_coupons uc").
		WithArgs(uint64(9), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"status", "reserved_until", "id", "name", "code", "discount_type",
			"discount_value_cents", "discount_percent_bp", "min_amount_cents",
			"max_discount_amount_cents", "first_order_only", "coupon_status",
			"deleted_at", "starts_at", "expires_at",
		}).AddRow(int8(1), future, uint64(3), "占用券", "RES", "fixed",
			int64(1000), nil, int64(0), nil, false, int8(1), nil, nil, nil))

	if _, err := repo.Resolve(context.Background(), 9, 508); err == nil {
		t.Fatal("被占用的券必须拒绝")
	}
	mustMet(t, mock)
}

// TestSQLCouponResolveExpiredIsRejected 过期券必须拒绝。
func TestSQLCouponResolveExpiredIsRejected(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingCouponResolver(db)
	repo.now = func() time.Time { return testTime }

	past := testTime.Add(-time.Hour)
	mock.ExpectQuery("FROM billing_user_coupons uc").
		WithArgs(uint64(9), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"status", "reserved_until", "id", "name", "code", "discount_type",
			"discount_value_cents", "discount_percent_bp", "min_amount_cents",
			"max_discount_amount_cents", "first_order_only", "coupon_status",
			"deleted_at", "starts_at", "expires_at",
		}).AddRow(int8(1), nil, uint64(3), "过期券", "EXP", "fixed",
			int64(1000), nil, int64(0), nil, false, int8(1), nil, nil, past))

	if _, err := repo.Resolve(context.Background(), 9, 508); err == nil {
		t.Fatal("过期券必须拒绝")
	}
	mustMet(t, mock)
}

// TestSQLCouponResolveNotFound 不属于该用户的券与不存在同一响应。
func TestSQLCouponResolveNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingCouponResolver(db)

	mock.ExpectQuery("FROM billing_user_coupons uc").
		WithArgs(uint64(9), uint64(508)).
		WillReturnError(sql.ErrNoRows)

	if _, err := repo.Resolve(context.Background(), 9, 508); err == nil {
		t.Fatal("不存在的券必须拒绝")
	}
	mustMet(t, mock)
}

// TestSQLIsFirstOrder 首单判定：0 已付订单 = 首单。
func TestSQLIsFirstOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingCouponResolver(db)

	mock.ExpectQuery("SELECT COUNT(*) FROM billing_orders WHERE user_id = ? AND status = 'paid'").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(int64(0)))
	first, err := repo.IsFirstOrder(context.Background(), 508)
	if err != nil || !first {
		t.Fatalf("应判为首单，实际 %v / %v", first, err)
	}

	mock.ExpectQuery("SELECT COUNT(*) FROM billing_orders WHERE user_id = ? AND status = 'paid'").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(int64(3)))
	first, err = repo.IsFirstOrder(context.Background(), 508)
	if err != nil || first {
		t.Fatalf("有 3 笔已付订单不应是首单，实际 %v / %v", first, err)
	}
	mustMet(t, mock)
}

// ── 小工具 ──────────────────────────────────────────────────────────────

// catalogProductRows 返回 `GetProductByID` 的列名（顺序与 scan 一致）。
func catalogProductRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "name", "product_group_id", "service_type_code", "product_type",
		"console_template", "purchase_template_key", "active_release_id",
		"custom_display_name", "remark", "pricing", "setup_fee_cents",
		"config_options", "purchase_requires", "stock", "status", "sort_order",
		"auto_setup", "created_at", "updated_at",
	})
}
