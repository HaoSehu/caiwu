package adapter

// 客户端支付记录只读仓储的 sqlmock 单测（billing_client_payments.go）。
//
// # 为什么这些用例必须存在
//
// 归属是这两条端点的唯一安全边界，而它**只**由 SQL 里的 `user_id = ?` 实现。
// 服务层测试用的是内存替身，替身按 userID 过滤是「照着实现写」的断言，
// 证明不了真实 SQL 里确实写了这个条件。这里用 sqlmock 的片段匹配
// 把条件逐条钉死在 SQL 文本上。
//
// 覆盖的核心风险：
//   - 列表漏掉 user_id 条件 → 任何登录用户可枚举全部支付记录；
//   - 详情漏掉 user_id 条件 → 用递增 ID 就能读遍所有人的支付单；
//   - 列表无稳定排序 → 分页在并发写入下重复/漏行；
//   - 12 列扫描顺序错位 → 金额与状态串行（payment_no 写成金额等）；
//   - 不存在返回 (nil, nil) → 上层解引用 panic，把 404 变成 500；
//   - 空结果返回 nil → JSON 序列化成 null 而非 [].

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/billing"
)

// ── 构造 ────────────────────────────────────────────────────────────────

func TestNewBillingClientPaymentRepoRejectsNil(t *testing.T) {
	if _, err := NewBillingClientPaymentRepo(nil); err == nil {
		t.Fatal("NewBillingClientPaymentRepo(nil) 必须拒绝")
	}
}

// TestBillingClientPaymentRepoZeroValueIsNotReady 绕过构造函数时必须报错，不得 panic。
func TestBillingClientPaymentRepoZeroValueIsNotReady(t *testing.T) {
	var repo BillingClientPaymentRepo
	if _, err := repo.ListByUser(context.Background(), 508, 15, 0); err == nil {
		t.Fatal("零值适配器的 ListByUser 必须报错")
	}
	if _, err := repo.CountByUser(context.Background(), 508); err == nil {
		t.Fatal("零值适配器的 CountByUser 必须报错")
	}
	if _, err := repo.GetOwnedPayment(context.Background(), 11, 508); err == nil {
		t.Fatal("零值适配器的 GetOwnedPayment 必须报错")
	}
}

// ── 列表 ────────────────────────────────────────────────────────────────

// TestSQLClientPaymentListConditions 列表的 user_id 条件、排序与分页参数。
//
// 片段匹配里逐字包含 `WHERE user_id = ?` 与 `ORDER BY id DESC`：
// 前者是越权边界，后者是分页稳定性的前提。
func TestSQLClientPaymentListConditions(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewBillingClientPaymentRepo(db)
	if err != nil {
		t.Fatalf("NewBillingClientPaymentRepo: %v", err)
	}

	mock.ExpectQuery("SELECT id, payment_no, user_id, invoice_id, gateway_key, payment_type, amount_cents, currency, status, gateway_trade_no, paid_at, created_at FROM billing_payments WHERE user_id = ? ORDER BY id DESC LIMIT ? OFFSET ?").
		WithArgs(uint64(508), int32(15), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "payment_no", "user_id", "invoice_id", "gateway_key", "payment_type", "amount_cents",
			"currency", "status", "gateway_trade_no", "paid_at", "created_at",
		}).
			AddRow(uint64(12), "PY-A", uint64(508), int64(5), "alipay", "alipay",
				int64(7000), "CNY", "pending", nil, nil, testTime))

	list, lerr := repo.ListByUser(context.Background(), 508, 15, 0)
	if lerr != nil {
		t.Fatalf("ListByUser: %v", lerr)
	}
	if len(list) != 1 {
		t.Fatalf("条数 = %d，期望 1", len(list))
	}
	// 列顺序必须与 billingPaymentColumns 一致：payment_no 是 spec 必填字段，
	// 串到 amount_cents 上会让客户端拿金额当单号对账。
	if list[0].PaymentNo != "PY-A" || list[0].AmountCents != 7000 {
		t.Fatalf("列映射错位: %+v", list[0])
	}
	if list[0].Channel != billing.ChannelAlipay || list[0].Status != billing.PaymentPending {
		t.Fatalf("通道/状态映射错误: %+v", list[0])
	}
	mustMet(t, mock)
}

// TestSQLClientPaymentListEmptyIsSlice 空结果必须是空切片。
func TestSQLClientPaymentListEmptyIsSlice(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingClientPaymentRepo(db)

	mock.ExpectQuery("FROM billing_payments WHERE user_id = ? ORDER BY id DESC").
		WithArgs(uint64(777), int32(15), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "payment_no", "user_id", "invoice_id", "gateway_key", "payment_type", "amount_cents",
			"currency", "status", "gateway_trade_no", "paid_at", "created_at",
		}))

	list, err := repo.ListByUser(context.Background(), 777, 15, 0)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if list == nil || len(list) != 0 {
		t.Fatalf("空结果应为非 nil 空切片，实际 %#v", list)
	}
	mustMet(t, mock)
}

