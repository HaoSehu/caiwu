package catalog

// 产品类型的新建写路径 —— `adminCreateProductType`。
//
// # 对应端点
//
//	POST /api/v1/admin/product_types → adminCreateProductType
//
// # 为什么本文件只有「新建」一条
//
// spec 的 `product_types` 目前只声明了 GET 列表与 POST 新建两个操作（没有
// PATCH / DELETE），旧实现虽有 update/destroy/reorder 三条，但契约没有对应路径，
// 本批不擅自补路径（补路径属于 spec 变更，见 coordinatorTodo）。因此这里是
// **恰好一条**写端点，没有 Update / Delete。
//
// # 为什么单独一个 Handler
//
// 与 `admin_extra.go` / `admin_write.go` / `admin_group_write.go` /
// `release_write_http.go` 同一先例：`http.go` 的 `Deps` 不扩字段，本批用独立的
// `AdminProductTypeHandler`，由装配层 `MountAdminProductType` 挂到同一棵 chi
// 路由树上。后续批次可并入 `Handler`，届时只搬方法、不改行为。
//
// # 契约与库的字段对照
//
// 契约 requestBody 声明 `code / name / description` 三个字段（required: code, name），
// 而 `catalog_product_types`（000011:62）的真实列是：
//
//	code VARCHAR(50) NOT NULL UNIQUE
//	label VARCHAR(50) NOT NULL      ← 契约的 name
//	icon VARCHAR(50) NOT NULL DEFAULT ''
//	purchase_template_key VARCHAR(64) NULL
//	console_template_key  VARCHAR(64) NULL
//	capabilities_json JSON NULL
//	billing_mode VARCHAR(16) NOT NULL DEFAULT 'recurring'
//	fulfillment_mode VARCHAR(16) NOT NULL DEFAULT 'provisioning'
//	plugin_driven TINYINT NOT NULL DEFAULT 0
//	sort_order SMALLINT UNSIGNED NOT NULL DEFAULT 0
//	is_enabled TINYINT NOT NULL DEFAULT 1
//
// 裁决（三条，均不猜）：
//
//  1. `name` ↔ `label`（同一概念两个名字，读路径 `productTypeResponse.Name`
//     已经这样映射，写路径必须对称，否则「新建后读回名字为空」）；
//  2. `description` **没有落点**（列不存在）。按未知字段语义处理：HTTP 层用
//     `httpx.DecodeJSON` 拒绝它 → 422 并指明 field=description。**不静默忽略**：
//     静默忽略会让调用方以为「描述已保存」，而列表里永远是 null（读路径的
//     `Description` 恒为 nil，见 admin_extra.go 的 productTypeResponse 注释）。
//     这是本批的显式取舍，登记进 coordinatorTodo（要么加列，要么从 spec 删字段）；
//  3. 其余列（icon / 模板键 / 能力 / 计费形态 / 交付形态 / 插件驱动 / 排序 /
//     启用）都是**附加可写字段**：spec 未声明但库里有，新建时不传就走列默认值。
//     接受它们与 `cpuModelCreateRequest` 处理附加字段的先例一致（纯增量，
//     按 spec 解析的客户端不受影响）。唯一例外是 `enabled`：它由 `is_enabled`
//     直接控制，不传时默认 1（与列默认一致）。
//
// # code 的字符集
//
// code 是**跨域逻辑外键**：`catalog_attribute_schemas.product_type_code`、
// `catalog_products.product_type`、`catalog_first_product_groups.product_type`
// 都以字符串引用它。因此 code 会出现在 URL、属性 Schema 查询参数与前端模板注册表里。
// 字符集沿用 `product_write.go` 校验商品 product_type 时的口径（小写字母、数字、
// 下划线），并在写入前 trim：不 trim 会让 `cloud_server` 与 `cloud_server ` 成为两个
// 类型，而后者在任何按 code 查询的地方都查不到（含 `ExistsProductTypeByCode`）。
//
// # 为什么 code 不在本域做「唯一性预查」
//
// 唯一性由 `uk_code` 保证。预查在并发下恒为 TOCTOU（两个请求同时 SELECT EXISTS
// 都得到 false，然后一个 INSERT 成功、另一个撞 1062），而把 1062 翻译成 409
// 只需要一处代码。因此不预查，只翻译驱动错误。

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 产品类型写路径的哨兵错误。
//
// 与 `group_write.go` / `cpu_model.go` 同一套做法：适配器只依赖本包的模型与
// 哨兵，不 import `platform/errs`；业务码翻译集中在 `classifyProductTypeWriteError`。
var (
	// ErrProductTypeCodeConflict 表示 code 撞了 `uk_code`（对外 409）。
	//
	// 这是**正常的业务冲突**，不是数据损坏：对运营的动作是「换个 code」。
	ErrProductTypeCodeConflict = errors.New("catalog: 产品类型 code 已存在")
)

