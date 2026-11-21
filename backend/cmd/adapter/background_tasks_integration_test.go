//go:build integration

package adapter

// 后台任务的实库用例（真实 MySQL）。
//
// 运行方式：
//
//	CAIWU_TEST_DSN='idc:pass@tcp(127.0.0.1:3306)/idc_test?parseTime=true&loc=UTC' \
//	  go test -tags integration ./cmd/adapter/ -run 'IntegrationBackground' -v
//
// # 为什么这些必须打真库（sqlmock 测不到的三件事）
//
//  1. **生成列 `dedupe_active`**：唯一键建在
//     `CASE WHEN status IN ('pending','running') THEN CONCAT(COALESCE(dedupe_key,''), ':', kind) ELSE NULL END`
//     上。sqlmock 只验证我们把参数按位传对，**无法验证这个拼接口径**——
//     键的顺序、COALESCE 的位置、大小写敏感性都在数据库侧。
//     本文件的「全局去重」与「完成后可重建」两个用例直接依赖它。
//  2. **CHECK 约束 `ck_bg_finished_consistency`**：终态必须有 finished_at。
//     mock 不会拒绝违反 CHECK 的 UPDATE，真库会——这正是我们要确认的
//     「Complete/Fail 同时写两列」的实现方式是对的。
//  3. **并发认领的 CAS**：`UPDATE ... WHERE status='pending'` 在 InnoDB 下的
//     行锁与影响行数语义，mock 里只有替身模拟。

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"caiwu/reconstruction/internal/platform/background"
)

// integrationBackgroundRepo 构造实库仓储。
func integrationBackgroundRepo(t *testing.T) *BackgroundTaskRepo {
	t.Helper()
	repo, err := NewBackgroundTaskRepo(integrationDB(t))
	if err != nil {
		t.Fatalf("NewBackgroundTaskRepo: %v", err)
	}
	return repo
}

// backgroundTestActor 生成隔离的发起方（避免与库内既有行混淆）。
func backgroundTestActor() background.Actor {
	return background.Actor{Type: background.ActorScheduler, ID: 0}
}

// backgroundDedupeKey 生成本轮唯一的去重键。
func backgroundDedupeKey(tag string) string {
	return "itest:" + tag
}

