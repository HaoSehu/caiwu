package schedule

// HTTP 层测试：路由、身份、参数、错误映射、响应形状。
//
// # 与领域层测试的分工
//
// 领域层已覆盖注册表、cron、状态归一与触发链路；这里只测**传输层**：
//
//   - 缺 claims → 401；client 令牌 → 403；sub 非数字 / 0 → 403
//   - 未知 / 畸形任务键 → 404（不是 422、也不是空页）
//   - 分页与筛选参数非法 → 422，且**不回退默认值**
//   - 有活跃记录 → 409；人工触发受限的任务 → 409
//   - 仓储故障 → 500，且响应体不得出现故障原文
//   - 成功形状：列表是 data.list + links；触发是 202 + ScheduleRun
//   - 响应里**不得**出现契约之外的字段（summary / rule_description 等）

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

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

// newRouter 构造只含本域路由的 router。
func newRouter(t *testing.T, repo Repository, claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	svc := newTestService(t, repo)
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

// do 执行一次请求。
func do(r chi.Router, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, http.NoBody)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// decodeBody 解析响应体。
func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, body)
	}
	return m
}

// mustMap 做 map 断言；失败即测试失败。
func mustMap(t *testing.T, v any, what string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s 不是对象（实际 %T）", what, v)
	}
	return m
}

// mustSlice 做数组断言。
func mustSlice(t *testing.T, v any, what string) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s 不是数组（实际 %T）", what, v)
	}
	return s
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
	body := decodeBody(t, rec.Body.Bytes())
	code, ok := body["code"].(string)
	if !ok {
		t.Fatalf("problem 响应缺 code 字段: %s", rec.Body.String())
	}
	return code
}

// ── 身份 ──────────────────────────────────────────────────────────

// TestHTTPRequiresAdminClaims 缺 claims → 401；client 令牌 → 403。
func TestHTTPRequiresAdminClaims(t *testing.T) {
	paths := []struct{ method, path string }{
		{http.MethodGet, "/admin/schedules"},
		{http.MethodPost, "/admin/schedules/service-auto-renew/trigger"},
		{http.MethodGet, "/admin/schedules/service-auto-renew/runs"},
	}

	// claims 缺失
	svc := newTestService(t, newFakeRepo())
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
		return nil, false
	}})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := h.Routes()
	for _, p := range paths {
		if rec := do(r, p.method, p.path); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 缺 claims 应 401，实际 %d", p.method, p.path, rec.Code)
		}
	}

	// client 令牌
	r2 := newRouter(t, newFakeRepo(), clientClaims())
	for _, p := range paths {
		rec := do(r2, p.method, p.path)
		if code := problemCode(t, rec, http.StatusForbidden); code != string("IDN_FORBIDDEN") {
			t.Errorf("%s %s 用 client 令牌应 IDN_FORBIDDEN，实际 %s", p.method, p.path, code)
		}
	}
}

// TestHTTPRejectsNonNumericSubject 主体不是正整数时 403（不得回退到 0）。
func TestHTTPRejectsNonNumericSubject(t *testing.T) {
	for _, sub := range []string{"", "abc", "0", "-1"} {
		svc := newTestService(t, newFakeRepo())
		h, err := NewHandler(Deps{Service: svc, ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			return &authz.Claims{Subject: sub, Type: authz.TypAdmin, ID: "jti"}, true
		}})
		if err != nil {
			t.Fatalf("NewHandler: %v", err)
		}
		rec := do(h.Routes(), http.MethodPost, "/admin/schedules/service-auto-renew/trigger")
		if code := problemCode(t, rec, http.StatusForbidden); code != "IDN_FORBIDDEN" {
			t.Errorf("sub=%q 应 IDN_FORBIDDEN，实际 %s", sub, code)
		}
	}
}

// TestHTTPHandlerRequiresDeps fail-closed：缺依赖拒绝构造。
func TestHTTPHandlerRequiresDeps(t *testing.T) {
	if _, err := NewHandler(Deps{}); err == nil {
		t.Error("缺 Service 必须拒绝构造")
	}
	svc := newTestService(t, newFakeRepo())
	if _, err := NewHandler(Deps{Service: svc}); err == nil {
		t.Error("缺 ClaimsFrom 必须拒绝构造")
	}
}

// ── 任务列表 ──────────────────────────────────────────────────────

