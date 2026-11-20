package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// FulfillmentRepository 是「履约状态」与「退款标记」的持久化契约。
//
// 与 InvoiceRepository 分开：那边全是只读查询，这边全是**写操作**。
// 混在一个接口里会让只读消费方（管理端列表、对账）也拿到写能力，
// 违背最小权限；职责不同就拆开。
//
// 实现要求（C-BIL-031b / C-BIL-031d）：
//   - 每个方法必须在**单个事务**内用带行锁的 UPDATE 完成（资金写操作硬约束）。
//     不得「先 SELECT 再 UPDATE」——两步之间状态可能被并发改写。
//   - FlagRequiresRefund 只置 `requires_refund=1` + `requires_refund_state='flagged'`，
//     **永不把 flag 复位为 0**：flag 是「曾经打标」的审计痕迹。
//   - ClearRequiresRefund 只改 `requires_refund_state='cleared'`，同样**不得清 flag**。
//   - ListRequiringRefund 必须按 `requires_refund_state='flagged'` 筛选。
//     按 flag 筛会把历史已处理（cleared/resolved/offset）的账单永远列出来，
//     因为 flag 永不复位——这是本文件最关键的一处契约。
type FulfillmentRepository interface {
	// MarkPending 置 `fulfillment_pending=1`：已付款但开通未完成。
	MarkPending(ctx context.Context, invoiceID uint64) error
	// ClearPending 置 `fulfillment_pending=0`：开通已完成，或确认无需开通。
	ClearPending(ctx context.Context, invoiceID uint64) error
	// FlagRequiresRefund 置 flag=1 + state='flagged'，并记录打标原因。
	//
	// 幂等：对已打标的账单重复调用不得报错，也不得改写 flag 为 0。
	FlagRequiresRefund(ctx context.Context, invoiceID uint64, note string) error
	// ClearRequiresRefund 置 state='cleared'（flag 保持 1），并记录清除说明。
	//
	// 仅应在**退款成功后**调用（C-BIL-031d）。
	ClearRequiresRefund(ctx context.Context, invoiceID uint64, note string) error
	// ListRequiringRefund 返回 state='flagged' 的账单（最多 limit 条）。
	ListRequiringRefund(ctx context.Context, limit int32) ([]Invoice, error)
}

// defaultAwaitingRefundLimit 是待退款列表的默认条数。
//
// 与发票查询的 50 保持一致：待退款队列是人工处理队列，
// 一次拉太多会让管理端页面变慢，太少又增加翻页次数。
const defaultAwaitingRefundLimit int32 = 50

// FulfillmentService 是履约与退款标记的用例层。
//
// 这一层只做**参数校验、默认值归一、错误包装**；状态机语义由仓储的
// 单条 UPDATE 保证。这样拆分的原因是：并发安全必须落在 SQL 行锁上，
// 服务层再「读一遍判断」反而引入 TOCTOU 窗口。
type FulfillmentService struct {
	repo FulfillmentRepository
}

// NewFulfillmentService 构造服务。
//
// nil 仓储直接拒绝：否则所有调用都会在运行时 nil 解引用，
// 错误地点远离真正的问题源头。
func NewFulfillmentService(repo FulfillmentRepository) (*FulfillmentService, error) {
	if repo == nil {
		return nil, errors.New("billing: FulfillmentRepository 不能为 nil")
	}
	return &FulfillmentService{repo: repo}, nil
}

// MarkFulfillmentPending 标记「已付款但开通未完成」。
//
// 与退款标记正交：开通失败可能只是上游暂时不可用，补开成功即可清掉，
// 而退款标记会阻断续费。两者混用一个字段会让补开成功顺带解除续费阻断。
//
// 幂等：重复标记是安全的，仓储按 invoiceID 覆盖写。
func (s *FulfillmentService) MarkFulfillmentPending(ctx context.Context, invoiceID uint64) error {
	if invoiceID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	if err := s.repo.MarkPending(ctx, invoiceID); err != nil {
		return fmt.Errorf("billing: 标记履约待完成失败（invoice=%d）: %w", invoiceID, err)
	}
	return nil
}

// ClearFulfillmentPending 清除「开通未完成」标记。
//
// 补开成功、或人工确认无需开通（如虚拟商品）后调用。不调用会让账单
// 永远留在补开队列里，被定时任务反复重试。
func (s *FulfillmentService) ClearFulfillmentPending(ctx context.Context, invoiceID uint64) error {
	if invoiceID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	if err := s.repo.ClearPending(ctx, invoiceID); err != nil {
		return fmt.Errorf("billing: 清除履约待完成标记失败（invoice=%d）: %w", invoiceID, err)
	}
	return nil
}

// FlagForRefund 打退款标记（C-BIL-031b）：flag=1 + state='flagged'。
//
// 为什么要求 reason 非空：这条标记会阻断自动续费并进入人工退款队列，
// 没有原因的标记无法审计，也无法在事后判断该不该退。
//
// 幂等：重复打标不报错——重试的开通任务可能多次走到这里，
// 把它变成错误只会让上游任务失败重试，而状态本来就已经是目标状态。
func (s *FulfillmentService) FlagForRefund(ctx context.Context, invoiceID uint64, reason string) error {
	if invoiceID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "退款打标原因不能为空")
	}
	if err := s.repo.FlagRequiresRefund(ctx, invoiceID, reason); err != nil {
		return fmt.Errorf("billing: 打退款标记失败（invoice=%d）: %w", invoiceID, err)
	}
	return nil
}

// ClearRefundFlag 在**退款成功后**清除退款标记（C-BIL-031d）。
//
// 这一步不是可选的收尾：`flagged` 是唯一阻断自动续费的状态
// （RequiresRefundState.BlocksRenewal）。退款成功却不清状态，
// 该用户的所有自动续费会被永久阻断，且没有任何报错提示。
//
// 注意：只把 state 改为 'cleared'，**flag 保持 1**。flag 是审计痕迹，
// 记录「这张账单曾经触发过退款流程」；清掉它等于篡改历史。
//
// note 必填，记录退款单号等可追溯信息——清除阻断是需要解释的动作。
func (s *FulfillmentService) ClearRefundFlag(ctx context.Context, invoiceID uint64, note string) error {
	if invoiceID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	note = strings.TrimSpace(note)
	if note == "" {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "清除退款标记必须填写说明（如退款单号）")
	}
	if err := s.repo.ClearRequiresRefund(ctx, invoiceID, note); err != nil {
		return fmt.Errorf("billing: 清除退款标记失败（invoice=%d）: %w", invoiceID, err)
	}
	return nil
}

// ListAwaitingRefund 返回**仍待处理**的退款标记（管理端队列）。
//
// 筛选条件是 state='flagged'，由仓储保证，**不能按 flag 筛**：
// flag 永不复位，按它筛会把所有历史上退过款的账单都当成待处理。
//
// limit 越界时归一到 50，与其它列表接口一致：翻到非法参数应返回
// 合理默认值，而不是 4xx 让管理端页面白屏。
func (s *FulfillmentService) ListAwaitingRefund(ctx context.Context, limit int32) ([]Invoice, error) {
	if limit <= 0 || limit > MaxPageSize {
		limit = defaultAwaitingRefundLimit
	}
	list, err := s.repo.ListRequiringRefund(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询待退款账单失败: %w", err)
	}
	// 返回空切片而非 nil：nil 序列化成 JSON null，前端要额外判断。
	if list == nil {
		return []Invoice{}, nil
	}
	return list, nil
}
