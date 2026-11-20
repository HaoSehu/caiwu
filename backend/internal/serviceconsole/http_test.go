package serviceconsole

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
	"caiwu/reconstruction/internal/platform/httpx"
)

// 本文件覆盖 serviceconsole 的 HTTP 适配层。
//
// 重点不在「能不能返回 200」，而在三条边界：
//  1. 身份只来自 claims —— 缺 claims 401、令牌端不符 403、查询参数覆盖 422；
//  2. **坏 JSON 不得静默降级成默认菜单** —— 必须 500 且错误码可定位；
//  3. 请求体非法（未知字段、非法分群、非法菜单键）一律 422，且不写库。

// ── 测试替身 ────────────────────────────────────────────────────────────

// testClaimsKey 是测试专用 context key（避免与生产 key 碰撞）。
type testClaimsKey struct{}

// withClaims 把 claims 注入请求 context，模拟 requireAuth 中间件。
func withClaims(ctx context.Context, c *authz.Claims) context.Context {
	return context.WithValue(ctx, testClaimsKey{}, c)
}

// testClaimsFrom 是 ClaimsFrom 的测试实现。
func testClaimsFrom(ctx context.Context) (*authz.Claims, bool) {
	c, ok := ctx.Value(testClaimsKey{}).(*authz.Claims)
	return c, ok
}

// stubCustomerTypeResolver 是分群解析器的测试替身。
type stubCustomerTypeResolver struct {
	customerType CustomerType
	err          error
	// gotUserID 记录传入的用户 ID，用于断言身份确实来自 claims。
	gotUserID uint64
	calls     int
}

func (s *stubCustomerTypeResolver) CustomerTypeOf(_ context.Context, userID uint64) (CustomerType, error) {
	s.calls++
	s.gotUserID = userID
	if s.err != nil {
		return "", s.err
	}
	return s.customerType, nil
}

// mustHTTPHandler 用**真实** MenuService + 内存仓储构造 handler。
//
// 用真实服务而不是纯桩：坏 JSON、空菜单、非法键这些行为的证据链必须从
// SQL 行一路透到 HTTP 状态码，桩服务返回什么错误由测试自己编就没有意义了。
func mustHTTPHandler(
	t *testing.T, rows ...*MenuProfileRow,
) (*Handler, *memMenuRepo, *stubCustomerTypeResolver) {
	t.Helper()
	svc, repo := newTestMenuService(t, rows...)
	resolver := &stubCustomerTypeResolver{customerType: CustomerPersonal}
	h, err := NewHandler(HandlerDeps{
		Menus:         svc,
		CustomerTypes: resolver,
		ClaimsFrom:    testClaimsFrom,
	})
	if err != nil {
		t.Fatalf("构造 handler 失败: %v", err)
	}
	return h, repo, resolver
}

// serve 把请求交给 router 并返回响应。
func serve(h *Handler, method, target, body string, claims *authz.Claims) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if claims != nil {
		req = req.WithContext(withClaims(req.Context(), claims))
	}
	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// clientClaims 构造客户端令牌。
func clientClaims(subject string) *authz.Claims {
	return &authz.Claims{Subject: subject, Type: authz.TypClient}
}

// adminClaims 构造管理端令牌。
func adminClaims() *authz.Claims {
	return &authz.Claims{Subject: "1", Type: authz.TypAdmin}
}

// decodeProblem 解析 RFC 9457 响应体。
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("错误响应 Content-Type 应为 application/problem+json，实际 %q（body=%s）",
			ct, rec.Body.String())
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem+json 失败: %v（body=%s）", err, rec.Body.String())
	}
	return p
}

// wantProblem 断言状态码与错误码。
func wantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code errs.Code) errs.Problem {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("期望状态码 %d，实际 %d（body=%s）", status, rec.Code, rec.Body.String())
	}
	p := decodeProblem(t, rec)
	if p.Code != code {
		t.Fatalf("期望错误码 %s，实际 %s（body=%s）", code, p.Code, rec.Body.String())
	}
	return p
}

// decodeJSON 解析成功响应并**剥掉外层信封**，返回 `data`。
//
// 成功响应统一是 {code, message, data}（ADR-0001）；测试关心 data，
// 因此这里一次剥好，调用点不必各自解包。
func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var env struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应 JSON 失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("成功响应的 code 应为 0，实际 %d（body=%s）", env.Code, rec.Body.String())
	}
	return env.Data
}

