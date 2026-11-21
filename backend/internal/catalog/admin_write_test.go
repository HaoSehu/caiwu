package catalog

// 商品写路径 + 属性 Schema + 体验模板的 HTTP 层单测（覆盖 admin_write.go）。
//
// 覆盖重点：
//
//  1. **鉴权**：缺 claims → 401、client 令牌 → 403（8 条端点逐一验证——
//     漏一个就是运营数据的未授权写入口）；
//  2. **请求体字段契约**：未知字段(`product_type_id` / `allowed_actions` 等
//     spec 假字段)必须 422，而不是「保存成功但什么都没生效」；
//  3. **金额是整数分**：传 99.5 必须 422（不能静默截断）；
//  4. **Path ID 与状态码**：DELETE 返回 204、POST 返回 201 + Location；
//  5. **status=sold_out 被拒**且错误指向 status 字段。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ──

// writeFetch 组装一个只挂 MountAdminWrite（以及可选 claims）的 router。
type writeFetch struct {
	router *chi.Mux
	h      *AdminWriteHandler
}

// newWriteFetch 构造测试用 router。
//
// claims 为 nil 表示「无认证信息」（claimsFrom 返回 false）；
// 传 claims 时模拟已通过中间件注入。
func newWriteFetch(t *testing.T, claims *authz.Claims, deps AdminWriteDeps) *writeFetch {
	t.Helper()
	if deps.ClaimsFrom == nil {
		c := claims
		deps.ClaimsFrom = func(context.Context) (*authz.Claims, bool) {
			if c == nil {
				return nil, false
			}
			return c, true
		}
	}
	h, err := NewAdminWriteHandler(deps)
	if err != nil {
		t.Fatalf("NewAdminWriteHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdminWrite(r)
	return &writeFetch{router: r, h: h}
}

// do 发起一次请求。
func (f *writeFetch) do(method, target, body string) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

// newWriteDeps 构造一套全内存替身的依赖。
func newWriteDeps() AdminWriteDeps {
	return AdminWriteDeps{
		Products:   mustProductWriteService(&stubProductWriter{created: &Product{ID: 9}, updated: &Product{ID: 9}, restore: &Product{ID: 9}}),
		Schemas:    mustAttributeSchemaService(&stubAttributeRepo{typeExists: true}),
		Templates:  mustExperienceTemplateService(&stubTemplateRepo{}),
		ClaimsFrom: nil,
	}
}

// mustProductWriteService 构造服务并在失败时终止测试。
func mustProductWriteService(repo ProductWriter) *ProductWriteService {
	svc, err := NewProductWriteService(repo)
	if err != nil {
		panic(err)
	}
	return svc
}

// mustAttributeSchemaService 构造服务并在失败时终止测试。
func mustAttributeSchemaService(repo AttributeSchemaRepository) *AttributeSchemaService {
	svc, err := NewAttributeSchemaService(repo)
	if err != nil {
		panic(err)
	}
	return svc
}

// mustExperienceTemplateService 构造服务并在失败时终止测试。
func mustExperienceTemplateService(repo ExperienceTemplateRepository) *ExperienceTemplateService {
	svc, err := NewExperienceTemplateService(repo)
	if err != nil {
		panic(err)
	}
	return svc
}

// validProductBody 返回一份合法的商品写请求体（价格是整数分）。
func validProductBody() string {
	return `{"name":"云服务器 S1","product_type":"cloud_server","pricing_cents":{"monthly":4900}}`
}

// ── 鉴权 ──

// TestAdminWriteRequiresAdmin 缺 claims → 401；client 令牌 → 403。
//
// 8 条端点逐一验证：漏掉一条就是未授权写入口。
func TestAdminWriteRequiresAdmin(t *testing.T) {
	endpoints := []struct{ method, path, body string }{
		{http.MethodPost, "/admin/catalog/products", validProductBody()},
		{http.MethodPatch, "/admin/catalog/products/1", validProductBody()},
		{http.MethodDelete, "/admin/catalog/products/1", ""},
		{http.MethodPost, "/admin/catalog/products/1/restore", ""},
		{http.MethodGet, "/admin/catalog/attribute_schemas?product_type_code=cloud_server", ""},
		{http.MethodPost, "/admin/catalog/attribute_schemas", `{"product_type_code":"cloud_server","fields":[]}`},
		{http.MethodGet, "/admin/catalog/console_templates", ""},
		{http.MethodPost, "/admin/catalog/console_templates", `{"template_key":"compute","name":"计算型"}`},
	}
	for _, ep := range endpoints {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			// 无 claims → 401
			f := newWriteFetch(t, nil, newWriteDeps())
			rec := f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims")

			// client 令牌 → 403
			f = newWriteFetch(t, clientClaims("42"), newWriteDeps())
			rec = f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌")
		})
	}
}

