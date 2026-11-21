package plugin

// HTTP 层单测：路由装配、鉴权与审计主体、请求解析的拒绝路径、
// 错误映射与 DTO 形状。用 httptest + 领域替身驱动，不连数据库。
//
// 重点边界：
//   - 缺 claims → 401、client 令牌 → 403、主体非法 → 403（不回退 0）；
//   - 非分页清单必须是 `{data:[...]}`（**不套**分页信封）；
//   - 分页必须是 `{data:{list,...}, links:{...}}` 且 links 与 data 平级；
//   - 凭据字段提交 → 422 且响应里点名字段；
//   - 单启用域冲突 → 409（不是 422）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// errRepoDown 是本文件所有「依赖故障」用例共用的仓储错误。
//
// 断言点不只是「返回 500」，还包括「响应体不得出现它的原文」：
// 内部错误只进日志，不回给客户端。
var errRepoDown = errors.New("db down: SELECT ... 连接被重置")

const (
	testPluginsPath     = "/admin/integration_plugins"
	testProblemJSONType = "application/problem+json"
	testAdminSubject    = "42"
)

// claimsCtxKey 是测试里注入 claims 的 context key。
type claimsCtxKey struct{}

func claimsFromCtx(ctx context.Context) (*authz.Claims, bool) {
	c, ok := ctx.Value(claimsCtxKey{}).(*authz.Claims)
	return c, ok
}

// withClaims 把 claims 注入请求 context。
func withClaims(r *http.Request, c *authz.Claims) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), claimsCtxKey{}, c))
}

// adminClaims 返回一个合法的管理端 claims。
func adminClaims() *authz.Claims {
	return &authz.Claims{Subject: testAdminSubject, Type: authz.TypAdmin}
}

// handlerFixture 是被测 handler + 其依赖。
type handlerFixture struct {
	handler *Handler
	repo    *fakeRepo
	writer  *fakeWriter
	svc     *Service
	tasks   *fakeTasks
}

// newFixture 构造被测 handler；plugins/configs 决定仓储内容。
func newFixture(t *testing.T, plugins []Plugin, configs map[uint64]*Config) *handlerFixture {
	t.Helper()
	return newTaskFixture(t, plugins, configs, nil)
}

// newTaskFixture 构造带后台任务能力的 handler。
//
// tasks 为 nil 时**不注入** Tasks（模拟任务能力未装配的环境），
// 用于验证升级/扫描在缺能力时的 500 出口。
func newTaskFixture(t *testing.T, plugins []Plugin, configs map[uint64]*Config, tasks *fakeTasks) *handlerFixture {
	t.Helper()
	repo := newFakeRepo()
	repo.plugins = plugins
	if configs != nil {
		repo.configs = configs
	}
	writer := &fakeWriter{repo: repo}
	var opts []Option
	if tasks != nil {
		opts = append(opts, WithTasks(tasks))
	}
	svc, err := NewService(repo, writer, opts...)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	fixed := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	svc.clock = func() time.Time { return fixed }
	// 同步执行：断言「受理后任务已推进」时不需要 sleep。
	svc.dispatch = func(fn func()) { fn() }

	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: claimsFromCtx})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return &handlerFixture{handler: h, repo: repo, writer: writer, svc: svc, tasks: tasks}
}

// do 发一个请求；claims 为 nil 表示不带身份。
func (f *handlerFixture) do(t *testing.T, method, path, body string, claims *authz.Claims) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if claims != nil {
		req = withClaims(req, claims)
	}
	rec := httptest.NewRecorder()
	f.handler.Routes().ServeHTTP(rec, req)
	return rec
}

// decodeProblem 解出 problem+json。
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 失败: %v\nbody=%s", err, rec.Body.String())
	}
	return p
}

// ── 构造 ────────────────────────────────────────────────────────────────

// TestNewHandlerFailClosed 任一依赖缺失必须拒绝构造。
func TestNewHandlerFailClosed(t *testing.T) {
	svc, err := NewService(newFakeRepo(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewHandler(Deps{ClaimsFrom: claimsFromCtx}); err == nil {
		t.Fatal("nil Service 应拒绝构造")
	}
	if _, err := NewHandler(Deps{Service: svc}); err == nil {
		t.Fatal("nil ClaimsFrom 应拒绝构造")
	}
}

// TestMountRegistersAllEndpoints 本批 7 条路径必须全部注册。
//
// 升级与扫描在未装配任务能力时也**注册**（由服务层返回 500）：
// 路径在契约里已声明，404 会让客户端以为端点不存在而放弃。
func TestMountRegistersAllEndpoints(t *testing.T) {
	f := newFixture(t, nil, nil)
	r := f.handler.Routes()

	registered := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		registered[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	want := []string{
		"GET /admin/integration_plugins",
		"GET /admin/integration_plugins/{id}/config",
		"PUT /admin/integration_plugins/{id}/config",
		"PUT /admin/integration_plugins/{id}/status",
		"GET /admin/integration_plugins/{id}/runtime_logs",
		"POST /admin/integration_plugins/{id}/upgrade",
		"POST /admin/integration_plugins/{id}/scans",
	}
	for _, k := range want {
		if !registered[k] {
			t.Errorf("缺少路由 %s", k)
		}
	}
}

// ── 鉴权 ────────────────────────────────────────────────────────────────

// TestReadRequiresAdminClaims 缺 claims → 401，client 令牌 → 403。
func TestReadRequiresAdminClaims(t *testing.T) {
	f := newFixture(t, nil, nil)

	rec := f.do(t, http.MethodGet, testPluginsPath, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("缺 claims 应 401，实际 %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != testProblemJSONType {
		t.Fatalf("错误应为 problem+json，实际 %q", ct)
	}

	rec = f.do(t, http.MethodGet, testPluginsPath, "", &authz.Claims{Subject: "1", Type: authz.TypClient})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("client 令牌应 403，实际 %d", rec.Code)
	}
}

// TestWriteRejectsNonNumericSubject 主体不是数字 → 403，且不得写库。
func TestWriteRejectsNonNumericSubject(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled}}, nil)

	rec := f.do(t, http.MethodPut, testPluginsPath+"/1/status", `{"enabled":true}`,
		&authz.Claims{Subject: "admin-x", Type: authz.TypAdmin})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("主体非法应 403，实际 %d", rec.Code)
	}
	if f.writer.updated != nil {
		t.Fatal("主体非法时不得写库（否则审计主体为 0）")
	}
}

