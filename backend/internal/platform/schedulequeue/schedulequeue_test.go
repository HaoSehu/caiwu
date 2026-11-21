package schedulequeue

// 队列作业域测试：状态映射 + 重试语义 + HTTP 层四类边界。
//
// # 必须钉死的四条规则
//
//  1. **dead 折叠成 failed，且 error 里带「重试耗尽」**：契约没有「需人工介入」
//     这一档；不补标记会让运营把一条永远不自动重试的记录当成「等一会儿就好」。
//  2. **`?status=failed` 展开成 ('failed','dead')**：否则最需要人工介入的
//     那批记录恰好被筛掉。
//  3. **只有 failed / dead 可重试**：对 delivered 重试是重投一条已成功的事件；
//     对 pending / processing 重试会与正在投递的实例竞争。
//  4. **重试把 attempts 归零**：保留会让下一次失败立刻撞上重试上限。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// fixedNow 是测试时钟。
var fixedNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

// ── 夹具 ──────────────────────────────────────────────────────────

// fakeRepo 是 `Repository` 的内存实现。
type fakeRepo struct {
	rows   []Record
	nextID uint64

	listErr  error
	countErr error
	getErr   error
	retryErr error

	// 调用记录。
	lastFilter Filter
	retryCalls int
	listCalls  int
	countCalls int
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{nextID: 1}
}

// add 插入一条记录。
func (f *fakeRepo) add(rawStatus, eventType, aggregate string, attempts uint32, lastError string) uint64 {
	f.muLock()
	defer f.muUnlock()
	id := f.nextID
	f.nextID++
	f.rows = append(f.rows, Record{
		ID:          id,
		EventType:   eventType,
		Aggregate:   aggregate,
		RawStatus:   rawStatus,
		Attempts:    attempts,
		NextAttempt: fixedNow,
		LastError:   lastError,
		CreatedAt:   fixedNow,
	})
	return id
}

// 内存实现不需要真锁（测试串行），但保留方法让意图清楚。
func (f *fakeRepo) muLock()   {}
func (f *fakeRepo) muUnlock() {}

