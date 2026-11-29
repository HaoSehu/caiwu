package billing

// 支付回调入账：验签之后把「网关说已付款」落成「支付单 succeeded + 账单 paid」。
//
// # 为什么与 CallbackService 分开
//
// CallbackService 只做验签、审计与幂等占位（它不 import 支付写仓储）；
// 入账需要支付单行锁、账单行锁与金额核对，属于资金写路径。拆开后：
//   - 验签失败永远不会进入资金写路径；
//   - 入账失败不会把审计凭证回滚（凭证已独立落盘）；
//   - 幂等键与状态推进集中在同一条事务里。
//
// # 入账不变量
//
//  1. 只认 `out_trade_no`（与 payment_no 同值）：从 body 里取网关签过名的字段；
//  2. 回调金额必须**等于**支付单金额，且支付单金额必须等于账单尚欠金额
//     （本实现不支持部分第三方支付；混付走独立链路）；
//  3. 支付单已 succeeded → 幂等返回账单 ID，不重复 MarkPaid；
//  4. 账单已 paid → 视为并发/重复，幂等成功；
//  5. 已退款/已取消账单 → 拒绝入账。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// CallbackSettlementInput 是一次回调的入账入参（已验签、已归一化）。
type CallbackSettlementInput struct {
	Channel        PaymentChannel
	OutTradeNo     string
	GatewayTradeNo string
	// AmountCents 是网关声明的实收金额（支付宝元已换算为分，微微信 amount.total）。
	AmountCents int64
	// PaidAt 是网关支付时间；缺失时调用方取服务端时间。
	PaidAt time.Time
}

// PaymentSettlementRepository 是入账所需的支付写能力面。
type PaymentSettlementRepository interface {
	GetByOutTradeNoForUpdate(ctx context.Context, outTradeNo string) (*Payment, error)
	MarkSucceeded(ctx context.Context, id uint64, gatewayTradeNo string, paidAt time.Time) error
}

// CallbackSettlementService 把已验签回调落成资金事实。
type CallbackSettlementService struct {
	payments PaymentSettlementRepository
	invoices InvoiceLockedReader
	updater  InvoiceUpdater
	tx       TxRunner
	auditor  Auditor
	// afterPaid 是入账成功后的履约触发（可选，装配一次）。
	afterPaid func(ctx context.Context, invoiceID uint64)
	// prepaid 是「该账单已用余额预扣了多少」的反查能力（可选）。
	//
	// 注入后支持**混付**入账：账单先被余额预扣一部分、剩下的由网关收，
	// 回调只能带回网关那部分的金额。没有它时就走原有的「回调金额 == 尚欠全额」
	// 严格口径（纯网关支付）。
	//
	// 不注入时行为与以前完全一致——这是刻意的：未接混付的部署不该
	// 因为「多查一次台账」而改变纯网关路径的错误语义。
	prepaid BalancePrepaidReader
}

// BalancePrepaidReader 反查某张账单已被余额预扣的金额（分）。
//
// 由 `cmd/adapter` 用 `finance_ledger_entries` 的
// `source_type='billing_invoice_payment' AND source_id=invoiceID` 实现：
// 那正是 `BalanceBridge.Deduct` 写入的口径（见 `billing_balance.go`）。
//
// 返回值必须只统计**消费类**（负数）台账行：同一 source 下还可能有
// 回补行（`billing_payment_restore`，正数），把它算进来会让混付金额虚高。
type BalancePrepaidReader interface {
	PrepaidByInvoice(ctx context.Context, invoiceID uint64) (int64, error)
}

// WithPrepaidReader 启用混付入账（装配期调用一次）。
func (s *CallbackSettlementService) WithPrepaidReader(r BalancePrepaidReader) error {
	if s == nil {
		return errors.New("billing: 入账服务未初始化")
	}
	if r == nil {
		return errors.New("billing: BalancePrepaidReader 不能为 nil")
	}
	if s.prepaid != nil {
		return errors.New("billing: BalancePrepaidReader 已装配，不允许重复改写")
	}
	s.prepaid = r
	return nil
}

// NewCallbackSettlementService 构造；所有依赖 fail-closed。
func NewCallbackSettlementService(
	payments PaymentSettlementRepository,
	invoices InvoiceLockedReader,
	updater InvoiceUpdater,
	tx TxRunner,
	auditor Auditor,
) (*CallbackSettlementService, error) {
	switch {
	case payments == nil:
		return nil, errors.New("billing: PaymentSettlementRepository 不能为 nil")
	case invoices == nil:
		return nil, errors.New("billing: InvoiceLockedReader 不能为 nil（入账必须行锁读账单）")
	case updater == nil:
		return nil, errors.New("billing: InvoiceUpdater 不能为 nil")
	case tx == nil:
		return nil, errors.New("billing: TxRunner 不能为 nil（支付单与账单必须同事务）")
	case auditor == nil:
		return nil, errors.New("billing: Auditor 不能为 nil")
	}
	return &CallbackSettlementService{
		payments: payments, invoices: invoices, updater: updater,
		tx: tx, auditor: auditor,
	}, nil
}

// SetAfterPaid 装配入账成功后的履约触发；只允许一次。
func (s *CallbackSettlementService) SetAfterPaid(fn func(ctx context.Context, invoiceID uint64)) error {
	if s == nil {
		return errors.New("billing: CallbackSettlementService 为 nil")
	}
	if fn == nil {
		return errors.New("billing: AfterPaid 不能为 nil")
	}
	if s.afterPaid != nil {
		return errors.New("billing: AfterPaid 已装配，不允许重复改写")
	}
	s.afterPaid = fn
	return nil
}

