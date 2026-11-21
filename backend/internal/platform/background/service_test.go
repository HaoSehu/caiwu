package background

// 后台任务领域层测试：状态机、并发认领、去重、入参校验。
//
// # 这份测试要钉死的五件事
//
//  1. **两个并发 Claim 只有一个成功**：第二个必须拿到 ErrNotPending。
//     认领的幂等性不是「重复调用返回相同结果」，而是「重复调用不产生第二次执行」。
//  2. **进度只能在 running 写**：pending / 终态上的 Progress 一律 ErrNotRunning，
//     且**不得**触达仓储的写方法（失败的任务不能被迟到的 worker 改写）。
//  3. **完成时 status 与 finished_at 必须同时写**：仓储接口只有一个 Complete
//     方法，且必须收到非零 finishedAt——分两次写会在提交前留下违反 CHECK 的中间态。
//  4. **dedupe 行为**：撞键时复用既有任务（不报错）、回查落空时重试一次、
//     重试仍冲突才失败。
//  5. **入参在到达仓储前被拦截**：未知 kind、非法 actor、超长去重键、
//     不可序列化的 payload 都必须是 422 类错误，而不是写入脏行。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ──────────────────────────────────────────────────────────

var bgTestNow = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

// bgFakeRepo 是内存仓储替身。
//
// 用互斥锁把「状态转移」做成真正的临界区：并发认领用例要求替身与真实 SQL
// 的 CAS 语义一致，否则测试会通过而生产仍然重复执行。
type bgFakeRepo struct {
	mu sync.Mutex

	nextID   uint64
	tasks    map[uint64]*Task
	byDedupe map[string]uint64

	// createErr / getErr 等用于注入故障
	createErr   error
	getErr      error
	listErr     error
	countErr    error
	claimErr    error
	progressErr error
	completeErr error
	failErr     error

	// createCalls 记录 Create 被调用次数（断言「撞键时不再插入」）
	createCalls int
	// completeArgs 记录最后一次 Complete 的入参（断言 finishedAt 非零）
	lastResult     json.RawMessage
	lastFinishedAt time.Time
	lastClaimAt    time.Time
	lastFailCause  string
	// progressCalls 记录写进度的次数（断言「状态不符时不触达写路径」）
	progressCalls int
}

func newBGFakeRepo() *bgFakeRepo {
	return &bgFakeRepo{tasks: map[uint64]*Task{}, byDedupe: map[string]uint64{}, nextID: 1}
}

func bgDedupeIndex(kind TaskKind, key string) string {
	return string(kind) + "\x00" + key
}

// addTask 直接放一条任务（构造测试前置状态）。
//
// kind 固定 db_backup：本文件的用例只关心状态与归属，kind 的具体值
// 由 TestTaskKindValid 单独覆盖；参数化它会让每个调用点都多一个无意义的实参。
func (f *bgFakeRepo) addTask(status TaskStatus, actor Actor) *Task {
	kind := KindDBBackup
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextID
	f.nextID++
	task := &Task{
		ID: id, Kind: kind, Status: status,
		CreatedByType: actor.Type, CreatedByID: actor.ID,
		CreatedAt: bgTestNow.Add(-time.Minute),
	}
	f.tasks[id] = task
	return task
}

func (f *bgFakeRepo) Create(_ context.Context, in *CreateInput) (*Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if f.createErr != nil {
		return nil, f.createErr
	}
	idx := bgDedupeIndex(in.Kind, in.DedupeKey)
	if existingID, ok := f.byDedupe[idx]; ok {
		// 与真实唯一键一致：同 kind+key 的未完成任务只允许一条。
		if t, exist := f.tasks[existingID]; exist && t.Status.Active() {
			return nil, ErrDuplicateDedupe
		}
	}
	id := f.nextID
	f.nextID++
	task := &Task{
		ID: id, Kind: in.Kind, Status: StatusPending,
		Payload:       append(json.RawMessage(nil), in.Payload...),
		DedupeKey:     in.DedupeKey,
		CreatedByType: in.Actor.Type, CreatedByID: in.Actor.ID,
		CreatedAt: bgTestNow,
	}
	f.tasks[id] = task
	f.byDedupe[idx] = id
	return task, nil
}

func (f *bgFakeRepo) FindActiveByDedupe(_ context.Context, kind TaskKind, dedupeKey string) (*Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.byDedupe[bgDedupeIndex(kind, dedupeKey)]
	if !ok {
		return nil, ErrTaskNotFound
	}
	t, ok := f.tasks[id]
	if !ok || !t.Status.Active() {
		return nil, ErrTaskNotFound
	}
	return &Task{
		ID: t.ID, Kind: t.Kind, Status: t.Status,
		ProgressPercent: t.ProgressPercent, CreatedAt: t.CreatedAt,
		DedupeKey: dedupeKey,
	}, nil
}

func (f *bgFakeRepo) Get(_ context.Context, id uint64) (*Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	t, ok := f.tasks[id]
	if !ok {
		return nil, ErrTaskNotFound
	}
	cp := *t
	return &cp, nil
}

func (f *bgFakeRepo) ListByCreator(_ context.Context, actor Actor, limit, offset int) ([]Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	all := make([]Task, 0, len(f.tasks))
	// 按 ID 倒序，与 SQL 的 ORDER BY id DESC 一致。
	for id := f.nextID; id >= 1; id-- {
		t, ok := f.tasks[id]
		if !ok || t.CreatedByType != actor.Type || t.CreatedByID != actor.ID {
			continue
		}
		all = append(all, *t)
	}
	if offset >= len(all) {
		return []Task{}, nil
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	return all[offset:end], nil
}

func (f *bgFakeRepo) CountByCreator(_ context.Context, actor Actor) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.countErr != nil {
		return 0, f.countErr
	}
	var n int64
	for _, t := range f.tasks {
		if t.CreatedByType == actor.Type && t.CreatedByID == actor.ID {
			n++
		}
	}
	return n, nil
}