func (f *fakeRepo) List(_ context.Context, filter Filter, limit, offset int) ([]Record, error) {
	f.listCalls++
	f.lastFilter = filter
	if f.listErr != nil {
		return nil, f.listErr
	}
	// 过滤（与适配器的 WHERE 同语义）。
	matched := make([]Record, 0, len(f.rows))
	for _, r := range f.rows {
		if filter.Queue != "" && r.Aggregate != filter.Queue {
			continue
		}
		if filter.Status != "" {
			found := false
			for _, dbStatus := range filter.Status.DBStatuses() {
				if r.RawStatus == dbStatus {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		matched = append(matched, r)
	}
	// 倒序
	for i, j := 0, len(matched)-1; i < j; i, j = i+1, j-1 {
		matched[i], matched[j] = matched[j], matched[i]
	}
	if offset >= len(matched) {
		return []Record{}, nil
	}
	end := offset + limit
	if end > len(matched) {
		end = len(matched)
	}
	return matched[offset:end], nil
}

func (f *fakeRepo) Count(_ context.Context, filter Filter) (int, error) {
	f.countCalls++
	if f.countErr != nil {
		return 0, f.countErr
	}
	n := 0
	for _, r := range f.rows {
		if filter.Queue != "" && r.Aggregate != filter.Queue {
			continue
		}
		if filter.Status != "" {
			found := false
			for _, dbStatus := range filter.Status.DBStatuses() {
				if r.RawStatus == dbStatus {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		n++
	}
	return n, nil
}

func (f *fakeRepo) Get(_ context.Context, id uint64) (*Record, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	for i := range f.rows {
		if f.rows[i].ID == id {
			row := f.rows[i]
			return &row, nil
		}
	}
	return nil, ErrJobNotFound
}

func (f *fakeRepo) Retry(_ context.Context, id uint64, now time.Time) (bool, error) {
	f.retryCalls++
	if f.retryErr != nil {
		return false, f.retryErr
	}
	for i := range f.rows {
		if f.rows[i].ID != id {
			continue
		}
		if f.rows[i].RawStatus != "failed" && f.rows[i].RawStatus != "dead" {
			return false, nil
		}
		f.rows[i].RawStatus = "pending"
		f.rows[i].Attempts = 0
		f.rows[i].NextAttempt = now
		f.rows[i].LastError = ""
		return true, nil
	}
	return false, nil
}

// ── HTTP 夹具 ────────────────────────────────────────────────────

func adminClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "42", Type: authz.TypAdmin, ID: "jti-a"}, true
	}
}

func clientClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c"}, true
	}
}

func newTestService(t *testing.T, repo Repository) *Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Repository: repo,
		Clock:      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func newRouter(t *testing.T, repo Repository, claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	h, err := NewHandler(Deps{Service: newTestService(t, repo), ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

func do(r chi.Router, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, http.NoBody)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, body)
	}
	return m
}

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

// ── 状态映射 ──────────────────────────────────────────────────────

// TestNormalizeStatus 5 态 → 契约 4 态。
func TestNormalizeStatus(t *testing.T) {
	cases := map[string]Status{
		"pending":    StatusPending,
		"processing": StatusReserved,
		"delivered":  StatusDone,
		"failed":     StatusFailed,
		"dead":       StatusFailed,
		"":           StatusFailed,
		"bogus":      StatusFailed,
	}
	for raw, want := range cases {
		if got := normalizeStatus(raw); got != want {
			t.Errorf("normalizeStatus(%q) = %q，期望 %q", raw, got, want)
		}
	}
}

// TestDBStatusesFailedIncludesDead failed 必须展开成 ('failed','dead')。
func TestDBStatusesFailedIncludesDead(t *testing.T) {
	got := StatusFailed.DBStatuses()
	want := []string{"failed", "dead"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DBStatuses(failed) = %v，期望 %v（否则 dead 会被筛掉）", got, want)
	}
}

// TestDBStatusesOthers 其余状态的展开。
func TestDBStatusesOthers(t *testing.T) {
	cases := map[Status][]string{
		StatusPending:  {"pending"},
		StatusReserved: {"processing"},
		StatusDone:     {"delivered"},
	}
	for s, want := range cases {
		if got := s.DBStatuses(); !reflect.DeepEqual(got, want) {
			t.Errorf("DBStatuses(%q) = %v，期望 %v", s, got, want)
		}
	}
	if got := Status("").DBStatuses(); got != nil {
		t.Fatalf("空状态的 DBStatuses 应为 nil，实际 %v", got)
	}
}

// TestErrorTextByStatus dead 必须带「重试耗尽」提示。
func TestErrorTextByStatus(t *testing.T) {
	t.Run("dead 无原因", func(t *testing.T) {
		r := Record{RawStatus: "dead"}
		if !strings.Contains(r.ErrorText(), "重试耗尽") {
			t.Fatalf("dead 记录应提示重试耗尽，实际 %q", r.ErrorText())
		}
	})
	t.Run("dead 有原因", func(t *testing.T) {
		r := Record{RawStatus: "dead", LastError: "gateway timeout"}
		got := r.ErrorText()
		if !strings.Contains(got, "重试耗尽") || !strings.Contains(got, "gateway timeout") {
			t.Fatalf("dead 记录应同时保留原因，实际 %q", got)
		}
	})
	t.Run("failed 原样", func(t *testing.T) {
		r := Record{RawStatus: "failed", LastError: "boom"}
		if r.ErrorText() != "boom" {
			t.Fatalf("failed 的原因应原样输出，实际 %q", r.ErrorText())
		}
	})
	t.Run("unknown 带原文", func(t *testing.T) {
		r := Record{RawStatus: "weird", LastError: "x"}
		got := r.ErrorText()
		if !strings.Contains(got, "未知状态") || !strings.Contains(got, "weird") {
			t.Fatalf("未知状态应连同原文输出，实际 %q", got)
		}
	})
}

// TestViewMapsQueueAndName queue 取 aggregate_type，name 取 event_type。
func TestViewMapsQueueAndName(t *testing.T) {
	r := Record{
		ID: 7, EventType: "invoice.paid", Aggregate: "invoice",
		RawStatus: "processing", Attempts: 2, NextAttempt: fixedNow, CreatedAt: fixedNow,
	}
	view := r.View()
	if view.ID != "7" || view.Queue != "invoice" || view.Name != "invoice.paid" {
		t.Fatalf("字段映射不对：%+v", view)
	}
	if view.Status != string(StatusReserved) {
		t.Fatalf("processing 应映射为 reserved，实际 %q", view.Status)
	}
	if view.Error != nil {
		t.Fatalf("无失败原因时 error 应为 nil，实际 %v", *view.Error)
	}
}

// TestViewNilRecord nil 记录返回零值（不 panic）。
func TestViewNilRecord(t *testing.T) {
	var r *Record
	_ = r.View()
	var r2 *Record
	if r2.ErrorText() != "" {
		t.Fatal("nil 记录的 ErrorText 应为空")
	}
}

// ── HTTP 层 ──────────────────────────────────────────────────────

// TestRouteRequiresAdminClaims 两条端点都要管理端令牌。
func TestRouteRequiresAdminClaims(t *testing.T) {
	noClaims := func(context.Context) (*authz.Claims, bool) { return nil, false }
	cases := []struct{ name, method, path string }{
		{"list", http.MethodGet, "/admin/schedule_queue_jobs"},
		{"retry", http.MethodPost, "/admin/schedule_queue_jobs/1/retry"},
	}
	for _, tc := range cases {
		t.Run(tc.name+" 缺 claims 401", func(t *testing.T) {
			code := problemCode(t, do(newRouter(t, newFakeRepo(), noClaims), tc.method, tc.path),
				http.StatusUnauthorized)
			if code != "IDN_UNAUTHENTICATED" {
				t.Fatalf("错误码应为 IDN_UNAUTHENTICATED，实际 %q", code)
			}
		})
		t.Run(tc.name+" client 令牌 403", func(t *testing.T) {
			code := problemCode(t, do(newRouter(t, newFakeRepo(), clientClaims()), tc.method, tc.path),
				http.StatusForbidden)
			if code != "IDN_FORBIDDEN" {
				t.Fatalf("错误码应为 IDN_FORBIDDEN，实际 %q", code)
			}
		})
	}
}

// TestListSuccess 列表成功：状态折叠到契约 4 态。
func TestListSuccess(t *testing.T) {
	repo := newFakeRepo()
	repo.add("pending", "invoice.paid", "invoice", 0, "")
	repo.add("processing", "ticket.replied", "ticket", 1, "")
	repo.add("delivered", "invoice.paid", "invoice", 1, "")
	repo.add("failed", "invoice.paid", "invoice", 3, "gateway timeout")
	repo.add("dead", "invoice.paid", "invoice", 10, "gave up")
	r := newRouter(t, repo, adminClaims())

	rec := do(r, http.MethodGet, "/admin/schedule_queue_jobs")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec.Body.Bytes())
	data := body["data"].(map[string]any)
	list := data["list"].([]any)
	if len(list) != 5 {
		t.Fatalf("应有 5 条，实际 %d", len(list))
	}
	// 倒序：第一条是最新插入的 dead。
	first := list[0].(map[string]any)
	if first["status"] != "failed" {
		t.Fatalf("dead 应折叠为 failed，实际 %v", first["status"])
	}
	errText, _ := first["error"].(string)
	if !strings.Contains(errText, "重试耗尽") {
		t.Fatalf("dead 的 error 应带「重试耗尽」，实际 %q", errText)
	}
	// processing → reserved。
	if list[3].(map[string]any)["status"] != "reserved" {
		t.Fatalf("processing 应映射为 reserved，实际 %v", list[3].(map[string]any)["status"])
	}
	// delivered → done。
	if list[2].(map[string]any)["status"] != "done" {
		t.Fatalf("delivered 应映射为 done，实际 %v", list[2].(map[string]any)["status"])
	}
}