// TestHTTPListSuccess 列表是分页信封（data.list + links）。
func TestHTTPListSuccess(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := do(r, http.MethodGet, "/admin/schedules?page=1&page_size=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type 应为 application/json，实际 %q", ct)
	}
	body := decodeBody(t, rec.Body.Bytes())
	if body["code"] != float64(0) || body["message"] != "ok" {
		t.Errorf("成功信封格式错误: %v", body)
	}
	data := mustMap(t, body["data"], "data")
	list := mustSlice(t, data["list"], "data.list")
	if len(list) != 5 {
		t.Fatalf("应返回 5 条，实际 %d", len(list))
	}
	if total, _ := data["total"].(float64); int(total) != len(CoreTasks) {
		t.Errorf("total 应为 %d，实际 %v", len(CoreTasks), data["total"])
	}
	if _, ok := data["page"]; !ok {
		t.Error("data 缺 page")
	}
	if _, ok := body["links"]; !ok {
		t.Error("分页响应必须有 links")
	}

	item := mustMap(t, list[0], "list[0]")
	for _, field := range []string{
		"id", "code", "name", "cron", "status",
		"consecutive_failures", "last_run_at", "last_run_status", "next_run_at", "source",
	} {
		if _, ok := item[field]; !ok {
			t.Errorf("任务视图缺字段 %q", field)
		}
	}
	// 契约之外的字段一个都不能出现。
	for _, forbidden := range []string{"description", "category", "triggers", "lease_seconds", "manual_triggerable"} {
		if _, ok := item[forbidden]; ok {
			t.Errorf("响应不得包含契约之外的字段 %q", forbidden)
		}
	}
}

// TestHTTPListStatusFilter 非法筛选值 422；合法值生效。
func TestHTTPListStatusFilter(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	if code := problemCode(t, do(r, http.MethodGet, "/admin/schedules?status=bogus"),
		http.StatusUnprocessableEntity); code != "PLT_VALIDATION_FAILED" {
		t.Errorf("非法 status 应 PLT_VALIDATION_FAILED，实际 %s", code)
	}
	rec := do(r, http.MethodGet, "/admin/schedules?status=paused")
	if rec.Code != http.StatusOK {
		t.Fatalf("合法 status 应 200，实际 %d", rec.Code)
	}
	data := mustMap(t, decodeBody(t, rec.Body.Bytes())["data"], "data")
	if total, _ := data["total"].(float64); total != 0 {
		t.Errorf("paused 应为空集，实际 total=%v", data["total"])
	}
}

// TestHTTPListBadPaging 分页参数非法 422（不得回退默认值）。
func TestHTTPListBadPaging(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	for _, q := range []string{"?page=0", "?page=x", "?page_size=0", "?page_size=101", "?page_size=x"} {
		if code := problemCode(t, do(r, http.MethodGet, "/admin/schedules"+q),
			http.StatusUnprocessableEntity); code != "PLT_VALIDATION_FAILED" {
			t.Errorf("%s 应 PLT_VALIDATION_FAILED，实际 %s", q, code)
		}
	}
}

// TestHTTPListRejectsUnknownSort 排序不在白名单内 422（防注入面）。
func TestHTTPListRejectsUnknownSort(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	if code := problemCode(t, do(r, http.MethodGet, "/admin/schedules?sort=cron"),
		http.StatusUnprocessableEntity); code != "PLT_VALIDATION_FAILED" {
		t.Errorf("按 cron 排序应被拒绝，实际 %s", code)
	}
}

// TestHTTPListRepoFailure500 仓储故障 500，且不泄露原文。
func TestHTTPListRepoFailure500(t *testing.T) {
	repo := newFakeRepo()
	repo.lastIDsErr = errRepoDown
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodGet, "/admin/schedules")
	if code := problemCode(t, rec, http.StatusInternalServerError); code != "PLT_INTERNAL" {
		t.Errorf("应 PLT_INTERNAL，实际 %s", code)
	}
	if strings.Contains(rec.Body.String(), "连接被重置") {
		t.Errorf("500 响应不得泄露故障原文: %s", rec.Body.String())
	}
}

// ── 运行记录 ──────────────────────────────────────────────────────

