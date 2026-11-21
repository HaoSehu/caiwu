package alerts

// HTTP 层测试：路由、身份、参数、错误映射、响应形状。
//
// # 与领域层测试的分工
//
// 领域层已覆盖状态机、CAS 失败区分与参数校验；这里只测**传输层**：
//
//   - 缺 claims → 401；client 令牌 → 403；sub 非数字 / 0 → 403
//   - 畸形 id → 404（不是 422、也不是 500）
//   - 分页与筛选参数非法 → 422，且**不回退默认值**
//   - 状态冲突 → 409；不存在 → 404
//   - 仓储故障 → 500，且响应体不得出现故障原文
//   - 成功形状：列表是 data.list + links；确认/关闭是 204 无 body
//   - 响应里**不得**出现契约之外的字段（dedupe_key / updated_at）
//   - 关闭缺 resolution / 带未知字段 → 422

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// ── 夹具 ──────────────────────────────────────────────────────────

// adminClaims 返回固定管理端身份访问器（主体恒为 "42"）。
func adminClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "42", Type: authz.TypAdmin, ID: "jti-a"}, true
	}
}

// clientClaims 返回会员端身份访问器（用于 403 用例）。
func clientClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c"}, true
	}
}

// claimsWithSubject 返回指定 sub 的管理端访问器（用于「sub 非法」用例）。
func claimsWithSubject(sub string) func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: sub, Type: authz.TypAdmin, ID: "jti-a"}, true
	}
}

// noClaims 模拟「装配层没注入 claims」。
func noClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) { return nil, false }
}

// newRouter 构造只含本域路由的 router。
func newRouter(t *testing.T, repo Repository, claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	h, err := NewHandler(Deps{Service: mustService(t, repo), ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

// do 执行一次请求。
func do(r chi.Router, method, path, body string) *httptest.ResponseRecorder {
	var br *strings.Reader
	if body == "" {
		br = strings.NewReader("")
	} else {
		br = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, br)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// decodeJSON 解析响应体。
func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, rec.Body.String())
	}
	return m
}

// problemCode 取 problem+json 的 code，并核对 HTTP 状态码。
func problemCode(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) string {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", wantStatus, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("Content-Type 应为 problem+json，实际 %q", ct)
	}
	body := decodeJSON(t, rec)
	code, ok := body["code"].(string)
	if !ok {
		t.Fatalf("problem 响应缺 code 字段: %s", rec.Body.String())
	}
	return code
}

// mustObject 断言 JSON 值是对象。
//
// 不用裸类型断言（`v.(map[string]any)`）：errcheck 的
// `check-type-assertions: true` 会把「忽略 comma-ok」判为错误——
// 而这条规则的意图正是「断言失败必须显式处理」，测试里更该如此。
func mustObject(t *testing.T, v any, what string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s 应为对象，实际 %T（%v）", what, v, v)
	}
	return m
}

// mustArray 断言 JSON 值是数组。
func mustArray(t *testing.T, v any, what string) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s 应为数组，实际 %T（%v）", what, v, v)
	}
	return s
}

// mustFloat 断言 JSON 数值字段并返回。
func mustFloat(t *testing.T, v any, what string) float64 {
	t.Helper()
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("%s 应为数值，实际 %T（%v）", what, v, v)
	}
	return f
}

// ── 构造器 ────────────────────────────────────────────────────────

// TestNewHandlerRejectsNilDeps fail-closed：两个依赖各自缺失都要拒绝。
func TestNewHandlerRejectsNilDeps(t *testing.T) {
	if _, err := NewHandler(Deps{ClaimsFrom: adminClaims()}); err == nil {
		t.Fatal("nil Service 必须拒绝构造")
	}
	if _, err := NewHandler(Deps{Service: mustService(t, newFakeRepo())}); err == nil {
		t.Fatal("nil ClaimsFrom 必须拒绝构造")
	}
}

// ── 身份 ──────────────────────────────────────────────────────────

