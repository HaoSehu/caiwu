package adapter

// 管理端财务运营仓储的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 本文件的适配器有**列清单与扫描目标一一对应**的手工映射（差异表 11 列、
// 幂等表 12 列、报表 4 列 / 3 列），以及 `SUM(BIGINT)` 经 `CAST(... AS CHAR)`
// 回传的金额文本解析。字符串断言发现不了两类静默错乱：
//
//  1. **列序漂移**：列清单改了而 `Scan` 没跟着改——`resolved_at` 被读进
//     `details`，diff 状态与时间全错但查询"成功"；
//  2. **金额解析静默回绕**：`SUM` 溢出 int64 时若忽略 `ParseInt` 的错误，
//     报表会给出一个完全错误却不会报错的数字。
//
// # 覆盖的重点
//
//   - 分页 SQL 的 `LIMIT/OFFSET` 参数顺序与总数查询的 WHERE 一致
//   - 条件更新（核销）返回 0 行必须原样返回 0，不能当成成功
//   - 聚合金额超 int64 必须报错而不是回绕
//   - 退款合并：只有退款、没有收入的行必须保留

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/finance"
)

// newAdminExtraRepo 构造本文件的被测适配器。
func newAdminExtraRepo(t *testing.T, db *sql.DB) *FinanceAdminExtraRepo {
	t.Helper()
	r, err := NewFinanceAdminExtraRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceAdminExtraRepo: %v", err)
	}
	return r
}

// TestFinanceAdminExtraRejectNilDB 构造期必须拒绝 nil DB。
func TestFinanceAdminExtraRejectNilDB(t *testing.T) {
	if _, err := NewFinanceAdminExtraRepo(nil); err == nil {
		t.Fatal("NewFinanceAdminExtraRepo(nil) 应报错")
	}
}

// TestFinanceAdminExtraZeroValueFailsClosed 零值适配器被调用时不得返回零值成功。
func TestFinanceAdminExtraZeroValueFailsClosed(t *testing.T) {
	var r FinanceAdminExtraRepo
	if _, _, err := r.ListDiffsPage(context.Background(), &finance.DiffListQuery{}); err == nil {
		t.Fatal("零值适配器 ListDiffsPage 应报错")
	}
	if _, _, err := r.ListAckPendingPage(context.Background(), 10, 0); err == nil {
		t.Fatal("零值适配器 ListAckPendingPage 应报错")
	}
	if _, err := r.ResolveAckPending(context.Background(), 1, 2, finance.AckConfirmedFailure, "note"); err == nil {
		t.Fatal("零值适配器 ResolveAckPending 应报错")
	}
	if _, err := r.ProductIncome(context.Background(), finance.ReportGroupByProduct,
		time.Now(), time.Now()); err == nil {
		t.Fatal("零值适配器 ProductIncome 应报错")
	}
	if _, err := r.NewUsersByDay(context.Background(), time.Now(), time.Now()); err == nil {
		t.Fatal("零值适配器 NewUsersByDay 应报错")
	}
	if _, err := r.PaidByDay(context.Background(), time.Now(), time.Now()); err == nil {
		t.Fatal("零值适配器 PaidByDay 应报错")
	}
}

