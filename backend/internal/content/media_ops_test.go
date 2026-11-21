package content

// 媒体库运维端点（存储驱动清单 / 迁移受理）的单测。
//
// 覆盖四类边界（每端点至少一条）：
//
//  1. 成功率路径：字段映射、顺序、dry_run 缺省、payload 与去重键；
//  2. 鉴权：缺 claims → 401、client 令牌 → 403（**两条端点各测一次**）；
//  3. 资源不存在：迁移任务在受理后消失 → 404；
//  4. 服务故障：用量聚合失败 / 任务创建失败 / 数据形状损坏 → 500。
//
// 另加本域特有的规则：驱动闭集（422）、源=目标（422）、已有迁移在执行（409）。
//
// 复用 admin_extra_test.go 的 serve / adminClaims / withClaims / claimsFromCtx
// 与 http_test.go 的 adminRequest 口径（同包测试共享标识符）。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// stubMediaUsage 是 MediaStorageUsageReader 的内存替身。
type stubMediaUsage struct {
	rows  []MediaDiskUsage
	err   error
	calls int
}

func (s *stubMediaUsage) MediaUsageByDisk(context.Context) ([]MediaDiskUsage, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return s.rows, nil
}

var _ MediaStorageUsageReader = (*stubMediaUsage)(nil)

// fakeMigrationTasks 是 MigrationTaskRunner 的内存替身（模拟任务状态机）。
//
// 默认行为按生产语义实现：Create 落一条 pending，Claim 只把 pending 置为
// running，Fail 只把 running 置为 failed。各字段的 *Err 钩子用于驱动错误分支。
type fakeMigrationTasks struct {
	task *background.Task

	createErr error
	claimErr  error
	failErr   error
	getErr    error
	// getNil 为 true 时 Get 返回 (nil, nil)，模拟适配器违约。
	getNil bool
	// completedDuringFail 模拟「桩写失败前，真实执行器已把任务推进成完成」：
	// Fail 返回 ErrNotRunning，同时任务终态变为 completed 并写入 result。
	completedDuringFail bool

	lastKind      background.TaskKind
	lastPayload   any
	lastDedupeKey string
	lastActor     background.Actor
	claimCalls    int
	failCalls     int
	failCause     error
}

func (f *fakeMigrationTasks) Create(_ context.Context, kind background.TaskKind, payload any, dedupeKey string, actor background.Actor) (*background.Task, error) {
	f.lastKind = kind
	f.lastPayload = payload
	f.lastDedupeKey = dedupeKey
	f.lastActor = actor
	if f.createErr != nil {
		return nil, f.createErr
	}
	if f.task == nil {
		f.task = &background.Task{
			ID:            77,
			Kind:          kind,
			Status:        background.StatusPending,
			CreatedByType: actor.Type,
			CreatedByID:   actor.ID,
			CreatedAt:     fixedNow(),
		}
	}
	return f.task, nil
}

func (f *fakeMigrationTasks) Claim(context.Context, uint64) error {
	f.claimCalls++
	if f.claimErr != nil {
		return f.claimErr
	}
	// 契约：只在 pending 上生效。已终态/已 running 时返回 ErrNotPending。
	if f.task != nil {
		if f.task.Status != background.StatusPending {
			return background.ErrNotPending
		}
		f.task.Status = background.StatusRunning
	}
	return nil
}

func (f *fakeMigrationTasks) Fail(_ context.Context, _ uint64, cause error) error {
	f.failCalls++
	f.failCause = cause
	if f.failErr != nil {
		if f.completedDuringFail && f.task != nil {
			finished := fixedNow()
			f.task.Status = background.StatusCompleted
			f.task.FinishedAt = &finished
			f.task.Result = []byte(`{"migrated_files":12,"failed_files":1}`)
		}
		return f.failErr
	}
	if f.task != nil {
		if f.task.Status != background.StatusRunning {
			return background.ErrNotRunning
		}
		f.task.Status = background.StatusFailed
		f.task.Error = cause.Error()
		finished := fixedNow()
		f.task.FinishedAt = &finished
	}
	return nil
}