// 列宽上限（迁移 000011_catalog.up.sql 的真实列宽，不是估算）。
//
// 契约 `code.maxLength` 是 64 / `name.maxLength` 是 64，而列是 VARCHAR(50)。
// 按**更严**的一侧（列宽）校验：放宽会在 SQL 层以 1406 变成 500，
// 而运营只看到「服务器错误」。
//
// code 的长度上限**复用** `attribute_schema.go` 的 `maxProductTypeCodeLen`（50）：
// 两处描述的是「产品类型 code」这一同一个概念（`types.code` 与
// `attribute_schemas.product_type_code`），当前同为 VARCHAR(50)。
// 各写一个字面量会在改列宽时漏改一处，而那会让「能建类型、建不了 Schema」
// 或反之成为只在边界长度出现的诡秘问题。
const (
	maxProductTypeLabelLen       = 50 // label VARCHAR(50)
	maxProductTypeIconLen        = 50 // icon VARCHAR(50)
	maxProductTypeTemplateKeyLen = 64 // purchase_template_key / console_template_key VARCHAR(64)
	maxProductTypeCapabilityLen  = 50 // capabilities_json 内单个能力键的应用层上限
)

// maxProductTypeCapabilities 是单个类型的最大能力条目数。
//
// 契约没有声明 capabilities。设上限的理由与 `marketingGroupProductsMax` 同类：
// 能力清单最终会被读进每一次 `ListProductTypes` 的响应与前端缓存，
// 一份 1000 条的清单会让类型列表本身变成大响应，而正常类型只有 1~3 条能力。
const maxProductTypeCapabilities = 16

// ProductTypeCreateInput 是新建产品类型的输入。
//
// 字段命名以**契约**为准（Code / Name），落库映射由适配器完成
// （Name → label）。附加字段（Icon 等）用零值表示「用列默认」。
type ProductTypeCreateInput struct {
	// Code 必填，唯一。落库前 trim 并校验字符集（见文件头）。
	Code string
	// Name 必填，即契约的展示名（落库到 label 列）。
	Name string
	// Icon 可选，前端图标键（落库空串等价于列默认 ''）。
	Icon string
	// PurchaseTemplateKey / ConsoleTemplateKey 可选；nil 表示 NULL
	// （「不可在线购买」/「无控制台」）。
	PurchaseTemplateKey *string
	ConsoleTemplateKey  *string
	// Capabilities 可选；nil 与空切片都落 NULL（列默认）。
	Capabilities []string
	// BillingMode 可选；零值表示用列默认 recurring。
	BillingMode BillingMode
	// FulfillmentMode 可选；零值表示用列默认 provisioning。
	FulfillmentMode FulfillmentMode
	// PluginDriven 可选；false 与列默认 0 一致。
	PluginDriven bool
	// SortOrder 可选；零值即列默认 0。
	SortOrder uint16
	// Enabled 为 nil 表示用列默认（启用）。
	Enabled *bool
}

// ProductTypeWriter 是产品类型新建的持久化契约。
//
// 语义要求（写进接口而不是留给调用方记住）：
//   - `CreateProductType` 插入并回读完整行；
//   - code 撞 `uk_code` 返回 `ErrProductTypeCodeConflict`（不得透出 1062 原文）；
//   - 其余失败原样返回 error（带内部原因），由 HTTP 层归一成 500。
//
// 方法是**一个事务**（事务边界由适配器持有，域内不接触 database/sql）。
type ProductTypeWriter interface {
	CreateProductType(ctx context.Context, in ProductTypeCreateInput) (*ProductType, error)
}

// ProductTypeWriteService 是产品类型写路径的用例层。
type ProductTypeWriteService struct {
	repo ProductTypeWriter
}

// NewProductTypeWriteService 构造服务；repo 为 nil 直接拒绝（fail-closed）。
func NewProductTypeWriteService(repo ProductTypeWriter) (*ProductTypeWriteService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ProductTypeWriter 不能为 nil（服务装配缺失）")
	}
	return &ProductTypeWriteService{repo: repo}, nil
}

