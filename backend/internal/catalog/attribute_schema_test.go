package catalog

// 属性 Schema 与体验模板的领域层单测。
//
// 覆盖重点：
//
//  1. **版本化不变量**：旧版本不可修改（服务层不提供 Update），创建前必须
//     校验产品类型已注册（否则写出孤儿 Schema）；
//  2. **checksum 可复现**：同一份字段定义永远算出同一个 sha256，
//     且规范化后 `required=false` / 空 options 不出现（与旧实现 json_encode 对齐）；
//  3. **nil 与空数组的语义差**：`fields=[]` 是「该类型没有属性」，
//     缺失 fields 是请求错误——混为一谈会让必填配置全部漏检；
//  4. **模板 kind 闭集与唯一键**：kind 非法 422；重复注册 422 且字段名指向
//     template_key；is_builtin 不可由请求指定。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 属性 Schema ──

// stubAttributeRepo 是 AttributeSchemaRepository 的内存替身。
type stubAttributeRepo struct {
	versions   []AttributeSchemaVersion
	active     *AttributeSchemaVersion
	listErr    error
	activeErr  error
	createErr  error
	typeExists bool
	typeErr    error

	listCalls    int
	createCalls  int
	lastFields   []AttributeSchema
	lastActivate bool
	lastCode     string
}

func (s *stubAttributeRepo) ListByType(_ context.Context, code string) ([]AttributeSchemaVersion, error) {
	s.listCalls++
	s.lastCode = code
	return s.versions, s.listErr
}

func (s *stubAttributeRepo) GetActive(_ context.Context, code string) (*AttributeSchemaVersion, error) {
	s.lastCode = code
	if s.activeErr != nil {
		return nil, s.activeErr
	}
	return s.active, nil
}

func (s *stubAttributeRepo) CreateVersion(
	_ context.Context, code string, fields []AttributeSchema, activate bool,
) (*AttributeSchemaVersion, error) {
	s.createCalls++
	s.lastCode = code
	s.lastFields = fields
	s.lastActivate = activate
	if s.createErr != nil {
		return nil, s.createErr
	}
	return &AttributeSchemaVersion{ID: 1, ProductTypeCode: code, Version: 1, Fields: fields, IsActive: activate}, nil
}

func (s *stubAttributeRepo) ProductTypeExists(_ context.Context, _ string) (bool, error) {
	if s.typeErr != nil {
		return false, s.typeErr
	}
	return s.typeExists, nil
}

// TestAttributeSchemaServiceListRejectsEmptyCode 空 code 不能打到仓储。
func TestAttributeSchemaServiceListRejectsEmptyCode(t *testing.T) {
	repo := &stubAttributeRepo{}
	svc, _ := NewAttributeSchemaService(repo)
	if _, err := svc.List(context.Background(), "   "); err == nil {
		t.Fatal("空 product_type_code 应被拒")
	}
	if repo.listCalls != 0 {
		t.Fatal("校验失败时不应调用仓储")
	}
}

// TestAttributeSchemaServiceListEmptyIsNotNil 空结果必须是 []（不是 null）。
func TestAttributeSchemaServiceListEmptyIsNotNil(t *testing.T) {
	repo := &stubAttributeRepo{versions: nil}
	svc, _ := NewAttributeSchemaService(repo)
	got, err := svc.List(context.Background(), "cloud_server")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got == nil {
		t.Fatal("空结果应为非 nil 切片（JSON 需输出 []）")
	}
}

// TestAttributeSchemaServiceCreateRequiresRegisteredType 未注册类型 → 422。
func TestAttributeSchemaServiceCreateRequiresRegisteredType(t *testing.T) {
	repo := &stubAttributeRepo{typeExists: false}
	svc, _ := NewAttributeSchemaService(repo)
	_, err := svc.Create(context.Background(), "nope", []AttributeSchema{
		{Key: "region", Type: AttributeTypeText},
	}, false)
	if err == nil {
		t.Fatal("未注册类型应被拒")
	}
	e := errs.As(err)
	if e == nil || len(e.Fields) == 0 || e.Fields[0].Field != "product_type_code" {
		t.Fatalf("应带 product_type_code 字段错误，实际 %+v", err)
	}
	if repo.createCalls != 0 {
		t.Fatal("类型校验失败时不应写库")
	}
}

