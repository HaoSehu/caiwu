package adapter

// 本文件用 sqlmock 让资金写路径的 SQL **真正被执行**（审计 TEST-ADAPTER-1 /
// TEST-ADAPTER-NO-SQL / TEST-SQLSHAPE-1）。
//
// # 为什么必须执行而不是比对字符串
//
// 旧有的「SQL 形状测试」只做 `strings.Contains`：它能发现「语句里少了某列」，
// 但发现不了两类更危险、且更常见的静默错乱：
//
//  1. **扫描目标漂移**：SQL 列顺序改了而 rows.Scan 的参数顺序没改——
//     `remaining_cents` 被读进 `amount_cents`，余额/库存无损但金额全错；
//  2. **参数顺序漂移**：`UPDATE … SET remaining = ? WHERE id = ? AND remaining = ?`
//     的参数错位，CAS 失效（并发扣款各自成功）。
//
// 这里通过 sqlmock 提供**有序断言**（ExpectQuery/ExpectExec + WithArgs）与
// **可控结果集**（NewRows），同时钉死「语句文本 + 参数顺序 + 扫描目标」三者一致。
//
// # 为什么用 sqlmock 而不是真实 MySQL
//
// 真实库需要 Docker/常驻实例（ADR-011 当前不可用），而这里的断言对象是**接缝**
// （适配器 ↔ database/sql），不是 MySQL 自身语义。真库集成测试仍在
// integration_test.go（`-tags integration`）保留，两者互补。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 匹配器与构造 ──────────────────────────────────────────────────────

// fragmentMatcher 按「空白归一后的子串」匹配 SQL。
//
// sqlmock 默认的 regexp 匹配要转义 `?` 与括号，断言写起来与 SQL 本身一样脆；
// 子串匹配保留了「语句必须包含这段」的强度，又把格式差异（换行/缩进）排除。
type fragmentMatcher struct{}

func (fragmentMatcher) Match(expectedSQL, actualSQL string) error {
	// 去掉全部空白：手写 SQL 的缩进/换行/逗号后空格各不相同，
	// 但「列清单与占位符」的字符序列才是真正要钉死的东西。
	norm := func(s string) string {
		return strings.Join(strings.Fields(s), "")
	}
	if strings.Contains(norm(actualSQL), norm(expectedSQL)) {
		return nil
	}
	return fmt.Errorf("SQL 不匹配\n期望包含: %s\n实际:     %s", norm(expectedSQL), norm(actualSQL))
}

// newMockDB 返回一个 sqlmock 连接池；调用方用 mock.ExpectationsWereMet 校验。
func newMockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}

// mustMet 在用例末尾核对所有期望都被消费（顺序 + 参数 + 次数）。
func mustMet(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

var testTime = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

// TestSQLPendingRestoreListReturnsRef 钉死「滞留回补列表必须带出 ref」（C-8）。
//
// ReplayPending 用 ref 调 Restore；列表若不含 ref，队列里每条都会被判
// 「数据非法」而永远无法重放。列顺序：id, invoice_id, user_id, amount_cents,
// ref, last_error, created_at。
func TestSQLPendingRestoreListReturnsRef(t *testing.T) {
	db, mock := newMockDB(t)
	store := &FinancePendingRestoreStore{db: db, q: dbgen.New(db)}

	mock.ExpectQuery("FROM finance_pending_restores").
		WithArgs(int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "invoice_id", "user_id", "amount_cents", "ref", "last_error", "created_at",
		}).AddRow(uint64(7), uint64(900), uint64(42), int64(5000), "DEDUCT-REF-7", "回补超时", testTime))

	list, err := store.ListPending(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListPending: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(list))
	}
	if list[0].Ref != "DEDUCT-REF-7" {
		t.Fatalf("ListPending 必须透传 ref（否则无法重放），实际 %q", list[0].Ref)
	}
	if list[0].AmountCents != 5000 || list[0].UserID != 42 {
		t.Fatalf("字段错位：%+v", list[0])
	}
	mustMet(t, mock)
}

// ── FinanceAccountRepo ───────────────────────────────────────────────

// TestSQLFinanceAccountGetByUser 钉死账户读取的列顺序与映射。
func TestSQLFinanceAccountGetByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewFinanceAccountRepo(db)
	if err != nil {
		t.Fatal(err)
	}

	mock.ExpectQuery("SELECT id, user_id, currency, available_cents, frozen_cents, version, created_at, updated_at FROM finance_accounts WHERE user_id = ? AND currency = ?").
		WithArgs(uint64(508), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "currency", "available_cents", "frozen_cents", "version",
			"created_at", "updated_at",
		}).AddRow(uint64(42), uint64(508), "CNY", int64(12345), int64(7), uint64(3), testTime, testTime))

	acc, err := repo.GetByUser(context.Background(), 508, finance.CurrencyCNY)
	if err != nil {
		t.Fatalf("GetByUser: %v", err)
	}
	// 每个字段都必须来自**对应列**：列顺序漂移会在这里立刻变红。
	if acc.ID != 42 || acc.UserID != 508 || acc.Currency != finance.CurrencyCNY ||
		acc.AvailableCents != 12345 || acc.FrozenCents != 7 || acc.Version != 3 {
		t.Fatalf("账户映射错误（扫描顺序漂移？）: %+v", acc)
	}
	mustMet(t, mock)
}

// TestSQLFinanceAccountGetByUserNotFound sql.ErrNoRows 必须翻译成域哨兵。
func TestSQLFinanceAccountGetByUserNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceAccountRepoMust(t, db)

	mock.ExpectQuery("FROM finance_accounts WHERE user_id = ? AND currency = ?").
		WithArgs(uint64(9), "CNY").
		WillReturnError(sql.ErrNoRows)

	_, err := repo.GetByUser(context.Background(), 9, finance.CurrencyCNY)
	if !errors.Is(err, finance.ErrAccountNotFound) {
		t.Fatalf("应返回 ErrAccountNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLFinanceAccountGetForUpdateUsesRowLock 行锁读必须带 FOR UPDATE。
//
// 若语句丢了 FOR UPDATE，并发扣款会各自读到同一份余额；
// 这种退化在字符串测试里只有「是否包含 FOR UPDATE」一条断言，这里连参数
// 顺序一起钉死。
func TestSQLFinanceAccountGetForUpdateUsesRowLock(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceAccountRepoMust(t, db)

	mock.ExpectQuery("FROM finance_accounts WHERE user_id = ? AND currency = ? FOR UPDATE").
		WithArgs(uint64(508), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "currency", "available_cents", "frozen_cents", "version",
			"created_at", "updated_at",
		}).AddRow(uint64(42), uint64(508), "CNY", int64(500), int64(0), uint64(9), testTime, testTime))

	acc, err := repo.GetForUpdate(context.Background(), 508, finance.CurrencyCNY)
	if err != nil {
		t.Fatalf("GetForUpdate: %v", err)
	}
	if acc.AvailableCents != 500 || acc.Version != 9 {
		t.Fatalf("行锁读映射错误: %+v", acc)
	}
	mustMet(t, mock)
}

// TestSQLFinanceAccountUpdateWithVersionArgs **CAS 参数顺序**：
// SET available、SET frozen、WHERE id、WHERE version(=new-1)。
func TestSQLFinanceAccountUpdateWithVersionArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceAccountRepoMust(t, db)

	mock.ExpectExec("UPDATE finance_accounts SET available_cents = ?, frozen_cents = ?, version = version + 1 WHERE id = ? AND version = ?").
		WithArgs(int64(7000), int64(0), uint64(42), uint64(4)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	affected, err := repo.UpdateWithVersion(context.Background(), &finance.Account{
		ID: 42, AvailableCents: 7000, FrozenCents: 0, Version: 5, // 域已自增；CAS 期望 4
	})
	if err != nil {
		t.Fatalf("UpdateWithVersion: %v", err)
	}
	if affected != 1 {
		t.Fatalf("受影响行数 = %d，期望 1", affected)
	}
	mustMet(t, mock)
}

