// Package catalog 是商品目录域：商品类型 / 属性 Schema / 三级分组 / 商品 /
// 发布包 / 营销组 / 上游绑定 / 服务实例。
//
// # 域边界
//
// 不得 import 其它业务域（finance / billing / identity / upstream / plugin …）。
// 只依赖：标准库、`internal/platform`、`db/gen`。
//
// 跨域引用一律**只存 ID、不建 FK、不 import 对方包**：
//   - identity：Service.UserID、各类操作人快照
//   - billing：Service.OrderID / InvoiceID / RenewCouponID
//   - upstream / plugin：上游绑定里的 SupplierPluginBindingID / PluginID
//
// 同步调用由消费方在自己包里定义接口、`cmd/` 注入；异步走领域事件。
// 本文件是**领域模型基础**，服务层与仓储不得在此追加实现代码。
//
// # 核心不变量
//
//  1. 金额一律 `int64` 分（字段后缀 `Cents`），禁 `float`；
//     发布包、锁定定价、优惠快照这些 JSON 里的金额键同样必须是整数分。
//  2. 商品是本域唯一保留软删的实体（`DeletedAt`）：历史订单/账单引用其快照，
//     删除后不得复活，查询默认过滤（MIGRATION-MAP §15）。
//  3. 服务实例属交易四表，**无软删**；迁移时不得把历史 NULL 时间伪造为迁移时刻，
//     因此时间字段用指针：`nil` 表示「旧库本来就是 NULL」，与零值语义不同。
//  4. 分组严格三级（一级 → 二级 → 三级 → 商品）；越级或跨父挂载会让
//     用户端「已开通产品」按一级菜单 code 分组时算错归属（P0 R-15/R-16）。
//  5. 发布包不可变：已发布版本只读，任何修改都必须产生新版本（C-CAT-007）。
package catalog