// TestAttributeSchemaServiceCreateNilVersusEmptyFields nil 与空数组语义不同。
func TestAttributeSchemaServiceCreateNilVersusEmptyFields(t *testing.T) {
	repo := &stubAttributeRepo{typeExists: true}
	svc, _ := NewAttributeSchemaService(repo)

	// nil：缺失，拒绝
	if _, err := svc.Create(context.Background(), "cloud_server", nil, false); err == nil {
		t.Fatal("fields 缺失应被拒")
	}
	// 空数组：合法（该类型确实没有可配置属性）
	if _, err := svc.Create(context.Background(), "cloud_server", []AttributeSchema{}, false); err != nil {
		t.Fatalf("空数组应被接受: %v", err)
	}
}

// TestAttributeSchemaServiceCreateValidatesFields 坏字段定义在写库前被拒。
func TestAttributeSchemaServiceCreateValidatesFields(t *testing.T) {
	repo := &stubAttributeRepo{typeExists: true}
	svc, _ := NewAttributeSchemaService(repo)

	cases := [][]AttributeSchema{
		{{Key: "Bad-Key", Type: AttributeTypeText}},                                // key 字符集非法
		{{Key: "os", Type: AttributeTypeSelect}},                                   // select 缺 options
		{{Key: "n", Type: AttributeTypeNumber, Default: ptr("x")}},                 // 默认值非法
		{{Key: "a", Type: "object"}},                                               // 类型不在闭集
		{{Key: "a", Type: AttributeTypeText}, {Key: "a", Type: AttributeTypeText}}, // 重复 key
	}
	for i, fields := range cases {
		if _, err := svc.Create(context.Background(), "cloud_server", fields, false); err == nil {
			t.Errorf("第 %d 组坏字段应被拒: %+v", i, fields)
		}
	}
	if repo.createCalls != 0 {
		t.Fatal("字段校验失败时不应写库")
	}
}

// TestAttributeSchemaServiceCreatePassesActivate activate 原样透传给仓储。
func TestAttributeSchemaServiceCreatePassesActivate(t *testing.T) {
	repo := &stubAttributeRepo{typeExists: true}
	svc, _ := NewAttributeSchemaService(repo)
	if _, err := svc.Create(context.Background(), "cloud_server", []AttributeSchema{}, true); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !repo.lastActivate {
		t.Fatal("activate=true 未透传给仓储")
	}
}

// TestAttributeSchemaServiceCreateConflictIsNotInternal 唯一键冲突不得是 500。
func TestAttributeSchemaServiceCreateConflictIsNotInternal(t *testing.T) {
	repo := &stubAttributeRepo{typeExists: true, createErr: ErrAttributeSchemaConflict}
	svc, _ := NewAttributeSchemaService(repo)
	_, err := svc.Create(context.Background(), "cloud_server", []AttributeSchema{}, false)
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("冲突应翻译成可重试的 422，实际 %+v", err)
	}
}

// TestAttributeSchemaChecksumStable 同一份字段定义 checksum 必须可复现。
func TestAttributeSchemaChecksumStable(t *testing.T) {
	fields := []AttributeSchema{
		{Key: "region", Type: AttributeTypeText, Required: true},
		{Key: "os", Type: AttributeTypeSelect, Options: []string{"ubuntu", "debian"}},
	}
	a := ComputeAttributeSchemaChecksum(fields)
	b := ComputeAttributeSchemaChecksum(fields)
	if a == "" || a != b {
		t.Fatalf("checksum 不稳定: %q vs %q", a, b)
	}
	if len(a) != 64 {
		t.Fatalf("checksum 应为 64 位十六进制 sha256，实际 %q", a)
	}
}

// TestAttributeSchemaChecksumSensitiveToContent 内容变化必须改变 checksum。
func TestAttributeSchemaChecksumSensitiveToContent(t *testing.T) {
	base := []AttributeSchema{{Key: "region", Type: AttributeTypeText}}
	variants := [][]AttributeSchema{
		{{Key: "region", Type: AttributeTypeText, Required: true}},
		{{Key: "region", Type: AttributeTypeNumber}},
		{{Key: "zone", Type: AttributeTypeText}},
	}
	baseSum := ComputeAttributeSchemaChecksum(base)
	for i, v := range variants {
		if ComputeAttributeSchemaChecksum(v) == baseSum {
			t.Errorf("第 %d 个变体与基线 checksum 相同（校验和对内容不敏感）", i)
		}
	}
}

