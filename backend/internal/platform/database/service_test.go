package database

// 领域层与 HTTP 层测试：成功 / 401 / 403 / 404 / 409 / 422 / 500。
//
// # 用什么驱动
//
// 全部用**内存替身**（fakeRepo / bgRecorder / fakeVerifier / fakeSigner），
// 不碰数据库。理由：本包的判断几乎全是「状态 + 记录形状 → 结论」，
// 这类逻辑的失效模式是**分支漏了或顺序错了**，与 SQL 无关（SQL 由
// `cmd/adapter/database_test.go` 的 sqlmock 用例单独钉死）。
//
// # 必须钉死的几件事
//
//  1. **op 判据**：优化任务永远不出现在备份列表、不能被校验/下载/演练。
//  2. **completed 但缺 sha256/大小 → 对外 failed**（契约硬要求）。
//  3. **桩执行器不把任务留在 pending**：否则单飞检查会永久锁死功能。
//  4. **verified_at 只在通过时写**：失败不能留下「刚校验过」的痕迹。
//  5. **身份只来自 claims**：缺 claims 401、client 令牌 403、sub 非数字 403。
//  6. **内部错误原文不外泄**：500 响应的 body 里不得出现仓储错误的原文。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 夹具
// ─────────────────────────────────────────────────────────────

var testNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

const testAdminSubject = "42"

// errRepoDown 是所有「依赖故障」用例共用的仓储错误。
//
// 断言点不只是「返回 500」，还包括「响应体不得出现它的原文」：
// 内部错误只进日志，不回给客户端。
var errRepoDown = errors.New("db down: SELECT ... 连接被重置")

// fakeRepo 是 Repository 的内存替身。
type fakeRepo struct {
	tasks []TaskRecord
	// nextID 是下一次分配的 ID（从 100 起，避免与「0 视为不存在」混淆）
	nextID uint64

	// 故障注入
	listErr     error
	countErr    error
	getErr      error
	activeErr   error
	dedupeErr   error
	recentErr   error
	markErr     error
	introErr    error
	retrieveErr error

	// markVerifiedCalls / markFailedCalls 记录回写次数与参数
	markVerifiedCalls []time.Time
	markFailedCalls   []string
	markDrillCalls    []bool

	schema  *SchemaInfo
	retDays *int64

	// markResult 控制回写是否「影响到 1 行」（false 模拟并发变更）
	markResult bool

	// bg 指向同一个内存表的后台任务替身。
	//
	// 生产里 `database.Repository` 与 `background.Repository` 指向**同一张表**
	// （platform_background_tasks），因此 submit 创建任务后能回读到它。
	// 测试里必须模拟这一点：否则「回读新任务」永远 404，而那不是被测代码的问题。
	bg *bgRecorder
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{nextID: 100, markResult: true}
}

func (f *fakeRepo) ListBackups(_ context.Context, status string, limit, offset int32) ([]TaskRecord, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var filtered []TaskRecord
	for i := range f.tasks {
		t := &f.tasks[i]
		if t.Op() != OpBackup {
			continue
		}
		if status != "" && string(t.Status) != status {
			continue
		}
		filtered = append(filtered, *t)
	}
	start := int(offset)
	if start > len(filtered) {
		return []TaskRecord{}, nil
	}
	end := start + int(limit)
	if end > len(filtered) {
		end = len(filtered)
	}
	return filtered[start:end], nil
}

func (f *fakeRepo) CountBackups(_ context.Context, status string) (int64, error) {
	if f.countErr != nil {
		return 0, f.countErr
	}
	var n int64
	for i := range f.tasks {
		t := &f.tasks[i]
		if t.Op() != OpBackup {
			continue
		}
		if status != "" && string(t.Status) != status {
			continue
		}
		n++
	}
	return n, nil
}

func (f *fakeRepo) GetTask(_ context.Context, id uint64) (*TaskRecord, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	for i := range f.tasks {
		if f.tasks[i].ID == id {
			cp := f.tasks[i]
			return &cp, nil
		}
	}
	if f.bg != nil {
		if t := f.bg.byID[id]; t != nil {
			rec := taskRecordFromBG(t)
			return rec, nil
		}
	}
	return nil, ErrBackupNotFound
}

func (f *fakeRepo) FindActiveTask(_ context.Context) (*TaskRecord, error) {
	if f.activeErr != nil {
		return nil, f.activeErr
	}
	for i := range f.tasks {
		if f.tasks[i].Status.Active() {
			cp := f.tasks[i]
			return &cp, nil
		}
	}
	if f.bg != nil {
		for _, t := range f.bg.byID {
			if t.Kind == background.KindDBBackup && t.Status.Active() {
				return taskRecordFromBG(t), nil
			}
		}
	}
	return nil, nil
}