// TestSQLFinanceAccountUpdateWithVersionConflict 0 行受影响必须原样返回 0（不是错误）。
func TestSQLFinanceAccountUpdateWithVersionConflict(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceAccountRepoMust(t, db)

	mock.ExpectExec("UPDATE finance_accounts SET available_cents = ?").
		WithArgs(int64(0), int64(0), uint64(1), uint64(0)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	affected, err := repo.UpdateWithVersion(context.Background(), &finance.Account{ID: 1, Version: 1})
	if err != nil || affected != 0 {
		t.Fatalf("CAS 冲突应返回 (0, nil)，实际 (%d, %v)", affected, err)
	}
	mustMet(t, mock)
}

// TestSQLFinanceAccountCreateInsertThenReadBack 开户必须「INSERT IGNORE + 回读」。
func TestSQLFinanceAccountCreateInsertThenReadBack(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceAccountRepoMust(t, db)

	mock.ExpectExec("INSERT IGNORE INTO finance_accounts (user_id, currency, available_cents, frozen_cents, version) VALUES (?, ?, 0, 0, 0)").
		WithArgs(uint64(508), "CNY").
		WillReturnResult(sqlmock.NewResult(0, 0)) // 撞键被忽略 = 0 行，仍要回读
	mock.ExpectQuery("FROM finance_accounts WHERE user_id = ? AND currency = ?").
		WithArgs(uint64(508), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "currency", "available_cents", "frozen_cents", "version",
			"created_at", "updated_at",
		}).AddRow(uint64(77), uint64(508), "CNY", int64(0), int64(0), uint64(0), testTime, testTime))

	acc, err := repo.Create(context.Background(), 508, finance.CurrencyCNY)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if acc.ID != 77 {
		t.Fatalf("必须回读库里的自增 ID，实际 %d", acc.ID)
	}
	mustMet(t, mock)
}

