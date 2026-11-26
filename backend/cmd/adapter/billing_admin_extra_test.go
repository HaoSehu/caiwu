package adapter

// 管理端计费补全仓储的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 本文件的适配器有**动态拼接**的 WHERE / ORDER BY / IN 列表，以及多处
// 「列集与扫描目标一一对应」的手工映射。字符串断言发现不了三类静默错乱：
//
//  1. **列序漂移**：`adminInvoiceColumns` 加了列而 `scan` 没跟着加 →
//     `payable_cents` 被读进 `paid_cents`，金额全错但查询"成功"；
//  2. **参数顺序漂移**：`insertRedLetter` 的 21 个参数错位 →
//     红字金额写进 `discount_cents`，金额恒等式当场破坏；
//  3. **筛选丢条件**：WHERE 片段拼接漏了一个分支 → 「按状态筛」退化成全表。
//
// 用 sqlmock 的 `WithArgs` + `NewRows` 把「语句形状 + 参数顺序 + 扫描目标」
// 三者一起钉死。
//
// # 覆盖的重点
//
//   - 排序字段白名单（注入面）
//   - LIKE 转义（`%`/`_` 不得成为通配符）
//   - CAS 0 行必须原样返回（不能当成成功）
//   - 冲正的 21 个参数顺序（金额列必须全为负）
//   - 红字冲突必须返回 `billing.ErrRedLetterExists`（服务层据此转 409）

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/billing"
)

// newAdminExtraOrderRepo 构造订单侧适配器（测试用惰性连接池）。
func newAdminExtraOrderRepo(t *testing.T, db *sql.DB) *BillingAdminExtraRepo {
	t.Helper()
	r, err := NewBillingAdminExtraRepo(db, NewBillingTxRunnerMust(t, db))
	if err != nil {
		t.Fatalf("NewBillingAdminExtraRepo: %v", err)
	}
	return r
}

// newAdminExtraInvoiceRepo 构造账单侧适配器。
func newAdminExtraInvoiceRepo(t *testing.T, db *sql.DB) *BillingAdminInvoiceExtraRepo {
	t.Helper()
	r, err := NewBillingAdminInvoiceExtraRepo(db, NewBillingTxRunnerMust(t, db))
	if err != nil {
		t.Fatalf("NewBillingAdminInvoiceExtraRepo: %v", err)
	}
	return r
}

// NewBillingTxRunnerMust 构造事务执行器并在失败时终止测试。
func NewBillingTxRunnerMust(t *testing.T, db *sql.DB) *BillingTxRunner {
	t.Helper()
	r, err := NewBillingTxRunner(db)
	if err != nil {
		t.Fatalf("NewBillingTxRunner: %v", err)
	}
	return r
}

// adminOrderRowValues 返回一行订单的列值（顺序与 adminOrderColumns 一致）。
func adminOrderRowValues() []driver.Value {
	return []driver.Value{
		uint64(3), "OD-3", uint64(508), int64(11), "new", "paid", "CNY",
		int64(10000), int64(0), int64(0),
		int64(10000), int64(0), "monthly", int64(1),
		[]byte(`{"name":"x"}`),
		nil, testTime, nil, nil, testTime,
		"运营补录",
	}
}

// adminOrderRowColumns 返回 adminOrderColumns 的列名（供 sqlmock 建结果集）。
func adminOrderRowColumns() []string {
	return []string{
		"id", "order_no", "user_id", "product_id", "type", "status", "currency",
		"amount_cents", "discount_cents", "member_discount_cents",
		"paid_cents", "refund_cents", "billing_cycle", "quantity",
		"product_snapshot",
		"service_id", "paid_at", "refunded_at", "cancelled_at", "created_at",
		"remark",
	}
}

// adminInvoiceRowColumns 返回 adminInvoiceColumns 的列名。
func adminInvoiceRowColumns() []string {
	return []string{
		"id", "invoice_no", "user_id", "order_id", "origin_invoice_id", "product_id",
		"type", "status", "currency", "billing_cycle", "quantity",
		"amount_cents", "discount_cents", "member_discount_cents",
		"payable_cents", "paid_cents", "refund_cents",
		"due_at", "paid_at", "cancelled_at",
		"fulfillment_pending", "requires_refund", "requires_refund_state",
		"created_at", "updated_at",
		"service_id", "requires_refund_note",
	}
}

// adminInvoiceRowValues 返回一行账单的列值。
func adminInvoiceRowValues() []driver.Value {
	return []driver.Value{
		uint64(11), "IV-11", uint64(508), int64(3), nil, int64(11),
		"new", "paid", "CNY", "monthly", int64(1),
		int64(10000), int64(0), int64(0),
		int64(10000), int64(10000), int64(0),
		nil, testTime, nil,
		int8(0), int8(0), "none",
		testTime, testTime,
		int64(42), "上游开通失败",
	}
}

// ── 构造器 ─────────────────────────────────────────────────────────────