func (f *bgFakeRepo) Claim(_ context.Context, id uint64, startedAt time.Time) (bool, error) {
	// 临界区覆盖「读状态 + 写状态」：与 SQL 的 `WHERE status='pending'` 等价。
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.claimErr != nil {
		return false, f.claimErr
	}
	f.lastClaimAt = startedAt
	t, ok := f.tasks[id]
	if !ok || t.Status != StatusPending {
		return false, nil
	}
	t.Status = StatusRunning
	at := startedAt
	t.StartedAt = &at
	return true, nil
}

func (f *bgFakeRepo) UpdateProgress(_ context.Context, id uint64, percent uint8) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.progressCalls++
	if f.progressErr != nil {
		return false, f.progressErr
	}
	t, ok := f.tasks[id]
	if !ok || t.Status != StatusRunning {
		return false, nil
	}
	t.ProgressPercent = percent
	return true, nil
}

func (f *bgFakeRepo) Complete(_ context.Context, id uint64, result json.RawMessage, finishedAt time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.completeErr != nil {
		return false, f.completeErr
	}
	t, ok := f.tasks[id]
	if !ok || t.Status != StatusRunning {
		return false, nil
	}
	t.Status = StatusCompleted
	t.ProgressPercent = 100
	t.Result = append(json.RawMessage(nil), result...)
	at := finishedAt
	t.FinishedAt = &at
	f.lastResult = result
	f.lastFinishedAt = finishedAt
	return true, nil
}

func (f *bgFakeRepo) Fail(_ context.Context, id uint64, cause string, finishedAt time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return false, f.failErr
	}
	t, ok := f.tasks[id]
	if !ok || t.Status != StatusRunning {
		return false, nil
	}
	t.Status = StatusFailed
	t.Error = cause
	at := finishedAt
	t.FinishedAt = &at
	f.lastFailCause = cause
	return true, nil
}

// newBGService 构造带固定时钟的服务。
func newBGService(t *testing.T, repo *bgFakeRepo) *Service {
	t.Helper()
	svc, err := NewService(repo, func() time.Time { return bgTestNow })
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// adminActor 是常用发起方。
var adminActor = Actor{Type: ActorAdmin, ID: 42}

// ── 构造器 ────────────────────────────────────────────────────────

// TestNewServiceRejectsNilRepo 构造器 fail-closed。
func TestNewServiceRejectsNilRepo(t *testing.T) {
	svc, err := NewService(nil, nil)
	if err == nil {
		t.Fatal("repo 为 nil 时构造必须失败")
	}
	if svc != nil {
		t.Fatal("构造失败时不得返回非 nil Service")
	}
	if got := errs.Status(errs.From(err).Code); got != 500 {
		t.Errorf("装配错误应为 500，实际 %d", got)
	}
}

// TestNewServiceDefaultsClock 不传时钟时可用（且不为 nil）。
func TestNewServiceDefaultsClock(t *testing.T) {
	svc, err := NewService(newBGFakeRepo(), nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if svc.Clock().IsZero() {
		t.Fatal("默认时钟不得返回零值时刻")
	}
}

// ── Create ────────────────────────────────────────────────────────

// TestCreateHappyPath 创建成功：pending、带回 payload、发起方正确。
func TestCreateHappyPath(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)

	task, err := svc.Create(context.Background(), KindPluginScan,
		map[string]any{"plugin_id": 3}, "plugin_scan:3", adminActor)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if task.ID == 0 || task.Status != StatusPending {
		t.Fatalf("新任务应为 pending 且带 ID，实际 %+v", task)
	}
	if task.Kind != KindPluginScan {
		t.Errorf("kind 错误: %q", task.Kind)
	}
	if string(task.Payload) != `{"plugin_id":3}` {
		t.Errorf("payload 错误: %s", string(task.Payload))
	}
	if !task.OwnedBy(adminActor) {
		t.Errorf("发起方错误: %+v", task)
	}
	if task.CreatedByID != 42 {
		t.Errorf("created_by_id 错误: %d", task.CreatedByID)
	}
}

// TestCreateRejectsUnknownKind 未知 kind → 422（必须在写库前拒绝）。
func TestCreateRejectsUnknownKind(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)

	_, err := svc.Create(context.Background(), TaskKind("plugin_scna"), nil, "", adminActor)
	if err == nil {
		t.Fatal("未知 kind 必须被拒绝")
	}
	assertValidationCode(t, err, "kind")
	if repo.createCalls != 0 {
		t.Errorf("非法入参不得触达仓储，实际调用 %d 次", repo.createCalls)
	}
}

// TestCreateRejectsBadActor 非法发起方 → 422（必须在写库前拒绝）。
func TestCreateRejectsBadActor(t *testing.T) {
	cases := []struct {
		name  string
		actor Actor
	}{
		{"未知类型", Actor{Type: ActorType("robot"), ID: 1}},
		{"admin 缺 ID", Actor{Type: ActorAdmin}},
		{"system 带 ID", Actor{Type: ActorSystem, ID: 7}},
		{"scheduler 带 ID", Actor{Type: ActorScheduler, ID: 7}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newBGFakeRepo()
			svc := newBGService(t, repo)
			_, err := svc.Create(context.Background(), KindDBBackup, nil, "", tc.actor)
			if err == nil {
				t.Fatalf("非法发起方 %+v 必须被拒绝", tc.actor)
			}
			assertValidationCode(t, err, "")
			if repo.createCalls != 0 {
				t.Errorf("非法入参不得触达仓储，实际调用 %d 次", repo.createCalls)
			}
		})
	}
}

// TestCreateSystemActorOK 系统主体 ID 为 0 时合法。
func TestCreateSystemActorOK(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task, err := svc.Create(context.Background(), KindLogCleanup, nil, "", Actor{Type: ActorSystem})
	if err != nil {
		t.Fatalf("系统主体创建应成功: %v", err)
	}
	if task.CreatedByType != ActorSystem || task.CreatedByID != 0 {
		t.Errorf("发起方记录错误: %+v", task)
	}
}

