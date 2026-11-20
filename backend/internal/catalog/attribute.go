package catalog

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// AttributeType 是品类属性字段的取值类型。
//
// 取值刻意保持小闭集（text/number/select/bool）：每多一种类型，购买页、
// 后台表单、上游映射就要各实现一次，漏掉一处就会出现「前端能填、后端不认」。
// 需要结构化数据时应新增专用类型或专用校验器，不能拿 text 塞 JSON——
// 那等于放弃校验。
//
// 与旧库 `catalog_attribute_schemas.schema_json` 的 data_type 对应关系：
// integer → number（本项目 number 只收整数，见 normalizeNumber）、
// enum → select、string → text、boolean → bool。
type AttributeType string

const (
	// AttributeTypeText 自由文本
	AttributeTypeText AttributeType = "text"
	// AttributeTypeNumber 整数（**不接受小数**，见 normalizeNumber 的理由）
	AttributeTypeNumber AttributeType = "number"
	// AttributeTypeSelect 枚举，值必须命中 Options
	AttributeTypeSelect AttributeType = "select"
	// AttributeTypeBool 布尔，字面量只接受 "true"/"false"
	AttributeTypeBool AttributeType = "bool"
)

// Valid 报告类型是否是合法取值。
//
// 非法类型必须在 Schema 落库前就拒绝：若把拼错的类型放进 schema_json，
// 之后该类型的每一次下单校验都会失败，且错误会指向用户而不是配置。
func (t AttributeType) Valid() bool {
	switch t {
	case AttributeTypeText, AttributeTypeNumber, AttributeTypeSelect, AttributeTypeBool:
		return true
	default:
		return false
	}
}

// AttributeSchema 是品类属性 Schema 中的一个字段定义。
//
// 它对应 `catalog_attribute_schemas.schema_json` 数组里的一项，是**声明式**
// 校验的唯一真源：服务端只按此处声明检查必填/类型/选项，不执行任何脚本
// （旧系统注释同样强调这一点）。
//
// Default 与 Options 的语义：
//   - Default 为 nil 表示「未配置默认值」；非 nil 时必须是该类型的合法字面量
//     （number 为整数、bool 为 "true"/"false"、select 必须命中 Options）。
//     配置了非法默认值属于配置错误，必须在写 Schema 时就失败，否则用户
//     不填该字段时会被默认值悄悄带坏。
//   - Options 仅 select 使用且必须非空、不重复。其余类型带 Options 视为配置
//     错误——多余配置会让运营误以为该字段可枚举，实际却按自由输入校验。
//
// 注意：Default **不会**在 ValidateAttributes 中自动填充。校验函数只报错、
// 不返回值，若在这里静默放过缺失项，调用方很可能忘掉合并默认值，
// 于是「看起来校验通过」的属性最终落库为空。
type AttributeSchema struct {
	// Key 是字段名（稳定标识，购买请求与上游映射都用它）
	Key string
	// Type 是取值类型
	Type AttributeType
	// Required 表示用户必须显式提供该字段（默认值不能替代）
	Required bool
	// Default 是未配置默认值时的 nil
	Default *string
	// Options 是 select 的允许取值
	Options []string
}

// Validate 校验 Schema 定义自身是否自洽。
//
// 管理端写入 `catalog_attribute_schemas` 前必须调用：一份坏 Schema 会让
// 该产品类型此后所有下单都失败，错误却记在用户头上，极难定位。
func (s AttributeSchema) Validate() error {
	if err := validateAttributeKey(s.Key); err != nil {
		return err
	}
	if !s.Type.Valid() {
		return attributeError(s.Key, "类型 %q 非法（只允许 text/number/select/bool）", string(s.Type))
	}
	if s.Type == AttributeTypeSelect {
		if len(s.Options) == 0 {
			return attributeError(s.Key, "select 类型必须声明至少一个允许选项")
		}
		seen := make(map[string]struct{}, len(s.Options))
		for _, opt := range s.Options {
			if strings.TrimSpace(opt) == "" {
				return attributeError(s.Key, "选项列表含空值，用户无法与「未选择」区分")
			}
			if _, dup := seen[opt]; dup {
				return attributeError(s.Key, "选项 %q 重复声明", opt)
			}
			seen[opt] = struct{}{}
		}
	} else if len(s.Options) != 0 {
		return attributeError(s.Key, "只有 select 类型允许声明选项列表，当前类型为 %q", string(s.Type))
	}
	if s.Default != nil {
		if err := validateAttributeValue(s, AttributeValue{Key: s.Key, Value: *s.Default}); err != nil {
			return err
		}
	}
	return nil
}

