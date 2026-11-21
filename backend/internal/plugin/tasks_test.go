package plugin

// 升级与扫描的领域单测：受理（202 语义）、dedupe、执行体桩。
//
// 不连数据库：后台任务能力用内存替身，调度器替换成同步执行，
// 因此「请求返回前任务状态是否已推进」是确定的，不依赖 sleep。
//
// 重点边界：
//   - 未装配 Tasks 时两条端点必须 500（不是静默成功、也不是 404）；
//   - 插件不存在必须先于任务创建被拒（否则会留下指向幽灵插件的任务）；
//   - 执行体绝不伪造成功：认领后一律以「清单真源未定义」失败；
//   - 认领冲突（ErrNotPending）必须**跳过执行**，不得改写别人的任务。

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// fakeTasks 是内存后台任务表。
//
// 去重语义照抄真实表的生成列：**只有未完成任务**参与去重，
// 终态行不阻止同 key 的新任务——这正是「桩失败后重试能真正新建」的前提。
type fakeTasks struct {
	nextID    uint64
	rows      map[uint64]*background.Task
	createErr error
	claimErr  error
	failErr   error
	// created 记录每次 Create 的入参（按调用顺序）。
	created []fakeTaskCreate
	// claimed / failed 记录调用过的任务 ID。
	claimed []uint64
	failed  map[uint64]string
}

type fakeTaskCreate struct {
	kind      background.TaskKind
	dedupeKey string
	actor     background.Actor
	payload   any
}

func newFakeTasks() *fakeTasks {
	return &fakeTasks{nextID: 1, rows: map[uint64]*background.Task{}, failed: map[uint64]string{}}
}

func (f *fakeTasks) Create(_ context.Context, kind background.TaskKind, payload any, dedupeKey string, actor background.Actor) (*background.Task, error) {
	f.created = append(f.created, fakeTaskCreate{kind: kind, dedupeKey: dedupeKey, actor: actor, payload: payload})
	if f.createErr != nil {
		return nil, f.createErr
	}
	for _, row := range f.rows {
		if row.Kind == kind && row.DedupeKey == dedupeKey && row.Status.Active() {
			cp := *row
			return &cp, nil
		}
	}
	if err := actor.Validate(); err != nil {
		return nil, err
	}
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	row := &background.Task{
		ID:        f.nextID,
		Kind:      kind,
		Status:    background.StatusPending,
		DedupeKey: dedupeKey,
		CreatedAt: now,
	}
	row.CreatedByType, row.CreatedByID = actor.Type, actor.ID
	f.rows[row.ID] = row
	f.nextID++
	cp := *row
	return &cp, nil
}

func (f *fakeTasks) Claim(_ context.Context, id uint64) error {
	f.claimed = append(f.claimed, id)
	if f.claimErr != nil {
		return f.claimErr
	}
	row, ok := f.rows[id]
	if !ok {
		return background.ErrTaskNotFound
	}
	if !row.Status.Active() || row.Status != background.StatusPending {
		return background.ErrNotPending
	}
	row.Status = background.StatusRunning
	return nil
}

func (f *fakeTasks) Fail(_ context.Context, id uint64, cause error) error {
	if f.failErr != nil {
		return f.failErr
	}
	if cause == nil {
		return errors.New("fake: cause 不能为 nil")
	}
	row, ok := f.rows[id]
	if !ok {
		return background.ErrTaskNotFound
	}
	if row.Status != background.StatusRunning {
		return background.ErrNotRunning
	}
	row.Status = background.StatusFailed
	row.Error = cause.Error()
	f.failed[id] = cause.Error()
	return nil
}

// newTaskService 构造带任务能力的服务；调度器同步执行（返回时任务已推进）。
func newTaskService(t *testing.T, repo *fakeRepo, tasks *fakeTasks) *Service {
	t.Helper()
	if repo == nil {
		repo = newFakeRepo()
	}
	if tasks == nil {
		tasks = newFakeTasks()
	}
	svc, err := NewService(repo, nil, WithTasks(tasks))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.clock = testClock()
	svc.dispatch = func(fn func()) { fn() }
	return svc
}

// ── 构造 ────────────────────────────────────────────────────────────────

