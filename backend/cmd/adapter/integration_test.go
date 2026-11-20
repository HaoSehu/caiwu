//go:build integration

package adapter

// 集成测试：用真实 MySQL 验证本轮新增的适配器。
//
// 运行方式（本机没有 docker，故用环境变量指向既有测试库）：
//
//	CAIWU_TEST_DSN='idc:pass@tcp(127.0.0.1:3306)/idc_test?parseTime=true' \
//	  go test -tags integration ./cmd/adapter/ -run Integration -v
//
// **为什么用 build tag 而不是 runtime skip**：
//   默认的 `go test ./...` 不会编译本文件，CI 不需要数据库；
//   它不是「被跳过的测试」，而是一套需要外部依赖的独立套件——
//   运行时 skip 会让「没有数据库」与「测试没写」看起来一样。
//
// 前置条件：db/migrations 全部已应用（含 000031 / 000032）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/platform/contract"
)

func integrationDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("CAIWU_TEST_DSN")
	if dsn == "" {
		t.Fatal("缺少 CAIWU_TEST_DSN（本文件只在 -tags integration 时编译）")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	return db
}

// uniqueID 生成本轮用例的隔离 ID，避免与库内既有数据冲突。
func uniqueID() uint64 { return uint64(time.Now().UnixNano()%1_000_000_000) + 900_000_000 }

// TestIntegrationAccountCreateIdempotent 开户幂等（FIN-ACCT-1）。
func TestIntegrationAccountCreateIdempotent(t *testing.T) {
	db := integrationDB(t)
	repo, err := NewFinanceAccountRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	uid := uniqueID()

	a1, err := repo.Create(ctx, uid, finance.CurrencyCNY)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if a1.ID == 0 || a1.AvailableCents != 0 {
		t.Fatalf("新账户不对: %+v", a1)
	}
	// 再插一次：必须返回同一行（uk_user_currency 仲裁），不报错
	a2, err := repo.Create(ctx, uid, finance.CurrencyCNY)
	if err != nil {
		t.Fatalf("重复 Create 应幂等: %v", err)
	}
	if a2.ID != a1.ID {
		t.Fatalf("重复开户产生了第二行: %d vs %d", a2.ID, a1.ID)
	}
}