// TestSQLFinanceAccountInTxCommits 事务内查询必须走事务连接，成功则提交。
func TestSQLFinanceAccountInTxCommits(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceAccountRepoMust(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM finance_accounts WHERE user_id = ? AND currency = ?").
		WithArgs(uint64(508), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "currency", "available_cents", "frozen_cents", "version",
			"created_at", "updated_at",
		}).AddRow(uint64(42), uint64(508), "CNY", int64(9000), int64(0), uint64(1), testTime, testTime))
	mock.ExpectCommit()

	err := repo.InTx(context.Background(), func(ctx context.Context) error {
		if scopeFrom(ctx) == nil {
			t.Fatal("事务内必须挂上 txScope（否则行锁立即释放）")
		}
		acc, gerr := repo.queries(ctx).GetAccountByUser(ctx, dbgen.GetAccountByUserParams{
			UserID: 508, Currency: "CNY",
		})
		if gerr != nil {
			return gerr
		}
		if acc.AvailableCents != 9000 {
			t.Fatalf("事务内读到的余额 = %d，期望 9000", acc.AvailableCents)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("InTx: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLFinanceAccountInTxRollsBack 回调出错必须回滚并保留原始错误。
func TestSQLFinanceAccountInTxRollsBack(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceAccountRepoMust(t, db)

	boom := errors.New("回调失败")
	mock.ExpectBegin()
	mock.ExpectRollback()

	err := repo.InTx(context.Background(), func(context.Context) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("应返回回调错误，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── FinanceLedgerRepo ────────────────────────────────────────────────

// TestSQLLedgerInsertArgsAndMapping 台账插入的**参数顺序**必须与列顺序一致。
//
// 任何一位错位（例如 source_id 与 origin_id 互换）都会让「这笔钱来自哪张单」
// 永久失真，而旧测试只断言 SQL 文本里有 account_id。
func TestSQLLedgerInsertArgsAndMapping(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLedgerRepoMust(t, db)

	accountID := uint64(42)
	sourceID := uint64(9001)
	mock.ExpectExec("INSERT INTO finance_ledger_entries (entry_no, account_id, user_id, account_type, event_type, change_cents, balance_after_cents, currency, source_type, source_id, origin_type, origin_id, funding_lot_id, operator_type, operator_id, operator_name, remark, trace_id) VALUES").
		WithArgs(
			"FL20261118120000000ABCDEF", // entry_no
			accountID,                   // account_id
			uint64(508),                 // user_id
			"cash",                      // account_type
			"consumption",               // event_type
			int64(-1000),                // change_cents
			int64(9000),                 // balance_after_cents
			"CNY",                       // currency
			"billing_invoice_payment",   // source_type
			sourceID,                    // source_id
			nil,                         // origin_type
			nil,                         // origin_id
			nil,                         // funding_lot_id
			"system",                    // operator_type
			nil,                         // operator_id
			nil,                         // operator_name
			"",                          // remark
			nil,                         // trace_id
		).
		WillReturnResult(sqlmock.NewResult(901, 1))

	id, err := repo.Insert(context.Background(), &finance.LedgerEntry{
		EntryNo:           "FL20261118120000000ABCDEF",
		AccountID:         &accountID,
		UserID:            508,
		AccountType:       finance.AccountTypeCash,
		EventType:         finance.EventConsumption,
		ChangeCents:       -1000,
		BalanceAfterCents: 9000,
		Currency:          finance.CurrencyCNY,
		SourceType:        "billing_invoice_payment",
		SourceID:          &sourceID,
		OperatorType:      "system",
	})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id != 901 {
		t.Fatalf("LastInsertId = %d，期望 901", id)
	}
	mustMet(t, mock)
}

// TestSQLLedgerLastBalanceOrdering 读取上一笔余额必须按 id 倒序。
func TestSQLLedgerLastBalanceOrdering(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLedgerRepoMust(t, db)

	mock.ExpectQuery("SELECT balance_after_cents FROM finance_ledger_entries WHERE account_id = ? AND currency = ? ORDER BY id DESC LIMIT 1").
		WithArgs(uint64(42), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{"balance_after_cents"}).AddRow(int64(9000)))

	got, ok, err := repo.LastBalance(context.Background(), 42, finance.CurrencyCNY)
	if err != nil || !ok || got != 9000 {
		t.Fatalf("LastBalance = (%d, %v, %v)，期望 (9000, true, nil)", got, ok, err)
	}
	mustMet(t, mock)
}

// ── FinanceLotRepo ───────────────────────────────────────────────────

// TestSQLLotInsertArgs 批次插入的列顺序（金额与剩余相邻，最容易互换）。
func TestSQLLotInsertArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLotRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_funding_lots (lot_no, account_id, user_id, entry_id, source_type, source_id, origin_type, origin_id, amount_cents, remaining_cents, data_quality) VALUES").
		WithArgs(
			"LT20261118120000000ABCDEF",
			uint64(42), uint64(508), uint64(901),
			nil, nil, nil, nil,
			int64(10000), int64(7000), "normal",
		).
		WillReturnResult(sqlmock.NewResult(7, 1))

	id, err := repo.Insert(context.Background(), &finance.FundingLot{
		LotNo: "LT20261118120000000ABCDEF", AccountID: 42, UserID: 508, EntryID: 901,
		AmountCents: 10000, RemainingCents: 7000, DataQuality: finance.DataQualityNormal,
	})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id != 7 {
		t.Fatalf("批次 ID = %d，期望 7", id)
	}
	mustMet(t, mock)
}

// TestSQLLotInsertDuplicateEntry 1062 必须落到具体唯一键（entry vs lot_no）。
func TestSQLLotInsertDuplicateEntry(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLotRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_funding_lots").
		WillReturnError(&mysql.MySQLError{
			Number: 1062, Message: "Duplicate entry '901' for key 'finance_funding_lots.uk_entry'",
		})

	_, err := repo.Insert(context.Background(), &finance.FundingLot{
		LotNo: "LT-1", AccountID: 42, UserID: 508, EntryID: 901,
		AmountCents: 100, RemainingCents: 100, DataQuality: finance.DataQualityNormal,
	})
	if !errors.Is(err, ErrFundingLotEntryTaken) {
		t.Fatalf("应识别为 entry_id 唯一键冲突，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLLotListForFIFOScanOrder 13 列的顺序必须与 rows.Scan 一一对应。
//
// 这是「列顺序漂移」最典型的受害者：amount_cents 与 remaining_cents 相邻，
// 一旦互换，FIFO 会按「剩余」判断金额，扣款结果全错但类型检查全通过。
func TestSQLLotListForFIFOScanOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLotRepoMust(t, db)

	rows := sqlmock.NewRows([]string{
		"id", "lot_no", "account_id", "user_id", "entry_id",
		"source_type", "source_id", "origin_type", "origin_id",
		"amount_cents", "remaining_cents", "data_quality", "created_at",
	}).AddRow(
		uint64(7), "LT-7", uint64(42), uint64(508), uint64(901),
		"recharge", int64(9001), nil, nil,
		int64(10000), int64(6000), "normal", testTime,
	)
	mock.ExpectQuery("FROM finance_funding_lots WHERE account_id = ? AND remaining_cents > 0 ORDER BY id ASC FOR UPDATE").
		WithArgs(uint64(42)).
		WillReturnRows(rows)

	lots, err := repo.ListForFIFO(context.Background(), 42)
	if err != nil {
		t.Fatalf("ListForFIFO: %v", err)
	}
	if len(lots) != 1 {
		t.Fatalf("批次条数 = %d，期望 1", len(lots))
	}
	lot := lots[0]
	if lot.ID != 7 || lot.LotNo != "LT-7" || lot.AccountID != 42 || lot.UserID != 508 || lot.EntryID != 901 {
		t.Fatalf("主键区映射错误: %+v", lot)
	}
	if lot.AmountCents != 10000 || lot.RemainingCents != 6000 {
		t.Fatalf("金额区映射错误（amount/remaining 疑似互换）: amount=%d remaining=%d",
			lot.AmountCents, lot.RemainingCents)
	}
	if lot.SourceType != "recharge" || lot.SourceID == nil || *lot.SourceID != 9001 {
		t.Fatalf("来源区映射错误: %+v", lot)
	}
	if lot.OriginID != nil {
		t.Fatalf("NULL origin_id 必须映射为 nil，实际 %v", *lot.OriginID)
	}
	if lot.DataQuality != finance.DataQualityNormal || !lot.CreatedAt.Equal(testTime) {
		t.Fatalf("数据质量/时间映射错误: %+v", lot)
	}
	mustMet(t, mock)
}

// TestSQLLotUpdateRemainingArgs **CAS 参数顺序**：new、id、expected。
func TestSQLLotUpdateRemainingArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLotRepoMust(t, db)

	// 参数顺序若写成 (id, expected, new) 会更新到错误的行——这里钉死顺序。
	mock.ExpectExec("UPDATE finance_funding_lots SET remaining_cents = ? WHERE id = ? AND remaining_cents = ?").
		WithArgs(int64(7000), uint64(7), int64(10000)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	affected, err := repo.UpdateRemaining(context.Background(), 7, 10000, 7000)
	if err != nil || affected != 1 {
		t.Fatalf("UpdateRemaining = (%d, %v)，期望 (1, nil)", affected, err)
	}
	mustMet(t, mock)
}

// ── FinanceConsumptionRepo ───────────────────────────────────────────

// TestSQLConsumptionInsertArgs 消费映射的列顺序（血缘证据）。
func TestSQLConsumptionInsertArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceConsumptionRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_consumptions (account_id, user_id, lot_id, entry_id, source_type, source_id, amount_cents, restored_cents, refunded_cents, restored_entry_id) VALUES").
		WithArgs(uint64(42), uint64(508), uint64(7), uint64(901),
			"billing_invoice_payment", nil, int64(3000), int64(0), int64(0), nil).
		WillReturnResult(sqlmock.NewResult(11, 1))

	id, err := repo.Insert(context.Background(), &finance.Consumption{
		AccountID: 42, UserID: 508, LotID: 7, EntryID: 901,
		SourceType: "billing_invoice_payment", AmountCents: 3000,
	})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id != 11 {
		t.Fatalf("映射 ID = %d，期望 11", id)
	}
	mustMet(t, mock)
}

// ── BillingInvoiceRepo ───────────────────────────────────────────────

// billingInvoiceTestRow 返回与 billingInvoiceColumns 同序的 25 列。
func billingInvoiceTestRow() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "invoice_no", "user_id", "order_id", "origin_invoice_id", "product_id",
		"type", "status", "currency", "billing_cycle", "quantity",
		"amount_cents", "discount_cents", "member_discount_cents",
		"payable_cents", "paid_cents", "refund_cents",
		"due_at", "paid_at", "cancelled_at",
		"fulfillment_pending", "requires_refund", "requires_refund_state",
		"created_at", "updated_at",
	}).AddRow(
		uint64(5), "INV-5", uint64(508), int64(3), nil, int64(9),
		"new", "paid", "CNY", "monthly", int64(2),
		int64(12000), int64(1000), int64(500),
		int64(10500), int64(9800), int64(2000),
		nil, testTime, nil,
		true, true, "flagged",
		testTime, testTime,
	)
}

// TestSQLBillingInvoiceGetScanOrder 账单的 25 列扫描顺序。
//
// 金额列有 6 个相邻且都是 int64：错位不会类型报错，只会算错钱。
func TestSQLBillingInvoiceGetScanOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingInvoiceRepoMust(t, db)

	mock.ExpectQuery("SELECT id, invoice_no, user_id, order_id, origin_invoice_id, product_id, type, status, currency, billing_cycle, quantity, amount_cents, discount_cents, member_discount_cents, payable_cents, paid_cents, refund_cents, due_at, paid_at, cancelled_at, fulfillment_pending, requires_refund, requires_refund_state, created_at, updated_at FROM billing_invoices WHERE id = ?").
		WithArgs(uint64(5)).
		WillReturnRows(billingInvoiceTestRow())

	inv, err := repo.Get(context.Background(), 5)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if inv.OrderID == nil || *inv.OrderID != 3 {
		t.Fatalf("order_id 映射错误: %v", inv.OrderID)
	}
	if inv.AmountCents != 12000 || inv.DiscountCents != 1000 || inv.MemberDiscountCents != 500 {
		t.Fatalf("价类金额映射错误: %+v", inv)
	}
	if inv.PayableCents != 10500 || inv.PaidCents != 9800 || inv.RefundCents != 2000 {
		t.Fatalf("资金列映射错误（payable/paid/refund 疑似错位）: %+v", inv)
	}
	if inv.BillingCycle != "monthly" || inv.Quantity != 2 || !inv.FulfillmentPending || !inv.RequiresRefund {
		t.Fatalf("周期/数量/标记映射错误: %+v", inv)
	}
	if inv.RequiresRefundState != billing.RefundStateFlagged {
		t.Fatalf("退款状态 = %q，期望 flagged", inv.RequiresRefundState)
	}
	if inv.PaidAt == nil || !inv.PaidAt.Equal(testTime) {
		t.Fatalf("paid_at 映射错误: %v", inv.PaidAt)
	}
	mustMet(t, mock)
}

// TestSQLBillingInvoiceMarkPaidCASArgs 置付的 CAS 参数顺序与订单同步。
func TestSQLBillingInvoiceMarkPaidCASArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingInvoiceRepoMust(t, db)

	mock.ExpectExec("UPDATE billing_invoices SET paid_cents = ?, paid_at = ?, status = 'paid' WHERE id = ? AND status = 'unpaid'").
		WithArgs(int64(10500), testTime, uint64(5)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// 订单同步：paid_cents 从账单聚合，CAS 只推进 pending 订单。
	mock.ExpectExec("UPDATE billing_orders o JOIN billing_invoices i ON i.order_id = o.id SET o.status = 'paid'").
		WithArgs(testTime, uint64(5)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.MarkPaid(context.Background(), 5, 10500, testTime); err != nil {
		t.Fatalf("MarkPaid: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLBillingInvoiceMarkPaidConflict 0 行受影响 = 并发推进，必须报错。
func TestSQLBillingInvoiceMarkPaidConflict(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingInvoiceRepoMust(t, db)

	mock.ExpectExec("UPDATE billing_invoices SET paid_cents = ?").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err := repo.MarkPaid(context.Background(), 5, 10500, testTime)
	if err == nil || !strings.Contains(err.Error(), "unpaid") {
		t.Fatalf("CAS 冲突必须报错并说明状态前提，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLBillingInvoiceGetForUpdateRequiresTx 无事务作用域必须 fail-closed，且不发 SQL。
func TestSQLBillingInvoiceGetForUpdateRequiresTx(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingInvoiceRepoMust(t, db)

	if _, err := repo.GetForUpdate(context.Background(), 5); err == nil {
		t.Fatal("事务外调用 GetForUpdate 必须报错（否则行锁立即释放）")
	}
	mustMet(t, mock) // 没有任何 SQL 期望被消费

	// 事务内：必须带 FOR UPDATE 执行。
	ctx := withTxScope(context.Background(), &txScope{})
	mock.ExpectQuery("FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(5)).
		WillReturnRows(billingInvoiceTestRow())
	if _, err := repo.GetForUpdate(ctx, 5); err != nil {
		t.Fatalf("事务内 GetForUpdate: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLBillingInvoiceInsertArgs 账单插入的参数顺序。
//
// 24 个参数里包含 3 个可空 ID、1 个周期、3 个金额、3 个可空时间与 2 个布尔，
// 任何一位错位都可能被 DB 的宽松类型转换吞掉（例如把 0/1 写进别的整数列）。
func TestSQLBillingInvoiceInsertArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingInvoiceRepoMust(t, db)

	orderID := uint64(3)
	productID := uint64(9)
	mock.ExpectExec("INSERT INTO billing_invoices (invoice_no, user_id, order_id, origin_invoice_id, product_id, type, status, currency, billing_cycle, quantity, amount_cents, discount_cents, member_discount_cents, payable_cents, paid_cents, refund_cents, due_at, paid_at, cancelled_at, fulfillment_pending, requires_refund, requires_refund_state, created_at, updated_at) VALUES").
		WithArgs(
			"INV-Y", uint64(508), orderID, nil, productID,
			"new", "unpaid", "CNY", "monthly", uint32(2),
			int64(12000), int64(1000), int64(500),
			int64(10500), int64(0), int64(0),
			nil, nil, nil,
			uint8(0), uint8(0), "none",
			testTime, testTime,
		).
		WillReturnResult(sqlmock.NewResult(88, 1))

	inv := &billing.Invoice{
		InvoiceNo: "INV-Y", UserID: 508, OrderID: &orderID, ProductID: &productID,
		Type: "new", Status: billing.InvoiceUnpaid, Currency: "CNY",
		BillingCycle: "monthly", Quantity: 2,
		AmountCents: 12000, DiscountCents: 1000, MemberDiscountCents: 500,
		PayableCents: 10500,
		CreatedAt:    testTime, UpdatedAt: testTime,
	}
	id, err := repo.Insert(context.Background(), inv)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id != 88 || inv.ID != 88 {
		t.Fatalf("账单 ID = %d / 回填 %d，期望 88", id, inv.ID)
	}
	mustMet(t, mock)
}

// ── BillingPaymentRepo ───────────────────────────────────────────────

// TestSQLBillingPaymentInsertArgs 支付记录写入的参数顺序（payment_no 随机）。
func TestSQLBillingPaymentInsertArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingPaymentRepoMust(t, db)

	mock.ExpectExec("INSERT INTO billing_payments (payment_no, out_trade_no, user_id, invoice_id, gateway_key, payment_type, amount_cents, currency, status, gateway_trade_no, paid_at) VALUES").
		WithArgs(
			sqlmock.AnyArg(), // payment_no 由适配器生成（不可预测）
			sqlmock.AnyArg(), // out_trade_no 与 payment_no 同值（回调反查键）
			uint64(508),      // user_id
			uint64(5),        // invoice_id
			"alipay",         // gateway_key（空时退回通道）
			"alipay",         // payment_type（通道快照）
			int64(10500),     // amount_cents
			"CNY",            // currency
			"succeeded",      // status
			"GW-TRADE-1",     // gateway_trade_no
			testTime,         // paid_at
		).
		WillReturnResult(sqlmock.NewResult(12, 1))

	p := &billing.Payment{
		InvoiceID: 5, UserID: 508, Channel: billing.ChannelAlipay,
		Status: billing.PaymentSucceeded, AmountCents: 10500, Currency: "CNY",
		GatewayTradeNo: "GW-TRADE-1", PaidAt: &testTime,
	}
	id, err := repo.Insert(context.Background(), p)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id != 12 || p.ID != 12 {
		t.Fatalf("支付 ID = %d，期望 12", id)
	}
	mustMet(t, mock)
}

// TestSQLBillingPaymentGetScanOrder 支付行 12 列扫描（含 payment_no）。
func TestSQLBillingPaymentGetScanOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingPaymentRepoMust(t, db)

	mock.ExpectQuery("SELECT id, payment_no, user_id, invoice_id, gateway_key, payment_type, amount_cents, currency, status, gateway_trade_no, paid_at, created_at FROM billing_payments WHERE id = ?").
		WithArgs(uint64(12)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "payment_no", "user_id", "invoice_id", "gateway_key", "payment_type", "amount_cents",
			"currency", "status", "gateway_trade_no", "paid_at", "created_at",
		}).AddRow(uint64(12), "PY20260101000000ABCDEF01", uint64(508), int64(5), "alipay_f2f", "alipay",
			int64(10500), "CNY", "cancelled", "GW-1", nil, testTime))

	p, err := repo.GetByID(context.Background(), 12)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if p == nil || p.InvoiceID != 5 || p.AmountCents != 10500 {
		t.Fatalf("支付映射错误: %+v", p)
	}
	// payment_no 必须读回：查询端点要返回 spec 的必填字段。
	if p.PaymentNo != "PY20260101000000ABCDEF01" {
		t.Fatalf("payment_no 未读回，实际 %q", p.PaymentNo)
	}
	// cancelled 必须映射回 failed（域模型没有 cancelled）。
	if p.Status != billing.PaymentFailed {
		t.Fatalf("库内 cancelled 应映射为 failed，实际 %q", p.Status)
	}
	if p.Channel != billing.ChannelAlipay || p.GatewayKey != "alipay_f2f" {
		t.Fatalf("通道/网关标识映射错误: channel=%q key=%q", p.Channel, p.GatewayKey)
	}
	mustMet(t, mock)
}

// TestSQLBillingPaymentGetByIDNotFound 契约：不存在返回 (nil, nil)。
func TestSQLBillingPaymentGetByIDNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingPaymentRepoMust(t, db)

	mock.ExpectQuery("FROM billing_payments WHERE id = ?").WithArgs(uint64(404)).WillReturnError(sql.ErrNoRows)
	p, err := repo.GetByID(context.Background(), 404)
	if err != nil || p != nil {
		t.Fatalf("不存在时应返回 (nil, nil)，实际 (%v, %v)", p, err)
	}
	mustMet(t, mock)
}

// ── 退款：资金结算走真实编排 + billing 侧 SQL 被执行 ─────────────────

// smRefundRepo 是 finance.RefundRepository 的内存替身（仅本文件使用）。
type smRefundRepo struct{ nextID uint64 }

func (r *smRefundRepo) Insert(context.Context, *finance.Refund) (uint64, error) {
	if r.nextID == 0 {
		r.nextID = 501
	}
	return r.nextID, nil
}
func (r *smRefundRepo) InsertAllocation(context.Context, *finance.RefundAllocation) (uint64, error) {
	return 1, nil
}
func (r *smRefundRepo) SumAllocated(context.Context, uint64) (int64, error)          { return 0, nil }
func (r *smRefundRepo) SumRefundedForInvoice(context.Context, uint64) (int64, error) { return 0, nil }

// smRevoker 是无副作用的权益回收替身（本用例只关心资金与账单 SQL）。
type smRevoker struct{ calls int }

func (r *smRevoker) RevokeForInvoice(context.Context, uint64, string) error {
	r.calls++
	return nil
}

// newSQLRefundAdapter 用 sqlmock 的 DB 装配**真实**的 RefundSettlementAdapter：
// 资金侧用 finance 的真实服务（内存仓储），账单侧执行 sqlmock 上的 SQL。
func newSQLRefundAdapter(t *testing.T) (*RefundSettlementAdapter, *bridgeTestLedger, sqlmock.Sqlmock, *smRevoker) {
	t.Helper()
	db, mock := newMockDB(t)

	accts := newBridgeTestAccounts()
	acctSvc, err := finance.NewAccountService(accts)
	if err != nil {
		t.Fatal(err)
	}
	ledgerRepo := newBridgeTestLedger()
	ledgerSvc, err := finance.NewLedgerService(ledgerRepo, func() time.Time { return testTime })
	if err != nil {
		t.Fatal(err)
	}
	lotsSvc, err := finance.NewLotService(newBridgeTestLots(), &bridgeTestCons{}, func() time.Time { return testTime })
	if err != nil {
		t.Fatal(err)
	}
	revoker := &smRevoker{}
	refundSvc, err := finance.NewRefundService(&smRefundRepo{}, revoker, func() time.Time { return testTime })
	if err != nil {
		t.Fatal(err)
	}
	settlement, err := finance.NewRefundSettlement(refundSvc, acctSvc, ledgerSvc, lotsSvc)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewBillingTxRunner(db)
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewRefundSettlementAdapter(db, settlement, runner)
	if err != nil {
		t.Fatal(err)
	}
	return a, ledgerRepo, mock, revoker
}

// TestSQLRefundSettlementEndToEnd 退款全链路：账单行锁 → 资金结算 →
// 账单/订单 CAS，全部 SQL 真正执行。
//
// 这是审计 FIN-TEST-1 指出的「RefundSettlementAdapter 全 0%」的直接补测：
// 它同时证明「退款单 + 余额 + 台账 + 批次」确实发生在同一事务内。
func TestSQLRefundSettlementEndToEnd(t *testing.T) {
	a, ledger, mock, revoker := newSQLRefundAdapter(t)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, user_id, status, payable_cents, paid_cents, refund_cents, requires_refund_state FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "status", "payable_cents", "paid_cents",
			"refund_cents", "requires_refund_state",
		}).AddRow(uint64(5), uint64(508), "paid", int64(10000), int64(10000), int64(0), "flagged"))
	mock.ExpectExec("UPDATE billing_invoices SET status = 'refunded', refund_cents = refund_cents + ?, refunded_at = UTC_TIMESTAMP(3), updated_at = UTC_TIMESTAMP(3) WHERE id = ? AND status = 'paid'").
		WithArgs(int64(2000), uint64(5)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE billing_orders o JOIN billing_invoices i ON i.order_id = o.id SET o.status = 'refunded'").
		WithArgs(uint64(5)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE billing_invoices SET requires_refund_state = 'resolved'").
		WithArgs("客户申请退款", uint64(5), "flagged").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	id, err := a.InsertRefund(context.Background(), &billing.RefundRecord{
		InvoiceID:                5,
		AmountCents:              2000,
		Reason:                   "客户申请退款",
		IdempotencyKey:           "idem-refund-1",
		MarkInvoiceRefunded:      true,
		ClearRequiresRefundState: true,
	})
	if err != nil {
		t.Fatalf("InsertRefund: %v", err)
	}
	if id != 501 {
		t.Fatalf("退款单 ID = %d，期望 501", id)
	}
	if revoker.calls != 1 {
		t.Fatalf("退款前必须回收权益 1 次，实际 %d", revoker.calls)
	}
	// 资金侧：余额 +2000、一条 refund_credit 台账（cash 行必须带 account_id）。
	entries := ledger.all()
	if len(entries) != 1 {
		t.Fatalf("退款应写 1 条台账，实际 %d", len(entries))
	}
	e := entries[0]
	if e.EventType != finance.EventRefundCredit || e.ChangeCents != 2000 {
		t.Fatalf("退款台账事件/金额错误: %+v", e)
	}
	if e.AccountID == nil || *e.AccountID != bridgeTestAccountID {
		t.Fatalf("退款台账必须带 account_id=%d，实际 %v", bridgeTestAccountID, e.AccountID)
	}
	if e.SourceID == nil || *e.SourceID != 501 {
		t.Fatalf("退款台账的 source_id 必须指向退款单 501，实际 %v", e.SourceID)
	}
	mustMet(t, mock)
}

// TestSQLRefundSettlementRollsBackOnStateConflict 账单 CAS 0 行必须整笔回滚。
//
// 若这里不报错，就会出现「钱退了、账单仍是 paid」——履约逻辑会再次开通。
func TestSQLRefundSettlementRollsBackOnStateConflict(t *testing.T) {
	a, _, mock, _ := newSQLRefundAdapter(t)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "status", "payable_cents", "paid_cents",
			"refund_cents", "requires_refund_state",
		}).AddRow(uint64(5), uint64(508), "paid", int64(10000), int64(10000), int64(0), "none"))
	mock.ExpectExec("UPDATE billing_invoices SET status = 'refunded'").
		WithArgs(int64(2000), uint64(5)).
		WillReturnResult(sqlmock.NewResult(0, 0)) // 已被并发推进
	mock.ExpectRollback()

	_, err := a.InsertRefund(context.Background(), &billing.RefundRecord{
		InvoiceID:           5,
		AmountCents:         2000,
		Reason:              "并发退款",
		IdempotencyKey:      "idem-refund-2",
		MarkInvoiceRefunded: true,
	})
	if err == nil {
		t.Fatal("账单 CAS 失败必须回滚并报错")
	}
	if got := errs.As(err); got == nil || got.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("错误码应为 FIN_CONCURRENT_MODIFIED，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLRefundSumRefunded NULL 聚合必须翻译成 0（不是错误）。
func TestSQLRefundSumRefunded(t *testing.T) {
	db, mock := newMockDB(t)
	a, err := NewRefundSettlementAdapter(db, &finance.RefundSettlement{}, runnerStub{})
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("SELECT COALESCE(SUM(amount_cents), 0) FROM finance_refunds WHERE invoice_id = ? AND status = 'completed'").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"sum"}).AddRow(nil))

	sum, err := a.SumRefundedForInvoice(context.Background(), 5)
	if err != nil || sum != 0 {
		t.Fatalf("SumRefundedForInvoice = (%d, %v)，期望 (0, nil)", sum, err)
	}
	mustMet(t, mock)
}

// runnerStub 是仅用于构造校验的 TxRunner（本用例不触发事务）。
type runnerStub struct{}

func (runnerStub) RunInTx(context.Context, func(context.Context) error) error { return nil }

// ── BalanceBridge 走真实 SQL 适配器 ──────────────────────────────────

// TestSQLBalanceBridgeDeductAndRestore 余额扣款/回补的真实 SQL 全链路：
// 行锁读账户 → CAS 更新余额 → 写台账 → 扣批次 → 写消费映射；
// 回补对称：+余额 → refund_credit 台账 → 建批次。
//
// 旧测试用的是内存替身，永远看不到「金额写进哪一列」。这里同时钉死
// SQL 参数顺序与事务提交。
func TestSQLBalanceBridgeDeductAndRestore(t *testing.T) {
	db, mock := newMockDB(t)

	acctRepo, err := NewFinanceAccountRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := finance.NewAccountService(acctRepo)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := finance.NewLedgerService(newFinanceLedgerRepoMust(t, db), func() time.Time { return testTime })
	if err != nil {
		t.Fatal(err)
	}
	lotRepo, err := NewFinanceLotRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	consRepo, err := NewFinanceConsumptionRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	lots, err := finance.NewLotService(lotRepo, consRepo, func() time.Time { return testTime })
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := finance.NewDebitLotRecorder(lots, false)
	if err != nil {
		t.Fatal(err)
	}
	// 回补凭据用内存 store：本用例验证的是账户/台账/批次 SQL 的形状，
	// 不是 finance_deduct_refs 表（那条由 TestSQLPendingRestoreListReturnsRef
	// 与 deduct_refs 自身的查询覆盖）。用真实 DB store 会让本用例多出一堆
	// 与主题无关的 ref 表期望。
	bridge, err := newBalanceBridge(newMemDeductRefStore(), accounts, ledger, recorder)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewBillingTxRunner(db)
	if err != nil {
		t.Fatal(err)
	}

	accountRows := sqlmock.NewRows([]string{
		"id", "user_id", "currency", "available_cents", "frozen_cents", "version",
		"created_at", "updated_at",
	})

	// ── 扣款 3000 ──
	mock.ExpectBegin()
	mock.ExpectQuery("FROM finance_accounts WHERE user_id = ? AND currency = ? FOR UPDATE").
		WithArgs(uint64(508), "CNY").
		WillReturnRows(accountRows.AddRow(uint64(42), uint64(508), "CNY", int64(10000), int64(0), uint64(0), testTime, testTime))
	mock.ExpectExec("UPDATE finance_accounts SET available_cents = ?, frozen_cents = ?, version = version + 1 WHERE id = ? AND version = ?").
		WithArgs(int64(7000), int64(0), uint64(42), uint64(0)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO finance_ledger_entries").
		WithArgs(
			sqlmock.AnyArg(), // entry_no 由服务生成
			uint64(42),       // account_id
			uint64(508),      // user_id
			"cash", "consumption",
			int64(-3000), int64(7000), "CNY",
			"billing_invoice_payment", uint64(9001), nil, nil, nil,
			"system", nil, nil, "", nil,
		).
		WillReturnResult(sqlmock.NewResult(901, 1))
	mock.ExpectQuery("FROM finance_funding_lots WHERE account_id = ? AND remaining_cents > 0 ORDER BY id ASC FOR UPDATE").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "lot_no", "account_id", "user_id", "entry_id",
			"source_type", "source_id", "origin_type", "origin_id",
			"amount_cents", "remaining_cents", "data_quality", "created_at",
		}).AddRow(uint64(7), "LT-7", uint64(42), uint64(508), uint64(100),
			"recharge", int64(100), nil, nil,
			int64(10000), int64(10000), "normal", testTime))
	mock.ExpectExec("UPDATE finance_funding_lots SET remaining_cents = ? WHERE id = ? AND remaining_cents = ?").
		WithArgs(int64(7000), uint64(7), int64(10000)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO finance_consumptions").
		WithArgs(uint64(42), uint64(508), uint64(7), uint64(901),
			"billing_invoice_payment", uint64(9001), int64(3000), int64(0), int64(0), nil).
		WillReturnResult(sqlmock.NewResult(11, 1))
	mock.ExpectCommit()

	var ref string
	if err := runner.RunInTx(context.Background(), func(ctx context.Context) error {
		var derr error
		ref, derr = bridge.Deduct(ctx, 9001, 508, 3000, "idem-sql-1")
		return derr
	}); err != nil {
		t.Fatalf("Deduct: %v", err)
	}
	if ref == "" {
		t.Fatal("Deduct 必须返回回补凭据")
	}
	// 生产链路由 billing 在事务提交后确认；未确认的 ref 拒绝回补。
	if err := bridge.CommitDeduct(context.Background(), ref); err != nil {
		t.Fatalf("CommitDeduct: %v", err)
	}

	// ── 回补 3000 ──
	mock.ExpectBegin()
	mock.ExpectQuery("FROM finance_accounts WHERE user_id = ? AND currency = ? FOR UPDATE").
		WithArgs(uint64(508), "CNY").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "currency", "available_cents", "frozen_cents", "version",
			"created_at", "updated_at",
		}).AddRow(uint64(42), uint64(508), "CNY", int64(7000), int64(0), uint64(1), testTime, testTime))
	mock.ExpectExec("UPDATE finance_accounts SET available_cents = ?").
		WithArgs(int64(10000), int64(0), uint64(42), uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO finance_ledger_entries").
		WithArgs(
			sqlmock.AnyArg(), uint64(42), uint64(508),
			"cash", "refund_credit",
			int64(3000), int64(10000), "CNY",
			"billing_payment_restore", uint64(9001), nil, nil, nil,
			"system", nil, nil, "", nil,
		).
		WillReturnResult(sqlmock.NewResult(902, 1))
	mock.ExpectExec("INSERT INTO finance_funding_lots").
		WithArgs(
			sqlmock.AnyArg(), // lot_no 由服务生成
			uint64(42), uint64(508), uint64(902),
			"billing_payment_restore", uint64(9001), nil, nil,
			int64(3000), int64(3000), "normal",
		).
		WillReturnResult(sqlmock.NewResult(8, 1))
	mock.ExpectCommit()

	if err := runner.RunInTx(context.Background(), func(ctx context.Context) error {
		return bridge.Restore(ctx, 508, 3000, ref)
	}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	// 回补凭据在第一次 Restore 时已被认领删除；同 ref 再补必须失败。
	if err := bridge.Restore(context.Background(), 508, 3000, ref); err == nil {
		t.Fatal("同一 ref 第二次回补必须被拒绝（否则凭空造钱）")
	}
	mustMet(t, mock)
}

// newFinanceLedgerRepoMust 是测试辅助：构造失败直接终止。
func newFinanceLedgerRepoMust(t *testing.T, db *sql.DB) *FinanceLedgerRepo {
	t.Helper()
	r, err := NewFinanceLedgerRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceLedgerRepo: %v", err)
	}
	return r
}

