package upstream

// 供应商主数据的只读用例层。
//
// 本文件只做「读」：列表、详情、按编码解析、编码可用性预检。供应商的写路径
// （新建/改名/停用）由管理端批次实现，但仍必须经过本文件暴露的校验原语——
// 否则同一条不变量（编码唯一、状态闭集）会在两处各写一遍并逐渐漂移。
//
// 为什么把「编码查重」放在服务层而不是留给 SQL 报唯一键错误：
//   - 唯一键错误只能表达「冲突」，无法告诉运营冲突的是哪个供应商；
//   - 但**也**不能只靠服务层查询：并发两次注册都能查到「没有」，随后一次
//     在唯一键上失败。因此仓储契约要求把唯一键冲突翻译成 ErrSupplierCodeTaken，
//     服务层两种原因都映射到同一个 422 字段错误。
//
// 只读服务仍保留仓储接口而非直接写 SQL：域内不出现 SQL 细节，由 `cmd/` 用
// dbgen.Queries 适配注入，单测可用内存替身。

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// SupplierRepository 是供应商读取的持久化契约。
//
// 适配器必须实现的语义（写进接口，避免每个调用方各自记住）：
//   - GetByID / GetByCode 无行时返回 ErrSupplierNotFound，**不要**返回
//     (nil, nil)——那会让调用方在下一跳解引用 panic；
//   - List 无数据时返回空切片（非 nil），按 (sort_order ASC, id ASC) 排序，
//     与 idx_status_sort 一致，保证同一份数据在两端呈现同样次序；
//   - Count 与 List 必须使用**同一套过滤条件**，否则分页元数据与实际条数不符。
type SupplierRepository interface {
	// GetByID 按主键读供应商（含停用，详情页必须能看到停用供应商）。
	GetByID(ctx context.Context, id uint64) (*Supplier, error)
	// GetByCode 按编码读供应商（编码全局唯一，uk_code）。
	GetByCode(ctx context.Context, code string) (*Supplier, error)
	// List 按过滤条件分页列出供应商。
	List(ctx context.Context, filter SupplierFilter, limit, offset int32) ([]Supplier, error)
	// Count 统计符合过滤条件的供应商总数。
	Count(ctx context.Context, filter SupplierFilter) (int64, error)
}

// SupplierFilter 是供应商列表的过滤条件。
//
// Status 用指针区分「不筛选」与「筛选停用（0）」：用零值 0 表达「不筛选」
// 会让管理端「只看停用」这一常用筛选永远返回全部。
type SupplierFilter struct {
	// Keyword 匹配名称、编码与联系人（旧 ListSuppliersRequest 的语义）。
	Keyword string
	// Status 为 nil 表示不按状态筛选。
	Status *SupplierStatus
}

// SupplierPage 是供应商列表的分页结果。
//
// 不复用其它域的 Page 类型：跨域 import 被域隔离硬规则禁止。
type SupplierPage struct {
	Items      []Supplier
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// 分页约定：默认 20、上限 100，与 API-DESIGN §1.2 一致。
const (
	defaultSupplierPageSize int32 = 20
	maxSupplierPageSize     int32 = 100
)

// int32 饱和上限，避免 int64→int32 静默回绕成负偏移。
const (
	maxSupplierTotalPages int32 = 1<<31 - 1
	maxSupplierOffset     int64 = 1<<31 - 1
)

// SupplierService 是供应商读取用例层。
type SupplierService struct {
	repo SupplierRepository
}

// NewSupplierService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是等第一次查询才 panic。
// 漏注入依赖属于装配错误，必须在启动阶段暴露（cmd/ 的构造链会立刻失败）。
func NewSupplierService(repo SupplierRepository) (*SupplierService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierRepository 不能为 nil（服务装配缺失）")
	}
	return &SupplierService{repo: repo}, nil
}

// Get 按 ID 读供应商详情。
//
// 停用供应商必须可读：历史绑定、商品映射与订单快照仍引用它，报 404 会让运营
// 无法查看「这个供应商为什么被停用」。是否可用由 Enabled() 判断，不由可读性判断。
func (s *SupplierService) Get(ctx context.Context, id uint64) (*Supplier, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierService 未初始化（必须用 NewSupplierService 构造）")
	}
	if err := validateSupplierID(id); err != nil {
		return nil, err
	}
	supplier, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrSupplierNotFound) {
			return nil, errs.Newf(errs.CodeUPSSupplierNotFound,
				"供应商 %d 不存在", id).WithCause(err)
		}
		return nil, fmt.Errorf("upstream: 读取供应商 %d 失败: %w", id, err)
	}
	if supplier == nil {
		// 适配器违约（返回 nil, nil）时不能把 nil 透出去：调用方会解引用 panic。
		return nil, errs.Newf(errs.CodeUPSSupplierNotFound, "供应商 %d 不存在", id)
	}
	return supplier, nil
}

// GetByCode 按编码读供应商。
//
// 编码是上游侧的稳定标识（旧系统 legacy_supplier_code 直接取自它），
// 因此按编码查询是 ETL 与插件回指历史数据的常规路径。
func (s *SupplierService) GetByCode(ctx context.Context, code string) (*Supplier, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierService 未初始化（必须用 NewSupplierService 构造）")
	}
	if err := validateSupplierCode(code); err != nil {
		return nil, err
	}
	supplier, err := s.repo.GetByCode(ctx, code)
	if err != nil {
		if errors.Is(err, ErrSupplierNotFound) {
			return nil, errs.Newf(errs.CodeUPSSupplierNotFound,
				"编码为 %q 的供应商不存在", code).WithCause(err)
		}
		return nil, fmt.Errorf("upstream: 按编码 %q 读取供应商失败: %w", code, err)
	}
	if supplier == nil {
		return nil, errs.Newf(errs.CodeUPSSupplierNotFound, "编码为 %q 的供应商不存在", code)
	}
	return supplier, nil
}

