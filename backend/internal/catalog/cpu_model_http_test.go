package catalog

// CPU 型号目录 4 条端点的 HTTP 层单测（覆盖 cpu_model_http.go）。
//
// # 每端点四类用例（任务要求）
//
//   - 成功：200 + 列表信封 / 201 + Location / 200 + 型号体 / 204
//   - 401：缺 claims
//   - 403：client 令牌
//   - 404：目标型号不存在
//   - 500：仓储故障
//
// # 另外几条最易出事的边界
//
//  1. **未知字段必须 422**：spec 的 `CpuModelInput` 只有 name / vendor / cores；
//     客户端拼错字段名时必须当场报错，而不是「保存成功但字段没生效」。
//  2. **负数 cores 必须 422**：`cores: -1` 收进 uint16 会回绕成 65535，
//     恰好能通过 CHECK（threads >= cores 里 threads 也跟着回绕），
//     因此必须在解码阶段拒绝。
//  3. **频率三态**：缺席 / `null` / 数值，三者到仓储时要能区分。
//  4. **列表不分页**：响应必须是 `{data:[...]}` 而不是分页信封——
//     spec 的该端点没有 page/page_size，多包一层会让前端解析失败。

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

// cpuModelFetch 组装一个只挂 CPU 型号路由的 router。
type cpuModelFetch struct {
	router *chi.Mux
	repo   *stubCpuModelRepo
}

// newCpuModelFetch 构造测试用 router。
//
// `claims` 为 nil 表示「无认证信息」（claimsFrom 返回 false）；
// 传 claims 时模拟已通过中间件注入。
func newCpuModelFetch(t *testing.T, claims *authz.Claims, repo *stubCpuModelRepo) *cpuModelFetch {
	t.Helper()
	svc := mustCpuModelService(t, repo)
	h, err := NewAdminCpuModelHandler(AdminCpuModelDeps{
		Models: svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewAdminCpuModelHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdminCpuModel(r)
	return &cpuModelFetch{router: r, repo: repo}
}

// do 发起一次请求。
func (f *cpuModelFetch) do(method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

// adminCpuModelFetch 构造带管理端 claims 的夹具。
func adminCpuModelFetch(t *testing.T, repo *stubCpuModelRepo) *cpuModelFetch {
	t.Helper()
	return newCpuModelFetch(t, adminClaims(), repo)
}

// ── 构造器 ──────────────────────────────────────────────────────────────

// TestNewAdminCpuModelHandlerFailClosed 任一依赖为 nil 都拒绝构造。
func TestNewAdminCpuModelHandlerFailClosed(t *testing.T) {
	if _, err := NewAdminCpuModelHandler(AdminCpuModelDeps{}); err == nil {
		t.Fatal("Models 为 nil 应拒绝构造")
	}
	svc := mustCpuModelService(t, &stubCpuModelRepo{})
	if _, err := NewAdminCpuModelHandler(AdminCpuModelDeps{Models: svc}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 应拒绝构造")
	}
	if _, err := NewAdminCpuModelHandler(AdminCpuModelDeps{
		Models: svc, ClaimsFrom: stubClaimsFrom,
	}); err != nil {
		t.Fatalf("完整依赖应允许构造: %v", err)
	}
}

// ── 401 / 403：逐端点 ───────────────────────────────────────────────────

// TestAdminCpuModelRequiresAdmin 四条端点缺 claims → 401；client 令牌 → 403。
func TestAdminCpuModelRequiresAdmin(t *testing.T) {
	endpoints := []struct{ method, path, body string }{
		{http.MethodGet, "/admin/cpu_models", ""},
		{http.MethodPost, "/admin/cpu_models", `{"name":"EPYC 9654","cores":96}`},
		{http.MethodPatch, "/admin/cpu_models/1", `{"name":"EPYC 9654"}`},
		{http.MethodDelete, "/admin/cpu_models/1", ""},
	}
	for _, ep := range endpoints {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			// 无 claims → 401
			f := newCpuModelFetch(t, nil, &stubCpuModelRepo{})
			rec := f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims")

			// client 令牌 → 403
			f = newCpuModelFetch(t, clientClaims("508"), &stubCpuModelRepo{})
			rec = f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌")
		})
	}
}

// ── GET 列表 ────────────────────────────────────────────────────────────

// TestAdminListCpuModelsSuccess 返回 `{data:[...]}`，不是分页信封。
func TestAdminListCpuModelsSuccess(t *testing.T) {
	repo := &stubCpuModelRepo{items: []CpuModel{
		{ID: 1, Code: "epyc-9654", Vendor: "AMD", ModelName: "EPYC 9654", Cores: 96, Threads: 192,
			BaseClockMhz: int16Ptr(2400), BoostClockMhz: int16Ptr(3700), Enabled: true, SortOrder: 1},
		{ID: 2, Code: "xeon-8468", Vendor: "Intel", ModelName: "Xeon Platinum 8468", Cores: 48, Threads: 96,
			Enabled: false, SortOrder: 2},
	}}
	f := adminCpuModelFetch(t, repo)
	rec := f.do(http.MethodGet, "/admin/cpu_models", "")

	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	// 列表是 `{code,message,data:[...]}`（与 admin/product_types 同一形状）；
	// 分页信封才是 `data:{list,total,...}`，这里断言没有多包一层。
	var raw struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if !strings.HasPrefix(string(raw.Data), "[") {
		t.Fatalf("data 应为数组（spec 无 page 参数），实际 %s", raw.Data)
	}
	body := decodeData[[]cpuModelResponse](t, rec)
	if len(body) != 2 {
		t.Fatalf("应返回 2 条，实际 %d", len(body))
	}
	// 已下架型号必须出现：管理端要能看到并重新启用
	if body[1].Enabled {
		t.Fatal("已下架型号应保留在列表中且 enabled=false")
	}
}

// TestAdminListCpuModelsEmptyIsArray 空列表序列化为 [] 而不是 null。
func TestAdminListCpuModelsEmptyIsArray(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{})
	rec := f.do(http.MethodGet, "/admin/cpu_models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("空列表应为 []，实际 %s", rec.Body.String())
	}
}

