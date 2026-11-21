package catalog

// 产品类型新建端点的 HTTP 层单测（覆盖 product_type_write_http.go）。
//
// # 用例矩阵（任务要求的四类 + 本端点特有边界）
//
//   - 成功：201 + Location + ProductType 体；
//   - 401：缺 claims；
//   - 403：client 令牌；
//   - 404：本端点**没有 404 语义**——新建不寻址既有资源，唯一可能「找不到」
//     的是「模板键指向的模板不存在」，而本端点不做该前置校验（见
//     product_type_write.go 文件头：模板键是可选引用，校验属于另一批）。
//     因此 404 用例落在「路径不存在」上：POST 到 /admin/product_types/{id}
//     不属于本端点的路由，chi 返回 405/404——这一条由装配层的路由表保证，
//     不在本文件测（本文件只挂本端点）。
//   - 500：仓储故障（含未识别的错误）。
//
// # 另外四条最易出事的边界
//
//  1. **description 必须 422**：库里没有该列，静默忽略会让调用方以为「描述已保存」。
//     这是本批对 spec 的显式裁决（见文件头）；
//  2. **code 字符集**：大写/空格/中文/数字开头都必须在触达仓储前 422；
//  3. **code 冲突 → 409**：不是 422（参数没错，只是值被占用）；
//  4. **附加字段接受但不透传到未知列**：billing_mode / fulfillment_mode 非法值
//     必须在域层被拦成 422，而不是落库撞 CHECK 变成 500。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ────────────────────────────────────────────────────────────────

// stubProductTypeWriter 是 ProductTypeWriter 的内存替身。
type stubProductTypeWriter struct {
	created *ProductTypeCreateInput
	err     error
	// result 为 nil 时返回一个基于输入构造的类型行。
	result *ProductType
	calls  int
}

func (s *stubProductTypeWriter) CreateProductType(
	_ context.Context, in ProductTypeCreateInput,
) (*ProductType, error) {
	s.calls++
	cp := in
	s.created = &cp
	if s.err != nil {
		return nil, s.err
	}
	if s.result != nil {
		return s.result, nil
	}
	return &ProductType{
		ID:              42,
		Code:            in.Code,
		Label:           in.Name,
		Icon:            in.Icon,
		BillingMode:     BillingRecurring,
		FulfillmentMode: FulfillProvisioning,
		Enabled:         true,
	}, nil
}

// productTypeWriteFetch 组装一个只挂产品类型写路由的 router。
type productTypeWriteFetch struct {
	router *chi.Mux
	repo   *stubProductTypeWriter
}

