package adapter

// ReadServiceLedger 的回归测试（默认套件，不需要数据库）。
//
// 断言重心：汇总金额必须原样穿过 SQL → Go 的边界（DECIMAL 交给 Go 的是文本，
// 不得经 float64）；同一快照内翻页共享**全量** totals；查询条件必须同时带
// user_id 与 service_id，否则会员会看到别人的流水。
// SQL 文本 + 参数顺序 + 扫描目标都在这里钉死。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/finance"
)

const (
	ledgerTestUserID    = uint64(508)
	ledgerTestServiceID = uint64(1)<<53 + 1 // > 2^53：转成 float64 必然失真
	ledgerServiceText   = "9007199254740993"
)

func expectServiceLedgerTotals(mock sqlmock.Sqlmock, total int64, income, expense, refund any) {
	mock.ExpectQuery("AS income").
		WithArgs(ledgerTestUserID, ledgerServiceText).
		WillReturnRows(sqlmock.NewRows([]string{"total", "income", "expense", "refund"}).
			AddRow(total, income, expense, refund))
}

func expectServiceLedgerList(mock sqlmock.Sqlmock, limit, offset int32, rows *sqlmock.Rows) {
	mock.ExpectQuery("SELECT id, entry_no, invoice_no, event_type, change_cents, remark, created_at FROM finance_service_ledger").
		WithArgs(ledgerTestUserID, ledgerServiceText, limit, offset).
		WillReturnRows(rows)
}

func serviceLedgerRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "entry_no", "invoice_no", "event_type", "change_cents", "remark", "created_at",
	}).AddRow(
		uint64(902), "FL-902", "INV-7", "refund_credit", int64(1200), "", testTime,
	).AddRow(
		uint64(901), "FL-901", "INV-7", "consumption", int64(-5000), "余额支付", testTime,
	)
}

// TestServiceLedgerLargeAmountsAreExact 合法大额（含 2^53+1）不得经浮点。
func TestServiceLedgerLargeAmountsAreExact(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLedgerQueryRepoMust(t, db)

	const big = int64(1)<<53 + 1 // float64(big) == 2^53，经浮点会少 1
	mock.ExpectBegin()
	expectServiceLedgerTotals(mock, 2, ledgerServiceText, "9223372036854775807", []byte(ledgerServiceText))
	expectServiceLedgerList(mock, 20, 0, serviceLedgerRows())
	mock.ExpectCommit()

	res, err := repo.ReadServiceLedger(context.Background(), ledgerTestUserID, ledgerTestServiceID, 20, 0)
	if err != nil {
		t.Fatalf("ReadServiceLedger: %v", err)
	}
	if res.Summary.IncomeCents != big || res.Summary.RefundCents != big {
		t.Fatalf("大额被取整（走了浮点？）: income=%d refund=%d，期望 %d",
			res.Summary.IncomeCents, res.Summary.RefundCents, big)
	}
	if res.Summary.ExpenseCents != int64(9223372036854775807) {
		t.Fatalf("expense = %d，期望 MaxInt64", res.Summary.ExpenseCents)
	}
	if res.Total != 2 || len(res.Entries) != 2 {
		t.Fatalf("total/entries = %d/%d，期望 2/2", res.Total, len(res.Entries))
	}
	// 列顺序：change_cents 与 remark 相邻，错位会显示成正文。
	if e := res.Entries[0]; e.ID != 902 || e.EntryNo != "FL-902" || e.InvoiceNo != "INV-7" ||
		e.EventType != finance.EventRefundCredit || e.ChangeCents != 1200 || e.Remark != nil {
		t.Fatalf("第 1 条映射错误: %+v", e)
	}
	if e := res.Entries[1]; e.ChangeCents != -5000 || e.Remark == nil || *e.Remark != "余额支付" {
		t.Fatalf("第 2 条映射错误: %+v", e)
	}
	mustMet(t, mock)
}