// TestRequiresAdminClaims 缺 claims → 401；client 令牌 → 403；sub 非法 → 403。
func TestRequiresAdminClaims(t *testing.T) {
	paths := []struct{ method, path, body string }{
		{http.MethodGet, "/admin/alerts", ""},
		{http.MethodPost, "/admin/alerts/7/acknowledge", ""},
		{http.MethodPost, "/admin/alerts/7/resolve", `{"resolution":"已经重启并复核完成"}`},
	}

	// 缺 claims
	r := newRouter(t, newFakeRepo(), noClaims())
	for _, p := range paths {
		rec := do(r, p.method, p.path, p.body)
		if code := problemCode(t, rec, http.StatusUnauthorized); code != "IDN_UNAUTHENTICATED" {
			t.Errorf("%s %s 缺 claims 应为 IDN_UNAUTHENTICATED，实际 %s", p.method, p.path, code)
		}
	}

	// client 令牌
	r = newRouter(t, newFakeRepo(), clientClaims())
	for _, p := range paths {
		rec := do(r, p.method, p.path, p.body)
		if code := problemCode(t, rec, http.StatusForbidden); code != "IDN_FORBIDDEN" {
			t.Errorf("%s %s 跨端令牌应为 IDN_FORBIDDEN，实际 %s", p.method, p.path, code)
		}
	}

	// sub 非数字 / 0
	for _, sub := range []string{"abc", "0", ""} {
		r := newRouter(t, newFakeRepo(), claimsWithSubject(sub))
		for _, p := range paths {
			rec := do(r, p.method, p.path, p.body)
			if code := problemCode(t, rec, http.StatusForbidden); code != "IDN_FORBIDDEN" {
				t.Errorf("sub=%q 的 %s %s 应为 IDN_FORBIDDEN，实际 %s", sub, p.method, p.path, code)
			}
		}
	}
}

// ── 列表 ──────────────────────────────────────────────────────────

// TestListShapesResponse 分页信封：data.list + links + 契约字段，且不含内部列。
func TestListShapesResponse(t *testing.T) {
	repo := newFakeRepo()
	rec := openAlert(7)
	resType, resID := "invoice", "123"
	rec.ResourceType = &resType
	rec.ResourceID = &resID
	repo.add(rec)
	r := newRouter(t, repo, adminClaims())

	resp := do(r, http.MethodGet, "/admin/alerts?page=1&page_size=20", "")
	if resp.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", resp.Code, resp.Body.String())
	}
	body := decodeJSON(t, resp)

	if mustFloat(t, body["code"], "code") != 0 {
		t.Errorf("code 应为 0，实际 %v", body["code"])
	}
	data := mustObject(t, body["data"], "data")
	list := mustArray(t, data["list"], "data.list")
	if len(list) != 1 {
		t.Fatalf("data.list 应有一行，实际 %v", data["list"])
	}
	if _, ok := body["links"].(map[string]any); !ok {
		t.Fatal("links 必须与 data 平级")
	}
	if mustFloat(t, data["total"], "total") != 1 || mustFloat(t, data["page_size"], "page_size") != 20 {
		t.Errorf("分页元数据错误: %+v", data)
	}

	item := mustObject(t, list[0], "list[0]")
	// 契约 required 字段必须齐全。
	for _, k := range []string{"id", "kind", "severity", "status", "message", "created_at"} {
		if _, ok := item[k]; !ok {
			t.Errorf("响应缺必填字段 %q: %+v", k, item)
		}
	}
	// 可空字段必须显式为 null（不是缺字段）。
	for _, k := range []string{"resource_type", "resource_id", "acknowledged_by", "resolution", "resolved_at"} {
		if _, ok := item[k]; !ok {
			t.Errorf("可空字段 %q 必须显式出现（null 或值）", k)
		}
	}
	if item["acknowledged_by"] != nil || item["resolved_at"] != nil {
		t.Errorf("未闭环告警的可空字段应为 null: %+v", item)
	}
	// 内部列不得出现。
	for _, k := range []string{"dedupe_key", "dedupe_active", "updated_at", "acknowledged_at"} {
		if _, ok := item[k]; ok {
			t.Errorf("响应不得包含内部字段 %q", k)
		}
	}
	if item["id"] != "7" {
		t.Errorf("id 应为十进制字符串 \"7\"，实际 %v", item["id"])
	}
}

// TestListFiltersPassedThrough ?status= / ?severity= 透传到仓储。
func TestListFiltersPassedThrough(t *testing.T) {
	repo := newFakeRepo()
	r := newRouter(t, repo, adminClaims())
	resp := do(r, http.MethodGet, "/admin/alerts?status=open&severity=critical", "")
	if resp.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d", resp.Code)
	}
	got := repo.listCalls[0].filter
	if got.Status != StatusOpen || got.Severity != SeverityCritical {
		t.Errorf("筛选项未透传: %+v", got)
	}
}