// TestAdminExtraRepoRejectNil 两个适配器都必须拒绝 nil DB / nil TxRunner。
func TestAdminExtraRepoRejectNil(t *testing.T) {
	db := lazyDB(t)
	tx, err := NewBillingTxRunner(db)
	if err != nil {
		t.Fatalf("NewBillingTxRunner: %v", err)
	}
	if _, err := NewBillingAdminExtraRepo(nil, tx); err == nil {
		t.Fatal("nil DB 应拒绝构造订单侧适配器")
	}
	if _, err := NewBillingAdminExtraRepo(db, nil); err == nil {
		t.Fatal("nil TxRunner 应拒绝构造订单侧适配器")
	}
	if _, err := NewBillingAdminInvoiceExtraRepo(nil, tx); err == nil {
		t.Fatal("nil DB 应拒绝构造账单侧适配器")
	}
	if _, err := NewBillingAdminInvoiceExtraRepo(db, nil); err == nil {
		t.Fatal("nil TxRunner 应拒绝构造账单侧适配器（冲正必须与行锁同事务）")
	}
	if _, err := NewIdentityUserBriefRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造会员摘要适配器")
	}
}

// ── 订单查询 ───────────────────────────────────────────────────────────

// TestSQLAdminGetOrderScanOrder 详情查询的列序与扫描目标必须一致。
func TestSQLAdminGetOrderScanOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraOrderRepo(t, db)

	mock.ExpectQuery("SELECT o.id, o.order_no, o.user_id, o.product_id, o.type, o.status, o.currency").
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows(adminOrderRowColumns()).AddRow(adminOrderRowValues()...))

	rec, err := repo.GetAdmin(context.Background(), 3)
	if err != nil {
		t.Fatalf("GetAdmin: %v", err)
	}
	if rec.ID != 3 || rec.OrderNo != "OD-3" || rec.UserID != 508 {
		t.Fatalf("主键区映射错误: %+v", rec.Order)
	}
	// 三个金额列相邻且同为 int64：错位只会算错钱。
	if rec.AmountCents != 10000 || rec.PaidCents != 10000 || rec.RefundCents != 0 {
		t.Fatalf("金额列映射错误: %+v", rec.Order)
	}
	if rec.ProductID == nil || *rec.ProductID != 11 {
		t.Fatalf("product_id 映射错误: %+v", rec.ProductID)
	}
	if rec.ServiceID != nil {
		t.Fatalf("NULL service_id 应为 nil，实际 %v", *rec.ServiceID)
	}
	// remark 是管理端专属列，不能丢。
	if rec.Remark != "运营补录" {
		t.Fatalf("remark 应透传，实际 %q", rec.Remark)
	}
	mustMet(t, mock)
}

