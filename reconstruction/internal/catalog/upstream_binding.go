package catalog

// 商品与上游的绑定（C-CAT-016~019）。
//
// 绑定关系回答一个问题：**这个商品在某个上游那边对应什么、由谁去开通**。
// 本文件只处理「商品级绑定」（catalog_product_upstream_bindings）；
// 服务实例级绑定（catalog_service_upstream_bindings）记录的是**开通结果**
// （上游服务 ID、账号、加密凭据快照），由 provisioning 在开通成功后写入，
// 本文件不读也不写它——把「开通前解析」和「开通后记账」混在一起，
// 会让一次失败的解析看起来像已经绑定了上游。
//
// # 域边界
//
// 上游/插件域只以 ID 出现（SupplierID / PluginID），不 import 对方包、
// 不建 FK。上游商品标识（UpstreamProductID）是对方域的字符串主键，
// 本域原样保存、原样透传，不做格式解释。
//
// # 核心不变量
//
// 一个商品在同一时刻**最多一个启用的绑定**。开通时若发现多个启用绑定，
// 必须报错而不是「按 id 最小/最新挑一个」：选错绑定意味着用户的订单
// 被开通到另一个上游商品，事后无法从我方数据自证该退哪一个。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// 绑定状态（对应 `catalog_product_upstream_bindings.status`）。
//
// 迁移保留了旧值语义（1=启用），因此这里只声明已知两值；
// 历史数据中的其它值一律按**未启用**处理（见 UpstreamBinding.Enabled），
// 而不是报错：脏状态不应阻断开通解析，但绝不能把它当成启用。
const (
	// BindingStatusDisabled 停用
	BindingStatusDisabled uint8 = 0
	// BindingStatusEnabled 启用
	BindingStatusEnabled uint8 = 1
)

// UpstreamBinding 是「商品 → 上游商品」的绑定。
//
// 它是开通决策的唯一输入：插件按 PluginID 选择执行器，按 SupplierID
// 找到上游账号配置，按 UpstreamProductID 下单。任一字段缺失都会让开通
// 落到错误的地方或直接失败，因此解析阶段必须完整校验。
type UpstreamBinding struct {
	ID uint64
	// ProductID 是域内商品 ID（catalog_products.id）。
	ProductID uint64
	// SupplierID 是上游供应方插件绑定 ID（`supplier_plugin_binding_id`），
	// 属于 upstream 域，本域只存 ID、不 import 对方包。
	SupplierID uint64
	// PluginID 是执行开通的插件 ID（plugin 域），同样只存 ID。
	PluginID uint64
	// ProviderKey 是上游标识（如 mcloud/zjmf），仅用于日志与路由辅助；
	// 历史数据可能存在空值，因此校验时不强制。
	ProviderKey string
	// UpstreamProductID 是上游商品标识，开通下单时必须原样带上。
	UpstreamProductID string
	// AutoSetup 是否允许系统自动开通（绑定级开关）。
	// 商品级 auto_setup 与开通方式的合并由适配器/商品解析负责，
	// 这里保留原始值供调用方判断。
	AutoSetup bool
	// Status 是库中原始状态值。1=启用；其它值一律视为未启用。
	Status uint8
}

// Enabled 报告绑定是否启用。
//
// **只有 1 才算启用**：旧库 status 是裸 TINYINT，历史值不一定只有 0/1。
// 未知值按未启用处理（fail-closed）——把未知值当启用会拿一条语义不明的
// 绑定去开通真实订单，而不启用最多只是报「未配置上游」。
func (b *UpstreamBinding) Enabled() bool { return b.Status == BindingStatusEnabled }

// Validate 校验绑定自身的不变量（不含商品/插件是否存在的跨域检查）。
//
// 管理端写入绑定前必须调用：一条缺上游商品标识的绑定会在此后每次开通时
// 失败，错误却记在「开通失败」上，排查成本远高于写入口拦截。
func (b *UpstreamBinding) Validate() error {
	if problem := b.configProblem(); problem != "" {
		return errs.New(errs.CodeCATAttributeInvalid, "上游绑定配置不合法："+problem)
	}
	return nil
}

// configProblem 返回第一条配置问题，空串表示无问题。
//
// 独立成函数是为了让「管理端校验」与「开通解析」共用同一套判据，
// 但各自映射到合适的错误码：前者是 422 配置错误，后者是 409 无法开通。
func (b *UpstreamBinding) configProblem() string {
	if b.ProductID == 0 {
		return "product_id 不能为 0"
	}
	if b.SupplierID == 0 {
		return "supplier_plugin_binding_id 不能为 0（上游账号未知，无法开通）"
	}
	if b.PluginID == 0 {
		return "plugin_id 不能为 0（没有执行开通的插件）"
	}
	if strings.TrimSpace(b.UpstreamProductID) == "" {
		return "upstream_product_id 不能为空（上游无对应商品）"
	}
	return ""
}

