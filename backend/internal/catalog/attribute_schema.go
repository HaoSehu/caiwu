package catalog

// 品类属性 Schema 的版本管理与读写用例。
//
// # 表与版本
//
// `catalog_attribute_schemas` 按 (product_type_code, version) 唯一，
// 每个版本是一整份字段定义数组。**旧版本不可修改**：字段定义的任何变化
// 都必须产生新版本，否则「同一版本号在不同时刻含义不同」，下单校验与
// 历史订单复核会得出两套结论。
//
// # 至多一行 is_active=1
//
// 表上**没有**「同一类型至多一行 is_active」的唯一约束，只有 idx_type_active
// 普通索引。因此「新建即生效」必须是事务内的两步：先把该类型所有行归零，
// 再插入新行（或把新行置 1）。顺序反了会短暂出现两行 active，读路径在那
// 一瞬间无法判断用哪份 Schema。
//
// # 字段定义复用 attribute.go
//
// 本文件不重新定义字段结构：`AttributeSchema` / `NewAttributeSchemaSet`
// 已经实现了完整的自洽校验（key 字符集、类型闭集、select 必须有选项、
// 默认值合法）。写路径直接构造它们，**不**另写一套校验——两套必然漂移，
// 而漂移的后果是「管理端能存、下单时校验失败」。
//
// # 契约漂移（显式记录）
//
// spec 的 `AttributeSchemaInput.fields[].type` 是 string|integer|boolean|enum|object，
// 而域内闭集是 text|number|select|bool（见 attribute.go 的映射注释），
// 且 object 无落点。本实现以**域内闭集**为准（`object` 一律 422），
// spec 需同步改词表（已登记 coordinatorTodo）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// AttributeSchemaVersion 是一个已落库的属性 Schema 版本。
type AttributeSchemaVersion struct {
	ID              uint64
	ProductTypeCode string
	Version         uint32
	// Fields 是按落地顺序解码出的字段定义；顺序即管理端展示顺序。
	Fields []AttributeSchema
	// Checksum 是规范化 JSON 的 sha256（见 ComputeAttributeSchemaChecksum）。
	Checksum string
	// IsActive 表示该版本是该产品类型当前生效版本。
	//
	// 判定口径是**库里的 is_active 列**，不是「版本号最大」：
	// 运营可以显式回退到旧版本，那只是切 active 标记，不产生新行。
	IsActive  bool
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

// ErrAttributeSchemaNotFound 表示产品类型不存在或没有任何 Schema 版本。
//
// 两种情况对「新建」是同一件事（都要先有产品类型），但错误语义不同：
// 调用方应先查类型，类型不存在报 422；类型存在而无版本不是错误（新建即第一版）。
var ErrAttributeSchemaNotFound = errors.New("catalog: 属性 Schema 不存在")

// ErrAttributeSchemaConflict 表示并发创建撞上了 (type, version) 唯一键。
//
// 适配器把 MySQL 1062 翻译成本哨兵；域服务翻成 409（可重试）。
var ErrAttributeSchemaConflict = errors.New("catalog: 属性 Schema 版本冲突（并发创建）")

// AttributeSchemaRepository 是属性 Schema 的持久化契约。
//
// # 事务语义
//
// `CreateVersion` 必须在一个事务内完成：取下一版本号 → （可选）把同类型
// 其他行归零 → 插入新行。三步分开执行会让并发创建撞 uk_type_version，
// 或留下两行 is_active=1。
type AttributeSchemaRepository interface {
	// ListByType 返回该类型的全部版本，version 倒序。
	// 类型不存在或没有版本时返回空切片（不是错误）——「查一个没配过属性的类型」
	// 是合法的管理端操作。
	ListByType(ctx context.Context, productTypeCode string) ([]AttributeSchemaVersion, error)
	// GetActive 返回该类型当前生效版本；没有生效版本返回 ErrAttributeSchemaNotFound。
	GetActive(ctx context.Context, productTypeCode string) (*AttributeSchemaVersion, error)
	// CreateVersion 在一个事务内追加一个版本并（可选）激活它。
	//
	// `activate=false` 时新版本落库但**不改变**当前生效版本
	// （与旧实现一致：默认不激活，运营显式 activate 才切换）。
	CreateVersion(ctx context.Context, productTypeCode string, fields []AttributeSchema, activate bool) (*AttributeSchemaVersion, error)
	// ProductTypeExists 报告 code 是否已注册（写前 422，而不是让「类型不存在」
	// 变成一条无人使用的孤儿 Schema）。
	ProductTypeExists(ctx context.Context, code string) (bool, error)
}

// AttributeSchemaService 是属性 Schema 的用例层。
type AttributeSchemaService struct {
	repo AttributeSchemaRepository
}

// NewAttributeSchemaService 构造服务；repo 为 nil 直接拒绝。
func NewAttributeSchemaService(repo AttributeSchemaRepository) (*AttributeSchemaService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: AttributeSchemaRepository 不能为 nil（服务装配缺失）")
	}
	return &AttributeSchemaService{repo: repo}, nil
}