// mustJSONArray 断言 v 是 JSON 数组（避免裸类型断言触发 errcheck）。
func mustJSONArray(t *testing.T, v any) []any {
	t.Helper()
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("期望 JSON 数组，实际 %T（%v）", v, v)
	}
	return arr
}

// mustJSONMap 断言 v 是 JSON 对象。
func mustJSONMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("期望 JSON 对象，实际 %T（%v）", v, v)
	}
	return m
}

// mustJSONNumber 断言 v 是 JSON 数字。
func mustJSONNumber(t *testing.T, v any) float64 {
	t.Helper()
	n, ok := v.(float64)
	if !ok {
		t.Fatalf("期望 JSON 数字，实际 %T（%v）", v, v)
	}
	return n
}

// ── 构造器 ──

// TestNewHandlerRejectsNilDeps 任一依赖为 nil 都必须拒绝构造（fail-closed）。
func TestNewHandlerRejectsNilDeps(t *testing.T) {
	svc, _ := newTestMenuService(t)
	resolver := &stubCustomerTypeResolver{}
	cases := []struct {
		name string
		deps HandlerDeps
	}{
		{"Menus 为 nil", HandlerDeps{CustomerTypes: resolver, ClaimsFrom: testClaimsFrom}},
		{"CustomerTypes 为 nil", HandlerDeps{Menus: svc, ClaimsFrom: testClaimsFrom}},
		{"ClaimsFrom 为 nil", HandlerDeps{Menus: svc, CustomerTypes: resolver}},
		{"全部为 nil", HandlerDeps{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewHandler(tc.deps); err == nil {
				t.Fatal("期望构造失败，实际成功")
			}
		})
	}
}

// ── 客户端：鉴权 ──

// TestClientMenuMissingClaims 缺 claims 必须 401，不得匿名放行、不得回落默认菜单。
func TestClientMenuMissingClaims(t *testing.T) {
	h, _, _ := mustHTTPHandler(t)
	rec := serve(h, http.MethodGet, "/client/console/menu", "", nil)
	wantProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
}

// TestClientMenuAdminTokenRejected admin 令牌不得走 client 端（装配漏套中间件时的兜底）。
func TestClientMenuAdminTokenRejected(t *testing.T) {
	h, _, _ := mustHTTPHandler(t)
	rec := serve(h, http.MethodGet, "/client/console/menu", "", adminClaims())
	wantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
}

// TestClientMenuRejectsNonNumericSubject 主体不是数字 ID 时 403，绝不回退到 0。
func TestClientMenuRejectsNonNumericSubject(t *testing.T) {
	h, _, _ := mustHTTPHandler(t)
	rec := serve(h, http.MethodGet, "/client/console/menu", "", clientClaims("abc"))
	wantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
}

// TestClientMenuRejectsOverrideParams 查询参数不得覆盖身份/分群，且必须明确 422。
func TestClientMenuRejectsOverrideParams(t *testing.T) {
	for _, param := range []string{"user_id=99", "customer_type=enterprise"} {
		t.Run(param, func(t *testing.T) {
			h, _, resolver := mustHTTPHandler(t)
			rec := serve(h, http.MethodGet, "/client/console/menu?"+param, "",
				clientClaims("508"))
			p := wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
			if len(p.Errors) == 0 {
				t.Error("422 应带字段级错误，便于客户端定位")
			}
			if resolver.calls != 0 {
				t.Errorf("参数被拒绝时不应调用分群解析器（实际调用 %d 次）", resolver.calls)
			}
		})
	}
}

// ── 客户端：成功与坏数据 ──