// TestWithTasksRejectsNil 显式注入 nil 必须在构造阶段失败。
func TestWithTasksRejectsNil(t *testing.T) {
	if _, err := NewService(newFakeRepo(), nil, WithTasks(nil)); err == nil {
		t.Fatal("WithTasks(nil) 应拒绝构造")
	}
}

// TestNewServiceRejectsNilOption nil Option 必须在构造阶段失败。
func TestNewServiceRejectsNilOption(t *testing.T) {
	if _, err := NewService(newFakeRepo(), nil, nil); err == nil {
		t.Fatal("nil Option 应拒绝构造")
	}
}

// TestTasksOptionKeepsOtherEndpointsUsable 未装配任务能力时，
// 其余读端点仍然可用（任务表缺失不该让整个域不可用）。
func TestTasksOptionKeepsOtherEndpointsUsable(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	svc := newService(t, repo, nil)

	if _, err := svc.List(context.Background(), ""); err != nil {
		t.Fatalf("未装配 Tasks 时 List 应正常: %v", err)
	}
	_, err := svc.RequestScan(context.Background(), 1, 42)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("未装配 Tasks 时 RequestScan 应 500，实际 %v", err)
	}
}

// ── 扫描受理 ────────────────────────────────────────────────────────────

// TestRequestScanCreatesTask 受理成功的形状与去重键。
func TestRequestScanCreatesTask(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 7, Domain: DomainSMS, Slug: "aliyun"}}
	tasks := newFakeTasks()
	svc := newTaskService(t, repo, tasks)

	task, err := svc.RequestScan(context.Background(), 7, 42)
	if err != nil {
		t.Fatalf("RequestScan: %v", err)
	}
	if task.Kind != background.KindPluginScan {
		t.Fatalf("kind = %q，期望 %q", task.Kind, background.KindPluginScan)
	}
	if task.DedupeKey != "plugin/7" {
		t.Fatalf("去重键 = %q，期望 plugin/7", task.DedupeKey)
	}
	if len(tasks.created) != 1 {
		t.Fatalf("Create 调用次数 = %d", len(tasks.created))
	}
	if got := tasks.created[0].actor; got.Type != background.ActorAdmin || got.ID != 42 {
		t.Fatalf("发起方 = %+v，期望 admin/42", got)
	}
	payload, ok := tasks.created[0].payload.(scanTaskPayload)
	if !ok {
		t.Fatalf("payload 类型 = %T", tasks.created[0].payload)
	}
	if payload.PluginID != 7 || payload.Domain != DomainSMS || payload.Slug != "aliyun" {
		t.Fatalf("payload = %+v", payload)
	}
}

// TestRequestScanPluginNotFound 插件不存在 → 404，且**不创建**任务。
func TestRequestScanPluginNotFound(t *testing.T) {
	tasks := newFakeTasks()
	svc := newTaskService(t, nil, tasks)

	_, err := svc.RequestScan(context.Background(), 999, 42)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
	if len(tasks.created) != 0 {
		t.Fatal("插件不存在时不得创建任务（会留下指向幽灵插件的任务）")
	}
}

// TestRequestScanRejectsZeroActor 操作人 0 → 500（装配错误，不是入参错误）。
func TestRequestScanRejectsZeroActor(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	tasks := newFakeTasks()
	svc := newTaskService(t, repo, tasks)

	_, err := svc.RequestScan(context.Background(), 1, 0)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("期望 500，实际 %v", err)
	}
	if len(tasks.created) != 0 {
		t.Fatal("操作人非法时不得创建任务")
	}
}

// TestRequestScanCreateFailureWrapped 仓储故障必须包上下文后上抛。
func TestRequestScanCreateFailureWrapped(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	tasks := newFakeTasks()
	tasks.createErr = errors.New("db down")
	svc := newTaskService(t, repo, tasks)

	_, err := svc.RequestScan(context.Background(), 1, 42)
	if err == nil {
		t.Fatal("应返回错误")
	}
	if e := errs.As(err); e != nil {
		t.Fatalf("存储故障不应被归成业务错误码，实际 %v", e)
	}
}