func (f *fakeMigrationTasks) Get(context.Context, uint64) (*background.Task, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.getNil {
		return nil, nil
	}
	return f.task, nil
}

var _ MigrationTaskRunner = (*fakeMigrationTasks)(nil)

// ── 装配 ────────────────────────────────────────────────────────────────

// opsDeps 返回一套可用的最小依赖。
func opsDeps(t *testing.T, usage *stubMediaUsage, tasks *fakeMigrationTasks) MediaOpsDeps {
	t.Helper()
	storage, err := NewMediaStorageService(usage)
	if err != nil {
		t.Fatalf("构造 MediaStorageService 失败: %v", err)
	}
	migrations, err := NewMediaMigrationService(tasks)
	if err != nil {
		t.Fatalf("构造 MediaMigrationService 失败: %v", err)
	}
	return MediaOpsDeps{Storage: storage, Migrations: migrations, ClaimsFrom: claimsFromCtx}
}

// newMediaOpsRouter 按生产方式挂载管理端路由。
func newMediaOpsRouter(t *testing.T, deps MediaOpsDeps) chi.Router {
	t.Helper()
	h, err := NewMediaOpsHandler(deps)
	if err != nil {
		t.Fatalf("构造 MediaOpsHandler 失败: %v", err)
	}
	return h.Routes()
}

// ── 构造器 fail-closed ──────────────────────────────────────────────────

// TestNewMediaStorageServiceFailClosed 缺用量来源必须拒绝构造。
func TestNewMediaStorageServiceFailClosed(t *testing.T) {
	if _, err := NewMediaStorageService(nil); err == nil {
		t.Fatal("usage 为 nil 时应拒绝构造")
	}
}

// TestNewMediaMigrationServiceFailClosed 缺任务能力必须拒绝构造。
func TestNewMediaMigrationServiceFailClosed(t *testing.T) {
	if _, err := NewMediaMigrationService(nil); err == nil {
		t.Fatal("tasks 为 nil 时应拒绝构造")
	}
}

// TestNewMediaOpsHandlerFailClosed 逐个依赖置 nil，必须全部拒绝。
func TestNewMediaOpsHandlerFailClosed(t *testing.T) {
	base := func() MediaOpsDeps { return opsDeps(t, &stubMediaUsage{}, &fakeMigrationTasks{}) }
	cases := []struct {
		name    string
		breakIt func(*MediaOpsDeps)
	}{
		{"Storage", func(d *MediaOpsDeps) { d.Storage = nil }},
		{"Migrations", func(d *MediaOpsDeps) { d.Migrations = nil }},
		{"ClaimsFrom", func(d *MediaOpsDeps) { d.ClaimsFrom = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := base()
			tc.breakIt(&deps)
			if _, err := NewMediaOpsHandler(deps); err == nil {
				t.Fatalf("%s 为 nil 时应拒绝构造", tc.name)
			}
		})
	}
}

// ── 鉴权（两条端点各测 401 / 403）────────────────────────────────────────

// TestMediaOpsRoutesRequireAdmin 缺 claims → 401、client 令牌 → 403。
func TestMediaOpsRoutesRequireAdmin(t *testing.T) {
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, &fakeMigrationTasks{}))

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/admin/media/storage_drivers", ""},
		{http.MethodPost, "/admin/media/migrations", `{"from_driver":"local","to_driver":"s3"}`},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			rec := serve(t, r, httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body)))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("缺 claims 应 401，实际 %d；body=%s", rec.Code, rec.Body.String())
			}
			clientReq := withClaims(httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body)),
				&authz.Claims{Subject: "7", Type: authz.TypClient})
			rec = serve(t, r, clientReq)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("client 令牌应 403，实际 %d；body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestMediaOpsRejectsNonNumericSubject 主体不是正整数 → 403（不回退到 0）。
func TestMediaOpsRejectsNonNumericSubject(t *testing.T) {
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, &fakeMigrationTasks{}))
	for _, subject := range []string{"0", "abc", ""} {
		req := withClaims(httptest.NewRequest(http.MethodPost, "/admin/media/migrations",
			strings.NewReader(`{"from_driver":"local","to_driver":"s3"}`)),
			adminClaims(subject))
		rec := serve(t, r, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("主体 %q 应 403，实际 %d；body=%s", subject, rec.Code, rec.Body.String())
		}
	}
}