// TestReadEndpointsAllRequireAdmin 三条读端点都必须校验身份。
func TestReadEndpointsAllRequireAdmin(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil)
	paths := []string{
		testPluginsPath,
		testPluginsPath + "/1/config",
		testPluginsPath + "/1/runtime_logs",
	}
	for _, p := range paths {
		rec := f.do(t, http.MethodGet, p, "", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s 缺 claims 应 401，实际 %d", p, rec.Code)
		}
	}
}

// ── 清单 ────────────────────────────────────────────────────────────────

// TestListReturnsDataArray 清单是**非分页**的 `{data:[...]}`。
func TestListReturnsDataArray(t *testing.T) {
	updated := time.Date(2026, 11, 20, 8, 30, 0, 0, time.UTC)
	hash := "abc123"
	f := newFixture(t, []Plugin{{
		ID: 7, Domain: DomainSMS, Slug: "aliyun", Code: "sms-aliyun",
		Name: "阿里云短信", Version: "1.2.0", ManifestHash: &hash,
		Capabilities: []string{"send", "template"},
		Status:       StatusEnabled, UpdatedAt: updated,
	}}, map[uint64]*Config{
		7: {PluginID: 7, Values: map[string]any{"region": "cn-hangzhou"}},
	})

	rec := f.do(t, http.MethodGet, testPluginsPath, "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}

	var env struct {
		Code int `json:"code"`
		Data struct {
			Data []integrationPluginDTO `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析失败: %v\nbody=%s", err, rec.Body.String())
	}
	if len(env.Data.Data) != 1 {
		t.Fatalf("期望 1 条，实际 %d（body=%s）", len(env.Data.Data), rec.Body.String())
	}
	got := env.Data.Data[0]
	if got.ID != "7" {
		t.Fatalf("ID 应为字符串 \"7\"，实际 %q", got.ID)
	}
	if got.Code != "sms-aliyun" {
		t.Fatalf("code 应取 plugin_key，实际 %q", got.Code)
	}
	if !got.Installed || !got.Enabled {
		t.Fatalf("installed/enabled 映射错误: %+v", got)
	}
	if !got.ConfigConfigured {
		t.Fatal("有配置值时 config_configured 应为 true")
	}
	if got.ManifestHash != hash {
		t.Fatalf("manifest_hash 映射错误: %q", got.ManifestHash)
	}
	if got.UpdatedAt != "2026-11-20T08:30:00Z" {
		t.Fatalf("updated_at 应为 RFC3339 UTC，实际 %q", got.UpdatedAt)
	}
}

// TestListWithoutDataReturnsEmptyArray 空清单必须序列化成 `[]` 而不是 null。
func TestListWithoutDataReturnsEmptyArray(t *testing.T) {
	f := newFixture(t, nil, nil)
	rec := f.do(t, http.MethodGet, testPluginsPath, "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	body := strings.TrimSpace(rec.Body.String())
	// 信封：{"code":0,"message":"ok","data":{"data":[]}}
	if !strings.Contains(body, `"data":[]`) {
		t.Fatalf("空清单应为 []，实际 %s", body)
	}
}

// TestListFiltersByDomain domain 透传到服务层；非法域返回 422。
func TestListFiltersByDomain(t *testing.T) {
	f := newFixture(t, []Plugin{
		{ID: 1, Domain: DomainSMS, Slug: "a"},
		{ID: 2, Domain: DomainMail, Slug: "b"},
	}, nil)

	rec := f.do(t, http.MethodGet, testPluginsPath+"?domain=sms", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var env struct {
		Data struct {
			Data []integrationPluginDTO `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Data.Data) != 1 || env.Data.Data[0].ID != "1" {
		t.Fatalf("domain 过滤未生效: %+v", env.Data.Data)
	}

	rec = f.do(t, http.MethodGet, testPluginsPath+"?domain=billing", "", adminClaims())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法域应 422，实际 %d", rec.Code)
	}
}

// ── 配置读 ──────────────────────────────────────────────────────────────

// TestReadEndpointsRejectClientToken 三条读端点都必须拒绝客户端令牌（403）。
//
// 与 TestReadEndpointsAllRequireAdmin 配对：那条只证明「缺 claims → 401」，
// 证明不了「已认证但端别不对」。少这一条时，若某个读端点误用了
// `claims(ctx)` 而不调 `authz.RequireType`，客户端令牌就能读到插件清单与
// 配置表单定义——测试仍会全绿。
func TestReadEndpointsRejectClientToken(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil)
	client := &authz.Claims{Subject: "7", Type: authz.TypClient}

	for _, p := range []string{
		testPluginsPath,
		testPluginsPath + "/1/config",
		testPluginsPath + "/1/runtime_logs",
	} {
		rec := f.do(t, http.MethodGet, p, "", client)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s client 令牌应 403，实际 %d（body=%s）", p, rec.Code, rec.Body.String())
		}
	}
}