// TestAdminListCpuModelsRepoFailureIs500 仓储故障 → 500。
func TestAdminListCpuModelsRepoFailureIs500(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{listErr: errors.New("connection reset")})
	rec := f.do(http.MethodGet, "/admin/cpu_models", "")
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "连接断开")
}

// ── POST 新建 ───────────────────────────────────────────────────────────

// TestAdminCreateCpuModelSuccess 201 + Location + 型号体。
func TestAdminCreateCpuModelSuccess(t *testing.T) {
	repo := &stubCpuModelRepo{}
	f := adminCpuModelFetch(t, repo)
	rec := f.do(http.MethodPost, "/admin/cpu_models",
		`{"name":"EPYC 9654","vendor":"AMD","cores":96,"threads":192,"base_clock_mhz":2400}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/admin/cpu_models/1" {
		t.Fatalf("Location 不符: %q", loc)
	}
	body := decodeData[map[string]json.RawMessage](t, rec)
	if string(body["id"]) != `"1"` {
		t.Fatalf("id 应为字符串 \"1\"，实际 %s", body["id"])
	}
	if string(body["name"]) != `"EPYC 9654"` {
		t.Fatalf("name 不符: %s", body["name"])
	}
	if repo.created == nil || repo.created.Code == nil || *repo.created.Code != "epyc-9654" {
		t.Fatalf("code 应推导为 epyc-9654，实际 %+v", repo.created)
	}
}

// TestAdminCreateCpuModelMissingName name 缺失 → 422 且字段指向 name。
func TestAdminCreateCpuModelMissingName(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{})
	rec := f.do(http.MethodPost, "/admin/cpu_models", `{"cores":96}`)
	p := decodeProblem(t, rec)
	if rec.Code != http.StatusUnprocessableEntity || p.Code != errs.CodePLTValidationFailed {
		t.Fatalf("应 422，实际 %d / %s", rec.Code, p.Code)
	}
	if !hasFieldError(p, "name") {
		t.Fatalf("字段级错误应指向 name，实际 %+v", p.Errors)
	}
}

// TestAdminCreateCpuModelMissingCores cores 缺失 → 422（库里 CHECK 不能兜成人话）。
func TestAdminCreateCpuModelMissingCores(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{})
	rec := f.do(http.MethodPost, "/admin/cpu_models", `{"name":"EPYC 9654"}`)
	p := decodeProblem(t, rec)
	if rec.Code != http.StatusUnprocessableEntity || !hasFieldError(p, "cores") {
		t.Fatalf("应 422 且指向 cores，实际 %d / %+v", rec.Code, p.Errors)
	}
}

// TestAdminCreateCpuModelRejectsNegativeCores 负 cores 必须 422（不得回绕成 65535）。
func TestAdminCreateCpuModelRejectsNegativeCores(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{})
	rec := f.do(http.MethodPost, "/admin/cpu_models", `{"name":"EPYC","cores":-1}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "负 cores")
}