// TestServiceLedgerAggregateOutOfRangeFails 汇总超出 int64 必须报错，不得回绕。
func TestServiceLedgerAggregateOutOfRangeFails(t *testing.T) {
	cases := []struct {
		name string
		raw  any
	}{
		{"超过 MaxInt64", "9223372036854775808"},
		{"负数", "-1"},
		{"非整数", "12.5"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, mock := newMockDB(t)
			repo := newFinanceLedgerQueryRepoMust(t, db)

			mock.ExpectBegin()
			expectServiceLedgerTotals(mock, 1, c.raw, "0", "0")
			mock.ExpectRollback()

			if _, err := repo.ReadServiceLedger(context.Background(), ledgerTestUserID, ledgerTestServiceID, 20, 0); err == nil {
				t.Fatal("越界/非法汇总必须报错")
			}
			mustMet(t, mock)
		})
	}
}

// TestServiceLedgerAggregateRejectsFloat MySQL 若把 DECIMAL 交成 float64，
// 必须报错而不是四舍五入（这正是 aggregateCents 存在的理由）。
func TestServiceLedgerAggregateRejectsFloat(t *testing.T) {
	if _, err := aggregateCents(float64(1.5)); err == nil {
		t.Fatal("float64 汇总必须被拒绝（否则金额经浮点失真）")
	}
	if _, err := aggregateCents(nil); err == nil {
		t.Fatal("nil 汇总必须被拒绝")
	}
	got, err := aggregateCents([]byte(ledgerServiceText))
	if err != nil || got != int64(1)<<53+1 {
		t.Fatalf("[]byte 汇总 = (%d, %v)，期望精确值", got, err)
	}
}

// TestServiceLedgerDatabaseErrorPropagates 查询失败必须冒泡，且事务回滚。
func TestServiceLedgerDatabaseErrorPropagates(t *testing.T) {
	boom := errors.New("db down")

	t.Run("汇总失败", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := newFinanceLedgerQueryRepoMust(t, db)

		mock.ExpectBegin()
		mock.ExpectQuery("AS income").WillReturnError(boom)
		mock.ExpectRollback()

		if _, err := repo.ReadServiceLedger(context.Background(), ledgerTestUserID, ledgerTestServiceID, 20, 0); !errors.Is(err, boom) {
			t.Fatalf("应返回数据库错误，实际 %v", err)
		}
		mustMet(t, mock)
	})

	t.Run("列表失败", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := newFinanceLedgerQueryRepoMust(t, db)

		mock.ExpectBegin()
		expectServiceLedgerTotals(mock, 2, "1", "0", "0")
		mock.ExpectQuery("FROM finance_service_ledger").
			WithArgs(ledgerTestUserID, ledgerServiceText, int32(20), int32(0)).
			WillReturnError(boom)
		mock.ExpectRollback()

		if _, err := repo.ReadServiceLedger(context.Background(), ledgerTestUserID, ledgerTestServiceID, 20, 0); !errors.Is(err, boom) {
			t.Fatalf("列表失败应返回数据库错误，实际 %v", err)
		}
		mustMet(t, mock)
	})
}

// TestServiceLedgerPagesShareFullTotals 同一快照内翻页：totals 是**全量**的，
// 不随 offset 变化；offset 越过 total 时不做列表查询但仍返回 totals。
func TestServiceLedgerPagesShareFullTotals(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLedgerQueryRepoMust(t, db)

	for _, off := range []int32{0, 2} {
		mock.ExpectBegin()
		expectServiceLedgerTotals(mock, 3, "5000", "5000", "0")
		expectServiceLedgerList(mock, 2, off, serviceLedgerRows())
		mock.ExpectCommit()
	}
	for _, off := range []int{0, 2} {
		res, err := repo.ReadServiceLedger(context.Background(), ledgerTestUserID, ledgerTestServiceID, 2, off)
		if err != nil {
			t.Fatalf("offset=%d: %v", off, err)
		}
		if res.Total != 3 || res.Summary.IncomeCents != 5000 || res.Summary.ExpenseCents != 5000 {
			t.Fatalf("offset=%d 的 totals 不是全量: %+v total=%d", off, res.Summary, res.Total)
		}
	}

	mock.ExpectBegin()
	expectServiceLedgerTotals(mock, 3, "5000", "5000", "0")
	mock.ExpectCommit()
	res, err := repo.ReadServiceLedger(context.Background(), ledgerTestUserID, ledgerTestServiceID, 20, 10)
	if err != nil {
		t.Fatalf("越界页: %v", err)
	}
	if res.Total != 3 || len(res.Entries) != 0 {
		t.Fatalf("越界页应返回 total=3 且无条目，实际 total=%d entries=%d", res.Total, len(res.Entries))
	}
	mustMet(t, mock)
}