// TestRequestScanDedupesActiveTask 连点两次扫描只产生一条任务。
//
// 调度器换成 no-op：真实环境里异步执行需要时间，两次点击会落在
// 「第一条还在 pending/running」的窗口内——这正是 dedupe 要解决的场景。
// 用同步调度会让第一条瞬间进入终态，反过来证明的是「终态不去重」
// （见 TestRequestScanRetryAfterTerminalCreatesNew）。
func TestRequestScanDedupesActiveTask(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 7, Domain: DomainSMS, Slug: "a"}}
	tasks := newFakeTasks()
	svc := newTaskService(t, repo, tasks)
	svc.dispatch = func(func()) {}

	first, err := svc.RequestScan(context.Background(), 7, 42)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.RequestScan(context.Background(), 7, 42)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("第二次点击应复用任务 %d，实际新建 %d", first.ID, second.ID)
	}
	if len(tasks.rows) != 1 {
		t.Fatalf("任务行数 = %d，期望 1", len(tasks.rows))
	}
}

// TestRequestScanRetryAfterTerminalCreatesNew 桩失败后可重试新建任务。
//
// 终态行不参与去重：否则「裁决落地后重试」会永远拿到那条失败任务。
func TestRequestScanRetryAfterTerminalCreatesNew(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 7, Domain: DomainSMS, Slug: "a"}}
	tasks := newFakeTasks()
	svc := newTaskService(t, repo, tasks)

	first, err := svc.RequestScan(context.Background(), 7, 42)
	if err != nil {
		t.Fatal(err)
	}
	// 同步调度器已让任务进入 failed。
	if got := tasks.rows[first.ID].Status; got != background.StatusFailed {
		t.Fatalf("受理后任务应已失败（桩），实际 %s", got)
	}
	second, err := svc.RequestScan(context.Background(), 7, 42)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID {
		t.Fatal("终态任务不应参与去重，重试必须新建")
	}
}

// ── 升级受理 ────────────────────────────────────────────────────────────

// TestRequestUpgradeCreatesTask 升级受理的形状与去重键（含目标版本）。
func TestRequestUpgradeCreatesTask(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 9, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}}
	tasks := newFakeTasks()
	svc := newTaskService(t, repo, tasks)

	task, err := svc.RequestUpgrade(context.Background(), 9, " 1.2.0 ", 42)
	if err != nil {
		t.Fatalf("RequestUpgrade: %v", err)
	}
	if task.Kind != background.KindPluginUpgrade {
		t.Fatalf("kind = %q", task.Kind)
	}
	if task.DedupeKey != "plugin/9/1.2.0" {
		t.Fatalf("去重键 = %q（版本应被 trim）", task.DedupeKey)
	}
	payload, ok := tasks.created[0].payload.(upgradeTaskPayload)
	if !ok {
		t.Fatalf("payload 类型 = %T", tasks.created[0].payload)
	}
	if payload.TargetVersion != "1.2.0" || payload.PluginID != 9 {
		t.Fatalf("payload = %+v", payload)
	}
}

// TestRequestUpgradeDifferentVersionsDoNotDedupe 升级到不同版本是两件事。
func TestRequestUpgradeDifferentVersionsDoNotDedupe(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 9, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}}
	tasks := newFakeTasks()
	// 让任务停在 pending，模拟「第一条尚未被 worker 认领」。
	svc := newTaskService(t, repo, tasks)
	svc.dispatch = func(func()) {}

	first, err := svc.RequestUpgrade(context.Background(), 9, "1.1.0", 42)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.RequestUpgrade(context.Background(), 9, "1.2.0", 42)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == second.ID {
		t.Fatal("不同目标版本不应复用到同一个任务")
	}
}

// TestRequestUpgradeValidation 目标版本的入参校验（422，且不建任务）。
func TestRequestUpgradeValidation(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 9, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}}
	tasks := newFakeTasks()
	svc := newTaskService(t, repo, tasks)

	long := ""
	for i := 0; i < 33; i++ {
		long += "v"
	}
	cases := []struct {
		name    string
		version string
	}{
		{"空串", ""},
		{"纯空白", "   "},
		{"超长", long},
		{"含换行", "1.1\n.0"},
		{"含制表符", "1.1\t.0"},
		{"与当前相同", "1.0.0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := svc.RequestUpgrade(context.Background(), 9, c.version, 42)
			if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("期望 422，实际 %v", err)
			}
		})
	}
	if len(tasks.created) != 0 {
		t.Fatalf("非法入参不得创建任务，实际 %d 次", len(tasks.created))
	}
}