// TestAdminCreateCpuModelRejectsUnknownField 未知字段必须 422。
func TestAdminCreateCpuModelRejectsUnknownField(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{})
	rec := f.do(http.MethodPost, "/admin/cpu_models",
		`{"name":"EPYC 9654","cores":96,"cpu_model_name":"typo"}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "未知字段")
}

// TestAdminCreateCpuModelCodeConflictIs409 code 撞 uk_code → 409。
func TestAdminCreateCpuModelCodeConflictIs409(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{createErr: ErrCpuModelCodeConflict})
	rec := f.do(http.MethodPost, "/admin/cpu_models", `{"name":"EPYC 9654","cores":96}`)
	requireProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict, "code 冲突")
}

// TestAdminCreateCpuModelRepoFailureIs500 仓储故障 → 500。
func TestAdminCreateCpuModelRepoFailureIs500(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{createErr: errors.New("disk full")})
	rec := f.do(http.MethodPost, "/admin/cpu_models", `{"name":"EPYC 9654","cores":96}`)
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "磁盘满")
}

// ── PATCH 修改 ──────────────────────────────────────────────────────────

// TestAdminUpdateCpuModelSuccess 200 + 合并后的型号体。
func TestAdminUpdateCpuModelSuccess(t *testing.T) {
	repo := &stubCpuModelRepo{current: &CpuModel{
		ID: 7, Code: "epyc-9654", Vendor: "AMD", ModelName: "EPYC 9654",
		Cores: 96, Threads: 192, Enabled: true,
		BaseClockMhz: int16Ptr(2400),
	}}
	f := adminCpuModelFetch(t, repo)
	rec := f.do(http.MethodPatch, "/admin/cpu_models/7", `{"name":"EPYC 9654X","sort_order":5}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeData[map[string]json.RawMessage](t, rec)
	if string(body["name"]) != `"EPYC 9654X"` {
		t.Fatalf("name 应更新，实际 %s", body["name"])
	}
	if string(body["sort_order"]) != "5" {
		t.Fatalf("sort_order 应更新，实际 %s", body["sort_order"])
	}
	// 未提交的字段保持现值
	if string(body["base_clock_mhz"]) != "2400" {
		t.Fatalf("未提交的基础频率应保留 2400，实际 %s", body["base_clock_mhz"])
	}
	if repo.updated == nil || repo.updated.BaseClockMhz.Set {
		t.Fatalf("未提交的频率字段不应被标记为 Set: %+v", repo.updated)
	}
}

// TestAdminUpdateCpuModelNullClockClears 显式 null 必须清空频率（三态第二态）。
func TestAdminUpdateCpuModelNullClockClears(t *testing.T) {
	repo := &stubCpuModelRepo{current: &CpuModel{
		ID: 7, Code: "epyc-9654", ModelName: "EPYC 9654",
		Cores: 96, Threads: 192, Enabled: true, BaseClockMhz: int16Ptr(2400),
	}}
	f := adminCpuModelFetch(t, repo)
	rec := f.do(http.MethodPatch, "/admin/cpu_models/7", `{"base_clock_mhz":null}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.updated == nil || !repo.updated.BaseClockMhz.Set || repo.updated.BaseClockMhz.Value != nil {
		t.Fatalf("null 应被解析为 Set=true, Value=nil，实际 %+v", repo.updated)
	}
	body := decodeData[map[string]json.RawMessage](t, rec)
	if string(body["base_clock_mhz"]) != "null" {
		t.Fatalf("响应里基础频率应为 null，实际 %s", body["base_clock_mhz"])
	}
}

// TestAdminUpdateCpuModelNotFoundIs404 型号不存在 → 404。
func TestAdminUpdateCpuModelNotFoundIs404(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{})
	rec := f.do(http.MethodPatch, "/admin/cpu_models/999", `{"name":"x"}`)
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "型号不存在")
}

// TestAdminUpdateCpuModelBadPathID 非数字 ID → 422。
func TestAdminUpdateCpuModelBadPathID(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{})
	rec := f.do(http.MethodPatch, "/admin/cpu_models/abc", `{"name":"x"}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "非数字 ID")
}

// TestAdminUpdateCpuModelThreadsInvariantIs422 只改 cores 让 threads 非法 → 422。
func TestAdminUpdateCpuModelThreadsInvariantIs422(t *testing.T) {
	repo := &stubCpuModelRepo{current: &CpuModel{
		ID: 7, Code: "epyc-9654", ModelName: "EPYC 9654", Cores: 96, Threads: 128, Enabled: true,
	}}
	f := adminCpuModelFetch(t, repo)
	rec := f.do(http.MethodPatch, "/admin/cpu_models/7", `{"cores":256}`)
	p := decodeProblem(t, rec)
	if rec.Code != http.StatusUnprocessableEntity || !hasFieldError(p, "threads") {
		t.Fatalf("应 422 且指向 threads，实际 %d / %+v", rec.Code, p.Errors)
	}
}