// BindingRepository 是商品上游绑定的持久化契约。
//
// 适配器必须实现的语义（写进接口，避免每个调用方各自记住）：
//   - 无行时返回空切片（非 nil），不要返回错误；
//   - `GetEnabled` SQL 侧必须过滤 `status = 1`，服务层仍会二次过滤，
//     适配器漏写过滤条件时宁可少解析，也不能多解析；
//   - 按 `id` 升序返回，保证同一请求多次解析的顺序稳定（便于日志比对）。
type BindingRepository interface {
	// ListByProduct 列出商品的全部绑定（含停用），供管理端展示。
	ListByProduct(ctx context.Context, productID uint64) ([]UpstreamBinding, error)
	// GetEnabled 列出商品**已启用**的绑定；开通解析只认这个结果。
	GetEnabled(ctx context.Context, productID uint64) ([]UpstreamBinding, error)
}

// ProvisionModeReader 是商品的「技术开通方式」读取契约。
//
// 为什么不在 BindingRepository 里加这个方法：绑定仓储的职责是绑定行本身，
// 而开通方式来自商品与产品类型（auto_setup / fulfillment_mode）。
// 拆成独立接口后，仓储适配器可以按需实现（同一适配器实现两个接口即可），
// 也不会让「只想读绑定列表」的调用方被迫实现不关心的查询。
//
// **零启用绑定时它是必需的**：无法判定商品是否属于人工开通，
// 就无法给出「需人工开通」与「未配置上游」这两种不同处置。
type ProvisionModeReader interface {
	// ProductProvisionType 返回商品的技术开通方式（manual/auto/plugin）。
	ProductProvisionType(ctx context.Context, productID uint64) (ProvisionType, error)
}

// 开通解析的失败原因哨兵。
//
// 统一挂在 errs.CodePRVBindingUnresolved（HTTP 409）之下，并用 WithCause
// 保留具体原因：调用方既要按 problem+json 的 code 渲染，也要能用 errors.Is
// 区分「该走人工开通流程」与「该让运营补配置」——两者都不该重试。
var (
	// ErrManualProvisionRequired 商品是人工开通型，本来就没有上游绑定。
	ErrManualProvisionRequired = errors.New("catalog: 商品需人工开通")
	// ErrUpstreamBindingMissing 商品应有上游绑定，但没有任何启用绑定。
	ErrUpstreamBindingMissing = errors.New("catalog: 商品未配置上游绑定")
	// ErrUpstreamBindingAmbiguous 存在多个启用绑定，无法确定开通目标。
	ErrUpstreamBindingAmbiguous = errors.New("catalog: 商品存在多个启用上游绑定")
)

// BindingService 是上游绑定的用例层。
type BindingService struct {
	repo BindingRepository
	// modeReader 可能为 nil（仓储适配器未实现 ProvisionModeReader）；
	// 只有在「零启用绑定」需要区分人工开通时才会用到，缺了即 fail-closed。
	modeReader ProvisionModeReader
}

// NewBindingService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是等第一次开通才 panic。
// 仓储同时实现 ProvisionModeReader 时自动采用——多数适配器本来就同时持有
// 商品与绑定两张表的查询，再让调用方额外传一个同物体会显得多余。
// 若适配器把两种查询拆在不同对象上，用 NewBindingServiceWithModeReader 显式注入。
func NewBindingService(repo BindingRepository) (*BindingService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: BindingRepository 不能为 nil（服务装配缺失）")
	}
	var reader ProvisionModeReader
	if r, ok := repo.(ProvisionModeReader); ok {
		reader = r
	}
	return &BindingService{repo: repo, modeReader: reader}, nil
}

// NewBindingServiceWithModeReader 显式注入开通方式读取器。
//
// 两个依赖都做 nil 检查：缺任何一种，零启用绑定时都无法给出正确处置，
// 属于装配错误，必须在启动阶段失败。
func NewBindingServiceWithModeReader(repo BindingRepository, reader ProvisionModeReader) (*BindingService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: BindingRepository 不能为 nil（服务装配缺失）")
	}
	if reader == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ProvisionModeReader 不能为 nil（服务装配缺失）")
	}
	return &BindingService{repo: repo, modeReader: reader}, nil
}

// ListByProduct 列出商品的全部绑定（含停用），供管理端与审计使用。
//
// 停用绑定不能丢：运营需要看到「曾经绑过什么、为何停用」，
// 否则同一个上游错误会被反复配置。
func (s *BindingService) ListByProduct(ctx context.Context, productID uint64) ([]UpstreamBinding, error) {
	if err := validateProductID(productID); err != nil {
		return nil, err
	}
	items, err := s.repo.ListByProduct(ctx, productID)
	if err != nil {
		return nil, fmt.Errorf("catalog: 查询商品 %d 的上游绑定失败: %w", productID, err)
	}
	// 空列表必须是 []，不能是 null：前端 .map/.length 对 null 会崩，
	// 而「没有绑定」是正常状态（人工开通商品就是如此）。
	if items == nil {
		return []UpstreamBinding{}, nil
	}
	return items, nil
}