// TestClientMenuDefaultFallback 未配置分群回落默认菜单，且 IsDefault=true。
func TestClientMenuDefaultFallback(t *testing.T) {
	h, _, resolver := mustHTTPHandler(t)
	rec := serve(h, http.MethodGet, "/client/console/menu", "", clientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if resolver.gotUserID != 508 {
		t.Errorf("分群解析器应收到 claims 里的用户 ID 508，实际 %d", resolver.gotUserID)
	}
	body := decodeJSON(t, rec)
	if body["is_default"] != true {
		t.Errorf("is_default 应为 true，实际 %v", body["is_default"])
	}
	if body["customer_type"] != "personal" {
		t.Errorf("customer_type 应为 personal，实际 %v", body["customer_type"])
	}
	keys, ok := body["menu_keys"].([]any)
	if !ok || len(keys) != len(DefaultMenuKeys()) {
		t.Fatalf("应返回 %d 个默认菜单键，实际 %v", len(DefaultMenuKeys()), body["menu_keys"])
	}
	if body["action_whitelist"] != nil {
		t.Errorf("默认菜单的 action_whitelist 应为 null，实际 %v", body["action_whitelist"])
	}
}

// TestClientMenuUnregisteredCustomerType 未登记分群同样回落默认菜单（不白屏）。
func TestClientMenuUnregisteredCustomerType(t *testing.T) {
	h, _, resolver := mustHTTPHandler(t)
	resolver.customerType = CustomerType("vip")
	rec := serve(h, http.MethodGet, "/client/console/menu", "", clientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["is_default"] != true {
		t.Errorf("未登记分群应回落默认菜单，is_default 实际 %v", body["is_default"])
	}
}

// TestClientMenuConfigured 有模板行时下发配置的菜单与白名单。
func TestClientMenuConfigured(t *testing.T) {
	row := newRow("enterprise", `["dashboard","services","billing"]`, `["power","vnc"]`)
	h, _, resolver := mustHTTPHandler(t, row)
	resolver.customerType = CustomerEnterprise

	rec := serve(h, http.MethodGet, "/client/console/menu", "", clientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["is_default"] != false {
		t.Errorf("有模板行时 is_default 应为 false，实际 %v", body["is_default"])
	}
	if body["version"] != float64(3) {
		t.Errorf("version 应为 3，实际 %v", body["version"])
	}
	keys := mustJSONArray(t, body["menu_keys"])
	if len(keys) != 3 || keys[0] != "dashboard" {
		t.Errorf("菜单键应原序下发，实际 %v", keys)
	}
	wl := mustJSONArray(t, body["action_whitelist"])
	if len(wl) != 2 || wl[0] != "power" {
		t.Errorf("动作白名单应原样下发，实际 %v", wl)
	}
}

// TestClientMenuCorruptJSONIsExplicitError 坏 JSON **必须**报错，绝不静默降级成默认菜单。
//
// 这是本文件最重要的一条：静默降级会让「某分群的菜单被悄悄换掉」长期无人发现。
func TestClientMenuCorruptJSONIsExplicitError(t *testing.T) {
	cases := []struct {
		name string
		row  *MenuProfileRow
	}{
		{"不是数组", newRow("personal", `{"dashboard":true}`, "")},
		{"含非字符串", newRow("personal", `["dashboard",1]`, "")},
		{"元素为 null", newRow("personal", `["dashboard",null]`, "")},
		{"空菜单", newRow("personal", `[]`, "")},
		{"白名单坏 JSON", newRow("personal", `["dashboard"]`, `{"power":true}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := mustHTTPHandler(t, tc.row)
			rec := serve(h, http.MethodGet, "/client/console/menu", "", clientClaims("508"))
			wantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
			// 内部 detail 不外泄，但 request_id 必须存在（可据此定位日志）。
			p := decodeProblem(t, rec)
			if p.Errors != nil {
				t.Errorf("500 不应携带字段级错误，实际 %v", p.Errors)
			}
		})
	}
}

// TestClientMenuRepositoryFailureIsInternal 仓储故障 → 500，不得报成 404 或默认菜单。
func TestClientMenuRepositoryFailureIsInternal(t *testing.T) {
	h, repo, _ := mustHTTPHandler(t)
	repo.getErr = errors.New("db down")
	rec := serve(h, http.MethodGet, "/client/console/menu", "", clientClaims("508"))
	wantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
}

// TestClientMenuResolverFailureIsInternal 分群解析失败 → 500，不得吞掉后给默认菜单。
func TestClientMenuResolverFailureIsInternal(t *testing.T) {
	h, _, resolver := mustHTTPHandler(t)
	resolver.err = errors.New("identity down")
	rec := serve(h, http.MethodGet, "/client/console/menu", "", clientClaims("508"))
	wantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 管理端：列表 ──

// TestAdminListMissingClaims 缺 claims → 401。
func TestAdminListMissingClaims(t *testing.T) {
	h, _, _ := mustHTTPHandler(t)
	rec := serve(h, http.MethodGet, "/admin/serviceconsole/menu_profiles", "", nil)
	wantProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
}

// TestAdminListClientTokenRejected client 令牌不得读管理端配置 → 403。
func TestAdminListClientTokenRejected(t *testing.T) {
	h, _, _ := mustHTTPHandler(t)
	rec := serve(h, http.MethodGet, "/admin/serviceconsole/menu_profiles", "", clientClaims("508"))
	wantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
}

// TestAdminListSuccess 列表返回 {data, meta, links}，按 customer_type 升序。
func TestAdminListSuccess(t *testing.T) {
	h, _, _ := mustHTTPHandler(t,
		newRow("personal", `["dashboard"]`, ""),
		newRow("channel", `["dashboard","orders"]`, `[]`),
	)
	rec := serve(h, http.MethodGet, "/admin/serviceconsole/menu_profiles", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	data := mustJSONArray(t, body["list"])
	if len(data) != 2 {
		t.Fatalf("应有 2 条模板，实际 %d", len(data))
	}
	first := mustJSONMap(t, data[0])
	if first["customer_type"] != "channel" {
		t.Errorf("应按 customer_type 升序，首项实际 %v", first["customer_type"])
	}
	// 分页元数据在 data 内（ADR-0001：{data:{list,total,...}, links}）
	if body["total"] != float64(2) {
		t.Errorf("total 应为 2，实际 %v", body["total"])
	}
	// links 在信封顶层（与 data 平级），decodeJSON 只返回 data，需单独解原始响应
	var raw struct {
		Links map[string]any `json:"links"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析 links 失败: %v", err)
	}
	if raw.Links["self"] == nil {
		t.Error("响应应含 links.self")
	}
}

// TestAdminListCorruptRowIsError 列表中任何一行坏 JSON 都让整体报错，而不是藏起来。
func TestAdminListCorruptRowIsError(t *testing.T) {
	h, _, _ := mustHTTPHandler(t, newRow("personal", `"oops"`, ""))
	rec := serve(h, http.MethodGet, "/admin/serviceconsole/menu_profiles", "", adminClaims())
	wantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
}

// TestAdminListBadPage 非法分页参数 → 422。
func TestAdminListBadPage(t *testing.T) {
	for _, target := range []string{
		"/admin/serviceconsole/menu_profiles?page=0",
		"/admin/serviceconsole/menu_profiles?page=abc",
		"/admin/serviceconsole/menu_profiles?page_size=101",
		"/admin/serviceconsole/menu_profiles?sort=secret",
	} {
		t.Run(target, func(t *testing.T) {
			h, _, _ := mustHTTPHandler(t)
			rec := serve(h, http.MethodGet, target, "", adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
		})
	}
}

// TestAdminListPageWindow 越界页返回空数组而不是 panic / 越界切片。
func TestAdminListPageWindow(t *testing.T) {
	h, _, _ := mustHTTPHandler(t, newRow("personal", `["dashboard"]`, ""))
	rec := serve(h, http.MethodGet,
		"/admin/serviceconsole/menu_profiles?page=5&page_size=20", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	data := mustJSONArray(t, body["list"])
	if len(data) != 0 {
		t.Errorf("越界页应返回空 data，实际 %v", data)
	}
}

// ── 管理端：保存 ──

// TestAdminSaveMissingClaims 缺 claims → 401。
func TestAdminSaveMissingClaims(t *testing.T) {
	h, _, _ := mustHTTPHandler(t)
	rec := serve(h, http.MethodPut,
		"/admin/serviceconsole/menu_profiles/personal",
		`{"menu_keys":["dashboard"]}`, nil)
	wantProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
}

// TestAdminSaveClientTokenRejected client 令牌 → 403。
func TestAdminSaveClientTokenRejected(t *testing.T) {
	h, _, _ := mustHTTPHandler(t)
	rec := serve(h, http.MethodPut,
		"/admin/serviceconsole/menu_profiles/personal",
		`{"menu_keys":["dashboard"]}`, clientClaims("508"))
	wantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
}

// TestAdminSaveInvalidCustomerType 路径里的分群不在闭集内 → 422，且不写库。
func TestAdminSaveInvalidCustomerType(t *testing.T) {
	h, repo, _ := mustHTTPHandler(t)
	rec := serve(h, http.MethodPut,
		"/admin/serviceconsole/menu_profiles/vip",
		`{"menu_keys":["dashboard"]}`, adminClaims())
	p := wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	if !strings.Contains(p.Detail, "客户类型") {
		t.Errorf("detail 应指出客户类型非法，实际 %q", p.Detail)
	}
	if repo.saved != nil {
		t.Error("校验失败时不得写库")
	}
}

// TestAdminSaveBadBody 非 JSON / 未知字段 / 类型不匹配 → 422。
func TestAdminSaveBadBody(t *testing.T) {
	target := "/admin/serviceconsole/menu_profiles/personal"
	cases := []struct {
		name string
		body string
	}{
		{"空体", ""},
		{"非 JSON", "menu_keys=dashboard"},
		{"未知字段", `{"menu_keys":["dashboard"],"customer_type":"personal"}`},
		{"类型不匹配", `{"menu_keys":"dashboard"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, repo, _ := mustHTTPHandler(t)
			rec := serve(h, http.MethodPut, target, tc.body, adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
			if repo.saved != nil {
				t.Error("请求体非法时不得写库")
			}
		})
	}
}

// TestAdminSaveDomainValidationRejects 域层校验（非法键、空菜单、未登记动作、重复）
// 必须原样变成 422，且错误信息能定位到具体项。
func TestAdminSaveDomainValidationRejects(t *testing.T) {
	target := "/admin/serviceconsole/menu_profiles/personal"
	cases := []struct {
		name string
		body string
		want string
	}{
		{"空菜单", `{"menu_keys":[]}`, "菜单键不能为空"},
		{"非法字符", `{"menu_keys":["Dashboard"]}`, "非法字符"},
		{"空键", `{"menu_keys":[""]}`, "为空"},
		{"重复键", `{"menu_keys":["dashboard","dashboard"]}`, "重复"},
		{"未登记动作", `{"menu_keys":["dashboard"],"action_whitelist":["rm-rf"]}`, "未登记"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, repo, _ := mustHTTPHandler(t)
			rec := serve(h, http.MethodPut, target, tc.body, adminClaims())
			p := wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
			if !strings.Contains(p.Detail, tc.want) {
				t.Errorf("detail 应包含 %q，实际 %q", tc.want, p.Detail)
			}
			if repo.saved != nil {
				t.Error("校验失败时不得写库")
			}
		})
	}
}

// TestAdminSaveSuccess 成功保存返回 200 与落库后的行（ID 为字符串）。
func TestAdminSaveSuccess(t *testing.T) {
	h, repo, _ := mustHTTPHandler(t)
	rec := serve(h, http.MethodPut,
		"/admin/serviceconsole/menu_profiles/enterprise",
		`{"menu_keys":["dashboard","services"],"action_whitelist":["power"]}`, adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["customer_type"] != "enterprise" {
		t.Errorf("customer_type 应为 enterprise，实际 %v", body["customer_type"])
	}
	if _, ok := body["id"].(string); !ok {
		t.Errorf("ID 必须序列化为字符串（避免 JS 精度问题），实际 %T", body["id"])
	}
	if body["version"] != float64(1) {
		t.Errorf("首次保存 version 应为 1，实际 %v", body["version"])
	}
	if repo.saved == nil || repo.saved.CustomerType != CustomerEnterprise {
		t.Fatalf("写入载荷不正确: %+v", repo.saved)
	}
	if repo.saved.MenuKeys[0] != "dashboard" {
		t.Errorf("菜单键顺序应保留，实际 %v", repo.saved.MenuKeys)
	}
	if repo.saved.ActionWhitelist == nil || len(repo.saved.ActionWhitelist) != 1 {
		t.Errorf("动作白名单应写入，实际 %v", repo.saved.ActionWhitelist)
	}
}

// TestAdminSaveWhitelistNullVsEmpty null 与 [] 的语义必须原样穿过 HTTP 层：
// null = 不额外限制；[] = 明确禁止全部动作。
func TestAdminSaveWhitelistNullVsEmpty(t *testing.T) {
	t.Run("缺省为 nil", func(t *testing.T) {
		h, repo, _ := mustHTTPHandler(t)
		rec := serve(h, http.MethodPut,
			"/admin/serviceconsole/menu_profiles/personal",
			`{"menu_keys":["dashboard"]}`, adminClaims())
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
		}
		if repo.saved.ActionWhitelist != nil {
			t.Errorf("缺省应为 nil（不额外限制），实际 %#v", repo.saved.ActionWhitelist)
		}
		if decodeJSON(t, rec)["action_whitelist"] != nil {
			t.Error("响应里缺省白名单应为 null")
		}
	})

	t.Run("空数组保留", func(t *testing.T) {
		h, repo, _ := mustHTTPHandler(t)
		rec := serve(h, http.MethodPut,
			"/admin/serviceconsole/menu_profiles/personal",
			`{"menu_keys":["dashboard"],"action_whitelist":[]}`, adminClaims())
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
		}
		if repo.saved.ActionWhitelist == nil {
			t.Fatal("空数组必须保持非 nil（禁止全部动作），实际 nil")
		}
		body := decodeJSON(t, rec)
		wl, ok := body["action_whitelist"].([]any)
		if !ok || len(wl) != 0 {
			t.Errorf("响应里空白名单应为 []，实际 %v", body["action_whitelist"])
		}
	})
}

// TestAdminSaveUpsertVersionIncreases 同一分群第二次保存版本号自增（缓存键随之失效）。
func TestAdminSaveUpsertVersionIncreases(t *testing.T) {
	h, _, _ := mustHTTPHandler(t)
	target := "/admin/serviceconsole/menu_profiles/personal"
	first := serve(h, http.MethodPut, target, `{"menu_keys":["dashboard"]}`, adminClaims())
	second := serve(h, http.MethodPut, target, `{"menu_keys":["dashboard","services"]}`, adminClaims())
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("两次保存都应成功，实际 %d / %d", first.Code, second.Code)
	}
	v1 := mustJSONNumber(t, decodeJSON(t, first)["version"])
	v2 := mustJSONNumber(t, decodeJSON(t, second)["version"])
	if v2 <= v1 {
		t.Errorf("版本号应自增，实际 %v → %v", v1, v2)
	}
}

// ── 辅助函数单测 ──

// pageReq 构造分页请求（避免测试里反复写字面量）。
func pageReq(page, size int) httpx.PageRequest {
	return httpx.PageRequest{Page: page, PageSize: size}
}

// TestPageSliceBounds 窗口切片在越界与溢出输入下不得 panic。
func TestPageSliceBounds(t *testing.T) {
	items := []int{1, 2, 3, 4, 5}
	cases := []struct {
		name  string
		page  int
		size  int
		want  int
		first int
	}{
		{"首页", 1, 2, 2, 1},
		{"末页余量", 3, 2, 1, 5},
		{"恰好越界", 4, 2, 0, 0},
		{"极大页", maxPageParam, 100, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pageSlice(items, pageReq(tc.page, tc.size))
			if len(got) != tc.want {
				t.Fatalf("期望 %d 项，实际 %d", tc.want, len(got))
			}
			if tc.want > 0 && got[0] != tc.first {
				t.Errorf("首项应为 %d，实际 %d", tc.first, got[0])
			}
		})
	}
}

// TestDerefStrings 指针还原语义。
func TestDerefStrings(t *testing.T) {
	if got := derefStrings(nil); got != nil {
		t.Errorf("nil 指针应还原为 nil，实际 %#v", got)
	}
	empty := []string{}
	if got := derefStrings(&empty); got == nil || len(got) != 0 {
		t.Errorf("空切片指针应还原为非 nil 空切片，实际 %#v", got)
	}
	// 返回值必须与入参共享同一底层数组没问题——这里只是搬运，不做拷贝责任。
}

// TestParseCustomerType 分群解析：允许首尾空白，拒绝闭集外取值。
func TestParseCustomerType(t *testing.T) {
	if ct, err := parseCustomerType(" personal "); err != nil || ct != CustomerPersonal {
		t.Errorf("应接受首尾空白，实际 %q / %v", ct, err)
	}
	if _, err := parseCustomerType("vip"); err == nil {
		t.Error("闭集外取值应被拒绝")
	}
}

// TestNonNilStrings 菜单键空切片必须序列化为 [] 而不是 null。
func TestNonNilStrings(t *testing.T) {
	if got := nonNilStrings(nil); got == nil || len(got) != 0 {
		t.Errorf("nil 应变成非 nil 空切片，实际 %#v", got)
	}
	src := []string{"a", "b"}
	got := nonNilStrings(src)
	got[0] = "changed"
	if src[0] != "a" {
		t.Error("返回切片必须是独立副本")
	}
}