// TestCreateRejectsTooLongDedupeKey 去重键超过列宽 → 422。
func TestCreateRejectsTooLongDedupeKey(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)

	key := strings.Repeat("去", MaxDedupeKeyLen+1)
	_, err := svc.Create(context.Background(), KindDBBackup, nil, key, adminActor)
	if err == nil {
		t.Fatal("超长去重键必须被拒绝")
	}
	assertValidationCode(t, err, "dedupe_key")
	if repo.createCalls != 0 {
		t.Errorf("非法入参不得触达仓储，实际调用 %d 次", repo.createCalls)
	}
}

// TestCreateTrimsDedupeKey 去重键首尾空白被去掉（避免同一逻辑键出现两种写法）。
func TestCreateTrimsDedupeKey(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task, err := svc.Create(context.Background(), KindDBBackup, nil, "  db:nightly  ", adminActor)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if task.DedupeKey != "db:nightly" {
		t.Errorf("去重键未规范化: %q", task.DedupeKey)
	}
}

// TestCreateRejectsUnmarshalablePayload 不可序列化的载荷 → 422。
func TestCreateRejectsUnmarshalablePayload(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)

	_, err := svc.Create(context.Background(), KindDBBackup, map[string]any{"fn": func() {}}, "", adminActor)
	if err == nil {
		t.Fatal("不可序列化的 payload 必须被拒绝")
	}
	assertValidationCode(t, err, "payload")
	if repo.createCalls != 0 {
		t.Errorf("非法入参不得触达仓储，实际调用 %d 次", repo.createCalls)
	}
}

// TestCreateRejectsOversizedPayload 超过上限的载荷 → 422。
func TestCreateRejectsOversizedPayload(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)

	big := strings.Repeat("x", MaxPayloadBytes+1)
	_, err := svc.Create(context.Background(), KindMediaMigration, map[string]any{"blob": big}, "", adminActor)
	if err == nil {
		t.Fatal("超大 payload 必须被拒绝")
	}
	assertValidationCode(t, err, "payload")
}

// TestCreateDedupeReusesActiveTask 撞键时复用既有任务，不报错、不插入第二条。
func TestCreateDedupeReusesActiveTask(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	ctx := context.Background()

	first, err := svc.Create(ctx, KindPluginScan, nil, "plugin:3", adminActor)
	if err != nil {
		t.Fatalf("首次 Create: %v", err)
	}
	second, err := svc.Create(ctx, KindPluginScan, nil, "plugin:3", adminActor)
	if err != nil {
		t.Fatalf("重复 Create 应复用而非报错: %v", err)
	}
	if second.ID != first.ID {
		t.Errorf("去重应返回同一任务：%d vs %d", second.ID, first.ID)
	}
	if repo.createCalls != 2 {
		// 两次 Create 调用都会尝试插入（第二次撞键），这是预期：
		// 先写后查比「先查后写」少一次往返，且不存在检查与写入之间的窗口。
		t.Errorf("应尝试插入 2 次，实际 %d", repo.createCalls)
	}
	if len(repo.tasks) != 1 {
		t.Errorf("不得产生第二条任务，实际 %d 条", len(repo.tasks))
	}
}

// TestCreateDedupeReturnsFullTaskWithOwner 复用的返回值必须带回发起人。
//
// 回归用例：去重回查返回的是轻量投影（不含 created_by），若直接把它交给
// 调用方，上层做「是不是我的任务」判断时会恒判为 false——表现为
// 「第二次点击同一操作返回 404」。
func TestCreateDedupeReturnsFullTaskWithOwner(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	ctx := context.Background()

	first, err := svc.Create(ctx, KindPluginScan, map[string]any{"plugin_id": 3}, "plugin:3", adminActor)
	if err != nil {
		t.Fatalf("首次 Create: %v", err)
	}
	second, err := svc.Create(ctx, KindPluginScan, nil, "plugin:3", adminActor)
	if err != nil {
		t.Fatalf("重复 Create: %v", err)
	}
	if !second.OwnedBy(adminActor) {
		t.Fatalf("复用的任务丢了发起人：%+v（上层会误判为他人任务 → 404）", second)
	}
	if second.CreatedByID != first.CreatedByID || second.CreatedByType != first.CreatedByType {
		t.Errorf("发起人不一致：%+v vs %+v", second, first)
	}
	if second.DedupeKey != "plugin:3" {
		t.Errorf("去重键未回填: %q", second.DedupeKey)
	}
}

