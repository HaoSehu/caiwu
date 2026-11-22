package catalog

// 商品写路径（管理端 CRUD），以及「保存即生成不可变发布包」的用例编排。
//
// # 为什么写路径单独一个文件
//
// `product.go` 是只读用例，文件头已钉死「商品写路径必须经发布包流程
// （C-CAT-007：已发布版本不可变），不走这里」。本文件是该承诺的落点：
// 更新商品 = 改主表 + 追加一行 release + 把旧 published 标 superseded +
// 切 active_release_id，四步在**同一个事务**里完成（事务边界由适配器持有，
// 域内只声明「一个方法 = 一个原子操作」）。
//
// # 不改发布包历史
//
// 更新商品**绝不** UPDATE 既有的 `catalog_product_releases` 行（除了把状态
// 从 published 改成 superseded 并记录 superseded_by）。manifest 一旦写下就是
// 历史证据：改它等于篡改「当时线上配置是什么」。
//
// # 输入校验的位置
//
// 字段级规则（名称非空、价格非负、库存 >= -1、列宽）在域内做，且与读路径
// 共用 `Product.validateFields`；跨行存在性（分组是否存在、产品类型是否注册）
// 只能由适配器查库，但它返回**具名哨兵错误**，由域服务翻译成 422 并指明字段，
// 绝不把外键 1452 兜底成 500。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// normalizeOptionalText 把可空文本归一：去首尾空白，空串折叠成 nil。
//
// `purchase_template_key: ""` 与「不传该字段」的语义相同（都表示跟随产品
// 类型默认），若不折叠，库会存一个空串，读取侧 `!= NULL` 就会把它当成
// 「已显式配置为无模板」，与「跟随默认」产生两种行为。
func normalizeOptionalText(v *string) *string {
	if v == nil {
		return nil
	}
	s := strings.TrimSpace(*v)
	if s == "" {
		return nil
	}
	return &s
}

// 商品写路径的哨兵错误。
//
// 用哨兵而不是直接返回业务码：适配器（cmd/adapter）只依赖本包的模型与哨兵，
// 不 import `platform/errs` 即可表达「分组不存在」这类跨行前置失败；
// 域服务再把它们翻译成带字段名的 422。这样 SQL 层的错误分类不会混进业务码表。
var (
	// ErrProductGroupNotFound 表示 group_id 没有命中 catalog_third_product_groups。
	//
	// 商品只能挂在**三级**分组下（外键 fk_products_group 就这么定义的）：
	// 传一级/二级分组 ID 会命中「看起来存在但不是合法挂载点」的坑，
	// 因此适配器必须查三级表而不是「任意层级存在即可」。
	ErrProductGroupNotFound = errors.New("catalog: 商品分组不存在（商品只能挂在三级分组下）")
	// ErrProductTypeNotFound 表示 product_type 不是已注册的产品类型 code。
	ErrProductTypeNotFound = errors.New("catalog: 产品类型未注册")
	// ErrProductHasServices 表示该商品下已有服务实例，不能删除。
	ErrProductHasServices = errors.New("catalog: 商品已有服务实例")
	// ErrProductAlreadyDeleted 表示商品已软删，不能重复删除。
	ErrProductAlreadyDeleted = errors.New("catalog: 商品已删除")
	// ErrProductNotDeleted 表示商品未删除，无需恢复。
	ErrProductNotDeleted = errors.New("catalog: 商品未删除")
)