// ResolveForProvision 解析开通时使用哪一个上游绑定。
//
// 判定顺序（每一步都刻意 fail-closed）：
//  1. 多个启用绑定 → 报错并列出 ID。**不能随便挑一个**：开通会写到真实上游，
//     挑错绑定意味着订单落到另一个商品上，且事后我方数据无法自证该退哪个。
//  2. 恰好一个启用绑定 → 校验绑定完整性后返回。
//  3. 零个启用绑定 → 看商品的开通方式：
//     manual 返回「需人工开通」（这是预期状态，不是配置错误）；
//     auto/plugin 返回「未配置上游」（运营漏配，需要补）；
//     无法判定开通方式（适配器未实现 ProvisionModeReader）返回内部错误，
//     绝不静默按某种方式处理。
func (s *BindingService) ResolveForProvision(ctx context.Context, productID uint64) (*UpstreamBinding, error) {
	if err := validateProductID(productID); err != nil {
		return nil, err
	}

	raw, err := s.repo.GetEnabled(ctx, productID)
	if err != nil {
		return nil, fmt.Errorf("catalog: 读取商品 %d 的启用上游绑定失败: %w", productID, err)
	}

	// 二次过滤：适配器契约要求只返回启用行，但漏写过滤条件时
	// 宁可少解析（报未配置）也不能拿停用绑定去开通。
	enabled := make([]UpstreamBinding, 0, len(raw))
	for i := range raw {
		if raw[i].Enabled() {
			enabled = append(enabled, raw[i])
		}
	}

	switch len(enabled) {
	case 0:
		return nil, s.resolveWithoutBinding(ctx, productID)
	case 1:
		b := enabled[0]
		// 绑定行的 product_id 与请求不符说明适配器查询条件有误（串行/漏 WHERE），
		// 此时返回的绑定不能用于开通。
		if b.ProductID != productID {
			return nil, errs.Newf(errs.CodePRVBindingUnresolved,
				"商品 %d 的启用上游绑定 %d 属于商品 %d，绑定数据错位，拒绝开通",
				productID, b.ID, b.ProductID)
		}
		if problem := b.configProblem(); problem != "" {
			return nil, errs.Newf(errs.CodePRVBindingUnresolved,
				"商品 %d 的启用上游绑定 %d 数据不完整：%s", productID, b.ID, problem).
				WithCause(ErrUpstreamBindingMissing)
		}
		return &b, nil
	default:
		ids := make([]string, 0, len(enabled))
		for i := range enabled {
			ids = append(ids, strconv.FormatUint(enabled[i].ID, 10))
		}
		return nil, errs.Newf(errs.CodePRVBindingUnresolved,
			"商品 %d 有 %d 个启用上游绑定（ID: %s），无法确定开通目标；请停用多余绑定",
			productID, len(enabled), strings.Join(ids, ", ")).
			WithCause(ErrUpstreamBindingAmbiguous)
	}
}

// resolveWithoutBinding 处理「零启用绑定」的三种去向。
//
// 之所以要区分人工开通与漏配：前者是商品的正常形态，用户/客服应看到
// 「需人工开通」的明确提示；后者是运营配置错误，提示「未配置上游」
// 才能指向正确的人去修。把两者合并成一句会让人无从下手。
func (s *BindingService) resolveWithoutBinding(ctx context.Context, productID uint64) error {
	if s.modeReader == nil {
		// 依赖缺失是装配错误，不是业务状态：报 500 让部署阶段暴露，
		// 而不是猜一个默认值把人工开通商品误报成配置缺失。
		return errs.Newf(errs.CodePLTInternal,
			"catalog: BindingRepository 未实现 ProvisionModeReader，无法判定商品 %d 是否需人工开通（服务装配缺失）",
			productID)
	}

	mode, err := s.modeReader.ProductProvisionType(ctx, productID)
	if err != nil {
		return fmt.Errorf("catalog: 读取商品 %d 的开通方式失败: %w", productID, err)
	}

	switch mode {
	case ProvisionManual:
		return errs.Newf(errs.CodePRVBindingUnresolved,
			"商品 %d 需人工开通：未配置启用的上游绑定", productID).
			WithCause(ErrManualProvisionRequired)
	case ProvisionAuto, ProvisionPlugin:
		return errs.Newf(errs.CodePRVBindingUnresolved,
			"商品 %d 未配置上游绑定（开通方式 %s）", productID, mode).
			WithCause(ErrUpstreamBindingMissing)
	default:
		// 非法枚举说明商品/类型数据异常：不能当成 auto 去要上游，
		// 也不能当成 manual 去让运营补配置，只能报内部错误。
		return errs.Newf(errs.CodePLTInternal,
			"商品 %d 的开通方式 %q 非法，无法判定是否需要上游绑定", productID, mode)
	}
}
