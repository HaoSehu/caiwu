package catalog

// 体验模板（购买页 / 控制台）的读写用例。
//
// # 为什么这条端点的「控制台模板」落到体验模板注册表
//
// spec 的 `ConsoleTemplate{id, code, product_type_code, allowed_actions[]}`
// 在库里**没有对应表**——本批侦察确认全库 28 个迁移（到 000042）中不存在
// `catalog_console_templates`，也没有任何列能承载 `allowed_actions` 的语义：
//
//   - 「模板 → 产品类型」的真实映射是**反向**的：catalog_product_types.
//     console_template_key（000011:68）与 catalog_products.console_template（:191）；
//   - allowed_actions 在旧库里按**客户分群**存在
//     serviceconsole_customer_menu_profiles.action_whitelist_json（000017:28），
//     而控制台动作从不落库：旧后端 ConsoleActionPolicy 按「模板 schema.screens +
//     服务状态 + 归属 + 白名单」**实时计算**每个动作是否可用。
//
// 两个方向里本批取「复用 catalog_experience_templates」（000011:438）：
// 它已有 kind='purchase'/'console' 的闭集、uk_kind_key 唯一键与
// `TemplateRegistry` 的既有语义，是**同一件事**的真源；新建一张表会与
// console_template_key 形成第二套真源，还要另写「产品类型只能引用已注册模板」
// 的校验（正是旧 TemplateRegistry::assertConsoleKey 在做的事）。
//
// # 因此本文件的状态
//
//   - 列表返回的是**体验模板的真实列集**（kind / template_key / name / version /
//     schema / component_whitelist / is_builtin / is_enabled），不是 spec 的
//     code/product_type_code/allowed_actions；
//   - 创建只接受真实列，`product_type_code` 与 `allowed_actions` 会被
//     DecodeJSON 当**未知字段拒绝**（这是刻意的：静默忽略会让调用方以为
//     「动作白名单已保存」）；
//   - allowed_actions 目前没有落点，登记在 coordinatorTodo（需要一次迁移或
//     约定写进 schema_json.actions）。本批**不**新增迁移（硬规则：禁手改
//     db/migrations/**）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// TemplateKind 是体验模板的类型闭集（对应 CHECK ck_template_kind）。
//
// 与旧 `App\Models\ExperienceTemplate::KIND_*` 一致：只有购买页与控制台两类。
// 新增 kind 必须同时扩迁移的 CHECK 约束，否则写入会 500。
type TemplateKind string

const (
	// TemplateKindPurchase 购买页模板
	TemplateKindPurchase TemplateKind = "purchase"
	// TemplateKindConsole 控制台模板
	TemplateKindConsole TemplateKind = "console"
)

// Valid 报告 kind 是否合法。
func (k TemplateKind) Valid() bool {
	switch k {
	case TemplateKindPurchase, TemplateKindConsole:
		return true
	default:
		return false
	}
}

// ExperienceTemplate 是体验模板注册表的一行。
//
// Schema 与 ComponentWhitelist 保持原始 JSON：形状归前端渲染器所有，
// 后端只做透传与「是否合法 JSON」判定，不解析内部结构（解析会把
// 「前端能用的新组件」变成需要同步改后端的长期负担）。
type ExperienceTemplate struct {
	ID          uint64
	Kind        TemplateKind
	TemplateKey string
	Name        string
	Version     uint32
	// Schema 是布局与槽位描述；nil 表示库里为 SQL NULL。
	Schema *json.RawMessage
	// ComponentWhitelist 是允许使用的注册组件键；nil 表示未声明。
	ComponentWhitelist *json.RawMessage
	Checksum           string
	// IsBuiltin 表示内置模板（不可删除）。管理端**不能**创建内置模板：
	// 内置模板只能来自迁移种子，否则任何人都能凭空造一个「不可删除」的行。
	IsBuiltin bool
	IsEnabled bool
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

// ErrExperienceTemplateExists 表示同 (kind, template_key) 已存在。
//
// 适配器把 MySQL 1062 翻译成本哨兵；域服务翻成 409 语义的业务错误
// （当前借 422，理由见 classifyProductWriteError 的注释）。
var ErrExperienceTemplateExists = errors.New("catalog: 体验模板已存在")

// ExperienceTemplateRepository 是体验模板的持久化契约。
type ExperienceTemplateRepository interface {
	// ListByKind 返回该 kind 的全部模板（含停用项），按 id 升序。
	ListByKind(ctx context.Context, kind TemplateKind) ([]ExperienceTemplate, error)
	// Insert 插入一行；相同 (kind, template_key) 已存在时返回
	// ErrExperienceTemplateExists。
	Insert(ctx context.Context, tpl ExperienceTemplate) (*ExperienceTemplate, error)
}

// ExperienceTemplateService 是体验模板用例层。
type ExperienceTemplateService struct {
	repo ExperienceTemplateRepository
}

// NewExperienceTemplateService 构造服务；repo 为 nil 直接拒绝。
func NewExperienceTemplateService(repo ExperienceTemplateRepository) (*ExperienceTemplateService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ExperienceTemplateRepository 不能为 nil（服务装配缺失）")
	}
	return &ExperienceTemplateService{repo: repo}, nil
}