// TestGetConfigReturnsFields 凭据字段无预览，非敏感字段有明文。
func TestGetConfigReturnsFields(t *testing.T) {
	f := newFixture(t, []Plugin{{
		ID: 3, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t,
			map[string]any{"key": "api_url", "title": "接口地址"},
			map[string]any{"key": "api_key", "title": "密钥", "secret": true},
		),
	}}, map[uint64]*Config{
		3: {
			PluginID:         3,
			Values:           map[string]any{"api_url": "https://api.example.com"},
			SecretConfigured: map[string]bool{"api_key": true},
		},
	})

	rec := f.do(t, http.MethodGet, testPluginsPath+"/3/config", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Data pluginConfigDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if env.Data.PluginID != "3" {
		t.Fatalf("plugin_id = %q", env.Data.PluginID)
	}
	if len(env.Data.Fields) != 2 {
		t.Fatalf("字段数 = %d", len(env.Data.Fields))
	}
	if !env.Data.Fields[0].Configured || env.Data.Fields[0].ValuePreview == nil {
		t.Fatalf("非敏感字段应有预览: %+v", env.Data.Fields[0])
	}
	if env.Data.Fields[1].ValuePreview != nil {
		t.Fatalf("凭据字段不得有预览: %+v", env.Data.Fields[1])
	}
	// 响应体本身不得出现凭据原文（双保险：即便模型里误加了字段，这里也会红）。
	if strings.Contains(rec.Body.String(), "s3cret") {
		t.Fatal("响应体出现了凭据原文")
	}
}

// TestGetConfigNotFound 不存在 → 404。
func TestGetConfigEndpointNotFound(t *testing.T) {
	f := newFixture(t, nil, nil)
	rec := f.do(t, http.MethodGet, testPluginsPath+"/999/config", "", adminClaims())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Status != http.StatusNotFound {
		t.Fatalf("problem.status = %d", p.Status)
	}
}

// TestGetConfigRejectsBadID 非数字 ID → 422。
func TestGetConfigRejectsBadID(t *testing.T) {
	f := newFixture(t, nil, nil)
	for _, id := range []string{"abc", "0", "-1"} {
		rec := f.do(t, http.MethodGet, testPluginsPath+"/"+id+"/config", "", adminClaims())
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("ID=%q 应 422，实际 %d", id, rec.Code)
		}
	}
}

// ── 配置写 ──────────────────────────────────────────────────────────────

// TestUpdateConfigRejectsSecret 凭据字段 → 422，正文点名字段。
func TestUpdateConfigRejectsSecret(t *testing.T) {
	f := newFixture(t, []Plugin{{
		ID: 3, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t,
			map[string]any{"key": "api_url", "title": "地址"},
			map[string]any{"key": "api_key", "title": "密钥", "secret": true},
		),
	}}, nil)

	rec := f.do(t, http.MethodPut, testPluginsPath+"/3/config",
		`{"values":{"api_key":"leaked","api_url":"https://x"}}`, adminClaims())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "leaked") {
		t.Fatal("错误响应不得回显凭据原文")
	}
	if p := decodeProblem(t, rec); !strings.Contains(p.Detail, "api_key") {
		t.Fatalf("detail 应点名被拒字段，实际 %q", p.Detail)
	}
	if f.writer.saved != nil {
		t.Fatal("被拒的提交不得写库")
	}
}

// TestUpdateConfigSuccess 只写非敏感字段并回读。
func TestUpdateConfigSuccess(t *testing.T) {
	f := newFixture(t, []Plugin{{
		ID: 3, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url", "title": "地址"}),
	}}, nil)

	rec := f.do(t, http.MethodPut, testPluginsPath+"/3/config",
		`{"values":{"api_url":"https://new.example.com"}}`, adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Data pluginConfigDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Data.Fields) != 1 || !env.Data.Fields[0].Configured {
		t.Fatalf("回读应显示已配置: %+v", env.Data.Fields)
	}
	if f.writer.saved == nil || f.writer.saved.actorID != 42 {
		t.Fatalf("写入应记录操作人 42，实际 %+v", f.writer.saved)
	}
}