func (f *fakeRepo) FindByDedupe(_ context.Context, key string) (*TaskRecord, error) {
	if f.dedupeErr != nil {
		return nil, f.dedupeErr
	}
	for i := len(f.tasks) - 1; i >= 0; i-- {
		if f.tasks[i].DedupeKey == key {
			cp := f.tasks[i]
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakeRepo) ListRecentCompleted(_ context.Context, limit int32) ([]TaskRecord, error) {
	if f.recentErr != nil {
		return nil, f.recentErr
	}
	out := make([]TaskRecord, 0, len(f.tasks))
	for i := range f.tasks {
		t := &f.tasks[i]
		if t.Op() != OpBackup || t.Status != background.StatusCompleted {
			continue
		}
		out = append(out, *t)
		if len(out) >= int(limit) {
			break
		}
	}
	return out, nil
}

func (f *fakeRepo) MarkVerified(_ context.Context, _ uint64, at time.Time) (bool, error) {
	if f.markErr != nil {
		return false, f.markErr
	}
	f.markVerifiedCalls = append(f.markVerifiedCalls, at)
	return f.markResult, nil
}

func (f *fakeRepo) MarkVerifyFailed(_ context.Context, _ uint64, _ time.Time, reason string) (bool, error) {
	if f.markErr != nil {
		return false, f.markErr
	}
	f.markFailedCalls = append(f.markFailedCalls, reason)
	return f.markResult, nil
}

func (f *fakeRepo) MarkRestoreDrill(_ context.Context, _ uint64, _ time.Time, ok bool) (bool, error) {
	if f.markErr != nil {
		return false, f.markErr
	}
	f.markDrillCalls = append(f.markDrillCalls, ok)
	return f.markResult, nil
}

func (f *fakeRepo) Introspect(_ context.Context) (*SchemaInfo, error) {
	if f.introErr != nil {
		return nil, f.introErr
	}
	if f.schema == nil {
		return &SchemaInfo{Version: "43", Engine: "8.0.36"}, nil
	}
	cp := *f.schema
	cp.Tables = append([]TableMetric(nil), f.schema.Tables...)
	return &cp, nil
}

func (f *fakeRepo) RetentionDays(_ context.Context) (*int64, error) {
	if f.retrieveErr != nil {
		return nil, f.retrieveErr
	}
	return f.retDays, nil
}

// bgRepo 是 `background.Repository` 的内存替身。
//
// 这里**不**替身 `background.Service`：改用真实 Service + 替身仓储，
// 这样桩执行器的「Claim → Fail」走的是平台真实状态机（含
// `ErrNotPending` 的并发语义），而不是本文件自说自话的一份实现。
type bgRepo struct {
	nextID   uint64
	byID     map[uint64]*background.Task
	byDedupe map[string]uint64
}

func newBGRepo() *bgRepo {
	return &bgRepo{nextID: 500, byID: map[uint64]*background.Task{}, byDedupe: map[string]uint64{}}
}

func (r *bgRepo) Create(_ context.Context, in *background.CreateInput) (*background.Task, error) {
	if in.DedupeKey != "" {
		if _, ok := r.byDedupe[in.DedupeKey]; ok {
			return nil, background.ErrDuplicateDedupe
		}
	}
	id := r.nextID
	r.nextID++
	t := &background.Task{
		ID:              id,
		Kind:            in.Kind,
		Status:          background.StatusPending,
		ProgressPercent: 0,
		Payload:         in.Payload,
		DedupeKey:       in.DedupeKey,
		CreatedByType:   in.Actor.Type,
		CreatedByID:     in.Actor.ID,
		CreatedAt:       testNow,
	}
	r.byID[id] = t
	if in.DedupeKey != "" {
		r.byDedupe[in.DedupeKey] = id
	}
	return t, nil
}

func (r *bgRepo) FindActiveByDedupe(_ context.Context, kind background.TaskKind, key string) (*background.Task, error) {
	id, ok := r.byDedupe[key]
	if !ok {
		return nil, background.ErrTaskNotFound
	}
	t := r.byID[id]
	if t == nil || t.Kind != kind || !t.Status.Active() {
		return nil, background.ErrTaskNotFound
	}
	cp := *t
	return &cp, nil
}

func (r *bgRepo) Get(_ context.Context, id uint64) (*background.Task, error) {
	t, ok := r.byID[id]
	if !ok {
		return nil, background.ErrTaskNotFound
	}
	cp := *t
	return &cp, nil
}

func (r *bgRepo) ListByCreator(_ context.Context, _ background.Actor, _, _ int) ([]background.Task, error) {
	return nil, nil
}

func (r *bgRepo) CountByCreator(_ context.Context, _ background.Actor) (int64, error) {
	return 0, nil
}

func (r *bgRepo) Claim(_ context.Context, id uint64, at time.Time) (bool, error) {
	t, ok := r.byID[id]
	if !ok {
		return false, nil
	}
	if t.Status != background.StatusPending {
		return false, nil
	}
	stamp := at
	t.Status = background.StatusRunning
	t.StartedAt = &stamp
	return true, nil
}

func (r *bgRepo) UpdateProgress(_ context.Context, id uint64, pct uint8) (bool, error) {
	t, ok := r.byID[id]
	if !ok || t.Status != background.StatusRunning {
		return false, nil
	}
	t.ProgressPercent = pct
	return true, nil
}

func (r *bgRepo) Complete(_ context.Context, id uint64, result json.RawMessage, at time.Time) (bool, error) {
	t, ok := r.byID[id]
	if !ok || t.Status != background.StatusRunning {
		return false, nil
	}
	stamp := at
	t.Status = background.StatusCompleted
	t.Result = result
	t.FinishedAt = &stamp
	return true, nil
}

func (r *bgRepo) Fail(_ context.Context, id uint64, cause string, at time.Time) (bool, error) {
	t, ok := r.byID[id]
	if !ok || t.Status != background.StatusRunning {
		return false, nil
	}
	stamp := at
	t.Status = background.StatusFailed
	t.Error = cause
	t.FinishedAt = &stamp
	return true, nil
}

// bgRecorder 包一层 bgRepo，用来观察「创建了几条、失败原因是什么」，
// 并在需要时注入故障。
type bgRecorder struct {
	*bgRepo
	created   []background.TaskKind
	payloads  []json.RawMessage
	fails     []string
	createErr error
	// failErr 让 Fail 报错（模拟「标记失败」这一步本身失败）
	failErr error
	// autoClaim 在 Create 返回前就被别的执行者认领（模拟真实 worker 抢先）
	autoClaim bool
}

func newBGRecorder() *bgRecorder { return &bgRecorder{bgRepo: newBGRepo()} }

func (r *bgRecorder) Create(ctx context.Context, in *background.CreateInput) (*background.Task, error) {
	if r.createErr != nil {
		return nil, r.createErr
	}
	r.created = append(r.created, in.Kind)
	cp := make([]byte, len(in.Payload))
	copy(cp, in.Payload)
	r.payloads = append(r.payloads, cp)
	task, err := r.bgRepo.Create(ctx, in)
	if err != nil {
		return nil, err
	}
	if r.autoClaim {
		// 立刻被「真实 worker」认领：本域随后的 Claim 会得到 ErrNotPending。
		if _, cerr := r.bgRepo.Claim(ctx, task.ID, testNow); cerr != nil {
			return nil, cerr
		}
	}
	return task, nil
}

func (r *bgRecorder) Fail(ctx context.Context, id uint64, cause string, at time.Time) (bool, error) {
	if r.failErr != nil {
		return false, r.failErr
	}
	r.fails = append(r.fails, cause)
	return r.bgRepo.Fail(ctx, id, cause, at)
}

// fakeVerifier 是 FileVerifier 的替身。
type fakeVerifier struct {
	sum   string
	err   error
	paths []string
}

func (v *fakeVerifier) Sum(_ context.Context, path string) (string, error) {
	v.paths = append(v.paths, path)
	if v.err != nil {
		return "", v.err
	}
	return v.sum, nil
}

// fakeSigner 是 DownloadSigner 的替身。
type fakeSigner struct {
	url     string
	expires time.Time
	err     error
}

func (s *fakeSigner) Sign(_ context.Context, _, _ string) (string, time.Time, error) {
	if s.err != nil {
		return "", time.Time{}, s.err
	}
	return s.url, s.expires, nil
}

// taskRecordFromBG 把内存后台任务转成域记录（模拟「同一张表」）。
func taskRecordFromBG(t *background.Task) *TaskRecord {
	finished := t.FinishedAt
	return &TaskRecord{
		ID:              t.ID,
		Kind:            t.Kind,
		Status:          t.Status,
		ProgressPercent: t.ProgressPercent,
		Payload:         t.Payload,
		Result:          t.Result,
		Error:           t.Error,
		DedupeKey:       t.DedupeKey,
		CreatedAt:       t.CreatedAt,
		FinishedAt:      finished,
	}
}

// mustBGService 构造一个用内存仓储驱动的真实后台任务用例集。
func mustBGService(t *testing.T) *background.Service {
	t.Helper()
	svc, err := background.NewService(newBGRecorder(), func() time.Time { return testNow })
	if err != nil {
		t.Fatalf("background.NewService: %v", err)
	}
	return svc
}

// ─────────────────────────────────────────────────────────────
// 构造辅助
// ─────────────────────────────────────────────────────────────

// depot 是被测 handler 与其依赖。
type depot struct {
	handler  *Handler
	repo     *fakeRepo
	tasks    *bgRecorder
	bgSvc    *background.Service
	verifier *fakeVerifier
	signer   *fakeSigner
	svc      *Service
}

// newDepot 构造被测对象。
func newDepot(t *testing.T) *depot {
	t.Helper()
	repo := newFakeRepo()
	tasks := newBGRecorder()
	bgSvc, berr := background.NewService(tasks, func() time.Time { return testNow })
	if berr != nil {
		t.Fatalf("background.NewService: %v", berr)
	}
	verifier := &fakeVerifier{}
	signer := &fakeSigner{
		url:     "https://storage.example.com/backups/b1.sql?sig=abc",
		expires: testNow.Add(10 * time.Minute),
	}
	svc, err := NewService(ServiceDeps{
		Repository: repo,
		Tasks:      bgSvc,
		Verifier:   verifier,
		Signer:     signer,
		Clock:      func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: claimsFromCtx})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	repo.bg = tasks
	return &depot{handler: h, repo: repo, tasks: tasks, bgSvc: bgSvc, verifier: verifier, signer: signer, svc: svc}
}

// claimsCtxKey 是测试里注入 claims 的 context key。
type claimsCtxKey struct{}

func claimsFromCtx(ctx context.Context) (*authz.Claims, bool) {
	c, ok := ctx.Value(claimsCtxKey{}).(*authz.Claims)
	return c, ok
}

func withClaims(r *http.Request, c *authz.Claims) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), claimsCtxKey{}, c))
}