// TestSQLAdminGetOrderNotFound 无行必须返回哨兵错误（服务层据此转 404）。
func TestSQLAdminGetOrderNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraOrderRepo(t, db)

	mock.ExpectQuery("SELECT o.id, o.order_no").
		WithArgs(uint64(99)).
		WillReturnRows(sqlmock.NewRows(adminOrderRowColumns()))

	_, err := repo.GetAdmin(context.Background(), 99)
	if !errors.Is(err, billing.ErrOrderNotFound) {
		t.Fatalf("应返回 ErrOrderNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminListOrdersNoFilter 无筛选时不得出现 WHERE。
func TestSQLAdminListOrdersNoFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraOrderRepo(t, db)

	// 片段匹配器是「包含」语义：这里断言 WHERE 缺席，用正则不行，
	// 改为断言完整前缀并在结果里确认没有 WHERE。
	mock.ExpectQuery("SELECT o.id, o.order_no, o.user_id, o.product_id, o.type, o.status, o.currency, o.amount_cents, o.discount_cents, o.member_discount_cents, o.paid_cents, o.refund_cents, o.billing_cycle, o.quantity, o.product_snapshot, o.service_id, o.paid_at, o.refunded_at, o.cancelled_at, o.created_at, o.remark FROM billing_orders o ORDER BY o.id DESC LIMIT ? OFFSET ?").
		WithArgs(int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(adminOrderRowColumns()).AddRow(adminOrderRowValues()...))

	list, err := repo.ListAdmin(context.Background(), &billing.AdminOrderFilter{
		SortBy: billing.AdminSortByID, SortDesc: true,
	}, 20, 0)
	if err != nil {
		t.Fatalf("ListAdmin: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("条数 = %d，期望 1", len(list))
	}
	mustMet(t, mock)
}

// TestSQLAdminListOrdersFilterArgs 筛选条件的**参数顺序**必须与占位符一致。
//
// 若 `status` 与 `type` 互换，SQL 仍然合法、参数个数仍然正确，
// 但「按已付筛」会悄悄变成「按 new 筛」——计数断言抓不到。
func TestSQLAdminListOrdersFilterArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraOrderRepo(t, db)

	status := billing.OrderPaid
	typ := "new"
	uid := uint64(508)

	mock.ExpectQuery("WHERE o.status = ? AND o.type = ? AND o.user_id = ?").
		WithArgs("paid", "new", uint64(508), int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(adminOrderRowColumns()))

	_, err := repo.ListAdmin(context.Background(), &billing.AdminOrderFilter{
		Status: &status, Type: &typ, UserID: &uid,
		SortBy: billing.AdminSortByID,
	}, 20, 0)
	if err != nil {
		t.Fatalf("ListAdmin: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminListOrdersLikeEscaped `q` 必须走 LIKE + ESCAPE，且元字符被转义。
func TestSQLAdminListOrdersLikeEscaped(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraOrderRepo(t, db)

	// `a_b%c` 里的 `_` 与 `%` 必须变成 `!_` 与 `!%`，否则会匹配任意字符/全表。
	mock.ExpectQuery("o.order_no LIKE ? ESCAPE '!' OR o.user_id IN (SELECT id FROM identity_users WHERE account LIKE ? ESCAPE '!')").
		WithArgs("%a!_b!%c%", "%a!_b!%c%", int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(adminOrderRowColumns()))

	_, err := repo.ListAdmin(context.Background(), &billing.AdminOrderFilter{
		Query:  "a_b%c",
		SortBy: billing.AdminSortByID,
	}, 20, 0)
	if err != nil {
		t.Fatalf("ListAdmin: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminCountOrders 计数与列表必须共用同一份筛选。
func TestSQLAdminCountOrders(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraOrderRepo(t, db)

	status := billing.OrderPaid
	mock.ExpectQuery("SELECT COUNT(*) FROM billing_orders o WHERE o.status = ?").
		WithArgs("paid").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(7)))

	total, err := repo.CountAdmin(context.Background(), &billing.AdminOrderFilter{Status: &status})
	if err != nil {
		t.Fatalf("CountAdmin: %v", err)
	}
	if total != 7 {
		t.Fatalf("total = %d，期望 7", total)
	}
	mustMet(t, mock)
}

// TestSQLAdminListOrdersRejectsBadSort 未知排序字段必须报错（绝不进 SQL）。
func TestSQLAdminListOrdersRejectsBadSort(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraOrderRepo(t, db)

	_, err := repo.ListAdmin(context.Background(), &billing.AdminOrderFilter{
		SortBy: "password",
	}, 20, 0)
	if err == nil {
		t.Fatal("未知排序字段必须报错")
	}
	if !strings.Contains(err.Error(), "不支持的排序字段") {
		t.Fatalf("错误应说明排序字段不受支持，实际 %v", err)
	}
	// 一条 SQL 都不应发出。
	mustMet(t, mock)
}

// TestSQLAdminListOrdersRejectsBadPaging 非法分页参数必须在发 SQL 前拒绝。
func TestSQLAdminListOrdersRejectsBadPaging(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraOrderRepo(t, db)

	if _, err := repo.ListAdmin(context.Background(), &billing.AdminOrderFilter{SortBy: billing.AdminSortByID}, 0, 0); err == nil {
		t.Fatal("limit=0 必须报错")
	}
	if _, err := repo.ListAdmin(context.Background(), &billing.AdminOrderFilter{SortBy: billing.AdminSortByID}, 20, -1); err == nil {
		t.Fatal("offset<0 必须报错")
	}
	mustMet(t, mock)
}

// TestSQLAdminListOrdersPropagatesDBError 数据库错误必须上抛（不得返回空列表）。
func TestSQLAdminListOrdersPropagatesDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraOrderRepo(t, db)

	boom := errors.New("connection reset")
	mock.ExpectQuery("SELECT o.id, o.order_no").
		WithArgs(int32(20), int32(0)).
		WillReturnError(boom)

	_, err := repo.ListAdmin(context.Background(), &billing.AdminOrderFilter{SortBy: billing.AdminSortByID}, 20, 0)
	if err == nil {
		t.Fatal("数据库错误必须上抛")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("应包装原始错误，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── 账单查询 ───────────────────────────────────────────────────────────

// TestSQLAdminGetInvoiceScanOrder 账单详情多出的两列必须映射到正确字段。
func TestSQLAdminGetInvoiceScanOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectQuery("SELECT i.id, i.invoice_no, i.user_id").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows(adminInvoiceRowColumns()).AddRow(adminInvoiceRowValues()...))

	rec, err := repo.GetAdmin(context.Background(), 11)
	if err != nil {
		t.Fatalf("GetAdmin: %v", err)
	}
	if rec.ID != 11 || rec.InvoiceNo != "IV-11" || rec.UserID != 508 {
		t.Fatalf("主键区映射错误: %+v", rec.Invoice)
	}
	if rec.PayableCents != 10000 || rec.PaidCents != 10000 || rec.RefundCents != 0 {
		t.Fatalf("资金列映射错误: %+v", rec.Invoice)
	}
	// 管理端专属两列。
	if rec.ServiceID == nil || *rec.ServiceID != 42 {
		t.Fatalf("service_id 映射错误: %+v", rec.ServiceID)
	}
	if rec.RequiresRefundReason != "上游开通失败" {
		t.Fatalf("requires_refund_note 映射错误: %q", rec.RequiresRefundReason)
	}
	mustMet(t, mock)
}

// TestSQLAdminGetInvoiceNotFound 无行必须返回 ErrInvoiceNotFound。
func TestSQLAdminGetInvoiceNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectQuery("SELECT i.id, i.invoice_no").
		WithArgs(uint64(99)).
		WillReturnRows(sqlmock.NewRows(adminInvoiceRowColumns()))

	_, err := repo.GetAdmin(context.Background(), 99)
	if !errors.Is(err, billing.ErrInvoiceNotFound) {
		t.Fatalf("应返回 ErrInvoiceNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminListInvoicesRequiresRefundStateArg requires_refund_state 必须按状态机筛。
func TestSQLAdminListInvoicesRequiresRefundStateArg(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	st := billing.RefundStateFlagged
	mock.ExpectQuery("WHERE i.requires_refund_state = ?").
		WithArgs("flagged", int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(adminInvoiceRowColumns()))

	_, err := repo.ListAdmin(context.Background(), &billing.AdminInvoiceFilter{
		RequiresRefundState: &st, SortBy: billing.AdminSortByID,
	}, 20, 0)
	if err != nil {
		t.Fatalf("ListAdmin: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminListInvoicesSortCreatedAt 排序键必须带表别名且方向正确。
func TestSQLAdminListInvoicesSortCreatedAt(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectQuery("ORDER BY i.created_at ASC LIMIT ? OFFSET ?").
		WithArgs(int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(adminInvoiceRowColumns()))

	_, err := repo.ListAdmin(context.Background(), &billing.AdminInvoiceFilter{
		SortBy: billing.AdminSortByCreatedAt, SortDesc: false,
	}, 20, 0)
	if err != nil {
		t.Fatalf("ListAdmin: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminListInvoiceRefunds 退款单读取必须带 invoice_id 且按主键倒序。
func TestSQLAdminListInvoiceRefunds(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectQuery("SELECT id, invoice_id, amount_cents, status, reason, created_at FROM finance_refunds WHERE invoice_id = ? ORDER BY id DESC").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "invoice_id", "amount_cents", "status", "reason", "created_at",
		}).AddRow(uint64(7001), int64(11), int64(3000), "completed", "部分退款", testTime))

	list, err := repo.ListRefunds(context.Background(), 11)
	if err != nil {
		t.Fatalf("ListRefunds: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("条数 = %d，期望 1", len(list))
	}
	if list[0].ID != 7001 || list[0].InvoiceID != 11 || list[0].AmountCents != 3000 {
		t.Fatalf("退款单映射错误: %+v", list[0])
	}
	mustMet(t, mock)
}

// TestSQLAdminListRefundsEmpty 无退款时必须返回空切片（不是 nil）。
func TestSQLAdminListRefundsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectQuery("FROM finance_refunds WHERE invoice_id = ?").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "invoice_id", "amount_cents", "status", "reason", "created_at",
		}))

	list, err := repo.ListRefunds(context.Background(), 11)
	if err != nil {
		t.Fatalf("ListRefunds: %v", err)
	}
	if list == nil {
		t.Fatal("无退款时应返回空切片而不是 nil")
	}
	if len(list) != 0 {
		t.Fatalf("条数 = %d，期望 0", len(list))
	}
	mustMet(t, mock)
}

// TestSQLAdminListItems 断言明细查询的 SQL 文本、参数与扫描目标。
//
// 排序必须是 `id ASC`（录入顺序）：按金额排会把下单构成的展示结构打乱。
func TestSQLAdminListItems(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	rows := sqlmock.NewRows([]string{
		"id", "item_name", "item_type", "quantity",
		"unit_price_cents", "discount_amount_cents", "line_amount_cents",
	}).
		AddRow(uint64(1), "云服务器 2核4G", "normal", uint64(1), int64(12000), int64(0), int64(12000)).
		AddRow(uint64(2), "带宽升级", "config", uint64(2), int64(1500), int64(500), int64(2500))
	mock.ExpectQuery("FROM billing_invoice_items WHERE invoice_id = ? ORDER BY id ASC").
		WithArgs(uint64(11)).WillReturnRows(rows)

	list, err := repo.ListItems(context.Background(), 11)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("条数 = %d，期望 2", len(list))
	}
	if list[0].ItemName != "云服务器 2核4G" || list[0].UnitPriceCents != 12000 {
		t.Errorf("首行 = %+v，字段未正确扫描", list[0])
	}
	if list[1].Quantity != 2 || list[1].LineAmountCents != 2500 {
		t.Errorf("次行 = %+v，quantity/金额未正确扫描", list[1])
	}
	mustMet(t, mock)
}

// TestSQLAdminListItemsEmpty 无明细时必须返回空切片（不是 nil）。
//
// 详情页直接 v-for 渲染，null 会让模板分支抛错。
func TestSQLAdminListItemsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectQuery("FROM billing_invoice_items WHERE invoice_id = ?").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "item_name", "item_type", "quantity",
			"unit_price_cents", "discount_amount_cents", "line_amount_cents",
		}))

	list, err := repo.ListItems(context.Background(), 11)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if list == nil {
		t.Fatal("无明细时应返回空切片而不是 nil")
	}
	mustMet(t, mock)
}

// TestSQLAdminListPayments 断言支付记录查询的 SQL、参数与可空列扫描。
//
// paid_at 可空：未支付的账单没有支付时间，扫描必须落成 nil 而不是零值时间
// （零值时间会序列化成 0001-01-01，前端会当成一个真实时刻展示）。
func TestSQLAdminListPayments(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	rows := sqlmock.NewRows([]string{
		"id", "payment_no", "gateway_key", "plugin_key", "plugin_name",
		"payment_type", "option_name", "amount_cents", "status",
		"gateway_trade_no", "paid_at", "created_at",
	}).AddRow(uint64(7), "P20261125001", "alipay", "alipay_plugin", "支付宝",
		"balance", "余额支付", int64(12000), "succeeded",
		"2026112522001", nil, time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC))
	mock.ExpectQuery("FROM billing_payments WHERE invoice_id = ? ORDER BY id ASC").
		WithArgs(uint64(11)).WillReturnRows(rows)

	list, err := repo.ListPayments(context.Background(), 11)
	if err != nil {
		t.Fatalf("ListPayments: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("条数 = %d，期望 1", len(list))
	}
	got := list[0]
	if got.PaymentNo != "P20261125001" || got.AmountCents != 12000 || got.Status != "succeeded" {
		t.Errorf("字段未正确扫描: %+v", got)
	}
	if got.PaidAt != nil {
		t.Errorf("paid_at 为 NULL 时应是 nil，实际 %v", *got.PaidAt)
	}
	if got.PluginKey != "alipay_plugin" {
		t.Errorf("plugin_key = %q", got.PluginKey)
	}
	mustMet(t, mock)
}

// TestSQLAdminListPaymentsRejectsZeroID 零 ID 直接拒绝，不打库。
func TestSQLAdminListPaymentsRejectsZeroID(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	if _, err := repo.ListPayments(context.Background(), 0); err == nil {
		t.Fatal("零 ID 必须报错")
	}
	if _, err := repo.ListItems(context.Background(), 0); err == nil {
		t.Fatal("零 ID 必须报错")
	}
}

// TestSQLAdminProvisionStatuses 每个服务只取最近一条尝试，且未知状态不猜成功。
func TestSQLAdminProvisionStatuses(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectQuery("SELECT service_id, attempt_status FROM provisioning_service_provision_attempts WHERE service_id IN (?,?) ORDER BY service_id ASC, attempted_at DESC, id DESC").
		WithArgs(uint64(42), uint64(43)).
		WillReturnRows(sqlmock.NewRows([]string{"service_id", "attempt_status"}).
			// 服务 42 有两条：最近一条 failed，第二条 success。
			AddRow(int64(42), "failed").
			AddRow(int64(42), "success").
			// 服务 43 是 recorded（只登记动作，无上游结果）。
			AddRow(int64(43), "recorded"))

	got, err := repo.ProvisionStatuses(context.Background(), []uint64{42, 43})
	if err != nil {
		t.Fatalf("ProvisionStatuses: %v", err)
	}
	if got[42] != billing.ProvisionStatusFailed {
		t.Fatalf("服务 42 应取最近一次（failed），实际 %q", got[42])
	}
	if got[43] != billing.ProvisionStatusPending {
		t.Fatalf("recorded 应映射为 pending，实际 %q", got[43])
	}
	mustMet(t, mock)
}

// TestSQLAdminProvisionStatusesEmptyList 空服务列表不得发 SQL。
func TestSQLAdminProvisionStatusesEmptyList(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	got, err := repo.ProvisionStatuses(context.Background(), nil)
	if err != nil {
		t.Fatalf("ProvisionStatuses: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("空输入应返回空 map，实际 %v", got)
	}
	mustMet(t, mock)
}

// TestProvisionStatusFromAttempt 状态映射（未知值不得猜成 succeeded）。
func TestProvisionStatusFromAttempt(t *testing.T) {
	cases := map[string]billing.AdminProvisionStatus{
		"success":  billing.ProvisionStatusSucceeded,
		"failed":   billing.ProvisionStatusFailed,
		"recorded": billing.ProvisionStatusPending,
		"weird":    billing.ProvisionStatusPending,
		"":         billing.ProvisionStatusPending,
	}
	for in, want := range cases {
		if got := provisionStatusFromAttempt(in); got != want {
			t.Fatalf("attempt_status=%q: got %q，期望 %q", in, got, want)
		}
	}
}

// ── 红字冲正 ───────────────────────────────────────────────────────────

// TestSQLAdminInsertManualReversalArgs 21 个参数必须按列顺序绑定。
//
// **金额列（amount / discount / member_discount / payable / paid）必须全为负**
// ——这是 `ck_invoice_amounts` 唯一允许负值的场景，错位会直接破坏恒等式。
func TestSQLAdminInsertManualReversalArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, invoice_no, user_id, service_id, product_id, status, type, currency, amount_cents, paid_cents, billing_cycle FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "invoice_no", "user_id", "service_id", "product_id",
			"status", "type", "currency", "amount_cents", "paid_cents", "billing_cycle",
		}).AddRow(uint64(11), "IV-11", uint64(508), int64(42), int64(11),
			"paid", "new", "CNY", int64(10000), int64(10000), "monthly"))
	mock.ExpectQuery("SELECT id, invoice_no FROM billing_invoices WHERE origin_invoice_id = ? AND type = 'refund' LIMIT 1").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "invoice_no"}))
	mock.ExpectExec("INSERT INTO billing_invoices ( invoice_no, user_id, origin_invoice_id, service_id, product_id, type, status, currency, billing_cycle, amount_cents, discount_cents, member_discount_cents, payable_cents, paid_cents, config_snapshot, paid_at, remark, requires_refund, requires_refund_state, created_at, updated_at ) VALUES").
		WithArgs(
			"IV-REV-1",       // invoice_no
			uint64(508),      // user_id（取自原单）
			uint64(11),       // origin_invoice_id
			uint64(42),       // service_id（继承原单）
			uint64(11),       // product_id（继承原单）
			"refund",         // type
			"paid",           // status
			"CNY",            // currency
			"monthly",        // billing_cycle
			int64(-10000),    // amount_cents（负数）
			int64(0),         // discount_cents
			int64(0),         // member_discount_cents
			int64(-10000),    // payable_cents（负数）
			int64(-10000),    // paid_cents（负数）
			sqlmock.AnyArg(), // config_snapshot（JSON）
			testTime,         // paid_at
			"记错金额",           // remark
			uint8(0),         // requires_refund
			"none",           // requires_refund_state
			testTime,         // created_at
			testTime,         // updated_at
		).
		WillReturnResult(sqlmock.NewResult(9001, 1))
	mock.ExpectCommit()

	origID := uint64(11)
	now := testTime
	rev, err := repo.InsertManualReversal(context.Background(), &billing.Invoice{
		InvoiceNo:           "IV-REV-1",
		OriginInvoiceID:     &origID,
		Type:                "refund",
		Status:              billing.InvoicePaid,
		Currency:            "CNY",
		Quantity:            1,
		AmountCents:         -10000,
		PayableCents:        -10000,
		PaidCents:           -10000,
		RequiresRefundState: billing.RefundStateNone,
		PaidAt:              &now,
		CreatedAt:           now,
		UpdatedAt:           now,
	}, &billing.ManualReversalMeta{
		Reason: "记错金额", ReviewerID: 12, OperatorID: 9,
	})
	if err != nil {
		t.Fatalf("InsertManualReversal: %v", err)
	}
	if rev.ID != 9001 {
		t.Fatalf("红字账单 ID = %d，期望 9001", rev.ID)
	}
	if rev.UserID != 508 {
		t.Fatalf("user_id 应取自原单（508），实际 %d", rev.UserID)
	}
	mustMet(t, mock)
}