// ── 商品 ──

// TestAdminCreateProduct201 新建返回 201 + Location + 完整商品 DTO。
func TestAdminCreateProduct201(t *testing.T) {
	f := newWriteFetch(t, adminClaims(), newWriteDeps())
	rec := f.do(http.MethodPost, "/admin/catalog/products", validProductBody())
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if loc != "/api/v1/admin/catalog/products/9" {
		t.Fatalf("Location 不正确: %q", loc)
	}
	var body struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是信封形状: %v（%s）", err, rec.Body.String())
	}
	if body.Code != 0 {
		t.Errorf("成功信封 code 应为 0，实际 %d", body.Code)
	}
}

// TestAdminCreateProductRejectsUnknownFields spec 的假字段必须被拒。
//
// `product_type_id` / `description` / `price_cents` 在库里没有对应列。
// 若静默忽略，调用方会以为「按 spec 写的请求生效了」。
func TestAdminCreateProductRejectsUnknownFields(t *testing.T) {
	bodies := []string{
		`{"name":"x","product_type_id":"1","pricing_cents":{"monthly":1}}`,
		`{"name":"x","product_type":"cloud_server","description":"y","pricing_cents":{"monthly":1}}`,
		`{"name":"x","product_type":"cloud_server","price_cents":100,"pricing_cents":{"monthly":1}}`,
		`{"name":"x","product_type":"cloud_server","billing_cycles":["monthly"],"pricing_cents":{"monthly":1}}`,
	}
	for i, body := range bodies {
		f := newWriteFetch(t, adminClaims(), newWriteDeps())
		rec := f.do(http.MethodPost, "/admin/catalog/products", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("第 %d 个含未知字段的请求应 422，实际 %d（%s）", i, rec.Code, rec.Body.String())
		}
	}
}