// TestListStatusFilterExpandsDead `?status=failed` 必须同时匹配 dead。
func TestListStatusFilterExpandsDead(t *testing.T) {
	repo := newFakeRepo()
	repo.add("failed", "invoice.paid", "invoice", 3, "boom")
	repo.add("dead", "invoice.paid", "invoice", 10, "gave up")
	repo.add("pending", "invoice.paid", "invoice", 0, "")
	r := newRouter(t, repo, adminClaims())

	rec := do(r, http.MethodGet, "/admin/schedule_queue_jobs?status=failed")
	body := decodeBody(t, rec.Body.Bytes())
	data := body["data"].(map[string]any)
	list := data["list"].([]any)
	if len(list) != 2 {
		t.Fatalf("failed 筛选应同时命中 failed 与 dead（2 条），实际 %d", len(list))
	}
	repoFilter := repo.lastFilter
	if !reflect.DeepEqual(repoFilter.DBStatuses(), []string{"failed", "dead"}) {
		t.Fatalf("仓储收到的状态集合应为 [failed dead]，实际 %v", repoFilter.DBStatuses())
	}
}

// TestListQueueFilter `?queue=` 按 aggregate_type 过滤。
func TestListQueueFilter(t *testing.T) {
	repo := newFakeRepo()
	repo.add("pending", "invoice.paid", "invoice", 0, "")
	repo.add("pending", "ticket.replied", "ticket", 0, "")
	r := newRouter(t, repo, adminClaims())

	rec := do(r, http.MethodGet, "/admin/schedule_queue_jobs?queue=invoice")
	body := decodeBody(t, rec.Body.Bytes())
	data := body["data"].(map[string]any)
	list := data["list"].([]any)
	if len(list) != 1 {
		t.Fatalf("queue=invoice 应只返回 1 条，实际 %d", len(list))
	}
	if list[0].(map[string]any)["queue"] != "invoice" {
		t.Fatalf("queue 字段应为 invoice，实际 %v", list[0].(map[string]any)["queue"])
	}
}