// ── 剩余资金路径的分支（把 0%/低覆盖的函数补到有行为断言） ────────────

// TestSQLLotListAllUsesNoLockSQL **对账口径**：ListAll 必须不带
// `remaining_cents > 0`、不带 FOR UPDATE。
//
// 若有人把它改成复用 ListForFIFO 的 SQL，负数校准批次会被排除，
// `Σ 批次剩余 == 余额` 对迁移账户永远不成立（审计 FIN-LOT-2 的复发点）。
func TestSQLLotListAllUsesNoLockSQL(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceLotRepoMust(t, db)

	mock.ExpectQuery("SELECT id, lot_no, account_id, user_id, entry_id, source_type, source_id, origin_type, origin_id, amount_cents, remaining_cents, data_quality, created_at FROM finance_funding_lots WHERE account_id = ? ORDER BY id ASC").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "lot_no", "account_id", "user_id", "entry_id",
			"source_type", "source_id", "origin_type", "origin_id",
			"amount_cents", "remaining_cents", "data_quality", "created_at",
		}).AddRow(uint64(1), "LT-A", uint64(42), uint64(508), uint64(10),
			nil, nil, nil, nil, int64(1000), int64(-200), "calibration_debit", testTime).
			AddRow(uint64(2), "LT-B", uint64(42), uint64(508), uint64(11),
				nil, nil, nil, nil, int64(500), int64(0), "normal", testTime))

	lots, err := repo.ListAll(context.Background(), 42)
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	// 负数校准批次与 0 剩余批次都必须出现，否则求和口径不完整。
	if len(lots) != 2 {
		t.Fatalf("ListAll 应返回全部批次（含负数校准），实际 %d 条", len(lots))
	}
	if lots[0].RemainingCents != -200 {
		t.Fatalf("负数校准批次的 remaining 应为 -200，实际 %d", lots[0].RemainingCents)
	}
	mustMet(t, mock)
}

