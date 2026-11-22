package billing

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// OrderRepository 是订单的持久化契约（只读）。
//
// 由 `cmd/` 用 `dbgen.Queries` 适配注入，域内不出现 SQL 细节。
type OrderRepository interface {
	Get(ctx context.Context, id uint64) (*Order, error)
	// ListByUser 按用户列出订单。sortField 仅接受 created_at/id（白名单在适配器），
	// 空串回落到默认 id DESC；desc 指定方向。
	ListByUser(ctx context.Context, userID uint64, sortField string, desc bool, limit, offset int32) ([]Order, error)
	CountByUser(ctx context.Context, userID uint64) (int64, error)
}

// 分页上限（与 API-DESIGN §1.2 一致）。
const (
	// DefaultPageSize 是默认每页条数
	DefaultPageSize = 20
	// MaxPageSize 是最大每页条数
	MaxPageSize = 100
)

// OrderService 是订单查询用例。
type OrderService struct {
	repo OrderRepository
}

// NewOrderService 构造服务。
func NewOrderService(repo OrderRepository) (*OrderService, error) {
	if repo == nil {
		return nil, errors.New("billing: OrderRepository 不能为 nil")
	}
	return &OrderService{repo: repo}, nil
}

// Page 是分页结果（API-DESIGN §1.2：data + meta + links）。
type Page[T any] struct {
	Data []T
	Meta PageMeta
}

// PageMeta 是分页元数据。
type PageMeta struct {
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// Get 按 ID 查订单。
//
// **不做归属校验**——那属于 handler 层（管理端可查任意订单，客户端只能查自己的）。
// 本方法只回答「这个 ID 对应的订单是什么」。
func (s *OrderService) Get(ctx context.Context, id uint64) (*Order, error) {
	if id == 0 {
		return nil, errs.New(errs.CodeBILOrderStatusInvalid, "订单 ID 不能为 0")
	}
	o, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return o, nil
}

// ListByUser 按用户分页列订单。
//
// page 从 1 开始；超出范围的参数被归一化而非报错——
// 用户翻到不存在的页应看到空列表，而不是 422。
func (s *OrderService) ListByUser(ctx context.Context, userID uint64, sortField string, desc bool, page, pageSize int32) (*Page[Order], error) {
	return paginate(ctx, userID, page, pageSize,
		func(c context.Context) (int64, error) {
			n, cerr := s.repo.CountByUser(c, userID)
			if cerr != nil {
				return 0, fmt.Errorf("billing: 统计订单数失败: %w", cerr)
			}
			return n, nil
		},
		func(c context.Context, limit, offset int32) ([]Order, error) {
			list, lerr := s.repo.ListByUser(c, userID, sortField, desc, limit, offset)
			if lerr != nil {
				return nil, fmt.Errorf("billing: 查询订单失败: %w", lerr)
			}
			return list, nil
		},
	)
}

// paginate 是订单与账单共用的分页骨架。
//
// 抽出来而不是各写一遍：两者的分页逻辑（归一化 → 计数 → 空则短路 → 查询 → 空切片归一）
// 完全一致，重复会带来「改一处忘另一处」的风险。
//
// count 与 fetch 由调用方提供，避免这里依赖具体的仓储接口。
func paginate[T any](
	ctx context.Context,
	userID uint64,
	page, size int32,
	count func(context.Context) (int64, error),
	fetch func(ctx context.Context, limit, offset int32) ([]T, error),
) (*Page[T], error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}
	page, size = normalizePaging(page, size)

	total, err := count(ctx)
	if err != nil {
		return nil, err
	}
	if total == 0 {
		return &Page[T]{Data: []T{}, Meta: metaFor(page, size, 0)}, nil
	}

	items, err := fetch(ctx, size, (page-1)*size)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []T{}
	}
	return &Page[T]{Data: items, Meta: metaFor(page, size, total)}, nil
}

// normalizePaging 归一化分页参数。
func normalizePaging(page, size int32) (normPage, normSize int32) {
	if page < 1 {
		page = 1
	}
	if size <= 0 {
		size = DefaultPageSize
	}
	if size > MaxPageSize {
		size = MaxPageSize
	}
	return page, size
}

// maxTotalPages 是总页数的上限（math.MaxInt32）。
//
// `total` 可能极大（如误传 int64 上限），直接转 int32 会溢出成负数。
// 饱和到 MaxInt32：对任何真实分页场景都远超实际页数，且不会误导前端。
const maxTotalPages = 1<<31 - 1

// clampToInt32 把 int64 饱和到 int32 范围，避免回绕成负数。
func clampToInt32(n int64) int32 {
	if n > maxTotalPages {
		return maxTotalPages
	}
	if n < 0 {
		return 0
	}
	return int32(n) // 此处 n 已在 [0, maxTotalPages] 内
}

// metaFor 构造分页元数据。
func metaFor(page, size int32, total int64) PageMeta {
	var totalPages int32
	if total > 0 && size > 0 {
		pages := total / int64(size)
		if total%int64(size) != 0 {
			pages++ // 向上取整
		}
		totalPages = clampToInt32(pages)
	}
	return PageMeta{Page: page, PageSize: size, Total: total, TotalPages: totalPages}
}