import (
	"encoding/json"
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ProductStatus 是商品的售卖状态。
//
// 注意：库里的 `catalog_products.status` 只有 0（下架）/ 1（上架）两值，
// 因此 `sold_out` **不落库**，而是由「上架 + 库存售罄」派生
// （见 ProductStatus.EffectiveFromStock）。把派生状态写进库会让
// 「status 与 stock 互相矛盾」的脏数据无法自证哪边是对的。
type ProductStatus string

const (
	// ProductOnSale 上架可售
	ProductOnSale ProductStatus = "on_sale"
	// ProductOffSale 下架不可售
	ProductOffSale ProductStatus = "off_sale"
	// ProductSoldOut 上架但库存售罄（派生值，不落库）
	ProductSoldOut ProductStatus = "sold_out"
)

// Valid 报告状态是否是合法取值。
func (s ProductStatus) Valid() bool {
	switch s {
	case ProductOnSale, ProductOffSale, ProductSoldOut:
		return true
	default:
		return false
	}
}

// Sellable 报告该状态下是否允许下单。
//
// 只认 `on_sale`：`sold_out` 是「曾经上架、当下无货」，不能拿来做
// 「能否下单」的判据——下单前的库存校验必须再看一次实时库存。
func (s ProductStatus) Sellable() bool { return s == ProductOnSale }

// ProductStatusFromDB 把库里的 0/1 状态转为领域状态。
//
// 独立成函数而非裸转换：非法值必须显式报错，不能默默当成下架，
// 否则一条脏数据会让商品在后台「凭空消失」而无人知晓。
func ProductStatusFromDB(status int8) (ProductStatus, error) {
	switch status {
	case 1:
		return ProductOnSale, nil
	case 0:
		return ProductOffSale, nil
	default:
		return "", errs.Newf(errs.CodePLTInternal,
			"catalog_products.status 出现非法值 %d（只允许 0/1），数据需要人工核查", status)
	}
}

// EffectiveFromStock 结合库存派生对外展示状态。
//
// 库存 `-1` 表示不限（与建表注释一致），此时永远不派生 `sold_out`。
func (s ProductStatus) EffectiveFromStock(stock int32) ProductStatus {
	if s == ProductOnSale && stock == 0 {
		return ProductSoldOut
	}
	return s
}

// BillingCycle 是计费周期。
//
// 取值来自库注释与旧系统 `ServiceRenewService::CYCLE_SORT_MAP`；
// 用枚举而非裸 string，是因为周期拼错会让续费金额按默认月费算错。
type BillingCycle string

const (
	// CycleMonthly 月付
	CycleMonthly BillingCycle = "monthly"
	// CycleQuarterly 季付
	CycleQuarterly BillingCycle = "quarterly"
	// CycleSemiannually 半年付
	CycleSemiannually BillingCycle = "semiannually"
	// CycleAnnually 年付
	CycleAnnually BillingCycle = "annually"
	// CycleBiennially 两年付
	CycleBiennially BillingCycle = "biennially"
	// CycleTriennially 三年付
	CycleTriennially BillingCycle = "triennially"
	// CycleOnetime 一次性（非周期，无续费）
	CycleOnetime BillingCycle = "onetime"
)

// Valid 报告周期是否是合法取值。
func (c BillingCycle) Valid() bool {
	switch c {
	case CycleMonthly, CycleQuarterly, CycleSemiannually, CycleAnnually,
		CycleBiennially, CycleTriennially, CycleOnetime:
		return true
	default:
		return false
	}
}

// Months 返回该周期覆盖的月数；`onetime` 与未知值返回 0。
//
// 保留 0 而**不是**像旧系统那样「未知按 1 个月」：新系统里把一次性商品
// 当按月卖会直接算错价格，宁可显式拒绝也不静默取默认值。
func (c BillingCycle) Months() int {
	switch c {
	case CycleMonthly:
		return 1
	case CycleQuarterly:
		return 3
	case CycleSemiannually:
		return 6
	case CycleAnnually:
		return 12
	case CycleBiennially:
		return 24
	case CycleTriennially:
		return 36
	case CycleOnetime:
		return 0
	default:
		return 0
	}
}

// ProvisionType 是商品/绑定的开通方式。
//
// 与 ProductType.FulfillmentMode 的区别：后者是**目录声明**（这类商品怎么交付），
// 本枚举是**技术执行方式**（下单后由谁去开通），由 auto_setup 与插件绑定共同决定。
type ProvisionType string

const (
	// ProvisionManual 人工开通
	ProvisionManual ProvisionType = "manual"
	// ProvisionAuto 系统直连上游自动开通
	ProvisionAuto ProvisionType = "auto"
	// ProvisionPlugin 由上游插件声明并执行开通
	ProvisionPlugin ProvisionType = "plugin"
)

// Valid 报告开通方式是否是合法取值。
func (p ProvisionType) Valid() bool {
	switch p {
	case ProvisionManual, ProvisionAuto, ProvisionPlugin:
		return true
	default:
		return false
	}
}

// BillingMode 是产品类型的计费形态，对应 CHECK(catalog_product_types.billing_mode)。
type BillingMode string

const (
	// BillingRecurring 周期订阅
	BillingRecurring BillingMode = "recurring"
	// BillingOneTime 一次性
	BillingOneTime BillingMode = "one_time"
	// BillingUsage 按量
	BillingUsage BillingMode = "usage"
)

// Valid 报告计费形态是否是合法取值。
func (m BillingMode) Valid() bool {
	switch m {
	case BillingRecurring, BillingOneTime, BillingUsage:
		return true
	default:
		return false
	}
}

// FulfillmentMode 是产品类型的交付形态，对应 CHECK(catalog_product_types.fulfillment_mode)。
type FulfillmentMode string

const (
	// FulfillProvisioning 开通服务实例
	FulfillProvisioning FulfillmentMode = "provisioning"
	// FulfillEntitlementGrant 仅授予权益（无实例）
	FulfillEntitlementGrant FulfillmentMode = "entitlement_grant"
	// FulfillManual 人工交付
	FulfillManual FulfillmentMode = "manual"
)

// Valid 报告交付形态是否是合法取值。
func (m FulfillmentMode) Valid() bool {
	switch m {
	case FulfillProvisioning, FulfillEntitlementGrant, FulfillManual:
		return true
	default:
		return false
	}
}

// ServiceStatus 是服务实例生命周期状态。
//
// 与库中 `catalog_services.status` 的 0..4 一一对应；服务是交易四表之一，
// 无软删，因此「已终止」也是终态数据而非删除。
type ServiceStatus string

const (
	// ServiceProvisioning 开通中
	ServiceProvisioning ServiceStatus = "provisioning"
	// ServiceActive 运行中
	ServiceActive ServiceStatus = "active"
	// ServiceSuspended 已暂停
	ServiceSuspended ServiceStatus = "suspended"
	// ServiceTerminated 已终止（终态）
	ServiceTerminated ServiceStatus = "terminated"
	// ServiceFailed 异常（需人工介入）
	ServiceFailed ServiceStatus = "failed"
)

// Valid 报告服务状态是否是合法取值。
func (s ServiceStatus) Valid() bool {
	switch s {
	case ServiceProvisioning, ServiceActive, ServiceSuspended, ServiceTerminated, ServiceFailed:
		return true
	default:
		return false
	}
}

// ServiceStatusFromDB 把库里的 0..4 转为领域状态。
//
// 非法值一律报错：服务状态决定是否续费/是否展示，猜错会直接影响用户。
func ServiceStatusFromDB(status int8) (ServiceStatus, error) {
	switch status {
	case 0:
		return ServiceProvisioning, nil
	case 1:
		return ServiceActive, nil
	case 2:
		return ServiceSuspended, nil
	case 3:
		return ServiceTerminated, nil
	case 4:
		return ServiceFailed, nil
	default:
		return "", errs.Newf(errs.CodePLTInternal,
			"catalog_services.status 出现非法值 %d（只允许 0..4），数据需要人工核查", status)
	}
}

// Product 是商品的对外视图。
//
// 金额字段全部为整数分；`PricingCents` 的键是计费周期，值是**整数分单价**。
// ETL 遇到无法映射到 BillingCycle 的价格键必须显式失败，禁止悄悄丢弃——
// 丢掉一个周期就是少卖一个档位。
type Product struct {
	ID                  uint64
	Name                string
	GroupID             *uint64
	ServiceTypeCode     *string
	ProductTypeCode     string
	ConsoleTemplate     string
	PurchaseTemplateKey *string
	ActiveReleaseID     *uint64
	CustomDisplayName   *string
	Remark              *string
	PricingCents        map[BillingCycle]int64
	SetupFeeCents       int64
	ConfigOptions       json.RawMessage
	PurchaseRequires    json.RawMessage
	// Stock 库存数量，-1 表示不限
	Stock int32
	// Status 是库中落库状态（on_sale / off_sale）；
	// 对外展示请用 EffectiveStatus()，它会补上派生的 sold_out。
	Status    ProductStatus
	SortOrder int32
	// AutoSetup 是否自动开通（旧列语义，与 ProvisionType 的映射见 ProvisionType）
	AutoSetup bool
	CreatedAt *time.Time
	UpdatedAt *time.Time
	// DeletedAt 软删除时间；非 nil 的商品不得出现在售卖路径
	DeletedAt *time.Time
}

// EffectiveStatus 返回结合库存后的对外状态。
func (p *Product) EffectiveStatus() ProductStatus {
	return p.Status.EffectiveFromStock(p.Stock)
}

// PriceCents 返回指定周期的单价；该周期未定价时第二个返回值为 false。
//
// 用逗号 ok 而不是返回 0：0 分是合法的免费档位，不能拿它表示「没有」。
func (p *Product) PriceCents(cycle BillingCycle) (int64, bool) {
	cents, ok := p.PricingCents[cycle]
	return cents, ok
}

// Validate 校验商品自身的不变量（不含跨行存在性检查）。
func (p *Product) Validate() error {
	if err := validateProductID(p.ID); err != nil {
		return err
	}
	return p.validateFields()
}

// validateFields 校验商品字段不变量，**不含主键**。
//
// 拆出来是为了让写路径的「新建商品」复用同一套规则：新建时主键尚未生成
// （0 不是合法键），但其余不变量与更新完全一致。若两处各写一份，
// 「某个字段只在更新时被校验」这类漂移几乎必然出现。
//
// 长度上限对应迁移 000011 的列宽（name VARCHAR(190)、product_type VARCHAR(30)、
// console_template VARCHAR(32)、purchase_template_key VARCHAR(64)）。读路径不经
// 这里（库里的行已经被列宽约束过），写路径必须校验，否则超长会成为 500。
func (p *Product) validateFields() error {
	if p.Name == "" {
		return errs.New(errs.CodePLTValidationFailed, "商品 name 不能为空")
	}
	if len(p.Name) > maxProductNameLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"商品 name 超过 %d 字符（列宽 VARCHAR(%d)）", maxProductNameLen, maxProductNameLen)
	}
	if p.ProductTypeCode == "" {
		return errs.New(errs.CodePLTValidationFailed, "商品 product_type 不能为空")
	}
	if len(p.ProductTypeCode) > maxProductTypeLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"商品 product_type 超过 %d 字符（列宽 VARCHAR(%d)）", maxProductTypeLen, maxProductTypeLen)
	}
	if len(p.ConsoleTemplate) > maxConsoleTemplateLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"商品 console_template 超过 %d 字符（列宽 VARCHAR(%d)）", maxConsoleTemplateLen, maxConsoleTemplateLen)
	}
	if p.PurchaseTemplateKey != nil && len(*p.PurchaseTemplateKey) > maxPurchaseTemplateKeyLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"商品 purchase_template_key 超过 %d 字符（列宽 VARCHAR(%d)）",
			maxPurchaseTemplateKeyLen, maxPurchaseTemplateKeyLen)
	}
	if p.GroupID != nil {
		if err := validateGroupID(*p.GroupID); err != nil {
			return err
		}
	}
	if !p.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "商品状态非法：%q", p.Status)
	}
	if p.SetupFeeCents < 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "初装费不能为负：%d 分", p.SetupFeeCents)
	}
	if p.Stock < -1 {
		return errs.Newf(errs.CodePLTValidationFailed, "库存非法：%d（-1 表示不限，其余必须 >= 0）", p.Stock)
	}
	for cycle, cents := range p.PricingCents {
		if !cycle.Valid() {
			return errs.Newf(errs.CodePLTValidationFailed, "价格 JSON 出现未知计费周期：%q", cycle)
		}
		if cents < 0 {
			return errs.Newf(errs.CodePLTValidationFailed, "周期 %s 的价格为负：%d 分", cycle, cents)
		}
	}
	return nil
}