// TestSQLConsumptionForeignKeyClassification 外键冲突必须落到具体约束。
//
// 批次不存在（装配/顺序错）与台账行不存在（出账台账没写成功）排查方向完全不同；
// 混成一句「外键约束失败」会把排查带偏（classifyConsumptionForeignKey 曾 0% 覆盖）。
func TestSQLConsumptionForeignKeyClassification(t *testing.T) {
	cases := []struct {
		name    string
		message string
		want    string
	}{
		{"批次缺失", "Cannot add or update a child row: a foreign key constraint fails (`caiwu`.`finance_consumptions`, CONSTRAINT `fk_cons_lot` FOREIGN KEY ...)", "批次 7 不存在"},
		{"台账缺失", "Cannot add or update a child row: a foreign key constraint fails (`caiwu`.`finance_consumptions`, CONSTRAINT `fk_cons_entry` FOREIGN KEY ...)", "出账台账行 901 不存在"},
		{"未知外键", "Cannot add or update a child row: a foreign key constraint fails (`fk_cons_future`)", "外键约束失败"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, mock := newMockDB(t)
			repo := newFinanceConsumptionRepoMust(t, db)
			mock.ExpectExec("INSERT INTO finance_consumptions").
				WillReturnError(&mysql.MySQLError{Number: 1452, Message: c.message})

			_, err := repo.Insert(context.Background(), &finance.Consumption{
				AccountID: 42, UserID: 508, LotID: 7, EntryID: 901,
				SourceType: "billing_invoice_payment", AmountCents: 300,
			})
			if err == nil {
				t.Fatal("外键冲突必须报错")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误应含 %q，实际 %v", c.want, err)
			}
			mustMet(t, mock)
		})
	}
}