// TestMarshalAttributeSchemaFieldsShape 规范化 JSON 的键形状（与旧 json_encode 对齐）。
func TestMarshalAttributeSchemaFieldsShape(t *testing.T) {
	raw, err := MarshalAttributeSchemaFields([]AttributeSchema{
		{Key: "region", Type: AttributeTypeText},
		{Key: "os", Type: AttributeTypeSelect, Required: true, Options: []string{"a"}},
	})
	if err != nil {
		t.Fatalf("MarshalAttributeSchemaFields: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("输出不是 JSON 数组: %v（%s）", err, raw)
	}
	if len(decoded) != 2 {
		t.Fatalf("应有 2 项，实际 %d", len(decoded))
	}
	// required=false / options 为空时不得出现该键（omitempty）。
	if _, ok := decoded[0]["required"]; ok {
		t.Errorf("required=false 不应序列化: %s", raw)
	}
	if _, ok := decoded[0]["options"]; ok {
		t.Errorf("空 options 不应序列化: %s", raw)
	}
	if decoded[1]["required"] != true {
		t.Errorf("required=true 应序列化: %s", raw)
	}
}

// TestDecodeAttributeSchemaFieldsRejectsBadJSON 坏 JSON 必须报错（不返回空 Schema）。
func TestDecodeAttributeSchemaFieldsRejectsBadJSON(t *testing.T) {
	cases := []json.RawMessage{
		nil,
		json.RawMessage(`null`),
		json.RawMessage(`{`),
		json.RawMessage(`[{"key":"a","type":"unknown"}]`),
	}
	for i, raw := range cases {
		if _, err := DecodeAttributeSchemaFields(raw); err == nil {
			t.Errorf("第 %d 个坏 Schema 应报错: %s", i, raw)
		}
	}
}

// TestDecodeAttributeSchemaFieldsRoundTrip 写出去再读回来必须一致。
func TestDecodeAttributeSchemaFieldsRoundTrip(t *testing.T) {
	fields := []AttributeSchema{
		{Key: "region", Type: AttributeTypeText, Required: true},
		{Key: "cores", Type: AttributeTypeNumber, Default: ptr("4")},
		{Key: "os", Type: AttributeTypeSelect, Options: []string{"ubuntu"}},
		{Key: "ipv6", Type: AttributeTypeBool},
	}
	raw, err := MarshalAttributeSchemaFields(fields)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got, err := DecodeAttributeSchemaFields(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != len(fields) {
		t.Fatalf("字段数不一致: %d vs %d", len(got), len(fields))
	}
	for i := range fields {
		if got[i].Key != fields[i].Key || got[i].Type != fields[i].Type || got[i].Required != fields[i].Required {
			t.Errorf("第 %d 项不一致: %+v vs %+v", i, got[i], fields[i])
		}
	}
}

// TestAttributeSchemaServiceRequiresRepo fail-closed。
func TestAttributeSchemaServiceRequiresRepo(t *testing.T) {
	if _, err := NewAttributeSchemaService(nil); err == nil {
		t.Fatal("nil repo 应拒绝构造")
	}
}

// ── 体验模板 ──

// stubTemplateRepo 是 ExperienceTemplateRepository 的内存替身。
type stubTemplateRepo struct {
	items     []ExperienceTemplate
	inserted  *ExperienceTemplate
	insertErr error

	listCalls int
	lastKind  TemplateKind
	lastTpl   ExperienceTemplate
}

func (s *stubTemplateRepo) ListByKind(_ context.Context, kind TemplateKind) ([]ExperienceTemplate, error) {
	s.listCalls++
	s.lastKind = kind
	return s.items, nil
}

func (s *stubTemplateRepo) Insert(_ context.Context, tpl ExperienceTemplate) (*ExperienceTemplate, error) {
	s.lastTpl = tpl
	if s.insertErr != nil {
		return nil, s.insertErr
	}
	if s.inserted != nil {
		return s.inserted, nil
	}
	out := tpl
	out.ID = 1
	return &out, nil
}

// TestExperienceTemplateServiceListRejectsBadKind kind 闭集。
func TestExperienceTemplateServiceListRejectsBadKind(t *testing.T) {
	repo := &stubTemplateRepo{}
	svc, _ := NewExperienceTemplateService(repo)
	for _, kind := range []TemplateKind{"", "Console", "other"} {
		if _, err := svc.List(context.Background(), kind); err == nil {
			t.Errorf("kind %q 应被拒", string(kind))
		}
	}
	if repo.listCalls != 0 {
		t.Fatal("非法 kind 不应调用仓储")
	}
}

// TestExperienceTemplateServiceCreateValidation 创建时的字段校验。
func TestExperienceTemplateServiceCreateValidation(t *testing.T) {
	repo := &stubTemplateRepo{}
	svc, _ := NewExperienceTemplateService(repo)

	valid := CreateTemplateInput{
		Kind: TemplateKindConsole, TemplateKey: "compute", Name: "计算型", Version: 1,
	}
	if _, err := svc.Create(context.Background(), valid); err != nil {
		t.Fatalf("合法输入应通过: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*CreateTemplateInput)
		field  string
	}{
		{"kind 非法", func(in *CreateTemplateInput) { in.Kind = "other" }, "kind"},
		{"key 为空", func(in *CreateTemplateInput) { in.TemplateKey = "  " }, "template_key"},
		{"key 含大写", func(in *CreateTemplateInput) { in.TemplateKey = "Compute" }, "template_key"},
		{"key 超长", func(in *CreateTemplateInput) { in.TemplateKey = strings.Repeat("a", maxTemplateKeyLen+1) }, "template_key"},
		{"name 为空", func(in *CreateTemplateInput) { in.Name = "" }, "name"},
		{"name 超长", func(in *CreateTemplateInput) { in.Name = strings.Repeat("模", maxTemplateNameLen+1) }, "name"},
		{"version 为 0", func(in *CreateTemplateInput) { in.Version = 0 }, "version"},
		{"schema 不是对象", func(in *CreateTemplateInput) { in.Schema = json.RawMessage(`[]`) }, "schema"},
		{"白名单不是数组", func(in *CreateTemplateInput) { in.ComponentWhitelist = json.RawMessage(`{}`) }, "component_whitelist"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := valid
			tc.mutate(&in)
			_, err := svc.Create(context.Background(), in)
			if err == nil {
				t.Fatal("应被拒")
			}
			e := errs.As(err)
			if e == nil || len(e.Fields) == 0 || e.Fields[0].Field != tc.field {
				t.Fatalf("应带字段 %q，实际 %+v", tc.field, err)
			}
		})
	}
}

// TestExperienceTemplateServiceCreateNeverBuiltin 请求不能指定 is_builtin。
//
// 内置模板只能来自迁移种子：否则任何人都能凭空造一个「不可删除」的行。
func TestExperienceTemplateServiceCreateNeverBuiltin(t *testing.T) {
	repo := &stubTemplateRepo{}
	svc, _ := NewExperienceTemplateService(repo)
	_, err := svc.Create(context.Background(), CreateTemplateInput{
		Kind: TemplateKindConsole, TemplateKey: "compute", Name: "计算型", Version: 1,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if repo.lastTpl.IsBuiltin {
		t.Fatal("管理端注册的模板不得是 builtin")
	}
}

// TestExperienceTemplateServiceCreateConflict 重复注册 → 422 且字段指向 key。
func TestExperienceTemplateServiceCreateConflict(t *testing.T) {
	repo := &stubTemplateRepo{insertErr: ErrExperienceTemplateExists}
	svc, _ := NewExperienceTemplateService(repo)
	_, err := svc.Create(context.Background(), CreateTemplateInput{
		Kind: TemplateKindConsole, TemplateKey: "compute", Name: "计算型", Version: 1,
	})
	e := errs.As(err)
	if e == nil || len(e.Fields) == 0 || e.Fields[0].Field != "template_key" {
		t.Fatalf("冲突应带 template_key 字段错误，实际 %+v", err)
	}
}

// TestExperienceTemplateChecksumCoversBothParts schema 与白名单都要参与 checksum。
func TestExperienceTemplateChecksumCoversBothParts(t *testing.T) {
	schemaA := json.RawMessage(`{"screens":["main"]}`)
	schemaB := json.RawMessage(`{"screens":["other"]}`)
	whiteA := json.RawMessage(`["card"]`)

	base := computeTemplateChecksum(schemaA, whiteA)
	if computeTemplateChecksum(schemaB, whiteA) == base {
		t.Fatal("schema 变化未反映在 checksum 上")
	}
	if computeTemplateChecksum(schemaA, json.RawMessage(`["table"]`)) == base {
		t.Fatal("组件白名单变化未反映在 checksum 上")
	}
	if computeTemplateChecksum(schemaA, nil) == computeTemplateChecksum(schemaA, json.RawMessage(`[]`)) {
		t.Fatal("nil 与 [] 必须算出不同 checksum（语义不同）")
	}
}

// TestExperienceTemplateServiceRequiresRepo fail-closed。
func TestExperienceTemplateServiceRequiresRepo(t *testing.T) {
	if _, err := NewExperienceTemplateService(nil); err == nil {
		t.Fatal("nil repo 应拒绝构造")
	}
}

// ptr 返回字符串指针（测试用）。
func ptr(s string) *string { return &s }
