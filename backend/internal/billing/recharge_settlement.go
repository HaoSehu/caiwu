package billing

// 充值到账（`recharges` 的写路径）。
//
// # 为什么必须与 `callback_settlement` 分开
//
// 购买账单走「支付单 succeeded + 账单 paid → 开通服务」，
// 充值账单走「支付单 succeeded + 账单 paid → **加余额** + 台账 + 充值凭证」。
// 两者共享前半段（行锁、金额核对、CAS 推进），但后半段完全不同：
//
//   - 充值账单**没有商品**（`product_id` 为 NULL），若交给 `ActivateService`，
//     它会在「账单没有关联商品，无法履约」处失败并打成 `requires_refund` ——
//     表现是「钱到账了，运营却看到一笔待退款」。
//   - 充值的资金去向是**用户余额**，而不是服务实例。
//
// 因此这里提供一条独立、幂等的到账路径，由装配层在 `afterPaid` 里按
// `invoice.type` 分流（见 `cmd/api/routes.go` 的分派）。
//
// # 幂等
//
// 三层冗余，任一层命中即视为已完成：
//  1. 支付单已是 `succeeded`（`MarkSucceeded` 的 CAS 返回 0 行）；
//  2. 账单已是 `paid`（`MarkPaid` 的 CAS 返回 0 行）；
//  3. `billing_recharge_records.uk_payment (payment_id)` 唯一键冲突。
//
// 第 3 层是最后一道：前两层都要先读到「未完成」，而并发重放可能在
// 两次读之间都通过检查。唯一键让「加两次余额」在 DB 层就不可能发生。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// RechargeSettlementInput 是一次充值到账的入参（已验签、已归一）。
type RechargeSettlementInput struct {
	// OutTradeNo 是网关带回的本地支付单号（= `billing_payments.payment_no`）。
	OutTradeNo string
	// GatewayTradeNo 是网关流水号（回调幂等去重用）。
	GatewayTradeNo string
	// AmountCents 是网关声明的实收金额（整数分）。
	AmountCents int64
	// PaidAt 是网关支付时间；缺失时调用方取服务端时间。
	PaidAt time.Time
}

// RechargeSettlementRepository 是充值到账所需的写入能力面。
//
// 收窄而不是直接依赖 `PaymentRepository` + `InvoiceUpdater`：
// 到账只需要「按商户单号行锁读支付单」「推进支付单」「推进账单」「写充值凭证」四件事。
type RechargeSettlementRepository interface {
	PaymentSettlementRepository
	// GetInvoiceForUpdate 在事务内行锁读账单（与支付路径同一能力面）。
	GetInvoiceForUpdate(ctx context.Context, invoiceID uint64) (*Invoice, error)
	// MarkPaid 把账单置为已付（CAS: status='unpaid'）。
	MarkPaid(ctx context.Context, invoiceID uint64, paidCents int64, paidAt time.Time) error
	// InsertRechargeRecord 写 `billing_recharge_records`。
	//
	// **必须由 `uk_payment` 提供幂等**：重复写入返回包装了
	// `ErrRechargeRecordDuplicate` 的错误，调用方据此判定「已入账」。
	InsertRechargeRecord(ctx context.Context, rec *RechargeRecordInput) error
}

// RechargeRecordInput 是一条充值凭证的写入形状（对齐 `billing_recharge_records`）。
type RechargeRecordInput struct {
	RecordNo  string
	UserID    uint64
	InvoiceID uint64
	PaymentID uint64
	// AccountTransactionID 是 finance 台账行 ID（跨域引用，不建 FK）。
	AccountTransactionID uint64
	AmountCents          int64
	Currency             string
	// Scene 取值 `recharge`（用户自助充值）。
	Scene string
	// EntryType 取值 `third_party_payment`。
	EntryType string
	Remark    string
	TraceID   string
}

// ErrRechargeRecordDuplicate 表示该支付单已有充值凭证（已入账）。
var ErrRechargeRecordDuplicate = errors.New("billing: 充值凭证已存在（该支付单已入账）")