// TestSQLAdminManualReversalAlreadyExists 已有红字必须返回哨兵错误并回滚。
func TestSQLAdminManualReversalAlreadyExists(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "invoice_no", "user_id", "service_id", "product_id",
			"status", "type", "currency", "amount_cents", "paid_cents", "billing_cycle",
		}).AddRow(uint64(11), "IV-11", uint64(508), nil, int64(11),
			"paid", "new", "CNY", int64(10000), int64(10000), "monthly"))
	mock.ExpectQuery("FROM billing_invoices WHERE origin_invoice_id = ? AND type = 'refund'").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "invoice_no"}).
			AddRow(uint64(9000), "IV-REV-0"))
	mock.ExpectRollback()

	origID := uint64(11)
	now := testTime
	_, err := repo.InsertManualReversal(context.Background(), &billing.Invoice{
		InvoiceNo:       "IV-REV-1",
		OriginInvoiceID: &origID,
		Type:            "refund",
		Status:          billing.InvoicePaid,
		Currency:        "CNY",
		AmountCents:     -10000,
		PayableCents:    -10000,
		PaidCents:       -10000,
		PaidAt:          &now,
		CreatedAt:       now,
		UpdatedAt:       now,
	}, &billing.ManualReversalMeta{Reason: "记错金额", ReviewerID: 12, OperatorID: 9})
	if !errors.Is(err, billing.ErrRedLetterExists) {
		t.Fatalf("应返回 ErrRedLetterExists，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminManualReversalLockedStatusChanged 锁内复核发现状态已变必须拒绝并回滚。
func TestSQLAdminManualReversalLockedStatusChanged(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "invoice_no", "user_id", "service_id", "product_id",
			"status", "type", "currency", "amount_cents", "paid_cents", "billing_cycle",
		}).AddRow(uint64(11), "IV-11", uint64(508), nil, int64(11),
			// 预读时是 paid，锁内发现已 refunded（被别人退款了）。
			"refunded", "new", "CNY", int64(10000), int64(10000), "monthly"))
	mock.ExpectRollback()

	origID := uint64(11)
	now := testTime
	_, err := repo.InsertManualReversal(context.Background(), &billing.Invoice{
		InvoiceNo:       "IV-REV-1",
		OriginInvoiceID: &origID,
		Type:            "refund",
		Status:          billing.InvoicePaid,
		Currency:        "CNY",
		AmountCents:     -10000,
		PayableCents:    -10000,
		PaidCents:       -10000,
		PaidAt:          &now,
		CreatedAt:       now,
		UpdatedAt:       now,
	}, &billing.ManualReversalMeta{Reason: "记错金额", ReviewerID: 12, OperatorID: 9})
	if !errors.Is(err, billing.ErrInvoiceNotReversible) {
		t.Fatalf("应返回 ErrInvoiceNotReversible，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminManualReversalRejectsPositiveAmount 正数金额必须在发 SQL 前拒绝。
func TestSQLAdminManualReversalRejectsPositiveAmount(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	origID := uint64(11)
	_, err := repo.InsertManualReversal(context.Background(), &billing.Invoice{
		InvoiceNo:       "IV-REV-1",
		OriginInvoiceID: &origID,
		Type:            "refund",
		AmountCents:     10000, // 正数：红字必须为负
		PayableCents:    10000,
	}, &billing.ManualReversalMeta{Reason: "x", ReviewerID: 12, OperatorID: 9})
	if err == nil {
		t.Fatal("正数金额的红字必须被拒绝")
	}
	mustMet(t, mock)
}

// TestSQLAdminManualReversalRequiresOrigin 缺原单必须在发 SQL 前拒绝。
func TestSQLAdminManualReversalRequiresOrigin(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	_, err := repo.InsertManualReversal(context.Background(), &billing.Invoice{
		InvoiceNo:    "IV-REV-1",
		Type:         "refund",
		AmountCents:  -10000,
		PayableCents: -10000,
	}, &billing.ManualReversalMeta{Reason: "x"})
	if err == nil {
		t.Fatal("缺 origin_invoice_id 必须被拒绝（ck_origin_invoice）")
	}
	mustMet(t, mock)
}

// ── 标记清除 ───────────────────────────────────────────────────────────

// TestSQLAdminClearRefundRequirement 事务内「行锁重读 → CAS」，参数顺序：note、id、前置状态列表。
func TestSQLAdminClearRefundRequirement(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT requires_refund_state FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"requires_refund_state"}).AddRow("flagged"))
	mock.ExpectExec("UPDATE billing_invoices SET requires_refund_state = 'cleared', requires_refund_note = COALESCE(NULLIF(?, ''), requires_refund_note), requires_refund_cleared_at = UTC_TIMESTAMP(3), updated_at = UTC_TIMESTAMP(3) WHERE id = ? AND requires_refund_state IN (?,?)").
		WithArgs("written_off: 审批单 AP-1（operator 9）", uint64(11), "flagged", "in_progress").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	n, err := repo.ClearRefundRequirement(context.Background(), 11,
		[]billing.RequiresRefundState{billing.RefundStateFlagged, billing.RefundStateInProgress},
		"written_off: 审批单 AP-1（operator 9）")
	if err != nil {
		t.Fatalf("ClearRefundRequirement: %v", err)
	}
	if n != 1 {
		t.Fatalf("受影响行数 = %d，期望 1", n)
	}
	mustMet(t, mock)
}