// TestFinanceAdminExtraListDiffsPage 分页 + 无状态过滤 + 列映射。
func TestFinanceAdminExtraListDiffsPage(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	createdAt := time.Date(2026, 11, 18, 3, 4, 5, 0, time.UTC)
	resolvedAt := time.Date(2026, 11, 19, 1, 2, 3, 0, time.UTC)

	mock.ExpectQuery("SELECT COUNT(*) FROM finance_reconciliation_diffs WHERE (? IS NULL OR status = ?)").
		WithArgs(nil, nil).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(9)))
	mock.ExpectQuery("SELECT id, object_type, object_id, expected_value, actual_value, status, details, created_at, resolved_at, resolved_by, resolution_note FROM finance_reconciliation_diffs").
		WithArgs(nil, nil, int32(20), int32(40)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "object_type", "object_id", "expected_value", "actual_value", "status",
			"details", "created_at", "resolved_at", "resolved_by", "resolution_note",
		}).
			AddRow(uint64(11), "finance_account:ledger_vs_account", uint64(314), "1000", "900",
				"open", []byte(`{"kind":"x"}`), createdAt, nil, nil, nil).
			AddRow(uint64(12), "finance_account:lots_vs_account", uint64(315), "500", "400",
				"open", nil, createdAt, resolvedAt, int64(7), "已核对"))

	rows, total, err := r.ListDiffsPage(context.Background(), &finance.DiffListQuery{Limit: 20, Offset: 40})
	if err != nil {
		t.Fatalf("ListDiffsPage: %v", err)
	}
	if total != 9 {
		t.Fatalf("total = %d，期望 9", total)
	}
	if len(rows) != 2 {
		t.Fatalf("行数 = %d，期望 2", len(rows))
	}
	if rows[0].ID != 11 || rows[0].ObjectType != "finance_account:ledger_vs_account" ||
		rows[0].ObjectID != 314 || rows[0].Status != finance.DiffOpen ||
		rows[0].ResolvedAt != nil || rows[0].ResolvedBy != nil {
		t.Fatalf("首行映射错误：%+v", rows[0])
	}
	if rows[1].ResolvedAt == nil || !rows[1].ResolvedAt.Equal(resolvedAt) {
		t.Fatalf("resolved_at 未映射：%+v", rows[1].ResolvedAt)
	}
	if rows[1].ResolvedBy == nil || *rows[1].ResolvedBy != 7 {
		t.Fatalf("resolved_by 未映射：%+v", rows[1].ResolvedBy)
	}
	if rows[1].ResolutionNote != "已核对" {
		t.Fatalf("resolution_note 未映射：%q", rows[1].ResolutionNote)
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraListDiffsPageWithStatus 状态过滤必须传到两条 SQL。
func TestFinanceAdminExtraListDiffsPageWithStatus(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM finance_reconciliation_diffs").
		WithArgs("open", "open").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery("FROM finance_reconciliation_diffs").
		WithArgs("open", "open", int32(50), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "object_type", "object_id", "expected_value", "actual_value", "status",
			"details", "created_at", "resolved_at", "resolved_by", "resolution_note",
		}))

	rows, total, err := r.ListDiffsPage(context.Background(),
		&finance.DiffListQuery{Status: finance.DiffOpen, Limit: 50})
	if err != nil {
		t.Fatalf("ListDiffsPage: %v", err)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("空结果应为 0/0，得到 %d/%d", total, len(rows))
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraListDiffsPagePropagatesError 两次查询任一失败都必须冒泡。
func TestFinanceAdminExtraListDiffsPagePropagatesError(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM finance_reconciliation_diffs").
		WillReturnError(errors.New("db down"))
	if _, _, err := r.ListDiffsPage(context.Background(), &finance.DiffListQuery{}); err == nil {
		t.Fatal("count 失败必须冒泡")
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraListAckPendingPage 分页 + 列映射（trace_id / finished_at）。
func TestFinanceAdminExtraListAckPendingPage(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	createdAt := time.Date(2026, 11, 18, 3, 4, 5, 0, time.UTC)
	finishedAt := time.Date(2026, 11, 18, 4, 0, 0, 0, time.UTC)

	mock.ExpectQuery("SELECT COUNT(*) FROM finance_operations WHERE status = 'ack_pending'").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery("FROM finance_operations WHERE status = 'ack_pending'").
		WithArgs(int32(10), int32(30)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "scope", "actor_type", "actor_id", "request_key", "request_hash",
			"status", "result_json", "error_message", "trace_id", "created_at", "finished_at",
		}).AddRow(uint64(99), "invoice.pay", "client", uint64(508), "key-0123456789abcdef",
			strings.Repeat("b", 64), "ack_pending", []byte(`{"ok":true}`), nil,
			"tr-abc", createdAt, finishedAt))

	rows, total, err := r.ListAckPendingPage(context.Background(), 10, 30)
	if err != nil {
		t.Fatalf("ListAckPendingPage: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("total/行数 = %d/%d", total, len(rows))
	}
	op := rows[0]
	if op.ID != 99 || op.Scope != "invoice.pay" || op.ActorType != "client" || op.ActorID != 508 {
		t.Fatalf("映射错误：%+v", op)
	}
	if op.Status != finance.OpAckPending || op.TraceID != "tr-abc" {
		t.Fatalf("状态/trace 映射错误：%+v", op)
	}
	if op.ErrorMessage != "" {
		t.Fatalf("NULL error_message 应映射为空串：%q", op.ErrorMessage)
	}
	if op.FinishedAt == nil || !op.FinishedAt.Equal(finishedAt) {
		t.Fatalf("finished_at 未映射：%v", op.FinishedAt)
	}
	if string(op.ResultJSON) != `{"ok":true}` {
		t.Fatalf("result_json 未透传：%s", op.ResultJSON)
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraResolveAckPendingRowsAffected 条件更新返回 0 行必须原样返回 0。
//
// **不能把 0 当成成功**：0 表示「已被别人核销或不是 ack_pending」，
// 服务层据此返回 409；适配器若伪装成 1，第二次核销会静默覆盖第一份结论。
func TestFinanceAdminExtraResolveAckPendingRowsAffected(t *testing.T) {
	for _, want := range []int64{0, 1} {
		db, mock := newMockDB(t)
		r := newAdminExtraRepo(t, db)

		const note = "[confirmed_failure] evidence (reviewer=43)"
		wantMessage := fmt.Sprintf(finance.AckResolvePrefixFormat, uint64(42)) + note
		mock.ExpectExec("UPDATE finance_operations SET status = ?").
			WithArgs("failed", wantMessage, uint64(7)).
			WillReturnResult(sqlmock.NewResult(0, want))

		got, err := r.ResolveAckPending(context.Background(), 7, 42, finance.AckConfirmedFailure, note)
		if err != nil {
			t.Fatalf("ResolveAckPending: %v", err)
		}
		if got != want {
			t.Fatalf("受影响行数 = %d，期望 %d", got, want)
		}
		mustMet(t, mock)
	}
}

// TestFinanceAdminExtraResolveAckPendingOutcomeStatus 结论必须决定终态。
//
// **这是本文件最重要的一条**：若 confirmed_success 也写 failed，
// `OperationService.Begin` 会把 failed 当成可重新占用，同键的下一次请求会
// 真的再扣一次钱——把「资金已提交」的缺口换了个方向重演。
func TestFinanceAdminExtraResolveAckPendingOutcomeStatus(t *testing.T) {
	cases := []struct {
		outcome finance.AckOutcome
		status  string
	}{
		{finance.AckConfirmedSuccess, "succeeded"},
		{finance.AckConfirmedFailure, "failed"},
		{finance.AckCompensated, "failed"},
	}
	for _, tc := range cases {
		db, mock := newMockDB(t)
		r := newAdminExtraRepo(t, db)

		mock.ExpectExec("UPDATE finance_operations SET status = ?").
			WithArgs(tc.status, sqlmock.AnyArg(), uint64(7)).
			WillReturnResult(sqlmock.NewResult(0, 1))

		if _, err := r.ResolveAckPending(context.Background(), 7, 42, tc.outcome, "evidence"); err != nil {
			t.Fatalf("%s：ResolveAckPending 失败：%v", tc.outcome, err)
		}
		mustMet(t, mock)
	}
}

// TestFinanceAdminExtraResolveAckPendingRejectsUnknownOutcome 未登记结论必须拒绝，
// 且**不得**触达数据库（默认落 failed 会意外打开同键重试的闸门）。
func TestFinanceAdminExtraResolveAckPendingRejectsUnknownOutcome(t *testing.T) {
	db, _ := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	if _, err := r.ResolveAckPending(context.Background(), 7, 42, finance.AckOutcome("succeeded"), "evidence"); err == nil {
		t.Fatal("未登记的核销结论应报错")
	}
}

// TestFinanceAdminExtraResolveAckPendingValidation 适配器层的兜底校验。
func TestFinanceAdminExtraResolveAckPendingValidation(t *testing.T) {
	db, _ := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	cases := []struct {
		name string
		id   uint64
		op   uint64
		note string
	}{
		{"ID 为 0", 0, 1, "note"},
		{"缺操作人", 1, 0, "note"},
		{"缺依据", 1, 1, ""},
	}
	for _, tc := range cases {
		if _, err := r.ResolveAckPending(context.Background(), tc.id, tc.op,
			finance.AckConfirmedFailure, tc.note); err == nil {
			t.Errorf("%s：应报错", tc.name)
		}
	}
}

// TestFinanceAdminExtraResolveAckPendingError 执行失败必须冒泡。
func TestFinanceAdminExtraResolveAckPendingError(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	mock.ExpectExec("UPDATE finance_operations").WillReturnError(errors.New("db down"))
	if _, err := r.ResolveAckPending(context.Background(), 1, 2, finance.AckConfirmedFailure, "note"); err == nil {
		t.Fatal("执行失败必须冒泡")
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraProductIncomeMergesRefunds 收入与退款必须合并到同一行；
// 只有退款的行也必须保留。
func TestFinanceAdminExtraProductIncomeMergesRefunds(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM billing_invoices i LEFT JOIN catalog_products p").
		WithArgs("new", "renew", "upgrade", from, to).
		WillReturnRows(sqlmock.NewRows([]string{"product_id", "label", "income_cents", "order_count"}).
			AddRow(uint64(42), "云服务器", "123400", int64(7)).
			AddRow(nil, "", "500", int64(1)))
	mock.ExpectQuery("FROM finance_refunds r JOIN billing_invoices i").
		WithArgs(from, to).
		WillReturnRows(sqlmock.NewRows([]string{"product_id", "label", "refund_cents"}).
			AddRow(uint64(42), "云服务器", "3400").
			AddRow(uint64(99), "已下架商品", "800"))

	rows, err := r.ProductIncome(context.Background(), finance.ReportGroupByProduct, from, to)
	if err != nil {
		t.Fatalf("ProductIncome: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("行数 = %d，期望 3（2 条收入 + 1 条只有退款）：%+v", len(rows), rows)
	}
	if rows[0].Label != "云服务器" || rows[0].IncomeCents != 123400 ||
		rows[0].RefundCents != 3400 || rows[0].OrderCount != 7 {
		t.Fatalf("合并错误：%+v", rows[0])
	}
	if rows[0].ProductID == nil || *rows[0].ProductID != 42 {
		t.Fatalf("product_id 未映射：%+v", rows[0].ProductID)
	}
	// 无商品 ID 的收入行：label 保留空串，ProductID 为 nil
	if rows[1].ProductID != nil || rows[1].IncomeCents != 500 {
		t.Fatalf("无商品行映射错误：%+v", rows[1])
	}
	// 只有退款的行必须出现（否则「本期退了上期的单」会从报表消失）
	if rows[2].ProductID == nil || *rows[2].ProductID != 99 ||
		rows[2].RefundCents != 800 || rows[2].IncomeCents != 0 {
		t.Fatalf("只有退款的行错误：%+v", rows[2])
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraProductIncomeRejectsOverflow 聚合金额超 int64 必须报错。
func TestFinanceAdminExtraProductIncomeRejectsOverflow(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM billing_invoices i").
		WithArgs("new", "renew", "upgrade", from, to).
		WillReturnRows(sqlmock.NewRows([]string{"product_id", "label", "income_cents", "order_count"}).
			AddRow(uint64(1), "x", "99999999999999999999", int64(1)))

	if _, err := r.ProductIncome(context.Background(), finance.ReportGroupByProduct, from, to); err == nil {
		t.Fatal("聚合金额超 int64 必须报错（忽略错误会静默回绕成错误的收入）")
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraProductIncomeRejectsDecimal 非整数分的聚合必须报错。
func TestFinanceAdminExtraProductIncomeRejectsDecimal(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM billing_invoices i").
		WithArgs("new", "renew", "upgrade", from, to).
		WillReturnRows(sqlmock.NewRows([]string{"product_id", "label", "income_cents", "order_count"}).
			AddRow(uint64(1), "x", "12.34", int64(1)))

	if _, err := r.ProductIncome(context.Background(), finance.ReportGroupByProduct, from, to); err == nil {
		t.Fatal("DECIMAL 金额必须报错（禁止经 float64 截断）")
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraProductIncomeRejectsUnknownGroupBy 未知维度必须在查询前拒绝。
func TestFinanceAdminExtraProductIncomeRejectsUnknownGroupBy(t *testing.T) {
	db, _ := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	if _, err := r.ProductIncome(context.Background(), finance.ReportGroupBy("bogus"),
		time.Now(), time.Now()); err == nil {
		t.Fatal("未知分组维度应报错")
	}
}

// TestFinanceAdminExtraProductIncomeByGroup 分组维度选对应的语句与 JOIN。
func TestFinanceAdminExtraProductIncomeByGroup(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("LEFT JOIN catalog_third_product_groups g ON g.id = p.product_group_id").
		WithArgs("new", "renew", "upgrade", from, to).
		WillReturnRows(sqlmock.NewRows([]string{"group_id", "label", "income_cents", "order_count"}).
			AddRow(uint64(5), "计算", "1000", int64(2)))
	mock.ExpectQuery("FROM finance_refunds r JOIN billing_invoices i").
		WithArgs(from, to).
		WillReturnRows(sqlmock.NewRows([]string{"group_id", "label", "refund_cents"}))

	rows, err := r.ProductIncome(context.Background(), finance.ReportGroupByProductGroup, from, to)
	if err != nil {
		t.Fatalf("ProductIncome: %v", err)
	}
	if len(rows) != 1 || rows[0].Label != "计算" || rows[0].IncomeCents != 1000 {
		t.Fatalf("分组行错误：%+v", rows)
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraProductIncomeByDay 按天维度（第一列是 NULL、label 是日期）。
func TestFinanceAdminExtraProductIncomeByDay(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("DATE_FORMAT(i.paid_at, '%Y-%m-%d') AS label").
		WithArgs("new", "renew", "upgrade", from, to).
		WillReturnRows(sqlmock.NewRows([]string{"id", "label", "income_cents", "order_count"}).
			AddRow(nil, "2026-11-01", "700", int64(1)))
	mock.ExpectQuery("DATE_FORMAT(r.created_at, '%Y-%m-%d') AS label").
		WithArgs(from, to).
		WillReturnRows(sqlmock.NewRows([]string{"id", "label", "refund_cents"}).
			AddRow(nil, "2026-11-02", "300"))

	rows, err := r.ProductIncome(context.Background(), finance.ReportGroupByDay, from, to)
	if err != nil {
		t.Fatalf("ProductIncome: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("行数 = %d，期望 2：%+v", len(rows), rows)
	}
	if rows[0].Label != "2026-11-01" || rows[0].IncomeCents != 700 || rows[0].ProductID != nil {
		t.Fatalf("按天收入行错误：%+v", rows[0])
	}
	if rows[1].Label != "2026-11-02" || rows[1].RefundCents != 300 {
		t.Fatalf("按天退款行错误：%+v", rows[1])
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraNewUsersByDay 新增会员按天统计的列映射。
func TestFinanceAdminExtraNewUsersByDay(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM identity_users").
		WithArgs(from, to).
		WillReturnRows(sqlmock.NewRows([]string{"day_key", "new_users"}).
			AddRow("2026-11-01", int64(4)).
			AddRow("2026-11-02", int64(6)))

	out, err := r.NewUsersByDay(context.Background(), from, to)
	if err != nil {
		t.Fatalf("NewUsersByDay: %v", err)
	}
	if len(out) != 2 || out[0].Day != "2026-11-01" || out[0].Count != 4 || out[1].Count != 6 {
		t.Fatalf("映射错误：%+v", out)
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraPaidByDay 付费统计的列映射与金额解析。
func TestFinanceAdminExtraPaidByDay(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM billing_invoices WHERE status = 'paid'").
		WithArgs("new", "renew", "upgrade", from, to).
		WillReturnRows(sqlmock.NewRows([]string{"day_key", "paid_users", "income_cents"}).
			AddRow("2026-11-01", int64(2), "9900"))

	out, err := r.PaidByDay(context.Background(), from, to)
	if err != nil {
		t.Fatalf("PaidByDay: %v", err)
	}
	if len(out) != 1 || out[0].Day != "2026-11-01" ||
		out[0].PaidUsers != 2 || out[0].IncomeCents != 9900 {
		t.Fatalf("映射错误：%+v", out)
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraPaidByDayRejectsOverflow 付费统计的金额同样不得回绕。
func TestFinanceAdminExtraPaidByDayRejectsOverflow(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM billing_invoices WHERE status = 'paid'").
		WithArgs("new", "renew", "upgrade", from, to).
		WillReturnRows(sqlmock.NewRows([]string{"day_key", "paid_users", "income_cents"}).
			AddRow("2026-11-01", int64(1), "9223372036854775808"))

	if _, err := r.PaidByDay(context.Background(), from, to); err == nil {
		t.Fatal("超 int64 的金额必须报错")
	}
	mustMet(t, mock)
}

// TestFinanceAdminExtraPageArgs 分页归一的边界。
func TestFinanceAdminExtraPageArgs(t *testing.T) {
	limit, offset, err := adminExtraPageArgs(0, -10)
	if err != nil || limit != finance.DefaultQueryLimit || offset != 0 {
		t.Fatalf("归一错误：%d/%d/%v", limit, offset, err)
	}
	limit, offset, err = adminExtraPageArgs(finance.MaxQueryLimit+50, 0)
	if err != nil || limit != finance.MaxQueryLimit {
		t.Fatalf("上界未夹取：%d/%v", limit, err)
	}
	const maxInt32 = int(^uint32(0) >> 1)
	if _, _, err := adminExtraPageArgs(10, maxInt32+1); err == nil {
		t.Fatal("超 int32 的偏移应报错")
	}
}

// TestFinanceAdminExtraReportLabel 展示名兜底：收入侧与退款侧必须同一条规则。
func TestFinanceAdminExtraReportLabel(t *testing.T) {
	if got := reportLabel(sql.NullInt64{}, "云服务器"); got != "云服务器" {
		t.Fatalf("有名字时应原样使用：%q", got)
	}
	if got := reportLabel(sql.NullInt64{Int64: 42, Valid: true}, ""); got != "#42" {
		t.Fatalf("名字缺失时应用 ID 兜底：%q", got)
	}
	if got := reportLabel(sql.NullInt64{}, ""); got != "未归因" {
		t.Fatalf("无 ID 无名字时应为「未归因」：%q", got)
	}
}

// TestFinanceAdminExtraUngroupedRowsMerge 没有 product_id 的账单与退款必须
// 用同一个「未归因」键合并成一行（两侧规则若不统一会裂成两行）。
func TestFinanceAdminExtraUngroupedRowsMerge(t *testing.T) {
	db, mock := newMockDB(t)
	r := newAdminExtraRepo(t, db)

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM billing_invoices i").
		WithArgs("new", "renew", "upgrade", from, to).
		WillReturnRows(sqlmock.NewRows([]string{"product_id", "label", "income_cents", "order_count"}).
			AddRow(nil, "", "500", int64(1)))
	mock.ExpectQuery("FROM finance_refunds r").
		WithArgs(from, to).
		WillReturnRows(sqlmock.NewRows([]string{"product_id", "label", "refund_cents"}).
			AddRow(nil, "", "200"))

	rows, err := r.ProductIncome(context.Background(), finance.ReportGroupByProduct, from, to)
	if err != nil {
		t.Fatalf("ProductIncome: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("未归因的收入与退款必须合并为 1 行，得到 %d：%+v", len(rows), rows)
	}
	if rows[0].Label != "未归因" || rows[0].IncomeCents != 500 || rows[0].RefundCents != 200 {
		t.Fatalf("合并错误：%+v", rows[0])
	}
	mustMet(t, mock)
}
