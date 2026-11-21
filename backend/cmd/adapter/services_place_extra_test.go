package adapter

// services 域下单适配器的 sqlmock 测试：钉死「流量包/升降配账单必须带
// service_id 与下单快照」这条不变量。
//
// 背景：`billing_invoices` 有 `service_id` 列，但 `billing.Invoice` 域模型
// 没有该字段，通用的 `BillingInvoiceRepo.Insert` 也不写它。services 域
// 改用 `servicesInsertInvoiceSQL`（多 service_id + config_snapshot）——
// 本测试断言这条 SQL 的**列清单、参数顺序与扫描无关**（纯 INSERT）。
//
// 同时断言订单的 `type` 取自入参（流量包/升降配都是 `upgrade`），
// 不再被写死成 `renew`。

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/services"
)

// TestServicesOrderPlacerWritesUpgradeWithServiceID 下单写入 upgrade 订单与带
// service_id/config_snapshot 的账单。
func TestServicesOrderPlacerWritesUpgradeWithServiceID(t *testing.T) {
	db, mock := newMockDB(t)

	placer := &ServicesOrderPlacer{
		orders:   &BillingOrderRepo{db: db},
		invoices: &BillingInvoiceRepo{db: db},
		tx:       &BillingTxRunner{db: db},
		clock:    fixedAdapterClock,
	}

	now := fixedAdapterClock()
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO billing_orders").
		WillReturnResult(sqlmock.NewResult(501, 1))
	mock.ExpectExec("INSERT INTO billing_invoices ( invoice_no, user_id, order_id, origin_invoice_id, product_id, service_id, type, status, currency, billing_cycle, quantity, amount_cents, discount_cents, member_discount_cents, payable_cents, paid_cents, refund_cents, config_snapshot, requires_refund, requires_refund_state, created_at, updated_at )").
		WithArgs(
			sqlmock.AnyArg(), // invoice_no
			uint64(7),        // user_id
			sqlmock.AnyArg(), // order_id
			uint64(3),        // product_id
			uint64(42),       // service_id
			"upgrade",        // type
			"unpaid",         // status
			"CNY",            // currency
			"onetime",        // billing_cycle
			uint32(1),        // quantity
			int64(5000),      // amount_cents
			int64(0),         // discount_cents
			int64(0),         // member_discount_cents
			int64(5000),      // payable_cents
			sqlmock.AnyArg(), // config_snapshot
			sqlmock.AnyArg(), // created_at
			sqlmock.AnyArg(), // updated_at
		).
		WillReturnResult(sqlmock.NewResult(9001, 1))
	mock.ExpectCommit()

	// 直接调用 insertBoth（跳过幂等壳）：本测试的对象是**SQL 形状**，
	// 幂等壳已经有独立的 sqlmock 用例（billing_client_ops_test.go）。
	order, invoice, err := placer.insertBoth(context.Background(), &services.PlaceOrderInput{
		UserID:          7,
		ProductID:       3,
		ServiceID:       42,
		Type:            "upgrade",
		BillingCycle:    "onetime",
		Quantity:        1,
		AmountCents:     5000,
		ProductSnapshot: []byte(`{"kind":"traffic_package","target_gb":500}`),
		IdempotencyKey:  "idem-key-0123456789",
	}, now)
	if err != nil {
		t.Fatalf("下单失败: %v", err)
	}
	if order.Type != "upgrade" {
		t.Errorf("订单类型应取入参 upgrade，实际 %q", order.Type)
	}
	if invoice.ID != 9001 || invoice.Type != "upgrade" || invoice.PayableCents != 5000 {
		t.Fatalf("账单回执错误: %+v", invoice)
	}
	mustMet(t, mock)
}

// TestServicesOrderPlacerRejectsZeroPayable 0 元账单必须在适配器层被拒绝。
func TestServicesOrderPlacerRejectsZeroPayable(t *testing.T) {
	placer := &ServicesOrderPlacer{}
	_, err := placer.Place(context.Background(), &services.PlaceOrderInput{
		UserID: 7, ServiceID: 1, ProductID: 3, Type: "upgrade",
		AmountCents: 1000, DiscountCents: 1000,
		ProductSnapshot: []byte(`{}`), IdempotencyKey: "k",
	})
	if err == nil {
		t.Fatal("0 元账单应拒绝")
	}
}

// ── 测试替身 ───────────────────────────────────────────────────────────

// fixedAdapterClock 是适配器测试的固定时钟。
func fixedAdapterClock() time.Time {
	return time.Date(2026, 11, 22, 3, 0, 0, 0, time.UTC)
}