// TestSQLAdminClearRefundRequirementCASMiss 0 行必须原样返回（服务层据此报并发冲突）。
func TestSQLAdminClearRefundRequirementCASMiss(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT requires_refund_state FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"requires_refund_state"}).AddRow("flagged"))
	mock.ExpectExec("UPDATE billing_invoices SET requires_refund_state = 'cleared'").
		WithArgs("note", uint64(11), "flagged").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()

	n, err := repo.ClearRefundRequirement(context.Background(), 11,
		[]billing.RequiresRefundState{billing.RefundStateFlagged}, "note")
	if err != nil {
		t.Fatalf("ClearRefundRequirement: %v", err)
	}
	if n != 0 {
		t.Fatalf("受影响行数 = %d，期望 0（不可当成成功）", n)
	}
	mustMet(t, mock)
}

// TestSQLAdminClearRefundRequirementLockedStateChanged 锁内发现状态已不在白名单：
// 必须 0 行返回且**不发 UPDATE**（否则 CAS 只是白跑一趟，还会把「状态已变」
// 与「本来就不允许」混在一起）。
func TestSQLAdminClearRefundRequirementLockedStateChanged(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT requires_refund_state FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"requires_refund_state"}).AddRow("cleared"))
	mock.ExpectCommit()

	n, err := repo.ClearRefundRequirement(context.Background(), 11,
		[]billing.RequiresRefundState{billing.RefundStateFlagged}, "note")
	if err != nil {
		t.Fatalf("ClearRefundRequirement: %v", err)
	}
	if n != 0 {
		t.Fatalf("受影响行数 = %d，期望 0", n)
	}
	mustMet(t, mock) // 没有 UPDATE 期望被消费
}

