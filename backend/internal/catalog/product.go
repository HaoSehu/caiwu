package catalog

// 商品查询服务（只读）。
//
// 本文件只做「读」：商品写路径（发布包、上下架、库存调整）由其它批次实现，
// 且必须经发布包流程（C-CAT-007：已发布版本不可变），不走这里。
//
// 只读服务仍保留仓储接口而非直接写 SQL：域内不出现 SQL 细节，
// 由 `cmd/` 用 `dbgen.Queries` 适配注入，单测可用内存替身。

import (
	"context"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// ProductRepository 是商品读取的持久化契约。
//
// 适配器必须实现的过滤语义（写进接口而不是留给每个调用方记住）：
//   - 所有方法默认过滤 `deleted_at IS NULL`（软删商品不外泄，MIGRATION-MAP §15）；
//   - 无行时返回 `ErrProductNotFound`，**不要**返回 `(nil, nil)`；
//     sqlc 的 `sql.ErrNoRows` 必须在适配器里翻译成该哨兵。
//
// `limit/offset` 用 int32 与 billing 域的分页约定一致；调用方保证 limit 已归一化。
type ProductRepository interface {
	// Get 按主键读书，**不按状态过滤**（见 ProductService.Get 的说明）。
	Get(ctx context.Context, id uint64) (*Product, error)
	// ListOnSale 列出上架商品：`status = 1`，按 sort_order、id 升序分页。
	ListOnSale(ctx context.Context, limit, offset int32) ([]Product, error)
	// CountOnSale 统计上架商品数（供分页元数据与站点计数）。
	CountOnSale(ctx context.Context) (int64, error)
	// ListByType 按产品类型列出商品。
	//
	// 参数是 `catalog_product_types.id`，但 `catalog_products` 里存的是类型 **code**
	// （`product_type` 列，VARCHAR）。id → code 的解析由适配器完成（JOIN 或先查类型），
	// 域内不感知这一映射，避免把表结构泄漏进用例层。
	ListByType(ctx context.Context, typeID uint64, limit, offset int32) ([]Product, error)
}

// ProductPage 是商品列表的分页结果。
//
// 不复用 billing 域的 `Page[T]`：跨域 import 被域隔离硬规则禁止，
// 且本类型刻意只携带「当前页 + 总数」，与 API-DESIGN §1.2 的 data/meta 形状对齐。
type ProductPage struct {
	Items      []Product
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// 分页参数（与 API-DESIGN §1.2 的 page_size 约定一致：默认 20、上限 100）。
const (
	defaultProductPageSize int32 = 20
	maxProductPageSize     int32 = 100
)

// maxProductTotalPages / maxProductOffset 是 int32 饱和上限。
//
// total 与 offset 都来自 int64 运算，直接转 int32 会静默回绕成负数；
// 一旦回绕，SQL 的 `LIMIT ? OFFSET ?` 要么报错要么从头开始返回，
// 前端会看到「翻到第 500 万页又回到第一页」这种无法自证的怪象。
const (
	maxProductTotalPages int32 = 1<<31 - 1
	maxProductOffset     int64 = 1<<31 - 1
)

// ProductService 是商品查询用例层。
type ProductService struct {
	repo ProductRepository
}

// NewProductService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是在第一次查询时 panic。
// 漏注入依赖属于装配错误，必须在启动阶段就暴露（`cmd/` 的构造链会立刻失败）。
func NewProductService(repo ProductRepository) (*ProductService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ProductRepository 不能为 nil（服务装配缺失）")
	}
	return &ProductService{repo: repo}, nil
}

// Get 按 ID 读商品详情。
//
// **详情页要能看到下架商品**：已购买用户的订单/控制台仍会引用该商品，
// 下架只是「不再对外售卖」，不是「不存在」——直接把下架商品报 404
// 会让老用户点开自己的产品就看不到商品信息，也无法解释续费按钮为何消失。
//
// **但列表只列上架的**（见 ListOnSale）：售卖路径与详情路径的状态判据不同，
// 这是刻意的语义差异，不是遗漏。是否允许「下单」由 `ProductStatus.Sellable`
// 与下单时的实时库存二次校验决定，不在本方法里越权判断。
//
// 唯一当作「不存在」处理的是**软删**商品：历史订单/账单引用其快照，
// 商品本身不得复活，也不得再被查询到（MIGRATION-MAP §15）。
func (s *ProductService) Get(ctx context.Context, id uint64) (*Product, error) {
	if err := validateProductID(id); err != nil {
		return nil, err
	}
	p, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// 适配器契约要求无行时返回哨兵；这里再兜一次 nil，
	// 否则调用方会拿到 nil 商品并在下一跳解引用 panic（错误被推迟到别处）。
	if p == nil {
		return nil, ErrProductNotFound
	}
	if p.DeletedAt != nil {
		return nil, ErrProductNotFound
	}
	return p, nil
}

// ListOnSale 分页列出上架商品。
//
// page 从 1 开始；非法分页参数按**归一化**处理（默认 20、上限 100），
// 不返回 422：用户翻到越界页应看到空列表，而不是一个参数错误页。
//
// Total 取上架商品总数；因为分页参数被截断（如 pageSize=1000 → 100），
// 调用方必须用返回的 PageSize 而不是自己的入参去算页码。
func (s *ProductService) ListOnSale(ctx context.Context, page, pageSize int32) (*ProductPage, error) {
	page, pageSize = normalizeProductPaging(page, pageSize)

	total, err := s.CountOnSale(ctx)
	if err != nil {
		return nil, err
	}
	if total == 0 {
		return emptyProductPage(page, pageSize, 0), nil
	}

	offset := int64(page-1) * int64(pageSize)
	// 页码越界，或偏移超出仓储 int32 参数范围：返回空页。
	// 这既符合「翻到不存在的页看到空列表」的语义，也避免了 int64→int32 回绕成负偏移。
	if offset >= total || offset > maxProductOffset {
		return emptyProductPage(page, pageSize, total), nil
	}

	//nolint:gosec // G115: 上面已用 maxProductOffset 把 offset 夹在 int32 正区间，转换不会截断
	items, err := s.repo.ListOnSale(ctx, pageSize, int32(offset))
	if err != nil {
		return nil, fmt.Errorf("catalog: 查询上架商品失败: %w", err)
	}

	// 软删商品绝不能在售卖路径出现。仓储已按 `deleted_at IS NULL` 过滤，
	// 这里再挡一次：适配器漏写过滤条件时，宁可少列一条也不能把已删商品卖出去。
	out := make([]Product, 0, len(items))
	for i := range items {
		if items[i].DeletedAt != nil {
			continue
		}
		out = append(out, items[i])
	}

	return &ProductPage{
		Items:      out,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: productTotalPages(total, pageSize),
	}, nil
}

// CountOnSale 统计上架商品数。
//
// 计数为负说明适配器或数据异常（COUNT 不可能为负）：报内部错误而不是把
// 负数透出去，否则前端会显示「共 -1 件商品」这类无法解释的脏数据。
func (s *ProductService) CountOnSale(ctx context.Context) (int64, error) {
	total, err := s.repo.CountOnSale(ctx)
	if err != nil {
		return 0, fmt.Errorf("catalog: 统计上架商品失败: %w", err)
	}
	if total < 0 {
		return 0, errs.Newf(errs.CodePLTInternal,
			"上架商品计数为负：%d，数据或仓储适配器异常", total)
	}
	return total, nil
}

// normalizeProductPaging 归一化分页参数。
func normalizeProductPaging(page, pageSize int32) (normPage, normSize int32) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = defaultProductPageSize
	}
	if pageSize > maxProductPageSize {
		pageSize = maxProductPageSize
	}
	return page, pageSize
}

// productTotalPages 计算总页数（向上取整，饱和到 int32 上限）。
func productTotalPages(total int64, pageSize int32) int32 {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	pages := total / int64(pageSize)
	if total%int64(pageSize) != 0 {
		pages++
	}
	if pages > int64(maxProductTotalPages) {
		return maxProductTotalPages
	}
	//nolint:gosec // G115: 上面已把 pages 饱和到 maxProductTotalPages（= MaxInt32），转换不会截断
	return int32(pages)
}

// emptyProductPage 构造空页。
//
// Items 一律返回非 nil 空切片：JSON 里 `[]` 与 `null` 对前端是两种形状，
// `null` 会让「.map / .length」类代码崩掉，而空列表本就不是异常状态。
func emptyProductPage(page, pageSize int32, total int64) *ProductPage {
	return &ProductPage{
		Items:      []Product{},
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: productTotalPages(total, pageSize),
	}
}