// TestIntegrationOutboxAppendClaimDeliver outbox 的完整一轮：
// 事务内 Append → claim → delivered。
func TestIntegrationOutboxAppendClaimDeliver(t *testing.T) {
	db := integrationDB(t)
	store, err := NewOutboxStore(db)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewBillingTxRunner(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	evID := "it-" + time.Now().UTC().Format("150405.000000")

	ev := contract.Event{
		ID: evID, Type: contract.EventInvoicePaid,
		AggregateType: "invoice", AggregateID: "1",
		OccurredAt: time.Now().UTC(),
		Payload:    []byte(`{"invoice_id":"1"}`),
	}
	if err := runner.RunInTx(ctx, func(txCtx context.Context) error {
		return store.Append(txCtx, ev)
	}); err != nil {
		t.Fatalf("事务内 Append 失败: %v", err)
	}

	// 重复 Append（同 event_id）应幂等成功，不产生第二条
	if err := runner.RunInTx(ctx, func(txCtx context.Context) error {
		return store.Append(txCtx, ev)
	}); err != nil {
		t.Fatalf("重复 Append 应幂等: %v", err)
	}

	recs, err := store.ClaimPending(ctx, 500)
	if err != nil {
		t.Fatalf("ClaimPending: %v", err)
	}
	var found *string
	for i := range recs {
		if recs[i].Event.ID == evID {
			id := recs[i].Event.ID
			found = &id
			// JSON 列会规范化（加空格、重排键），因此按**语义**比较而非字节。
			// 消费方也应 unmarshal 而不是字符串比对；这里正是要钉死这点。
			var got map[string]string
			if perr := json.Unmarshal(recs[i].Event.Payload, &got); perr != nil {
				t.Errorf("payload 不是合法 JSON: %s", recs[i].Event.Payload)
			} else if got["invoice_id"] != "1" {
				t.Errorf("payload.invoice_id = %q，期望 \"1\"", got["invoice_id"])
			}
			break
		}
	}
	if found == nil {
		t.Fatalf("claim 结果里没有刚写入的事件 %s（共 %d 条）", evID, len(recs))
	}
	if err := store.MarkDelivered(ctx, evID); err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}

	// 已投递的事件不得再被 claim
	recs2, err := store.ClaimPending(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	for i := range recs2 {
		if recs2[i].Event.ID == evID {
			t.Fatal("已投递事件被重复取走")
		}
	}
}

// TestIntegrationOperationLifecycle Begin → ack_pending → 人工核销（FIN-OP-1）。
func TestIntegrationOperationLifecycle(t *testing.T) {
	db := integrationDB(t)
	repo, err := NewFinanceOperationRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := finance.NewOperationService(repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := "it-op-" + time.Now().UTC().Format("150405.000000")
	payload := []byte(`{"amount":100}`)

	res, err := svc.Begin(ctx, &finance.Operation{
		Scope: "refund", ActorType: "admin", ActorID: 1, RequestKey: key,
		RequestHash: finance.HashRequest("refund", payload),
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if !res.Proceed {
		t.Fatal("首次 Begin 应 Proceed=true")
	}

	// 同键同内容 + processing → 409（并发中）
	if _, err := svc.Begin(ctx, &finance.Operation{
		Scope: "refund", ActorType: "admin", ActorID: 1, RequestKey: key,
		RequestHash: finance.HashRequest("refund", payload),
	}); err == nil {
		t.Fatal("processing 状态应拒绝重复 Begin")
	}

	// 资金已提交但终态失败 → ack_pending
	if err := svc.AckPending(ctx, res.ID, "trace-it-1"); err != nil {
		t.Fatalf("AckPending: %v", err)
	}
	// ack_pending 下同键再来必须拿到 FIN_ACK_PENDING
	if _, err := svc.Begin(ctx, &finance.Operation{
		Scope: "refund", ActorType: "admin", ActorID: 1, RequestKey: key,
		RequestHash: finance.HashRequest("refund", payload),
	}); err == nil {
		t.Fatal("ack_pending 状态必须拒绝")
	}

	// 运营查询能看到它
	list, err := svc.ListAckPending(ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for i := range list {
		if list[i].ID == res.ID {
			seen = true
		}
	}
	if !seen {
		t.Fatal("ListAckPending 未返回刚标记的记录")
	}

	// 人工核销
	if err := svc.Resolve(ctx, res.ID, 42, "已核对银行流水，允许重试"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// 核销后同键应允许重试（failed 可重占）
	again, err := svc.Begin(ctx, &finance.Operation{
		Scope: "refund", ActorType: "admin", ActorID: 1, RequestKey: key,
		RequestHash: finance.HashRequest("refund", payload),
	})
	if err != nil {
		t.Fatalf("核销后应允许重试: %v", err)
	}
	if !again.Proceed {
		t.Fatal("核销后重试应 Proceed=true")
	}
}

// TestIntegrationReconcileMultiDiffPerUser **FIN-RECON-1 回归**：
// 同一用户的三类差异必须各自落一行（object_type 带 kind），不被 uk_object 覆盖。
func TestIntegrationReconcileMultiDiffPerUser(t *testing.T) {
	db := integrationDB(t)
	diffRepo, err := NewFinanceDiffRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := finance.NewReconciliationService(diffRepo, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	uid := uniqueID()

	kinds := []string{"ledger_vs_account", "lots_vs_account", "ledger_chain"}
	for _, k := range kinds {
		if _, rerr := svc.Record(ctx, &finance.ReconciliationDiff{
			ObjectType:    "finance_account:" + k,
			ObjectID:      uid,
			ExpectedValue: "100",
			ActualValue:   "90",
		}); rerr != nil {
			t.Fatalf("Record(%s): %v", k, rerr)
		}
	}

	// 直接按 object_id 统计，应恰好 3 行（不是 1 行被覆盖）
	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM finance_reconciliation_diffs WHERE object_id = ?`, uid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(kinds) {
		t.Fatalf("同一用户应保留 %d 条差异，实际 %d（唯一键覆盖问题复发）", len(kinds), n)
	}

	// 清理
	if _, err := db.Exec(`DELETE FROM finance_reconciliation_diffs WHERE object_id = ?`, uid); err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationDebitLotsEndToEnd **FIN-LOT-1 端到端**：
// 入账建批次 → 扣款扣批次并写消费映射 → Σ 批次剩余 == 账户余额。
//
// 这是本批最关键的不变量：修复前出账从不建批次/扣批次/写映射，
// 「Σ批次剩余 = 余额」在每次消费后都多出一笔无来源差额。
func TestIntegrationDebitLotsEndToEnd(t *testing.T) {
	db := integrationDB(t)

	acctRepo, err := NewFinanceAccountRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := finance.NewAccountService(acctRepo)
	if err != nil {
		t.Fatal(err)
	}
	ledgerRepo, err := NewFinanceLedgerRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := finance.NewLedgerService(ledgerRepo, nil)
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
	lots, err := finance.NewLotService(lotRepo, consRepo, nil)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := finance.NewDebitLotRecorder(lots, true) // strict：批次必须闭合
	if err != nil {
		t.Fatal(err)
	}
	tx, err := NewBillingTxRunner(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	uid := uniqueID()

	// 1. 开户 + 入账 10000 分（余额 + 台账 + 批次，同一事务）
	acc, err := accounts.OpenAccount(ctx, uid, finance.CurrencyCNY)
	if err != nil {
		t.Fatalf("开户: %v", err)
	}
	var creditEntryID uint64
	if err := tx.RunInTx(ctx, func(txCtx context.Context) error {
		a, lock, aerr := accounts.ApplyDeltaWithLock(asFinanceTx(txCtx), uid, finance.CurrencyCNY, 10000)
		if aerr != nil {
			return aerr
		}
		eid, werr := ledger.Write(txCtx, &finance.LedgerEntry{
			AccountID: &a.ID, UserID: uid, AccountType: finance.AccountTypeCash,
			EventType: finance.EventRecharge, ChangeCents: 10000,
			BalanceAfterCents: a.AvailableCents, Currency: finance.CurrencyCNY,
			SourceType: "integration_test", OperatorType: "system",
		}, lock)
		if werr != nil {
			return werr
		}
		creditEntryID = eid
		return recorder.RecordCredit(txCtx, a.ID, uid, eid, 10000, "integration_test", nil)
	}); err != nil {
		t.Fatalf("入账+建批次失败: %v", err)
	}

	// 2. 出账 3000 分：余额 - 台账 - 扣批次 - 消费映射
	var debitEntryID uint64
	if err := tx.RunInTx(ctx, func(txCtx context.Context) error {
		a, lock, aerr := accounts.ApplyDeltaWithLock(asFinanceTx(txCtx), uid, finance.CurrencyCNY, -3000)
		if aerr != nil {
			return aerr
		}
		eid, werr := ledger.Write(txCtx, &finance.LedgerEntry{
			AccountID: &a.ID, UserID: uid, AccountType: finance.AccountTypeCash,
			EventType: finance.EventConsumption, ChangeCents: -3000,
			BalanceAfterCents: a.AvailableCents, Currency: finance.CurrencyCNY,
			SourceType: "billing_invoice_payment", OperatorType: "system",
		}, lock)
		if werr != nil {
			return werr
		}
		debitEntryID = eid
		return recorder.RecordDebit(txCtx, a.ID, uid, eid, 3000, "billing_invoice_payment", nil)
	}); err != nil {
		t.Fatalf("出账+扣批次失败: %v", err)
	}

	// 3. 断言恒等式：Σ 批次剩余 == 账户余额 == 7000
	gotAcc, err := accounts.Get(ctx, uid, finance.CurrencyCNY)
	if err != nil {
		t.Fatal(err)
	}
	if gotAcc.AvailableCents != 7000 {
		t.Fatalf("余额 = %d，期望 7000", gotAcc.AvailableCents)
	}
	sum, err := lots.SumRemaining(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sum != gotAcc.AvailableCents {
		t.Fatalf("Σ 批次剩余 %d != 账户余额 %d（账务恒等式破裂）", sum, gotAcc.AvailableCents)
	}

	// 4. 消费映射必须指向本次出账台账行，且金额为 3000
	var mappedEntry, mappedAmount uint64
	var amt int64
	if err := db.QueryRow(
		`SELECT entry_id, amount_cents FROM finance_consumptions
		 WHERE user_id = ? AND entry_id = ?`, uid, debitEntryID).Scan(&mappedEntry, &amt); err != nil {
		t.Fatalf("未找到消费映射（FIN-LOT-1 未修复）: %v", err)
	}
	_ = mappedAmount
	if amt != 3000 {
		t.Errorf("映射金额 = %d，期望 3000", amt)
	}

	// 5. 清理
	_, _ = db.Exec(`DELETE FROM finance_consumptions WHERE user_id = ?`, uid)
	_, _ = db.Exec(`DELETE FROM finance_funding_lots WHERE user_id = ?`, uid)
	_, _ = db.Exec(`DELETE FROM finance_ledger_entries WHERE user_id = ?`, uid)
	_, _ = db.Exec(`DELETE FROM finance_accounts WHERE user_id = ?`, uid)
	_ = creditEntryID
}

// TestIntegrationRefundAllocationFKRejectsMissingConsumption **FIN-REF-2**：
// 分摊指向不存在的消费记录必须被外键拒绝（旧 schema 会静默写入）。
func TestIntegrationRefundAllocationFKRejectsMissingConsumption(t *testing.T) {
	db := integrationDB(t)
	repo, err := NewFinanceRefundRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 先插一条真实退款单（分摊的 refund_id 必须存在）
	res, err := db.Exec(`INSERT INTO finance_refunds (refund_no, user_id, amount_cents, status)
		VALUES (?, ?, 100, 'completed')`,
		"it-rf-"+time.Now().UTC().Format("150405.000000"), uniqueID())
	if err != nil {
		t.Fatalf("插入退款单失败: %v", err)
	}
	refundID, _ := res.LastInsertId()
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM finance_refunds WHERE id = ?`, refundID) })

	// consumption_id 指一个不存在的值：必须被 fk_alloc_consumption 拒绝
	_, err = repo.InsertAllocation(ctx, &finance.RefundAllocation{
		RefundID:      uint64(refundID),
		ConsumptionID: 987654321,
		AmountCents:   100,
	})
	if err == nil {
		t.Fatal("分摊指向不存在的消费记录应被拒绝（FIN-REF-2 未修复）")
	}
	if !strings.Contains(err.Error(), "消费记录") {
		t.Errorf("错误应指出是消费记录缺失，实际: %v", err)
	}
}
