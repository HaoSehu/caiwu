package logcleanup

// 清理域测试：领域规则 + HTTP 层四类边界（成功 / 401 / 403 / 404 / 409 / 422 / 500）。
//
// # 必须钉死的五条规则
//
//  1. **channel 是闭集**：未登记的值必须 422，且**绝不能**到达仓储
//     （表名拼错的后果是 DELETE 落到错误的表）。
//  2. **容量守卫在创建之前**：超阈值 409，且不留下任何任务
//     （一次被拒绝的请求不该在历史里显示成「清理失败」）。
//  3. **dry_run 默认 true**：缺省即预览。写错默认值会让一次普通调用直接删数据。
//  4. **dry_run 的结果是真实计数**：写 0 会让运营以为「没东西可删」。
//  5. **非 dry_run 走桩执行器**：任务终态是 failed 且原因写明「执行器未接入」，
//     而不是 completed（假装删除成功）。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ──────────────────────────────────────────────────────────

// fixedNow 是测试时钟（UTC 2026-11-21 10:00）。
var fixedNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

// fakeRepo 是 `Repository` 的内存实现。
type fakeRepo struct {
	mu sync.Mutex
	// rows 是任务表（按 ID 升序插入，List 返回倒序）。
	rows []Row
	// nextID 是下一个自增 ID。
	nextID uint64

	// listErr / countErr / getErr / rowsErr / bytesErr 注入故障。
	listErr  error
	countErr error
	getErr   error
	rowsErr  error
	bytesErr error
	// tableBytes 是容量守卫读到的字节数。
	tableBytes uint64
	// countResult 是 CountRowsBefore 的返回值。
	countResult uint64

	// 调用记录（断言用）。
	lastCountChannel Channel
	lastCountBefore  time.Time
	countCalls       int
	bytesCalls       int
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{nextID: 1, tableBytes: 1024, countResult: 42}
}

func (f *fakeRepo) List(_ context.Context, limit, offset int) ([]Row, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// 倒序
	out := make([]Row, 0, len(f.rows))
	for i := len(f.rows) - 1; i >= 0; i-- {
		out = append(out, f.rows[i])
	}
	if offset >= len(out) {
		return []Row{}, nil
	}
	end := offset + limit
	if end > len(out) {
		end = len(out)
	}
	return out[offset:end], nil
}

func (f *fakeRepo) Count(context.Context) (int, error) {
	if f.countErr != nil {
		return 0, f.countErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.rows), nil
}

func (f *fakeRepo) Get(_ context.Context, id uint64) (*Row, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.rows {
		if f.rows[i].ID == id {
			row := f.rows[i]
			return &row, nil
		}
	}
	return nil, ErrTaskNotFound
}

func (f *fakeRepo) CountRowsBefore(
	_ context.Context, channel Channel, before time.Time,
) (uint64, error) {
	f.mu.Lock()
	f.countCalls++
	f.lastCountChannel = channel
	f.lastCountBefore = before
	f.mu.Unlock()
	if f.rowsErr != nil {
		return 0, f.rowsErr
	}
	return f.countResult, nil
}

func (f *fakeRepo) TableBytes(context.Context, Channel) (uint64, error) {
	f.mu.Lock()
	f.bytesCalls++
	f.mu.Unlock()
	if f.bytesErr != nil {
		return 0, f.bytesErr
	}
	return f.tableBytes, nil
}