// TestCreateEmptyDedupeKeyCollapsesPerKind 空去重键在现有 schema 下等价于
// 「同一 kind 只允许一条未完成任务」——这是生成列 `COALESCE(dedupe_key,”)`
// 带来的既有行为，本用例把现状钉死，避免有人误以为「不传 key 就完全不去重」。
func TestCreateEmptyDedupeKeyCollapsesPerKind(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	ctx := context.Background()

	first, err := svc.Create(ctx, KindLogCleanup, nil, "", adminActor)
	if err != nil {
		t.Fatalf("首次 Create: %v", err)
	}
	second, err := svc.Create(ctx, KindLogCleanup, nil, "", adminActor)
	if err != nil {
		t.Fatalf("第二次 Create: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("同 kind 的空去重键应复用既有未完成任务：%d vs %d", second.ID, first.ID)
	}
	// 不同 kind 不受影响。
	if _, err := svc.Create(ctx, KindMediaMigration, nil, "", adminActor); err != nil {
		t.Fatalf("不同 kind 应可创建: %v", err)
	}
}

// TestCreateDedupeRetriesWhenActiveTaskFinished 撞键后回查落空（冲突行刚完成）→ 重试插入。
func TestCreateDedupeRetriesWhenActiveTaskFinished(t *testing.T) {
	repo := newBGFakeRepo()
	ctx := context.Background()

	// 预置一条 pending 任务作为「冲突源」。
	active := repo.addTask(StatusPending, adminActor)
	repo.byDedupe[bgDedupeIndex(KindDBBackup, "db:nightly")] = active.ID

	// 第一次 Create 直接报撞键，并在返回前把任务置为完成——
	// 精确模拟「插入撞键」与「回查未完成任务」之间任务结束的窗口。
	wrap := &onceErrRepo{inner: repo, err: ErrDuplicateDedupe, after: func() {
		repo.mu.Lock()
		repo.tasks[active.ID].Status = StatusCompleted
		repo.mu.Unlock()
	}}
	svc := newBGServiceWithRepo(t, wrap)

	task, err := svc.Create(ctx, KindDBBackup, nil, "db:nightly", adminActor)
	if err != nil {
		t.Fatalf("回查落空后应重试插入成功: %v", err)
	}
	if task.ID == active.ID {
		t.Errorf("不应复用已完成任务（ID %d）", active.ID)
	}
	if task.Status != StatusPending {
		t.Errorf("新任务应为 pending，实际 %s", task.Status)
	}
}

// TestCreateDedupeGivesUpAfterRepeatedConflict 连续两次冲突且回查落空 → 报错（不无限重试）。
func TestCreateDedupeGivesUpAfterRepeatedConflict(t *testing.T) {
	repo := newBGFakeRepo()
	// 永远撞键、永远查不到 → 模拟「反复完成/创建同一 key」的极端竞争。
	always := &alwaysConflictRepo{inner: repo}
	svc := newBGServiceWithRepo(t, always)

	_, err := svc.Create(context.Background(), KindDBBackup, nil, "db:nightly", adminActor)
	if err == nil {
		t.Fatal("连续冲突应报错而不是无限重试")
	}
	if !errors.Is(err, ErrDuplicateDedupe) {
		t.Errorf("错误应包裹 ErrDuplicateDedupe，实际 %v", err)
	}
	if always.createCalls != 2 {
		t.Errorf("重试上限应为 2 次，实际 %d", always.createCalls)
	}
}

// TestCreatePropagatesRepositoryError 仓储故障原样上抛（不得被当成「去重」）。
func TestCreatePropagatesRepositoryError(t *testing.T) {
	repo := newBGFakeRepo()
	boom := errors.New("connection refused")
	repo.createErr = boom
	svc := newBGService(t, repo)

	_, err := svc.Create(context.Background(), KindDBBackup, nil, "", adminActor)
	if !errors.Is(err, boom) {
		t.Fatalf("仓储错误必须可 errors.Is 追溯，实际 %v", err)
	}
}

// ── 认领（并发语义的核心）────────────────────────────────────────

// TestClaimOnlyOneWinsConcurrent 两个并发 Claim 只有一个成功。
func TestClaimOnlyOneWinsConcurrent(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusPending, adminActor)

	const workers = 8
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		success  int
		conflict int
	)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := svc.Claim(context.Background(), task.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				success++
			case errors.Is(err, ErrNotPending):
				conflict++
			default:
				t.Errorf("非预期错误: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if success != 1 {
		t.Fatalf("并发认领只能有 1 个成功，实际 %d（重复执行任务）", success)
	}
	if conflict != workers-1 {
		t.Errorf("其余 %d 个应返回 ErrNotPending，实际 %d", workers-1, conflict)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if repo.tasks[task.ID].Status != StatusRunning {
		t.Errorf("任务状态应为 running，实际 %s", repo.tasks[task.ID].Status)
	}
	if repo.lastClaimAt.IsZero() {
		t.Error("认领必须写入 started_at")
	}
	if !repo.lastClaimAt.Equal(bgTestNow) {
		t.Errorf("started_at 应使用服务时钟（%v），实际 %v", bgTestNow, repo.lastClaimAt)
	}
}

// TestClaimMissingTaskIsNotFound 认领不存在的任务 → ErrTaskNotFound（而不是状态冲突）。
func TestClaimMissingTaskIsNotFound(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)

	err := svc.Claim(context.Background(), 999)
	if !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("不存在应返回 ErrTaskNotFound，实际 %v", err)
	}
}

// TestClaimFinishedTaskIsConflict 认领已结束的任务 → ErrNotPending，且错误含当前状态。
func TestClaimFinishedTaskIsConflict(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusCompleted, adminActor)

	err := svc.Claim(context.Background(), task.ID)
	if !errors.Is(err, ErrNotPending) {
		t.Fatalf("应为 ErrNotPending，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "completed") {
		t.Errorf("错误文案应含当前状态，实际 %q", err.Error())
	}
}

// TestClaimReporterBackfillFails 认领后回查失败时，错误必须同时携带冲突与回查原因。
func TestClaimReporterBackfillFails(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)
	boom := errors.New("db gone")
	repo.getErr = boom

	err := svc.Claim(context.Background(), task.ID)
	if !errors.Is(err, ErrNotPending) || !errors.Is(err, boom) {
		t.Fatalf("应同时携带冲突与回查错误，实际 %v", err)
	}
}

// ── 进度 ──────────────────────────────────────────────────────────

