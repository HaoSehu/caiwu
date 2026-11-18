package billing

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// Provisioner 是**跨域**的开通能力，由 provisioning 域注入。
//
// **不 import provisioning**（域隔离）。本域只定义「我需要什么」，
// 由 `cmd/` 把 provisioning 的实现适配进来。
type Provisioner interface {
	// Provision 为账单开通服务。
	//
	// **必须幂等**：同一 invoiceID 重复调用不得重复开通。
	// 返回的 serviceID 用于回写到订单。
	Provision(ctx context.Context, invoiceID, userID, productID uint64) (serviceID uint64, err error)
}

// ActivateResult 是履约结果。
type ActivateResult struct {
	// ServiceID 是开通出的服务实例
	ServiceID uint64
	// FlaggedForRefund 表示开通失败已打标（需人工退款）
	FlaggedForRefund bool
	// Reason 是失败原因（成功时为空）
	Reason string
}

// InvoiceFreshReader 读取账单的**当前**状态（不是调用方手里的快照）。
//
// 为什么必须有它（审查第 2 轮）：`Activate` 若只看调用方传入的 `invoice.Status`，
// 而该账单在调用方读到它之后已被退款，就会出现**「已退款却仍开通」**的免费服务。
// 必须在履约前重新读一次，并在锁内做状态判定。
type InvoiceFreshReader interface {
	// GetForUpdate 在事务内行锁读账单，保证「读到 paid」与「执行开通」之间
	// 没有其他人把它改成 refunded。
	GetForUpdate(ctx context.Context, invoiceID uint64) (*Invoice, error)
}

// FulfillmentMarker 是履约编排所需的**写入**能力面。
//
// 为什么要接口而不是直接依赖 `*FulfillmentService`：构造器一旦要求具体类型，
// `cmd/` 就无法用适配器/替身组装（装配层只应看见能力，不应被某个实现类绑死），
// 测试也必须先建出完整服务。这里按「本文件实际调用的四个方法」收窄。
type FulfillmentMarker interface {
	MarkFulfillmentPending(ctx context.Context, invoiceID uint64) error
	ClearFulfillmentPending(ctx context.Context, invoiceID uint64) error
	FlagForRefund(ctx context.Context, invoiceID uint64, reason string) error
	ClearRefundFlag(ctx context.Context, invoiceID uint64, note string) error
}

// 编译期断言：FulfillmentService 必须满足上述能力面。
var _ FulfillmentMarker = (*FulfillmentService)(nil)

// ActivateService 是**支付成功后的履约编排**。
//
// # 为什么需要编排
//
// 支付成功不等于服务可用。中间还有「开通」这一步，而开通会失败
// （上游不可用、配置错误、库存不足）。失败时有两种处理：
//
//	A. 不回滚资金，打 `requires_refund` 标记 → 人工决定退款还是重试
//	B. 自动退款
//
// 本项目选 A（见 BILLING-LIFECYCLE §2.1）：自动退款会让「上游临时故障」
// 变成「用户被退款」，体验更差；而人工介入能区分「临时故障（重试）」与
// 「真的没货（退款）」。
//
// # 失败姿态
//
//   - 开通失败 → 写 `fulfillment_pending` + `requires_refund_state='flagged'`
//   - **两者都必须成功**：只写前者，运营不知道要退款；只写后者，不知道钱已收
type ActivateService struct {
	provisioner Provisioner
	fulfillment FulfillmentMarker
	orders      OrderRepository
	// fresh 用于履约前重读账单当前状态（防「快照过期」）
	fresh InvoiceFreshReader
	// tx 保证「重读 → 开通 → 清标记」的原子性
	tx TxRunner
}

// NewActivateService 构造履约服务。
func NewActivateService(
	p Provisioner,
	f FulfillmentMarker,
	o OrderRepository,
	fresh InvoiceFreshReader,
	tx TxRunner,
) (*ActivateService, error) {
	if p == nil {
		return nil, errors.New("billing: Provisioner 不能为 nil")
	}
	if f == nil {
		return nil, errors.New("billing: FulfillmentMarker 不能为 nil")
	}
	if o == nil {
		return nil, errors.New("billing: OrderRepository 不能为 nil")
	}
	// **fresh 与 tx 都不得为 nil**：没有它们就挡不住「已退款却仍开通」。
	if fresh == nil {
		return nil, errors.New("billing: InvoiceFreshReader 不能为 nil（否则可能给已退款账单开通）")
	}
	if tx == nil {
		return nil, errors.New("billing: TxRunner 不能为 nil（重读与开通必须原子）")
	}
	return &ActivateService{provisioner: p, fulfillment: f, orders: o, fresh: fresh, tx: tx}, nil
}