// ProductWriteInput 是新建/修改商品的输入。
//
// 字段集**以库为准**（`catalog_products` 的真实列），不是 spec 里
// `ProductInput` 的字段集：后者描述的 `product_type_id` / `description` /
// `price_cents` / `billing_cycles` / `config_schema` / `supplier_id` 在库里
// 没有任何对应列，按它实现只会写出一堆永远为空的假字段。spec 需按本形状
// 重写（已登记进本批的 coordinatorTodo）。
//
// 可空字段一律用指针：`nil` 表示「不设置」（SQL NULL），与零值字符串/0 是
// 两回事——`remark=""` 与 `remark=NULL` 在运营界面上语义不同。
type ProductWriteInput struct {
	// Name 必填（旧库列允许空串，但空名会让发布包与审计无从指认商品）。
	Name string
	// ProductTypeCode 必填，且必须是已注册的产品类型 code。
	ProductTypeCode string
	// PricingCents 必填且至少一个周期：没有任何价格档位的商品无法售卖。
	PricingCents map[BillingCycle]int64

	// GroupID 必须是 catalog_third_product_groups.id；nil 表示未归类（写 NULL）。
	GroupID *uint64
	// ServiceTypeCode 是前后端能力分流用的服务类型代码（可空）。
	ServiceTypeCode *string
	// ConsoleTemplate 是控制台模板键。
	//
	// nil 的语义随操作不同：Create 用库默认 'compute'；Update **保留现值**。
	// 不能统一成「空串写空串」——旧实现也是这么区分的（PUT 未提交该字段时
	// 沿用商品当前模板），否则一次只改价格的保存会把控制台模板清空，
	// 而控制台模板为空会让 ConsoleActionPolicy fail-closed 成 console_unavailable。
	ConsoleTemplate *string
	// PurchaseTemplateKey 是购买页模板键；nil 表示跟随产品类型默认。
	PurchaseTemplateKey *string
	// CustomDisplayName 是自定义展示名；nil 表示按规格自动派生（派生逻辑不在本域）。
	CustomDisplayName *string
	Remark            *string
	// SetupFeeCents 是开户费（分）。nil 表示本次不改：Create 用 0，Update 保留现值。
	// 必须是指针：值类型在 PATCH 未传时会被解码成 0，把已有开户费静默清零（资损）。
	SetupFeeCents *int64
	// Stock 为 -1 表示不限。nil 的语义同 ConsoleTemplate：Create 用 -1，Update 保留现值。
	Stock *int32
	// Status 只接受 on_sale / off_sale：`sold_out` 是「上架 + 库存 0」的派生值，
	// 写进库会让 status 与 stock 互相矛盾，且无从判断哪边为准。
	// nil 的语义同 ConsoleTemplate：Create 用 on_sale，Update 保留现值。
	Status *ProductStatus
	// SortOrder 是排序权重。nil 表示本次不改：Create 用 0，Update 保留现值。
	SortOrder *int32
	// AutoSetup 表示下单后是否自动开通。nil 语义同上：Create 用 false，Update 保留现值。
	AutoSetup *bool
	// ConfigOptions / PurchaseRequires 是可变结构 JSON，本域不解析其内部形状
	// （形状归购买页与开通流程所有），只保证是合法 JSON。
	ConfigOptions    json.RawMessage
	PurchaseRequires json.RawMessage
}

// ProductWriter 是商品写路径的持久化契约。
//
// 每个方法都是**一个事务**：例如 Update 必须在同一事务里完成
// 「行锁读 → 改主表 → 追加 release → 旧版本标 superseded → 切 active_release_id」。
// 域内不持有事务句柄（`database/sql` 不得进领域层），事务由适配器负责。
//
// 语义要求（写进接口而不是留给调用方记住）：
//   - 商品不存在返回 `ErrProductNotFound`；
//   - 分组/类型不存在返回 `ErrProductGroupNotFound` / `ErrProductTypeNotFound`；
//   - Delete 遇到已有服务实例返回 `ErrProductHasServices`；
//   - Delete/Restore 的状态冲突返回 `ErrProductAlreadyDeleted` / `ErrProductNotDeleted`；
//   - 其余失败原样返回 error（带内部原因），由 HTTP 层归一成 500。
type ProductWriter interface {
	// Create 插入商品并回读完整行。**不生成发布包**：新建商品还没有任何可发布
	// 内容，首次保存（Update）才产生第一版（与旧实现一致）。
	Create(ctx context.Context, in ProductWriteInput) (*Product, error)
	// Update 修改商品并追加一个发布包版本，返回更新后的商品。
	Update(ctx context.Context, id uint64, in ProductWriteInput) (*Product, error)
	// Delete 软删商品（只写 deleted_at）。
	Delete(ctx context.Context, id uint64) error
	// Restore 恢复软删商品。
	Restore(ctx context.Context, id uint64) (*Product, error)
}

// ProductWriteService 是商品写路径用例层。
type ProductWriteService struct {
	repo ProductWriter
}

// NewProductWriteService 构造服务；repo 为 nil 直接拒绝（fail-closed）。
func NewProductWriteService(repo ProductWriter) (*ProductWriteService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ProductWriter 不能为 nil（服务装配缺失）")
	}
	return &ProductWriteService{repo: repo}, nil
}

// Create 新建商品。
func (s *ProductWriteService) Create(ctx context.Context, in ProductWriteInput) (*Product, error) {
	normalized, err := normalizeProductWriteInput(in)
	if err != nil {
		return nil, err
	}
	p, err := s.repo.Create(ctx, normalized)
	if err != nil {
		return nil, classifyProductWriteError(err)
	}
	if p == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: 新建商品后未返回商品行（适配器实现缺陷）")
	}
	return p, nil
}