// 写路径的列宽上限，逐条对应迁移 000011_catalog.up.sql 的 `catalog_products` 定义。
//
// 为什么不靠 MySQL 的严格模式兜底：超长在非严格模式下会被**静默截断**
// （运营填了 200 字的商品名，落库变成 190 字且无人知晓）；严格模式下则是
// 1406 错误 → 500。两种都不对，写前显式拒绝才是唯一能给出字段级提示的做法。
const (
	maxProductNameLen         = 190 // name VARCHAR(190)
	maxProductTypeLen         = 30  // product_type VARCHAR(30)
	maxConsoleTemplateLen     = 32  // console_template VARCHAR(32)
	maxPurchaseTemplateKeyLen = 64  // purchase_template_key VARCHAR(64)
	maxProductDisplayNameLen  = 190 // custom_display_name VARCHAR(190)
	maxProductRemarkLen       = 255 // remark VARCHAR(255)
	maxProductServiceTypeLen  = 50  // service_type_code VARCHAR(50)
)

// ProductType 是产品类型注册表的对外视图。
//
// 「业务类型即能力契约」：类型决定购买页/控制台模板与交付方式，
// 因此 BillingMode / FulfillmentMode 必须是闭集枚举，不能是自由字符串。
type ProductType struct {
	ID                  uint64
	Code                string
	Label               string
	Icon                string
	PurchaseTemplateKey *string
	ConsoleTemplateKey  *string
	// Capabilities 能力清单（如 provisioning / entitlement_grant / manual）
	Capabilities    []string
	BillingMode     BillingMode
	FulfillmentMode FulfillmentMode
	PluginDriven    bool
	SortOrder       uint16
	Enabled         bool
	CreatedAt       *time.Time
	UpdatedAt       *time.Time
}