// List 列出某 kind 的全部模板。
//
// kind 是**必填**参数：不传时调用方应自行决定默认值（本服务的 HTTP 层
// 对「管理端控制台模板」端点固定传 console）。这里不接受空 kind——
// 返回「全部 kind 混在一起」的列表会让前端无法区分购买页与控制台模板。
func (s *ExperienceTemplateService) List(ctx context.Context, kind TemplateKind) ([]ExperienceTemplate, error) {
	if !kind.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"kind 非法：%q（只允许 purchase / console）", string(kind)).
			WithFields(errs.FieldError{Field: "kind", Message: "只允许 purchase / console"})
	}
	items, err := s.repo.ListByKind(ctx, kind)
	if err != nil {
		return nil, fmt.Errorf("catalog: 查询体验模板失败: %w", err)
	}
	if items == nil {
		items = []ExperienceTemplate{}
	}
	return items, nil
}

// CreateTemplateInput 是注册模板的输入。
//
// **只有真实列的字段**：spec 的 product_type_code / allowed_actions 在
// catalog_experience_templates 上没有落点（见文件头），因此不在输入里。
// HTTP 层用 DecodeJSON 拒绝未知字段，调用方传了这两个字段会得到 422 而不是
// 「保存成功但什么都没生效」。
type CreateTemplateInput struct {
	Kind        TemplateKind
	TemplateKey string
	Name        string
	Version     uint32
	Schema      json.RawMessage
	// ComponentWhitelist 必须是 JSON 数组（前端按数组遍历注册组件键）。
	ComponentWhitelist json.RawMessage
	IsEnabled          bool
}

// Create 注册一个模板。
//
// is_builtin 恒为 false（由适配器的 INSERT 固定），不接受调用方指定。
func (s *ExperienceTemplateService) Create(ctx context.Context, in CreateTemplateInput) (*ExperienceTemplate, error) {
	if !in.Kind.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"kind 非法：%q（只允许 purchase / console）", string(in.Kind)).
			WithFields(errs.FieldError{Field: "kind", Message: "只允许 purchase / console"})
	}
	key := strings.TrimSpace(in.TemplateKey)
	if err := validateTemplateKey(key); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errs.New(errs.CodePLTValidationFailed, "模板 name 不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	if len(name) > maxTemplateNameLen {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"模板 name 超过 %d 字符（列宽 VARCHAR(%d)）", maxTemplateNameLen, maxTemplateNameLen).
			WithFields(errs.FieldError{Field: "name", Message: "过长"})
	}
	if in.Version == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "模板 version 必须 >= 1").
			WithFields(errs.FieldError{Field: "version", Message: "必须 >= 1"})
	}
	if err := validateOptionalJSONObject("schema", in.Schema); err != nil {
		return nil, err
	}
	if err := validateOptionalJSONArray("component_whitelist", in.ComponentWhitelist); err != nil {
		return nil, err
	}

	// checksum 覆盖 schema 与组件白名单两份内容的规范化拼接：任一份变化都必须
	// 反映在校验和上，否则「同一 checksum 但渲染结果不同」会让缓存命中错误的模板。
	checksum := computeTemplateChecksum(in.Schema, in.ComponentWhitelist)

	tpl, err := s.repo.Insert(ctx, ExperienceTemplate{
		Kind:               in.Kind,
		TemplateKey:        key,
		Name:               name,
		Version:            in.Version,
		Schema:             rawJSONPtr(in.Schema),
		ComponentWhitelist: rawJSONPtr(in.ComponentWhitelist),
		Checksum:           checksum,
		IsEnabled:          in.IsEnabled,
	})
	if err != nil {
		if errors.Is(err, ErrExperienceTemplateExists) {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"模板 %s/%s 已存在（kind + template_key 唯一），请改用新 key 或更新既有模板",
				string(in.Kind), key).
				WithFields(errs.FieldError{Field: "template_key", Message: "已存在"}).
				WithCause(err)
		}
		return nil, fmt.Errorf("catalog: 注册体验模板失败: %w", err)
	}
	if tpl == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: 注册模板后未返回模板行（适配器实现缺陷）")
	}
	return tpl, nil
}