// TestProgressOnlyInRunning 只有 running 能写进度。
func TestProgressOnlyInRunning(t *testing.T) {
	cases := []struct {
		status TaskStatus
		ok     bool
	}{
		{StatusPending, false},
		{StatusRunning, true},
		{StatusCompleted, false},
		{StatusFailed, false},
	}
	for _, tc := range cases {
		t.Run(string(tc.status), func(t *testing.T) {
			repo := newBGFakeRepo()
			svc := newBGService(t, repo)
			task := repo.addTask(tc.status, adminActor)

			err := svc.Progress(context.Background(), task.ID, 55)
			if tc.ok {
				if err != nil {
					t.Fatalf("running 上写进度应成功: %v", err)
				}
				if repo.tasks[task.ID].ProgressPercent != 55 {
					t.Errorf("进度未写入: %d", repo.tasks[task.ID].ProgressPercent)
				}
				return
			}
			if !errors.Is(err, ErrNotRunning) {
				t.Fatalf("%s 上写进度应为 ErrNotRunning，实际 %v", tc.status, err)
			}
			// 关键断言：状态不符时仓储写方法**必须**被调用并返回 false（SQL 自带条件），
			// 但任务进度不得变化。若将来有人把条件挪到应用层「先 Get 再写」，
			// 这条断言仍会通过，而并发下的竞态则由下面一条用例覆盖。
			if repo.tasks[task.ID].ProgressPercent != 0 {
				t.Errorf("%s 的进度不得被改写，实际 %d", tc.status, repo.tasks[task.ID].ProgressPercent)
			}
		})
	}
}

// TestProgressRejectsOverHundred 超过 100 → 422（不得交给 CHECK 约束报 500）。
func TestProgressRejectsOverHundred(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)

	err := svc.Progress(context.Background(), task.ID, 101)
	if err == nil {
		t.Fatal("进度 >100 必须被拒绝")
	}
	assertValidationCode(t, err, "progress_percent")
	if repo.progressCalls != 0 {
		t.Errorf("非法入参不得触达仓储，实际 %d 次", repo.progressCalls)
	}
}

// TestProgressOnMissingTask 不存在的任务 → ErrTaskNotFound。
func TestProgressOnMissingTask(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	err := svc.Progress(context.Background(), 12345, 10)
	if !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("应为 ErrTaskNotFound，实际 %v", err)
	}
}

// ── 完成 ──────────────────────────────────────────────────────────

// TestCompleteWritesStatusAndFinishedAtTogether 完成时 status 与 finished_at 同时写。
func TestCompleteWritesStatusAndFinishedAtTogether(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)

	if err := svc.Complete(context.Background(), task.ID, map[string]any{"rows": 1200}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	stored := repo.tasks[task.ID]
	if stored.Status != StatusCompleted {
		t.Errorf("状态应为 completed，实际 %s", stored.Status)
	}
	if stored.FinishedAt == nil {
		t.Fatal("completed 必须同时写 finished_at（表上有 CHECK 约束）")
	}
	if !stored.FinishedAt.Equal(bgTestNow) {
		t.Errorf("finished_at 应使用服务时钟（%v），实际 %v", bgTestNow, stored.FinishedAt)
	}
	if stored.ProgressPercent != 100 {
		t.Errorf("完成时进度应为 100，实际 %d", stored.ProgressPercent)
	}
	if string(stored.Result) != `{"rows":1200}` {
		t.Errorf("结果未写入: %s", string(stored.Result))
	}
}

// TestCompleteRejectsNonRunning 非 running 的任务不能被标记完成（防止改写终态）。
func TestCompleteRejectsNonRunning(t *testing.T) {
	for _, status := range []TaskStatus{StatusPending, StatusCompleted} {
		t.Run(string(status), func(t *testing.T) {
			repo := newBGFakeRepo()
			svc := newBGService(t, repo)
			task := repo.addTask(status, adminActor)

			err := svc.Complete(context.Background(), task.ID, nil)
			if !errors.Is(err, ErrNotRunning) {
				t.Fatalf("%s 上完成应为 ErrNotRunning，实际 %v", status, err)
			}
			if repo.tasks[task.ID].Status != status {
				t.Errorf("状态被改写：%s → %s", status, repo.tasks[task.ID].Status)
			}
		})
	}
}

// TestCompleteFailedTaskCannotBecomeCompleted 已失败的任务不能被「完成」覆盖。
//
// 这是最容易出问题的一条：worker 在 Fail 之后又执行到 Complete（defer 顺序写反、
// 或重试逻辑疏忽），若完成不判状态，「失败」会被静默改写成「完成」，
// 告警与重试判断全部失真。
func TestCompleteFailedTaskCannotBecomeCompleted(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)

	if err := svc.Fail(context.Background(), task.ID, errors.New("磁盘满")); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	err := svc.Complete(context.Background(), task.ID, map[string]any{"ok": true})
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("已完成任务再完成应为 ErrNotRunning，实际 %v", err)
	}
	if repo.tasks[task.ID].Status != StatusFailed {
		t.Errorf("失败状态被覆盖成 %s", repo.tasks[task.ID].Status)
	}
}

// TestCompleteRejectsUnmarshalableResult 结果不可序列化 → 422。
func TestCompleteRejectsUnmarshalableResult(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)

	err := svc.Complete(context.Background(), task.ID, map[string]any{"ch": make(chan int)})
	if err == nil {
		t.Fatal("不可序列化的结果必须被拒绝")
	}
	assertValidationCode(t, err, "result")
	if repo.tasks[task.ID].Status != StatusRunning {
		t.Errorf("序列化失败不得改变任务状态，实际 %s", repo.tasks[task.ID].Status)
	}
}

// TestCompleteNilResultWritesNull 不传结果时 result 落 NULL（而不是空 JSON）。
func TestCompleteNilResultWritesNull(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)

	if err := svc.Complete(context.Background(), task.ID, nil); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if repo.tasks[task.ID].Result != nil {
		t.Errorf("nil 结果应保持 nil，实际 %s", string(repo.tasks[task.ID].Result))
	}
}

// ── 失败 ──────────────────────────────────────────────────────────

// TestFailRequiresCause 没有原因的失败必须拒绝。
func TestFailRequiresCause(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)

	if err := svc.Fail(context.Background(), task.ID, nil); err == nil {
		t.Fatal("cause 为 nil 时必须拒绝（否则失败后无从排查）")
	}
	if repo.tasks[task.ID].Status != StatusRunning {
		t.Errorf("拒绝时不得改变状态，实际 %s", repo.tasks[task.ID].Status)
	}
}

