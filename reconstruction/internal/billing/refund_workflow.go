package billing

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// Refunder 是退款操作的能力面（运营闭环只需要「发起退款」这一个动作）。
//
// 依赖接口而非 `*RefundService`：这样装配层可以用真实服务，也可以用只覆盖
// 本动作的适配器/替身；测试无须先拼出 `RefundService` 的四个依赖。
type Refunder interface {
	Create(ctx context.Context, req *RefundRequest) (*RefundRecord, error)
}

// 编译期断言：RefundService 必须满足本能力面。
var _ Refunder = (*RefundService)(nil)

// RefundWorkflow 是 `requires_refund` 的**运营闭环**（C-BIL-031b/031d）。
//
// # 补的是旧系统的零入口缺口
//
// 旧系统 `RetryFailedProvisionCommand.php:38` 只打标不退款，
// 管理端**无法枚举**这些账单（`grep -n "ledger" routes/v2-admin.php` 零命中）。
// 结果：钱收了、服务没开通、标记永不复位、自动续费被永久阻断。
//
// 本服务提供四件事：
//
//	① 枚举待处理（按 state 筛，不按 flag）
//	② 推进状态（flagged → in_progress → resolved/offset）
//	③ 退还（转调 RefundService，成功后清除标记）
//	④ 手工冲抵（不可退款的场景，如订单已取消）
//
// # 状态机
//
//	none ──打标──> flagged ──认领──> in_progress ──退款成功──> resolved
//	                  │                   └────────手工冲抵────────> offset
//	                  └────────────────────清除（不需退款）─────────> cleared
//
// **`flag` 列（requires_refund）一旦置 1 永不复位**——它是审计痕迹。
// 当前状态一律看 `requires_refund_state`。
type RefundWorkflow struct {
	repo   RefundWorkflowRepository
	refund Refunder
}

// RefundWorkflowRepository 是运营闭环所需的持久化契约。
type RefundWorkflowRepository interface {
	// ListByState 按 state 枚举（**不按 flag**）。
	ListByState(ctx context.Context, state RequiresRefundState, limit int32) ([]Invoice, error)
	// TransitionState 推进状态（必须 CAS：仅当当前状态为 from 时才更新）。
	//
	// 返回受影响行数：0 表示状态已被别人改过。
	TransitionState(ctx context.Context, invoiceID uint64, from, to RequiresRefundState, note string) (int64, error)
	// CountByState 统计某状态的数量（供告警与门禁）。
	CountByState(ctx context.Context, state RequiresRefundState) (int64, error)
}

// NewRefundWorkflow 构造运营闭环服务。
//
// refund **不得为 nil**：没有退款能力就无法闭环。
func NewRefundWorkflow(repo RefundWorkflowRepository, refund Refunder) (*RefundWorkflow, error) {
	if repo == nil {
		return nil, errors.New("billing: RefundWorkflowRepository 不能为 nil")
	}
	if refund == nil {
		return nil, errors.New("billing: Refunder 不能为 nil（否则无法闭环）")
	}
	return &RefundWorkflow{repo: repo, refund: refund}, nil
}

// ListAwaiting 列出待处理的账单（管理端入口）。
//
// **按 `state='flagged'` 筛**，不是按 flag——flag 永不复位，
// 按它筛会把已处理的也列出来。
func (w *RefundWorkflow) ListAwaiting(ctx context.Context, limit int32) ([]Invoice, error) {
	if limit <= 0 || limit > MaxPageSize {
		limit = 50
	}
	list, err := w.repo.ListByState(ctx, RefundStateFlagged, limit)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询待处理账单失败: %w", err)
	}
	if list == nil {
		return []Invoice{}, nil
	}
	return list, nil
}

// Claim 认领一单（flagged → in_progress），防止两人同时处理。
//
// **用 CAS 而非「先查后写」**：两个运营同时点「我来处理」时，
// 只有第一个能成功，第二个会收到「已被认领」。
func (w *RefundWorkflow) Claim(ctx context.Context, invoiceID, operatorID uint64) error {
	if invoiceID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	if operatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "认领必须记录操作人")
	}
	affected, err := w.repo.TransitionState(ctx, invoiceID,
		RefundStateFlagged, RefundStateInProgress,
		fmt.Sprintf("operator %d 认领", operatorID))
	if err != nil {
		return fmt.Errorf("billing: 认领失败: %w", err)
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"该账单已被其他运营认领或状态已变，请刷新后重试")
	}
	return nil
}

// RefundInput 是运营发起的退款。
type RefundInput struct {
	InvoiceID      uint64
	OperatorID     uint64
	IdempotencyKey string
	Reason         string
	// RefundableCents 是该账单剩余可退上限（由调用方按账单金额算出）
	RefundableCents int64
}