func adminClaims() *authz.Claims {
	return &authz.Claims{Subject: testAdminSubject, Type: authz.TypAdmin}
}

func clientClaims() *authz.Claims {
	return &authz.Claims{Subject: testAdminSubject, Type: authz.TypClient}
}

// do 发一个请求；claims 为 nil 表示不带身份。
func (d *depot) do(t *testing.T, method, path, body string, claims *authz.Claims) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if claims != nil {
		req = withClaims(req, claims)
	}
	rec := httptest.NewRecorder()
	d.handler.Routes().ServeHTTP(rec, req)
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

// assertProblem 断言状态码与（可选）错误码。
func assertProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code errs.Code) errs.Problem {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("状态码应为 %d，实际 %d\nbody=%s", status, rec.Code, rec.Body.String())
	}
	p := decodeProblem(t, rec)
	if code != "" && p.Code != code {
		t.Fatalf("错误码应为 %s，实际 %s", code, p.Code)
	}
	if strings.Contains(rec.Body.String(), "db down") {
		t.Fatalf("响应体泄漏了内部错误原文: %s", rec.Body.String())
	}
	return p
}

// envelope 解出成功信封的 data。
func envelope[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var body struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    T      `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析信封失败: %v\nbody=%s", err, rec.Body.String())
	}
	if body.Code != 0 {
		t.Fatalf("成功的 code 应为 0，实际 %d", body.Code)
	}
	return body.Data
}

// completedBackup 构造一条健康完成的备份记录。
func completedBackup(id uint64) TaskRecord {
	payload := json.RawMessage(`{"op":"backup","compression":"gzip"}`)
	result := json.RawMessage(`{"path":"/var/backups/b1.sql","filename":"b1.sql","size_bytes":1024,"sha256":"abc123","verified_at":"2026-11-20T10:00:00Z"}`)
	finished := testNow.Add(-2 * time.Hour)
	return TaskRecord{
		ID:              id,
		Kind:            background.KindDBBackup,
		Status:          background.StatusCompleted,
		ProgressPercent: 100,
		Payload:         payload,
		Result:          result,
		CreatedAt:       testNow.Add(-3 * time.Hour),
		FinishedAt:      &finished,
	}
}

// optimizeTask 构造一条「同 kind 但 op=optimize」的任务（必须被备份端点忽略）。
func optimizeTask(id uint64) TaskRecord {
	return TaskRecord{
		ID:        id,
		Kind:      background.KindDBBackup,
		Status:    background.StatusCompleted,
		Payload:   json.RawMessage(`{"op":"optimize","tables":["users"]}`),
		CreatedAt: testNow.Add(-time.Hour),
	}
}

// ─────────────────────────────────────────────────────────────
// 1. 状态端点
// ─────────────────────────────────────────────────────────────

// TestStatusSuccess 成功路径：三段数据齐全。
func TestStatusSuccess(t *testing.T) {
	d := newDepot(t)
	retention := int64(14)
	d.repo.schema = &SchemaInfo{
		Version:   "43",
		Engine:    "8.0.36",
		SizeBytes: 4096,
		Tables: []TableMetric{
			{Name: "billing_orders", Rows: 10, DataBytes: 1024, IndexBytes: 256},
			{Name: "accounts", Rows: 5, DataBytes: 512, IndexBytes: 128},
		},
	}
	d.repo.retDays = &retention
	d.repo.tasks = []TaskRecord{completedBackup(101)}

	rec := d.do(t, http.MethodGet, "/admin/database/status", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	data := envelope[statusView](t, rec)
	if data.SchemaVersion != "43" {
		t.Errorf("schema_version 应为 43，实际 %q", data.SchemaVersion)
	}
	if data.Engine != "MySQL 8.0.36" {
		t.Errorf("engine 应带 MySQL 前缀，实际 %q", data.Engine)
	}
	if len(data.Tables) != 2 || data.Tables[0].Name != "accounts" {
		t.Errorf("表应按名字升序，实际 %+v", data.Tables)
	}
	if data.Backups.RetentionDays == nil || *data.Backups.RetentionDays != 14 {
		t.Errorf("retention_days 应为 14，实际 %+v", data.Backups.RetentionDays)
	}
	if data.Backups.LastCompletedAt == nil {
		t.Error("last_completed_at 应来自已完成备份的 finished_at")
	}
	if data.Backups.LastVerifiedAt == nil {
		t.Error("last_verified_at 应来自 result.verified_at")
	}
}

// TestStatusEmptyDatabase 全新库：无表、无备份、无保留策略。
func TestStatusEmptyDatabase(t *testing.T) {
	d := newDepot(t)
	d.repo.schema = &SchemaInfo{}
	rec := d.do(t, http.MethodGet, "/admin/database/status", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d", rec.Code)
	}
	data := envelope[statusView](t, rec)
	if data.SchemaVersion != "unknown" {
		t.Errorf("无迁移版本时应输出 unknown，实际 %q", data.SchemaVersion)
	}
	if data.Backups.LastCompletedAt != nil || data.Backups.RetentionDays != nil {
		t.Errorf("空库的可空字段应为 null，实际 %+v", data.Backups)
	}
	if data.Tables == nil {
		t.Error("tables 必须是 []，不能是 null")
	}
}

// TestStatusDirtyMigrationVisible dirty 迁移必须在状态里可见。
func TestStatusDirtyMigrationVisible(t *testing.T) {
	d := newDepot(t)
	d.repo.schema = &SchemaInfo{Version: "43", Dirty: true}
	rec := d.do(t, http.MethodGet, "/admin/database/status", "", adminClaims())
	data := envelope[statusView](t, rec)
	if !strings.Contains(data.SchemaVersion, "dirty") {
		t.Errorf("dirty 迁移必须体现在 schema_version 里，实际 %q", data.SchemaVersion)
	}
}

// TestStatusRequiresAdmin 401 / 403。
func TestStatusRequiresAdmin(t *testing.T) {
	d := newDepot(t)
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/status", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/status", "", clientClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)

	bad := &authz.Claims{Subject: "not-a-number", Type: authz.TypAdmin}
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/status", "", bad),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

// TestStatusRepoFailureIs500 仓储故障 → 500，且不泄漏原文。
func TestStatusRepoFailureIs500(t *testing.T) {
	d := newDepot(t)
	d.repo.introErr = errRepoDown
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/status", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)

	d2 := newDepot(t)
	d2.repo.retrieveErr = errRepoDown
	assertProblem(t, d2.do(t, http.MethodGet, "/admin/database/status", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)

	d3 := newDepot(t)
	d3.repo.recentErr = errRepoDown
	assertProblem(t, d3.do(t, http.MethodGet, "/admin/database/status", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ─────────────────────────────────────────────────────────────
// 2. 备份列表
// ─────────────────────────────────────────────────────────────

// TestListBackupsFiltersByOp 优化任务不得出现在备份列表里。
func TestListBackupsFiltersByOp(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101), optimizeTask(102)}

	rec := d.do(t, http.MethodGet, "/admin/database/backups", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	var page struct {
		Code int `json:"code"`
		Data struct {
			List  []backupView `json:"list"`
			Total int          `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("解析分页失败: %v", err)
	}
	if page.Data.Total != 1 || len(page.Data.List) != 1 {
		t.Fatalf("备份列表应只有 1 条（优化任务被排除），实际 total=%d list=%d",
			page.Data.Total, len(page.Data.List))
	}
	if page.Data.List[0].ID != "101" {
		t.Errorf("ID 应对外为字符串 101，实际 %q", page.Data.List[0].ID)
	}
}