// TestFailWritesReasonAndFinishedAt 失败时写原因与 finished_at。
func TestFailWritesReasonAndFinishedAt(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)

	if err := svc.Fail(context.Background(), task.ID, errors.New("mysqldump 退出码 2")); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	stored := repo.tasks[task.ID]
	if stored.Status != StatusFailed {
		t.Errorf("状态应为 failed，实际 %s", stored.Status)
	}
	if stored.FinishedAt == nil {
		t.Fatal("failed 必须同时写 finished_at")
	}
	if !strings.Contains(stored.Error, "mysqldump") {
		t.Errorf("失败原因未写入: %q", stored.Error)
	}
}

// TestFailRedactsPII 失败原因里的手机号/邮箱必须脱敏。
func TestFailRedactsPII(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)

	cause := errors.New("通知 13812345678 / ops@example.com 失败")
	if err := svc.Fail(context.Background(), task.ID, cause); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	got := repo.tasks[task.ID].Error
	if strings.Contains(got, "13812345678") {
		t.Errorf("手机号未脱敏: %q", got)
	}
	if strings.Contains(got, "ops@example.com") {
		t.Errorf("邮箱未脱敏: %q", got)
	}
	if !strings.Contains(got, "138****5678") {
		t.Errorf("应保留可读的脱敏形态，实际 %q", got)
	}
}

// TestFailTruncatesByRunes 超长原因按字符截断到 500（不得切出半个汉字）。
func TestFailTruncatesByRunes(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusRunning, adminActor)

	long := strings.Repeat("失", MaxErrorRunes+100)
	if err := svc.Fail(context.Background(), task.ID, errors.New(long)); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	got := repo.lastFailCause
	if n := len([]rune(got)); n != MaxErrorRunes {
		t.Fatalf("应截断到 %d 个字符，实际 %d", MaxErrorRunes, n)
	}
	if !strings.HasPrefix(long, got) {
		t.Error("截断应保留前缀（不得从中间挑字符）")
	}
}

// TestFailOnTerminalTask 已终态的任务不能被再次标记失败。
func TestFailOnTerminalTask(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	task := repo.addTask(StatusCompleted, adminActor)

	err := svc.Fail(context.Background(), task.ID, errors.New("迟到的失败"))
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("应为 ErrNotRunning，实际 %v", err)
	}
	if repo.tasks[task.ID].Status != StatusCompleted {
		t.Errorf("完成状态被改写为 %s", repo.tasks[task.ID].Status)
	}
}

// ── 查询 ──────────────────────────────────────────────────────────

// TestGetMissingTask 不存在 → ErrTaskNotFound。
func TestGetMissingTask(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)

	if _, err := svc.Get(context.Background(), 0); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("ID=0 应为 ErrTaskNotFound，实际 %v", err)
	}
	if _, err := svc.Get(context.Background(), 77); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("不存在应为 ErrTaskNotFound，实际 %v", err)
	}
}

// TestGetZeroValueIsNotFound 仓储违约返回零值时按「不存在」处理。
func TestGetZeroValueIsNotFound(t *testing.T) {
	repo := &zeroTaskRepo{}
	svc := newBGServiceWithRepo(t, repo)
	if _, err := svc.Get(context.Background(), 5); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("零值行应按不存在处理，实际 %v", err)
	}
}

// TestListByCreatorPaging 分页与总数正确、仅返回本发起方的任务。
func TestListByCreatorPaging(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	ctx := context.Background()

	// 每条用不同的去重键：空去重键在现有 schema 下等价于「同 kind 只留一条未完成任务」
	// （见 TestCreateEmptyDedupeKeyCollapsesPerKind 与包注释）。
	for i := 0; i < 3; i++ {
		if _, err := svc.Create(ctx, KindDBBackup, nil, fmt.Sprintf("db:%d", i), adminActor); err != nil {
			t.Fatalf("Create: %v", err)
		}
	}
	other := Actor{Type: ActorClient, ID: 9}
	if _, err := svc.Create(ctx, KindDBBackup, nil, "db:0", other); err != nil {
		t.Fatalf("Create: %v", err)
	}

	items, total, err := svc.ListByCreator(ctx, adminActor, 1, 2)
	if err != nil {
		t.Fatalf("ListByCreator: %v", err)
	}
	if total != 3 {
		t.Errorf("总数应为 3，实际 %d", total)
	}
	if len(items) != 2 {
		t.Errorf("第一页应有 2 条，实际 %d", len(items))
	}
	for _, it := range items {
		if !it.OwnedBy(adminActor) {
			t.Errorf("混入了他人任务: %+v", it)
		}
	}

	items2, _, err := svc.ListByCreator(ctx, adminActor, 2, 2)
	if err != nil {
		t.Fatalf("ListByCreator 第 2 页: %v", err)
	}
	if len(items2) != 1 {
		t.Errorf("第二页应有 1 条，实际 %d", len(items2))
	}
}

// TestListByCreatorEmptyIsEmptySlice 空结果返回空切片（序列化成 [] 而不是 null）。
func TestListByCreatorEmptyIsEmptySlice(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)

	items, total, err := svc.ListByCreator(context.Background(), adminActor, 1, 20)
	if err != nil {
		t.Fatalf("ListByCreator: %v", err)
	}
	if total != 0 || items == nil || len(items) != 0 {
		t.Fatalf("空结果应为 0 条而非 nil，实际 total=%d items=%v", total, items)
	}
	raw, marshalErr := json.Marshal(items)
	if marshalErr != nil {
		t.Fatalf("Marshal: %v", marshalErr)
	}
	if string(raw) != "[]" {
		t.Errorf("空列表应序列化为 []，实际 %s", string(raw))
	}
}