// BalanceCreditSink 是「把钱加到用户余额」的跨域能力，由 finance 实现。
//
// 领域内不 import finance（域隔离）：接口在消费方定义，实现方按结构满足。
// 返回台账行 ID 供充值凭证引用（`account_transaction_id`）。
type BalanceCreditSink interface {
	// CreditRecharge 在**调用方事务内**给用户余额加款并写台账。
	//
	// 实现必须：
	//   - 走 `ApplyDeltaWithLock` + `LedgerService.Write`（钱动了必须有台账）；
	//   - 用 `EventRecharge` 事件类型、`source_type='recharge'`、
	//     `source_id=paymentID`（让台账能回答「这笔钱为哪笔支付入的」）；
	//   - 建批次（`RecordCredit`），保持 `Σ 批次剩余 = 余额` 恒等式。
	CreditRecharge(ctx context.Context, userID uint64, amountCents int64, paymentID uint64, remark string) (entryID uint64, err error)
}

// RechargeSettlementService 把已验签的充值回调落成「余额增加 + 台账 + 凭证」。
type RechargeSettlementService struct {
	payments RechargeSettlementRepository
	balance  BalanceCreditSink
	tx       TxRunner
	auditor  Auditor
}

// NewRechargeSettlementService 构造；所有依赖 fail-closed。
func NewRechargeSettlementService(
	payments RechargeSettlementRepository,
	balance BalanceCreditSink,
	tx TxRunner,
	auditor Auditor,
) (*RechargeSettlementService, error) {
	switch {
	case payments == nil:
		return nil, errors.New("billing: RechargeSettlementRepository 不能为 nil")
	case balance == nil:
		return nil, errors.New("billing: BalanceCreditSink 不能为 nil（充值到账必须能加余额）")
	case tx == nil:
		return nil, errors.New("billing: TxRunner 不能为 nil（余额与账单必须同事务）")
	case auditor == nil:
		return nil, errors.New("billing: Auditor 不能为 nil")
	}
	return &RechargeSettlementService{payments: payments, balance: balance, tx: tx, auditor: auditor}, nil
}