// TestListBackupsStatusFilter 非法 status → 422；合法 status 正常过滤。
func TestListBackupsStatusFilter(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}

	rec := d.do(t, http.MethodGet, "/admin/database/backups?status=completed", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("合法 status 应 200，实际 %d", rec.Code)
	}
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/backups?status=bogus", "", adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/backups?page_size=0", "", adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestListBackupsCompletedWithoutChecksumIsFailed 契约硬要求：
// completed 但缺 sha256/大小 → 对外 failed。
func TestListBackupsCompletedWithoutChecksumIsFailed(t *testing.T) {
	d := newDepot(t)
	noSum := completedBackup(101)
	noSum.Result = json.RawMessage(`{"filename":"b1.sql"}`)
	d.repo.tasks = []TaskRecord{noSum}

	rec := d.do(t, http.MethodGet, "/admin/database/backups", "", adminClaims())
	var page struct {
		Data struct {
			List []backupView `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("解析分页失败: %v", err)
	}
	if len(page.Data.List) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(page.Data.List))
	}
	item := page.Data.List[0]
	if item.Status != string(background.StatusFailed) {
		t.Fatalf("缺校验和的备份必须降级为 failed，实际 %q", item.Status)
	}
	if item.Error == nil || !strings.Contains(*item.Error, "sha256") {
		t.Fatalf("降级原因必须点明缺什么，实际 %+v", item.Error)
	}
	if item.SHA256 != nil || item.SizeBytes != nil {
		t.Errorf("缺失字段必须序列化成 null，实际 sha=%v size=%v", item.SHA256, item.SizeBytes)
	}
}

// TestListBackupsRepoFailure 仓储故障 → 500。
func TestListBackupsRepoFailure(t *testing.T) {
	d := newDepot(t)
	d.repo.listErr = errRepoDown
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/backups", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)

	d2 := newDepot(t)
	d2.repo.countErr = errRepoDown
	assertProblem(t, d2.do(t, http.MethodGet, "/admin/database/backups", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ─────────────────────────────────────────────────────────────
// 3. 创建备份
// ─────────────────────────────────────────────────────────────

// TestCreateBackupSuccess 成功路径：202 + DatabaseBackup 形状。
func TestCreateBackupSuccess(t *testing.T) {
	d := newDepot(t)
	rec := d.do(t, http.MethodPost, "/admin/database/backups", `{"compression":"zstd"}`, adminClaims())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码应为 202，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	data := envelope[backupView](t, rec)
	if data.ID == "" {
		t.Fatal("备份 ID 不能为空")
	}
	// 桩执行器：任务应已进入 failed，而不是停在 pending。
	if data.Status != string(background.StatusFailed) {
		t.Fatalf("执行器未接入时任务应如实 failed，实际 %q", data.Status)
	}
	if data.Error == nil || !strings.Contains(*data.Error, "执行器未接入") {
		t.Fatalf("失败原因必须写明执行器未接入，实际 %+v", data.Error)
	}
	if len(d.tasks.created) != 1 || d.tasks.created[0] != background.KindDBBackup {
		t.Fatalf("必须创建 kind=db_backup 的任务，实际 %+v", d.tasks.created)
	}
	var payload map[string]any
	if err := json.Unmarshal(d.tasks.payloads[0], &payload); err != nil {
		t.Fatalf("payload 不是合法 JSON: %v", err)
	}
	if payload["op"] != "backup" || payload["compression"] != "zstd" {
		t.Errorf("payload 应含 op=backup 与 compression=zstd，实际 %+v", payload)
	}
}

// TestCreateBackupWithoutBody 契约允许省略 body（默认 gzip）。
func TestCreateBackupWithoutBody(t *testing.T) {
	d := newDepot(t)
	rec := d.do(t, http.MethodPost, "/admin/database/backups", "", adminClaims())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("空 body 应被接受为 202，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(d.tasks.payloads[0], &payload); err != nil {
		t.Fatalf("payload 不是合法 JSON: %v", err)
	}
	if payload["compression"] != "gzip" {
		t.Errorf("缺省压缩方式应为 gzip，实际 %v", payload["compression"])
	}
}

// TestCreateBackupBadCompression 非法压缩 → 422。
func TestCreateBackupBadCompression(t *testing.T) {
	d := newDepot(t)
	assertProblem(t,
		d.do(t, http.MethodPost, "/admin/database/backups", `{"compression":"rar"}`, adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestCreateBackupSingleFlight 已有未完成任务 → 409。
func TestCreateBackupSingleFlight(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{{
		ID:      90,
		Kind:    background.KindDBBackup,
		Status:  background.StatusRunning,
		Payload: json.RawMessage(`{"op":"optimize"}`),
	}}
	p := assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups", "", adminClaims()),
		http.StatusConflict, errs.CodeIDNConflict)
	if !strings.Contains(p.Detail, "optimize") {
		t.Errorf("409 的 detail 应点明正在进行的任务类型，实际 %q", p.Detail)
	}
	if len(d.tasks.created) != 0 {
		t.Error("单飞拦截后不得再创建任务")
	}
}

// TestCreateBackupClaimTakenByWorker 真实 worker 已抢走 → 不改写它的状态。
func TestCreateBackupClaimTakenByWorker(t *testing.T) {
	d := newDepot(t)
	d.tasks.autoClaim = true
	rec := d.do(t, http.MethodPost, "/admin/database/backups", "", adminClaims())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码应为 202，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	if len(d.tasks.fails) != 0 {
		t.Fatalf("被 worker 抢走后不得再写 failed，实际 %v", d.tasks.fails)
	}
}

// TestCreateBackupRepoFailure 仓储故障 / 故障注入 → 500。
func TestCreateBackupRepoFailure(t *testing.T) {
	d := newDepot(t)
	d.repo.activeErr = errRepoDown
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)

	d2 := newDepot(t)
	d2.tasks.failErr = errRepoDown
	assertProblem(t, d2.do(t, http.MethodPost, "/admin/database/backups", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)

	d3 := newDepot(t)
	d3.repo.getErr = errRepoDown
	assertProblem(t, d3.do(t, http.MethodPost, "/admin/database/backups", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// TestCreateBackupRequiresAdmin 401 / 403。
func TestCreateBackupRequiresAdmin(t *testing.T) {
	d := newDepot(t)
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups", "", clientClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

// ─────────────────────────────────────────────────────────────
// 4. 优化
// ─────────────────────────────────────────────────────────────

// TestCreateOptimizationSuccess 成功路径：202 + BackgroundTask 形状。
func TestCreateOptimizationSuccess(t *testing.T) {
	d := newDepot(t)
	body := `{"tables":["billing_orders","accounts","billing_orders"]}`
	rec := d.do(t, http.MethodPost, "/admin/database/optimizations", body, adminClaims())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码应为 202，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	data := envelope[background.TaskView](t, rec)
	if data.Kind != string(background.KindDBBackup) {
		t.Errorf("kind 应为 db_backup，实际 %q", data.Kind)
	}
	if data.Status != string(background.StatusFailed) {
		t.Errorf("执行器未接入时应如实 failed，实际 %q", data.Status)
	}
	var payload struct {
		Op     string   `json:"op"`
		Tables []string `json:"tables"`
	}
	if err := json.Unmarshal(d.tasks.payloads[0], &payload); err != nil {
		t.Fatalf("payload 不是合法 JSON: %v", err)
	}
	if payload.Op != "optimize" {
		t.Errorf("op 应为 optimize，实际 %q", payload.Op)
	}
	if len(payload.Tables) != 2 {
		t.Errorf("表名应去重（2 张），实际 %v", payload.Tables)
	}
}

// TestCreateOptimizationValidation 入参非法 → 422，且不触达创建。
func TestCreateOptimizationValidation(t *testing.T) {
	cases := map[string]string{
		"空清单":       `{"tables":[]}`,
		"缺失 tables": `{}`,
		"非法表名":      `{"tables":["users; DROP TABLE x"]}`,
		"空表名":       `{"tables":[""]}`,
		"未知字段":      `{"tables":["x"],"extra":1}`,
		"非数组":       `{"tables":"users"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			d := newDepot(t)
			assertProblem(t, d.do(t, http.MethodPost, "/admin/database/optimizations", body, adminClaims()),
				http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
			if len(d.tasks.created) != 0 {
				t.Error("入参非法时不得创建任务")
			}
		})
	}
}

// TestCreateOptimizationTooManyTables 超过 500 张 → 422。
func TestCreateOptimizationTooManyTables(t *testing.T) {
	d := newDepot(t)
	names := make([]string, MaxTablesPerRequest+1)
	for i := range names {
		names[i] = "t_" + strconv.Itoa(i)
	}
	body, err := json.Marshal(map[string]any{"tables": names})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/optimizations", string(body), adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestCreateOptimizationRequiresAdmin 401 / 403。
func TestCreateOptimizationRequiresAdmin(t *testing.T) {
	d := newDepot(t)
	body := `{"tables":["users"]}`
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/optimizations", body, nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/optimizations", body, clientClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

// TestCreateOptimizationRepoFailure 仓储故障 → 500。
func TestCreateOptimizationRepoFailure(t *testing.T) {
	d := newDepot(t)
	d.repo.activeErr = errRepoDown
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/optimizations",
		`{"tables":["users"]}`, adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ─────────────────────────────────────────────────────────────
// 5. 校验
// ─────────────────────────────────────────────────────────────

// TestVerifyBackupOK 成功路径：重算值与记录一致 → ok=true，并写 verified_at。
func TestVerifyBackupOK(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	d.verifier.sum = "abc123"

	rec := d.do(t, http.MethodPost, "/admin/database/backups/101/verify", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	data := envelope[verifyView](t, rec)
	if !data.OK {
		t.Fatalf("应校验通过，实际 errors=%v", data.Errors)
	}
	if data.Checksum == nil || *data.Checksum != "abc123" {
		t.Errorf("checksum 应为重算值，实际 %+v", data.Checksum)
	}
	if data.ExpectedChecksum == nil || *data.ExpectedChecksum != "abc123" {
		t.Errorf("expected_checksum 应为记录值，实际 %+v", data.ExpectedChecksum)
	}
	if len(d.repo.markVerifiedCalls) != 1 {
		t.Fatalf("校验通过必须回写 verified_at，实际调用 %d 次", len(d.repo.markVerifiedCalls))
	}
	if len(d.repo.markFailedCalls) != 0 {
		t.Error("校验通过时不得写失败记录")
	}
}

// TestVerifyBackupChecksumMismatch 不匹配 → ok=false，写失败记录，不写 verified_at。
func TestVerifyBackupChecksumMismatch(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	d.verifier.sum = "different"

	rec := d.do(t, http.MethodPost, "/admin/database/backups/101/verify", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("不匹配也是有效结论，状态码应为 200，实际 %d", rec.Code)
	}
	data := envelope[verifyView](t, rec)
	if data.OK {
		t.Fatal("摘要不匹配必须判失败")
	}
	if len(data.Errors) == 0 {
		t.Error("ok=false 时 errors 必须非空")
	}
	if len(d.repo.markVerifiedCalls) != 0 {
		t.Error("校验失败不得写 verified_at（会让运维误读成『刚校验过』）")
	}
	if len(d.repo.markFailedCalls) != 1 {
		t.Fatalf("校验失败必须写失败记录，实际 %d 次", len(d.repo.markFailedCalls))
	}
}

// TestVerifyBackupMissingChecksum completed 但记录缺 sha256 → ok=false（不默认通过）。
func TestVerifyBackupMissingChecksum(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{{
		ID:      101,
		Kind:    background.KindDBBackup,
		Status:  background.StatusCompleted,
		Payload: json.RawMessage(`{"op":"backup"}`),
		Result:  json.RawMessage(`{"filename":"b1.sql"}`),
	}}
	d.verifier.sum = "abc123"
	rec := d.do(t, http.MethodPost, "/admin/database/backups/101/verify", "", adminClaims())
	data := envelope[verifyView](t, rec)
	if data.OK {
		t.Fatal("记录缺 sha256 时不得默认通过")
	}
	if data.ExpectedChecksum != nil {
		t.Error("记录缺摘要时 expected_checksum 必须为 null，不能编造")
	}
	if len(d.verifier.paths) != 0 {
		t.Error("没有期望值时不该去读文件")
	}
}

// TestVerifyBackupFileUnreadable 文件读不到 → ok=false + 原因（不泄漏路径）。
func TestVerifyBackupFileUnreadable(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	d.verifier.err = errors.New("open /var/backups/b1.sql: no such file")

	rec := d.do(t, http.MethodPost, "/admin/database/backups/101/verify", "", adminClaims())
	data := envelope[verifyView](t, rec)
	if data.OK {
		t.Fatal("文件读不到时不能判通过")
	}
	if strings.Contains(rec.Body.String(), "/var/backups") {
		t.Errorf("响应不得泄漏本地路径: %s", rec.Body.String())
	}
}

// TestVerifyBackupNotFound 不存在 / 不是备份 / 未完成。
func TestVerifyBackupNotFound(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101), optimizeTask(102)}

	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups/999/verify", "", adminClaims()),
		http.StatusNotFound, errs.CodePLTNotFound)
	// 优化任务不能被当成备份校验（否则一次 OPTIMIZE 的 result 会被当作备份摘要）
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups/102/verify", "", adminClaims()),
		http.StatusNotFound, errs.CodePLTNotFound)
	// 非数字 ID 同形 404
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups/abc/verify", "", adminClaims()),
		http.StatusNotFound, errs.CodePLTNotFound)
}