// ── 存储驱动清单 ────────────────────────────────────────────────────────

// TestListStorageDriversHappy 成功路径：闭集顺序、用量映射、闭集外 disk 忽略。
func TestListStorageDriversHappy(t *testing.T) {
	usage := &stubMediaUsage{rows: []MediaDiskUsage{
		// 故意乱序 + 一条闭集外的插件 slug：前者测排序，后者测过滤。
		{Disk: MediaDisk("qiniu"), FileCount: 9, TotalBytes: 999},
		{Disk: MediaDiskS3, FileCount: 2, TotalBytes: 2048},
		{Disk: MediaDiskLocal, FileCount: 5, TotalBytes: 1024},
	}}
	r := newMediaOpsRouter(t, opsDeps(t, usage, &fakeMigrationTasks{}))

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/media/storage_drivers"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	items := decodeExtraData[[]mediaStorageDriverResponse](t, rec)
	if len(items) != 4 {
		t.Fatalf("应返回 4 个驱动（闭集），实际 %d：%+v", len(items), items)
	}
	wantOrder := []string{"local", "cos", "oss", "s3"}
	for i, want := range wantOrder {
		if items[i].Code != want {
			t.Fatalf("第 %d 个驱动应为 %s，实际 %s", i, want, items[i].Code)
		}
	}
	if !items[0].Active {
		t.Fatal("local 应为 active（默认驱动）")
	}
	if items[0].FileCount != 5 || items[0].TotalBytes != 1024 {
		t.Fatalf("local 用量映射错误: %+v", items[0])
	}
	if items[3].FileCount != 2 || items[3].TotalBytes != 2048 {
		t.Fatalf("s3 用量映射错误: %+v", items[3])
	}
	// 无文件的驱动：0 / 0，而不是缺省或 null。
	if items[1].FileCount != 0 || items[1].TotalBytes != 0 {
		t.Fatalf("无用量驱动应为 0/0，实际 %+v", items[1])
	}
	if items[1].Active || items[2].Active || items[3].Active {
		t.Fatal("远程驱动当前应全部 inactive（执行器未接入）")
	}
	for _, item := range items {
		if item.Name == "" {
			t.Fatalf("驱动 %s 缺少展示名", item.Code)
		}
	}
}

// TestListStorageDriversRepoFailure 聚合失败归一为 500（不回退成 0）。
func TestListStorageDriversRepoFailure(t *testing.T) {
	usage := &stubMediaUsage{err: errors.New("db down")}
	r := newMediaOpsRouter(t, opsDeps(t, usage, &fakeMigrationTasks{}))

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/media/storage_drivers"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("聚合失败应 500，实际 %d", rec.Code)
	}
}

// TestListStorageDriversRejectsCorruptUsage 用量数据形状损坏 → 500（不静默吞）。
func TestListStorageDriversRejectsCorruptUsage(t *testing.T) {
	cases := []struct {
		name string
		rows []MediaDiskUsage
	}{
		{"负数文件数", []MediaDiskUsage{{Disk: MediaDiskLocal, FileCount: -1}}},
		{"负数字节数", []MediaDiskUsage{{Disk: MediaDiskS3, TotalBytes: -1}}},
		{"空 disk", []MediaDiskUsage{{Disk: "", FileCount: 1}}},
		{"重复 disk", []MediaDiskUsage{
			{Disk: MediaDiskLocal, FileCount: 1},
			{Disk: MediaDiskLocal, FileCount: 2},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{rows: tc.rows}, &fakeMigrationTasks{}))
			rec := serve(t, r, adminRequest(http.MethodGet, "/admin/media/storage_drivers"))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s 应 500，实际 %d；body=%s", tc.name, rec.Code, rec.Body.String())
			}
			if code := problemCodeFromBody(t, rec); code != errs.CodePLTInternal {
				t.Fatalf("%s 的错误码应为 PLT_INTERNAL，实际 %s", tc.name, code)
			}
		})
	}
}

