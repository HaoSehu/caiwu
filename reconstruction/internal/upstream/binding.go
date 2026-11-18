package upstream

// 供应商插件绑定（C-UPS-002）的用例层。
//
// 绑定回答一个问题：**这个供应商用哪个插件、在哪个环境、以什么优先级去对接上游**。
// 它是路由上游调用的唯一输入，因此写入路径必须比读取路径严格得多：
// 读错一条绑定最多是展示不准，写错一条会让真实开通落到错误的账号上。
//
// # 本文件刻意不提供的两个能力
//
//  1. **没有删除**。旧实现 deleteSupplier 会连带删除绑定，但那是在「供应商从未
//     被商品/服务引用」的检查之后（AdminConfigurationV2QueryService::deleteSupplier）。
//     本域没有能力检查 catalog/provisioning 的引用（跨域），因此提供删除就等于
//     提供一条会把在线服务指向空气的捷径。停用走 status=0。
//  2. **没有「按 provider 挑一个最优绑定」**。挑选需要读 catalog 的商品绑定与
//     plugin 的可用性，属于消费方；本域只负责「给出某个供应商的全部可用绑定 +
//     明确排序规则」，让消费方自己做决策。排序规则写在这里（Priority 降序、
//     ID 升序）是为了让同一份数据在两端得到同样次序，而不是替消费方拍板。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// BindingRepository 是绑定的持久化契约。
//
// 适配器必须实现的语义：
//   - 无行时 GetByID 返回 ErrBindingNotFound，List 返回空切片（非 nil）；
//   - Insert 遇到 uk_supplier_plugin_env 冲突必须翻译成 ErrBindingExists，
//     不能把驱动原始错误透出去（服务层据此报 409 并给出可读原因）；
//   - Insert 遇到 fk_binding_supplier 失败（供应商被并发删除）必须翻译成
//     ErrSupplierNotFound——本域没有删除供应商的用例，但 ETL 与运维脚本会有。
type BindingRepository interface {
	// GetByID 按主键读绑定（含停用）。
	GetByID(ctx context.Context, id uint64) (*SupplierPluginBinding, error)
	// ListBySupplier 列出某供应商的全部绑定（含停用），按 (priority DESC, id ASC)。
	ListBySupplier(ctx context.Context, supplierID uint64) ([]SupplierPluginBinding, error)
	// FindByTriple 按唯一键三元组查绑定；无行返回 ErrBindingNotFound。
	FindByTriple(ctx context.Context, supplierID, pluginID uint64, environment string) (*SupplierPluginBinding, error)
	// Insert 写入一条新绑定并回填 ID/CreatedAt/UpdatedAt。
	Insert(ctx context.Context, binding *SupplierPluginBinding) error
	// UpdateStatus 更新绑定状态；无行返回 ErrBindingNotFound。
	UpdateStatus(ctx context.Context, id uint64, status BindingStatus, updatedBy *uint64, now time.Time) error
	// RecordCheck 写入最近检查结果；无行返回 ErrBindingNotFound。
	RecordCheck(ctx context.Context, id uint64, status CheckStatus, errSummary *string, checkedAt time.Time) error
}

// SupplierLookup 是绑定服务需要的「供应商存在性与启用状态」读取契约。
//
// 为什么单独定义而不复用 SupplierRepository：绑定服务只需要「按 ID 取一个」，
// 把整个 SupplierRepository 塞进来会让测试替身被迫实现分页与计数。需求分离后，
// 适配器用同一个 dbgen 对象实现两个接口即可。
type SupplierLookup interface {
	// LookupSupplier 按 ID 读供应商；无行返回 ErrSupplierNotFound。
	LookupSupplier(ctx context.Context, id uint64) (*Supplier, error)
}

// BindingService 是供应商插件绑定的用例层。
type BindingService struct {
	repo      BindingRepository
	suppliers SupplierLookup
	// now 可注入时钟：检查时间与审计时间都取它，单测无需真实睡眠。
	now func() time.Time
}

// NewBindingService 构造服务。
//
// **fail-closed**：任一依赖为 nil 直接拒绝构造。缺 suppliers 时无法区分
// 「供应商不存在」与「供应商已停用」，缺 repo 时无从读写——都属于装配错误，
// 必须在启动阶段失败，而不是等第一个请求到来才 panic。
func NewBindingService(repo BindingRepository, suppliers SupplierLookup) (*BindingService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: BindingRepository 不能为 nil（服务装配缺失）")
	}
	if suppliers == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierLookup 不能为 nil（无法判定供应商存在性与启用状态，服务装配缺失）")
	}
	return &BindingService{repo: repo, suppliers: suppliers, now: time.Now}, nil
}

// ensureReady 是零值接收者的最后防线。
//
// 零值 BindingService 不可能持有仓储，放行只会换来 nil 解引用 panic；
// 一个请求的 500 可以定位，进程崩溃会把整批在线请求一起带走。
func (s *BindingService) ensureReady() error {
	if s == nil || s.repo == nil || s.suppliers == nil {
		return errs.New(errs.CodePLTInternal,
			"upstream: BindingService 未初始化（必须用 NewBindingService 构造）")
	}
	return nil
}