// TestAdminUpdateCpuModelRepoFailureIs500 仓储故障 → 500。
func TestAdminUpdateCpuModelRepoFailureIs500(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{updateErr: errors.New("deadlock found")})
	rec := f.do(http.MethodPatch, "/admin/cpu_models/7", `{"name":"x"}`)
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "死锁")
}

// ── DELETE ─────────────────────────────────────────────────────────────

// TestAdminDeleteCpuModelSuccess 204，无 body。
func TestAdminDeleteCpuModelSuccess(t *testing.T) {
	repo := &stubCpuModelRepo{current: &CpuModel{ID: 5, Code: "epyc-9654", Cores: 96, Threads: 192}}
	f := adminCpuModelFetch(t, repo)
	rec := f.do(http.MethodDelete, "/admin/cpu_models/5", "")

	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 不应有 body，实际 %q", rec.Body.String())
	}
	if repo.deleteID != 5 {
		t.Fatalf("删除 ID 应为 5，实际 %d", repo.deleteID)
	}
}

// TestAdminDeleteCpuModelNotFoundIs404 型号不存在 → 404。
func TestAdminDeleteCpuModelNotFoundIs404(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{})
	rec := f.do(http.MethodDelete, "/admin/cpu_models/999", "")
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "型号不存在")
}

// TestAdminDeleteCpuModelInUseIs409 仍被商品引用 → 409。
func TestAdminDeleteCpuModelInUseIs409(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{deleteErr: ErrCpuModelInUse})
	rec := f.do(http.MethodDelete, "/admin/cpu_models/5", "")
	p := decodeProblem(t, rec)
	if rec.Code != http.StatusConflict || p.Code != errs.CodeIDNConflict {
		t.Fatalf("应 409，实际 %d / %s", rec.Code, p.Code)
	}
	if !strings.Contains(p.Detail, "商品") {
		t.Fatalf("409 的 detail 应说明被商品引用，实际 %q", p.Detail)
	}
}

// TestAdminDeleteCpuModelRepoFailureIs500 仓储故障 → 500。
func TestAdminDeleteCpuModelRepoFailureIs500(t *testing.T) {
	f := adminCpuModelFetch(t, &stubCpuModelRepo{deleteErr: errors.New("disk full")})
	rec := f.do(http.MethodDelete, "/admin/cpu_models/5", "")
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "磁盘满")
}

// ── 响应形状 ────────────────────────────────────────────────────────────

// TestCpuModelResponseJSONShape 响应字段名与形状（spec 四字段 + 附加字段）。
func TestCpuModelResponseJSONShape(t *testing.T) {
	repo := &stubCpuModelRepo{items: []CpuModel{{
		ID: 1, Code: "epyc-9654", Vendor: "AMD", ModelName: "EPYC 9654",
		Cores: 96, Threads: 192, Enabled: true, Remark: "2P only",
	}}}
	f := adminCpuModelFetch(t, repo)
	rec := f.do(http.MethodGet, "/admin/cpu_models", "")

	// 用原始 JSON 读字段集合：解码进结构体会把「缺字段」变成零值，
	// 恰好掩盖本用例要断言的「字段是否存在」。
	var raw struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(raw.Data) != 1 {
		t.Fatalf("应返回 1 条，实际 %d", len(raw.Data))
	}
	item := raw.Data[0] // spec 声明的四个字段必须存在
	for _, key := range []string{"id", "name", "vendor", "cores"} {
		if _, ok := item[key]; !ok {
			t.Fatalf("响应缺 spec 字段 %q；实际字段：%v", key, keysOf(item))
		}
	}
	// 附加字段（库里有的列）也必须输出
	for _, key := range []string{"code", "threads", "base_clock_mhz", "boost_clock_mhz", "enabled", "sort_order", "remark"} {
		if _, ok := item[key]; !ok {
			t.Fatalf("响应缺附加字段 %q；实际字段：%v", key, keysOf(item))
		}
	}
	// 不允许泄露内部列名 / PII
	for _, forbidden := range []string{"model_name", "is_enabled", "created_at_ms", "password", "secret", "token"} {
		if _, ok := item[forbidden]; ok {
			t.Fatalf("响应不应包含字段 %q", forbidden)
		}
	}
}
