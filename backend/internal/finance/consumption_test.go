package finance

// consumption_test.go —— 出账批次编排（FIN-LOT-1）的用例。
//
// 这里验证的核心事实：**一次出账必须同时扣批次并写消费映射**。
// 只扣批次不写映射 → 退款分摊无处挂；只写映射不扣批次 → Σ 剩余与余额漂移。
// 两者都由 `DebitLotRecorder.RecordDebit` 在调用方事务内一次完成。

import (
	"context"
	"strings"
	"testing"
)

func newRecorder(t *testing.T, strict bool) (*DebitLotRecorder, *memLots, *memCons) {
	t.Helper()
	ls, lr, cr := newLotSvcWithCons(t)
	rec, err := NewDebitLotRecorder(ls, strict)
	if err != nil {
		t.Fatalf("NewDebitLotRecorder: %v", err)
	}
	return rec, lr, cr
}

// TestRecordDebitAllocatesAndWritesConsumption 出账同时扣批次并写映射。
func TestRecordDebitAllocatesAndWritesConsumption(t *testing.T) {
	rec, lots, cons := newRecorder(t, true)
	ctx := context.Background()

	// 入账 1000（建批次，entry 1）
	if _, err := rec.lots.CreateLot(ctx, &FundingLot{
		AccountID: testAccountID, UserID: testUserID, EntryID: 1,
		AmountCents: 1000, RemainingCents: 1000, DataQuality: DataQualityNormal,
	}); err != nil {
		t.Fatal(err)
	}

	// 出账 300：台账行 ID 为 9
	if err := rec.RecordDebit(ctx, testAccountID, testUserID, 9, 300, "billing_invoice_payment", nil); err != nil {
		t.Fatalf("RecordDebit: %v", err)
	}

	// 批次剩余应减少 300
	sum, err := rec.lots.SumRemaining(ctx, testAccountID)
	if err != nil {
		t.Fatal(err)
	}
	if sum != 700 {
		t.Errorf("Σ 批次剩余 = %d，期望 700", sum)
	}

	// 必须写入 1 条消费映射，且指向本次台账行
	cons.mu.Lock()
	got := append([]Consumption(nil), cons.list...)
	cons.mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("应写 1 条消费映射，实际 %d", len(got))
	}
	if got[0].EntryID != 9 {
		t.Errorf("映射的 entry_id = %d，期望 9（必须指向本次出账台账行）", got[0].EntryID)
	}
	if got[0].AmountCents != 300 {
		t.Errorf("映射金额 = %d，期望 300", got[0].AmountCents)
	}
	_ = lots
}

// TestRecordDebitStrictInsufficientRejects strict 模式下批次不足必须拒绝，
// 且**不写任何消费映射**（不能留半成品）。
func TestRecordDebitStrictInsufficientRejects(t *testing.T) {
	rec, _, cons := newRecorder(t, true)
	ctx := context.Background()
	if _, err := rec.lots.CreateLot(ctx, &FundingLot{
		AccountID: testAccountID, UserID: testUserID, EntryID: 1,
		AmountCents: 100, RemainingCents: 100, DataQuality: DataQualityNormal,
	}); err != nil {
		t.Fatal(err)
	}
	if err := rec.RecordDebit(ctx, testAccountID, testUserID, 9, 300, "x", nil); err == nil {
		t.Fatal("批次不足时 strict 应拒绝")
	}
	cons.mu.Lock()
	n := len(cons.list)
	cons.mu.Unlock()
	if n != 0 {
		t.Errorf("拒绝时不得留消费映射，实际 %d 条", n)
	}
}

// TestRecordDebitRejectsMissingEntryID 缺台账行 ID 必须拒绝（血缘不可追溯）。
func TestRecordDebitRejectsMissingEntryID(t *testing.T) {
	rec, _, _ := newRecorder(t, false)
	if err := rec.RecordDebit(context.Background(), testAccountID, testUserID, 0, 100, "x", nil); err == nil {
		t.Fatal("entry_id=0 应拒绝")
	}
}

// TestRecordCreditCreatesLot 回补/入账必须建批次。
func TestRecordCreditCreatesLot(t *testing.T) {
	rec, lots, _ := newRecorder(t, false)
	ctx := context.Background()
	if err := rec.RecordCredit(ctx, testAccountID, testUserID, 7, 500, "billing_payment_restore", nil); err != nil {
		t.Fatalf("RecordCredit: %v", err)
	}
	if len(lots.lots) != 1 {
		t.Fatalf("应建 1 个批次，实际 %d", len(lots.lots))
	}
	if lots.lots[0].EntryID != 7 || lots.lots[0].RemainingCents != 500 {
		t.Errorf("批次不对: %+v", lots.lots[0])
	}
}

// TestRecordConsumptionValidatesAmounts 消费映射的金额约束。
//
// 用减法而非相加做上界判断：两个 MaxInt64 相会回绕成正数并通过检查。
func TestRecordConsumptionValidatesAmounts(t *testing.T) {
	ls, _, _ := newLotSvcWithCons(t)
	base := &Consumption{
		AccountID: testAccountID, UserID: testUserID, LotID: 1, EntryID: 1, AmountCents: 100,
	}
	if _, err := ls.RecordConsumption(context.Background(), base); err != nil {
		t.Fatalf("合法映射应写入: %v", err)
	}

	bad := []*Consumption{
		{AccountID: testAccountID, UserID: testUserID, LotID: 0, EntryID: 1, AmountCents: 1},
		{AccountID: testAccountID, UserID: testUserID, LotID: 1, EntryID: 0, AmountCents: 1},
		{AccountID: testAccountID, UserID: testUserID, LotID: 1, EntryID: 1, AmountCents: 0},
		{AccountID: testAccountID, UserID: testUserID, LotID: 1, EntryID: 1, AmountCents: 10, RefundedCents: 11},
	}
	for i, c := range bad {
		if _, err := ls.RecordConsumption(context.Background(), c); err == nil {
			t.Errorf("case %d 应拒绝: %+v", i, c)
		}
	}
}

// TestReconcileDiffObjectTypeSeparatesKinds **FIN-RECON-1 回归**：
// 同一用户的三类差异必须写进三个不同的 object_type，否则撞 uk_object 互相覆盖。
func TestReconcileDiffObjectTypeSeparatesKinds(t *testing.T) {
	kinds := []string{DiffKindLedgerVsAccount, DiffKindLotsVsAccount, DiffKindLedgerChain}
	seen := map[string]bool{}
	for _, k := range kinds {
		ot := diffObjectType(k)
		if seen[ot] {
			t.Fatalf("差异类型 %q 的 object_type 重复: %s", k, ot)
		}
		seen[ot] = true
		if len(ot) > 64 {
			t.Errorf("object_type %q 超过列宽 64", ot)
		}
		if !strings.HasPrefix(ot, "finance_account:") {
			t.Errorf("object_type 应带 finance_account 前缀: %s", ot)
		}
	}
}