// TestAdminCreateProductRejectsFloatPrice 金额必须是整数分。
//
// 静默接受 99.5 会把 ¥99.5 变成 ¥99（少收）或 ¥100（多收），
// 而账单已经按新价格生成，事后无法自证当时应该收多少。
func TestAdminCreateProductRejectsFloatPrice(t *testing.T) {
	f := newWriteFetch(t, adminClaims(), newWriteDeps())
	rec := f.do(http.MethodPost, "/admin/catalog/products",
		`{"name":"x","product_type":"cloud_server","pricing_cents":{"monthly":99.5}}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("小数价格应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestAdminCreateProductRejectsUnknownCycle 未知计费周期不能被丢弃。
func TestAdminCreateProductRejectsUnknownCycle(t *testing.T) {
	f := newWriteFetch(t, adminClaims(), newWriteDeps())
	rec := f.do(http.MethodPost, "/admin/catalog/products",
		`{"name":"x","product_type":"cloud_server","pricing_cents":{"weekly":100}}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知周期应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestAdminCreateProductRejectsSoldOut sold_out 不可写，且错误指向 status。
func TestAdminCreateProductRejectsSoldOut(t *testing.T) {
	f := newWriteFetch(t, adminClaims(), newWriteDeps())
	rec := f.do(http.MethodPost, "/admin/catalog/products",
		`{"name":"x","product_type":"cloud_server","pricing_cents":{"monthly":1},"status":"sold_out"}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "sold_out")
	p := decodeProblem(t, rec)
	if !hasFieldError(p, "status") {
		t.Fatalf("应带 status 字段错误，实际 %+v", p.Errors)
	}
}

// TestAdminCreateProductBadGroupID group_id 非正整数 → 422。
func TestAdminCreateProductBadGroupID(t *testing.T) {
	for _, raw := range []string{`"0"`, `"abc"`, `"-1"`} {
		f := newWriteFetch(t, adminClaims(), newWriteDeps())
		rec := f.do(http.MethodPost, "/admin/catalog/products",
			`{"name":"x","product_type":"cloud_server","group_id":`+raw+`,"pricing_cents":{"monthly":1}}`)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("group_id=%s 应 422，实际 %d", raw, rec.Code)
		}
	}
}

// TestAdminDeleteProduct204 DELETE 返回 204 且无 body。
func TestAdminDeleteProduct204(t *testing.T) {
	repo := &stubProductWriter{}
	f := newWriteFetch(t, adminClaims(), AdminWriteDeps{
		Products:  mustProductWriteService(repo),
		Schemas:   mustAttributeSchemaService(&stubAttributeRepo{}),
		Templates: mustExperienceTemplateService(&stubTemplateRepo{}),
	})
	rec := f.do(http.MethodDelete, "/admin/catalog/products/7", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("期望 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 不应有 body: %q", rec.Body.String())
	}
	if repo.deleteCalls != 1 || repo.lastID != 7 {
		t.Errorf("Delete 调用不正确: calls=%d id=%d", repo.deleteCalls, repo.lastID)
	}
}

// TestAdminDeleteProductHasServices 已开通服务的商品删除 → 精确 detail。
func TestAdminDeleteProductHasServices(t *testing.T) {
	repo := &stubProductWriter{err: ErrProductHasServices}
	f := newWriteFetch(t, adminClaims(), AdminWriteDeps{
		Products:  mustProductWriteService(repo),
		Schemas:   mustAttributeSchemaService(&stubAttributeRepo{}),
		Templates: mustExperienceTemplateService(&stubTemplateRepo{}),
	})
	rec := f.do(http.MethodDelete, "/admin/catalog/products/7", "")
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "已有服务实例")
	p := decodeProblem(t, rec)
	if !strings.Contains(p.Detail, "服务实例") {
		t.Errorf("detail 应说明原因，实际 %q", p.Detail)
	}
}

// TestAdminRestoreProduct 恢复走 Restore 并返回商品。
func TestAdminRestoreProduct(t *testing.T) {
	repo := &stubProductWriter{restore: &Product{ID: 7}}
	f := newWriteFetch(t, adminClaims(), AdminWriteDeps{
		Products:  mustProductWriteService(repo),
		Schemas:   mustAttributeSchemaService(&stubAttributeRepo{}),
		Templates: mustExperienceTemplateService(&stubTemplateRepo{}),
	})
	rec := f.do(http.MethodPost, "/admin/catalog/products/7/restore", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.restoreCall != 1 {
		t.Errorf("Restore 未调用")
	}
}

// ── 属性 Schema ──

// TestAdminListAttributeSchemasRequiresCode 缺 product_type_code → 422。
func TestAdminListAttributeSchemasRequiresCode(t *testing.T) {
	f := newWriteFetch(t, adminClaims(), newWriteDeps())
	rec := f.do(http.MethodGet, "/admin/catalog/attribute_schemas", "")
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "缺 code")
}

// TestAdminListAttributeSchemas 正常返回 data 数组（空时为 []）。
func TestAdminListAttributeSchemas(t *testing.T) {
	f := newWriteFetch(t, adminClaims(), newWriteDeps())
	rec := f.do(http.MethodGet, "/admin/catalog/attribute_schemas?product_type_code=cloud_server", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	data := decodeData[[]json.RawMessage](t, rec)
	if data == nil {
		t.Error("data 应为数组（空时为 []），实际缺失或 null")
	}
}

// TestAdminCreateAttributeSchema 新建返回 201，字段形状与写入一致。
func TestAdminCreateAttributeSchema(t *testing.T) {
	repo := &stubAttributeRepo{typeExists: true}
	f := newWriteFetch(t, adminClaims(), AdminWriteDeps{
		Products:  mustProductWriteService(&stubProductWriter{}),
		Schemas:   mustAttributeSchemaService(repo),
		Templates: mustExperienceTemplateService(&stubTemplateRepo{}),
	})
	body := `{"product_type_code":"cloud_server","activate":true,"fields":[
		{"key":"region","type":"text","required":true},
		{"key":"os","type":"select","options":["ubuntu","debian"]}]}`
	rec := f.do(http.MethodPost, "/admin/catalog/attribute_schemas", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var env struct {
		Data attributeSchemaVersionDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应形状错误: %v（%s）", err, rec.Body.String())
	}
	if len(env.Data.Fields) != 2 {
		t.Fatalf("应回显 2 个字段，实际 %d", len(env.Data.Fields))
	}
	if env.Data.Fields[1].Type != "select" || len(env.Data.Fields[1].Options) != 2 {
		t.Errorf("字段回显不正确: %+v", env.Data.Fields[1])
	}
	if !repo.lastActivate {
		t.Error("activate=true 未透传给仓储")
	}
}

// TestAdminCreateAttributeSchemaRejectsObjectType spec 的 object 类型没有落点。
func TestAdminCreateAttributeSchemaRejectsObjectType(t *testing.T) {
	f := newWriteFetch(t, adminClaims(), newWriteDeps())
	rec := f.do(http.MethodPost, "/admin/catalog/attribute_schemas",
		`{"product_type_code":"cloud_server","fields":[{"key":"meta","type":"object"}]}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("object 类型应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestAdminCreateAttributeSchemaRequiresFields 缺 fields（nil）→ 422。
func TestAdminCreateAttributeSchemaRequiresFields(t *testing.T) {
	f := newWriteFetch(t, adminClaims(), newWriteDeps())
	rec := f.do(http.MethodPost, "/admin/catalog/attribute_schemas",
		`{"product_type_code":"cloud_server"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺 fields 应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ── 体验模板 ──

// TestAdminListConsoleTemplates 列表固定查 console kind。
func TestAdminListConsoleTemplates(t *testing.T) {
	repo := &stubTemplateRepo{items: []ExperienceTemplate{
		{ID: 1, Kind: TemplateKindConsole, TemplateKey: "compute", Name: "计算型", Version: 1, IsEnabled: true},
	}}
	f := newWriteFetch(t, adminClaims(), AdminWriteDeps{
		Products:  mustProductWriteService(&stubProductWriter{}),
		Schemas:   mustAttributeSchemaService(&stubAttributeRepo{}),
		Templates: mustExperienceTemplateService(repo),
	})
	rec := f.do(http.MethodGet, "/admin/catalog/console_templates", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.lastKind != TemplateKindConsole {
		t.Fatalf("应查询 console kind，实际 %q", string(repo.lastKind))
	}
	data := decodeData[[]experienceTemplateDTO](t, rec)
	if len(data) != 1 || data[0].TemplateKey != "compute" {
		t.Errorf("列表内容不正确: %+v", data)
	}
}

// TestAdminCreateConsoleTemplate spec 的假字段（allowed_actions / product_type_code）被拒。
func TestAdminCreateConsoleTemplateRejectsSpecFields(t *testing.T) {
	bodies := []string{
		`{"code":"compute","product_type_code":"cloud_server","allowed_actions":["power"]}`,
		`{"template_key":"compute","name":"计算型","allowed_actions":["power"]}`,
		`{"template_key":"compute","name":"计算型","product_type_code":"cloud_server"}`,
	}
	for i, body := range bodies {
		f := newWriteFetch(t, adminClaims(), newWriteDeps())
		rec := f.do(http.MethodPost, "/admin/catalog/console_templates", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("第 %d 个含 spec 假字段的请求应 422，实际 %d（%s）", i, rec.Code, rec.Body.String())
		}
	}
}

// TestAdminCreateConsoleTemplate201 正常注册返回 201。
func TestAdminCreateConsoleTemplate201(t *testing.T) {
	repo := &stubTemplateRepo{}
	f := newWriteFetch(t, adminClaims(), AdminWriteDeps{
		Products:  mustProductWriteService(&stubProductWriter{}),
		Schemas:   mustAttributeSchemaService(&stubAttributeRepo{}),
		Templates: mustExperienceTemplateService(repo),
	})
	rec := f.do(http.MethodPost, "/admin/catalog/console_templates",
		`{"template_key":"compute","name":"计算型","schema":{"screens":["main"]},"enabled":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.lastTpl.Kind != TemplateKindConsole {
		t.Errorf("kind 应固定为 console，实际 %q", string(repo.lastTpl.Kind))
	}
	if repo.lastTpl.Version != 1 {
		t.Errorf("version 缺省应为 1，实际 %d", repo.lastTpl.Version)
	}
}

// TestAdminCreateConsoleTemplateRejectsOtherKind kind 与路径语义不符 → 422。
func TestAdminCreateConsoleTemplateRejectsOtherKind(t *testing.T) {
	f := newWriteFetch(t, adminClaims(), newWriteDeps())
	rec := f.do(http.MethodPost, "/admin/catalog/console_templates",
		`{"kind":"purchase","template_key":"compute","name":"计算型"}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "kind 不符")
}

// ── handler 装配 ──

// TestNewAdminWriteHandlerRequiresDeps fail-closed：任一依赖缺失即拒绝构造。
func TestNewAdminWriteHandlerRequiresDeps(t *testing.T) {
	full := newWriteDeps()
	cases := []struct {
		name string
		mut  func(*AdminWriteDeps)
	}{
		{"Products", func(d *AdminWriteDeps) { d.Products = nil }},
		{"Schemas", func(d *AdminWriteDeps) { d.Schemas = nil }},
		{"Templates", func(d *AdminWriteDeps) { d.Templates = nil }},
		{"ClaimsFrom", func(d *AdminWriteDeps) { d.ClaimsFrom = nil }},
	}
	for _, tc := range cases {
		d := full
		tc.mut(&d)
		if _, err := NewAdminWriteHandler(d); err == nil {
			t.Errorf("缺 %s 应拒绝构造", tc.name)
		}
	}
}