// AttributeSchemaSet 是一份**已通过自洽校验**的属性 Schema。
//
// 引入这个类型而不是让调用方反复传裸切片，是为了把「Schema 校验」与
// 「值校验」的先后顺序固化成类型约束：只有经 NewAttributeSchemaSet 构造的
// 集合才能用于校验用户输入，从而不可能出现「拿一份没校验过的 Schema
// 去校验用户值」——那会把配置错误报成用户错误。
//
// 内部按字段名建索引，避免每次校验都线性扫描 Schema（下单是热路径）。
type AttributeSchemaSet struct {
	fields []AttributeSchema
	byKey  map[string]AttributeSchema
}

// NewAttributeSchemaSet 校验并冻结一份 Schema。
//
// fail-closed：入参为 nil（对应 JSON `null` 或「根本没配置」）一律拒绝。
// 与空切片 `[]` 区分开：`[]` 的语义是「该产品类型确实没有可配置属性」，
// 而 nil 在本项目只可能来自「读取失败 / 上游传了 null」，静默当成
// 「没有属性」会让本该必填的配置全部漏检。
func NewAttributeSchemaSet(schema []AttributeSchema) (*AttributeSchemaSet, error) {
	if schema == nil {
		return nil, errs.New(errs.CodeCATAttributeInvalid,
			"属性 Schema 缺失（nil），无法校验商品配置；请确认 catalog_attribute_schemas.schema_json 可正常解析")
	}
	set := &AttributeSchemaSet{
		fields: make([]AttributeSchema, 0, len(schema)),
		byKey:  make(map[string]AttributeSchema, len(schema)),
	}
	for index, item := range schema {
		if err := item.Validate(); err != nil {
			return nil, withAttributeIndex(err, index)
		}
		if _, dup := set.byKey[item.Key]; dup {
			return nil, attributeError(item.Key, "在 Schema 中重复定义（第 %d 项）", index+1)
		}
		// 复制一份并冻结选项列表，避免调用方事后修改原切片里的 Options，
		// 让「已校验」的集合在校验用户值时悄悄改变判定标准。
		frozen := item
		frozen.Options = slices.Clone(item.Options)
		set.fields = append(set.fields, frozen)
		set.byKey[frozen.Key] = frozen
	}
	return set, nil
}

// Fields 返回 Schema 字段定义的可读副本（供购买页渲染表单）。
func (s *AttributeSchemaSet) Fields() []AttributeSchema {
	if s == nil {
		return nil
	}
	return slices.Clone(s.fields)
}

// Validate 按 Schema 校验用户提交的属性值。
//
// nil 接收者与未经构造器的零值都直接拒绝：这类对象不可能持有合法 Schema，
// 放行等于跳过全部校验。
func (s *AttributeSchemaSet) Validate(values []AttributeValue) error {
	if s == nil || s.byKey == nil {
		return errs.New(errs.CodeCATAttributeInvalid,
			"属性 Schema 未初始化（必须用 NewAttributeSchemaSet 构造），拒绝校验")
	}

	provided := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, dup := provided[value.Key]; dup {
			return attributeError(value.Key, "被重复提交（每个字段只允许一个值）")
		}
		provided[value.Key] = struct{}{}

		field, ok := s.byKey[value.Key]
		if !ok {
			return attributeError(value.Key, "未在属性 Schema 中声明，可能是购买页与商品类型版本不匹配")
		}
		if err := validateAttributeValue(field, value); err != nil {
			return err
		}
	}

	for _, field := range s.fields {
		if _, ok := provided[field.Key]; !ok && field.Required {
			return attributeError(field.Key, "为必填项，但本次提交未提供")
		}
	}
	return nil
}