// TestUpdateConfigBodyValidation 请求体各种不合法形态。
func TestUpdateConfigBodyValidation(t *testing.T) {
	f := newFixture(t, []Plugin{{
		ID: 3, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}, nil)

	cases := []struct {
		name string
		body string
		want int
	}{
		{"空 body", "", http.StatusUnprocessableEntity},
		{"非法 JSON", `{`, http.StatusUnprocessableEntity},
		{"缺 values", `{}`, http.StatusUnprocessableEntity},
		{"values 为 null", `{"values":null}`, http.StatusUnprocessableEntity},
		{"values 不是对象", `{"values":[]}`, http.StatusUnprocessableEntity},
		{"未知顶层字段", `{"values":{},"extra":1}`, http.StatusUnprocessableEntity},
		{"多余 JSON", `{"values":{}}{"values":{}}`, http.StatusUnprocessableEntity},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := f.do(t, http.MethodPut, testPluginsPath+"/3/config", c.body, adminClaims())
			if rec.Code != c.want {
				t.Fatalf("状态码 = %d，期望 %d（body=%s）", rec.Code, c.want, rec.Body.String())
			}
		})
	}
	if f.writer.saved != nil {
		t.Fatal("全部用例都不应写库")
	}
}

// TestUpdateConfigEmptyObjectIsValid 空对象是合法的「清空」操作。
func TestUpdateConfigEmptyObjectIsValid(t *testing.T) {
	f := newFixture(t, []Plugin{{
		ID: 3, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}, map[uint64]*Config{3: {PluginID: 3, Values: map[string]any{"api_url": "old"}}})

	rec := f.do(t, http.MethodPut, testPluginsPath+"/3/config", `{"values":{}}`, adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("空对象应合法，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateConfigEndpointNotFound 插件不存在 → 404，且不得写库。
//
// 服务层已有 TestUpdateConfigNotFound 覆盖这条路径，但那是**服务层**断言：
// 它证明不了 HTTP 出口会把 ErrNotFound 渲染成 404（而不是 500），
// 也证明不了拒绝发生在写库之前。写端点的 404 与读端点的 404 是两条独立出口。
func TestUpdateConfigEndpointNotFound(t *testing.T) {
	f := newFixture(t, nil, nil)

	rec := f.do(t, http.MethodPut, testPluginsPath+"/999/config",
		`{"values":{"api_url":"https://x"}}`, adminClaims())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTNotFound {
		t.Fatalf("错误码 = %q，期望 %q", p.Code, errs.CodePLTNotFound)
	}
	if f.writer.saved != nil {
		t.Fatal("插件不存在时不得写库")
	}
}

// ── 状态写 ──────────────────────────────────────────────────────────────

// TestUpdateStatusNoContent 成功返回 204 且无 body。
func TestUpdateStatusNoContent(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled}}, nil)

	rec := f.do(t, http.MethodPut, testPluginsPath+"/1/status", `{"enabled":true}`, adminClaims())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("期望 204，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 不应有 body，实际 %s", rec.Body.String())
	}
	if f.writer.updated == nil || f.writer.updated.status != StatusEnabled {
		t.Fatalf("应写启用状态，实际 %+v", f.writer.updated)
	}
}

// TestUpdateStatusConflictReturns409 单启用域冲突 → 409（不是 422）。
func TestUpdateStatusConflictReturns409(t *testing.T) {
	f := newFixture(t, []Plugin{
		{ID: 1, Domain: DomainCaptcha, Slug: "geetest", Name: "极验", Status: StatusEnabled},
		{ID: 2, Domain: DomainCaptcha, Slug: "turnstile", Name: "Turnstile", Status: StatusDisabled},
	}, nil)

	rec := f.do(t, http.MethodPut, testPluginsPath+"/2/status", `{"enabled":true}`, adminClaims())
	if rec.Code != http.StatusConflict {
		t.Fatalf("期望 409，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	p := decodeProblem(t, rec)
	if p.Code != CodePLGDomainConflict {
		t.Fatalf("错误码 = %q，期望 %q", p.Code, CodePLGDomainConflict)
	}
	if !strings.Contains(p.Detail, "极验") {
		t.Fatalf("detail 应点名冲突插件，实际 %q", p.Detail)
	}
	if f.writer.updated != nil {
		t.Fatal("冲突时不得写库")
	}
}

// TestUpdateStatusBodyValidation enabled 缺失或非布尔 → 422。
func TestUpdateStatusBodyValidation(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled}}, nil)

	for _, body := range []string{`{}`, `{"enabled":null}`, `{"enabled":"yes"}`, `{"enabled":1}`, `{"enabled":true,"x":1}`} {
		rec := f.do(t, http.MethodPut, testPluginsPath+"/1/status", body, adminClaims())
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("body=%s 应 422，实际 %d（%s）", body, rec.Code, rec.Body.String())
		}
	}
	if f.writer.updated != nil {
		t.Fatal("非法请求不得写库")
	}
}

// TestUpdateStatusNotFound → 404。
func TestUpdateStatusEndpointNotFound(t *testing.T) {
	f := newFixture(t, nil, nil)
	rec := f.do(t, http.MethodPut, testPluginsPath+"/999/status", `{"enabled":true}`, adminClaims())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d", rec.Code)
	}
}

// TestUpdateStatusIdempotentStillNoContent 重复启用仍是 204（幂等）。
func TestUpdateStatusIdempotentStillNoContent(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusEnabled}}, nil)
	rec := f.do(t, http.MethodPut, testPluginsPath+"/1/status", `{"enabled":true}`, adminClaims())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("幂等重放应 204，实际 %d", rec.Code)
	}
}

// ── 运行时日志 ──────────────────────────────────────────────────────────