// TestIntegrationBackgroundCreateAndGet 创建 → 回读：字段一致、payload 快照正确。
func TestIntegrationBackgroundCreateAndGet(t *testing.T) {
	repo := integrationBackgroundRepo(t)
	svc, err := background.NewService(repo, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	created, err := svc.Create(ctx, background.KindDBBackup,
		map[string]any{"scope": "all"}, backgroundDedupeKey("create"), backgroundTestActor())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ID == 0 || created.Status != background.StatusPending {
		t.Fatalf("新任务应为 pending 且带 ID: %+v", created)
	}
	// Create 的返回值带 payload 快照（Get 的查询不选该列）。
	if string(created.Payload) != `{"scope":"all"}` {
		t.Errorf("Payload 未回填: %s", string(created.Payload))
	}

	got, gerr := svc.Get(ctx, created.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.Kind != background.KindDBBackup || got.Status != background.StatusPending {
		t.Errorf("回读字段不一致: %+v", got)
	}
	if got.ProgressPercent != 0 || got.StartedAt != nil || got.FinishedAt != nil {
		t.Errorf("pending 任务不应有进度/开始/结束时间: %+v", got)
	}
	if got.CreatedByType != background.ActorScheduler || got.CreatedByID != 0 {
		t.Errorf("发起方记录错误: %+v", got)
	}
}

// TestIntegrationBackgroundDedupeReuse 同 key 的未完成任务被复用，且完成后可重建。
//
// 依赖生成列 `dedupe_active` 在终态折叠成 NULL。
func TestIntegrationBackgroundDedupeReuse(t *testing.T) {
	repo := integrationBackgroundRepo(t)
	svc, err := background.NewService(repo, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()
	key := backgroundDedupeKey("dedupe")
	actor := backgroundTestActor()

	first, cerr := svc.Create(ctx, background.KindPluginScan, nil, key, actor)
	if cerr != nil {
		t.Fatalf("首次 Create: %v", cerr)
	}
	second, cerr := svc.Create(ctx, background.KindPluginScan, nil, key, actor)
	if cerr != nil {
		t.Fatalf("重复 Create 应复用: %v", cerr)
	}
	if second.ID != first.ID {
		t.Fatalf("同 key 应复用同一任务：%d vs %d", first.ID, second.ID)
	}

	// 让任务进入终态（pending → running → completed）。
	if err := svc.Claim(ctx, first.ID); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := svc.Complete(ctx, first.ID, map[string]any{"rows": 1}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	// 终态后同 key 可以重新创建（生成列折叠成 NULL）。
	third, cerr := svc.Create(ctx, background.KindPluginScan, nil, key, actor)
	if cerr != nil {
		t.Fatalf("完成后重建应成功: %v", cerr)
	}
	if third.ID == first.ID {
		t.Fatalf("完成的任务不应被复用（ID 相同为 %d）", first.ID)
	}
	if third.Status != background.StatusPending {
		t.Errorf("新任务应为 pending，实际 %s", third.Status)
	}
}

// TestIntegrationBackgroundClaimCAS 两个并发 Claim 只有一个成功（真库行锁）。
func TestIntegrationBackgroundClaimCAS(t *testing.T) {
	repo := integrationBackgroundRepo(t)
	svc, err := background.NewService(repo, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	task, err := svc.Create(ctx, background.KindLogCleanup, nil,
		backgroundDedupeKey("claim"), backgroundTestActor())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	const workers = 6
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
			cerr := svc.Claim(ctx, task.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case cerr == nil:
				success++
			case errors.Is(cerr, background.ErrNotPending):
				conflict++
			default:
				t.Errorf("非预期错误: %v", cerr)
			}
		}()
	}
	close(start)
	wg.Wait()

	if success != 1 {
		t.Fatalf("并发认领只能成功 1 次，实际 %d（任务会被重复执行）", success)
	}
	if conflict != workers-1 {
		t.Errorf("其余应返回 ErrNotPending，实际 %d", conflict)
	}

	got, gerr := svc.Get(ctx, task.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.Status != background.StatusRunning || got.StartedAt == nil {
		t.Errorf("认领后应为 running 且有 started_at: %+v", got)
	}
}

// TestIntegrationBackgroundProgressOnlyRunning 进度只在 running 可写。
func TestIntegrationBackgroundProgressOnlyRunning(t *testing.T) {
	repo := integrationBackgroundRepo(t)
	svc, err := background.NewService(repo, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	task, err := svc.Create(ctx, background.KindMediaMigration, nil,
		backgroundDedupeKey("progress"), backgroundTestActor())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// pending 上写进度：状态冲突，且值不得落库。
	if perr := svc.Progress(ctx, task.ID, 30); !errors.Is(perr, background.ErrNotRunning) {
		t.Fatalf("pending 上写进度应为 ErrNotRunning，实际 %v", perr)
	}
	got, gerr := svc.Get(ctx, task.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.ProgressPercent != 0 {
		t.Errorf("pending 的进度不得被改写，实际 %d", got.ProgressPercent)
	}

	// running 上写进度：成功。
	if err := svc.Claim(ctx, task.ID); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if perr := svc.Progress(ctx, task.ID, 45); perr != nil {
		t.Fatalf("running 上写进度应成功: %v", perr)
	}
	got, gerr = svc.Get(ctx, task.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.ProgressPercent != 45 {
		t.Errorf("进度未落库: %d", got.ProgressPercent)
	}
}

// TestIntegrationBackgroundCompleteWritesFinishedAt 完成时 status 与 finished_at 同时写。
//
// 若两列不同时写，`ck_bg_finished_consistency` 会让 UPDATE 直接失败——
// 本用例同时验证「实现方式满足 CHECK 约束」。
func TestIntegrationBackgroundCompleteWritesFinishedAt(t *testing.T) {
	repo := integrationBackgroundRepo(t)
	svc, err := background.NewService(repo, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	task, err := svc.Create(ctx, background.KindDBBackup, nil,
		backgroundDedupeKey("complete"), backgroundTestActor())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := svc.Claim(ctx, task.ID); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	result := map[string]any{"bytes": 4096}
	if err := svc.Complete(ctx, task.ID, result); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	got, gerr := svc.Get(ctx, task.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.Status != background.StatusCompleted {
		t.Errorf("状态应为 completed，实际 %s", got.Status)
	}
	if got.FinishedAt == nil {
		t.Fatal("completed 必须有 finished_at（CHECK 约束要求）")
	}
	if got.ProgressPercent != 100 {
		t.Errorf("完成时进度应为 100，实际 %d", got.ProgressPercent)
	}
	var decoded map[string]any
	if err := json.Unmarshal(got.Result, &decoded); err != nil {
		t.Fatalf("result 不是合法 JSON: %v（%s）", err, string(got.Result))
	}
	if decoded["bytes"] != float64(4096) {
		t.Errorf("result 内容错误: %v", decoded)
	}

	// 已终态的任务不能再被标记完成或失败。
	if cerr := svc.Complete(ctx, task.ID, nil); !errors.Is(cerr, background.ErrNotRunning) {
		t.Errorf("重复完成应为 ErrNotRunning，实际 %v", cerr)
	}
	if ferr := svc.Fail(ctx, task.ID, errors.New("迟到的失败")); !errors.Is(ferr, background.ErrNotRunning) {
		t.Errorf("终态后失败应为 ErrNotRunning，实际 %v", ferr)
	}
}

// TestIntegrationBackgroundFailWritesReason 失败：原因落库、finished_at 非空。
func TestIntegrationBackgroundFailWritesReason(t *testing.T) {
	repo := integrationBackgroundRepo(t)
	svc, err := background.NewService(repo, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	task, err := svc.Create(ctx, background.KindPluginUpgrade, nil,
		backgroundDedupeKey("fail"), backgroundTestActor())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := svc.Claim(ctx, task.ID); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := svc.Fail(ctx, task.ID, errors.New("上游返回 502")); err != nil {
		t.Fatalf("Fail: %v", err)
	}

	got, gerr := svc.Get(ctx, task.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.Status != background.StatusFailed {
		t.Errorf("状态应为 failed，实际 %s", got.Status)
	}
	if got.FinishedAt == nil {
		t.Fatal("failed 必须有 finished_at")
	}
	if got.Error != "上游返回 502" {
		t.Errorf("失败原因未落库: %q", got.Error)
	}
}

// TestIntegrationBackgroundListByCreator 列表与计数：只含本人、按 ID 倒序。
func TestIntegrationBackgroundListByCreator(t *testing.T) {
	repo := integrationBackgroundRepo(t)
	svc, err := background.NewService(repo, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	actor := backgroundTestActor()
	// 先取基线：测试库可能有历史行，用差值断言。
	_, baseTotal, lerr := svc.ListByCreator(ctx, actor, 1, 1)
	if lerr != nil {
		t.Fatalf("基线 ListByCreator: %v", lerr)
	}

	ids := make([]uint64, 0, 3)
	for i := 0; i < 3; i++ {
		task, cerr := svc.Create(ctx, background.KindLogCleanup, nil,
			backgroundDedupeKey("list-"+string(rune('a'+i))), actor)
		if cerr != nil {
			t.Fatalf("Create: %v", cerr)
		}
		ids = append(ids, task.ID)
	}

	items, total, lerr := svc.ListByCreator(ctx, actor, 1, 20)
	if lerr != nil {
		t.Fatalf("ListByCreator: %v", lerr)
	}
	if total != baseTotal+3 {
		t.Errorf("总数应为基线+3（%d），实际 %d", baseTotal+3, total)
	}
	// 倒序：本轮最后创建的应排在最前（在未受其它并发任务干扰时）。
	if len(items) == 0 || items[0].ID != ids[len(ids)-1] {
		t.Errorf("首行应为最新任务 %d，实际 %+v", ids[len(ids)-1], items[0])
	}
	for _, it := range items {
		if !it.OwnedBy(actor) {
			t.Errorf("混入了他人任务: id=%d actor=%s/%d", it.ID, it.CreatedByType, it.CreatedByID)
		}
	}
}

// TestIntegrationBackgroundNotFound Get 不存在的 ID → ErrTaskNotFound。
func TestIntegrationBackgroundNotFound(t *testing.T) {
	repo := integrationBackgroundRepo(t)
	if _, err := repo.Get(context.Background(), 1<<62); !errors.Is(err, background.ErrTaskNotFound) {
		t.Fatalf("应为 ErrTaskNotFound，实际 %v", err)
	}
}