// TestSQLAdminClearRefundRequirementNotFound 行锁读不到账单 → ErrInvoiceNotFound（handler → 404）。
func TestSQLAdminClearRefundRequirementNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT requires_refund_state FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"requires_refund_state"}))
	mock.ExpectRollback()

	_, err := repo.ClearRefundRequirement(context.Background(), 11,
		[]billing.RequiresRefundState{billing.RefundStateFlagged}, "note")
	if !errors.Is(err, billing.ErrInvoiceNotFound) {
		t.Fatalf("应返回 ErrInvoiceNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminClearRefundRequirementRequiresFrom 空前置状态必须在发 SQL 前拒绝。
func TestSQLAdminClearRefundRequirementRequiresFrom(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newAdminExtraInvoiceRepo(t, db)

	if _, err := repo.ClearRefundRequirement(context.Background(), 11, nil, "note"); err == nil {
		t.Fatal("空前置状态列表必须被拒绝（否则 CAS 退化成无条件更新）")
	}
	mustMet(t, mock)
}

// ── 会员摘要 ───────────────────────────────────────────────────────────

// TestSQLIdentityUserBriefs 批量读取必须一次查询（不能 N+1）。
func TestSQLIdentityUserBriefs(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityUserBriefRepo(db)
	if err != nil {
		t.Fatalf("NewIdentityUserBriefRepo: %v", err)
	}

	mock.ExpectQuery("SELECT id, account, display_name, phone_masked, customer_type FROM identity_users WHERE id IN (?,?)").
		WithArgs(uint64(508), uint64(509)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "account", "display_name", "phone_masked", "customer_type",
		}).
			AddRow(uint64(508), "buyer", "买家", "138****5678", "personal").
			AddRow(uint64(509), "other", "另一个", "139****0000", "enterprise"))

	got, err := repo.GetBriefs(context.Background(), []uint64{508, 509})
	if err != nil {
		t.Fatalf("GetBriefs: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("条数 = %d，期望 2", len(got))
	}
	if got[508].Account != "buyer" || got[508].PhoneMasked != "138****5678" {
		t.Fatalf("会员 508 摘要错误: %+v", got[508])
	}
	mustMet(t, mock)
}

// TestSQLIdentityUserBriefsEmpty 空输入不得发 SQL。
func TestSQLIdentityUserBriefsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityUserBriefRepo(db)
	if err != nil {
		t.Fatalf("NewIdentityUserBriefRepo: %v", err)
	}

	got, err := repo.GetBriefs(context.Background(), nil)
	if err != nil {
		t.Fatalf("GetBriefs: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("空输入应返回空 map，实际 %v", got)
	}
	mustMet(t, mock)
}

// ── 纯函数 ─────────────────────────────────────────────────────────────

// TestEscapeLike 元字符必须被转义（否则 `%` 会匹配全表）。
func TestEscapeLike(t *testing.T) {
	cases := map[string]string{
		"abc":   "abc",
		"a%b":   "a!%b",
		"a_b":   "a!_b",
		"a!b":   "a!!b",
		"a%_!b": "a!%!_!!b",
	}
	for in, want := range cases {
		if got := escapeLike(in); got != want {
			t.Fatalf("escapeLike(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// TestOrderByClause 排序键只允许白名单，非法值报错。
func TestOrderByClause(t *testing.T) {
	if got, err := orderByClause("o", billing.AdminSortByID, true); err != nil || got != " ORDER BY o.id DESC" {
		t.Fatalf("id DESC: got (%q, %v)", got, err)
	}
	if got, err := orderByClause("i", billing.AdminSortByCreatedAt, false); err != nil || got != " ORDER BY i.created_at ASC" {
		t.Fatalf("created_at ASC: got (%q, %v)", got, err)
	}
	if _, err := orderByClause("o", "password", false); err == nil {
		t.Fatal("非法排序字段必须报错")
	}
}
