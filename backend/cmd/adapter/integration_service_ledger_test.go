//go:build integration

package adapter

// 服务流水（000033 视图 + ReadServiceLedger）的实库回归。
//
// 单元测试用 sqlmock 钉死了 SQL 文本与金额边界，却无法回答一个只有真实
// MySQL 才能回答的问题：**视图的 JOIN 到底把哪一行归给了哪张账单**。
// 尤其是退款：台账行的 source_id 是退款单 ID，视图必须经
// finance_refunds.invoice_id 才能找到账单——这条链路一旦写错，
// 「退款单 ID 恰好等于另一张账单 ID」就会把两笔钱串到一起。
//
// 本文件在隔离测试库上验证：
//   - 新付款能从服务流水查到（账单 → 台账 → 视图）；
//   - 不会串会员，也不会串服务；
//   - 退款单与另一张账单同号时不会串账；
//   - 翻页不改变全服务汇总（汇总来自独立 SQL，不随 offset 变化）。

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"

	"caiwu/reconstruction/internal/finance"
)

// ledgerSeed 是一次用例写入的最小账单集合。
type ledgerSeed struct {
	userID     uint64
	otherUser  uint64
	serviceID  uint64
	otherSvc   uint64
	invoiceID  uint64
	otherInvID uint64
}

// seedInvoice 插入一张账单并返回其 ID。
//
// service_id 显式写入：视图要求 i.service_id IS NOT NULL，为空的账单
// 不应出现在服务流水里（那属于「与订阅无关的账单」）。
func seedInvoice(t *testing.T, db *sql.DB, userID, serviceID uint64, invoiceNo string) uint64 {
	t.Helper()
	res, err := db.Exec(`INSERT INTO billing_invoices
		(invoice_no, user_id, service_id, type, status, currency,
		 amount_cents, payable_cents, paid_cents)
		VALUES (?, ?, ?, 'new', 'paid', 'CNY', 5000, 5000, 5000)`,
		invoiceNo, userID, serviceID)
	if err != nil {
		t.Fatalf("插入账单 %s 失败: %v", invoiceNo, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("读取账单自增 ID 失败: %v", err)
	}
	return uint64(id)
}

// seedAccount 确保该用户有现金账户并返回账户 ID。
//
// cash 台账行必须挂 account_id（ck_ledger_account_by_type），所以夹具不能
// 只写台账不建账户——那会被 schema 直接拒绝，而不是"看起来能用"。
func seedAccount(t *testing.T, db *sql.DB, userID uint64) uint64 {
	t.Helper()
	repo, err := NewFinanceAccountRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceAccountRepo: %v", err)
	}
	acc, err := repo.Create(context.Background(), userID, finance.CurrencyCNY)
	if err != nil {
		t.Fatalf("创建账户失败: %v", err)
	}
	return acc.ID
}

// seedCashEntry 写一条现金台账行，模拟 BalanceBridge 的写法。
func seedCashEntry(t *testing.T, db *sql.DB, accountID, userID uint64, eventType, sourceType string, sourceID uint64, change int64, entryNo string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO finance_ledger_entries
		(entry_no, account_id, user_id, account_type, event_type, change_cents,
		 balance_after_cents, currency, source_type, source_id, operator_type)
		VALUES (?, ?, ?, 'cash', ?, ?, 0, 'CNY', ?, ?, 'system')`,
		entryNo, accountID, userID, eventType, change, sourceType, sourceID)
	if err != nil {
		t.Fatalf("插入台账行 %s 失败: %v", entryNo, err)
	}
}

// seedRefund 插入一张退款单并显式指定其自增 ID。
//
// **必须能指定 ID**：本用例的核心是「退款单号与另一张账单号相同」，
// 自然自增无法制造这种碰撞。
func seedRefund(t *testing.T, db *sql.DB, id, userID, invoiceID uint64, amount int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO finance_refunds
		(id, refund_no, user_id, invoice_id, amount_cents, status)
		VALUES (?, ?, ?, ?, ?, 'completed')`,
		id, fmt.Sprintf("IT-RF-%d", id), userID, invoiceID, amount)
	if err != nil {
		t.Fatalf("插入退款单 %d 失败: %v", id, err)
	}
}

// resetInvoiceAutoIncrement 把账单自增拉回起点，让「退款单 ID == 账单 ID」
// 这种碰撞可以稳定复现，而不是碰运气。
func resetInvoiceAutoIncrement(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`ALTER TABLE billing_invoices AUTO_INCREMENT = 1`); err != nil {
		t.Fatalf("重置账单自增失败: %v", err)
	}
}