// 列宽上限（对应 000011_catalog.up.sql 的 catalog_experience_templates）。
const (
	maxTemplateKeyLen  = 64 // template_key VARCHAR(64)
	maxTemplateNameLen = 64 // name VARCHAR(64)
)

// validateTemplateKey 校验模板键。
//
// 模板键会进入前端注册表、路由与数据库唯一键，必须先归一化再判等：
// 首尾空白若被保留，「compute」与「compute 」会成为两个不同的键，
// 而前端 trim 后二者看起来一样——排障时无从解释。
//
// 字符集限制与属性字段名同一理由（attribute.go 的 validateAttributeKey）：
// 键会被拼进前端组件注册表与 URL。这里放宽到允许连字符（旧模板键
// port_mapping 用下划线，但外部可能已有 port-mapping 写法），仍拒绝空白与中文。
func validateTemplateKey(key string) error {
	field := errs.FieldError{Field: "template_key", Message: ""}
	if key == "" {
		field.Message = "不能为空"
		return errs.New(errs.CodePLTValidationFailed, "template_key 不能为空或纯空白").WithFields(field)
	}
	if len(key) > maxTemplateKeyLen {
		field.Message = "过长"
		return errs.Newf(errs.CodePLTValidationFailed,
			"template_key 超过 %d 字符", maxTemplateKeyLen).WithFields(field)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			field.Message = "字符非法"
			return errs.Newf(errs.CodePLTValidationFailed,
				"template_key 只能含小写字母、数字、下划线或连字符（非法字符 %q 在第 %d 位）", string(c), i).
				WithFields(field)
		}
	}
	return nil
}

// validateOptionalJSONObject 校验可选 JSON 为合法对象；空值（nil/0 长度）放行。
func validateOptionalJSONObject(field string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	if !json.Valid(raw) {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不是合法 JSON", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是合法 JSON"})
	}
	trimmed := strings.TrimSpace(string(raw))
	// 只接受对象或 null：数组/标量会被前端按对象读取时静默拿到零值。
	if trimmed == "null" {
		return nil
	}
	if !strings.HasPrefix(trimmed, "{") {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 必须是 JSON 对象", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是 JSON 对象"})
	}
	return nil
}

// validateOptionalJSONArray 校验可选 JSON 为合法数组；空值放行。
func validateOptionalJSONArray(field string, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	if !json.Valid(raw) {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 不是合法 JSON", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是合法 JSON"})
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "null" {
		return nil
	}
	if !strings.HasPrefix(trimmed, "[") {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 必须是 JSON 数组", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是 JSON 数组"})
	}
	return nil
}

// rawJSONPtr 把可空 JSON 原文转成指针（空 → nil = SQL NULL）。
//
// **不把 `{}` / `[]` 折叠成 NULL**：空对象的语义是「声明了但没有内容」，
// 与「未声明」不同，前端据此决定显示空态还是「未配置」。
func rawJSONPtr(raw json.RawMessage) *json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	cp := make(json.RawMessage, len(raw))
	copy(cp, raw)
	return &cp
}

// computeTemplateChecksum 计算模板内容校验和。
//
// 覆盖 schema + 组件白名单：两者共同决定「模板渲染出什么」，
// 只对 schema 求和不满足「同一 checksum ⇒ 同一渲染结果」。
// nil 与 `{}` / `[]` 使用不同的占位串，避免把「未声明」与「声明为空」算成同一个值。
func computeTemplateChecksum(schema, components json.RawMessage) string {
	return sha256Hex([]byte(canonicalJSONPart(schema) + "|" + canonicalJSONPart(components)))
}

// canonicalJSONPart 把一份可选 JSON 归一成参与校验和的字符串。
func canonicalJSONPart(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "null"
	}
	// 不重排键序：调用方提交的 JSON 就是快照原文，重排会让同一份内容
	// 在不同提交顺序下产生不同校验和，缓存与审计比对都会失效。
	return string(raw)
}

// sha256Hex 计算内容的 sha256 十六进制串（与旧实现 hash('sha256', ...) 同口径）。
func sha256Hex(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}