// Validate 校验产品类型自身的不变量。
func (t *ProductType) Validate() error {
	if t.Code == "" {
		return errs.New(errs.CodePLTValidationFailed, "产品类型 code 不能为空")
	}
	if t.Label == "" {
		return errs.New(errs.CodePLTValidationFailed, "产品类型 label 不能为空")
	}
	if !t.BillingMode.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "计费形态非法：%q", t.BillingMode)
	}
	if !t.FulfillmentMode.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "交付形态非法：%q", t.FulfillmentMode)
	}
	return nil
}

// ProductGroup 是商品分组树的一个节点（跨三张表统一视图）。
//
// Level=1/2/3 对应 catalog_first/second/third_product_groups：
// 只有一级节点带 `Code`（用户端「已开通产品」的分组键），
// 二级/三级节点只做展示与排序。
type ProductGroup struct {
	ID       uint64
	Level    uint8
	ParentID *uint64
	// Code 仅一级分组使用（P0 R-15/R-16 的菜单分组键）
	Code            *string
	ProductTypeCode *string
	Name            string
	Slug            *string
	Description     *string
	Icon            *string
	BannerImage     *string
	SortOrder       int32
	Visible         bool
	// System 是否系统内置（内置分组不可由运营删除）
	System    bool
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

// Validate 校验分组层级与父子关系。
func (g *ProductGroup) Validate() error {
	if err := validateGroupID(g.ID); err != nil {
		return err
	}
	if g.Name == "" {
		return errs.New(errs.CodePLTValidationFailed, "分组 name 不能为空")
	}
	switch g.Level {
	case 1:
		// 一级分组没有父节点；有父节点说明层级被串错，用户端菜单会挂错树。
		if g.ParentID != nil {
			return errs.New(errs.CodePLTValidationFailed, "一级分组不能有父分组")
		}
	case 2, 3:
		if g.ParentID == nil {
			return errs.Newf(errs.CodePLTValidationFailed, "%d 级分组必须有父分组", g.Level)
		}
		if err := validateGroupID(*g.ParentID); err != nil {
			return err
		}
	default:
		return errs.Newf(errs.CodePLTValidationFailed, "分组层级非法：%d（只允许 1/2/3）", g.Level)
	}
	return nil
}

// Service 是服务实例（交易四表之一）的对外视图。
//
// 跨域字段只有 ID（UserID / OrderID / InvoiceID / RenewCouponID），
// 本域不读也不写对方的表。
type Service struct {
	ID        uint64
	UserID    uint64
	ProductID uint64
	// OrderID 内部订单/开通投影 ID（billing 域），仅用于流程追踪
	OrderID *uint64
	// InvoiceID 最近一次关联账单 ID（billing 域）
	InvoiceID          *uint64
	Name               string
	Domain             string
	BillingCycle       BillingCycle
	AmountCents        int64
	LockedPricingCents map[BillingCycle]int64
	RenewCouponID      *uint64
	// RenewCouponSnapshot 优惠参数快照，形状归 billing/marketing 所有；
	// 本域原样透传，解析方必须把其中的金额键读成整数分（禁 float）。
	RenewCouponSnapshot []byte
	Status              ServiceStatus
	// ProvisionData 开通/上游实例数据（内含加密凭据），本域原样透传不解析。
	ProvisionData   json.RawMessage
	ExpiresAt       *time.Time
	AutoRenew       bool
	SuspendedReason *string
	CreatedAt       *time.Time
	UpdatedAt       *time.Time
	Remark          *string
	Operator        *string
	TraceID         *string
	// ProvisionLeaseToken 非 nil 表示有执行者正在开通（租约机制防并发重复开通）
	ProvisionLeaseToken *string
	ProvisionLeaseUntil *time.Time
	ProvisionAttempts   uint32
}

// Validate 校验服务实例自身的不变量。
func (s *Service) Validate() error {
	if err := validateServiceID(s.ID); err != nil {
		return err
	}
	if err := validateUserID(s.UserID); err != nil {
		return err
	}
	if err := validateProductID(s.ProductID); err != nil {
		return err
	}
	if !s.BillingCycle.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "服务计费周期非法：%q", s.BillingCycle)
	}
	if s.AmountCents < 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "服务金额不能为负：%d 分", s.AmountCents)
	}
	if !s.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "服务状态非法：%q", s.Status)
	}
	for cycle, cents := range s.LockedPricingCents {
		if !cycle.Valid() {
			return errs.Newf(errs.CodePLTValidationFailed, "锁定定价出现未知计费周期：%q", cycle)
		}
		if cents < 0 {
			return errs.Newf(errs.CodePLTValidationFailed, "锁定定价 %s 为负：%d 分", cycle, cents)
		}
	}
	return nil
}

