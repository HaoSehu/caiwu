package finance

// 本文件是「退款结算」——退款一次性完成所需的全部资金动作。
//
// # 为什么需要它（而不是复用 RefundService.Create）
//
// `RefundService.Create` 只写**退款单与分摊证据**，注释里明确：
// 「把钱退回余额由调用方在同一事务内通过 ApplyDelta + LedgerService.Write 完成」。
//
// 调用方（billing 的退款适配器）无法自己完成这件事：
//   - 它不能 import finance 的写能力细节
//   - 它不该知道要写台账、要建批次
//
// 所以本域提供 `RefundSettlement`：**一次调用完成**
//
//	写退款单 → 余额 +amount → 写台账 → 建批次
//
// 调用方只需在它自己的事务里调用，四步与账单状态推进同生共死。
//
// # 不自己开事务
//
// 本服务的方法都要求 `TxContext` 且断言 `InTransaction()`。
// 退款必须与「账单置为 refunded」在同一事务——分开提交会留下
// 「钱退了、账单还是 paid」的中间态，履约逻辑会把已退款账单再开通一次。

import (
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// RefundSettlement 一次完成退款的全部资金动作。
//
// 依赖全部是**已存在的域能力**：本服务不新写余额与台账逻辑，
// 只负责按正确顺序编排，避免出现两套写口。
type RefundSettlement struct {
	refunds  *RefundService
	accounts *AccountService
	ledger   *LedgerService
	lots     *LotService
}

// NewRefundSettlement 构造。
//
// 四项都拒绝 nil：缺任何一项都会让「钱退了但账没记全」成为可能。
func NewRefundSettlement(
	refunds *RefundService,
	accounts *AccountService,
	ledger *LedgerService,
	lots *LotService,
) (*RefundSettlement, error) {
	if refunds == nil {
		return nil, errors.New("finance: RefundService 不能为 nil")
	}
	if accounts == nil {
		return nil, errors.New("finance: AccountService 不能为 nil（退款必须入账）")
	}
	if ledger == nil {
		return nil, errors.New("finance: LedgerService 不能为 nil（钱动了必须有台账）")
	}
	if lots == nil {
		return nil, errors.New("finance: LotService 不能为 nil（入账必须建批次，否则批次恒等式断裂）")
	}
	return &RefundSettlement{refunds: refunds, accounts: accounts, ledger: ledger, lots: lots}, nil
}

// Settle 在调用方事务内完成一次退款结算，返回退款单 ID。
//
// 顺序与理由（不可调换）：
//  1. 校验入参与事务前提
//  2. 写退款单 + 分摊（`RefundService.Create`）
//  3. 余额 +amount（`ApplyDeltaWithLock`，取得行锁凭据）
//  4. 写台账（`LedgerService.Write`，必须带 3 的锁凭据）
//  5. 建批次（`LotService.CreateLot`，entry_id 幂等）
//
// **3 与 4 必须一起**：只改余额不写台账，账户余额与流水合计对不上，
// 对账时无法追溯是哪一笔（这是本项目最核心的不变量之一）。
//
// **5 不能省**：DOMAIN-MODEL §2.1.1 的「Σ批次剩余 = 余额」要求
// 每一笔入账都产生批次。只写台账不建批次会让这个恒等式断裂。
func (s *RefundSettlement) Settle(tx TxContext, req *RefundRequest) (uint64, error) {
	if tx == nil {
		return 0, errs.New(errs.CodePLTInternal,
			"退款结算必须在事务内调用（缺少 TxContext）")
	}
	// **必须断言在事务内**：不在事务里，行锁会立即释放，
	// 且退款单与余额变动会分别提交——中途失败就留下半完成状态。
	if !tx.InTransaction() {
		return 0, errs.New(errs.CodePLTInternal,
			"退款结算必须持有活跃事务（当前不在事务内，退款单与入账会分别提交）")
	}
	if req == nil {
		return 0, errs.New(errs.CodePLTInternal, "退款结算请求不能为 nil")
	}
	if req.UserID == 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "退款必须指明到账用户（user_id 不能为 0）")
	}
	if req.AmountCents <= 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "退款金额必须大于 0")
	}
	if req.InvoiceID != nil && req.RefundableCents <= 0 {
		// 与 RefundService.Create 同口径：没给上限就拒绝，
		// 避免「不传上限 = 无限可退」。
		return 0, errs.New(errs.CodeFINAmountInvalid,
			"关联账单的退款必须带 RefundableCents（剩余可退上限）")
	}

	// ── 2. 退款单 + 分摊 ──
	//
	// **不伪造分摊**：第三方网关支付的账单没有 finance_consumptions 行
	// （消费映射只在余额扣款时产生），强行要求分摊会让这类退款永远 422。
	// 调用方传什么就是什么；`RefundService.Create` 会在有分摊时校验合计。
	refund, err := s.refunds.Create(tx, req)
	if err != nil {
		return 0, err
	}

	// ── 3. 余额 +amount ──
	acc, lock, err := s.accounts.ApplyDeltaWithLock(tx, req.UserID, CurrencyCNY, req.AmountCents)
	if err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			// **不隐式开户**：开户有独立的审计与初始状态，退款路径顺手建账户
			// 会绕过那套流程，且让「用户从未开户却有钱」成为可能。
			return 0, errs.Newf(errs.CodeFINAccountNotFound,
				"用户 %d 尚未开户，退款无法入账；请先完成开户", req.UserID).
				WithCause(err)
		}
		return 0, fmt.Errorf("finance: 退款入账失败: %w", err)
	}
	if lock == nil || acc == nil {
		return 0, errs.New(errs.CodePLTInternal,
			"退款入账未返回账户与行锁凭据（AccountService 契约被违反）")
	}

	// ── 4. 写台账 ──
	refundID := refund.ID
	entryNo, err := s.ledger.Write(tx, &LedgerEntry{
		// 必须带 AccountID：这是 cash 台账行（validateEntry 强制），
		// 且 Write 会校验它与行锁凭据的 account_id 一致。
		// 退款曾经只把它用在下方的 FundingLot 上，导致台账行被拒、整笔退款回滚。
		AccountID:         &acc.ID,
		UserID:            req.UserID,
		AccountType:       AccountTypeCash,
		EventType:         EventRefundCredit,
		ChangeCents:       req.AmountCents,
		BalanceAfterCents: acc.AvailableCents,
		Currency:          CurrencyCNY,
		SourceType:        "refund",
		SourceID:          &refundID,
		OperatorType:      "admin",
		OperatorID:        req.OperatorID,
		Remark:            req.Reason,
	}, lock)
	if err != nil {
		return 0, fmt.Errorf("finance: 写退款台账失败（整笔回滚）: %w", err)
	}

	// ── 5. 建批次 ──
	//
	// entry_id 是幂等键：同一台账行重复建批次会被唯一约束拒绝，
	// 从而挡住「重试导致余额与批次不一致」。
	entryID := entryNo
	if _, lerr := s.lots.CreateLot(tx, &FundingLot{
		AccountID:      acc.ID,
		UserID:         req.UserID,
		EntryID:        entryID,
		SourceType:     "refund",
		SourceID:       &refundID,
		AmountCents:    req.AmountCents,
		RemainingCents: req.AmountCents,
	}); lerr != nil {
		return 0, fmt.Errorf("finance: 建退款批次失败（整笔回滚，否则批次恒等式断裂）: %w", lerr)
	}

	return refundID, nil
}