// TestSQLClientPaymentListQueryFailureIsError 查询失败必须上抛（不得返回空列表）。
func TestSQLClientPaymentListQueryFailureIsError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingClientPaymentRepo(db)

	mock.ExpectQuery("FROM billing_payments WHERE user_id = ?").
		WithArgs(uint64(508), int32(15), int32(0)).
		WillReturnError(errors.New("db down"))

	if _, err := repo.ListByUser(context.Background(), 508, 15, 0); err == nil {
		t.Fatal("查询失败必须返回错误")
	}
	mustMet(t, mock)
}

// TestSQLClientPaymentListUnknownStatusIsError 库内未知状态必须报错，
// 不得静默映射成某个枚举值（那会让对账按错误状态分组）。
func TestSQLClientPaymentListUnknownStatusIsError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingClientPaymentRepo(db)

	mock.ExpectQuery("FROM billing_payments WHERE user_id = ?").
		WithArgs(uint64(508), int32(15), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "payment_no", "user_id", "invoice_id", "gateway_key", "payment_type", "amount_cents",
			"currency", "status", "gateway_trade_no", "paid_at", "created_at",
		}).AddRow(uint64(12), "PY-A", uint64(508), int64(5), "alipay", "alipay",
			int64(7000), "CNY", "weird", nil, nil, testTime))

	if _, err := repo.ListByUser(context.Background(), 508, 15, 0); err == nil {
		t.Fatal("未知库内状态必须返回错误")
	}
	mustMet(t, mock)
}

// ── 计数 ────────────────────────────────────────────────────────────────

func TestSQLClientPaymentCountByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingClientPaymentRepo(db)

	mock.ExpectQuery("SELECT COUNT(*) FROM billing_payments WHERE user_id = ?").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(int64(3)))

	n, err := repo.CountByUser(context.Background(), 508)
	if err != nil || n != 3 {
		t.Fatalf("CountByUser = (%d, %v)，期望 (3, nil)", n, err)
	}
	mustMet(t, mock)
}

// ── 详情 ────────────────────────────────────────────────────────────────

// TestSQLClientPaymentGetOwnedConditions 详情的归属条件必须写进 SQL。
func TestSQLClientPaymentGetOwnedConditions(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingClientPaymentRepo(db)

	mock.ExpectQuery("SELECT id, payment_no, user_id, invoice_id, gateway_key, payment_type, amount_cents, currency, status, gateway_trade_no, paid_at, created_at FROM billing_payments WHERE id = ? AND user_id = ?").
		WithArgs(uint64(12), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "payment_no", "user_id", "invoice_id", "gateway_key", "payment_type", "amount_cents",
			"currency", "status", "gateway_trade_no", "paid_at", "created_at",
		}).AddRow(uint64(12), "PY-A", uint64(508), int64(5), "alipay_f2f", "alipay",
			int64(7000), "CNY", "succeeded", "GW-9", testTime, testTime))

	p, err := repo.GetOwnedPayment(context.Background(), 12, 508)
	if err != nil {
		t.Fatalf("GetOwnedPayment: %v", err)
	}
	if p.PaymentNo != "PY-A" || p.InvoiceID != 5 {
		t.Fatalf("映射错误: %+v", p)
	}
	// 库内 cancelled 映射回域内 failed（与写入侧的单向收敛对称）。
	if p.Status != billing.PaymentSucceeded {
		t.Fatalf("状态映射错误: %q", p.Status)
	}
	if p.GatewayKey != "alipay_f2f" || p.Channel != billing.ChannelAlipay {
		t.Fatalf("通道/网关标识映射错误: channel=%q key=%q", p.Channel, p.GatewayKey)
	}
	mustMet(t, mock)
}

// TestSQLClientPaymentGetOwnedNotFoundIsSentinel 不存在 → ErrPaymentNotFound（不是 (nil, nil)）。
func TestSQLClientPaymentGetOwnedNotFoundIsSentinel(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingClientPaymentRepo(db)

	mock.ExpectQuery("FROM billing_payments WHERE id = ? AND user_id = ?").
		WithArgs(uint64(404), uint64(508)).
		WillReturnError(sql.ErrNoRows)

	p, err := repo.GetOwnedPayment(context.Background(), 404, 508)
	if p != nil || !errors.Is(err, billing.ErrPaymentNotFound) {
		t.Fatalf("不存在应返回 (nil, ErrPaymentNotFound)，实际 (%v, %v)", p, err)
	}
	mustMet(t, mock)
}

// TestSQLClientPaymentGetOwnedQueryFailureIsError 存储故障不得伪装成「不存在」。
func TestSQLClientPaymentGetOwnedQueryFailureIsError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewBillingClientPaymentRepo(db)

	mock.ExpectQuery("FROM billing_payments WHERE id = ? AND user_id = ?").
		WithArgs(uint64(12), uint64(508)).
		WillReturnError(errors.New("db down"))

	_, err := repo.GetOwnedPayment(context.Background(), 12, 508)
	if err == nil || errors.Is(err, billing.ErrPaymentNotFound) {
		t.Fatalf("存储故障必须原样上抛，实际 %v", err)
	}
	mustMet(t, mock)
}