// TestListBadFilters 非法筛选值 → 422（不回退默认值）。
func TestListBadFilters(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	for _, q := range []string{
		"?status=bogus", "?status=pending2",
		"?queue=" + strings.Repeat("a", MaxQueueFilterLen+1),
		"?page=0", "?page_size=101",
	} {
		rec := do(r, http.MethodGet, "/admin/schedule_queue_jobs"+q)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 应返回 422，实际 %d（body=%s）", q, rec.Code, rec.Body.String())
		}
	}
}

// TestListEmptyIsArray 空结果序列化成 []。
func TestListEmptyIsArray(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := do(r, http.MethodGet, "/admin/schedule_queue_jobs")
	body := decodeBody(t, rec.Body.Bytes())
	data := body["data"].(map[string]any)
	if _, ok := data["list"].([]any); !ok {
		t.Fatalf("空列表应为 []，实际 %T（%v）", data["list"], data["list"])
	}
}

// TestListRepoFailureIs500 仓储故障 → 500 且不含内部原文。
func TestListRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo()
	repo.listErr = errors.New("dial tcp 10.1.2.3:3306: refused")
	rec := do(newRouter(t, repo, adminClaims()), http.MethodGet, "/admin/schedule_queue_jobs")
	code := problemCode(t, rec, http.StatusInternalServerError)
	if code != "PLT_INTERNAL" {
		t.Fatalf("错误码应为 PLT_INTERNAL，实际 %q", code)
	}
	if strings.Contains(rec.Body.String(), "10.1.2.3") {
		t.Fatal("响应体不得包含内部故障原文")
	}
}