// Create 新建产品类型。
func (s *ProductTypeWriteService) Create(ctx context.Context, in ProductTypeCreateInput) (*ProductType, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ProductTypeWriteService 未初始化（必须用 NewProductTypeWriteService 构造）")
	}
	normalized, err := NormalizeProductTypeCreate(in)
	if err != nil {
		return nil, err
	}
	t, err := s.repo.CreateProductType(ctx, normalized)
	if err != nil {
		return nil, classifyProductTypeWriteError(err)
	}
	if t == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: 新建产品类型后未返回类型行（适配器实现缺陷）")
	}
	return t, nil
}

// NormalizeProductTypeCreate 归一化并校验新建输入。
//
// 导出是因为适配器在 1062 之后可能需要用同一份归一化结果判断冲突键
// （与 `NormalizeCpuModelCreate` 导出同一理由）。
func NormalizeProductTypeCreate(in ProductTypeCreateInput) (ProductTypeCreateInput, error) {
	code, err := normalizeProductTypeCode(in.Code)
	if err != nil {
		return in, err
	}
	in.Code = code

	label, err := normalizeProductTypeLabel(in.Name)
	if err != nil {
		return in, err
	}
	in.Name = label

	icon, err := normalizeProductTypeIcon(in.Icon)
	if err != nil {
		return in, err
	}
	in.Icon = icon

	purchase, err := normalizeProductTypeTemplateKey(in.PurchaseTemplateKey, "purchase_template_key")
	if err != nil {
		return in, err
	}
	in.PurchaseTemplateKey = purchase

	console, err := normalizeProductTypeTemplateKey(in.ConsoleTemplateKey, "console_template_key")
	if err != nil {
		return in, err
	}
	in.ConsoleTemplateKey = console

	caps, err := normalizeProductTypeCapabilities(in.Capabilities)
	if err != nil {
		return in, err
	}
	in.Capabilities = caps

	// 计费/交付形态：零值表示「用列默认」。非零值必须落在 CHECK 闭集内——
	// 非法值落库会撞 3819（CHECK 失败）被兜成 500，而它其实是参数错误。
	if in.BillingMode != "" && !in.BillingMode.Valid() {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"billing_mode 非法：%q（只允许 recurring / one_time / usage）", string(in.BillingMode)).
			WithFields(errs.FieldError{Field: "billing_mode", Message: "只允许 recurring / one_time / usage"})
	}
	if in.FulfillmentMode != "" && !in.FulfillmentMode.Valid() {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"fulfillment_mode 非法：%q（只允许 provisioning / entitlement_grant / manual）",
			string(in.FulfillmentMode)).
			WithFields(errs.FieldError{Field: "fulfillment_mode",
				Message: "只允许 provisioning / entitlement_grant / manual"})
	}
	return in, nil
}

// normalizeProductTypeCode 归一化并校验类型 code。
//
// 字符集与 `product_write.go` 校验商品 product_type 的口径一致（小写字母、
// 数字、下划线），理由见文件头：code 会进入 URL、属性 Schema 查询参数与
// 前端模板注册表，大写/空格/中文会让这些消费方各自决定「怎么转义」。
func normalizeProductTypeCode(raw string) (string, error) {
	code := strings.TrimSpace(raw)
	if code == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "code 不能为空").
			WithFields(errs.FieldError{Field: "code", Message: "不能为空"})
	}
	if len(code) > maxProductTypeCodeLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"code 超过 %d 字符（列宽 VARCHAR(%d)）", maxProductTypeCodeLen, maxProductTypeCodeLen).
			WithFields(errs.FieldError{Field: "code", Message: "过长"})
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
		if !ok {
			return "", errs.Newf(errs.CodePLTValidationFailed,
				"code 只能含小写字母、数字或下划线（非法字符 %q 在第 %d 位）", string(c), i).
				WithFields(errs.FieldError{Field: "code", Message: "只能含小写字母、数字或下划线"})
		}
	}
	// 首字符不能是数字：`attribute_schema` 的 code 与前端模板键都以字母开头
	// 的约定使用它，纯数字开头会与 ID 混淆。下划线开头同样拒绝。
	if c := code[0]; c < 'a' || c > 'z' {
		return "", errs.New(errs.CodePLTValidationFailed,
			"code 必须以小写字母开头").
			WithFields(errs.FieldError{Field: "code", Message: "必须以小写字母开头"})
	}
	return code, nil
}

// normalizeProductTypeLabel 归一化并校验展示名（落库到 label 列）。
func normalizeProductTypeLabel(raw string) (string, error) {
	label := strings.TrimSpace(raw)
	if label == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "name 不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	if utf8.RuneCountInString(label) > maxProductTypeLabelLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"name 超过 %d 个字符（列宽 VARCHAR(%d)）", maxProductTypeLabelLen, maxProductTypeLabelLen).
			WithFields(errs.FieldError{Field: "name", Message: "过长"})
	}
	return label, nil
}