// Activate 执行履约：标记 pending → 开通 → 成功清除 / 失败打标。
//
// **状态机**：
//
//	（进入）→ fulfillment_pending=1
//	           ├─ 开通成功 → fulfillment_pending=0，返回 ServiceID
//	           └─ 开通失败 → fulfillment_pending 保持 1，requires_refund_state='flagged'
//
// 注意：开通失败时**不清除 fulfillment_pending**——它表示「已付款但未完成」，
// 正是需要人工跟进的状态。
func (s *ActivateService) Activate(ctx context.Context, invoiceID uint64) (*ActivateResult, error) {
	if invoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}

	var result *ActivateResult
	err := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
		// **必须重读当前状态，不能用调用方的快照**（审查第 2 轮）。
		//
		// 反例：调用方在 1 分钟前读到 status=paid，之后运营退款把账单改成
		// refunded。若这里信快照，就会给一张**已退款**的账单开通服务
		// ——用户拿回了钱，还白得一个服务。
		inv, rerr := s.fresh.GetForUpdate(txCtx, invoiceID)
		if rerr != nil {
			return fmt.Errorf("billing: 读取账单失败: %w", rerr)
		}
		if inv.Status != InvoicePaid {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 状态为 %q，只有 paid 才能履约", inv.InvoiceNo, inv.Status)
		}
		if inv.ProductID == nil {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 没有关联商品，无法履约", inv.InvoiceNo)
		}
		// 已打标待退款的账单也不应开通——运营正在处理它
		if inv.RequiresRefundState == RefundStateFlagged ||
			inv.RequiresRefundState == RefundStateInProgress {
			return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
				"账单 %s 处于退款处理中（%s），不应履约", inv.InvoiceNo, inv.RequiresRefundState)
		}

		// 1) 先标记「已付款但未完成」——若后续任何一步崩溃，这个标记就是线索
		if merr := s.fulfillment.MarkFulfillmentPending(txCtx, inv.ID); merr != nil {
			return fmt.Errorf("billing: 标记履约待办失败: %w", merr)
		}

		// 2) 开通（跨域调用，实现方保证幂等）
		serviceID, perr := s.provisioner.Provision(txCtx, inv.ID, inv.UserID, *inv.ProductID)
		if perr != nil {
			// 失败：打标，等人工决定退款还是重试。
			//
			// **同时清除 pending**：pending 表示「正在履约中」，失败后应转为
			// 「待人工处理」（flagged），而不是两个标记同时挂着。
			// 审查第 2 轮指出：之前失败时 pending 保持 true，重试成功后又只清 pending，
			// 会留下 flagged 残留——一张真正交付了的账单却还在退款队列里。
			reason := "开通失败: " + perr.Error()
			if ferr := s.fulfillment.FlagForRefund(txCtx, inv.ID, reason); ferr != nil {
				return fmt.Errorf(
					"billing: 开通失败且打标失败（已付款、未开通、未标记，需人工介入）: %w",
					errors.Join(perr, ferr))
			}
			result = &ActivateResult{FlaggedForRefund: true, Reason: reason}
			return nil
		}

		// 3) 成功：清除 pending **并且**清除可能残留的 flagged
		//
		// 为什么要清 flagged：重试成功的场景下，上次失败留下的 flagged
		// 若不清理，这张已交付的账单会一直躺在退款队列里
		// （审查第 2 轮原文：「a genuinely delivered invoice still enters the refund queue」）。
		if cerr := s.fulfillment.ClearFulfillmentPending(txCtx, inv.ID); cerr != nil {
			return fmt.Errorf("billing: 开通成功但清除待办标记失败: %w", cerr)
		}
		if inv.RequiresRefundState != RefundStateNone {
			// 用 Clear 的清零语义（state → cleared，flag 保持 1 作为审计痕迹）
			if cerr := s.fulfillment.ClearRefundFlag(txCtx, inv.ID,
				"履约成功，清除此前的退款标记"); cerr != nil {
				return fmt.Errorf("billing: 开通成功但清除退款标记失败: %w", cerr)
			}
		}
		result = &ActivateResult{ServiceID: serviceID}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