// ListBySupplier 列出供应商的全部绑定（含停用）。
//
// 停用绑定不能丢：运营需要看到「曾经绑过什么、为何停用」，否则同一个上游
// 会被反复配置。排序由仓储保证（priority DESC, id ASC），这里不改动。
func (s *BindingService) ListBySupplier(ctx context.Context, supplierID uint64) ([]SupplierPluginBinding, error) {
	if err := s.ensureReady(); err != nil {
		return nil, err
	}
	if _, err := s.requireSupplier(ctx, supplierID); err != nil {
		return nil, err
	}
	items, err := s.repo.ListBySupplier(ctx, supplierID)
	if err != nil {
		return nil, fmt.Errorf("upstream: 查询供应商 %d 的插件绑定失败: %w", supplierID, err)
	}
	if items == nil {
		return []SupplierPluginBinding{}, nil
	}
	return items, nil
}

// Get 按 ID 读绑定详情。
func (s *BindingService) Get(ctx context.Context, id uint64) (*SupplierPluginBinding, error) {
	if err := s.ensureReady(); err != nil {
		return nil, err
	}
	if err := validateBindingID(id); err != nil {
		return nil, err
	}
	binding, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrBindingNotFound) {
			return nil, errs.Newf(errs.CodePLTNotFound,
				"供应商插件绑定 %d 不存在", id).WithCause(err)
		}
		return nil, fmt.Errorf("upstream: 读取供应商插件绑定 %d 失败: %w", id, err)
	}
	if binding == nil {
		return nil, errs.Newf(errs.CodePLTNotFound, "供应商插件绑定 %d 不存在", id)
	}
	return binding, nil
}

// Create 新建一条绑定。
//
// 判定顺序（每一步都刻意 fail-closed）：
//  1. 补齐可推导的默认值（environment 为空 → production，与旧 UpsertSupplier 的
//     `?? 'production'` 一致）。**只补这一个字段**：provider_key、plugin_id、
//     凭据等必须由调用方显式给出，给它们猜默认值会让一条配置错误的绑定向
//     生产上游发起调用；
//  2. 绑定自身必须自洽（Validate：ID 非零、状态闭集、JSON 合法、密文非空白）；
//  3. 供应商必须**存在**，否则会触发 FK 错误——翻译成 404 而不是 500；
//  4. 供应商必须**启用**。给停用供应商新增绑定等于给一条已下线的关系写新凭据，
//     之后路由会选中它（绑定自身是启用的），故障表现离原因很远；
//  5. 唯一键 (supplier, plugin, environment) 必须为空。重复绑定会让「按 provider
//     选可用绑定」退化成随机，且事后无法自证该退哪一条。
//
// 第 5 步先查一次再插入，但**真正的兜底是唯一键**：并发两次创建都能查到空，
// 随后一次在 uk_supplier_plugin_env 上失败，仓储把它翻译成 ErrBindingExists。
// 两条路径都映射到 UPS_BINDING_EXISTS（409），客户端行为一致。
func (s *BindingService) Create(ctx context.Context, binding *SupplierPluginBinding) (*SupplierPluginBinding, error) {
	if err := s.ensureReady(); err != nil {
		return nil, err
	}
	if binding == nil {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"绑定不能为 nil（新建时必须提交完整绑定内容）")
	}
	if binding.Environment == "" {
		binding.Environment = EnvironmentProduction
	}
	if err := binding.Validate(); err != nil {
		return nil, err
	}

	supplier, err := s.requireSupplier(ctx, binding.SupplierID)
	if err != nil {
		return nil, err
	}
	if !supplier.Enabled() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"供应商 %d（%s）当前为%s，不能新增绑定：请先启用供应商，否则路由会选中一条本不该生效的凭据",
			supplier.ID, supplier.Name, supplier.Status.Label())
	}

	if _, err := s.repo.FindByTriple(ctx, binding.SupplierID, binding.PluginID, binding.Environment); err == nil {
		return nil, bindingExistsError(binding)
	} else if !errors.Is(err, ErrBindingNotFound) {
		return nil, fmt.Errorf("upstream: 查询供应商 %d 的绑定唯一键失败: %w", binding.SupplierID, err)
	}

	now := s.now()
	binding.CreatedAt = &now
	binding.UpdatedAt = &now
	// Environment 的非空与字符集已由 Validate 拦住（空环境会成为第三个
	// 「隐形环境」让唯一键失效），这里不再重复判断，避免留下永远走不到的分支。

	if err := s.repo.Insert(ctx, binding); err != nil {
		switch {
		case errors.Is(err, ErrBindingExists):
			return nil, bindingExistsError(binding)
		case errors.Is(err, ErrSupplierNotFound):
			return nil, errs.Newf(errs.CodeUPSSupplierNotFound,
				"供应商 %d 不存在（可能已被并发删除）", binding.SupplierID).WithCause(err)
		default:
			return nil, fmt.Errorf("upstream: 写入供应商 %d 的插件绑定失败: %w", binding.SupplierID, err)
		}
	}
	return binding, nil
}