func newLedgerRepo(t *testing.T, db *sql.DB) *FinanceLedgerQueryRepo {
	t.Helper()
	repo, err := NewFinanceLedgerQueryRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceLedgerQueryRepo: %v", err)
	}
	return repo
}

// cleanupLedgerUser 删除本用例写入的全部行（按依赖倒序）。
func cleanupLedgerUser(t *testing.T, db *sql.DB, userIDs ...uint64) {
	t.Helper()
	for _, uid := range userIDs {
		_, _ = db.Exec(`DELETE FROM finance_ledger_entries WHERE user_id = ?`, uid)
		_, _ = db.Exec(`DELETE FROM billing_invoices WHERE user_id = ?`, uid)
		_, _ = db.Exec(`DELETE FROM finance_refunds WHERE user_id = ?`, uid)
		_, _ = db.Exec(`DELETE FROM finance_accounts WHERE user_id = ?`, uid)
	}
}

// TestIntegrationServiceLedgerShowsPaymentAndIsolates 验证三件事同时成立：
// 新付款进得了服务流水、不串会员、不串服务。
func TestIntegrationServiceLedgerShowsPaymentAndIsolates(t *testing.T) {
	db := integrationDB(t)
	repo := newLedgerRepo(t, db)
	ctx := context.Background()

	uid := uniqueID()
	otherUID := uid + 1
	svc := uint64(7_000_000_001)
	otherSvc := uint64(7_000_000_002)
	t.Cleanup(func() { cleanupLedgerUser(t, db, uid, otherUID) })

	inv := seedInvoice(t, db, uid, svc, fmt.Sprintf("IT-INV-A-%d", uid))
	otherUserInv := seedInvoice(t, db, otherUID, svc, fmt.Sprintf("IT-INV-B-%d", uid))
	otherSvcInv := seedInvoice(t, db, uid, otherSvc, fmt.Sprintf("IT-INV-C-%d", uid))

	acc := seedAccount(t, db, uid)
	otherAcc := seedAccount(t, db, otherUID)

	// 三笔付款：本用户本服务、别的用户同服务、本用户别的服务。
	seedCashEntry(t, db, acc, uid, "consumption", "billing_invoice_payment", inv, -1200, fmt.Sprintf("IT-FL-A-%d", uid))
	seedCashEntry(t, db, otherAcc, otherUID, "consumption", "billing_invoice_payment", otherUserInv, -2200, fmt.Sprintf("IT-FL-B-%d", uid))
	seedCashEntry(t, db, acc, uid, "consumption", "billing_invoice_payment", otherSvcInv, -3300, fmt.Sprintf("IT-FL-C-%d", uid))

	res, err := repo.ReadServiceLedger(ctx, uid, svc, 20, 0)
	if err != nil {
		t.Fatalf("ReadServiceLedger: %v", err)
	}
	if res.Total != 1 || len(res.Entries) != 1 {
		t.Fatalf("服务流水应只有本用户本服务的 1 条，实际 total=%d entries=%d", res.Total, len(res.Entries))
	}
	if res.Entries[0].ChangeCents != -1200 {
		t.Fatalf("金额 = %d，期望 -1200（串账？）", res.Entries[0].ChangeCents)
	}
	if res.Entries[0].InvoiceNo != fmt.Sprintf("IT-INV-A-%d", uid) {
		t.Fatalf("账单号 = %q，期望本账单（串账？）", res.Entries[0].InvoiceNo)
	}
	// 全量汇总必须等于这一条：别的用户/别的服务的钱不能进汇总。
	if res.Summary.ExpenseCents != 1200 || res.Summary.IncomeCents != 0 {
		t.Fatalf("汇总串账: income=%d expense=%d，期望 0/1200",
			res.Summary.IncomeCents, res.Summary.ExpenseCents)
	}
}