// Settle 执行入账，返回账单 ID。
func (s *CallbackSettlementService) Settle(ctx context.Context, in *CallbackSettlementInput) (uint64, error) {
	if in == nil {
		return 0, errs.New(errs.CodePLTValidationFailed, "回调入账入参不能为空")
	}
	if !in.Channel.IsRealGateway() {
		return 0, errs.Newf(errs.CodeBILPaymentGatewayDisabled, "通道 %q 不是第三方网关", in.Channel)
	}
	if in.OutTradeNo == "" {
		return 0, errs.New(errs.CodePLTValidationFailed, "回调缺少 out_trade_no，无法定位支付单")
	}
	if in.AmountCents <= 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, "回调缺少有效的实收金额")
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
				"支付单 %q 不存在（回调 out_trade_no 与本地支付单不匹配）", in.OutTradeNo)
		}
		if p.Channel != in.Channel {
			return errs.Newf(errs.CodeBILPaymentGatewayDisabled,
				"支付单 %d 通道为 %q，回调通道为 %q", p.ID, p.Channel, in.Channel)
		}
		if p.AmountCents != in.AmountCents {
			return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"回调金额 %d 分与支付单金额 %d 分不一致", in.AmountCents, p.AmountCents)
		}
		invoiceID = p.InvoiceID

		switch p.Status {
		case PaymentSucceeded:
			// 重复回调：同一网关流水号幂等成功；不同流水号说明数据被串用。
			if in.GatewayTradeNo != "" && p.GatewayTradeNo != "" && in.GatewayTradeNo != p.GatewayTradeNo {
				return errs.Newf(errs.CodeBILPaymentAlreadySucceeded,
					"支付单 %d 已由网关流水号 %q 完成，本次 %q 冲突", p.ID, p.GatewayTradeNo, in.GatewayTradeNo)
			}
			return nil
		case PaymentPending:
			// 继续下方入账
		default:
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"支付单 %d 状态为 %q，不允许回调入账", p.ID, p.Status)
		}

		inv, err := s.invoices.GetForUpdate(txCtx, p.InvoiceID)
		if err != nil {
			return fmt.Errorf("billing: 行锁读取账单失败: %w", err)
		}
		if inv == nil {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid, "支付单 %d 关联的账单不存在", p.ID)
		}
		switch inv.Status {
		case InvoicePaid:
			// 并发/重复：账单已由另一笔支付落账，幂等成功。
			return nil
		case InvoiceUnpaid:
			// 允许入账
		default:
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 状态为 %q，不允许第三方回调入账", inv.InvoiceNo, inv.Status)
		}

		outstanding, err := inv.OutstandingCents()
		if err != nil {
			return err
		}
		// 余额预扣部分：只有注入 `prepaid` 时才查（纯网关部署行为不变）。
		var prepaid int64
		if s.prepaid != nil {
			prepaid, err = s.prepaid.PrepaidByInvoice(txCtx, inv.ID)
			if err != nil {
				return fmt.Errorf("billing: 反查账单 %s 的余额预扣失败: %w", inv.InvoiceNo, err)
			}
		}
		// 金额恒等式：**余额预扣 + 网关实收 == 尚欠全额**。
		//
		// 纯网关支付时 prepaid 为 0，退化成原来的严格相等；
		// 混付时网关只收差额（`mix_payment.go` 的 gatewayCents），
		// 若仍按「回调 == 尚欠」判定，混付**永远无法入账**。
		//
		// 负数是数据损坏（预扣比尚欠还多），必须报错而不是算出一个负的补足。
		if prepaid < 0 {
			return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"账单 %s 的余额预扣为负（%d 分），账本已损坏", inv.InvoiceNo, prepaid)
		}
		if prepaid > outstanding {
			return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"账单 %s 的余额预扣 %d 分超过尚欠 %d 分（账本不一致）",
				inv.InvoiceNo, prepaid, outstanding)
		}
		if in.AmountCents != outstanding-prepaid {
			return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"回调实收 %d 分与账单 %s 待网关金额 %d 分不一致（尚欠 %d，余额已预扣 %d）",
				in.AmountCents, inv.InvoiceNo, outstanding-prepaid, outstanding, prepaid)
		}
		// 账单先校验、支付单后推进：账单已退款/取消时，支付单必须保持
		// pending/cancelled 原状，不能出现「账单退钱、支付单 succeeded」。
		if err := s.payments.MarkSucceeded(txCtx, p.ID, in.GatewayTradeNo, paidAt); err != nil {
			return err
		}
		// 落账金额含余额部分：混付的 `paid_cents` 必须等于 `payable_cents`，
		// 否则账单会永久差「余额那一截」，`PartiallyPaid()` 恒真。
		newPaid := inv.PaidCents + prepaid + in.AmountCents
		if err := s.updater.MarkPaid(txCtx, inv.ID, newPaid, paidAt); err != nil {
			return fmt.Errorf("billing: 账单 %s 落账失败: %w", inv.InvoiceNo, err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	if err := s.auditor.Record(ctx, "billing.callback.settled", "invoice", invoiceID,
		fmt.Sprintf("回调入账 channel=%s out_trade_no=%s trade_no=%s amount_cents=%d",
			in.Channel, in.OutTradeNo, in.GatewayTradeNo, in.AmountCents)); err != nil {
		// 资金已落账；审计失败必须暴露但不能回滚（调用方按 5xx 让网关重试，
		// 重复回调走幂等分支后仍会尝试补写审计）。
		return invoiceID, fmt.Errorf("billing: 回调已入账但审计写入失败，需补记: %w", err)
	}

	// 履约触发（事务外）：应答先于开通成本收益；开通失败不回滚支付。
	if s.afterPaid != nil {
		s.afterPaid(context.WithoutCancel(ctx), invoiceID)
	}
	return invoiceID, nil
}