// TestListRejectsBadParams 非法参数 422。
func TestListRejectsBadParams(t *testing.T) {
	cases := []string{
		"/admin/alerts?page=0",
		"/admin/alerts?page_size=101",
		"/admin/alerts?status=done",
		"/admin/alerts?severity=fatal",
		"/admin/alerts?sort=-created_at", // 白名单为空 → 拒绝
	}
	for _, path := range cases {
		t.Run(path, func(t *testing.T) {
			r := newRouter(t, newFakeRepo(), adminClaims())
			rec := do(r, http.MethodGet, path, "")
			if code := problemCode(t, rec, http.StatusUnprocessableEntity); code != "PLT_VALIDATION_FAILED" {
				t.Errorf("应为 PLT_VALIDATION_FAILED，实际 %s", code)
			}
		})
	}
}

// TestListRepoFailureIs500 仓储故障 500，且响应体不得含故障原文。
func TestListRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo()
	repo.listErr = context.DeadlineExceeded
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodGet, "/admin/alerts", "")
	code := problemCode(t, rec, http.StatusInternalServerError)
	if code != "PLT_INTERNAL" {
		t.Errorf("应为 PLT_INTERNAL，实际 %s", code)
	}
	if strings.Contains(rec.Body.String(), "context deadline exceeded") {
		t.Error("内部错误原因不得出现在响应体")
	}
}

// TestListEmptyResultIsArray 空结果 list 必须是 []（不是 null）。
func TestListEmptyResultIsArray(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	resp := do(r, http.MethodGet, "/admin/alerts", "")
	body := decodeJSON(t, resp)
	data := mustObject(t, body["data"], "data")
	if data["list"] == nil {
		t.Fatal("空结果的 list 必须是 []，实际 null")
	}
	if list := mustArray(t, data["list"], "data.list"); len(list) != 0 {
		t.Errorf("空结果的 list 应为空数组: %v", data["list"])
	}
}

// ── 确认 ──────────────────────────────────────────────────────────
// TestAcknowledgeNoContent 成功返回 204 且无 body。
func TestAcknowledgeNoContent(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodPost, "/admin/alerts/7/acknowledge", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("状态码应为 204，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 不得有 body，实际 %q", rec.Body.String())
	}
	if repo.records[7].Status != string(StatusAcknowledged) {
		t.Errorf("状态未推进: %s", repo.records[7].Status)
	}
}

// TestAcknowledgeConflict 重复确认 → 409，detail 含当前状态。
func TestAcknowledgeConflict(t *testing.T) {
	repo := newFakeRepo()
	rec := openAlert(7)
	rec.Status = string(StatusAcknowledged)
	repo.add(rec)
	r := newRouter(t, repo, adminClaims())

	resp := do(r, http.MethodPost, "/admin/alerts/7/acknowledge", "")
	code := problemCode(t, resp, http.StatusConflict)
	if code != "IDN_CONFLICT" {
		t.Errorf("应为 IDN_CONFLICT，实际 %s", code)
	}
	body := decodeJSON(t, resp)
	rawDetail, ok := body["detail"].(string)
	if !ok {
		t.Fatalf("problem 响应应带字符串 detail: %s", resp.Body.String())
	}
	if !strings.Contains(rawDetail, "acknowledged") {
		t.Errorf("detail 应含当前状态，实际 %q", rawDetail)
	}
}

// TestAcknowledgeNotFound 不存在的 id → 404。
func TestAcknowledgeNotFound(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := do(r, http.MethodPost, "/admin/alerts/999/acknowledge", "")
	if code := problemCode(t, rec, http.StatusNotFound); code != "PLT_NOT_FOUND" {
		t.Errorf("应为 PLT_NOT_FOUND，实际 %s", code)
	}
}

// TestAcknowledgeMalformedID 畸形 id → 404（不是 422 / 500）。
func TestAcknowledgeMalformedID(t *testing.T) {
	for _, id := range []string{"abc", "0", "-1", "1.5"} {
		r := newRouter(t, newFakeRepo(), adminClaims())
		rec := do(r, http.MethodPost, "/admin/alerts/"+id+"/acknowledge", "")
		if code := problemCode(t, rec, http.StatusNotFound); code != "PLT_NOT_FOUND" {
			t.Errorf("id=%q 应为 PLT_NOT_FOUND，实际 %s", id, code)
		}
	}
}

