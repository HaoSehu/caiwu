package finance

// RefundSettlement 的自测。
//
// 本文件补的是一个**真实缺口**：退款结算链路此前完全无测试，
// 因此「cash 台账行漏设 account_id」这类会立刻失败的缺陷存续了很久。
//
// 这里不重复 RefundService.Create 的用例（见 refund_test.go），
// 只钉死 Settle 的四步编排产物：
// 台账行带 account_id 且等于入账账户、批次与台账对得上、余额变动正确。

import (
	"context"
	"testing"
	"time"
)

// newRefundSettlementFixture 组装 Settle 所需的最小合作者（全部内存替身）。
//
// 不返回账户仓储：用例只断言台账与批次的产物。
func newRefundSettlementFixture(t *testing.T) (
	*RefundSettlement, *memLedger, *memLots,
) {
	t.Helper()

	// 账户：余额 5000 分，入账 1000 后应为 6000。
	accts := newMemRepo(&Account{
		ID: 4242, UserID: 508, Currency: CurrencyCNY,
		AvailableCents: 5000, Version: 0,
	})
	acctSvc, err := NewAccountService(accts)
	if err != nil {
		t.Fatalf("NewAccountService: %v", err)
	}

	ledgerRepo := newMemLedger()
	ledgerSvc, err := NewLedgerService(ledgerRepo, func() time.Time {
		return time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewLedgerService: %v", err)
	}

	lots := newMemLots()
	lotSvc, err := NewLotService(lots, &memCons{}, nil)
	if err != nil {
		t.Fatalf("NewLotService: %v", err)
	}

	refundSvc, err := NewRefundService(newMemRefunds(), newFakeRevoker(), nil)
	if err != nil {
		t.Fatalf("NewRefundService: %v", err)
	}

	s, err := NewRefundSettlement(refundSvc, acctSvc, ledgerSvc, lotSvc)
	if err != nil {
		t.Fatalf("NewRefundSettlement: %v", err)
	}
	return s, ledgerRepo, lots
}

// TestRefundSettlementLedgerHasAccountID **FIN-LEDGER-2 回归**。
//
// 退款台账是 cash 行，缺 account_id 会被 validateEntry 拒绝，
// 整笔退款随即回滚——即「退款功能 100% 不可用」。
// 早期实现只在 FundingLot 上用了 acc.ID，台账行却漏了。
func TestRefundSettlementLedgerHasAccountID(t *testing.T) {
	s, ledger, lots := newRefundSettlementFixture(t)

	// 无账单退款：跳过权益回收，聚焦资金四步。
	req := &RefundRequest{
		IdempotencyKey: "settle-test-key-0001",
		UserID:         508,
		AmountCents:    1000,
		Reason:         "用户申请退款",
	}
	if _, err := s.Settle(newTx(), req); err != nil {
		t.Fatalf("Settle 失败（cash 台账缺 account_id 会走到这里）: %v", err)
	}

	entries := ledger.entries
	if len(entries) != 1 {
		t.Fatalf("应写 1 条退款台账，实际 %d", len(entries))
	}
	e := entries[0]
	if e.AccountID == nil {
		t.Fatal("退款台账行缺 AccountID（cash 行必填，否则整笔退款回滚）")
	}
	if *e.AccountID != 4242 {
		t.Fatalf("AccountID = %d，期望 4242（必须来自加锁账户）", *e.AccountID)
	}
	if e.ChangeCents != 1000 {
		t.Errorf("ChangeCents = %d，期望 1000", e.ChangeCents)
	}
	if e.BalanceAfterCents != 6000 {
		t.Errorf("BalanceAfterCents = %d，期望 5000 + 1000 = 6000", e.BalanceAfterCents)
	}

	// 批次必须指向同一条台账且账户一致：Σ批次剩余 = 余额 的恒等式从这里开始。
	if len(lots.lots) != 1 {
		t.Fatalf("应建 1 个退款批次，实际 %d", len(lots.lots))
	}
	lot := lots.lots[0]
	if lot.AccountID != *e.AccountID {
		t.Errorf("批次 AccountID = %d 与台账 AccountID = %d 不一致", lot.AccountID, *e.AccountID)
	}
	if lot.EntryID != e.ID {
		t.Errorf("批次 EntryID = %d，应等于台账行 ID %d", lot.EntryID, e.ID)
	}
}

// TestRefundSettlementRejectsNonTx 不在事务内必须拒绝——
// 否则行锁立即释放，退款单与入账会分别提交。
func TestRefundSettlementRejectsNonTx(t *testing.T) {
	s, _, _ := newRefundSettlementFixture(t)
	req := &RefundRequest{
		IdempotencyKey: "settle-test-key-0002",
		UserID:         508,
		AmountCents:    1000,
	}
	if _, err := s.Settle(&testTx{Context: context.Background(), inTx: false}, req); err == nil {
		t.Fatal("非事务上下文必须被拒（否则行锁无效、可留下半完成状态）")
	}
}