// TestIntegrationServiceLedgerRefundUsesRefundInvoice 验证退款的归账口径：
// 台账行的 source_id 是**退款单 ID**，视图必须经 finance_refunds.invoice_id
// 找到账单；退款单与另一张账单同号时不得串账。
func TestIntegrationServiceLedgerRefundUsesRefundInvoice(t *testing.T) {
	db := integrationDB(t)
	repo := newLedgerRepo(t, db)
	ctx := context.Background()

	uid := uniqueID()
	svc := uint64(7_000_000_011)
	otherSvc := uint64(7_000_000_012)
	t.Cleanup(func() { cleanupLedgerUser(t, db, uid) })

	// 先创建「另一张账单」，再重置自增，让随后创建的退款单与它同号。
	decoy := seedInvoice(t, db, uid, otherSvc, fmt.Sprintf("IT-DECOY-%d", uid))
	resetInvoiceAutoIncrement(t, db)
	target := seedInvoice(t, db, uid, svc, fmt.Sprintf("IT-TARGET-%d", uid))

	// 退款单 ID 故意等于 decoy 的 ID（不同服务），但 invoice_id 指向 target。
	seedRefund(t, db, decoy, uid, target, 800)
	acc := seedAccount(t, db, uid)
	seedCashEntry(t, db, acc, uid, "refund_credit", "refund", decoy, 800, fmt.Sprintf("IT-FL-RF-%d", uid))

	// 碰撞必须真实存在：decoy 是账单 ID，退款的台账 source_id 是退款单 ID。
	// 若两者不同，「同号不串账」这条断言就退化成平凡通过。
	var bump uint64
	if err := db.QueryRow(`SELECT invoice_id FROM finance_refunds WHERE id = ?`, decoy).Scan(&bump); err != nil {
		t.Fatalf("读取退款单 %d 失败: %v", decoy, err)
	}
	if bump != target {
		t.Fatalf("退款单 %d 的 invoice_id = %d，期望 %d", decoy, bump, target)
	}

	// target 在上例中已被重置自增后重新分配，可能与 decoy 同号；这里确保
	// 用例前提成立（若 MySQL 未复用 ID 则重置无效，需显式报错而不是静默通过）。
	if target == decoy {
		t.Fatalf("用例前提不成立: 目标账单与诱饵账单同号 %d，无法验证跨号归属", target)
	}

	got, err := repo.ReadServiceLedger(ctx, uid, svc, 20, 0)
	if err != nil {
		t.Fatalf("ReadServiceLedger(target): %v", err)
	}
	if got.Total != 1 || len(got.Entries) != 1 {
		t.Fatalf("目标服务应有 1 条退款，实际 total=%d entries=%d", got.Total, len(got.Entries))
	}
	if got.Entries[0].InvoiceNo != fmt.Sprintf("IT-TARGET-%d", uid) {
		t.Fatalf("退款归到了 %q，期望经 refund.invoice_id 找到 TARGET（串账）", got.Entries[0].InvoiceNo)
	}
	if got.Summary.RefundCents != 800 {
		t.Fatalf("退款汇总 = %d，期望 800", got.Summary.RefundCents)
	}

	// 诱饵所在服务不得出现这条退款——那是退款单号碰撞导致的错误归属。
	decoyLedger, err := repo.ReadServiceLedger(ctx, uid, otherSvc, 20, 0)
	if err != nil {
		t.Fatalf("ReadServiceLedger(decoy): %v", err)
	}
	if decoyLedger.Total != 0 {
		t.Fatalf("退款被错误归到退款单号相同的账单所在服务（实际 %d 条）", decoyLedger.Total)
	}
}

// TestIntegrationServiceLedgerPagingKeepsFullSummary 翻页只影响列表，
// 汇总必须始终是全服务口径。
func TestIntegrationServiceLedgerPagingKeepsFullSummary(t *testing.T) {
	db := integrationDB(t)
	repo := newLedgerRepo(t, db)
	ctx := context.Background()

	uid := uniqueID()
	svc := uint64(7_000_000_021)
	t.Cleanup(func() { cleanupLedgerUser(t, db, uid) })

	inv := seedInvoice(t, db, uid, svc, fmt.Sprintf("IT-PAGE-%d", uid))
	acc := seedAccount(t, db, uid)
	// 5 笔支出、2 笔入账（充值不是账单事件，这里用回补同口径的 billing_payment_restore）。
	for i := 0; i < 5; i++ {
		seedCashEntry(t, db, acc, uid, "consumption", "billing_invoice_payment", inv, -100,
			fmt.Sprintf("IT-FLP-%d-%d", uid, i))
	}
	for i := 0; i < 2; i++ {
		seedCashEntry(t, db, acc, uid, "refund_credit", "billing_payment_restore", inv, 300,
			fmt.Sprintf("IT-FLR-%d-%d", uid, i))
	}

	var first finance.ServiceLedgerResult
	for page := 0; page < 4; page++ {
		got, err := repo.ReadServiceLedger(ctx, uid, svc, 2, page*2)
		if err != nil {
			t.Fatalf("offset=%d: %v", page*2, err)
		}
		if got.Total != 7 {
			t.Fatalf("offset=%d 的 total = %d，期望 7", page*2, got.Total)
		}
		if got.Summary.ExpenseCents != 500 || got.Summary.IncomeCents != 600 {
			t.Fatalf("offset=%d 的汇总不是全量: income=%d expense=%d，期望 600/500",
				page*2, got.Summary.IncomeCents, got.Summary.ExpenseCents)
		}
		if page == 0 {
			first = got
			if len(got.Entries) != 2 {
				t.Fatalf("首页应有 2 条，实际 %d", len(got.Entries))
			}
		}
	}
	// 越界页：仍返回全量汇总，但列表为空。
	out, err := repo.ReadServiceLedger(ctx, uid, svc, 20, 100)
	if err != nil {
		t.Fatalf("越界页: %v", err)
	}
	if out.Total != 7 || len(out.Entries) != 0 || out.Summary != first.Summary {
		t.Fatalf("越界页应保留全量汇总且列表为空，实际 total=%d entries=%d summary=%+v",
			out.Total, len(out.Entries), out.Summary)
	}
}