// Update 修改商品（并在同一事务里追加发布包）。
func (s *ProductWriteService) Update(ctx context.Context, id uint64, in ProductWriteInput) (*Product, error) {
	if err := validateProductID(id); err != nil {
		return nil, err
	}
	normalized, err := normalizeProductWriteInput(in)
	if err != nil {
		return nil, err
	}
	p, err := s.repo.Update(ctx, id, normalized)
	if err != nil {
		return nil, classifyProductWriteError(err)
	}
	if p == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: 修改商品后未返回商品行（适配器实现缺陷）")
	}
	return p, nil
}

// Delete 软删商品。
//
// 有服务实例的商品不许删：删掉后老用户在控制台点开自己的服务会看到一个
// 不存在的商品，续费/升级入口也全部失效。旧实现同样拒绝（409/422）。
func (s *ProductWriteService) Delete(ctx context.Context, id uint64) error {
	if err := validateProductID(id); err != nil {
		return err
	}
	if err := s.repo.Delete(ctx, id); err != nil {
		return classifyProductWriteError(err)
	}
	return nil
}

// Restore 恢复软删商品。
func (s *ProductWriteService) Restore(ctx context.Context, id uint64) (*Product, error) {
	if err := validateProductID(id); err != nil {
		return nil, err
	}
	p, err := s.repo.Restore(ctx, id)
	if err != nil {
		return nil, classifyProductWriteError(err)
	}
	if p == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: 恢复商品后未返回商品行（适配器实现缺陷）")
	}
	return p, nil
}

// normalizeProductWriteInput 归一化并校验写输入。
//
// 归一化只做两件**无损**的事：去掉首尾空白、把空串可空字段折叠成 nil
// （`purchase_template_key: ""` 与不传同义，都表示「跟随类型默认」）。
// 其余一律不猜：价格缺失就是缺失，不用 0 兜底（0 分是合法的免费档位）。
func normalizeProductWriteInput(in ProductWriteInput) (ProductWriteInput, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.ProductTypeCode = strings.TrimSpace(in.ProductTypeCode)
	in.ConsoleTemplate = normalizeOptionalText(in.ConsoleTemplate)
	in.ServiceTypeCode = normalizeOptionalText(in.ServiceTypeCode)
	in.PurchaseTemplateKey = normalizeOptionalText(in.PurchaseTemplateKey)
	in.CustomDisplayName = normalizeOptionalText(in.CustomDisplayName)
	in.Remark = normalizeOptionalText(in.Remark)

	if in.PricingCents == nil {
		return in, errs.New(errs.CodeCATPriceInvalid,
			"必须至少配置一个计费周期的价格（pricing_cents 不能为空）").
			WithFields(errs.FieldError{Field: "pricing_cents", Message: "至少配置一个周期"})
	}
	if len(in.PricingCents) == 0 {
		return in, errs.New(errs.CodeCATPriceInvalid,
			"必须至少配置一个计费周期的价格（pricing_cents 为空对象）").
			WithFields(errs.FieldError{Field: "pricing_cents", Message: "至少配置一个周期"})
	}
	if in.SortOrder != nil && *in.SortOrder < 0 {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"排序值不能为负：%d", *in.SortOrder).
			WithFields(errs.FieldError{Field: "sort_order", Message: "不能为负"})
	}
	if in.SetupFeeCents != nil && *in.SetupFeeCents < 0 {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"初装费不能为负：%d 分", *in.SetupFeeCents).
			WithFields(errs.FieldError{Field: "setup_fee_cents", Message: "不能为负"})
	}
	if in.Status != nil && *in.Status == ProductSoldOut {
		return in, errs.New(errs.CodePLTValidationFailed,
			"sold_out 是「上架且库存为 0」的派生状态，不能直接写入；请设置 status=on_sale 与 stock=0").
			WithFields(errs.FieldError{Field: "status", Message: "不能直接写 sold_out"})
	}

	// 复用读路径同一套字段不变量（ID 尚未生成，故走 validateFields）。
	// 指针字段需要在这里给出「Create 语义下的默认值」才能被校验：
	//   - console_template nil → 空串（== 列默认 'compute'，长度合法）；
	//   - stock nil → -1（不限）；
	//   - status nil → on_sale。
	// Update 语义下「保留现值」的判定发生在适配器（它先持行锁读出当前行），
	// 因此这里的校验对两种操作都是「最终值一定合法」的必要条件，不是充分条件——
	// 适配器读到的现值同样已经过库约束。
	probe := Product{
		Name:                in.Name,
		GroupID:             in.GroupID,
		ServiceTypeCode:     in.ServiceTypeCode,
		ProductTypeCode:     in.ProductTypeCode,
		ConsoleTemplate:     derefOr(in.ConsoleTemplate, ""),
		PurchaseTemplateKey: in.PurchaseTemplateKey,
		CustomDisplayName:   in.CustomDisplayName,
		Remark:              in.Remark,
		PricingCents:        in.PricingCents,
		SetupFeeCents:       derefOr(in.SetupFeeCents, 0),
		Stock:               derefOr(in.Stock, -1),
		Status:              ProductStatus(derefOr(in.Status, ProductOnSale)),
		SortOrder:           derefOr(in.SortOrder, 0),
		AutoSetup:           derefOr(in.AutoSetup, false),
	}
	if err := probe.validateFields(); err != nil {
		return in, err
	}
	if in.ConfigOptions != nil && !json.Valid(in.ConfigOptions) {
		return in, errs.New(errs.CodePLTValidationFailed, "config_options 不是合法 JSON").
			WithFields(errs.FieldError{Field: "config_options", Message: "必须是合法 JSON"})
	}
	if in.PurchaseRequires != nil && !json.Valid(in.PurchaseRequires) {
		return in, errs.New(errs.CodePLTValidationFailed, "purchase_requires 不是合法 JSON").
			WithFields(errs.FieldError{Field: "purchase_requires", Message: "必须是合法 JSON"})
	}
	return in, nil
}