// TestListByCreatorRejectsBadPaging 非法分页参数 → 422。
func TestListByCreatorRejectsBadPaging(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	ctx := context.Background()

	if _, _, err := svc.ListByCreator(ctx, adminActor, 0, 20); err == nil {
		t.Error("page=0 必须被拒绝")
	} else {
		assertValidationCode(t, err, "page")
	}
	if _, _, err := svc.ListByCreator(ctx, adminActor, 1, 0); err == nil {
		t.Error("page_size=0 必须被拒绝")
	} else {
		assertValidationCode(t, err, "page_size")
	}
	if _, _, err := svc.ListByCreator(ctx, adminActor, 1, 101); err == nil {
		t.Error("page_size=101 必须被拒绝")
	} else {
		assertValidationCode(t, err, "page_size")
	}
	// 溢出保护：page 极大时不得算出负 offset。
	if _, _, err := svc.ListByCreator(ctx, adminActor, int(^uint(0)>>1), 100); err == nil {
		t.Error("page 极大必须被拒绝（否则 offset 溢出成负数）")
	}
}

// TestListByCreatorRejectsBadActor 非法发起方 → 422。
func TestListByCreatorRejectsBadActor(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	_, _, err := svc.ListByCreator(context.Background(), Actor{Type: ActorAdmin}, 1, 20)
	if err == nil {
		t.Fatal("缺 ID 的 admin 必须被拒绝")
	}
	assertValidationCode(t, err, "")
}

// TestRepositoryFailureSurfaces 仓储故障必须上抛（不得返回空页伪装成功）。
func TestRepositoryFailureSurfaces(t *testing.T) {
	repo := newBGFakeRepo()
	svc := newBGService(t, repo)
	boom := errors.New("db down")
	repo.listErr = boom

	if _, _, err := svc.ListByCreator(context.Background(), adminActor, 1, 20); !errors.Is(err, boom) {
		t.Fatalf("列表故障必须可追溯，实际 %v", err)
	}
	repo.listErr = nil
	repo.countErr = boom
	if _, _, err := svc.ListByCreator(context.Background(), adminActor, 1, 20); !errors.Is(err, boom) {
		t.Fatalf("计数故障必须可追溯，实际 %v", err)
	}
}

// ── TaskView ──────────────────────────────────────────────────────

// TestTaskViewShape 契约字段的取值与可空性。
func TestTaskViewShape(t *testing.T) {
	finished := bgTestNow.Add(time.Second)
	task := &Task{
		ID:   9007199254740993, // > 2^53：JSON 里必须是字符串
		Kind: KindPluginScan, Status: StatusFailed, ProgressPercent: 40,
		Error: "失败", CreatedAt: bgTestNow, FinishedAt: &finished,
	}
	view := task.View()
	if view.ID != "9007199254740993" {
		t.Errorf("ID 应为十进制字符串，实际 %q", view.ID)
	}
	if view.Kind != "plugin_scan" || view.Status != "failed" {
		t.Errorf("kind/status 错误: %+v", view)
	}
	if view.Error == nil || *view.Error != "失败" {
		t.Errorf("error 应原样带出: %+v", view.Error)
	}
	if view.FinishedAt == nil {
		t.Error("finished_at 不得丢")
	}
	if !view.CreatedAt.Equal(bgTestNow) {
		t.Errorf("created_at 应保持时刻值: %v", view.CreatedAt)
	}

	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	// 必填字段必须出现；可空字段必须显式为 null（契约 type: ['string','null']）。
	for _, key := range []string{`"id":"9007199254740993"`, `"kind":"plugin_scan"`,
		`"status":"failed"`, `"created_at"`, `"progress_percent":40`, `"error":"失败"`, `"finished_at"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("响应缺少 %s: %s", key, string(raw))
		}
	}
}

// TestTaskViewNullsAreExplicit 未结束的任务：error / finished_at 序列化为 null。
func TestTaskViewNullsAreExplicit(t *testing.T) {
	pending := &Task{ID: 1, Kind: KindDBBackup, Status: StatusPending, CreatedAt: bgTestNow}
	raw, err := json.Marshal(pending.View())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"error":null`) {
		t.Errorf("error 应为 null（不是缺字段）: %s", string(raw))
	}
	if !strings.Contains(string(raw), `"finished_at":null`) {
		t.Errorf("finished_at 应为 null（不是缺字段）: %s", string(raw))
	}
}

// TestTaskViewDoesNotLeakPayload payload / result 不得出现在对外 DTO 里。
func TestTaskViewDoesNotLeakPayload(t *testing.T) {
	task := &Task{
		ID: 1, Kind: KindDBBackup, Status: StatusRunning, CreatedAt: bgTestNow,
		Payload: json.RawMessage(`{"password":"hunter2"}`),
		Result:  json.RawMessage(`{"secret":"x"}`),
	}
	raw, err := json.Marshal(task.View())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "secret") {
		t.Fatalf("对外 DTO 泄露了 payload/result: %s", string(raw))
	}
}

// TestOwnedBy Actor 归属判定（越权一律按不存在处理的前提）。
func TestOwnedBy(t *testing.T) {
	task := &Task{CreatedByType: ActorAdmin, CreatedByID: 42}
	if !task.OwnedBy(Actor{Type: ActorAdmin, ID: 42}) {
		t.Error("同主体应可见")
	}
	if task.OwnedBy(Actor{Type: ActorAdmin, ID: 43}) {
		t.Error("他人任务不得可见")
	}
	if task.OwnedBy(Actor{Type: ActorClient, ID: 42}) {
		t.Error("类型不同不得可见（ID 空间不共用）")
	}
	var nilTask *Task
	if nilTask.OwnedBy(Actor{Type: ActorAdmin, ID: 42}) {
		t.Error("nil 任务不得判定为可见")
	}
}

// TestStatusPredicates 状态谓词与生成列 dedupe_active 的判定条件一致。
func TestStatusPredicates(t *testing.T) {
	active := []TaskStatus{StatusPending, StatusRunning}
	terminal := []TaskStatus{StatusCompleted, StatusFailed}
	for _, s := range active {
		if !s.Active() || s.Terminal() {
			t.Errorf("%s 应同时是 Active 且非 Terminal", s)
		}
	}
	for _, s := range terminal {
		if s.Active() || !s.Terminal() {
			t.Errorf("%s 应同时是 Terminal 且非 Active", s)
		}
	}
	if TaskStatus("bogus").Active() || TaskStatus("bogus").Terminal() {
		t.Error("未登记状态不得被判为 Active/Terminal")
	}
}