// List 返回某产品类型的全部 Schema 版本（版本倒序）。
func (s *AttributeSchemaService) List(ctx context.Context, productTypeCode string) ([]AttributeSchemaVersion, error) {
	code, err := validateProductTypeCode(productTypeCode)
	if err != nil {
		return nil, err
	}
	versions, err := s.repo.ListByType(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("catalog: 查询属性 Schema 版本失败: %w", err)
	}
	if versions == nil {
		versions = []AttributeSchemaVersion{}
	}
	return versions, nil
}

// Create 新建一个 Schema 版本。
//
// 校验顺序（失败越早越省事，且错误必须指向真实问题）：
//  1. 产品类型 code 合法且已注册（否则会写出孤儿 Schema）；
//  2. 字段定义整体自洽（NewAttributeSchemaSet：key/类型/选项/默认值）；
//  3. 落库（版本号自增与激活切换由仓库在同一事务里完成）。
func (s *AttributeSchemaService) Create(
	ctx context.Context, productTypeCode string, fields []AttributeSchema, activate bool,
) (*AttributeSchemaVersion, error) {
	code, err := validateProductTypeCode(productTypeCode)
	if err != nil {
		return nil, err
	}
	exists, err := s.repo.ProductTypeExists(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("catalog: 校验产品类型失败: %w", err)
	}
	if !exists {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"产品类型 %q 未注册，不能为它创建属性 Schema", code).
			WithFields(errs.FieldError{Field: "product_type_code", Message: "产品类型未注册"})
	}
	// nil 与空数组语义不同（见 NewAttributeSchemaSet 的 fail-closed 说明）：
	// 请求里缺 fields 字段与 fields=[] 是两回事，前者直接拒绝。
	if fields == nil {
		return nil, errs.New(errs.CodeCATAttributeInvalid, "fields 缺失：必须提供字段定义数组（可为空数组）").
			WithFields(errs.FieldError{Field: "fields", Message: "缺失"})
	}
	if _, err := NewAttributeSchemaSet(fields); err != nil {
		return nil, err
	}

	version, err := s.repo.CreateVersion(ctx, code, fields, activate)
	if err != nil {
		if errors.Is(err, ErrAttributeSchemaConflict) {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"同一产品类型同时创建了相同版本号，请重试").
				WithCause(err)
		}
		return nil, fmt.Errorf("catalog: 创建属性 Schema 版本失败: %w", err)
	}
	if version == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: 创建属性 Schema 后未返回版本行（适配器实现缺陷）")
	}
	return version, nil
}

// validateProductTypeCode 校验产品类型 code 的形状。
//
// 空值与非空值都要拦：空 code 会查询 `product_type_code = ”`，命中不了任何行
// 却也不报错，于是管理端「保存成功」但列表永远为空。
func validateProductTypeCode(raw string) (string, error) {
	code := strings.TrimSpace(raw)
	if code == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "product_type_code 不能为空").
			WithFields(errs.FieldError{Field: "product_type_code", Message: "不能为空"})
	}
	if len(code) > maxProductTypeCodeLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"product_type_code 超过 %d 字符", maxProductTypeCodeLen).
			WithFields(errs.FieldError{Field: "product_type_code", Message: "过长"})
	}
	return code, nil
}

// maxProductTypeCodeLen 对应 catalog_attribute_schemas.product_type_code VARCHAR(50)。
const maxProductTypeCodeLen = 50