// newProductTypeWriteFetch 构造测试 router。claims 为 nil 表示「无认证信息」。
func newProductTypeWriteFetch(t *testing.T, claims *authz.Claims, repo *stubProductTypeWriter) *productTypeWriteFetch {
	t.Helper()
	if repo == nil {
		repo = &stubProductTypeWriter{}
	}
	svc, err := NewProductTypeWriteService(repo)
	if err != nil {
		t.Fatalf("NewProductTypeWriteService: %v", err)
	}
	h, err := NewAdminProductTypeHandler(AdminProductTypeDeps{
		Types: svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewAdminProductTypeHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdminProductType(r)
	return &productTypeWriteFetch{router: r, repo: repo}
}

// do 发起一次请求。
func (f *productTypeWriteFetch) do(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/admin/product_types", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

// ── 构造器 ──────────────────────────────────────────────────────────────

// TestNewAdminProductTypeHandlerFailClosed 任一依赖为 nil 都拒绝构造。
func TestNewAdminProductTypeHandlerFailClosed(t *testing.T) {
	if _, err := NewAdminProductTypeHandler(AdminProductTypeDeps{}); err == nil {
		t.Fatal("Types 为 nil 应拒绝构造")
	}
	svc, err := NewProductTypeWriteService(&stubProductTypeWriter{})
	if err != nil {
		t.Fatalf("NewProductTypeWriteService: %v", err)
	}
	if _, err := NewAdminProductTypeHandler(AdminProductTypeDeps{Types: svc}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 应拒绝构造")
	}
	if _, err := NewAdminProductTypeHandler(AdminProductTypeDeps{
		Types: svc, ClaimsFrom: stubClaimsFrom,
	}); err != nil {
		t.Fatalf("完整依赖应允许构造: %v", err)
	}
}

// TestNewProductTypeWriteServiceFailClosed nil 仓储拒绝构造。
func TestNewProductTypeWriteServiceFailClosed(t *testing.T) {
	if _, err := NewProductTypeWriteService(nil); err == nil {
		t.Fatal("nil 仓储应被拒")
	}
}

// TestProductTypeWriteServiceZeroValue 零值服务返回内部错误而不是 panic。
func TestProductTypeWriteServiceZeroValue(t *testing.T) {
	var s *ProductTypeWriteService
	if _, err := s.Create(context.Background(), ProductTypeCreateInput{Code: "x", Name: "X"}); err == nil {
		t.Fatal("零值服务应报错")
	}
}

// ── 401 / 403 ───────────────────────────────────────────────────────────

// TestAdminCreateProductTypeRequiresAdmin 缺 claims → 401；client 令牌 → 403。
func TestAdminCreateProductTypeRequiresAdmin(t *testing.T) {
	const body = `{"code":"cloud_server","name":"云服务器"}`

	f := newProductTypeWriteFetch(t, nil, nil)
	rec := f.do(body)
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims")
	if f.repo.calls != 0 {
		t.Fatal("未认证请求不得触达仓储")
	}

	f = newProductTypeWriteFetch(t, clientClaims("7"), nil)
	rec = f.do(body)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌")
	if f.repo.calls != 0 {
		t.Fatal("越权请求不得触达仓储")
	}
}

// ── 成功 ────────────────────────────────────────────────────────────────

// TestAdminCreateProductTypeSuccess 201 + Location + 类型体；输入透传到仓储。
func TestAdminCreateProductTypeSuccess(t *testing.T) {
	f := newProductTypeWriteFetch(t, adminClaims(), nil)
	rec := f.do(`{"code":"cloud_server","name":"云服务器"}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/admin/product_types/42" {
		t.Fatalf("Location 不符: %q", loc)
	}
	body := decodeData[map[string]json.RawMessage](t, rec)
	if string(body["id"]) != `"42"` {
		t.Fatalf("id 应为字符串 \"42\"，实际 %s", body["id"])
	}
	if string(body["code"]) != `"cloud_server"` {
		t.Fatalf("code 不符: %s", body["code"])
	}
	if string(body["name"]) != `"云服务器"` {
		t.Fatalf("name 不符（应映射自 label）: %s", body["name"])
	}
	if f.repo.created == nil || f.repo.created.Code != "cloud_server" ||
		f.repo.created.Name != "云服务器" {
		t.Fatalf("仓储收到的输入不正确: %+v", f.repo.created)
	}
}

// TestAdminCreateProductTypeAdditionalFields 附加字段被接受并透传。
func TestAdminCreateProductTypeAdditionalFields(t *testing.T) {
	f := newProductTypeWriteFetch(t, adminClaims(), nil)
	rec := f.do(`{
		"code":"game_cloud","name":"游戏云","icon":"Gamepad",
		"purchase_template_key":"compute","console_template_key":"compute_console",
		"capabilities":["provisioning","entitlement_grant"],
		"billing_mode":"usage","fulfillment_mode":"manual",
		"plugin_driven":true,"sort_order":20,"enabled":false
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := f.repo.created
	if got == nil {
		t.Fatal("仓储未收到输入")
	}
	if got.Icon != "Gamepad" || got.PurchaseTemplateKey == nil ||
		*got.PurchaseTemplateKey != "compute" || got.ConsoleTemplateKey == nil ||
		*got.ConsoleTemplateKey != "compute_console" {
		t.Fatalf("模板键/图标透传错误: %+v", got)
	}
	if len(got.Capabilities) != 2 || got.BillingMode != BillingUsage ||
		got.FulfillmentMode != FulfillManual || !got.PluginDriven ||
		got.SortOrder != 20 {
		t.Fatalf("附加字段透传错误: %+v", got)
	}
	if got.Enabled == nil || *got.Enabled {
		t.Fatalf("enabled=false 应透传，实际 %+v", got.Enabled)
	}
}

// ── 422：请求体与字段 ───────────────────────────────────────────────────

// TestAdminCreateProductTypeRejectsDescription description 必须 422。
//
// 库里没有承载描述的列；静默忽略会让调用方以为「描述已保存」，而列表里永远
// 是 null。这是本批对 spec 的显式裁决（见 product_type_write.go 文件头）。
func TestAdminCreateProductTypeRejectsDescription(t *testing.T) {
	f := newProductTypeWriteFetch(t, adminClaims(), nil)
	rec := f.do(`{"code":"cloud_server","name":"云服务器","description":"弹性云主机"}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
		"description 无落点，必须拒绝")
	if f.repo.calls != 0 {
		t.Fatal("422 请求不得触达仓储")
	}
}

// TestAdminCreateProductTypeMissingRequired code / name 缺失 → 422 且指明字段。
func TestAdminCreateProductTypeMissingRequired(t *testing.T) {
	cases := []struct {
		body  string
		field string
	}{
		{`{"name":"云服务器"}`, "code"},
		{`{"code":"cloud_server"}`, "name"},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			f := newProductTypeWriteFetch(t, adminClaims(), nil)
			rec := f.do(tc.body)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
				"缺 "+tc.field)
			if !hasFieldError(decodeProblem(t, rec), tc.field) {
				t.Fatalf("problem 应指明 field=%s；body=%s", tc.field, rec.Body.String())
			}
			if f.repo.calls != 0 {
				t.Fatal("422 请求不得触达仓储")
			}
		})
	}
}

// TestAdminCreateProductTypeRejectsBadCode code 字符集与形状。
func TestAdminCreateProductTypeRejectsBadCode(t *testing.T) {
	cases := []struct{ code, why string }{
		{"", "空串"},
		{"   ", "纯空白"},
		{"Cloud_Server", "大写字母"},
		{"cloud server", "空格"},
		{"云服务器", "中文"},
		{"1cloud", "数字开头"},
		{"_cloud", "下划线开头"},
		{"cloud-server", "连字符"},
		{strings.Repeat("a", maxProductTypeCodeLen+1), "超长"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			f := newProductTypeWriteFetch(t, adminClaims(), nil)
			body, err := json.Marshal(map[string]string{"code": tc.code, "name": "X"})
			if err != nil {
				t.Fatalf("构造请求体失败: %v", err)
			}
			rec := f.do(string(body))
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.why)
			if f.repo.calls != 0 {
				t.Fatal("422 请求不得触达仓储")
			}
		})
	}
}

// TestAdminCreateProductTypeTrimsCodeAndName 首尾空白被 trim 后落库。
func TestAdminCreateProductTypeTrimsCodeAndName(t *testing.T) {
	f := newProductTypeWriteFetch(t, adminClaims(), nil)
	rec := f.do(`{"code":"  cloud_server  ","name":"  云服务器  "}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if f.repo.created.Code != "cloud_server" || f.repo.created.Name != "云服务器" {
		t.Fatalf("应 trim 后落库，实际 %+v", f.repo.created)
	}
}

// TestAdminCreateProductTypeRejectsBadModes 计费/交付形态非法 → 422（不是 500）。
func TestAdminCreateProductTypeRejectsBadModes(t *testing.T) {
	cases := []string{
		`{"code":"cloud_server","name":"X","billing_mode":"yearly"}`,
		`{"code":"cloud_server","name":"X","fulfillment_mode":"instant"}`,
	}
	for _, body := range cases {
		t.Run(body, func(t *testing.T) {
			f := newProductTypeWriteFetch(t, adminClaims(), nil)
			rec := f.do(body)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
				"非法枚举值")
			if f.repo.calls != 0 {
				t.Fatal("422 请求不得触达仓储")
			}
		})
	}
}

// TestAdminCreateProductTypeRejectsUnknownField 未知字段 → 422。
func TestAdminCreateProductTypeRejectsUnknownField(t *testing.T) {
	f := newProductTypeWriteFetch(t, adminClaims(), nil)
	rec := f.do(`{"code":"cloud_server","name":"X","effective_product_group_level":1}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
		"未知字段必须当场报错")
}

// TestAdminCreateProductTypeEmptyBody 空 body → 422。
func TestAdminCreateProductTypeEmptyBody(t *testing.T) {
	f := newProductTypeWriteFetch(t, adminClaims(), nil)
	rec := f.do("")
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "空 body")
}

// TestAdminCreateProductTypeRejectsBadCapabilities 能力清单越界 → 422。
func TestAdminCreateProductTypeRejectsBadCapabilities(t *testing.T) {
	tooMany := make([]string, maxProductTypeCapabilities+1)
	for i := range tooMany {
		tooMany[i] = "cap_" + strings.Repeat("x", i%3)
	}
	bodies := []string{
		`{"code":"cloud_server","name":"X","capabilities":[""]}`,
		`{"code":"cloud_server","name":"X","capabilities":["Provisioning"]}`,
		`{"code":"cloud_server","name":"X","capabilities":["` + strings.Repeat("a", maxProductTypeCapabilityLen+1) + `"]}`,
		mustJSON(t, map[string]any{
			"code": "cloud_server", "name": "X", "capabilities": tooMany,
		}),
	}
	for i, body := range bodies {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			f := newProductTypeWriteFetch(t, adminClaims(), nil)
			rec := f.do(body)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
				"能力清单非法")
		})
	}
}

// TestAdminCreateProductTypeDedupesCapabilities 重复能力项被去重（不是 422）。
func TestAdminCreateProductTypeDedupesCapabilities(t *testing.T) {
	f := newProductTypeWriteFetch(t, adminClaims(), nil)
	rec := f.do(`{"code":"cloud_server","name":"X","capabilities":["provisioning","provisioning","manual"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := f.repo.created.Capabilities
	if len(got) != 2 || got[0] != "provisioning" || got[1] != "manual" {
		t.Fatalf("应去重保序为 [provisioning manual]，实际 %v", got)
	}
}

// ── 404 ─────────────────────────────────────────────────────────────────

// TestAdminCreateProductTypeNoOverMatchingRoute 非本端点的路径必须不命中本 handler。
//
// 新建端点**没有「按 ID 找不到」的 404 语义**（它不寻址既有资源），因此 404
// 这一类用例落在「路由不得越界」上：`POST /admin/product_types/42` 不是本端点
// 的路径（也没有任何按 ID 的操作），必须由 chi 返回 404，且**不得触达仓储**。
//
// 这条用例防止的是「为了省事注册成 `/admin/product_types/*`」这类写法：
// 那会让任意垃圾路径都进入 handler，并在 422/409 里暴露内部行为。
func TestAdminCreateProductTypeNoOverMatchingRoute(t *testing.T) {
	f := newProductTypeWriteFetch(t, adminClaims(), nil)
	req := httptest.NewRequest(http.MethodPost, "/admin/product_types/42",
		strings.NewReader(`{"code":"cloud_server","name":"云服务器"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("非本端点路径应 404/405，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if f.repo.calls != 0 {
		t.Fatal("越界路径不得触达仓储")
	}
}

// ── 409 / 500 ───────────────────────────────────────────────────────────

// TestAdminCreateProductTypeConflict409 code 已存在 → 409（不是 422）。
func TestAdminCreateProductTypeConflict409(t *testing.T) {
	f := newProductTypeWriteFetch(t, adminClaims(),
		&stubProductTypeWriter{err: ErrProductTypeCodeConflict})
	rec := f.do(`{"code":"cloud_server","name":"云服务器"}`)
	requireProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict, "code 已被占用")
}

// TestAdminCreateProductTypeRepoFailure500 仓储故障 → 500 且不泄露内部原因。
func TestAdminCreateProductTypeRepoFailure500(t *testing.T) {
	boom := errors.New("db 连接被重置（内部细节）")
	f := newProductTypeWriteFetch(t, adminClaims(), &stubProductTypeWriter{err: boom})
	rec := f.do(`{"code":"cloud_server","name":"云服务器"}`)
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障")
	if strings.Contains(rec.Body.String(), boom.Error()) {
		t.Fatalf("500 响应不得泄露内部原因，body=%s", rec.Body.String())
	}
}

// TestAdminCreateProductTypeNilResult 仓储返回 (nil, nil) → 500（实现缺陷）。
//
// 不写出空体：一个 201 + `{"id":"","code":""}` 会让调用方以为类型已成立，
// 而它实际什么都没落库。
func TestAdminCreateProductTypeNilResult(t *testing.T) {
	svc, err := NewProductTypeWriteService(&nilResultProductTypeWriter{})
	if err != nil {
		t.Fatalf("NewProductTypeWriteService: %v", err)
	}
	_, err = svc.Create(context.Background(), ProductTypeCreateInput{
		Code: "cloud_server", Name: "云服务器",
	})
	if err == nil {
		t.Fatal("仓储返回 nil 应报内部错误")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("应归一成 PLT_INTERNAL，实际 %v", err)
	}
}

// nilResultProductTypeWriter 返回 (nil, nil)，模拟适配器实现缺陷。
type nilResultProductTypeWriter struct{}

func (nilResultProductTypeWriter) CreateProductType(
	context.Context, ProductTypeCreateInput,
) (*ProductType, error) {
	return nil, nil
}

// mustJSON 把 map 序列化成字符串（构造超长能力清单的请求体）。
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(raw)
}