// TestRequestUpgradePluginNotFound 插件不存在 → 404。
func TestRequestUpgradePluginNotFound(t *testing.T) {
	tasks := newFakeTasks()
	svc := newTaskService(t, nil, tasks)

	_, err := svc.RequestUpgrade(context.Background(), 999, "2.0.0", 42)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
	if len(tasks.created) != 0 {
		t.Fatal("不得创建任务")
	}
}

// ── 执行体（桩） ────────────────────────────────────────────────────────

// TestExecuteTaskFailsWithManifestReason 执行体必须认领后以明确原因失败。
//
// 这是本批次最重要的一条：**不得伪造成功**。若哪天有人「顺手」把桩改成
// Complete，本用例会红——因为断言的是 failed + 具体原因文本。
func TestExecuteTaskFailsWithManifestReason(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 3, Domain: DomainSMS, Slug: "a"}}
	tasks := newFakeTasks()
	svc := newTaskService(t, repo, tasks)

	task, err := svc.RequestScan(context.Background(), 3, 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks.claimed) != 1 || tasks.claimed[0] != task.ID {
		t.Fatalf("执行体必须先认领任务，实际 claimed=%v", tasks.claimed)
	}
	row := tasks.rows[task.ID]
	if row.Status != background.StatusFailed {
		t.Fatalf("执行体是桩，任务必须 failed，实际 %s", row.Status)
	}
	if row.Error != ErrManifestSourceUndefined.Error() {
		t.Fatalf("失败原因 = %q，期望清单真源未定义", row.Error)
	}
}

// TestExecuteTaskSkipsWhenNotPending 认领冲突必须跳过执行（不改写别人的任务）。
func TestExecuteTaskSkipsWhenNotPending(t *testing.T) {
	tasks := newFakeTasks()
	tasks.claimErr = background.ErrNotPending
	svc := newTaskService(t, nil, tasks)

	svc.executeTask(context.Background(), 5)

	if len(tasks.failed) != 0 {
		t.Fatalf("认领失败时不得调用 Fail（会改写他人任务），实际 %v", tasks.failed)
	}
}

// TestExecuteTaskClaimFailureDoesNotFailTask 认领遇到非冲突错误时同样不写终态。
//
// 「认领失败」与「执行失败」是两件事：前者说明任务可能已被别人持有，
// 此时写入 failed 会把一个正在执行的扫描判死。
func TestExecuteTaskClaimFailureDoesNotFailTask(t *testing.T) {
	tasks := newFakeTasks()
	tasks.claimErr = errors.New("db down")
	svc := newTaskService(t, nil, tasks)

	svc.executeTask(context.Background(), 5)

	if len(tasks.failed) != 0 {
		t.Fatalf("认领故障时不得写终态，实际 %v", tasks.failed)
	}
}

// TestExecuteTaskFailErrorDoesNotPanic 收尾写失败只记日志，不 panic。
func TestExecuteTaskFailErrorDoesNotPanic(t *testing.T) {
	tasks := newFakeTasks()
	tasks.failErr = errors.New("db down")
	svc := newTaskService(t, nil, tasks)

	// 先放一条 pending 行，让 Claim 成功。
	row := &background.Task{ID: 5, Kind: background.KindPluginScan, Status: background.StatusPending}
	tasks.rows[5] = row

	svc.executeTask(context.Background(), 5) // 不得 panic

	if row.Status != background.StatusRunning {
		t.Fatalf("Fail 写失败时任务停在 running（等卡死检测），实际 %s", row.Status)
	}
}

// TestExecuteTaskZeroIDIsNoop 任务 ID 为 0 时调度器不得执行。
func TestExecuteTaskZeroIDIsNoop(t *testing.T) {
	tasks := newFakeTasks()
	svc := newTaskService(t, nil, tasks)

	svc.scheduleTask(context.Background(), 0)

	if len(tasks.claimed) != 0 {
		t.Fatalf("ID=0 不得进入执行体，实际 %v", tasks.claimed)
	}
}

// TestScheduleTaskUsesDispatch 调度必须走注入的 dispatch（可测性契约）。
func TestScheduleTaskUsesDispatch(t *testing.T) {
	tasks := newFakeTasks()
	svc := newTaskService(t, nil, tasks)
	var ran int
	svc.dispatch = func(fn func()) { ran++; fn() }

	svc.scheduleTask(context.Background(), 1)

	if ran != 1 {
		t.Fatalf("dispatch 调用次数 = %d，期望 1", ran)
	}
}