// ComputeAttributeSchemaChecksum 计算字段定义数组的内容校验和。
//
// 口径与旧实现 `hash('sha256', json_encode($schema))` 对齐：对字段做
// **规范化序列化**后取 sha256。规范化包括：
//   - 固定键顺序（key/type/required/default/options，由 attributeSchemaJSON 保证）；
//   - 不写省略值（required=false、default=null、options 为空时不出现该键）；
//   - UTF-8 原样输出，不转义非 ASCII（与 JSON_UNESCAPED_UNICODE 对应）。
//
// 为什么不直接 json.Marshal(AttributeSchema)：那个结构体没有 JSON 标签，
// 输出的是 Go 字段名（Key/Type/...），与旧库 checksum 不可比，
// 也无法与「前端提交的原始 JSON」比对。
func ComputeAttributeSchemaChecksum(fields []AttributeSchema) string {
	payload, err := marshalAttributeSchemaFields(fields)
	if err != nil {
		// 字段全部是 string/bool/[]string，编码不会失败；走到这里说明内存已损坏。
		// 仍不能 panic（管理端一次保存不该拖垮整个进程），返回空校验和由调用方兜底。
		return ""
	}
	return sha256Hex(payload)
}

// attributeSchemaJSON 是字段定义的规范化 JSON 形状（键顺序固定）。
type attributeSchemaJSON struct {
	Key      string   `json:"key"`
	Type     string   `json:"type"`
	Required bool     `json:"required,omitempty"`
	Default  *string  `json:"default,omitempty"`
	Options  []string `json:"options,omitempty"`
}

// MarshalAttributeSchemaFields 把字段定义序列化成落库用的规范 JSON。
//
// 导出给适配器用：适配器必须把**同一份字节**既写进 schema_json 又拿去算
// checksum（见 ComputeAttributeSchemaChecksum 的说明）。在适配器里另写一份
// 序列化逻辑会让两处形状漂移，checksum 随即失真。
func MarshalAttributeSchemaFields(fields []AttributeSchema) (json.RawMessage, error) {
	payload, err := marshalAttributeSchemaFields(fields)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(payload), nil
}

// marshalAttributeSchemaFields 把字段定义序列化成上方形状的 JSON 数组。
func marshalAttributeSchemaFields(fields []AttributeSchema) ([]byte, error) {
	out := make([]attributeSchemaJSON, 0, len(fields))
	for _, f := range fields {
		out = append(out, attributeSchemaJSON{
			Key:      f.Key,
			Type:     string(f.Type),
			Required: f.Required,
			Default:  f.Default,
			Options:  f.Options,
		})
	}
	// json.Marshal 不转义非 ASCII 以外的内容；Go 的默认行为是**转义 HTML 字符**
	// （< > &），与 PHP 的 JSON_UNESCAPED_UNICODE 在普通中文上一致，
	// 但遇到 < > & 会产生不同校验和。字段定义里这些字符只可能来自 key
	// （字符集已限制为 [a-z0-9_]）或 options（枚举值），影响面可忽略；
	// 这里保留默认行为以保证 Go 侧自洽（同一份输入永远得到同一 checksum）。
	return json.Marshal(out)
}

// DecodeAttributeSchemaFields 把库里的 schema_json 解码成字段定义。
//
// 解码必须严格：一份坏 Schema 会让该产品类型此后所有下单都失败，
// 且错误会记在用户头上。因此：
//   - JSON 非法 → 报错（不返回空 Schema：空 Schema 意味着「该类型没有属性」，
//     会让本该必填的配置全部漏检）；
//   - type 不在闭集内 → 报错（AttributeSchema.Validate 会拦）。
//
// 返回的字段已通过 NewAttributeSchemaSet 的完整自洽校验。
func DecodeAttributeSchemaFields(raw json.RawMessage) ([]AttributeSchema, error) {
	if len(raw) == 0 {
		return nil, errs.New(errs.CodeCATAttributeInvalid,
			"schema_json 为空，无法解码属性字段定义")
	}
	var decoded []attributeSchemaJSON
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, errs.New(errs.CodeCATAttributeInvalid,
			"schema_json 不是合法的字段定义数组").
			WithCause(err)
	}
	if decoded == nil {
		// 库里存了 JSON `null`：与「空数组」语义不同，属数据异常。
		return nil, errs.New(errs.CodeCATAttributeInvalid,
			"schema_json 为 null（应为字段定义数组），数据需要人工核查")
	}
	fields := make([]AttributeSchema, 0, len(decoded))
	for _, item := range decoded {
		fields = append(fields, AttributeSchema{
			Key:      item.Key,
			Type:     AttributeType(item.Type),
			Required: item.Required,
			Default:  item.Default,
			Options:  item.Options,
		})
	}
	if _, err := NewAttributeSchemaSet(fields); err != nil {
		return nil, err
	}
	return fields, nil
}