// TestAcknowledgeRepoFailureIs500 写入故障 500。
func TestAcknowledgeRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	repo.ackErr = context.DeadlineExceeded
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodPost, "/admin/alerts/7/acknowledge", "")
	if code := problemCode(t, rec, http.StatusInternalServerError); code != "PLT_INTERNAL" {
		t.Errorf("应为 PLT_INTERNAL，实际 %s", code)
	}
}

// ── 关闭 ──────────────────────────────────────────────────────────

// TestResolveNoContent 成功返回 204。
func TestResolveNoContent(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodPost, "/admin/alerts/7/resolve", `{"resolution":"已扩容并复核完成"}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("状态码应为 204，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.records[7].Status != string(StatusResolved) {
		t.Errorf("状态未推进: %s", repo.records[7].Status)
	}
}

// TestResolveMissingResolution 缺字段 → 422。
func TestResolveMissingResolution(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	r := newRouter(t, repo, adminClaims())

	for _, body := range []string{`{}`, `{"resolution":null}`} {
		rec := do(r, http.MethodPost, "/admin/alerts/7/resolve", body)
		if code := problemCode(t, rec, http.StatusUnprocessableEntity); code != "PLT_VALIDATION_FAILED" {
			t.Errorf("body=%s 应为 PLT_VALIDATION_FAILED，实际 %s", body, code)
		}
	}
	if len(repo.rsvCalls) != 0 {
		t.Error("缺必填字段时不得写库")
	}
}

// TestResolveUnknownField 未知字段 → 422（DisallowUnknownFields）。
func TestResolveUnknownField(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodPost, "/admin/alerts/7/resolve",
		`{"resolution":"已扩容并复核完成","resoluton":"拼错了"}`)
	if code := problemCode(t, rec, http.StatusUnprocessableEntity); code != "PLT_VALIDATION_FAILED" {
		t.Errorf("应为 PLT_VALIDATION_FAILED，实际 %s", code)
	}
}

// TestResolveTooShort 过短的 resolution → 422。
func TestResolveTooShort(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodPost, "/admin/alerts/7/resolve", `{"resolution":"好"}`)
	if code := problemCode(t, rec, http.StatusUnprocessableEntity); code != "PLT_VALIDATION_FAILED" {
		t.Errorf("应为 PLT_VALIDATION_FAILED，实际 %s", code)
	}
}

// TestResolveConflict 已闭环 → 409。
func TestResolveConflict(t *testing.T) {
	repo := newFakeRepo()
	rec := openAlert(7)
	rec.Status = string(StatusResolved)
	repo.add(rec)
	r := newRouter(t, repo, adminClaims())
	resp := do(r, http.MethodPost, "/admin/alerts/7/resolve", `{"resolution":"已经处理过了"}`)
	if code := problemCode(t, resp, http.StatusConflict); code != "IDN_CONFLICT" {
		t.Errorf("应为 IDN_CONFLICT，实际 %s", code)
	}
}

// TestResolveNotFound 不存在的 id → 404。
func TestResolveNotFound(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := do(r, http.MethodPost, "/admin/alerts/999/resolve", `{"resolution":"已处理完成"}`)
	if code := problemCode(t, rec, http.StatusNotFound); code != "PLT_NOT_FOUND" {
		t.Errorf("应为 PLT_NOT_FOUND，实际 %s", code)
	}
}

// TestResolveRepoFailureIs500 写入故障 500。
func TestResolveRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo()
	repo.add(openAlert(7))
	repo.resolveErr = context.DeadlineExceeded
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodPost, "/admin/alerts/7/resolve", `{"resolution":"已扩容并复核完成"}`)
	if code := problemCode(t, rec, http.StatusInternalServerError); code != "PLT_INTERNAL" {
		t.Errorf("应为 PLT_INTERNAL，实际 %s", code)
	}
}

// ── 路由表 ────────────────────────────────────────────────────────

// TestRoutesMatchContract 三条路由的路径必须与契约逐字一致。
func TestRoutesMatchContract(t *testing.T) {
	svc := mustService(t, newFakeRepo())
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: adminClaims()})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	// chi.Walk 的 route 模式是相对挂载点的完整路径。
	want := map[string]bool{
		"GET /admin/alerts":                   false,
		"POST /admin/alerts/{id}/acknowledge": false,
		"POST /admin/alerts/{id}/resolve":     false,
	}
	err = chi.Walk(h.Routes(), func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		key := method + " " + route
		if _, ok := want[key]; ok {
			want[key] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	for key, seen := range want {
		if !seen {
			t.Errorf("路由未注册: %s", key)
		}
	}
}