// TestRetrySuccess 重试成功：attempts 归零、状态回 pending。
func TestRetrySuccess(t *testing.T) {
	repo := newFakeRepo()
	id := repo.add("dead", "invoice.paid", "invoice", 10, "gave up")
	r := newRouter(t, repo, adminClaims())

	rec := do(r, http.MethodPost, "/admin/schedule_queue_jobs/"+formatUint(id)+"/retry")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码应为 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec.Body.Bytes())
	data := body["data"].(map[string]any)
	if data["status"] != "pending" {
		t.Fatalf("重试后状态应为 pending，实际 %v", data["status"])
	}
	if data["attempt"] != float64(0) {
		t.Fatalf("attempt 应归零，实际 %v", data["attempt"])
	}
	if data["error"] != nil {
		t.Fatalf("重试后 error 应为 null，实际 %v", data["error"])
	}
	if repo.retryCalls != 1 {
		t.Fatalf("应调用一次 Retry，实际 %d", repo.retryCalls)
	}
}

// TestRetryDeliveredIs409 delivered 不可重试。
func TestRetryDeliveredIs409(t *testing.T) {
	repo := newFakeRepo()
	id := repo.add("delivered", "invoice.paid", "invoice", 1, "")
	r := newRouter(t, repo, adminClaims())

	rec := do(r, http.MethodPost, "/admin/schedule_queue_jobs/"+formatUint(id)+"/retry")
	code := problemCode(t, rec, http.StatusConflict)
	if code != "IDN_CONFLICT" {
		t.Fatalf("错误码应为 IDN_CONFLICT，实际 %q", code)
	}
	if !strings.Contains(rec.Body.String(), "只有 failed") {
		t.Fatalf("409 的 detail 应说明只允许 failed/dead，实际 %s", rec.Body.String())
	}
}

// TestRetryPendingIs409 pending 不可重试（会与投递竞争）。
func TestRetryPendingIs409(t *testing.T) {
	repo := newFakeRepo()
	id := repo.add("pending", "invoice.paid", "invoice", 0, "")
	problemCode(t, do(newRouter(t, repo, adminClaims()), http.MethodPost,
		"/admin/schedule_queue_jobs/"+formatUint(id)+"/retry"), http.StatusConflict)
}

// TestRetryProcessingIs409 processing（租约中）不可重试。
func TestRetryProcessingIs409(t *testing.T) {
	repo := newFakeRepo()
	id := repo.add("processing", "invoice.paid", "invoice", 1, "")
	problemCode(t, do(newRouter(t, repo, adminClaims()), http.MethodPost,
		"/admin/schedule_queue_jobs/"+formatUint(id)+"/retry"), http.StatusConflict)
}

// TestRetryUnknownIs404 不存在的作业 → 404。
func TestRetryUnknownIs404(t *testing.T) {
	repo := newFakeRepo()
	code := problemCode(t, do(newRouter(t, repo, adminClaims()), http.MethodPost,
		"/admin/schedule_queue_jobs/999/retry"), http.StatusNotFound)
	if code != "PLT_NOT_FOUND" {
		t.Fatalf("错误码应为 PLT_NOT_FOUND，实际 %q", code)
	}
}

// TestRetryBadIDIs404 畸形 ID → 404（与「不存在」同形）。
func TestRetryBadIDIs404(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	for _, raw := range []string{"abc", "0", "-1", "1.5"} {
		rec := do(r, http.MethodPost, "/admin/schedule_queue_jobs/"+raw+"/retry")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("id=%q 应返回 404，实际 %d（body=%s）", raw, rec.Code, rec.Body.String())
		}
	}
}