// derefOr 解引用可空指针，nil 时返回默认值。
func derefOr[T any](v *T, fallback T) T {
	if v == nil {
		return fallback
	}
	return *v
}

// ComputeReleaseChecksum 计算发布包 manifest 的内容校验和。
//
// 口径与旧实现 `hash('sha256', json_encode($manifest, JSON_UNESCAPED_UNICODE))`
// 一致：对 manifest 的**字节序列**求 sha256。适配器必须传入「将原样落库的
// 那串字节」，不能先解码再重编码——重编码会改变键序与数字格式，
// 校验和随之失效，而失效的 checksum 会让「审批时校验过的内容」与
// 「实际落库的内容」无法比对。
func ComputeReleaseChecksum(manifest []byte) string {
	return sha256Hex(manifest)
}

// classifyProductWriteError 把哨兵错误翻译成对外业务码。
//
// 未识别的错误原样返回：`errs.From` 会把它归一成 PLT_INTERNAL（500），
// 内部原因只进日志、不外泄。
//
// # 关于 409
//
// 「已有服务实例」「已删除 / 未删除」在语义上是 409 Conflict，但
// `platform/errs` 的错误码表**没有**对应的 CAT 码，而本批的文件边界不允许
// 改 `internal/platform/errs`。这里退回 422（带精确 detail），并把
// 「新增 CAT_PRODUCT_IN_USE(409) / CAT_PRODUCT_STATE_INVALID(409)」登记进
// coordinatorTodo。**不要**借用 CAT_PRODUCT_OFF_SALE：那个码的含义是
// 「商品已下架，不可购买」，拿它表示删除冲突会让客户端把状态判断错。
func classifyProductWriteError(err error) error {
	switch {
	case errors.Is(err, ErrProductNotFound):
		return errs.New(errs.CodeCATProductNotFound, "商品不存在或已删除")
	case errors.Is(err, ErrProductHasServices):
		return errs.New(errs.CodePLTValidationFailed,
			"该商品已有服务实例，无法直接删除；请先下线（status=off_sale）而不是删除")
	case errors.Is(err, ErrProductAlreadyDeleted):
		return errs.New(errs.CodePLTValidationFailed, "商品已删除，不能重复删除")
	case errors.Is(err, ErrProductNotDeleted):
		return errs.New(errs.CodePLTValidationFailed, "商品未删除，无需恢复")
	case errors.Is(err, ErrProductGroupNotFound):
		return errs.New(errs.CodePLTValidationFailed,
			"group_id 对应的三级商品分组不存在（商品只能挂在三级分组下）").
			WithFields(errs.FieldError{Field: "group_id", Message: "三级分组不存在"})
	case errors.Is(err, ErrProductTypeNotFound):
		return errs.New(errs.CodePLTValidationFailed,
			"product_type 未注册（必须是 catalog_product_types 中已存在的 code）").
			WithFields(errs.FieldError{Field: "product_type", Message: "产品类型未注册"})
	default:
		// 未识别的错误一律归一成内部错误（500）而不是某个 4xx：
		// 连接断开 / 死锁 / 磁盘满这些故障若被翻成 422，客户端会以为是
		// 自己参数错而无脑重试，同时监控也看不到 5xx。
		//
		// 显式构造成 errs.Error（而不是裸 fmt.Errorf）是为了让调用方与
		// 测试能直接看到 PLT_INTERNAL，不必依赖 errs.From 的兜底。
		return errs.Newf(errs.CodePLTInternal, "商品写路径失败（内部错误，已记录原因）").
			WithCause(err)
	}
}