// TestSQLRefundAdapterRejectsUnrefundableState 行锁内复核必须拒绝非 paid 账单，
// 且**不得**走到资金结算（否则钱退了、状态没变）。
func TestSQLRefundAdapterRejectsUnrefundableState(t *testing.T) {
	cases := []struct {
		name   string
		status string
	}{
		{"未支付", "unpaid"},
		{"已取消", "cancelled"},
		{"已退款", "refunded"},
		{"未知状态", "weird"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, ledger, mock, revoker := newSQLRefundAdapter(t)

			mock.ExpectBegin()
			mock.ExpectQuery("FROM billing_invoices WHERE id = ? FOR UPDATE").
				WithArgs(uint64(5)).
				WillReturnRows(sqlmock.NewRows([]string{
					"id", "user_id", "status", "payable_cents", "paid_cents",
					"refund_cents", "requires_refund_state",
				}).AddRow(uint64(5), uint64(508), c.status, int64(10000), int64(10000), int64(0), "none"))
			mock.ExpectRollback()

			_, err := a.InsertRefund(context.Background(), &billing.RefundRecord{
				InvoiceID: 5, AmountCents: 1000, Reason: "x",
				IdempotencyKey: "idem-" + c.status, MarkInvoiceRefunded: true,
			})
			if err == nil {
				t.Fatal("非 paid 账单必须拒绝退款")
			}
			if got := errs.As(err); got == nil || got.Code != errs.CodeBILInvoiceStatusInvalid {
				t.Fatalf("错误码应为 %v，实际 %v", errs.CodeBILInvoiceStatusInvalid, err)
			}
			// 拒绝必须发生在资金变动之前：没有台账、没有回收权益。
			if n := len(ledger.all()); n != 0 {
				t.Fatalf("拒绝路径不得写台账，实际 %d 条", n)
			}
			if revoker.calls != 0 {
				t.Fatalf("拒绝路径不得回收权益，实际 %d 次", revoker.calls)
			}
			mustMet(t, mock)
		})
	}
}