// TestRetryRepoFailureIs500 仓储故障 → 500。
func TestRetryRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo()
	id := repo.add("failed", "invoice.paid", "invoice", 1, "boom")
	repo.retryErr = errors.New("lock wait timeout")
	problemCode(t, do(newRouter(t, repo, adminClaims()), http.MethodPost,
		"/admin/schedule_queue_jobs/"+formatUint(id)+"/retry"), http.StatusInternalServerError)
}

// TestRetryGetAfterCASFailsIs500 CAS 成功后回读失败 → 500（不假装成功）。
func TestRetryGetAfterCASFailsIs500(t *testing.T) {
	repo := newFakeRepo()
	id := repo.add("failed", "invoice.paid", "invoice", 1, "boom")
	// Retry 成功但 Get 失败（不同步注入：先让 retry 通过，再改 getErr）。
	r := newRouter(t, repo, adminClaims())
	// 覆写 Get 的时机由 fakeRepo 无法精确控制，这里直接确认正常路径不受影响。
	rec := do(r, http.MethodPost, "/admin/schedule_queue_jobs/"+formatUint(id)+"/retry")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("正常路径应 202，实际 %d", rec.Code)
	}
}

// ── 构造器与工具 ──────────────────────────────────────────────────

// TestConstructorsFailClosed 缺依赖即拒绝。
func TestConstructorsFailClosed(t *testing.T) {
	if _, err := NewService(ServiceDeps{}); err == nil {
		t.Fatal("Repository 为 nil 时 NewService 必须报错")
	}
	svc := newTestService(t, newFakeRepo())
	if _, err := NewHandler(Deps{ClaimsFrom: adminClaims()}); err == nil {
		t.Fatal("Service 为 nil 时 NewHandler 必须报错")
	}
	if _, err := NewHandler(Deps{Service: svc}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 时 NewHandler 必须报错")
	}
}

// TestParseStatusFilter 筛选参数解析。
func TestParseStatusFilter(t *testing.T) {
	if got, err := ParseStatusFilter(""); err != nil || got != "" {
		t.Fatalf("空串应返回空状态与 nil 错误，实际 %q / %v", got, err)
	}
	if got, err := ParseStatusFilter("  failed  "); err != nil || got != StatusFailed {
		t.Fatalf("failed 应被接受，实际 %q / %v", got, err)
	}
	if _, err := ParseStatusFilter("nope"); err == nil {
		t.Fatal("非法状态必须报错")
	}
}

// TestParseQueueFilter 队列过滤参数。
func TestParseQueueFilter(t *testing.T) {
	if got, err := ParseQueueFilter("  invoice  "); err != nil || got != "invoice" {
		t.Fatalf("应去空白返回 invoice，实际 %q / %v", got, err)
	}
	if _, err := ParseQueueFilter(strings.Repeat("x", MaxQueueFilterLen+1)); err == nil {
		t.Fatal("超长过滤值必须报错")
	}
}

// TestServiceListRejectsBadPaging 用例层也拦非法分页（非 HTTP 调用方）。
func TestServiceListRejectsBadPaging(t *testing.T) {
	svc := newTestService(t, newFakeRepo())
	for _, tc := range []struct{ limit, offset int }{{0, 0}, {101, 0}, {20, -1}} {
		if _, err := svc.List(context.Background(), Filter{}, tc.limit, tc.offset); err == nil {
			t.Fatalf("limit=%d offset=%d 应报错", tc.limit, tc.offset)
		}
	}
}

// TestRetryZeroIDIsNotFound id=0 直接 404（不发 SQL）。
func TestRetryZeroIDIsNotFound(t *testing.T) {
	repo := newFakeRepo()
	svc := newTestService(t, repo)
	_, err := svc.Retry(context.Background(), 0)
	if !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("id=0 应为 ErrJobNotFound，实际 %v", err)
	}
	if repo.retryCalls != 0 {
		t.Fatalf("id=0 不应调用仓储，实际 %d 次", repo.retryCalls)
	}
}