// Settle 执行充值到账，返回账单 ID。
//
// 幂等语义与 `CallbackSettlementService.Settle` 对齐：重复调用返回成功，
// 不重复加钱。
func (s *RechargeSettlementService) Settle(ctx context.Context, in *RechargeSettlementInput) (uint64, error) {
	if in == nil {
		return 0, errs.New(errs.CodePLTValidationFailed, "充值到账入参不能为空")
	}
	if in.OutTradeNo == "" {
		return 0, errs.New(errs.CodePLTValidationFailed, "充值到账缺少 out_trade_no")
	}
	if in.AmountCents <= 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, "充值到账缺少有效的实收金额")
	}
	paidAt := in.PaidAt
	if paidAt.IsZero() {
		paidAt = time.Now().UTC()
	}

	var invoiceID uint64
	err := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
		p, err := s.payments.GetByOutTradeNoForUpdate(txCtx, in.OutTradeNo)
		if err != nil {
			return fmt.Errorf("billing: 行锁读取支付单失败: %w", err)
		}
		if p == nil {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"支付单 %q 不存在（充值回调 out_trade_no 不匹配）", in.OutTradeNo)
		}
		// 充值支付必须挂在充值账单上：挂到购买账单说明报文与本地单不一致，
		// 继续处理会把「购买」的钱补成余额。
		invoiceID = p.InvoiceID

		inv, err := s.payments.GetInvoiceForUpdate(txCtx, p.InvoiceID)
		if err != nil {
			return fmt.Errorf("billing: 行锁读取账单失败: %w", err)
		}
		if inv == nil {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid, "支付单 %d 关联的账单不存在", p.ID)
		}
		if inv.Type != InvoiceTypeRecharge {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 类型为 %q，不是充值账单（不得按充值入账）", inv.InvoiceNo, inv.Type)
		}
		if inv.Status == InvoicePaid {
			// 并发/重复：已入账，幂等成功。不再加钱、不再写凭证。
			return nil
		}
		if inv.Status != InvoiceUnpaid {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"充值账单 %s 状态为 %q，不允许入账", inv.InvoiceNo, inv.Status)
		}
		if p.AmountCents != in.AmountCents {
			return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"充值回调金额 %d 分与支付单金额 %d 分不一致", in.AmountCents, p.AmountCents)
		}
		outstanding, err := inv.OutstandingCents()
		if err != nil {
			return err
		}
		if in.AmountCents != outstanding {
			return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"充值实收 %d 分与账单 %s 尚欠 %d 分不一致",
				in.AmountCents, inv.InvoiceNo, outstanding)
		}

		// 1) 支付单推进（CAS）。
		//
		// 只在**读到的状态是 pending** 时推进。already-succeeded 的情形
		// 由上面的账单分支提前拦下（账单已 paid 直接幂等返回）；
		// 因此这里的状态异常是真实的并发冲突，必须上抛而不是吞掉。
		if p.Status == PaymentPending {
			if in.GatewayTradeNo == "" {
				return errs.New(errs.CodePLTValidationFailed, "充值到账缺少网关流水号")
			}
			if merr := s.payments.MarkSucceeded(txCtx, p.ID, in.GatewayTradeNo, paidAt); merr != nil {
				return fmt.Errorf("billing: 充值支付单 %d 置为成功失败: %w", p.ID, merr)
			}
		} else if p.Status != PaymentSucceeded {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"充值支付单 %d 状态为 %q，不允许入账", p.ID, p.Status)
		}

		// 2) 加余额 + 写台账（同一事务）
		remark := fmt.Sprintf("账户充值 %s", p.PaymentNo)
		entryID, cerr := s.balance.CreditRecharge(txCtx, p.UserID, in.AmountCents, p.ID, remark)
		if cerr != nil {
			return fmt.Errorf("billing: 充值加余额失败: %w", cerr)
		}

		// 3) 账单置已付（CAS: unpaid → paid）
		newPaid := inv.PaidCents + in.AmountCents
		if merr := s.payments.MarkPaid(txCtx, inv.ID, newPaid, paidAt); merr != nil {
			return fmt.Errorf("billing: 充值账单 %s 落账失败: %w", inv.InvoiceNo, merr)
		}

		// 4) 充值凭证（唯一键 uk_payment 是最后一道幂等）
		rec := &RechargeRecordInput{
			RecordNo:             rechargeRecordNo(p),
			UserID:               p.UserID,
			InvoiceID:            inv.ID,
			PaymentID:            p.ID,
			AccountTransactionID: entryID,
			AmountCents:          in.AmountCents,
			Currency:             paymentCurrencyOrCNY(inv.Currency),
			Scene:                "recharge",
			EntryType:            "third_party_payment",
			Remark:               remark,
			TraceID:              p.GatewayKey,
		}
		if rerr := s.payments.InsertRechargeRecord(txCtx, rec); rerr != nil {
			// 凭证唯一键冲突 = **另一笔事务**已为同一支付单写过凭证，
			// 本事务内的「加余额」是重复的，必须**回滚**。
			//
			// 早先这里 `return nil` 提交事务，等于把重复加的余额落库：
			// 并发重放时用户被加两次钱，而凭证只有一条——差额永远查不平。
			//
			// 回滚后由调用方按「已入账」处理（幂等成功），不再重试加钱。
			return fmt.Errorf("%w: %w", ErrRechargeRecordDuplicate, rerr)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrRechargeRecordDuplicate) {
			// 另一笔事务已完成入账，本事务（含重复加余额）已回滚。
			// 对调用方而言这就是**幂等成功**：钱已经在账上，不必再做什么。
			//
			// 这里不写 `billing.recharge.settled` 审计：真正的入账由那笔
			// 成功的事务记录，重复方不该再留一条「已结算」的痕迹。
			return invoiceID, nil
		}
		return 0, err
	}

	if aerr := s.auditor.Record(ctx, "billing.recharge.settled", "invoice", invoiceID,
		fmt.Sprintf("充值到账 out_trade_no=%s trade_no=%s amount_cents=%d",
			in.OutTradeNo, in.GatewayTradeNo, in.AmountCents)); aerr != nil {
		// 资金已落账；审计失败必须暴露但不能回滚。
		return invoiceID, fmt.Errorf("billing: 充值已入账但审计写入失败，需补记: %w", aerr)
	}
	return invoiceID, nil
}

// rechargeRecordNo 生成充值凭证号（`RC` + 支付单号后缀 + 时间）。
//
// 用支付单号派生而不是随机串：同一笔充值重放时得到同一个号，
// 与 `uk_record_no` 一起构成第二道幂等。
func rechargeRecordNo(p *Payment) string {
	base := p.PaymentNo
	if base == "" {
		base = fmt.Sprintf("P%d", p.ID)
	}
	return "RC" + base
}

// paymentCurrencyOrCNY 兜底币种（历史数据可能为空）。
func paymentCurrencyOrCNY(c string) string {
	if c == "" {
		return CurrencyCNY
	}
	return c
}