// TestRuntimeLogsPaged 分页信封形状：data.list + links 与 data 平级。
func TestRuntimeLogsPaged(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 5, Domain: DomainSMS, Slug: "a"}}, nil)
	dur := int32(120)
	errMsg := "timeout after 30s"
	f.repo.logs[5] = []RuntimeLog{
		{
			ID: 11, Task: "send", Status: LogStatusOK, DurationMs: &dur,
			RequestMeta: json.RawMessage(`{"to":"138****5678"}`),
			CreatedAt:   time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC),
		},
		{
			ID: 10, Task: "send", Status: LogStatusFailed, Error: &errMsg,
			CreatedAt: time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC),
		},
	}

	rec := f.do(t, http.MethodGet, testPluginsPath+"/5/runtime_logs?page=1&page_size=1", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d body=%s", rec.Code, rec.Body.String())
	}

	var env struct {
		Code int `json:"code"`
		Data struct {
			List []pluginRuntimeLogDTO `json:"list"`
			// 分页元数据字段名必须是 snake_case。
			Total      int64 `json:"total"`
			Page       int   `json:"page"`
			PageSize   int   `json:"page_size"`
			TotalPages int   `json:"total_pages"`
		} `json:"data"`
		Links struct {
			Self string  `json:"self"`
			Next *string `json:"next"`
			Prev *string `json:"prev"`
		} `json:"links"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析失败: %v\nbody=%s", err, rec.Body.String())
	}
	if len(env.Data.List) != 1 {
		t.Fatalf("第一页应有 1 条，实际 %d", len(env.Data.List))
	}
	if env.Data.Total != 2 || env.Data.TotalPages != 2 || env.Data.PageSize != 1 {
		t.Fatalf("分页元数据错误: %+v", env.Data)
	}
	if env.Links.Next == nil {
		t.Fatal("第一页应有 next 链接")
	}
	row := env.Data.List[0]
	if row.ID != "11" || row.Task != "send" || row.Status != "ok" {
		t.Fatalf("日志映射错误: %+v", row)
	}
	if row.DurationMs == nil || *row.DurationMs != 120 {
		t.Fatalf("duration_ms 映射错误: %+v", row.DurationMs)
	}
	if row.RequestDigest == "" {
		t.Fatal("应有 request_digest")
	}
	if strings.Contains(rec.Body.String(), "138****5678") {
		t.Fatal("响应体不得包含入参原文（只应给摘要）")
	}
}

// TestRuntimeLogsRejectsBadStatus 非法 status → 422。
func TestRuntimeLogsRejectsBadStatus(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 5, Domain: DomainSMS, Slug: "a"}}, nil)
	rec := f.do(t, http.MethodGet, testPluginsPath+"/5/runtime_logs?status=success", "", adminClaims())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status=success 是库里的历史值，但契约枚举是 ok/failed/timeout，应 422；实际 %d", rec.Code)
	}
}

// TestRuntimeLogsAcceptsContractStatuses 三个契约枚举都要能筛选。
func TestRuntimeLogsAcceptsContractStatuses(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 5, Domain: DomainSMS, Slug: "a"}}, nil)
	for _, s := range []string{"ok", "failed", "timeout"} {
		rec := f.do(t, http.MethodGet, testPluginsPath+"/5/runtime_logs?status="+s, "", adminClaims())
		if rec.Code != http.StatusOK {
			t.Errorf("status=%s 应 200，实际 %d（%s）", s, rec.Code, rec.Body.String())
		}
	}
}

// TestRuntimeLogsRejectsBadPaging 分页参数越界 → 422。
func TestRuntimeLogsRejectsBadPaging(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 5, Domain: DomainSMS, Slug: "a"}}, nil)
	for _, q := range []string{"page=0", "page=-1", "page_size=0", "page_size=101", "page=abc"} {
		rec := f.do(t, http.MethodGet, testPluginsPath+"/5/runtime_logs?"+q, "", adminClaims())
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422，实际 %d", q, rec.Code)
		}
	}
}

// TestRuntimeLogsRejectsSort 契约没有 sort 参数，排序是写死的降序。
//
// 放行 `sort=created_at` 会让客户端以为升序生效而实际拿到降序——
// 静默给错顺序比 422 难查得多，因此必须拒绝。
func TestRuntimeLogsRejectsSort(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 5, Domain: DomainSMS, Slug: "a"}}, nil)
	for _, q := range []string{"sort=created_at", "sort=-created_at", "sort=id"} {
		rec := f.do(t, http.MethodGet, testPluginsPath+"/5/runtime_logs?"+q, "", adminClaims())
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422（契约无 sort 参数），实际 %d", q, rec.Code)
		}
	}
}

// TestRuntimeLogsPluginNotFound → 404。
func TestRuntimeLogsPluginNotFound(t *testing.T) {
	f := newFixture(t, nil, nil)
	rec := f.do(t, http.MethodGet, testPluginsPath+"/999/runtime_logs", "", adminClaims())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d", rec.Code)
	}
}

// ── 依赖故障（HTTP 出口） ────────────────────────────────────────────────
//
// 上面各节验证了 401/403/404/409/422，但没有一条验证「仓储/DB 故障」的出口：
// 服务层把 DB 错误包成普通 error，HTTP 层必须归一为 500 PLT_INTERNAL，
// 且**不得**把内部错误原文（SQL、表名、连接串）写进响应体。
// 漏测这一类的后果是把故障渲染成 404（「插件不存在」），运营会以为资源被删。

// TestReadEndpointsInternalErrorOnRepoFailure 三条读端点的仓储故障都归一为 500。
func TestReadEndpointsInternalErrorOnRepoFailure(t *testing.T) {
	cases := []struct {
		name string
		path string
		prep func(f *handlerFixture)
	}{
		{"list", testPluginsPath, func(f *handlerFixture) { f.repo.listErr = errRepoDown }},
		{"config", testPluginsPath + "/1/config", func(f *handlerFixture) { f.repo.confErr = errRepoDown }},
		{"runtime_logs", testPluginsPath + "/1/runtime_logs", func(f *handlerFixture) { f.repo.countErr = errRepoDown }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil)
			c.prep(f)
			rec := f.do(t, http.MethodGet, c.path, "", adminClaims())
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("仓储故障应 500，实际 %d body=%s", rec.Code, rec.Body.String())
			}
			p := decodeProblem(t, rec)
			if p.Code != errs.CodePLTInternal {
				t.Fatalf("错误码 = %q，期望 %q", p.Code, errs.CodePLTInternal)
			}
			// 内部原因只进日志：响应体不得出现仓储错误原文。
			if strings.Contains(rec.Body.String(), errRepoDown.Error()) {
				t.Fatalf("响应体泄漏了内部错误原文: %s", rec.Body.String())
			}
		})
	}
}

// TestListPropagatesConfigReadFailure 列表里的配置读取失败也要 500（不得静默降级成 false）。
//
// config_configured 是「凭据配没配」的唯一信号：查不到就报 false 会让运营
// 以为凭据丢失而重新录入，而真实原因是数据库读失败。
func TestListPropagatesConfigReadFailure(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil)
	// GetConfig 与 GetByID 共用 confErr（见 service_test.go 的 fakeRepo）：
	// 这里把插件换成只经 List 路径读取的形态——confErr 只影响逐条 GetConfig。
	f.repo.confErr = errRepoDown
	rec := f.do(t, http.MethodGet, testPluginsPath, "", adminClaims())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("配置读取失败应 500，实际 %d", rec.Code)
	}
}

// TestWriteEndpointsInternalErrorOnWriterFailure 写路径的仓储故障归一为 500。
func TestWriteEndpointsInternalErrorOnWriterFailure(t *testing.T) {
	t.Run("status", func(t *testing.T) {
		f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil)
		f.writer.txErr = errRepoDown
		rec := f.do(t, http.MethodPut, testPluginsPath+"/1/status", `{"enabled":true}`, adminClaims())
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("事务失败应 500，实际 %d", rec.Code)
		}
		if strings.Contains(rec.Body.String(), errRepoDown.Error()) {
			t.Fatalf("响应体泄漏了内部错误原文: %s", rec.Body.String())
		}
	})

	t.Run("config", func(t *testing.T) {
		f := newFixture(t, []Plugin{{
			ID: 1, Domain: DomainSMS, Slug: "a",
			ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
		}}, nil)
		f.writer.saveErr = errRepoDown
		rec := f.do(t, http.MethodPut, testPluginsPath+"/1/config",
			`{"values":{"api_url":"https://x"}}`, adminClaims())
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("保存失败应 500，实际 %d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("status_lock", func(t *testing.T) {
		f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil)
		f.writer.lockErr = errRepoDown
		rec := f.do(t, http.MethodPut, testPluginsPath+"/1/status", `{"enabled":true}`, adminClaims())
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("行锁读取失败应 500，实际 %d", rec.Code)
		}
		if f.writer.updated != nil {
			t.Fatal("前置读取失败时不得写库")
		}
	})
}

// ── 边界（HTTP 出口） ────────────────────────────────────────────────────

// TestUpdateStatusZeroSubjectIsRejected 主体 "0" 也必须 403。
//
// 0 会写进 enabled_by：「谁改的」变成一条指向不存在 admin 的假记录。
func TestUpdateStatusZeroSubjectIsRejected(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled}}, nil)
	rec := f.do(t, http.MethodPut, testPluginsPath+"/1/status", `{"enabled":true}`,
		&authz.Claims{Subject: "0", Type: authz.TypAdmin})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("主体 0 应 403，实际 %d", rec.Code)
	}
	if f.writer.updated != nil {
		t.Fatal("主体非法时不得写库")
	}
}

// TestRuntimeLogsPageUpperBound 超大 page 必须被拒（防止 (page-1)*size 溢出）。
func TestRuntimeLogsPageUpperBound(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 5, Domain: DomainSMS, Slug: "a"}}, nil)
	rec := f.do(t, http.MethodGet,
		testPluginsPath+"/5/runtime_logs?page=2147483647", "", adminClaims())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超大 page 应 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Status != http.StatusUnprocessableEntity {
		t.Fatalf("problem.status = %d", p.Status)
	}
}

// TestRequestEntityTooLarge 超过 1 MiB 的请求体必须 413（不是 500、不是截断后成功）。
func TestRequestEntityTooLarge(t *testing.T) {
	f := newFixture(t, []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}, nil)

	// values 的键不是 schema 里的键，但体积校验发生在解析之前，故先撞 413。
	huge := `{"values":{"api_url":"` + strings.Repeat("x", 1<<20) + `"}}`
	rec := f.do(t, http.MethodPut, testPluginsPath+"/1/config", huge, adminClaims())
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超大请求体应 413，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTPayloadTooLarge {
		t.Fatalf("错误码 = %q，期望 %q", p.Code, errs.CodePLTPayloadTooLarge)
	}
	if f.writer.saved != nil {
		t.Fatal("超限请求不得写库")
	}
}

// TestUpdateStatusIdempotentDoesNotWrite 幂等重放不得写库、也不得产生审计。
func TestUpdateStatusIdempotentDoesNotWrite(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusEnabled}}, nil)
	rec := f.do(t, http.MethodPut, testPluginsPath+"/1/status", `{"enabled":true}`, adminClaims())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("幂等重放应 204，实际 %d", rec.Code)
	}
	if f.writer.updated != nil {
		t.Fatal("目标状态与当前一致时不得写库（批量重放不该产生脏写）")
	}
}

// TestListDomainIsTrimmed domain 两端空白必须被容忍（运营常从表格里复制）。
func TestListDomainIsTrimmed(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil)
	rec := f.do(t, http.MethodGet, testPluginsPath+"?domain=%20sms%20", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("domain 带空白应被 trim 后接受，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestWriteEndpointsRejectBadID 写端点同样要校验路径 ID（422，且不写库）。
func TestWriteEndpointsRejectBadID(t *testing.T) {
	f := newFixture(t, []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled,
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}, nil)

	cases := []struct {
		method, path, body string
	}{
		{http.MethodPut, testPluginsPath + "/abc/config", `{"values":{"api_url":"https://x"}}`},
		{http.MethodPut, testPluginsPath + "/0/config", `{"values":{"api_url":"https://x"}}`},
		{http.MethodPut, testPluginsPath + "/-1/status", `{"enabled":true}`},
		{http.MethodPut, testPluginsPath + "/abc/status", `{"enabled":true}`},
		{http.MethodGet, testPluginsPath + "/abc/runtime_logs", ""},
	}
	for _, c := range cases {
		rec := f.do(t, c.method, c.path, c.body, adminClaims())
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s %s 应 422，实际 %d（%s）", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	if f.writer.updated != nil || f.writer.saved != nil {
		t.Fatal("非法 ID 的请求不得写库")
	}
}

// TestWriteEndpointsRequireClaims 写端点缺身份必须 401（不得以 0 作为操作人写入）。
func TestWriteEndpointsRequireClaims(t *testing.T) {
	f := newFixture(t, []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled,
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}, nil)

	for _, c := range []struct{ path, body string }{
		{testPluginsPath + "/1/status", `{"enabled":true}`},
		{testPluginsPath + "/1/config", `{"values":{"api_url":"https://x"}}`},
	} {
		rec := f.do(t, http.MethodPut, c.path, c.body, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s 缺 claims 应 401，实际 %d", c.path, rec.Code)
		}
	}
	if f.writer.updated != nil || f.writer.saved != nil {
		t.Fatal("未认证请求不得写库")
	}
}

// TestWriteEndpointsRejectClientToken 客户端令牌不得走管理端写端点。
func TestWriteEndpointsRejectClientToken(t *testing.T) {
	f := newFixture(t, []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled,
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}, nil)

	client := &authz.Claims{Subject: "7", Type: authz.TypClient}
	for _, c := range []struct{ path, body string }{
		{testPluginsPath + "/1/status", `{"enabled":true}`},
		{testPluginsPath + "/1/config", `{"values":{"api_url":"https://x"}}`},
	} {
		rec := f.do(t, http.MethodPut, c.path, c.body, client)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s client 令牌应 403，实际 %d", c.path, rec.Code)
		}
	}
	if f.writer.updated != nil || f.writer.saved != nil {
		t.Fatal("越权请求不得写库")
	}
}

// TestStatusConflictFallsBackToSlug 冲突插件没有名字时，提示文案回退到 slug。
//
// 详情里出现空引号（「」）会让运营无法判断该停用哪一个。
func TestStatusConflictFallsBackToSlug(t *testing.T) {
	f := newFixture(t, []Plugin{
		{ID: 1, Domain: DomainCaptcha, Slug: "geetest", Status: StatusEnabled},
		{ID: 2, Domain: DomainCaptcha, Slug: "turnstile", Status: StatusDisabled},
	}, nil)

	rec := f.do(t, http.MethodPut, testPluginsPath+"/2/status", `{"enabled":true}`, adminClaims())
	if rec.Code != http.StatusConflict {
		t.Fatalf("期望 409，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); !strings.Contains(p.Detail, "geetest") {
		t.Fatalf("无名字时应回退到 slug，实际 %q", p.Detail)
	}
}

// TestRuntimeLogsAcceptsWhitespaceStatus status 两端空白应被 trim。
func TestRuntimeLogsAcceptsWhitespaceStatus(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 5, Domain: DomainSMS, Slug: "a"}}, nil)
	rec := f.do(t, http.MethodGet, testPluginsPath+"/5/runtime_logs?status=%20ok%20", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status 带空白应被接受，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ── 错误出口兜底分支 ────────────────────────────────────────────────────
//
// writeError 的 switch 是「服务层消息丢失时的兜底」：正常路径由服务层
// 构造带字段说明的 422/404，但适配器或未来调用方若直接返回裸哨兵，
// 兜底必须仍给出**正确的状态码与错误码**，而不是 500。
// 这些分支用「构造 handler 后直接调 writeError」的方式覆盖——
// 它们是纯映射，不经服务层也能验证。

// TestWriteErrorFallbacks 裸哨兵必须映射到正确的状态码。
func TestWriteErrorFallbacks(t *testing.T) {
	f := newFixture(t, nil, nil)

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   errs.Code
	}{
		{"not_found", ErrNotFound, http.StatusNotFound, errs.CodePLTNotFound},
		{"secret", ErrSecretWriteUnsupported, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed},
		{"config_required", ErrConfigRequiredMissing, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed},
		{"unknown_field", ErrUnknownField, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed},
		{"invalid_domain", ErrInvalidDomain, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed},
		{"domain_conflict", ErrDomainConflict, http.StatusConflict, CodePLGDomainConflict},
		{"unknown", errors.New("boom"), http.StatusInternalServerError, errs.CodePLTInternal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, testPluginsPath, http.NoBody)
			req = withClaims(req, adminClaims())
			f.handler.writeError(rec, req, c.err)

			if rec.Code != c.wantStatus {
				t.Fatalf("状态码 = %d，期望 %d（body=%s）", rec.Code, c.wantStatus, rec.Body.String())
			}
			p := decodeProblem(t, rec)
			if p.Code != c.wantCode {
				t.Fatalf("错误码 = %q，期望 %q", p.Code, c.wantCode)
			}
			// 内部错误不得泄漏原始 message。
			if c.wantStatus >= 500 && strings.Contains(rec.Body.String(), "boom") {
				t.Fatalf("500 不得回显内部错误原文: %s", rec.Body.String())
			}
		})
	}
}

// TestWriteDomainConflictWithoutConflictDetail 无冲突对象时用通用文案。
func TestWriteDomainConflictWithoutConflictDetail(t *testing.T) {
	f := newFixture(t, nil, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, testPluginsPath+"/1/status", http.NoBody)
	req = withClaims(req, adminClaims())

	f.handler.writeDomainConflict(rec, req, &StatusChange{PluginID: 1})
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	p := decodeProblem(t, rec)
	if p.Code != CodePLGDomainConflict {
		t.Fatalf("错误码 = %q", p.Code)
	}
	if !strings.Contains(p.Detail, "请先停用") {
		t.Fatalf("detail 应给出可执行的下一步，实际 %q", p.Detail)
	}

	// nil change 也必须能输出（不得 panic）。
	rec = httptest.NewRecorder()
	f.handler.writeDomainConflict(rec, req, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("nil change 时状态码 = %d", rec.Code)
	}
}

// TestRuntimeLogsNilItemsSerializeEmpty 日志为 nil 时序列化成 []（服务层归一）。
func TestRuntimeLogsNilItemsSerializeEmpty(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 5, Domain: DomainSMS, Slug: "a"}}, nil)
	rec := f.do(t, http.MethodGet, testPluginsPath+"/5/runtime_logs", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空日志应序列化成 []，实际 %s", rec.Body.String())
	}
}

// TestWriteProblemWithStatusLogsCause 409 出口必须记录内部原因（可观测性）。
//
// 这条路径绕过了 errs.WriteProblem，若忘了打日志，409 冲突在日志里
// 会变成黑盒——排障时只能看到状态码，看不到是哪个域/插件导致的。
func TestWriteProblemWithStatusLogsCause(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, testPluginsPath+"/1/status", http.NoBody)

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// 走本地 409 出口（writeError 会先把 *errs.Error 交给 errs.WriteProblem，
	// 到不了本函数——这条路径只有 writeDomainConflict 与兜底分支会用）。
	e := errs.New(CodePLGDomainConflict, "冲突").
		WithCause(errors.New("inner cause detail"))
	writeProblemWithStatus(rec, req, e, http.StatusConflict, "该功能域已有启用中的插件")

	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	out := buf.String()
	if !strings.Contains(out, "PLG_DOMAIN_CONFLICT") {
		t.Fatalf("日志应含错误码，实际 %s", out)
	}
	if !strings.Contains(out, "inner cause detail") {
		t.Fatalf("日志应含内部原因（响应体不含），实际 %s", out)
	}
	// 内部原因不得出现在响应体里。
	if strings.Contains(rec.Body.String(), "inner cause detail") {
		t.Fatalf("响应体不得含内部原因: %s", rec.Body.String())
	}
}

// TestWriteProblemWithStatus5xxLogsAsError 5xx 必须记 error 级日志。
//
// 告警规则按日志级别触发：5xx 记成 warn 会让真实故障淹没在
// 「参数校验失败」的噪声里，故障率看板也会失真。
func TestWriteProblemWithStatus5xxLogsAsError(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, testPluginsPath, http.NoBody)

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	writeProblemWithStatus(rec, req,
		errs.New(errs.CodePLTInternal, "内部错误"), http.StatusInternalServerError, "内部错误")

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if !strings.Contains(buf.String(), "level=ERROR") {
		t.Fatalf("5xx 应记 ERROR 级日志，实际 %s", buf.String())
	}
}
