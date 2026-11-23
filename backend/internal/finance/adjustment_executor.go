// 手工调账的**执行**：审批通过后把余额变动与台账行在同一事务里落库。
//
// # 双人复核的完整链路
//
//	① POST …/manual_adjustments  申请人提交 → 写 pending 单
//	② POST …/{id}/approve        复核人**用自己的令牌**发起 → pending → approved
//	③ 执行                        余额 + 台账同事务 → approved → executed
//
// ② 与 ③ 可以合并为一次请求（复核人批准即执行），但**绝不能**让申请人
// 在同一次请求里既申请又批准——那样双人复核退化为「调用方填个 ID」。
package finance

import (
	"context"
	"errors"
	"strconv"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// LedgerWriter 是执行调账时写台账所需的最小能力。
//
// **签名必须带 `*AccountLock`**：`LedgerService.Write` 要求它来断言
// `balance_after` 与加锁时刻余额一致（D-5 的 TOCTOU 修复）。lock 只能
// 由 `ApplyDelta` 的内部回调提供，装配层原样转交给 `Write` 即可。
type LedgerWriter func(ctx context.Context, entry *LedgerEntry, lock *AccountLock) (uint64, error)

// AdjustmentExecutor 执行已复核的调账。
type AdjustmentExecutor struct {
	adjustments *ManualAdjustmentService
	accounts    *AccountService
	writeLedger LedgerWriter
	auditor     OpsAuditor
	clock       func() time.Time
}

// NewAdjustmentExecutor 构造。
//
// 四个依赖全部必填：调账单（状态机）、账户（改余额）、台账（留痕）、
// 审计（运营可见）。缺任一都不该构造成功——那会让某一步静默缺失。
func NewAdjustmentExecutor(adjustments *ManualAdjustmentService, accounts *AccountService,
	writeLedger LedgerWriter, auditor OpsAuditor, clock func() time.Time) (*AdjustmentExecutor, error) {
	switch {
	case adjustments == nil:
		return nil, errors.New("finance: ManualAdjustmentService 不能为 nil")
	case accounts == nil:
		return nil, errors.New("finance: AccountService 不能为 nil（调账必须改余额）")
	case writeLedger == nil:
		return nil, errors.New("finance: LedgerWriter 不能为 nil（余额变动必须写台账）")
	case auditor == nil:
		return nil, errors.New("finance: OpsAuditor 不能为 nil（调账必须留痕）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &AdjustmentExecutor{adjustments: adjustments, accounts: accounts,
		writeLedger: writeLedger, auditor: auditor, clock: clock}, nil
}

// Request 提交一张待复核的调账单。
//
// 金额符号在这里换算：契约是 `direction(credit|debit) + 正数`，
// 领域模型是 `正=调增、负=调减`。
func (e *AdjustmentExecutor) Request(ctx context.Context, userID uint64,
	direction string, amountCents int64, reason string, requestedBy uint64) (*ManualAdjustment, error) {
	switch direction {
	case "credit":
	case "debit":
		amountCents = -amountCents
	default:
		return nil, errs.New(errs.CodeFINAmountInvalid, "direction 必须是 credit 或 debit")
	}
	a := &ManualAdjustment{
		UserID:      userID,
		AmountCents: amountCents,
		Reason:      reason,
		RequestedBy: requestedBy,
		Status:      AdjPending,
		CreatedAt:   e.clock().UTC(),
	}
	id, err := e.adjustments.Request(ctx, a)
	if err != nil {
		return nil, err
	}
	a.ID = id
	return a, nil
}

// Execute 执行一张**已复核**的调账单，返回台账行 ID。
//
// # 顺序与失败语义
//
//  1. 读单据：executed 直接返回既有台账行（幂等）；非 approved 拒绝；
//  2. `ApplyDelta`：余额 + 台账**同事务**（回调里写台账）；
//  3. `MarkExecuted`：CAS approved → executed，写 ledger_entry_id；
//  4. 审计。
//
// 第 3 步失败时余额与台账**已经提交**。这是可接受的：钱确实动了、台账有据
// 可查，只是单据停在 approved。返回错误让人工核对，**不回滚余额**——
// 回滚要写第二条反向台账，反而制造更大混乱。
func (e *AdjustmentExecutor) Execute(ctx context.Context, adjustmentID, operatorID uint64) (uint64, error) {
	a, err := e.adjustments.repo.Get(ctx, adjustmentID)
	if err != nil {
		return 0, err
	}
	switch a.Status {
	case AdjExecuted:
		if a.LedgerEntryID != nil {
			return *a.LedgerEntryID, nil // 幂等
		}
		return 0, errs.New(errs.CodePLTInternal,
			"调账单已标记执行但没有台账行（数据不一致，需人工核对）")
	case AdjApproved:
	default:
		return 0, errs.Newf(errs.CodeFINAmountInvalid,
			"调账单状态为 %s，只有 approved 可执行", a.Status)
	}

	var ledgerEntryID uint64
	_, err = e.accounts.ApplyDelta(ctx, a.UserID, CurrencyCNY, a.AmountCents,
		func(txCtx context.Context, lock *AccountLock) error {
			id, werr := e.writeLedger(txCtx, adjustmentLedgerEntry(a, lock), lock)
			if werr != nil {
				return werr
			}
			ledgerEntryID = id
			return nil
		})
	if err != nil {
		return 0, err
	}
	if ledgerEntryID == 0 {
		return 0, errs.New(errs.CodePLTInternal,
			"调账台账写入成功但未返回行 ID（实现缺陷，需人工核对）")
	}

	n, merr := e.adjustments.repo.MarkExecuted(ctx, adjustmentID, ledgerEntryID)
	if merr != nil {
		return 0, merr
	}
	if n == 0 {
		return 0, errs.New(errs.CodePLTInternal,
			"调账余额已变动但单据状态未推进（并发执行），需人工核对")
	}

	// 审计失败不影响已完成的资金变动，但必须让调用方知道。
	if aerr := e.auditor.RecordOps(ctx, &OpsAudit{
		ActorType: "admin",
		ActorID:   operatorID,
		Action:    "finance.manual_adjustment",
		SubjectType: "adjustment_request",
		SubjectID: adjustmentID,
		Detail:    adjustmentAuditDetail(a, ledgerEntryID),
	}); aerr != nil {
		return ledgerEntryID, errs.New(errs.CodePLTInternal,
			"调账已执行但审计写入失败（需人工补审计）").WithCause(aerr)
	}
	return ledgerEntryID, nil
}

// adjustmentLedgerEntry 由调账单构造台账行。
//
// 事件类型按符号区分（调增 / 调减），这样「按事件类型汇总」时能直接分开；
// `SourceID` 指向调账单，`SourceType` 固定 —— 三者共同构成可追溯链路。
func adjustmentLedgerEntry(a *ManualAdjustment, lock *AccountLock) *LedgerEntry {
	event := EventManualCredit
	if a.AmountCents < 0 {
		event = EventManualDebit
	}
	adjustmentID := a.ID
	var approvedBy uint64
	if a.ApprovedBy != nil {
		approvedBy = *a.ApprovedBy
	}
	return &LedgerEntry{
		UserID:       a.UserID,
		AccountType:  AccountTypeCash,
		EventType:    event,
		ChangeCents:  a.AmountCents,
		Currency:     CurrencyCNY,
		SourceType:   "adjustment_request",
		SourceID:     &adjustmentID,
		OperatorType: "admin",
		OperatorID:   &approvedBy,
		Remark:       a.Reason,
		CreatedAt:    time.Now().UTC(),
	}
}

// adjustmentAuditDetail 组装审计说明。
func adjustmentAuditDetail(a *ManualAdjustment, ledgerEntryID uint64) string {
	dir := "调增"
	amount := a.AmountCents
	if amount < 0 {
		dir = "调减"
		amount = -amount
	}
	return dir + " " + strconv.FormatInt(amount, 10) + " 分；会员 " +
		strconv.FormatUint(a.UserID, 10) + "；调账单 " + strconv.FormatUint(a.ID, 10) +
		"；台账行 " + strconv.FormatUint(ledgerEntryID, 10)
}