// TestIntegrationServiceLedgerDatabaseErrorIsNotZero 数据库故障必须报错，
// 不能让调用方拿到「0 元」的假象。
func TestIntegrationServiceLedgerDatabaseErrorIsNotZero(t *testing.T) {
	// 仍然要求测试库可用：本用例验证的是「连接坏了必须报错」，前提是环境本身正常。
	_ = integrationDB(t)

	// 关闭连接池后查询必然失败；若实现把错误吞成零值，这里会「成功」返回。
	closed, err := sql.Open("mysql", testDSN(t))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if err := closed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	broken, err := NewFinanceLedgerQueryRepo(closed)
	if err != nil {
		t.Fatalf("NewFinanceLedgerQueryRepo: %v", err)
	}
	if _, err := broken.ReadServiceLedger(context.Background(), uniqueID(), 1, 20, 0); err == nil {
		t.Fatal("数据库不可用时必须返回错误，而不是零值汇总")
	}
}

// TestIntegrationServiceLedgerMixDeductAndRestoreStayOnSameInvoice 混付的
// 两段资金动作必须都归到同一张账单：预扣（billing_invoice_payment）与
// 失败回补（billing_payment_restore）各一行，合计为零，且都在该服务的流水里。
//
// 这条用例锁定的是「混付只扣余额、还没走网关」这一中间态的可解释性：
// 用户看到的应是一扣一回两行，而不是一笔凭空消失的钱。
func TestIntegrationServiceLedgerMixDeductAndRestoreStayOnSameInvoice(t *testing.T) {
	db := integrationDB(t)
	repo := newLedgerRepo(t, db)
	ctx := context.Background()

	uid := uniqueID()
	svc := uint64(7_000_000_031)
	t.Cleanup(func() { cleanupLedgerUser(t, db, uid) })

	inv := seedInvoice(t, db, uid, svc, fmt.Sprintf("IT-MIX-%d", uid))
	acc := seedAccount(t, db, uid)

	// 与 cmd/adapter/billing_balance.go 的写法一致：两次都带账单 ID。
	seedCashEntry(t, db, acc, uid, "consumption", "billing_invoice_payment", inv, -400,
		fmt.Sprintf("IT-MIXD-%d", uid))
	seedCashEntry(t, db, acc, uid, "refund_credit", "billing_payment_restore", inv, 400,
		fmt.Sprintf("IT-MIXR-%d", uid))

	got, err := repo.ReadServiceLedger(ctx, uid, svc, 20, 0)
	if err != nil {
		t.Fatalf("ReadServiceLedger: %v", err)
	}
	if got.Total != 2 || len(got.Entries) != 2 {
		t.Fatalf("混付预扣+回补应各占一行，实际 total=%d entries=%d", got.Total, len(got.Entries))
	}
	if got.Summary.IncomeCents != 400 || got.Summary.ExpenseCents != 400 {
		t.Fatalf("预扣/回补应各自计入收付: income=%d expense=%d，期望 400/400",
			got.Summary.IncomeCents, got.Summary.ExpenseCents)
	}
	// 回补不是退款：refund_cents 只统计退款事件，回补不得混进来。
	if got.Summary.RefundCents != 0 {
		t.Fatalf("预算回补被算成退款: refund=%d，期望 0", got.Summary.RefundCents)
	}
	for _, e := range got.Entries {
		if e.InvoiceNo != fmt.Sprintf("IT-MIX-%d", uid) {
			t.Fatalf("混付资金动作归到了别的账单: %q", e.InvoiceNo)
		}
	}
}

// testDSN 读取集成测试 DSN（integrationDB 已保证它在环境里）。
func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("CAIWU_TEST_DSN")
	if dsn == "" {
		t.Fatal("缺少 CAIWU_TEST_DSN")
	}
	return dsn
}