// ── 迁移受理 ────────────────────────────────────────────────────────────

// TestCreateMigrationHappy 成功路径：202、任务被认领并失败、payload 与去重键正确。
func TestCreateMigrationHappy(t *testing.T) {
	tasks := &fakeMigrationTasks{}
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, tasks))

	rec := serve(t, r, migrationRequest(t, map[string]any{"from_driver": "local", "to_driver": "s3"}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d；body=%s", rec.Code, rec.Body.String())
	}

	body := decodeExtraData[mediaMigrationResponse](t, rec)
	if body.ID != "77" {
		t.Fatalf("任务 ID 应为 \"77\"，实际 %q", body.ID)
	}
	if body.Kind != string(background.KindMediaMigration) {
		t.Fatalf("kind 应为 media_migration，实际 %q", body.Kind)
	}
	// 执行器未接入：任务必须如实失败并写明原因，绝不假装完成。
	if body.Status != string(background.StatusFailed) {
		t.Fatalf("执行器未接入时任务应 failed，实际 %q", body.Status)
	}
	if body.Error == nil || !strings.Contains(*body.Error, "执行器未接入") {
		t.Fatalf("失败原因必须写明「执行器未接入」，实际 %v", body.Error)
	}
	if body.FromDriver != "local" || body.ToDriver != "s3" {
		t.Fatalf("方向回显错误: %s → %s", body.FromDriver, body.ToDriver)
	}
	if !body.DryRun {
		t.Fatal("dry_run 缺省应为 true（安全默认）")
	}
	if body.MigratedFiles != 0 || body.FailedFiles != 0 {
		t.Fatalf("未搬任何文件时计数应为 0，实际 migrated=%d failed=%d",
			body.MigratedFiles, body.FailedFiles)
	}

	if tasks.lastKind != background.KindMediaMigration {
		t.Fatalf("任务 kind 应为 media_migration，实际 %s", string(tasks.lastKind))
	}
	if tasks.lastDedupeKey != mediaMigrationDedupeKey {
		t.Fatalf("去重键应为 %q，实际 %q", mediaMigrationDedupeKey, tasks.lastDedupeKey)
	}
	if tasks.lastActor.Type != background.ActorAdmin || tasks.lastActor.ID != 42 {
		t.Fatalf("发起方应为 admin/42，实际 %+v", tasks.lastActor)
	}
	payload, ok := tasks.lastPayload.(mediaMigrationPayload)
	if !ok {
		t.Fatalf("payload 类型应为 mediaMigrationPayload，实际 %T", tasks.lastPayload)
	}
	if payload.Op != mediaMigrationOp || payload.FromDriver != "local" ||
		payload.ToDriver != "s3" || !payload.DryRun {
		t.Fatalf("payload 内容错误: %+v", payload)
	}
	if tasks.claimCalls != 1 || tasks.failCalls != 1 {
		t.Fatalf("应恰好认领并失败一次，实际 claim=%d fail=%d", tasks.claimCalls, tasks.failCalls)
	}
}