// TestHTTPRunsSuccess 运行记录是分页信封，形状与契约一致。
func TestHTTPRunsSuccess(t *testing.T) {
	repo := newFakeRepo()
	at := testNow.Add(-time.Hour)
	repo.addRun(RunRecord{
		TaskKey: "service-auto-renew", RawStatus: dbRunFailed, Attempt: 2,
		DurationMS: int64Ptr(1500), Error: "boom", CreatedAt: at, StartedAt: &at,
	})
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodGet, "/admin/schedules/service-auto-renew/runs")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	data := mustMap(t, decodeBody(t, rec.Body.Bytes())["data"], "data")
	list := mustSlice(t, data["list"], "data.list")
	if len(list) != 1 {
		t.Fatalf("应返回 1 条，实际 %d", len(list))
	}
	item := mustMap(t, list[0], "list[0]")
	for _, field := range []string{
		"id", "task_id", "status", "attempt", "duration_ms", "error", "started_at", "finished_at",
	} {
		if _, ok := item[field]; !ok {
			t.Errorf("运行记录缺字段 %q", field)
		}
	}
	if item["status"] != string(RunFailed) {
		t.Errorf("status 应为 failed，实际 %v", item["status"])
	}
	if item["task_id"] != "service-auto-renew" {
		t.Errorf("task_id 应为任务键，实际 %v", item["task_id"])
	}
	if item["attempt"] != float64(2) {
		t.Errorf("attempt 应为 2，实际 %v", item["attempt"])
	}
	// 契约之外的字段一个都不能出现（summary 尤其重要——它可能含内部参数）。
	for _, forbidden := range []string{"summary", "rule_description", "source", "queue", "manual_retry_at"} {
		if _, ok := item[forbidden]; ok {
			t.Errorf("响应不得包含契约之外的字段 %q", forbidden)
		}
	}
	if item["finished_at"] != nil {
		t.Errorf("未结束的记录 finished_at 应为 null，实际 %v", item["finished_at"])
	}
}

// TestHTTPRunsUnknownTask404 未知任务键 404（不是空页）。
func TestHTTPRunsUnknownTask404(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	for _, key := range []string{"nope", "service-auto-renew-x", strings.Repeat("a", 200), "bad%20key"} {
		rec := do(r, http.MethodGet, "/admin/schedules/"+key+"/runs")
		if code := problemCode(t, rec, http.StatusNotFound); code != "PLT_NOT_FOUND" {
			t.Errorf("键 %q 应 PLT_NOT_FOUND，实际 %s", key, code)
		}
	}
}

// TestHTTPRunsBadStatusFilter 非法运行状态 422。
func TestHTTPRunsBadStatusFilter(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	if code := problemCode(t, do(r, http.MethodGet, "/admin/schedules/service-auto-renew/runs?status=queued"),
		http.StatusUnprocessableEntity); code != "PLT_VALIDATION_FAILED" {
		t.Errorf("queued 不在契约闭集内，应 422，实际 %s", code)
	}
}

// TestHTTPRunsRepoFailure500 仓储故障 500。
func TestHTTPRunsRepoFailure500(t *testing.T) {
	repo := newFakeRepo()
	repo.listRunsErr = errRepoDown
	r := newRouter(t, repo, adminClaims())
	if code := problemCode(t, do(r, http.MethodGet, "/admin/schedules/service-auto-renew/runs"),
		http.StatusInternalServerError); code != "PLT_INTERNAL" {
		t.Errorf("应 PLT_INTERNAL，实际 %s", code)
	}
}

// ── 手动触发 ──────────────────────────────────────────────────────

// TestHTTPTriggerSuccess 触发返回 202 + ScheduleRun（终态 failed，执行器未接入）。
func TestHTTPTriggerSuccess(t *testing.T) {
	repo := newFakeRepo()
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodPost, "/admin/schedules/service-auto-renew/trigger")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	data := mustMap(t, decodeBody(t, rec.Body.Bytes())["data"], "data")
	for _, field := range []string{
		"id", "task_id", "status", "attempt", "duration_ms", "error", "started_at", "finished_at",
	} {
		if _, ok := data[field]; !ok {
			t.Errorf("响应缺字段 %q", field)
		}
	}
	if data["status"] != string(RunFailed) {
		t.Errorf("执行器未接入时状态应为 failed，实际 %v", data["status"])
	}
	if data["error"] == nil || data["error"] == "" {
		t.Error("应带回失败原因")
	}
	if data["task_id"] != "service-auto-renew" {
		t.Errorf("task_id 应为任务键，实际 %v", data["task_id"])
	}
}

// TestHTTPTriggerUnknownTask404 未知任务键 404。
func TestHTTPTriggerUnknownTask404(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := do(r, http.MethodPost, "/admin/schedules/nope/trigger")
	if code := problemCode(t, rec, http.StatusNotFound); code != "PLT_NOT_FOUND" {
		t.Errorf("应 PLT_NOT_FOUND，实际 %s", code)
	}
}