// addTask 直接插入一条任务（模拟「已存在的清理记录」）。
func (f *fakeRepo) addTask(t *testing.T, channel Channel, before time.Time, dryRun bool, status string, result *result) uint64 {
	t.Helper()
	payload, err := encodePayload(channel, before, dryRun)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	var rawResult json.RawMessage
	if result != nil {
		rawResult, err = encodeResult(result.DeletedRows, result.CapacityGuardPassed)
		if err != nil {
			t.Fatalf("encodeResult: %v", err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextID
	f.nextID++
	f.rows = append(f.rows, Row{
		ID:              id,
		Status:          status,
		ProgressPercent: 0,
		Payload:         payload,
		Result:          rawResult,
		CreatedAt:       fixedNow,
	})
	return id
}

// fakeTasks 是 `TaskRunner` 的内存实现。
//
// **与 fakeRepo 共享同一份「表」**：生产里 `background.Service` 与
// `Repository` 读写的是同一张 `platform_background_tasks`，若测试里用两个
// 互不相通的假实现，「创建后回读」这条路径就永远测不到——
// 而它恰恰是最容易漏的接缝（任务建了但列表查不到）。
type fakeTasks struct {
	repo *fakeRepo

	mu sync.Mutex
	// tasks 是任务状态（ID → status）。
	tasks map[uint64]string
	// results 是 complete 写入的结果。
	results map[uint64]json.RawMessage
	// causes 是 fail 写入的原因。
	causes map[uint64]string
	nextID uint64

	// createErr / claimErr / completeErr / failErr 注入故障。
	createErr   error
	claimErr    error
	completeErr error
	failErr     error
}

func newFakeTasks(repo *fakeRepo) *fakeTasks {
	return &fakeTasks{
		repo:    repo,
		tasks:   make(map[uint64]string),
		results: make(map[uint64]json.RawMessage),
		causes:  make(map[uint64]string),
		nextID:  1,
	}
}

func (f *fakeTasks) Create(
	_ context.Context, kind background.TaskKind, payload any, _ string, _ background.Actor,
) (*background.Task, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	if kind != background.KindLogCleanup {
		return nil, errors.New("测试期望 kind=log_cleanup，得到 " + string(kind))
	}
	// 把 payload 序列化一遍，模拟落库（验证 rawPayload 的 MarshalJSON）。
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextID
	f.nextID++
	f.tasks[id] = "pending"
	// 写进共享「表」，供随后的 Get 回读。
	f.repo.mu.Lock()
	f.repo.rows = append(f.repo.rows, Row{
		ID:        id,
		Status:    "pending",
		Payload:   copyBytes(raw),
		CreatedAt: fixedNow,
	})
	f.repo.mu.Unlock()
	return &background.Task{ID: id, Kind: kind, Status: background.StatusPending}, nil
}

// setStatus 更新共享「表」里的状态（测试替身的核心：一张表两套接口）。
func (f *fakeTasks) setStatus(id uint64, status, errText string, result json.RawMessage) {
	f.repo.mu.Lock()
	defer f.repo.mu.Unlock()
	for i := range f.repo.rows {
		if f.repo.rows[i].ID != id {
			continue
		}
		f.repo.rows[i].Status = status
		if errText != "" {
			f.repo.rows[i].Error = errText
		}
		if len(result) > 0 {
			f.repo.rows[i].Result = copyBytes(result)
		}
		finished := fixedNow
		f.repo.rows[i].FinishedAt = &finished
		return
	}
}

func (f *fakeTasks) Claim(_ context.Context, id uint64) error {
	if f.claimErr != nil {
		return f.claimErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	status, ok := f.tasks[id]
	if !ok {
		return background.ErrTaskNotFound
	}
	if status != "pending" {
		return background.ErrNotPending
	}
	f.tasks[id] = "running"
	f.setStatus(id, "running", "", nil)
	return nil
}

func (f *fakeTasks) Complete(_ context.Context, id uint64, result any) error {
	if f.completeErr != nil {
		return f.completeErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tasks[id] != "running" {
		return background.ErrNotRunning
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	f.tasks[id] = "completed"
	f.results[id] = raw
	f.setStatus(id, "completed", "", raw)
	return nil
}

func (f *fakeTasks) Fail(_ context.Context, id uint64, cause error) error {
	if f.failErr != nil {
		return f.failErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tasks[id] != "running" {
		return background.ErrNotRunning
	}
	f.tasks[id] = "failed"
	f.causes[id] = cause.Error()
	f.setStatus(id, "failed", cause.Error(), nil)
	return nil
}

// status 读取任务状态（测试断言用）。
func (f *fakeTasks) status(id uint64) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tasks[id]
}

// result 读取任务结果（测试断言用）。
func (f *fakeTasks) result(id uint64) json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.results[id]
}

// ── HTTP 夹具 ────────────────────────────────────────────────────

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

// newTestService 构造带固定时钟的服务。
func newTestService(t *testing.T, repo Repository, tasks TaskRunner) *Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Repository: repo,
		Tasks:      tasks,
		Clock:      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// newRouter 构造只含本域路由的 router。
//
// 任务替身由 `forRepo` 从**同一个** repo 构造：生产里
// `background.Service` 与 `Repository` 读写同一张 `platform_background_tasks`，
// 用两个互不相通的假实现会让「创建后回读」这条接缝永远测不到。
func newRouter(t *testing.T, repo Repository, claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	h, err := NewHandler(Deps{
		Service:    newTestService(t, repo, tasksFor(t, repo)),
		ClaimsFrom: claims,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

// newRouterWithTasks 用调用方提供的任务替身构造 router（需要注入故障时用）。
func newRouterWithTasks(
	t *testing.T, repo Repository, tasks TaskRunner, claims func(context.Context) (*authz.Claims, bool),
) chi.Router {
	t.Helper()
	h, err := NewHandler(Deps{
		Service:    newTestService(t, repo, tasks),
		ClaimsFrom: claims,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

// tasksFor 从 repo 构造共享同一张「表」的任务替身。
func tasksFor(t *testing.T, repo Repository) *fakeTasks {
	t.Helper()
	fr, ok := repo.(*fakeRepo)
	if !ok {
		t.Fatalf("tasksFor 只支持 *fakeRepo，得到 %T", repo)
	}
	return newFakeTasks(fr)
}

// doJSON 执行一次带 JSON body 的请求。
func doJSON(r chi.Router, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// do 执行一次无 body 的请求。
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

// TestRequiresAdminClaims 两条端点都要管理端令牌。
func TestRequiresAdminClaims(t *testing.T) {
	noClaims := func(context.Context) (*authz.Claims, bool) { return nil, false }
	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"list", http.MethodGet, "/admin/log_cleanups", ""},
		{"create", http.MethodPost, "/admin/log_cleanups",
			`{"channel":"activity","before":"2026-11-01T00:00:00Z"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name+" 缺 claims 返回 401", func(t *testing.T) {
			r := newRouter(t, newFakeRepo(), noClaims)
			code := problemCode(t, doJSON(r, tc.method, tc.path, tc.body), http.StatusUnauthorized)
			if code != "IDN_UNAUTHENTICATED" {
				t.Fatalf("错误码应为 IDN_UNAUTHENTICATED，实际 %q", code)
			}
		})
		t.Run(tc.name+" client 令牌返回 403", func(t *testing.T) {
			r := newRouter(t, newFakeRepo(), clientClaims())
			code := problemCode(t, doJSON(r, tc.method, tc.path, tc.body), http.StatusForbidden)
			if code != "IDN_FORBIDDEN" {
				t.Fatalf("错误码应为 IDN_FORBIDDEN，实际 %q", code)
			}
		})
		t.Run(tc.name+" 主体非数字返回 403", func(t *testing.T) {
			bad := func(context.Context) (*authz.Claims, bool) {
				return &authz.Claims{Subject: "not-a-number", Type: authz.TypAdmin, ID: "jti"}, true
			}
			r := newRouter(t, newFakeRepo(), bad)
			problemCode(t, doJSON(r, tc.method, tc.path, tc.body), http.StatusForbidden)
		})
	}
}

// ── 列表 ──────────────────────────────────────────────────────────

// TestListSuccess 成功路径：分页信封 + 契约字段。
func TestListSuccess(t *testing.T) {
	repo := newFakeRepo()
	repo.addTask(t, ChannelActivity, fixedNow.Add(-24*time.Hour), true, "completed",
		&result{DeletedRows: 17, CapacityGuardPassed: true})
	repo.addTask(t, ChannelSMS, fixedNow.Add(-48*time.Hour), false, "failed", nil)
	r := newRouter(t, repo, adminClaims())

	rec := do(r, http.MethodGet, "/admin/log_cleanups")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec.Body.Bytes())
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 应为对象（分页信封），实际 %T", body["data"])
	}
	list, ok := data["list"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("list 应有 2 条，实际 %v", data["list"])
	}
	// 倒序：第一条是最新插入的 sms 任务。
	first := list[0].(map[string]any)
	if first["channel"] != "sms" {
		t.Fatalf("第一条应是 sms（ID 倒序），实际 %v", first["channel"])
	}
	if first["kind"] != TaskKindLogCleanup {
		t.Fatalf("kind 应为 %q，实际 %v", TaskKindLogCleanup, first["kind"])
	}
	if first["dry_run"] != false {
		t.Fatalf("dry_run 应为 false，实际 %v", first["dry_run"])
	}
	if first["deleted_rows"] != nil {
		t.Fatalf("未完成任务的 deleted_rows 应为 null，实际 %v", first["deleted_rows"])
	}
	// 第二条有结果。
	second := list[1].(map[string]any)
	if second["deleted_rows"] != float64(17) {
		t.Fatalf("deleted_rows 应为 17，实际 %v", second["deleted_rows"])
	}
	if second["capacity_guard_passed"] != true {
		t.Fatalf("capacity_guard_passed 应为 true，实际 %v", second["capacity_guard_passed"])
	}
	if second["dry_run"] != true {
		t.Fatalf("dry_run 应为 true，实际 %v", second["dry_run"])
	}
}

// TestListEmptyReturnsEmptyArray 空结果序列化成 []（不是 null）。
func TestListEmptyReturnsEmptyArray(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := do(r, http.MethodGet, "/admin/log_cleanups")
	body := decodeBody(t, rec.Body.Bytes())
	data := body["data"].(map[string]any)
	list, ok := data["list"].([]any)
	if !ok {
		t.Fatalf("空列表应为 []，实际 %T（%v）", data["list"], data["list"])
	}
	if len(list) != 0 {
		t.Fatalf("空列表长度应为 0，实际 %d", len(list))
	}
}

// TestListBadPaging 非法分页 → 422。
func TestListBadPaging(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	for _, q := range []string{"?page=0", "?page=-1", "?page_size=0", "?page_size=101", "?page=abc"} {
		rec := do(r, http.MethodGet, "/admin/log_cleanups"+q)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 应返回 422，实际 %d（body=%s）", q, rec.Code, rec.Body.String())
		}
	}
}

// TestListRepoFailureIs500 仓储故障 → 500，且响应体不含故障原文。
func TestListRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo()
	repo.listErr = errors.New("dial tcp 10.0.0.1:3306: connection refused")
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodGet, "/admin/log_cleanups")
	code := problemCode(t, rec, http.StatusInternalServerError)
	if code != "PLT_INTERNAL" {
		t.Fatalf("错误码应为 PLT_INTERNAL，实际 %q", code)
	}
	if strings.Contains(rec.Body.String(), "10.0.0.1") {
		t.Fatal("响应体不得包含内部故障原文")
	}
}

// TestListCountFailureIs500 计数失败 → 500。
func TestListCountFailureIs500(t *testing.T) {
	repo := newFakeRepo()
	repo.countErr = errors.New("boom")
	r := newRouter(t, repo, adminClaims())
	problemCode(t, do(r, http.MethodGet, "/admin/log_cleanups"), http.StatusInternalServerError)
}

// ── 创建 ──────────────────────────────────────────────────────────

// TestCreateDryRunDefaultsTrueAndCounts 缺省 dry_run = true，且结果是真实计数。
func TestCreateDryRunDefaultsTrueAndCounts(t *testing.T) {
	repo := newFakeRepo()
	repo.countResult = 123
	tasks := newFakeTasks(repo)
	r := newRouterWithTasks(t, repo, tasks, adminClaims())

	before := "2026-11-01T00:00:00Z"
	rec := doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"activity","before":"`+before+`"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码应为 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec.Body.Bytes())
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 应为对象，实际 %T", body["data"])
	}
	if data["dry_run"] != true {
		t.Fatalf("缺省 dry_run 应为 true（安全默认），实际 %v", data["dry_run"])
	}
	if data["deleted_rows"] != float64(123) {
		t.Fatalf("deleted_rows 应为真实计数 123，实际 %v", data["deleted_rows"])
	}
	if data["status"] != "completed" {
		t.Fatalf("dry_run 任务应直接 completed，实际 %v", data["status"])
	}
	// 计数必须用请求里的通道与 before。
	repo.mu.Lock()
	gotCh, gotBefore := repo.lastCountChannel, repo.lastCountBefore
	repo.mu.Unlock()
	if gotCh != ChannelActivity {
		t.Fatalf("计数通道应为 activity，实际 %q", gotCh)
	}
	wantBefore, _ := time.Parse(time.RFC3339, before)
	if !gotBefore.Equal(wantBefore) {
		t.Fatalf("计数截止时刻应为 %v，实际 %v", wantBefore, gotBefore)
	}
}

// TestCreateDryRunFalseLeavesPending 非 dry_run 保持 pending，等 worker 认领。
//
// **行为在 2026-11-23 变更**：此前没有 worker 进程，任务会永远停在 pending，
// 所以走 `failNotWired` 认领后立即标失败。现在 `cmd/worker` 会消费 pending
// 任务（internal/platform/logcleanup/task_handler.go），保持 pending 才是
// 正确的异步语义：受理即 202，进度与结果由任务列表回读。
func TestCreateDryRunFalseLeavesPending(t *testing.T) {
	repo := newFakeRepo()
	tasks := newFakeTasks(repo)
	r := newRouterWithTasks(t, repo, tasks, adminClaims())

	rec := doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"sms","before":"2026-11-01T00:00:00Z","dry_run":false}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码应为 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec.Body.Bytes())
	data := body["data"].(map[string]any)
	if data["status"] != "pending" {
		t.Fatalf("非 dry_run 应保持 pending 等 worker 认领，实际 %v", data["status"])
	}
	if data["deleted_rows"] != nil {
		t.Fatalf("未执行的任务不得有 deleted_rows，实际 %v", data["deleted_rows"])
	}
	// 桩执行器不得调用计数。
	repo.mu.Lock()
	calls := repo.countCalls
	repo.mu.Unlock()
	if calls != 0 {
		t.Fatalf("受理阶段不应调用计数（那是 worker 的活），实际调用 %d 次", calls)
	}
}

// TestCreateUnknownChannelIs422 未登记通道 → 422，且**不触达仓储**。
func TestCreateUnknownChannelIs422(t *testing.T) {
	repo := newFakeRepo()
	r := newRouter(t, repo, adminClaims())
	for _, ch := range []string{"", "  ", "everything", "platform_activity_logs", "activity'; DROP TABLE x; --"} {
		body := `{"channel":` + jsonString(ch) + `,"before":"2026-11-01T00:00:00Z"}`
		rec := doJSON(r, http.MethodPost, "/admin/log_cleanups", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("channel=%q 应返回 422，实际 %d（body=%s）", ch, rec.Code, rec.Body.String())
		}
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if repo.bytesCalls != 0 || repo.countCalls != 0 {
		t.Fatalf("非法通道不得触达仓储（bytes=%d count=%d）", repo.bytesCalls, repo.countCalls)
	}
}

// TestCreateMissingBeforeIs422 缺 before → 422。
func TestCreateMissingBeforeIs422(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := doJSON(r, http.MethodPost, "/admin/log_cleanups", `{"channel":"activity"}`)
	problemCode(t, rec, http.StatusUnprocessableEntity)
}

// TestCreateFutureBeforeIs422 未来截止时刻 → 422（等价于清空整表）。
func TestCreateFutureBeforeIs422(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"activity","before":"2099-01-01T00:00:00Z"}`)
	problemCode(t, rec, http.StatusUnprocessableEntity)
}

// TestCreateCapacityGuardIs409 超容量阈值 → 409，且不建任务。
func TestCreateCapacityGuardIs409(t *testing.T) {
	repo := newFakeRepo()
	repo.tableBytes = CapacityGuardBytes
	tasks := newFakeTasks(repo)
	r := newRouterWithTasks(t, repo, tasks, adminClaims())
	rec := doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"activity","before":"2026-11-01T00:00:00Z"}`)
	code := problemCode(t, rec, http.StatusConflict)
	if code != "IDN_CONFLICT" {
		t.Fatalf("错误码应为 IDN_CONFLICT，实际 %q", code)
	}
	if !strings.Contains(rec.Body.String(), "先归档") {
		t.Fatalf("409 的 detail 应提示先归档，实际 %s", rec.Body.String())
	}
	tasks.mu.Lock()
	defer tasks.mu.Unlock()
	if len(tasks.tasks) != 0 {
		t.Fatalf("容量守卫拒绝时不得创建任务，实际创建 %d 条", len(tasks.tasks))
	}
}

// TestCreateBelowCapacityProceeds 低于阈值照常受理。
func TestCreateBelowCapacityProceeds(t *testing.T) {
	repo := newFakeRepo()
	repo.tableBytes = CapacityGuardBytes - 1
	r := newRouter(t, repo, adminClaims())
	rec := doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"activity","before":"2026-11-01T00:00:00Z"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("低于阈值应 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestCreateRejectsUnknownField 未知字段 → 422（DecodeJSON 的严格模式）。
func TestCreateRejectsUnknownField(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"activity","before":"2026-11-01T00:00:00Z","keep_days":30}`)
	problemCode(t, rec, http.StatusUnprocessableEntity)
}

// TestCreateRepoFailureIs500 容量读取失败 → 500。
func TestCreateRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo()
	repo.bytesErr = errors.New("boom")
	r := newRouter(t, repo, adminClaims())
	problemCode(t, doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"activity","before":"2026-11-01T00:00:00Z"}`), http.StatusInternalServerError)
}

// TestCreateTaskCreateFailureIs500 建任务失败 → 500。
func TestCreateTaskCreateFailureIs500(t *testing.T) {
	tasks := newFakeTasks(newFakeRepo())
	tasks.createErr = errors.New("boom")
	r := newRouterWithTasks(t, newFakeRepo(), tasks, adminClaims())
	problemCode(t, doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"activity","before":"2026-11-01T00:00:00Z"}`), http.StatusInternalServerError)
}

// TestCreateCountFailureMarksTaskFailed 计数失败时任务以 failed 收尾（不留 running）。
func TestCreateCountFailureMarksTaskFailed(t *testing.T) {
	repo := newFakeRepo()
	repo.rowsErr = errors.New("count boom")
	tasks := newFakeTasks(repo)
	r := newRouterWithTasks(t, repo, tasks, adminClaims())
	rec := doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"activity","before":"2026-11-01T00:00:00Z"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("计数失败仍是已受理，状态码应为 202，实际 %d（body=%s）",
			rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec.Body.Bytes())
	data := body["data"].(map[string]any)
	if data["status"] != "failed" {
		t.Fatalf("计数失败的任务应 failed（不得停在 running），实际 %v", data["status"])
	}
	if errText, _ := data["error"].(string); !strings.Contains(errText, "统计待删行数失败") {
		t.Fatalf("失败原因应说明计数失败，实际 %q", errText)
	}
}

// TestCreateTaskVanishesAfterCreate 任务建好后回读不到 → 404（不假装 202）。
//
// 场景：任务表被运维并发清理，或装配层把两个不同的「表」注入进来。
// 返回 500 会把装配问题伪装成服务端 bug；返回 202 会给出一个不存在的 ID。
func TestCreateTaskVanishesAfterCreate(t *testing.T) {
	repo := newFakeRepo()
	repo.getErr = ErrTaskNotFound
	r := newRouterWithTasks(t, repo, newFakeTasks(repo), adminClaims())
	code := problemCode(t, doJSON(r, http.MethodPost, "/admin/log_cleanups",
		`{"channel":"activity","before":"2026-11-01T00:00:00Z"}`), http.StatusNotFound)
	if code != "PLT_NOT_FOUND" {
		t.Fatalf("错误码应为 PLT_NOT_FOUND，实际 %q", code)
	}
}

// ── 构造器 ────────────────────────────────────────────────────────

// TestConstructorsFailClosed 缺依赖即拒绝。
func TestConstructorsFailClosed(t *testing.T) {
	if _, err := NewService(ServiceDeps{Tasks: newFakeTasks(newFakeRepo())}); err == nil {
		t.Fatal("Repository 为 nil 时 NewService 必须报错")
	}
	if _, err := NewService(ServiceDeps{Repository: newFakeRepo()}); err == nil {
		t.Fatal("Tasks 为 nil 时 NewService 必须报错")
	}
	svc := newTestService(t, newFakeRepo(), newFakeTasks(newFakeRepo()))
	if _, err := NewHandler(Deps{ClaimsFrom: adminClaims()}); err == nil {
		t.Fatal("Service 为 nil 时 NewHandler 必须报错")
	}
	if _, err := NewHandler(Deps{Service: svc}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 时 NewHandler 必须报错")
	}
}

// TestTaskKindMatchesBackground 常量与 background 包的值一致。
//
// 分叉的表现是「任务建了但列表查不到」（SQL 用字面量、常量用别的值）。
func TestTaskKindMatchesBackground(t *testing.T) {
	if TaskKindLogCleanup != string(background.KindLogCleanup) {
		t.Fatalf("TaskKindLogCleanup=%q 与 background.KindLogCleanup=%q 不一致",
			TaskKindLogCleanup, string(background.KindLogCleanup))
	}
}

// TestChannelSpecsAreComplete 每个登记通道都有表名与时间列。
func TestChannelSpecsAreComplete(t *testing.T) {
	for _, c := range Channels() {
		ch := Channel(c.Code)
		spec, ok := ch.Spec()
		if !ok {
			t.Fatalf("通道 %q 未登记", c.Code)
		}
		if strings.TrimSpace(spec.Table) == "" {
			t.Errorf("通道 %q 缺表名", c.Code)
		}
		if strings.TrimSpace(spec.TimeColumn) == "" {
			t.Errorf("通道 %q 缺时间列", c.Code)
		}
		if strings.TrimSpace(spec.Label) == "" {
			t.Errorf("通道 %q 缺中文名", c.Code)
		}
		// 表名与列名只含标识符字符（会被拼进 SQL）。
		for _, s := range []string{spec.Table, spec.TimeColumn, spec.FilterColumn} {
			if s == "" {
				continue
			}
			for _, r := range s {
				okChar := r == '_' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
				if !okChar {
					t.Errorf("通道 %q 的标识符 %q 含非法字符（会被拼进 SQL）", c.Code, s)
				}
			}
		}
	}
}

// TestAdminLoginUsesLoggedAt admin_login 的时间列必须是 logged_at。
//
// 用 created_at 会把「批量补录的历史登录记录」当成新数据保留，
// 或把新记录当成旧数据删除。
func TestAdminLoginUsesLoggedAt(t *testing.T) {
	spec, ok := ChannelAdminLogin.Spec()
	if !ok {
		t.Fatal("admin_login 未登记")
	}
	if spec.TimeColumn != "logged_at" {
		t.Fatalf("admin_login 的时间列应为 logged_at，实际 %q", spec.TimeColumn)
	}
}

// TestParseChannelAcceptsRegistered 登记通道全部可解析。
func TestParseChannelAcceptsRegistered(t *testing.T) {
	for _, c := range Channels() {
		got, err := ParseChannel("  " + c.Code + "  ")
		if err != nil {
			t.Fatalf("ParseChannel(%q): %v", c.Code, err)
		}
		if string(got) != c.Code {
			t.Fatalf("ParseChannel(%q) = %q", c.Code, got)
		}
	}
}

// TestDecodePayloadRoundTrip 编解码往返。
func TestDecodePayloadRoundTrip(t *testing.T) {
	before := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	raw, err := encodePayload(ChannelEmail, before, true)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	ch, gotBefore, dryRun, ok := decodePayload(raw)
	if !ok {
		t.Fatal("decodePayload 应成功")
	}
	if ch != ChannelEmail || !dryRun || !gotBefore.Equal(before) {
		t.Fatalf("往返不一致：ch=%q before=%v dry=%t", ch, gotBefore, dryRun)
	}
}

// TestDecodePayloadCorruptKeepsRow 损坏的 payload 不报错（列表仍显示该行）。
func TestDecodePayloadCorruptKeepsRow(t *testing.T) {
	row := Row{ID: 9, Status: "failed", Payload: json.RawMessage("{not json"), CreatedAt: fixedNow}
	rec := row.Record()
	if rec.ID != 9 || rec.Status != "failed" {
		t.Fatalf("损坏的 payload 不得丢掉整行：%+v", rec)
	}
	if rec.Channel != "" || !rec.Before.IsZero() {
		t.Fatalf("损坏的 payload 应解码成零值，实际 ch=%q before=%v", rec.Channel, rec.Before)
	}
}

// TestDecodePayloadRejectsForeignOp 别的 op 的任务不被当成清理记录。
func TestDecodePayloadRejectsForeignOp(t *testing.T) {
	raw := json.RawMessage(`{"op":"db_backup","channel":"activity"}`)
	if _, _, _, ok := decodePayload(raw); ok {
		t.Fatal("op 不是 log_cleanup 的 payload 不应被接受")
	}
}

// TestValidateBeforeBoundary 截止时刻的边界规则。
func TestValidateBeforeBoundary(t *testing.T) {
	now := fixedNow
	t.Run("零值拒绝", func(t *testing.T) {
		if _, err := validateBefore(time.Time{}, now); err == nil {
			t.Fatal("零值应被拒绝")
		}
	})
	t.Run("未来拒绝", func(t *testing.T) {
		if _, err := validateBefore(now.Add(time.Hour), now); err == nil {
			t.Fatal("晚于现在的截止时刻应被拒绝")
		}
	})
	t.Run("允许一分钟时钟偏差", func(t *testing.T) {
		if _, err := validateBefore(now.Add(30*time.Second), now); err != nil {
			t.Fatalf("1 分钟内的偏差应被允许：%v", err)
		}
	})
	t.Run("过去接受", func(t *testing.T) {
		if _, err := validateBefore(now.Add(-time.Hour), now); err != nil {
			t.Fatalf("过去的截止时刻应被接受：%v", err)
		}
	})
}

// TestChannelsOrderIsStable Channels() 顺序稳定。
func TestChannelsOrderIsStable(t *testing.T) {
	first := Channels()
	second := Channels()
	if len(first) != len(second) {
		t.Fatal("两次调用返回长度不一致")
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("第 %d 项不稳定：%v vs %v", i, first[i], second[i])
		}
	}
}

// copyBytes 拷贝一段字节为 json.RawMessage（测试替身模拟驱动缓冲复用）。
func copyBytes(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	cp := make(json.RawMessage, len(b))
	copy(cp, b)
	return cp
}

// jsonString 把字符串编码成 JSON 字面量（构造请求体用）。
func jsonString(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(raw)
}

// 确保 errs 包被使用（problemCode 走字符串码，但保留引用便于将来加码表断言）。
var _ = errs.CodePLTInternal