// AttributeValue 是用户为某个属性字段提交的值。
//
// 统一用字符串字面量承载，而不是 any/JSON number：HTTP 请求里的数字会被
// 解析成 float64（精度丢失且违反「禁 float」硬约束），bool 又无法表达
// select。用字面量 + 按 Schema 严格解析，可以保证「前端传什么、服务端认什么」
// 完全一致，且校验失败能精确指到字段。
//
// 合法字面量：
//   - text：任意字符串（必填字段不接受纯空白）
//   - number：十进制整数，如 "8"、"-1"；不接受 "1.5"、"1e3"、"0x10"
//   - select：必须与 Schema.Options 中的某一项完全相等（区分大小写）
//   - bool："true" 或 "false"（不接受 "1"/"0"/"yes"，避免两端各解释一套）
type AttributeValue struct {
	// Key 必须命中 Schema 中声明的字段名
	Key string
	// Value 是规范化后的字符串字面量
	Value string
}

// ValidateAttributes 按 Schema 校验用户提交的属性值。
//
// 纯函数：不读库、不改入参、不依赖时间或随机源，因此同一入参永远得到
// 同一结论，可安全用于下单前置校验与向上游开工前的二次校验。
//
// 校验规则（任一不满足即失败，错误指明字段与原因）：
//  1. Schema 自身自洽（字段名、类型、选项、默认值）——Schema 坏掉时不能
//     把责任推给用户，但也不能放行，只能 fail-closed；
//  2. 每个 Required 字段在 values 中都有对应项（默认值不替代显式提交）；
//  3. values 中不得出现 Schema 未声明的字段（未知字段多半是版本错配，
//     静默丢弃会让用户以为配置生效了）；
//  4. 同一字段不得重复提交（重复时取哪个值是未定义的）；
//  5. 每个值按字段类型严格匹配，select 还必须命中选项列表。
//
// 返回的错误码固定为 errs.CodeCATAttributeInvalid（HTTP 422），
// 并携带字段级 FieldError，供 problem+json 的 errors[] 直接渲染。
func ValidateAttributes(schema []AttributeSchema, values []AttributeValue) error {
	set, err := NewAttributeSchemaSet(schema)
	if err != nil {
		return err
	}
	return set.Validate(values)
}

// validateAttributeValue 按字段类型校验单个值。
//
// 拆成独立函数而不是塞进 Validate，是为了让 Schema.Default 的校验与
// 用户提交值的校验共用同一条规则，避免两处规则漂移。
func validateAttributeValue(field AttributeSchema, value AttributeValue) error {
	switch field.Type {
	case AttributeTypeText:
		// 必填的文本不接受纯空白：前端「只敲了空格」看起来填了，落库后
		// 却是空配置，上游开通会拿到一个无意义的空串。
		if field.Required && strings.TrimSpace(value.Value) == "" {
			return attributeError(field.Key, "为必填文本，但不能为空或纯空白")
		}
		return nil
	case AttributeTypeNumber:
		if _, err := normalizeNumber(value.Value); err != nil {
			return attributeError(field.Key, "必须是十进制整数（不接受小数、科学计数法或十六进制）：%v", err)
		}
		return nil
	case AttributeTypeSelect:
		if !slices.Contains(field.Options, value.Value) {
			return attributeError(field.Key, "取值 %q 不在允许的选项中（可选值：%s）",
				value.Value, strings.Join(field.Options, "/"))
		}
		return nil
	case AttributeTypeBool:
		// 严格二值：接受 "1"/"0"/"yes" 会让前后端对同一份数据出现两种解释，
		// 而布尔字段通常直接控制是否开通某能力，解释错就是资损。
		if value.Value != "true" && value.Value != "false" {
			return attributeError(field.Key, "必须为 \"true\" 或 \"false\"，实际为 %q", value.Value)
		}
		return nil
	default:
		// Schema 校验已经拦过非法类型；走到这里说明被绕过（如直接构造内存数据），
		// 仍要 fail-closed，并明确提示这是配置问题而非用户输入问题。
		return attributeError(field.Key, "类型 %q 非法，Schema 配置需要人工核查", string(field.Type))
	}
}