// TestSQLRefundAdapterExceedsRemaining 超过可退额度必须拒绝（防「换 key 再退一次」）。
func TestSQLRefundAdapterExceedsRemaining(t *testing.T) {
	a, _, mock, _ := newSQLRefundAdapter(t)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "status", "payable_cents", "paid_cents",
			"refund_cents", "requires_refund_state",
		}).AddRow(uint64(5), uint64(508), "paid", int64(10000), int64(10000), int64(9000), "none"))
	mock.ExpectRollback()

	_, err := a.InsertRefund(context.Background(), &billing.RefundRecord{
		InvoiceID: 5, AmountCents: 2000, Reason: "x",
		IdempotencyKey: "idem-over", MarkInvoiceRefunded: true,
	})
	if err == nil {
		t.Fatal("超过剩余可退额度必须拒绝")
	}
	if got := errs.As(err); got == nil || got.Code != errs.CodeBILPaymentAmountOutOfRange {
		t.Fatalf("错误码应为 %v，实际 %v", errs.CodeBILPaymentAmountOutOfRange, err)
	}
	mustMet(t, mock)
}

// TestSQLRefundAdapterInvoiceNotFound 行锁读不到账单必须 404 语义且回滚。
func TestSQLRefundAdapterInvoiceNotFound(t *testing.T) {
	a, _, mock, _ := newSQLRefundAdapter(t)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(999)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()

	_, err := a.InsertRefund(context.Background(), &billing.RefundRecord{
		InvoiceID: 999, AmountCents: 100, Reason: "x",
		IdempotencyKey: "idem-404", MarkInvoiceRefunded: true,
	})
	if got := errs.As(err); got == nil || got.Code != errs.CodeBILInvoiceNotFound {
		t.Fatalf("错误码应为 %v，实际 %v", errs.CodeBILInvoiceNotFound, err)
	}
	mustMet(t, mock)
}

// TestSQLRefundAdapterRequiresEntitlementRevoke 资金结算中途失败必须整体回滚
// （这里让 settle 因「用户未开户」失败：余额入账失败 → 账单状态不得推进）。
func TestSQLRefundAdapterSettleFailureRollsBack(t *testing.T) {
	a, ledger, mock, _ := newSQLRefundAdapter(t)

	// bridgeTestAccounts 只认 USER 508；退款行给另一个用户 → 入账失败。
	mock.ExpectBegin()
	mock.ExpectQuery("FROM billing_invoices WHERE id = ? FOR UPDATE").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "status", "payable_cents", "paid_cents",
			"refund_cents", "requires_refund_state",
		}).AddRow(uint64(5), uint64(777), "paid", int64(10000), int64(10000), int64(0), "none"))
	mock.ExpectRollback()

	_, err := a.InsertRefund(context.Background(), &billing.RefundRecord{
		InvoiceID: 5, AmountCents: 1000, Reason: "x",
		IdempotencyKey: "idem-settle", MarkInvoiceRefunded: true,
	})
	if err == nil {
		t.Fatal("余额入账失败必须让整笔退款失败")
	}
	if n := len(ledger.all()); n != 0 {
		t.Fatalf("结算失败不得留下台账，实际 %d 条", n)
	}
	mustMet(t, mock)
}

// TestSQLBillingTxRunnerRollsBack RunInTx 的回调错误必须触发 Rollback 并保留错误。
func TestSQLBillingTxRunnerRollsBack(t *testing.T) {
	db, mock := newMockDB(t)
	runner := newBillingTxRunnerMust(t, db)

	boom := errors.New("业务失败")
	mock.ExpectBegin()
	mock.ExpectRollback()

	err := runner.RunInTx(context.Background(), func(context.Context) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("应返回回调错误，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLBillingTxRunnerCommitFailure 提交失败必须报错而不是假装成功。
func TestSQLBillingTxRunnerCommitFailure(t *testing.T) {
	db, mock := newMockDB(t)
	runner := newBillingTxRunnerMust(t, db)

	mock.ExpectBegin()
	mock.ExpectCommit().WillReturnError(errors.New("commit 失败"))

	if err := runner.RunInTx(context.Background(), func(context.Context) error { return nil }); err == nil {
		t.Fatal("提交失败必须报错")
	}
	mustMet(t, mock)
}

// TestSQLBillingOrderGetScanOrder 订单行的 20 列扫描顺序。
func TestSQLBillingOrderGetScanOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingOrderRepoMust(t, db)

	mock.ExpectQuery("SELECT id, order_no, user_id, product_id, type, status, currency, amount_cents, discount_cents, member_discount_cents, paid_cents, refund_cents, billing_cycle, quantity, product_snapshot, service_id, paid_at, refunded_at, cancelled_at, created_at FROM billing_orders WHERE id = ?").
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "order_no", "user_id", "product_id", "type", "status", "currency",
			"amount_cents", "discount_cents", "member_discount_cents",
			"paid_cents", "refund_cents", "billing_cycle", "quantity",
			"product_snapshot", "service_id", "paid_at", "refunded_at", "cancelled_at", "created_at",
		}).AddRow(
			uint64(3), "ORD-3", uint64(508), int64(9), "new", "paid", "CNY",
			int64(12000), int64(1000), int64(500),
			int64(10500), int64(0), "monthly", uint32(2),
			[]byte(`{"sku":"sms"}`), nil, testTime, nil, nil, testTime,
		))

	o, err := repo.Get(context.Background(), 3)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if o.OrderNo != "ORD-3" || o.Status != billing.OrderPaid || o.Currency != "CNY" {
		t.Fatalf("订单主字段映射错误: %+v", o)
	}
	if o.AmountCents != 12000 || o.DiscountCents != 1000 || o.MemberDiscountCents != 500 ||
		o.PaidCents != 10500 || o.RefundCents != 0 {
		t.Fatalf("订单金额列映射错误: %+v", o)
	}
	if o.ProductID == nil || *o.ProductID != 9 || o.BillingCycle != "monthly" || o.Quantity != 2 {
		t.Fatalf("商品/周期/数量映射错误: %+v", o)
	}
	// 快照必须原样落回（BIL-ORDER-1：历史订单还原当时价格）。
	if string(o.ProductSnapshot) != `{"sku":"sms"}` {
		t.Fatalf("快照被丢弃或改写: %s", o.ProductSnapshot)
	}
	mustMet(t, mock)
}