// SetStatus 启用或停用一条绑定。
//
// 幂等：目标状态与当前一致时直接返回当前值（不写库、不报错）。管理端批量
// 启停重放时不该因为「已经是这个状态」而收到冲突错误。
func (s *BindingService) SetStatus(ctx context.Context, id uint64, status BindingStatus, operatorID *uint64) (*SupplierPluginBinding, error) {
	if err := s.ensureReady(); err != nil {
		return nil, err
	}
	if err := validateBindingID(id); err != nil {
		return nil, err
	}
	if !status.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"绑定状态非法：%d（只允许 0=停用/1=启用）", status)
	}
	if err := validateOptionalID("operator_id", operatorID); err != nil {
		return nil, err
	}

	current, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.Status == status {
		return current, nil
	}

	now := s.now()
	if err := s.repo.UpdateStatus(ctx, id, status, operatorID, now); err != nil {
		if errors.Is(err, ErrBindingNotFound) {
			return nil, errs.Newf(errs.CodePLTNotFound,
				"供应商插件绑定 %d 不存在", id).WithCause(err)
		}
		return nil, fmt.Errorf("upstream: 更新供应商插件绑定 %d 状态失败: %w", id, err)
	}
	current.Status = status
	current.UpdatedBy = operatorID
	current.UpdatedAt = &now
	return current, nil
}

// RecordCheck 记录一次连通性检查结果。
//
// 只写最近一次结果（迁移没有历史表），因此调用方无需关心幂等：后写覆盖先写。
// errSummary 在 status=failed 时**必须**给出，成功后必须为 nil——
// 迁移与应用都约定「失败不留原因」会让排障无从下手，而「成功却带错误摘要」
// 会让下一个人误以为检查其实失败了。
func (s *BindingService) RecordCheck(ctx context.Context, id uint64, status CheckStatus, errSummary *string, checkedAt time.Time) error {
	if err := s.ensureReady(); err != nil {
		return err
	}
	if err := validateBindingID(id); err != nil {
		return err
	}
	if !status.Known() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"检查结果非法：%q（只允许 success/failed）", string(status))
	}
	if checkedAt.IsZero() {
		return errs.New(errs.CodePLTValidationFailed,
			"检查时间不能为零值（无法区分「刚检查」与「从未检查」）")
	}
	if status == CheckFailed {
		if errSummary == nil || strings.TrimSpace(*errSummary) == "" {
			return errs.New(errs.CodePLTValidationFailed,
				"检查失败必须给出失败摘要（不带原因的 failed 无法排障）")
		}
	} else if errSummary != nil {
		return errs.New(errs.CodePLTValidationFailed,
			"检查成功不应携带失败摘要（会让人误以为检查实际失败）")
	}
	if errSummary != nil {
		if err := validateOptionalText("last_check_error", errSummary, maxCheckErrorLen); err != nil {
			return err
		}
	}

	if err := s.repo.RecordCheck(ctx, id, status, errSummary, checkedAt.UTC()); err != nil {
		if errors.Is(err, ErrBindingNotFound) {
			return errs.Newf(errs.CodePLTNotFound,
				"供应商插件绑定 %d 不存在", id).WithCause(err)
		}
		return fmt.Errorf("upstream: 记录供应商插件绑定 %d 的检查结果失败: %w", id, err)
	}
	return nil
}

// requireSupplier 读取供应商，并把「不存在」翻译成 UPS_SUPPLIER_NOT_FOUND。
func (s *BindingService) requireSupplier(ctx context.Context, supplierID uint64) (*Supplier, error) {
	if err := validateSupplierID(supplierID); err != nil {
		return nil, err
	}
	supplier, err := s.suppliers.LookupSupplier(ctx, supplierID)
	if err != nil {
		if errors.Is(err, ErrSupplierNotFound) {
			return nil, errs.Newf(errs.CodeUPSSupplierNotFound,
				"供应商 %d 不存在", supplierID).WithCause(err)
		}
		return nil, fmt.Errorf("upstream: 读取供应商 %d 失败: %w", supplierID, err)
	}
	if supplier == nil {
		return nil, errs.Newf(errs.CodeUPSSupplierNotFound, "供应商 %d 不存在", supplierID)
	}
	return supplier, nil
}

// bindingExistsError 构造唯一键冲突错误。
//
// 错误码用 UPS_BINDING_EXISTS（409）：这是「资源已存在」而不是「参数填错」，
// 客户端应提示运营去编辑既有绑定，而不是改一个字段重试。
func bindingExistsError(b *SupplierPluginBinding) error {
	return errs.Newf(errs.CodeUPSBindingExists,
		"供应商 %d 已存在插件 %d 在环境 %q 下的绑定：同一 (供应商, 插件, 环境) 只允许一条，否则路由会随机选中其中一条",
		b.SupplierID, b.PluginID, b.Environment).
		WithFields(errs.FieldError{Field: "environment", Message: "该供应商在此插件与环境下的绑定已存在"}).
		WithCause(ErrBindingExists)
}