// normalizeNumber 把字面量解析为 int64，并返回解析失败原因。
//
// 只收整数：项目硬约束禁止 float，属性值虽然不参与金额计算，但一旦允许
// 小数，下游映射到上游 API 时就可能出现 float 中间值（例如带宽 1.5 倍系数）。
// 业务上确实需要小数的字段应声明为专用类型并由专职代码解析，
// 而不是让通用属性校验器引入 float。
func normalizeNumber(raw string) (int64, error) {
	if raw == "" {
		return 0, errors.New("值为空")
	}
	if strings.HasPrefix(raw, "+") {
		return 0, errors.New("不接受带正号的写法")
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		// 不把 strconv 的原始错误直接作为对外文案：其中含实现细节与英文，
		// 由调用方统一包装成字段级中文说明。
		return 0, errors.New("格式非法或超出 int64 范围")
	}
	// **负值一律拒绝**：属性里的数字字段表示规格（CPU 核数、内存 GB、带宽 Mbps），
	// 负数没有业务含义；而允许负数会让「-1 核」这种配置流到定价与开通环节。
	// 若将来出现需要负数的场景（如折扣系数），应新增专用字段而不是放宽这里。
	if n < 0 {
		return 0, errors.New("不接受负数")
	}
	return n, nil
}

// validateAttributeKey 校验字段名。
//
// 空白字段名永远无法被请求命中；首尾带空白的字段名在 JSON/表单里几乎
// 必然被某端 trim 掉，于是「声明了却永远缺失」。两者都必须在 Schema
// 落库前拒绝。
func validateAttributeKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return attributeError(key, "字段名不能为空或纯空白")
	}
	if key != strings.TrimSpace(key) {
		return attributeError(key, "字段名首尾不能带空白（会导致声明与提交永远对不上）")
	}
	// **字符集必须受限**：字段名会进入 JSON 键、前端表单 name、日志，
	// 若允许任意字符（空格、中文、连字符），会出现：
	//   - 前端 name 与后端 key 对不上（连字符在部分表单序列化里被改写）
	//   - 若将来被拼进 SQL 列名或模板变量，成为注入面
	// 只允许小写字母、数字、下划线，且不以数字开头。
	if len(key) > maxAttributeKeyLen {
		return attributeError(key, "字段名超过 %d 字符", maxAttributeKeyLen)
	}
	if key[0] >= '0' && key[0] <= '9' {
		return attributeError(key, "字段名不能以数字开头（会与数组索引混淆）")
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
		if !ok {
			return attributeError(key,
				"字段名只能含小写字母、数字、下划线（非法字符 %q 在第 %d 位）", string(c), i)
		}
	}
	return nil
}

// maxAttributeKeyLen 是字段名长度上限。
//
// 取 64：对齐数据库列名与本域模型里各 key 列的宽度，给前端留足可读性余量。
const maxAttributeKeyLen = 64

// attributeError 构造带字段级明细的属性校验错误。
//
// 统一走 CodeCATAttributeInvalid：这是「商品配置不合法」的唯一对外错误码，
// 状态码 422，客户端可据 errors[].field 精确高亮出错的输入项。
func attributeError(key, format string, args ...any) *errs.Error {
	message := fmt.Sprintf(format, args...)
	displayKey := key
	if displayKey == "" {
		displayKey = "(未命名字段)"
	}
	return errs.Newf(errs.CodeCATAttributeInvalid, "商品属性校验失败：字段 %q %s", displayKey, message).
		WithFields(errs.FieldError{Field: key, Message: message})
}

// withAttributeIndex 给 Schema 自身的错误补充序号，便于运营在后台定位。
//
// 复用原错误的字段级信息与原因，只改写 Detail 前缀；不重新拼一份，
// 避免同一错误出现两种不一致的文案。
func withAttributeIndex(err error, index int) error {
	business := errs.As(err)
	if business == nil {
		return err
	}
	detail := "商品属性 Schema 第 " + strconv.Itoa(index+1) + " 项配置非法"
	if business.Detail != "" {
		detail += "：" + business.Detail
	}
	wrapped := errs.New(business.Code, detail)
	wrapped.Fields = business.Fields
	return wrapped
}