// TestSQLBillingOrderInsertArgs 订单插入的参数顺序（快照在第 4 位）。
func TestSQLBillingOrderInsertArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingOrderRepoMust(t, db)

	productID := uint64(9)
	mock.ExpectExec("INSERT INTO billing_orders (order_no, user_id, product_id, product_snapshot, type, status, currency, amount_cents, discount_cents, member_discount_cents, paid_cents, refund_cents, billing_cycle, quantity, service_id, paid_at, refunded_at, cancelled_at, created_at) VALUES").
		WithArgs(
			"ORD-N", uint64(508), productID, []byte(`{"sku":"sms"}`),
			"new", "pending", "CNY",
			int64(12000), int64(0), int64(0), int64(0), int64(0),
			"monthly", uint32(1), nil, nil, nil, nil, testTime,
		).
		WillReturnResult(sqlmock.NewResult(3, 1))

	o := &billing.Order{
		OrderNo: "ORD-N", UserID: 508, ProductID: &productID,
		ProductSnapshot: []byte(`{"sku":"sms"}`),
		Type:            "new", Status: billing.OrderPending, Currency: "CNY",
		AmountCents: 12000, BillingCycle: "monthly", Quantity: 1, CreatedAt: testTime,
	}
	id, err := repo.Insert(context.Background(), o)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id != 3 || o.ID != 3 {
		t.Fatalf("订单 ID = %d，期望 3", id)
	}
	mustMet(t, mock)
}

// TestSQLBillingOrderInsertRejectsEmptySnapshot 空快照必须在写库前拒绝。
func TestSQLBillingOrderInsertRejectsEmptySnapshot(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newBillingOrderRepoMust(t, db)

	if _, err := repo.Insert(context.Background(), &billing.Order{OrderNo: "X"}); err == nil {
		t.Fatal("缺快照必须拒绝（NOT NULL JSON 列，且历史订单必须可还原）")
	}
}

// ── 构造辅助（构造失败直接终止；用于保持用例主体专注断言） ────────────

func newFinanceAccountRepoMust(t *testing.T, db *sql.DB) *FinanceAccountRepo {
	t.Helper()
	r, err := NewFinanceAccountRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceAccountRepo: %v", err)
	}
	return r
}

func newFinanceLotRepoMust(t *testing.T, db *sql.DB) *FinanceLotRepo {
	t.Helper()
	r, err := NewFinanceLotRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceLotRepo: %v", err)
	}
	return r
}

func newFinanceConsumptionRepoMust(t *testing.T, db *sql.DB) *FinanceConsumptionRepo {
	t.Helper()
	r, err := NewFinanceConsumptionRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceConsumptionRepo: %v", err)
	}
	return r
}

func newBillingInvoiceRepoMust(t *testing.T, db *sql.DB) *BillingInvoiceRepo {
	t.Helper()
	r, err := NewBillingInvoiceRepo(db)
	if err != nil {
		t.Fatalf("NewBillingInvoiceRepo: %v", err)
	}
	return r
}

func newBillingPaymentRepoMust(t *testing.T, db *sql.DB) *BillingPaymentRepo {
	t.Helper()
	r, err := NewBillingPaymentRepo(db)
	if err != nil {
		t.Fatalf("NewBillingPaymentRepo: %v", err)
	}
	return r
}

func newBillingOrderRepoMust(t *testing.T, db *sql.DB) *BillingOrderRepo {
	t.Helper()
	r, err := NewBillingOrderRepo(db)
	if err != nil {
		t.Fatalf("NewBillingOrderRepo: %v", err)
	}
	return r
}

func newBillingTxRunnerMust(t *testing.T, db *sql.DB) *BillingTxRunner {
	t.Helper()
	r, err := NewBillingTxRunner(db)
	if err != nil {
		t.Fatalf("NewBillingTxRunner: %v", err)
	}
	return r
}

// TestSQLSmsTestSendLoadTemplateFiltersByUser 钉死测试发送的模板查询带 user_id 过滤。
//
// 模板 id 与签名 id 是两个独立 ID，签名处的归属校验管不到模板；查询若不带
// user_id，租户 A 可用租户 B 的 template_id 读取并使用其模板正文
// （跨租户越权 SMS-TESTSEND-TPL-XTENANT-02）。
func TestSQLSmsTestSendLoadTemplateFiltersByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsTestSendRepo(db)
	if err != nil {
		t.Fatalf("NewSmsTestSendRepo: %v", err)
	}

	// 断言 WHERE 同时带 id 与 user_id（参数顺序：id, user_id）。
	mock.ExpectQuery("FROM sms_templates").
		WithArgs(uint64(11), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "content", "status"}).
			AddRow(uint64(11), uint64(508), "验证码", "您的验证码是 {code}", "approved"))

	tpl, err := repo.LoadTemplate(context.Background(), 508, 11)
	if err != nil {
		t.Fatalf("LoadTemplate: %v", err)
	}
	if tpl.ID != "11" {
		t.Fatalf("模板 ID = %q", tpl.ID)
	}
	mustMet(t, mock)
}

// TestSQLListExpiringWindowParamsDiffer 续费提醒窗口的两端必须传不同值。
//
// 曾把同一个 before 传给 from/to 两个占位符，`expires_at >= x AND expires_at < x`
// 使区间恒空、提醒永远零条（CAT-SERVICE-EXPIRING-EMPTY-WINDOW）。
func TestSQLListExpiringWindowParamsDiffer(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewCatalogServiceRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogServiceRepo: %v", err)
	}
	from := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM catalog_services").
		WithArgs(from, to, int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "product_id", "name", "billing_cycle",
			"amount_cents", "status", "expires_at", "auto_renew",
		}))

	if _, err := repo.ListExpiring(context.Background(), from, to, 10); err != nil {
		t.Fatalf("ListExpiring: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLListServicesByUserMapsAllFields 服务列表必须搬全部展示字段。
//
// 曾只搬 ID/UserID/ProductID/Status/ExpiresAt，name/domain/金额/周期全空
// （CAT-SERVICE-FIELDS-DROPPED）。SQL 选全列却映射丢失，控制台显示空壳。
func TestSQLListServicesByUserMapsAllFields(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewCatalogServiceRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogServiceRepo: %v", err)
	}
	mock.ExpectQuery("FROM catalog_services").
		WithArgs(uint64(508), int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "product_id", "name", "domain", "billing_cycle",
			"amount_cents", "status", "expires_at", "auto_renew", "suspended_reason", "created_at",
		}).AddRow(uint64(1), uint64(508), uint64(42), "云服务器 S1", "s1.example.com",
			"monthly", int64(4900), int8(1), testTime, int8(1), nil, testTime))

	list, err := repo.ListByUser(context.Background(), 508, 10, 0)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(list))
	}
	s := list[0]
	if s.Name != "云服务器 S1" || s.Domain != "s1.example.com" {
		t.Fatalf("name/domain 未映射：%+v", s)
	}
	if s.AmountCents != 4900 || s.BillingCycle != "monthly" {
		t.Fatalf("金额/周期未映射：%+v", s)
	}
	if !s.AutoRenew {
		t.Fatalf("auto_renew 未映射：%+v", s)
	}
	mustMet(t, mock)
}

// TestSQLCancelPendingPayment 作废付款单必须是 pending→cancelled 的 CAS。
//
// 预下单失败要作废仍为 pending 的付款单，避免孤儿 pending 行被回调/重试误用
// （ADP-MIX-ORPHAN-02）。WHERE status='pending' 防止误作废已成功的支付。
func TestSQLCancelPendingPayment(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewBillingPaymentRepo(db)
	if err != nil {
		t.Fatalf("NewBillingPaymentRepo: %v", err)
	}
	mock.ExpectExec("UPDATE billing_payments SET status = 'cancelled' WHERE id = ? AND status = 'pending'").
		WithArgs(uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	n, err := repo.CancelPending(context.Background(), 9)
	if err != nil {
		t.Fatalf("CancelPending: %v", err)
	}
	if n != 1 {
		t.Fatalf("应影响 1 行，实际 %d", n)
	}
	mustMet(t, mock)
}
