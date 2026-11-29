package billing

// 回调入账的分派器：按账单类型选择「购买入账」还是「充值入账」。
//
// # 为什么需要它
//
// 两类账单在验签之后的处理不同：
//
//	购买账单：支付单 succeeded + 账单 paid → 开通服务（afterPaid）
//	充值账单：支付单 succeeded + 账单 paid → 加余额 + 台账 + 充值凭证
//
// 回调链路只应有一个「已验签」入口（`CallbackHandler`）。如果为充值
// 另写一条 HTTP 入口，就会出现两套验签、两套限流、两套幂等——
// 其中一套迟一天修，另一套就是漏洞。
//
// 因此这里复用同一条已验签入口，在**入账之前**按支付单所属账单的类型分流。
//
// # 为什么查账单类型用只读
//
// 分派只决定「走哪条入账」，真正的权威状态判断（unpaid/paid、金额恒等式）
// 仍由两条入账服务在事务内行锁重读完成。这里用普通读是为了不在分派阶段
// 就占住行锁——两条入账路径各自会再锁一次，提前锁会让锁跨度变长且易死锁。

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// SettlementTarget 是分派所需的最小读能力：按商户单号查账单类型。
type SettlementTarget interface {
	// InvoiceTypeByOutTradeNo 返回该商户单号对应账单的类型；
	// 支付单或账单不存在时返回空串（由入账服务给出精确错误）。
	InvoiceTypeByOutTradeNo(ctx context.Context, outTradeNo string) (string, error)
}

// SplitSettlement 按账单类型把回调分派给购买或充值入账。
type SplitSettlement struct {
	target   SettlementTarget
	purchase CallbackSettler
	recharge CallbackSettler
}

// NewSplitSettlement 构造；三依赖必填（fail-closed）。
//
// `recharge` 为 nil 表示本部署不支持充值到账：此时充值账单的回调会返回
// 明确错误，而**不会**被误判成购买账单送去开通服务。
func NewSplitSettlement(
	target SettlementTarget, purchase, recharge CallbackSettler,
) (*SplitSettlement, error) {
	switch {
	case target == nil:
		return nil, errors.New("billing: SettlementTarget 不能为 nil（无法判断账单类型）")
	case purchase == nil:
		return nil, errors.New("billing: 购买入账服务不能为 nil")
	}
	return &SplitSettlement{target: target, purchase: purchase, recharge: recharge}, nil
}

// Settle 执行分派。
func (s *SplitSettlement) Settle(ctx context.Context, in *CallbackSettlementInput) (uint64, error) {
	if in == nil {
		return 0, errs.New(errs.CodePLTValidationFailed, "回调入账入参不能为空")
	}
	invType, err := s.target.InvoiceTypeByOutTradeNo(ctx, in.OutTradeNo)
	if err != nil {
		// 读失败必须上抛：分不清类型时**不能**猜成购买账单——
		// 那会把一张充值账单送进开通流程，打上「待退款」并丢掉加余额。
		return 0, fmt.Errorf("billing: 判断账单类型失败: %w", err)
	}

	// 空串 = 支付单/账单不存在。直接在这里拒绝，而不是落到购买入账：
	// 那条路径的报错是「支付单 X 不存在」，但**是在行锁内**才发现的，
	// 与「分派阶段就知道认不出」是两回事——后者能让日志一眼看出
	// 是「报文里的单号不认识」，不必再去追锁内细节。
	if invType == "" {
		return 0, errs.Newf(errs.CodeBILInvoiceStatusInvalid,
			"回调 out_trade_no %q 没有对应的账单", in.OutTradeNo)
	}

	if invType == InvoiceTypeRecharge {
		if s.recharge == nil {
			return 0, errs.New(errs.CodePLTInternal,
				"充值入账能力未接线（充值账单不得按购买账单入账）")
		}
		return s.recharge.Settle(ctx, in)
	}
	return s.purchase.Settle(ctx, in)
}

// rechargeSettlerAdapter 把充值入账适配成 `CallbackSettler`。
//
// 两者的入参只差一个字段：`CallbackSettlementInput.Channel` 在充值路径
// 不需要（充值账单只认 `out_trade_no` 与金额，通道已由支付单承载）。
// 用适配器而不是让 `RechargeSettlementService` 多实现一个同名字段不同的
// 方法：Go 不允许同名不同签名，混在同一个类型上只会让调用点各自猜该用哪个。
type rechargeSettlerAdapter struct {
	inner *RechargeSettlementService
}

// NewRechargeSettler 把充值入账包装成回调可分派的入账器。
func NewRechargeSettler(inner *RechargeSettlementService) (CallbackSettler, error) {
	if inner == nil {
		return nil, errors.New("billing: RechargeSettlementService 不能为 nil")
	}
	return &rechargeSettlerAdapter{inner: inner}, nil
}

func (a *rechargeSettlerAdapter) Settle(
	ctx context.Context, in *CallbackSettlementInput,
) (uint64, error) {
	if in == nil {
		return 0, errs.New(errs.CodePLTValidationFailed, "回调入账入参不能为空")
	}
	return a.inner.Settle(ctx, &RechargeSettlementInput{
		OutTradeNo:     in.OutTradeNo,
		GatewayTradeNo: in.GatewayTradeNo,
		AmountCents:    in.AmountCents,
		PaidAt:         in.PaidAt,
	})
}