// TestCreateMigrationExplicitDryRunFalse 显式 false 必须被尊重（不能被默认值覆盖）。
func TestCreateMigrationExplicitDryRunFalse(t *testing.T) {
	tasks := &fakeMigrationTasks{}
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, tasks))

	rec := serve(t, r, migrationRequest(t, map[string]any{"from_driver": "s3", "to_driver": "local", "dry_run": false}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	body := decodeExtraData[mediaMigrationResponse](t, rec)
	if body.DryRun {
		t.Fatal("显式传 dry_run=false 时不应被默认值覆盖")
	}
	if body.FromDriver != "s3" || body.ToDriver != "local" {
		t.Fatalf("方向回显错误: %s → %s", body.FromDriver, body.ToDriver)
	}
}

// TestCreateMigrationRejectsBadDrivers 驱动非法 / 同上 / 缺失 → 422。
func TestCreateMigrationRejectsBadDrivers(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
	}{
		{"缺少 from_driver", map[string]any{"to_driver": "s3"}},
		{"缺少 to_driver", map[string]any{"from_driver": "local"}},
		{"闭集外驱动", map[string]any{"from_driver": "local", "to_driver": "qiniu"}},
		{"源与目标相同", map[string]any{"from_driver": "s3", "to_driver": "s3"}},
		{"空白驱动", map[string]any{"from_driver": "  ", "to_driver": "s3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tasks := &fakeMigrationTasks{}
			r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, tasks))
			rec := serve(t, r, migrationRequest(t, tc.body))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s 应 422，实际 %d；body=%s", tc.name, rec.Code, rec.Body.String())
			}
			if tasks.lastKind != "" {
				t.Fatal("422 时不得创建任务（校验必须先于副作用）")
			}
		})
	}
}

// TestCreateMigrationRejectsUnknownField 未知字段（含拼错的 dry_run）→ 422。
func TestCreateMigrationRejectsUnknownField(t *testing.T) {
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, &fakeMigrationTasks{}))
	rec := serve(t, r, migrationRequest(t, map[string]any{"from_driver": "local", "to_driver": "s3", "dryrun": true}))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段应 422，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
}

// TestCreateMigrationConflictWhenAlreadyRunning 已有任务被认领 → 409。
func TestCreateMigrationConflictWhenAlreadyRunning(t *testing.T) {
	tasks := &fakeMigrationTasks{
		claimErr: fmtNotPending(),
	}
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, tasks))

	rec := serve(t, r, migrationRequest(t, map[string]any{"from_driver": "local", "to_driver": "s3"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("已有迁移在执行时应 409，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if code := problemCodeFromBody(t, rec); code != errs.CodeIDNConflict {
		t.Fatalf("冲突码应为 IDN_CONFLICT，实际 %s", code)
	}
}

// TestCreateMigrationNotFoundWhenTaskVanishes 受理后任务消失 → 404。
//
// 这是「资源不存在」在本端点的唯一真实形态：任务由本请求刚创建，
// 回读却查不到，只可能是任务表被并发清理（运维动作）。
func TestCreateMigrationNotFoundWhenTaskVanishes(t *testing.T) {
	tasks := &fakeMigrationTasks{getErr: background.ErrTaskNotFound}
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, tasks))

	rec := serve(t, r, migrationRequest(t, map[string]any{"from_driver": "local", "to_driver": "s3"}))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("任务消失应 404，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if code := problemCodeFromBody(t, rec); code != errs.CodePLTNotFound {
		t.Fatalf("错误码应为 PLT_NOT_FOUND，实际 %s", code)
	}
}

// TestCreateMigrationCreateFailure 任务创建失败 → 500。
func TestCreateMigrationCreateFailure(t *testing.T) {
	tasks := &fakeMigrationTasks{createErr: errors.New("db down")}
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, tasks))

	rec := serve(t, r, migrationRequest(t, map[string]any{"from_driver": "local", "to_driver": "s3"}))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("创建失败应 500，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
}

// TestCreateMigrationGetNilIsInternal Get 返回 (nil, nil)（适配器违约）→ 500。
func TestCreateMigrationGetNilIsInternal(t *testing.T) {
	tasks := &fakeMigrationTasks{getNil: true}
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, tasks))

	rec := serve(t, r, migrationRequest(t, map[string]any{"from_driver": "local", "to_driver": "s3"}))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("Get 违约应 500，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
}