// TestVerifyBackupRunningIsConflict 未完成的备份 → 409。
func TestVerifyBackupRunningIsConflict(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{{
		ID:      101,
		Kind:    background.KindDBBackup,
		Status:  background.StatusRunning,
		Payload: json.RawMessage(`{"op":"backup"}`),
	}}
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups/101/verify", "", adminClaims()),
		http.StatusConflict, errs.CodeIDNConflict)
}

// TestVerifyBackupMarkFailureIs500 回写失败 → 500（结论没留住，不能报 200）。
func TestVerifyBackupMarkFailureIs500(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	d.verifier.sum = "abc123"
	d.repo.markErr = errRepoDown
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups/101/verify", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// TestVerifyBackupMarkRaceIsConflict 回写 0 行（并发变更）→ 409。
func TestVerifyBackupMarkRaceIsConflict(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	d.verifier.sum = "abc123"
	d.repo.markResult = false
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups/101/verify", "", adminClaims()),
		http.StatusConflict, errs.CodeIDNConflict)
}

// TestVerifyBackupRequiresAdmin 401 / 403。
func TestVerifyBackupRequiresAdmin(t *testing.T) {
	d := newDepot(t)
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups/101/verify", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups/101/verify", "", clientClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

// ─────────────────────────────────────────────────────────────
// 6. 恢复演练
// ─────────────────────────────────────────────────────────────

const validIdemKey = "drill-2026-11-21-abcdef"

// TestRestoreDrillSuccess 成功路径：202 + BackgroundTask。
func TestRestoreDrillSuccess(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	req := httptest.NewRequest(http.MethodPost, "/admin/database/backups/101/restore_drill",
		strings.NewReader(`{"tables":["accounts"]}`))
	req.Header.Set("Idempotency-Key", validIdemKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	d.handler.Routes().ServeHTTP(rec, withClaims(req, adminClaims()))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码应为 202，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	data := envelope[background.TaskView](t, rec)
	if data.Status != string(background.StatusFailed) {
		t.Errorf("执行器未接入时应如实 failed，实际 %q", data.Status)
	}
	var payload struct {
		Op       string `json:"op"`
		BackupID string `json:"backup_id"`
	}
	if err := json.Unmarshal(d.tasks.payloads[0], &payload); err != nil {
		t.Fatalf("payload 不是合法 JSON: %v", err)
	}
	if payload.Op != "restore_drill" || payload.BackupID != "101" {
		t.Errorf("payload 应含 op=restore_drill 与 backup_id=101，实际 %+v", payload)
	}
}

// TestRestoreDrillIdempotentReplay 同键重放返回首次任务，不新建。
func TestRestoreDrillIdempotentReplay(t *testing.T) {
	d := newDepot(t)
	first := completedBackup(101)
	first.ID = 700
	first.Payload = json.RawMessage(`{"op":"restore_drill","backup_id":"101"}`)
	first.Result = nil
	first.Error = ExecutorNotWiredCause
	first.Status = background.StatusFailed
	d.repo.tasks = []TaskRecord{completedBackup(101), first}
	// 让 FindByDedupe 命中：替身的 DedupeKey 来自 TaskRecord.dedupeKeyOverride
	first.DedupeKey = "database:drill:" + validIdemKey
	d.repo.tasks[1] = first

	req := httptest.NewRequest(http.MethodPost, "/admin/database/backups/101/restore_drill",
		strings.NewReader(`{}`))
	req.Header.Set("Idempotency-Key", validIdemKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	d.handler.Routes().ServeHTTP(rec, withClaims(req, adminClaims()))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("重放应 202，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	data := envelope[background.TaskView](t, rec)
	if data.ID != "700" {
		t.Errorf("重放必须返回首次创建的任务（700），实际 %q", data.ID)
	}
	if len(d.tasks.created) != 0 {
		t.Error("重放不得再创建任务")
	}
}

// TestRestoreDrillRequiresIdempotencyKey 缺键 → 422。
func TestRestoreDrillRequiresIdempotencyKey(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	rec := d.do(t, http.MethodPost, "/admin/database/backups/101/restore_drill", `{}`, adminClaims())
	assertProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid)

	req := httptest.NewRequest(http.MethodPost, "/admin/database/backups/101/restore_drill",
		strings.NewReader(`{}`))
	req.Header.Set("Idempotency-Key", "short")
	req.Header.Set("Content-Type", "application/json")
	shortRec := httptest.NewRecorder()
	d.handler.Routes().ServeHTTP(shortRec, withClaims(req, adminClaims()))
	assertProblem(t, shortRec, http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid)
}

// TestRestoreDrillNotFound 备份不存在 / 不是备份 → 404。
func TestRestoreDrillNotFound(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{optimizeTask(102)}
	req := httptest.NewRequest(http.MethodPost, "/admin/database/backups/102/restore_drill",
		strings.NewReader(`{}`))
	req.Header.Set("Idempotency-Key", validIdemKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	d.handler.Routes().ServeHTTP(rec, withClaims(req, adminClaims()))
	assertProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
}

// TestRestoreDrillRequiresCompletedAndVerified 未完成 / 未校验 → 409。
func TestRestoreDrillRequiresCompletedAndVerified(t *testing.T) {
	// 未完成
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{{
		ID:      101,
		Kind:    background.KindDBBackup,
		Status:  background.StatusRunning,
		Payload: json.RawMessage(`{"op":"backup"}`),
	}}
	req := httptest.NewRequest(http.MethodPost, "/admin/database/backups/101/restore_drill",
		strings.NewReader(`{}`))
	req.Header.Set("Idempotency-Key", validIdemKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	d.handler.Routes().ServeHTTP(rec, withClaims(req, adminClaims()))
	assertProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict)

	// 已完成但未校验
	d2 := newDepot(t)
	unverified := completedBackup(101)
	unverified.Result = json.RawMessage(`{"filename":"b1.sql","size_bytes":1024,"sha256":"abc"}`)
	d2.repo.tasks = []TaskRecord{unverified}
	req2 := httptest.NewRequest(http.MethodPost, "/admin/database/backups/101/restore_drill",
		strings.NewReader(`{}`))
	req2.Header.Set("Idempotency-Key", validIdemKey)
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	d2.handler.Routes().ServeHTTP(rec2, withClaims(req2, adminClaims()))
	p := assertProblem(t, rec2, http.StatusConflict, errs.CodeIDNConflict)
	if !strings.Contains(p.Detail, "校验") {
		t.Errorf("409 的 detail 应指向「先校验」，实际 %q", p.Detail)
	}
}

// TestRestoreDrillRejectsKeepTempDB keep_temp_db=true → 422。
func TestRestoreDrillRejectsKeepTempDB(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	req := httptest.NewRequest(http.MethodPost, "/admin/database/backups/101/restore_drill",
		strings.NewReader(`{"keep_temp_db":true}`))
	req.Header.Set("Idempotency-Key", validIdemKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	d.handler.Routes().ServeHTTP(rec, withClaims(req, adminClaims()))
	assertProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestRestoreDrillRequiresAdmin 401 / 403。
func TestRestoreDrillRequiresAdmin(t *testing.T) {
	d := newDepot(t)
	assertProblem(t, d.do(t, http.MethodPost, "/admin/database/backups/101/restore_drill", `{}`, nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
}

// TestRestoreDrillRepoFailure 仓储故障 → 500。
func TestRestoreDrillRepoFailure(t *testing.T) {
	d := newDepot(t)
	d.repo.dedupeErr = errRepoDown
	req := httptest.NewRequest(http.MethodPost, "/admin/database/backups/101/restore_drill",
		strings.NewReader(`{}`))
	req.Header.Set("Idempotency-Key", validIdemKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	d.handler.Routes().ServeHTTP(rec, withClaims(req, adminClaims()))
	assertProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
}

// ─────────────────────────────────────────────────────────────
// 7. 下载
// ─────────────────────────────────────────────────────────────

// TestDownloadBackupSuccess 成功路径：返回签名地址与失效时刻。
func TestDownloadBackupSuccess(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	rec := d.do(t, http.MethodGet, "/admin/database/backups/101/download", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d\nbody=%s", rec.Code, rec.Body.String())
	}
	data := envelope[downloadView](t, rec)
	if data.URL == "" || data.ExpiresAt.IsZero() {
		t.Fatalf("必须返回 url 与 expires_at，实际 %+v", data)
	}
}

// TestDownloadBackupNoSigner 未装配签名能力 → 500（不伪造 URL）。
func TestDownloadBackupNoSigner(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	_ = d
	svc, err := NewService(ServiceDeps{
		Repository: d.repo,
		Tasks:      d.bgSvc,
		Verifier:   d.verifier,
		Signer:     nil,
		Clock:      func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h, herr := NewHandler(Deps{Service: svc, ClaimsFrom: claimsFromCtx})
	if herr != nil {
		t.Fatalf("NewHandler: %v", herr)
	}
	req := withClaims(httptest.NewRequest(http.MethodGet,
		"/admin/database/backups/101/download", http.NoBody), adminClaims())
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)
	assertProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
}

// TestDownloadBackupNotFound 不存在 / 未完成 / 无文件 → 404。
func TestDownloadBackupNotFound(t *testing.T) {
	d := newDepot(t)
	running := completedBackup(101)
	running.Status = background.StatusRunning
	noFile := completedBackup(102)
	noFile.Result = json.RawMessage(`{"sha256":"abc","size_bytes":10}`)
	d.repo.tasks = []TaskRecord{running, noFile}

	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/backups/999/download", "", adminClaims()),
		http.StatusNotFound, errs.CodePLTNotFound)
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/backups/101/download", "", adminClaims()),
		http.StatusNotFound, errs.CodePLTNotFound)
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/backups/102/download", "", adminClaims()),
		http.StatusNotFound, errs.CodePLTNotFound)
}

// TestDownloadBackupSignerFailure 签名失败 → 500。
func TestDownloadBackupSignerFailure(t *testing.T) {
	d := newDepot(t)
	d.repo.tasks = []TaskRecord{completedBackup(101)}
	d.signer.err = errRepoDown
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/backups/101/download", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// TestDownloadBackupRequiresAdmin 401 / 403。
func TestDownloadBackupRequiresAdmin(t *testing.T) {
	d := newDepot(t)
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/backups/101/download", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	assertProblem(t, d.do(t, http.MethodGet, "/admin/database/backups/101/download", "", clientClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

// ─────────────────────────────────────────────────────────────
// 8. 构造与纯函数
// ─────────────────────────────────────────────────────────────

// TestNewServiceFailClosed 缺任一依赖即拒绝构造。
func TestNewServiceFailClosed(t *testing.T) {
	repo := newFakeRepo()
	tasks := mustBGService(t)
	verifier := &fakeVerifier{}

	if _, err := NewService(ServiceDeps{Tasks: tasks, Verifier: verifier}); err == nil {
		t.Error("缺 Repository 必须拒绝")
	}
	if _, err := NewService(ServiceDeps{Repository: repo, Verifier: verifier}); err == nil {
		t.Error("缺 Tasks 必须拒绝")
	}
	if _, err := NewService(ServiceDeps{Repository: repo, Tasks: tasks}); err == nil {
		t.Error("缺 Verifier 必须拒绝（只能默认校验通过）")
	}
	if _, err := NewService(ServiceDeps{Repository: repo, Tasks: tasks, Verifier: verifier}); err != nil {
		t.Errorf("依赖齐全应构造成功: %v", err)
	}
}

// TestNewHandlerFailClosed 缺依赖即拒绝构造。
func TestNewHandlerFailClosed(t *testing.T) {
	d := newDepot(t)
	if _, err := NewHandler(Deps{ClaimsFrom: claimsFromCtx}); err == nil {
		t.Error("缺 Service 必须拒绝")
	}
	if _, err := NewHandler(Deps{Service: d.svc}); err == nil {
		t.Error("缺 ClaimsFrom 必须拒绝")
	}
}

// TestOpValid 闭集。
func TestOpValid(t *testing.T) {
	for _, op := range []Op{OpBackup, OpOptimize, OpRestoreDrill} {
		if !op.Valid() {
			t.Errorf("%s 应合法", op)
		}
	}
	if Op("").Valid() || Op("Backup").Valid() {
		t.Error("空值或大小写不符不得被判为合法")
	}
}

// TestTaskRecordOpMissing payload 缺失 / 坏 JSON → 空 Op（不是 panic）。
func TestTaskRecordOpMissing(t *testing.T) {
	cases := []TaskRecord{
		{},
		{Payload: json.RawMessage(`not json`)},
		{Payload: json.RawMessage(`{"op":""}`)},
		{Payload: json.RawMessage(`[]`)},
	}
	for i := range cases {
		if got := cases[i].Op(); got != "" {
			t.Errorf("用例 %d 应返回空 Op，实际 %q", i, got)
		}
	}
}

// TestNormalizeTablesRules 表名规范化规则。
func TestNormalizeTablesRules(t *testing.T) {
	ok, err := normalizeTables([]string{" a ", "b", "a"})
	if err != nil {
		t.Fatalf("合法输入应通过: %v", err)
	}
	if len(ok) != 2 || ok[0] != "a" || ok[1] != "b" {
		t.Errorf("应去空白、去重并保留顺序，实际 %v", ok)
	}
	for _, bad := range [][]string{{}, {""}, {"a;drop"}, {"a`b"}, {strings.Repeat("x", 65)}} {
		if _, err := normalizeTables(bad); err == nil {
			t.Errorf("非法输入应被拒绝: %v", bad)
		}
	}
}

// TestParseBoolishShapes 布尔状值必须四种形状都能读。
func TestParseBoolishShapes(t *testing.T) {
	cases := map[string]*bool{
		`"true"`:  boolPtr(true),
		`"false"`: boolPtr(false),
		`true`:    boolPtr(true),
		`false`:   boolPtr(false),
		`1`:       boolPtr(true),
		`0`:       boolPtr(false),
		``:        nil,
		`null`:    nil,
		`"yes"`:   nil,
	}
	for raw, want := range cases {
		got, ok := parseBoolish(json.RawMessage(raw))
		if want == nil {
			if ok {
				t.Errorf("%q 不应被解析成布尔", raw)
			}
			continue
		}
		if !ok || got != *want {
			t.Errorf("%q 应解析为 %v，实际 (%v,%v)", raw, *want, got, ok)
		}
	}
}

// TestDeriveBackupStatus 状态派生规则。
func TestDeriveBackupStatus(t *testing.T) {
	good := &backupResult{SHA256: "abc", SizeBytes: int64Ptr(10)}
	if st, msg := deriveBackupStatus(&TaskRecord{Status: background.StatusCompleted}, good); st != background.StatusCompleted || msg != "" {
		t.Errorf("健康记录应保持 completed，实际 %s (%s)", st, msg)
	}
	if st, msg := deriveBackupStatus(&TaskRecord{Status: "weird"}, good); st != background.StatusFailed || msg == "" {
		t.Errorf("未知状态应降级为 failed 并给原因，实际 %s (%s)", st, msg)
	}
	if st, _ := deriveBackupStatus(nil, good); st != background.StatusFailed {
		t.Error("nil 记录应为 failed")
	}
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

func boolPtr(b bool) *bool { return &b }

func int64Ptr(v int64) *int64 { return &v }