// TestHTTPTriggerBusy409 有活跃记录 409，detail 含具体原因。
func TestHTTPTriggerBusy409(t *testing.T) {
	repo := newFakeRepo()
	repo.addRun(RunRecord{TaskKey: "service-auto-renew", RawStatus: dbRunRunning, Attempt: 1, CreatedAt: testNow})
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodPost, "/admin/schedules/service-auto-renew/trigger")
	if code := problemCode(t, rec, http.StatusConflict); code != "IDN_CONFLICT" {
		t.Errorf("应 IDN_CONFLICT，实际 %s", code)
	}
	body := decodeBody(t, rec.Body.Bytes())
	detail, _ := body["detail"].(string)
	if !strings.Contains(detail, "service-auto-renew") {
		t.Errorf("409 的 detail 应指出具体任务，实际 %q", detail)
	}
}

// TestHTTPTriggerManualDisabled409 人工触发受限的任务 409。
func TestHTTPTriggerManualDisabled409(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := do(r, http.MethodPost, "/admin/schedules/log-archive/trigger")
	if code := problemCode(t, rec, http.StatusConflict); code != "IDN_CONFLICT" {
		t.Errorf("应 IDN_CONFLICT，实际 %s", code)
	}
	detail, _ := decodeBody(t, rec.Body.Bytes())["detail"].(string)
	if detail == "" {
		t.Error("409 的 detail 不能为空")
	}
}

// TestHTTPTriggerRepoFailure500 仓储故障 500。
func TestHTTPTriggerRepoFailure500(t *testing.T) {
	repo := newFakeRepo()
	repo.createErr = errRepoDown
	r := newRouter(t, repo, adminClaims())
	if code := problemCode(t, do(r, http.MethodPost, "/admin/schedules/service-auto-renew/trigger"),
		http.StatusInternalServerError); code != "PLT_INTERNAL" {
		t.Errorf("应 PLT_INTERNAL，实际 %s", code)
	}
}

// TestHTTPRoutesMatchContract 注册的三条路由必须与契约路径逐字一致。
func TestHTTPRoutesMatchContract(t *testing.T) {
	svc := newTestService(t, newFakeRepo())
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: adminClaims()})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	var got []string
	if err := chi.Walk(h.Routes(), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		got = append(got, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	want := []string{
		"GET /admin/schedules",
		"GET /admin/schedules/{id}/runs",
		"POST /admin/schedules/{id}/trigger",
	}
	// chi.Walk 输出按注册顺序；这里排序比较以免依赖顺序。
	if !sameStringSet(got, want) {
		t.Errorf("路由集合不符\n实际: %v\n期望: %v", got, want)
	}
}

// sameStringSet 比较两个字符串集合（忽略顺序）。
func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, s := range a {
		seen[s]++
	}
	for _, s := range b {
		seen[s]--
		if seen[s] < 0 {
			return false
		}
	}
	return true
}

// int64Ptr 返回 int64 指针。
func int64Ptr(v int64) *int64 { return &v }

// ── 契约一致性 ────────────────────────────────────────────────────

// TestHandlerPathsMatchOpenAPI handler 挂载的三条路径必须与 api/openapi.yaml 逐字一致。
//
// 为什么这条用例在域包里：x-implemented 标记与路由表由协调者统一收口，
// 域包无法断言「spec 已标实现」。但**路径本身**属于本域的契约，一旦
// handler 改路径而 spec 没改（或反之），`cmd/spectest` 会报「运行期路由不在
// spec 中」——那时错误信息只给路径，不给「哪一边是错的」。
// 这里直接读 spec，把漂移提前到本域的测试里暴露。
//
// 读文件而不是 import 生成物：生成物（internal/gen）由 spec 生成，
// 拿它反查 spec 是同语反复；只有读原始 YAML 才能真正交叉核对。
func TestHandlerPathsMatchOpenAPI(t *testing.T) {
	const specPath = "../../../api/openapi.yaml"
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", specPath, err)
	}
	spec := string(raw)
	// **统一换行符再匹配**：仓库里的 openapi.yaml 在 Windows 检出后是 CRLF，
	// 而下面的断言按 `\n` 拼串。不归一化会让本用例在 Windows 上恒失败，
	// 且失败信息（「spec 缺少路径」）指向完全错误的方向——spec 里明明有。
	spec = strings.ReplaceAll(spec, "\r\n", "\n")
	for _, path := range []string{
		"/api/v1/admin/schedules:",
		"/api/v1/admin/schedules/{id}/trigger:",
		"/api/v1/admin/schedules/{id}/runs:",
	} {
		if !strings.Contains(spec, "\n  "+path+"\n") {
			t.Errorf("spec 缺少路径 %q", path)
		}
	}
	for _, op := range []string{
		"operationId: adminListSchedules\n",
		"operationId: adminTriggerSchedule\n",
		"operationId: adminListScheduleRuns\n",
	} {
		if !strings.Contains(spec, op) {
			t.Errorf("spec 缺少 %q", strings.TrimSpace(op))
		}
	}
}