// TestCreateMigrationFailConflictTolerated 标记失败时遇状态冲突 → 不覆盖，202 照常。
//
// 场景：桩认领后、写 failed 前，真实执行器把任务推进成完成。此时
// ErrNotRunning 不该让本次请求失败——任务状态以执行器写入的为准，
// 且它写进 result 的迁移数必须如实透出（不能回 0 谎报「一个都没搬」）。
func TestCreateMigrationFailConflictTolerated(t *testing.T) {
	tasks := &fakeMigrationTasks{
		failErr:             background.ErrNotRunning,
		completedDuringFail: true,
	}
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, tasks))

	rec := serve(t, r, migrationRequest(t, map[string]any{"from_driver": "local", "to_driver": "cos"}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态冲突应容错为 202，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	body := decodeExtraData[mediaMigrationResponse](t, rec)
	if body.Status != string(background.StatusCompleted) {
		t.Fatalf("应回读真实终态 completed，实际 %q", body.Status)
	}
	if body.MigratedFiles != 12 || body.FailedFiles != 1 {
		t.Fatalf("执行器写入的迁移数必须透出（12/1），实际 %d/%d",
			body.MigratedFiles, body.FailedFiles)
	}
}

// TestDecodeMediaMigrationResult 结果解析：正常 / 空 / 损坏 / 负数。
func TestDecodeMediaMigrationResult(t *testing.T) {
	cases := []struct {
		name         string
		raw          string
		wantMigrated int64
		wantFailed   int64
	}{
		{"正常", `{"migrated_files":7,"failed_files":2}`, 7, 2},
		{"空", "", 0, 0},
		{"null", "null", 0, 0},
		{"损坏", `{"migrated_files":`, 0, 0},
		{"负数夹到 0", `{"migrated_files":-3,"failed_files":-1}`, 0, 0},
		{"缺字段", `{}`, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			migrated, failed := decodeMediaMigrationResult([]byte(tc.raw))
			if migrated != tc.wantMigrated || failed != tc.wantFailed {
				t.Fatalf("期望 %d/%d，实际 %d/%d",
					tc.wantMigrated, tc.wantFailed, migrated, failed)
			}
		})
	}
}

// ── 服务层边界 ──────────────────────────────────────────────────────────

// TestMigrationServiceRejectsZeroActor 直接调用服务时 ActorID=0 → 500（装配问题）。
func TestMigrationServiceRejectsZeroActor(t *testing.T) {
	tasks := &fakeMigrationTasks{}
	svc, err := NewMediaMigrationService(tasks)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	_, err = svc.Start(context.Background(), MediaMigrationInput{
		FromDriver: MediaDiskLocal, ToDriver: MediaDiskS3, ActorID: 0,
	})
	if err == nil {
		t.Fatal("ActorID=0 应报错")
	}
	if code := errs.As(err); code == nil || code.Code != errs.CodePLTInternal {
		t.Fatalf("ActorID=0 应归为 PLT_INTERNAL，实际 %v", err)
	}
	if tasks.lastKind != "" {
		t.Fatal("ActorID=0 时不得创建任务")
	}
}

// TestMigrationServiceNormalizesDrivers 驱动大小写与空白必须归一。
func TestMigrationServiceNormalizesDrivers(t *testing.T) {
	tasks := &fakeMigrationTasks{}
	svc, err := NewMediaMigrationService(tasks)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	out, err := svc.Start(context.Background(), MediaMigrationInput{
		FromDriver: MediaDisk("  LOCAL "), ToDriver: MediaDisk("S3"), ActorID: 9,
	})
	if err != nil {
		t.Fatalf("归一后应受理成功: %v", err)
	}
	if out.FromDriver != MediaDiskLocal || out.ToDriver != MediaDiskS3 {
		t.Fatalf("驱动未归一: %s → %s", string(out.FromDriver), string(out.ToDriver))
	}
}

// TestNormalizeMediaDriverRejectsUnknown 闭集外 / 空值一律 422。
func TestNormalizeMediaDriverRejectsUnknown(t *testing.T) {
	for _, raw := range []MediaDisk{"", "  ", "qiniu", "LOCALX", "s 3"} {
		if _, err := normalizeMediaDriver(raw, "from_driver"); err == nil {
			t.Fatalf("驱动 %q 应被拒绝", string(raw))
		}
	}
	for _, ok := range []MediaDisk{"local", "s3", "oss", "cos", " OSS "} {
		if _, err := normalizeMediaDriver(ok, "to_driver"); err != nil {
			t.Fatalf("驱动 %q 应被接受，实际 %v", string(ok), err)
		}
	}
}