// normalizeProductTypeIcon 归一化图标键（可空，空串等价于列默认空串）。
func normalizeProductTypeIcon(raw string) (string, error) {
	icon := strings.TrimSpace(raw)
	if utf8.RuneCountInString(icon) > maxProductTypeIconLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"icon 超过 %d 个字符（列宽 VARCHAR(%d)）", maxProductTypeIconLen, maxProductTypeIconLen).
			WithFields(errs.FieldError{Field: "icon", Message: "过长"})
	}
	return icon, nil
}

// normalizeProductTypeTemplateKey 归一化模板键（可空）。
//
// 空串折叠成 nil：`purchase_template_key: ""` 与「不传」语义相同（都表示 NULL =
// 不可在线购买 / 无控制台），不折叠会让库里有两种「没有模板」的表示。
// 字符集沿用 `validateTemplateKey` 的口径（小写字母数字下划线连字符）：
// 模板键会被拿去 `catalog_experience_templates` 里比对，形状不一致会让
// 「明明存在却引用不到」。
func normalizeProductTypeTemplateKey(v *string, field string) (*string, error) {
	if v == nil {
		return nil, nil
	}
	key := strings.TrimSpace(*v)
	if key == "" {
		return nil, nil
	}
	if len(key) > maxProductTypeTemplateKeyLen {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"%s 超过 %d 字符（列宽 VARCHAR(%d)）", field, maxProductTypeTemplateKeyLen,
			maxProductTypeTemplateKeyLen).
			WithFields(errs.FieldError{Field: field, Message: "过长"})
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"%s 只能含小写字母、数字、下划线或连字符（非法字符 %q 在第 %d 位）",
				field, string(c), i).
				WithFields(errs.FieldError{Field: field, Message: "字符非法"})
		}
	}
	return &key, nil
}

// normalizeProductTypeCapabilities 去重并校验能力清单。
//
// 空切片折叠成 nil（落 NULL，与列默认一致）：`[]` 与 NULL 在库里都是「未声明」，
// 两种表示只会让读路径的判定多写一个分支。
func normalizeProductTypeCapabilities(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxProductTypeCapabilities {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"capabilities 最多 %d 条（当前 %d）", maxProductTypeCapabilities, len(raw)).
			WithFields(errs.FieldError{Field: "capabilities", Message: "条数超过上限"})
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		cap := strings.TrimSpace(item)
		if cap == "" {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"capabilities 含空字符串").
				WithFields(errs.FieldError{Field: "capabilities", Message: "含空字符串"})
		}
		if len(cap) > maxProductTypeCapabilityLen {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"capabilities 单项超过 %d 字符：%q", maxProductTypeCapabilityLen, cap).
				WithFields(errs.FieldError{Field: "capabilities", Message: "单项过长"})
		}
		for i := 0; i < len(cap); i++ {
			c := cap[i]
			ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
			if !ok {
				return nil, errs.Newf(errs.CodePLTValidationFailed,
					"capabilities 项 %q 只能含小写字母、数字或下划线", cap).
					WithFields(errs.FieldError{Field: "capabilities", Message: "字符非法"})
			}
		}
		if _, dup := seen[cap]; dup {
			continue
		}
		seen[cap] = struct{}{}
		out = append(out, cap)
	}
	return out, nil
}

// classifyProductTypeWriteError 把哨兵错误翻译成对外业务码。
//
// # 关于 409 复用 IDN_CONFLICT
//
// `platform/errs` 没有 `CAT_PRODUCT_TYPE_CODE_CONFLICT`。409 复用
// `CodeIDNConflict`（标题「当前状态不允许该操作」）与 `group_write.go` /
// `cpu_model.go` / `release_write.go` 同一裁决：新增专属码需改
// `platform/errs`（共享文件，不在本批边界内）。已登记进 coordinatorTodo。
func classifyProductTypeWriteError(err error) error {
	switch {
	case errors.Is(err, ErrProductTypeCodeConflict):
		return errs.New(errs.CodeIDNConflict,
			"该 code 已被其它产品类型占用；code 是唯一标识，请改用其它值")
	default:
		// 未识别的错误归一成内部错误（500）：连接断开 / 死锁 / 磁盘满不该被
		// 翻成 4xx，否则客户端会以为参数错而无脑重试，监控也看不到 5xx。
		return errs.Newf(errs.CodePLTInternal,
			"产品类型写路径失败（内部错误，已记录原因）").WithCause(err)
	}
}