// EnsureCodeAvailable 预检编码是否可用。
//
// excludeID 用于「改名但保留自身编码」的场景：把自己排除在占用者之外，
// 否则一次无意义的保存会报「编码已被自己占用」。
//
// 这里只覆盖**非并发**窗口；真正兜底的是 uk_code 唯一键。写路径（管理端批次）
// 捕获唯一键冲突后必须回到本方法同一条错误形状（422 + code 字段错误），
// 否则「并发注册同一编码」与「串行注册」会给客户端两种不同的响应。
//
// 冲突用 PLT_VALIDATION_FAILED（422）+ 字段错误表达，而不是 UPS_BINDING_EXISTS：
// 后者语义是「绑定已存在」，拿来报「供应商编码重复」会让客户端按错误的方式
// 处理（去查绑定而不是提示改编码）。域内目前没有登记 UPS_SUPPLIER_CODE_TAKEN，
// 登记后应替换这里。
func (s *SupplierService) EnsureCodeAvailable(ctx context.Context, code string, excludeID uint64) error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"upstream: SupplierService 未初始化（必须用 NewSupplierService 构造）")
	}
	if err := validateSupplierCode(code); err != nil {
		return err
	}
	if excludeID != 0 {
		if err := validateSupplierID(excludeID); err != nil {
			return err
		}
	}
	existing, err := s.repo.GetByCode(ctx, code)
	switch {
	case err == nil && existing != nil:
		if existing.ID == excludeID {
			return nil
		}
		return errs.Newf(errs.CodePLTValidationFailed,
			"供应商编码 %q 已被供应商 %d（%s）占用：同一上游若注册成两家，余额与绑定会各自为政",
			code, existing.ID, existing.Name).
			WithFields(errs.FieldError{Field: "code", Message: "编码已被占用"})
	case err == nil:
		// 适配器返回 (nil, nil) 违约：无法判定是否占用，宁可报内部错误，
		// 也不能当成「可用」把重复注册放过去。
		return errs.New(errs.CodePLTInternal,
			"upstream: SupplierRepository.GetByCode 返回空结果且无错误（适配器违约），无法判定编码是否可用")
	case errors.Is(err, ErrSupplierNotFound):
		return nil
	default:
		return fmt.Errorf("upstream: 校验供应商编码 %q 可用性失败: %w", code, err)
	}
}

// List 分页列出供应商。
//
// 分页参数按归一化处理（默认 20、上限 100），不返回 422：翻到越界页应看到
// 空列表，而不是参数错误页。非法状态过滤才返回 422——那是闭集字段，
// 猜一个默认值会让「只看停用」静默变成「看全部」。
func (s *SupplierService) List(ctx context.Context, filter SupplierFilter, page, pageSize int32) (*SupplierPage, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierService 未初始化（必须用 NewSupplierService 构造）")
	}
	if filter.Status != nil && !filter.Status.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"供应商状态筛选非法：%d（只允许 0=停用/1=启用）", *filter.Status)
	}
	if n := runeLen(filter.Keyword); n > maxSupplierKeywordLen {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"keyword 长度 %d 字符，超过上限 %d", n, maxSupplierKeywordLen)
	}

	page, pageSize = normalizeSupplierPaging(page, pageSize)

	total, err := s.repo.Count(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("upstream: 统计供应商失败: %w", err)
	}
	if total < 0 {
		// COUNT 不可能为负：出现负值是适配器或数据异常，透出去会让前端显示
		// 「共 -1 个供应商」这种无法解释的脏数据。
		return nil, errs.Newf(errs.CodePLTInternal,
			"供应商计数为负：%d，数据或仓储适配器异常", total)
	}
	if total == 0 {
		return emptySupplierPage(page, pageSize, 0), nil
	}

	offset := int64(page-1) * int64(pageSize)
	if offset >= total || offset > maxSupplierOffset {
		return emptySupplierPage(page, pageSize, total), nil
	}

	//nolint:gosec // G115: 上面已用 maxSupplierOffset 把 offset 夹在 int32 正区间，转换不会截断
	items, err := s.repo.List(ctx, filter, pageSize, int32(offset))
	if err != nil {
		return nil, fmt.Errorf("upstream: 查询供应商失败: %w", err)
	}
	if items == nil {
		// 空列表必须是 []，不能是 null：前端 .map/.length 对 null 会崩。
		items = []Supplier{}
	}
	return &SupplierPage{
		Items:      items,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: supplierTotalPages(total, pageSize),
	}, nil
}

// normalizeSupplierPaging 归一化分页参数。
func normalizeSupplierPaging(page, pageSize int32) (normPage, normSize int32) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = defaultSupplierPageSize
	}
	if pageSize > maxSupplierPageSize {
		pageSize = maxSupplierPageSize
	}
	return page, pageSize
}

// supplierTotalPages 计算总页数（向上取整，饱和到 int32 上限）。
func supplierTotalPages(total int64, pageSize int32) int32 {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	pages := (total + int64(pageSize) - 1) / int64(pageSize)
	if pages > int64(maxSupplierTotalPages) {
		return maxSupplierTotalPages
	}
	return int32(pages) //nolint:gosec // G115: 上面已饱和到 int32 上限
}

// emptySupplierPage 构造空页（Items 非 nil）。
func emptySupplierPage(page, pageSize int32, total int64) *SupplierPage {
	return &SupplierPage{
		Items:      []Supplier{},
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: supplierTotalPages(total, pageSize),
	}
}