// TestMediaMigrationDedupeKeyStable 去重键必须是常量（两个方向共用同一把锁）。
func TestMediaMigrationDedupeKeyStable(t *testing.T) {
	if mediaMigrationDedupeKey != "media/migration" {
		t.Fatalf("去重键被改动：%q（改动会让两个方向的迁移同时跑）", mediaMigrationDedupeKey)
	}
	if mediaMigrationOp != "media_migration" {
		t.Fatalf("payload op 被改动：%q", mediaMigrationOp)
	}
}

// TestMediaDiskConstantsMatchContract 三个远程驱动常量必须与契约枚举一致。
func TestMediaDiskConstantsMatchContract(t *testing.T) {
	want := map[MediaDisk]bool{
		MediaDiskLocal: true, MediaDiskS3: true, MediaDiskOss: true, MediaDiskCos: true,
	}
	if len(mediaStorageDriverSpecs) != len(want) {
		t.Fatalf("驱动清单应为 %d 项，实际 %d", len(want), len(mediaStorageDriverSpecs))
	}
	for _, spec := range mediaStorageDriverSpecs {
		if !want[spec.Code] {
			t.Fatalf("清单里出现契约枚举外的驱动 %q", string(spec.Code))
		}
		delete(want, spec.Code)
	}
	if len(want) != 0 {
		t.Fatalf("清单缺少契约枚举里的驱动: %v", want)
	}
}

// TestListStorageDriversUnknownPathIs404 静态清单端点没有路径参数，
// 「不存在」只可能来自子路径拼错：必须 404 而不是被任何兜底逻辑吞成 200。
//
// 这是该端点的 404 形态（对比迁移端点的「受理后任务消失」）。
func TestListStorageDriversUnknownPathIs404(t *testing.T) {
	r := newMediaOpsRouter(t, opsDeps(t, &stubMediaUsage{}, &fakeMigrationTasks{}))
	for _, path := range []string{
		"/admin/media/storage_drivers/s3",
		"/admin/media/storage_driver",
		"/admin/media/storage_drivers/",
	} {
		t.Run(path, func(t *testing.T) {
			rec := serve(t, r, adminRequest(http.MethodGet, path))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s 应 404，实际 %d", path, rec.Code)
			}
		})
	}
}

// TestStorageDriverCodesMentionEveryDriver 错误文案里的驱动列表必须覆盖全部闭集。
//
// 文案是手写常量（顺序稳定），因此需要一条测试防止「新增驱动却忘了改文案」：
// 漏写会让 422 的提示告诉用户一个不存在的合法值集合。
func TestStorageDriverCodesMentionEveryDriver(t *testing.T) {
	for _, spec := range mediaStorageDriverSpecs {
		if !strings.Contains(mediaStorageDriverCodes, string(spec.Code)) {
			t.Fatalf("错误文案 %q 未包含驱动 %q", mediaStorageDriverCodes, string(spec.Code))
		}
	}
}

// ── 辅助 ────────────────────────────────────────────────────────────────

// migrationRequest 构造一次「带管理端 claims 的迁移受理」请求。
//
// 不接受 method 参数：两条端点里只有迁移带请求体，方法恒为 POST；
// 让调用方传方法只会给「把 POST 端点误测成 GET」留空间。
func migrationRequest(t *testing.T, payload any) *http.Request {
	t.Helper()
	return withClaims(
		jsonRequest(t, http.MethodPost, "/admin/media/migrations", payload),
		adminClaims(testAdminSubject))
}

// fmtNotPending 构造一个被包装过的 ErrNotPending。
//
// 包一层是刻意的：用例层用 errors.Is 判断，
// 直接返回哨兵会掩盖「包装后是否还能识别」这个真实风险。
func fmtNotPending() error {
	return errors.Join(background.ErrNotPending, errors.New("任务当前状态 running"))
}
