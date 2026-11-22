package billing

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// InvoiceRepository 是账单的持久化契约（只读）。
type InvoiceRepository interface {
	Get(ctx context.Context, id uint64) (*Invoice, error)
	ListByUser(ctx context.Context, userID uint64, sortField string, desc bool, limit, offset int32) ([]Invoice, error)
	CountByUser(ctx context.Context, userID uint64) (int64, error)
	ListByOrder(ctx context.Context, orderID uint64) ([]Invoice, error)
	// ListRequiringRefund 返回 `requires_refund_state = 'flagged'` 的账单。
	//
	// **必须按 state 筛选而非 flag**：flag 是「曾被打标」的审计痕迹，
	// 置 1 后不复位（BILLING-LIFECYCLE §2.3）。按 flag 筛会把已处理的也列出来。
	ListRequiringRefund(ctx context.Context, limit int32) ([]Invoice, error)
}

// InvoiceService 是账单查询用例——**资金域的唯一查询入口**。
type InvoiceService struct {
	repo InvoiceRepository
}

// NewInvoiceService 构造服务。
func NewInvoiceService(repo InvoiceRepository) (*InvoiceService, error) {
	if repo == nil {
		return nil, errors.New("billing: InvoiceRepository 不能为 nil")
	}
	return &InvoiceService{repo: repo}, nil
}

// Get 按 ID 查账单。
func (s *InvoiceService) Get(ctx context.Context, id uint64) (*Invoice, error) {
	if id == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	return s.repo.Get(ctx, id)
}

// ListByUser 按用户分页列账单。
func (s *InvoiceService) ListByUser(ctx context.Context, userID uint64, sortField string, desc bool, page, size int32) (*Page[Invoice], error) {
	return paginate(ctx, userID, page, size,
		func(c context.Context) (int64, error) {
			n, cerr := s.repo.CountByUser(c, userID)
			if cerr != nil {
				return 0, fmt.Errorf("billing: 统计账单数失败: %w", cerr)
			}
			return n, nil
		},
		func(c context.Context, limit, offset int32) ([]Invoice, error) {
			list, lerr := s.repo.ListByUser(c, userID, sortField, desc, limit, offset)
			if lerr != nil {
				return nil, fmt.Errorf("billing: 查询账单失败: %w", lerr)
			}
			return list, nil
		},
	)
}

// ListByOrder 返回某订单产生的全部账单。
//
// 一个订单可能有多张账单（首付 + 补差），因此返回切片而非单条。
func (s *InvoiceService) ListByOrder(ctx context.Context, orderID uint64) ([]Invoice, error) {
	if orderID == 0 {
		return nil, errs.New(errs.CodeBILOrderStatusInvalid, "订单 ID 不能为 0")
	}
	list, err := s.repo.ListByOrder(ctx, orderID)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询订单账单失败: %w", err)
	}
	if list == nil {
		return []Invoice{}, nil
	}
	return list, nil
}

// ListRequiringRefund 返回待人工处理的退款标记（管理端）。
//
// 补的是旧系统的缺口（P0 红队 N-2）：`RetryFailedProvisionCommand` 只打标不退款，
// 管理端**无法枚举**这些待处理的账单。
func (s *InvoiceService) ListRequiringRefund(ctx context.Context, limit int32) ([]Invoice, error) {
	if limit <= 0 || limit > MaxPageSize {
		limit = 50
	}
	list, err := s.repo.ListRequiringRefund(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询待退款账单失败: %w", err)
	}
	if list == nil {
		return []Invoice{}, nil
	}
	return list, nil
}