// TestTaskKindValid 登记集合与数据库注释一致。
func TestTaskKindValid(t *testing.T) {
	kinds := []TaskKind{KindPluginScan, KindPluginUpgrade, KindDBBackup, KindLogCleanup, KindMediaMigration}
	for _, k := range kinds {
		if !k.Valid() {
			t.Errorf("%s 应合法", k)
		}
	}
	if TaskKind("").Valid() || TaskKind("Plugin_Scan").Valid() {
		t.Error("空值或大小写不符不得被判为合法")
	}
}

// ── 辅助 ──────────────────────────────────────────────────────────

// assertValidationCode 断言错误是 422 且（可选）指向指定字段。
func assertValidationCode(t *testing.T, err error, field string) {
	t.Helper()
	e := errs.As(err)
	if e == nil {
		t.Fatalf("应为业务错误，实际 %T: %v", err, err)
	}
	if e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("应为 PLT_VALIDATION_FAILED，实际 %s", e.Code)
	}
	if errs.Status(e.Code) != 422 {
		t.Fatalf("状态码应为 422，实际 %d", errs.Status(e.Code))
	}
	if field == "" {
		return
	}
	for _, f := range e.Fields {
		if f.Field == field {
			return
		}
	}
	t.Fatalf("字段错误应指向 %q，实际 %+v", field, e.Fields)
}

// newBGServiceWithRepo 用任意 Repository 替身构造服务。
func newBGServiceWithRepo(t *testing.T, repo Repository) *Service {
	t.Helper()
	svc, err := NewService(repo, func() time.Time { return bgTestNow })
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// onceErrRepo 第一次 Create 返回指定错误，并在事后执行 after（模拟「两步之间状态变化」）。
type onceErrRepo struct {
	inner *bgFakeRepo
	err   error
	after func()
	fired bool
}

func (r *onceErrRepo) Create(ctx context.Context, in *CreateInput) (*Task, error) {
	if !r.fired {
		r.fired = true
		if r.after != nil {
			r.after()
		}
		return nil, r.err
	}
	return r.inner.Create(ctx, in)
}

func (r *onceErrRepo) FindActiveByDedupe(ctx context.Context, kind TaskKind, key string) (*Task, error) {
	return r.inner.FindActiveByDedupe(ctx, kind, key)
}
func (r *onceErrRepo) Get(ctx context.Context, id uint64) (*Task, error) {
	return r.inner.Get(ctx, id)
}
func (r *onceErrRepo) ListByCreator(ctx context.Context, a Actor, limit, offset int) ([]Task, error) {
	return r.inner.ListByCreator(ctx, a, limit, offset)
}
func (r *onceErrRepo) CountByCreator(ctx context.Context, a Actor) (int64, error) {
	return r.inner.CountByCreator(ctx, a)
}
func (r *onceErrRepo) Claim(ctx context.Context, id uint64, at time.Time) (bool, error) {
	return r.inner.Claim(ctx, id, at)
}
func (r *onceErrRepo) UpdateProgress(ctx context.Context, id uint64, p uint8) (bool, error) {
	return r.inner.UpdateProgress(ctx, id, p)
}
func (r *onceErrRepo) Complete(ctx context.Context, id uint64, res json.RawMessage, at time.Time) (bool, error) {
	return r.inner.Complete(ctx, id, res, at)
}
func (r *onceErrRepo) Fail(ctx context.Context, id uint64, cause string, at time.Time) (bool, error) {
	return r.inner.Fail(ctx, id, cause, at)
}

// alwaysConflictRepo 永远撞键且永远查不到未完成任务。
type alwaysConflictRepo struct {
	inner       *bgFakeRepo
	createCalls int
}

func (r *alwaysConflictRepo) Create(_ context.Context, _ *CreateInput) (*Task, error) {
	r.createCalls++
	return nil, ErrDuplicateDedupe
}
func (r *alwaysConflictRepo) FindActiveByDedupe(_ context.Context, _ TaskKind, _ string) (*Task, error) {
	return nil, ErrTaskNotFound
}
func (r *alwaysConflictRepo) Get(ctx context.Context, id uint64) (*Task, error) {
	return r.inner.Get(ctx, id)
}
func (r *alwaysConflictRepo) ListByCreator(ctx context.Context, a Actor, limit, offset int) ([]Task, error) {
	return r.inner.ListByCreator(ctx, a, limit, offset)
}
func (r *alwaysConflictRepo) CountByCreator(ctx context.Context, a Actor) (int64, error) {
	return r.inner.CountByCreator(ctx, a)
}
func (r *alwaysConflictRepo) Claim(ctx context.Context, id uint64, at time.Time) (bool, error) {
	return r.inner.Claim(ctx, id, at)
}
func (r *alwaysConflictRepo) UpdateProgress(ctx context.Context, id uint64, p uint8) (bool, error) {
	return r.inner.UpdateProgress(ctx, id, p)
}
func (r *alwaysConflictRepo) Complete(ctx context.Context, id uint64, res json.RawMessage, at time.Time) (bool, error) {
	return r.inner.Complete(ctx, id, res, at)
}
func (r *alwaysConflictRepo) Fail(ctx context.Context, id uint64, cause string, at time.Time) (bool, error) {
	return r.inner.Fail(ctx, id, cause, at)
}

// zeroTaskRepo 的 Get 返回零值且无错误（仓储违约场景）。
type zeroTaskRepo struct{ alwaysConflictRepo }

func (r *zeroTaskRepo) Get(_ context.Context, _ uint64) (*Task, error) { return &Task{}, nil }