// Refund 执行退款并清除标记。
//
// **顺序很重要**：
//  1. 先调 RefundService（它会先回收权益再落退款单）
//  2. 退款成功后**必须**把 state 推到 resolved
//  3. 推状态失败不回滚退款（钱已退），但要报错让人工补推
//
// 反过来（先推状态再退款）会在退款失败时留下「标记已解除但钱没退」，
// 比前者更危险。
func (w *RefundWorkflow) Refund(ctx context.Context, in *RefundInput) error {
	if in == nil {
		return errors.New("billing: 退款入参不能为 nil")
	}
	if in.OperatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "退款必须记录操作人")
	}

	// 1) 退款。
	//
	// **状态推进交给 RefundRepository 在同一事务内做**（审查第 2 轮修正）：
	//   - ClearRequiresRefundState + StateFrom=in_progress → CAS 到 resolved
	//   - MarkInvoiceRefunded → 账单 status 置 refunded + 累加 refund_cents
	//
	// 为什么不再在这里单独调和 TransitionState：
	// 退款单写入与状态推进必须原子。分两次提交会在中途失败时留下
	// 「钱已退但状态还是 in_progress」或「状态已 resolved 但退款没落库」，
	// 而两者都只能靠人工发现——正是 RefundRepository 契约要避免的。
	if _, err := w.refund.Create(ctx, &RefundRequest{
		InvoiceID:       in.InvoiceID,
		AmountCents:     in.RefundableCents,
		RefundableCents: in.RefundableCents,
		IdempotencyKey:  in.IdempotencyKey,
		Reason:          in.Reason,
		OperatorID:      in.OperatorID,
		// 同一事务内推进状态
		ClearRequiresRefundState: true,
		StateFrom:                RefundStateInProgress,
		MarkInvoiceRefunded:      true,
	}); err != nil {
		return fmt.Errorf("billing: 退款失败: %w", err)
	}
	return nil
}

// Offset 手工冲抵：不退款，用其他方式补偿（如已取消的订单改开发票）。
//
// 适用场景见 BILLING-LIFECYCLE §2.2：
// `OrderService` 先打标再置 CANCELLED，而 `InvoiceRefundService` 要求订单 PAID
// ——这批单**不可一键退款**，只能走手工冲抵。
func (w *RefundWorkflow) Offset(ctx context.Context, invoiceID, operatorID uint64, note string) error {
	if invoiceID == 0 || operatorID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "账单 ID 与操作人不能为空")
	}
	if note == "" {
		return errs.New(errs.CodeFINAmountInvalid,
			"手工冲抵必须写明依据（这是唯一的事后解释）")
	}
	affected, err := w.repo.TransitionState(ctx, invoiceID,
		RefundStateInProgress, RefundStateOffset,
		fmt.Sprintf("手工冲抵（operator %d）: %s", operatorID, note))
	if err != nil {
		return fmt.Errorf("billing: 手工冲抵失败: %w", err)
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"状态已变（需先认领），请刷新后重试")
	}
	return nil
}

// Clear 清除标记（不需退款的情况，如误打标）。
//
// 从 flagged 或 in_progress 都能清——误打标时运营应该能直接撤销。
func (w *RefundWorkflow) Clear(ctx context.Context, invoiceID, operatorID uint64, note string) error {
	if invoiceID == 0 || operatorID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "账单 ID 与操作人不能为空")
	}
	if note == "" {
		return errs.New(errs.CodeFINAmountInvalid, "清除标记必须写明理由")
	}
	detail := fmt.Sprintf("清除（operator %d）: %s", operatorID, note)

	// 先试 flagged（误打标的常见场景）
	affected, err := w.repo.TransitionState(ctx, invoiceID,
		RefundStateFlagged, RefundStateCleared, detail)
	if err != nil {
		return fmt.Errorf("billing: 清除失败: %w", err)
	}
	if affected > 0 {
		return nil
	}
	// 再试 in_progress（认领后发现不需退）
	affected, err = w.repo.TransitionState(ctx, invoiceID,
		RefundStateInProgress, RefundStateCleared, detail)
	if err != nil {
		return fmt.Errorf("billing: 清除失败: %w", err)
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"账单不在 flagged/in_progress 状态，无法清除")
	}
	return nil
}

// OpenCount 返回待处理数量（供告警与门禁）。
func (w *RefundWorkflow) OpenCount(ctx context.Context) (int64, error) {
	n, err := w.repo.CountByState(ctx, RefundStateFlagged)
	if err != nil {
		return 0, fmt.Errorf("billing: 统计待处理数失败: %w", err)
	}
	return n, nil
}