// IsExpired 报告服务在给定时刻是否已到期。
//
// `ExpiresAt` 为 nil 表示永久有效（旧库存在此类行），不视为过期。
func (s *Service) IsExpired(now time.Time) bool {
	return s.ExpiresAt != nil && !s.ExpiresAt.After(now)
}

// ErrProductNotFound 表示商品不存在（含已软删，调用方应视为不可见）。
//
// 用哨兵错误而非业务码：上层需要区分「商品真的没有（404）」
// 与「查询失败（应重试）」，并能用 errors.Is 做分支。
var ErrProductNotFound = errors.New("catalog: 商品不存在")

// ErrServiceNotFound 表示服务实例不存在。
var ErrServiceNotFound = errors.New("catalog: 服务实例不存在")

// validateProductID 校验商品 ID。
//
// 0 不是合法主键，且把 0 当「未指定」放过去会让查询退化成全表扫描。
func validateProductID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "商品 ID 不能为 0")
	}
	return nil
}

// validateServiceID 校验服务实例 ID。
func validateServiceID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "服务 ID 不能为 0")
	}
	return nil
}

// validateGroupID 校验商品分组 ID。
func validateGroupID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "商品分组 ID 不能为 0")
	}
	return nil
}

// validateUserID 校验用户 ID（identity 域只借用 ID，不 import 对方包）。
func validateUserID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0")
	}
	return nil
}