// TestServiceLedgerEmptyTotalsNoList total=0 时不得发列表查询。
func TestServiceLedgerEmptyTotalsNoList(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLedgerQueryRepoMust(t, db)

	mock.ExpectBegin()
	expectServiceLedgerTotals(mock, 0, "0", "0", "0")
	mock.ExpectCommit()

	res, err := repo.ReadServiceLedger(context.Background(), ledgerTestUserID, ledgerTestServiceID, 20, 0)
	if err != nil {
		t.Fatalf("ReadServiceLedger: %v", err)
	}
	if res.Total != 0 || len(res.Entries) != 0 || res.Summary != (finance.ServiceLedgerSummary{}) {
		t.Fatalf("空结果应为零值汇总，实际 %+v", res)
	}
	mustMet(t, mock)
}

// TestServiceLedgerRejectsMissingScope 缺归属或分页越界必须在发 SQL 前拒绝。
func TestServiceLedgerRejectsMissingScope(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLedgerQueryRepoMust(t, db)

	cases := []struct {
		name     string
		uid, sid uint64
		lim, off int
	}{
		{"无用户", 0, 9, 20, 0},
		{"无服务", 508, 0, 20, 0},
		{"limit=0", 508, 9, 0, 0},
		{"offset<0", 508, 9, 20, -1},
	}
	for _, c := range cases {
		if _, err := repo.ReadServiceLedger(context.Background(), c.uid, c.sid, c.lim, c.off); err == nil {
			t.Fatalf("%s: 应在发 SQL 前拒绝", c.name)
		}
	}
	mustMet(t, mock) // 没有 SQL 期望被消费
}

// TestServiceLedgerCreatedAtNormalizedToUTC 时间统一成 UTC（否则前端按本地时区渲染偏移）。
func TestServiceLedgerCreatedAtNormalizedToUTC(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLedgerQueryRepoMust(t, db)

	local := time.Date(2026, 11, 18, 20, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	mock.ExpectBegin()
	expectServiceLedgerTotals(mock, 1, "100", "0", "0")
	mock.ExpectQuery("FROM finance_service_ledger").
		WithArgs(ledgerTestUserID, ledgerServiceText, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "entry_no", "invoice_no", "event_type", "change_cents", "remark", "created_at",
		}).AddRow(uint64(1), "FL-1", "INV-1", "recharge", int64(100), "", local))
	mock.ExpectCommit()

	res, err := repo.ReadServiceLedger(context.Background(), ledgerTestUserID, ledgerTestServiceID, 20, 0)
	if err != nil {
		t.Fatalf("ReadServiceLedger: %v", err)
	}
	if got := res.Entries[0].CreatedAt; got.Location() != time.UTC || !got.Equal(local) {
		t.Fatalf("created_at 应为 UTC 同一时刻，实际 %v", got)
	}
	mustMet(t, mock)
}

// TestServiceLedgerRequiresInitializedRepo 零值适配器必须 fail-closed，不发 SQL。
func TestServiceLedgerRequiresInitializedRepo(t *testing.T) {
	var repo FinanceLedgerQueryRepo
	if _, err := repo.ReadServiceLedger(context.Background(), 508, 9, 20, 0); err == nil {
		t.Fatal("未初始化的适配器必须报错而不是 panic")
	}
}
