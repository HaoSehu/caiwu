package schedule

// 领域层测试：注册表自检、cron 推导、状态归一、健康推导、触发链路。
//
// # 用什么驱动
//
// 全部用**内存替身**（fakeRepo），不碰数据库。本包的判断几乎全是
// 「注册表 + 台账 → 结论」，失效模式是**分支漏了或顺序错了**，与 SQL 无关
// （SQL 由 `cmd/adapter/schedule_test.go` 的 sqlmock 用例单独钉死）。
//
// # 必须钉死的几件事
//
//  1. **心跳相位**：`everyTicks(N)` 按绝对槽位取模，不是「每小时第 0 分钟」。
//     这里用 Asia/Shanghai 的真实时刻断言（01:45 / 07:45 / …），
//     相位一旦被改成「对齐本地午夜」，用例会立刻失败。
//  2. **cron 的「日或周」规则**：`0 0 1 * 1` 必须每月 1 号**或**每周一触发。
//  3. **未知状态 fail-closed**：台账里的脏状态对外必须是 failed。
//  4. **执行器未接入时不留 queued**：触发后记录必须是终态。
//  5. **陈旧记录先回收再判忙**：否则一条超时记录会把任务永久锁死。
//  6. **手工触发受限的任务拒绝**（409），且不落任何记录。
//  7. **platform_settings 不可用**时列表仍然工作（走默认周期）。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 夹具
// ─────────────────────────────────────────────────────────────

var testNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

// mustLocation 加载时区；加载失败直接失败（tzdata 缺失属于测试环境问题）。
func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("加载时区 %s 失败: %v", name, err)
	}
	return loc
}

// fakeRepo 是 Repository 的内存替身。
type fakeRepo struct {
	runs map[uint64]*RunRecord
	// nextID 是下一次分配的 id（从 100 起，避免与「0 视为不存在」混淆）
	nextID uint64

	// 故障注入
	lastIDsErr   error
	byIDsErr     error
	failuresErr  error
	listRunsErr  error
	countRunsErr error
	activeErr    error
	reclaimErr   error
	createErr    error
	failErr      error
	getErr       error
	settingsErr  error

	// settings 是 platform_settings 的替身。
	settings map[string]string

	// reclaimed 记录 ReclaimStale 的调用次数与参数
	reclaimCalls []reclaimCall
	// reclaimResult 是 ReclaimStale 的返回值（默认 0）。
	reclaimResult int
	// reclaimNow 记录最后一次传入的 now。
	reclaimNow time.Time

	// createInputs 记录 CreateManualRun 的入参
	createInputs []ManualRunInput
	// failCalls 记录 FailQueuedRun 的调用
	failCalls []failCall
	// failCASMiss 为 true 时 FailQueuedRun 返回「0 行」（模拟记录已被别人改动）
	failCASMiss bool
}

type reclaimCall struct {
	taskKey      string
	leaseSeconds int
}

type failCall struct {
	runID uint64
	cause string
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{runs: map[uint64]*RunRecord{}, nextID: 100}
}

// addRun 写入一条记录并返回 id。
func (f *fakeRepo) addRun(rec RunRecord) uint64 {
	id := f.nextID
	f.nextID++
	rec.ID = id
	f.runs[id] = &rec
	return id
}

func (f *fakeRepo) LastRunIDs(context.Context) (map[string]uint64, error) {
	if f.lastIDsErr != nil {
		return nil, f.lastIDsErr
	}
	out := make(map[string]uint64)
	for id, rec := range f.runs {
		if cur, ok := out[rec.TaskKey]; !ok || id > cur {
			out[rec.TaskKey] = id
		}
	}
	return out, nil
}

func (f *fakeRepo) RunsByIDs(_ context.Context, ids []uint64) ([]RunRecord, error) {
	if f.byIDsErr != nil {
		return nil, f.byIDsErr
	}
	out := make([]RunRecord, 0, len(ids))
	for _, id := range ids {
		if rec, ok := f.runs[id]; ok {
			out = append(out, *rec)
		}
	}
	return out, nil
}

func (f *fakeRepo) ConsecutiveFailures(context.Context) (map[string]int, error) {
	if f.failuresErr != nil {
		return nil, f.failuresErr
	}
	// 按 id 升序扫，遇非 failed 清零。
	order := make([]uint64, 0, len(f.runs))
	for id := range f.runs {
		order = append(order, id)
	}
	// 简单插入排序：测试数据量极小（< 10 条），不值得引 sort 包。
	for i := 1; i < len(order); i++ {
		for j := i; j > 0 && order[j-1] > order[j]; j-- {
			order[j-1], order[j] = order[j], order[j-1]
		}
	}
	out := make(map[string]int)
	for _, id := range order {
		rec := f.runs[id]
		if rec.RawStatus == dbRunFailed {
			out[rec.TaskKey]++
		} else {
			out[rec.TaskKey] = 0
		}
	}
	return out, nil
}

func (f *fakeRepo) ListRunsForTask(_ context.Context, taskKey string, dbStatuses []string, limit, offset int) ([]RunRecord, error) {
	if f.listRunsErr != nil {
		return nil, f.listRunsErr
	}
	allowed := make(map[string]bool, len(dbStatuses))
	for _, s := range dbStatuses {
		allowed[s] = true
	}
	asc := f.sortedRuns()
	matched := make([]RunRecord, 0, 8)
	// 与 SQL 的 `ORDER BY id DESC` 一致：fake 也必须倒序，
	// 否则「首条是最近一条」这条断言语义在 fake 上永远是假的。
	for i := len(asc) - 1; i >= 0; i-- {
		rec := asc[i]
		if rec.TaskKey != taskKey {
			continue
		}
		if len(dbStatuses) > 0 && !allowed[rec.RawStatus] {
			continue
		}
		matched = append(matched, *rec)
	}
	start := offset
	if start > len(matched) {
		start = len(matched)
	}
	end := start + limit
	if end > len(matched) {
		end = len(matched)
	}
	return matched[start:end], nil
}

func (f *fakeRepo) CountRunsForTask(_ context.Context, taskKey string, dbStatuses []string) (int, error) {
	if f.countRunsErr != nil {
		return 0, f.countRunsErr
	}
	allowed := make(map[string]bool, len(dbStatuses))
	for _, s := range dbStatuses {
		allowed[s] = true
	}
	n := 0
	for _, rec := range f.runs {
		if rec.TaskKey != taskKey {
			continue
		}
		if len(dbStatuses) > 0 && !allowed[rec.RawStatus] {
			continue
		}
		n++
	}
	return n, nil
}

func (f *fakeRepo) ActiveRunForTask(_ context.Context, taskKey string) (*RunRecord, error) {
	if f.activeErr != nil {
		return nil, f.activeErr
	}
	var latest *RunRecord
	for _, rec := range f.runs {
		if rec.TaskKey != taskKey {
			continue
		}
		if rec.RawStatus != dbRunQueued && rec.RawStatus != dbRunRunning {
			continue
		}
		if latest == nil || rec.ID > latest.ID {
			latest = rec
		}
	}
	return latest, nil
}

func (f *fakeRepo) ReclaimStale(_ context.Context, taskKey string, leaseSeconds int, now time.Time) (int, error) {
	if f.reclaimErr != nil {
		return 0, f.reclaimErr
	}
	f.reclaimCalls = append(f.reclaimCalls, reclaimCall{taskKey: taskKey, leaseSeconds: leaseSeconds})
	f.reclaimNow = now
	return f.reclaimResult, nil
}

func (f *fakeRepo) CreateManualRun(_ context.Context, in ManualRunInput) (uint64, error) {
	if f.createErr != nil {
		return 0, f.createErr
	}
	f.createInputs = append(f.createInputs, in)
	return f.addRun(RunRecord{
		TaskKey:   in.TaskKey,
		RawStatus: dbRunQueued,
		Attempt:   1,
		QueuedAt:  &in.Now,
		CreatedAt: in.Now,
	}), nil
}

func (f *fakeRepo) FailQueuedRun(_ context.Context, runID uint64, cause string, now time.Time) (bool, error) {
	if f.failErr != nil {
		return false, f.failErr
	}
	f.failCalls = append(f.failCalls, failCall{runID: runID, cause: cause})
	if f.failCASMiss {
		return false, nil
	}
	rec, ok := f.runs[runID]
	if !ok || rec.RawStatus != dbRunQueued {
		return false, nil
	}
	rec.RawStatus = dbRunFailed
	rec.Error = cause
	rec.FinishedAt = &now
	return true, nil
}

func (f *fakeRepo) GetRun(_ context.Context, id uint64) (*RunRecord, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	rec, ok := f.runs[id]
	if !ok {
		return nil, ErrTaskNotFound
	}
	cp := *rec
	return &cp, nil
}

func (f *fakeRepo) AutomationSettings(_ context.Context, groupKey string) (map[string]string, error) {
	if f.settingsErr != nil {
		return nil, f.settingsErr
	}
	if groupKey != automationSettingsGroup {
		return map[string]string{}, nil
	}
	out := make(map[string]string, len(f.settings))
	for k, v := range f.settings {
		out[k] = v
	}
	return out, nil
}

// sortedRuns 返回按 id 升序的记录指针。
func (f *fakeRepo) sortedRuns() []*RunRecord {
	ids := make([]uint64, 0, len(f.runs))
	for id := range f.runs {
		ids = append(ids, id)
	}
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j-1] > ids[j]; j-- {
			ids[j-1], ids[j] = ids[j], ids[j-1]
		}
	}
	out := make([]*RunRecord, 0, len(ids))
	for _, id := range ids {
		out = append(out, f.runs[id])
	}
	return out
}

// newTestService 构造用例集（UTC 时区、执行器未接入）。
func newTestService(t *testing.T, repo Repository) *Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Repository: repo,
		Location:   time.UTC,
		Clock:      func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// newTestServiceAt 构造指定时区的用例集。
func newTestServiceAt(t *testing.T, repo Repository, loc *time.Location) *Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Repository: repo,
		Location:   loc,
		Clock:      func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// findTask 在列表结果里按键找一行。
func findTask(t *testing.T, items []TaskView, key string) TaskView {
	t.Helper()
	for _, it := range items {
		if it.ID == key {
			return it
		}
	}
	t.Fatalf("列表里没有任务 %q", key)
	return TaskView{}
}

// ─────────────────────────────────────────────────────────────
// 构造与注册表
// ─────────────────────────────────────────────────────────────

// TestNewServiceRejectsNilRepo fail-closed：缺 Repository 拒绝构造。
func TestNewServiceRejectsNilRepo(t *testing.T) {
	if _, err := NewService(ServiceDeps{Location: time.UTC}); err == nil {
		t.Fatal("Repository 为 nil 必须拒绝构造")
	}
}

// TestNewServiceRejectsNilLocation 缺时区拒绝构造（静默回落 UTC 会让下次执行时间偏移 8 小时）。
func TestNewServiceRejectsNilLocation(t *testing.T) {
	if _, err := NewService(ServiceDeps{Repository: newFakeRepo()}); err == nil {
		t.Fatal("Location 为 nil 必须拒绝构造")
	}
}

// TestRegistryIsValid 注册表必须自洽且每条任务都能编译出触发器。
func TestRegistryIsValid(t *testing.T) {
	if err := validateRegistry(CoreTasks); err != nil {
		t.Fatalf("注册表非法: %v", err)
	}
	svc := newTestService(t, newFakeRepo())
	if got, want := len(svc.TaskKeys()), len(CoreTasks); got != want {
		t.Fatalf("编译后任务数 %d，注册表 %d", got, want)
	}
	for _, def := range CoreTasks {
		lease, ok := svc.LeaseSeconds(def.Key)
		if !ok {
			t.Errorf("任务 %q 未编译", def.Key)
			continue
		}
		if lease != def.LeaseSeconds {
			t.Errorf("任务 %q 租约 %d，期望 %d", def.Key, lease, def.LeaseSeconds)
		}
	}
}

// TestRegistryKeysMatchLegacy 注册表的键集合必须与旧系统一致，
// 二期新增任务必须在 extra 中显式登记（不能凭空混入旧清单）。
//
// 少一条 = 运维在旧系统见过的任务消失了；多一条未登记 = 凭空造出一个
// 没有执行体的幽灵任务。
func TestRegistryKeysMatchLegacy(t *testing.T) {
	want := []string{
		"service-auto-renew", "referral-release-rewards", "service-lifecycle-maintenance",
		"billing-maintenance", "log-archive", "log-capacity-guard", "log-archive-health",
		"mix-restore-replay", "finance-ledger-audit", "finance-account-balance-reconcile",
		"finance-payment-structure-audit", "finance-hot-standby-drift",
		"finance-operations-prune", "open-api-call-log-prune", "stale-record-prune",
		"ticket-auto-close", "order-cleanup", "site-cache-warmup",
		"compensate-recharge-invoices",
	}
	// 二期新增（旧系统无对应）：运行态快照同步。必须逐条登记，
	// 否则「注册表只含旧任务」这条不变量失去意义。
	extra := []string{"service-runtime-sync"}
	if len(CoreTasks) != len(want)+len(extra) {
		t.Fatalf("注册表有 %d 条，期望旧系统 %d 条 + 二期 %d 条", len(CoreTasks), len(want), len(extra))
	}
	for i, key := range want {
		if CoreTasks[i].Key != key {
			t.Errorf("第 %d 条应是 %q，实际 %q", i, key, CoreTasks[i].Key)
		}
	}
	for i, key := range extra {
		idx := len(want) + i
		if CoreTasks[idx].Key != key {
			t.Errorf("二期第 %d 条应是 %q，实际 %q", i, key, CoreTasks[idx].Key)
		}
	}
}

// TestRegistryLogArchiveIsNotManualTriggerable 日志归档不得人工触发（旧系统语义）。
func TestRegistryLogArchiveIsNotManualTriggerable(t *testing.T) {
	svc := newTestService(t, newFakeRepo())
	repo := newFakeRepo()
	svc = newTestService(t, repo)
	_, err := svc.Trigger(context.Background(), "log-archive", 42)
	if !errors.Is(err, ErrManualTriggerDisabled) {
		t.Fatalf("应返回 ErrManualTriggerDisabled，实际 %v", err)
	}
	if len(repo.createInputs) != 0 {
		t.Errorf("被拒绝的触发不得写记录，实际写了 %d 条", len(repo.createInputs))
	}
}

// TestValidateRegistryRejectsBadInputs 注册表自检必须拦住每一类错误。
func TestValidateRegistryRejectsBadInputs(t *testing.T) {
	good := TaskDefinition{
		Key: "k1", Name: "n", Category: "c", Source: SourceCore,
		Triggers: []TriggerSpec{{EveryTicks: 1}}, LeaseSeconds: 120, ManualTriggerable: true,
	}
	cases := []struct {
		name string
		def  TaskDefinition
	}{
		{"空 key", TaskDefinition{Name: "n", Source: SourceCore, Triggers: good.Triggers, LeaseSeconds: 120}},
		{"key 带空白", TaskDefinition{Key: " k", Name: "n", Source: SourceCore, Triggers: good.Triggers, LeaseSeconds: 120}},
		{"空 name", TaskDefinition{Key: "k", Source: SourceCore, Triggers: good.Triggers, LeaseSeconds: 120}},
		{"非法 source", TaskDefinition{Key: "k", Name: "n", Source: "bogus", Triggers: good.Triggers, LeaseSeconds: 120}},
		{"无触发器", TaskDefinition{Key: "k", Name: "n", Source: SourceCore, LeaseSeconds: 120}},
		{"租约过短", TaskDefinition{Key: "k", Name: "n", Source: SourceCore, Triggers: good.Triggers, LeaseSeconds: 10}},
		{"cron 与 ticks 并存", TaskDefinition{Key: "k", Name: "n", Source: SourceCore,
			Triggers: []TriggerSpec{{Cron: "0 * * * *", EveryTicks: 1}}, LeaseSeconds: 120}},
		{"cron 段数错", TaskDefinition{Key: "k", Name: "n", Source: SourceCore,
			Triggers: []TriggerSpec{{Cron: "0 * *"}}, LeaseSeconds: 120}},
		{"ticks 超上限", TaskDefinition{Key: "k", Name: "n", Source: SourceCore,
			Triggers: []TriggerSpec{{EveryTicks: maxEveryTicks + 1}}, LeaseSeconds: 120}},
		{"offset 越界", TaskDefinition{Key: "k", Name: "n", Source: SourceCore,
			Triggers: []TriggerSpec{{EveryTicks: 4, Offset: 4}}, LeaseSeconds: 120}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := validateRegistry([]TaskDefinition{c.def}); err == nil {
				t.Fatalf("%s 必须被拒绝", c.name)
			}
		})
	}
}

// TestValidateRegistryRejectsDuplicateKeys 重复键必须被拒绝。
func TestValidateRegistryRejectsDuplicateKeys(t *testing.T) {
	def := TaskDefinition{Key: "dup", Name: "n", Source: SourceCore,
		Triggers: []TriggerSpec{{EveryTicks: 1}}, LeaseSeconds: 120}
	if err := validateRegistry([]TaskDefinition{def, def}); err == nil {
		t.Fatal("重复 key 必须被拒绝")
	}
}

// TestNewServiceRejectsNeverFiringCron 2 月 30 日这类表达式必须在构造期被拒绝。
func TestNewServiceRejectsNeverFiringCron(t *testing.T) {
	if _, err := compileTrigger(TriggerSpec{Cron: "0 0 30 2 *"}, time.UTC); err == nil {
		t.Fatal("永不触发的 cron 必须被拒绝")
	}
}

// ─────────────────────────────────────────────────────────────
// cron 解析与下一次触发
// ─────────────────────────────────────────────────────────────

// TestCronNextBasic 基本的下一次触发推算。
func TestCronNextBasic(t *testing.T) {
	loc := time.UTC
	cases := []struct {
		expr string
		from time.Time
		want string
	}{
		{"0 2 * * *", time.Date(2026, 11, 21, 1, 0, 0, 0, loc), "2026-11-21T02:00:00Z"},
		{"0 2 * * *", time.Date(2026, 11, 21, 2, 0, 0, 0, loc), "2026-11-22T02:00:00Z"},
		{"*/15 * * * *", time.Date(2026, 11, 21, 10, 7, 0, 0, loc), "2026-11-21T10:15:00Z"},
		{"45 4 * * *", time.Date(2026, 11, 21, 5, 0, 0, 0, loc), "2026-11-22T04:45:00Z"},
		{"30 4 * * *", time.Date(2026, 11, 21, 4, 30, 0, 0, loc), "2026-11-22T04:30:00Z"},
	}
	for _, c := range cases {
		expr, err := parseCron(c.expr)
		if err != nil {
			t.Fatalf("parseCron(%q): %v", c.expr, err)
		}
		got, ok := expr.Next(c.from, loc)
		if !ok {
			t.Fatalf("%q 从 %s 起无下一次", c.expr, c.from)
		}
		if got.Format(time.RFC3339) != c.want {
			t.Errorf("%q 从 %s：期望 %s，实际 %s", c.expr, c.from, c.want, got.Format(time.RFC3339))
		}
	}
}

// TestCronDayOrWeekRule 「日与周同时受限时取或」——写成「与」会差出十几次。
func TestCronDayOrWeekRule(t *testing.T) {
	loc := time.UTC
	expr, err := parseCron("0 0 1 * 1")
	if err != nil {
		t.Fatalf("parseCron: %v", err)
	}
	// 2026-11-21 是周六；下一个命中应当是周一 11-23（而不是 12-01）。
	got, ok := expr.Next(time.Date(2026, 11, 21, 0, 0, 0, 0, loc), loc)
	if !ok {
		t.Fatal("无下一次")
	}
	if want := "2026-11-23T00:00:00Z"; got.Format(time.RFC3339) != want {
		t.Errorf("期望 %s（周一），实际 %s", want, got.Format(time.RFC3339))
	}
}

// TestParseCronRejectsBadExpressions 越界与畸形表达式必须报错。
func TestParseCronRejectsBadExpressions(t *testing.T) {
	bad := []string{
		"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *",
		"* * 0 * *", "* * * 13 *", "* * * * 8", "a * * * *",
		"*/0 * * * *", "5-1 * * * *", "1,,2 * * * *",
	}
	for _, expr := range bad {
		if _, err := parseCron(expr); err == nil {
			t.Errorf("%q 必须被拒绝", expr)
		}
	}
}

// TestParseCronAcceptsListsAndRanges 列表与区间必须被支持。
func TestParseCronAcceptsListsAndRanges(t *testing.T) {
	good := []string{
		"0,15,30,45 * * * *", "5-10 * * * *", "0 0 1-7 * *",
		"0 9-17/2 * * *", "0 0 * * 1-5", "0 0 * * 7",
	}
	for _, expr := range good {
		if _, err := parseCron(expr); err != nil {
			t.Errorf("%q 应被接受: %v", expr, err)
		}
	}
}

// TestEveryTicksPhaseIsAbsolute 心跳相位按绝对槽位取模，在 Asia/Shanghai 下的真实时刻。
//
// 这条用例锁死的是「不能把 everyTicks 翻译成对齐本地午夜的 cron」：
// 旧系统的相位由 unix 纪元决定，改了就变成静默行为变化。
func TestEveryTicksPhaseIsAbsolute(t *testing.T) {
	loc := mustLocation(t, "Asia/Shanghai")
	base := time.Date(2026, 1, 5, 0, 0, 0, 0, loc)
	cases := []struct {
		interval int
		want     []string
	}{
		{1, []string{"00:00", "00:15", "00:30", "00:45"}},
		{2, []string{"00:15", "00:45", "01:15", "01:45"}},
		{4, []string{"00:45", "01:45", "02:45", "03:45"}},
		{24, []string{"01:45", "07:45", "13:45", "19:45"}},
	}
	for _, c := range cases {
		var got []string
		for slot := 0; slot < maxTickSlotsPerDay && len(got) < len(c.want); slot++ {
			at := base.Add(time.Duration(slot) * tickSeconds * time.Second)
			k := int(at.Unix() / tickSeconds)
			if tickDue(k, c.interval, 0) {
				got = append(got, at.Format("15:04"))
			}
		}
		if !equalStrings(got, c.want) {
			t.Errorf("interval=%d：期望 %v，实际 %v", c.interval, c.want, got)
		}
	}
}

// TestDeriveTickCron 心跳触发器应能推导出展示用 cron。
func TestDeriveTickCron(t *testing.T) {
	loc := mustLocation(t, "Asia/Shanghai")
	cases := []struct {
		interval int
		want     string
	}{
		{1, "*/15 * * * *"},
		{2, "15,45 * * * *"},
		{4, "45 * * * *"},
		{24, "45 1,7,13,19 * * *"},
	}
	for _, c := range cases {
		got, ok := deriveTickCron(c.interval, 0, loc)
		if !ok {
			t.Errorf("interval=%d 应能推导出 cron", c.interval)
			continue
		}
		if got != c.want {
			t.Errorf("interval=%d：期望 %q，实际 %q", c.interval, c.want, got)
		}
	}
}

// TestNextTickAfter 下一次心跳触发时刻必须严格晚于 now。
func TestNextTickAfter(t *testing.T) {
	loc := mustLocation(t, "Asia/Shanghai")
	// 00:00 是 interval=1 的命中槽位，严格晚于它的下一个是 00:15。
	now := time.Date(2026, 1, 5, 0, 0, 0, 0, loc)
	got := nextTickAfter(now, 1, 0)
	if want := "00:15"; got.In(loc).Format("15:04") != want {
		t.Errorf("interval=1：期望 %s，实际 %s", want, got.In(loc).Format("15:04"))
	}
	// interval=24 从 01:45 的命中点出发，下一个是 07:45。
	now = time.Date(2026, 1, 5, 1, 45, 0, 0, loc)
	got = nextTickAfter(now, 24, 0)
	if want := "07:45"; got.In(loc).Format("15:04") != want {
		t.Errorf("interval=24：期望 %s，实际 %s", want, got.In(loc).Format("15:04"))
	}
}

// equalStrings 判断两个字符串切片逐元素相等。
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ─────────────────────────────────────────────────────────────
// 状态归一
// ─────────────────────────────────────────────────────────────

// TestNormalizeRunStatus 六态 → 四态的归一表。
func TestNormalizeRunStatus(t *testing.T) {
	cases := map[string]RunStatus{
		dbRunQueued:     RunRunning,
		dbRunRunning:    RunRunning,
		dbRunSuccess:    RunSucceeded,
		dbRunSkipped:    RunSkipped,
		dbRunCancelled:  RunSkipped,
		dbRunFailed:     RunFailed,
		"":              RunFailed,
		"bogus":         RunFailed,
		" FAILED ":      RunFailed,
		"SUCCESS":       RunSucceeded,
		"dispatch_fail": RunFailed,
	}
	for raw, want := range cases {
		if got := NormalizeRunStatus(raw); got != want {
			t.Errorf("%q：期望 %q，实际 %q", raw, want, got)
		}
	}
}

// TestDBRunStatusesFor 归一状态展开成台账状态集合。
func TestDBRunStatusesFor(t *testing.T) {
	cases := []struct {
		status RunStatus
		want   []string
	}{
		{RunRunning, []string{dbRunQueued, dbRunRunning}},
		{RunSucceeded, []string{dbRunSuccess}},
		{RunSkipped, []string{dbRunSkipped, dbRunCancelled}},
		{RunFailed, []string{dbRunFailed}},
		{"", nil},
	}
	for _, c := range cases {
		got := DBRunStatusesFor(c.status)
		if !equalStrings(got, c.want) {
			t.Errorf("%q：期望 %v，实际 %v", c.status, c.want, got)
		}
	}
}

// TestParseRunStatusFilter 非法筛选值是 422，空值是「不筛」。
func TestParseRunStatusFilter(t *testing.T) {
	if got, err := ParseRunStatusFilter(""); err != nil || got != "" {
		t.Fatalf("空值应表示不筛，实际 %q / %v", got, err)
	}
	for _, ok := range []string{"running", "succeeded", "failed", "skipped", " running "} {
		if _, err := ParseRunStatusFilter(ok); err != nil {
			t.Errorf("%q 应被接受: %v", ok, err)
		}
	}
	for _, bad := range []string{"success", "queued", "cancelled", "bogus"} {
		_, err := ParseRunStatusFilter(bad)
		if err == nil {
			t.Errorf("%q 必须被拒绝", bad)
			continue
		}
		if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
			t.Errorf("%q 应返回 422，实际 %v", bad, err)
		}
	}
}

// TestParseTaskStatusFilter 任务状态筛选。
func TestParseTaskStatusFilter(t *testing.T) {
	if got, err := ParseTaskStatusFilter(""); err != nil || got != "" {
		t.Fatalf("空值应表示不筛，实际 %q / %v", got, err)
	}
	for _, ok := range []string{"healthy", "failing", "paused"} {
		if _, err := ParseTaskStatusFilter(ok); err != nil {
			t.Errorf("%q 应被接受: %v", ok, err)
		}
	}
	if _, err := ParseTaskStatusFilter("ok"); err == nil {
		t.Error("非法值必须被拒绝")
	}
}

// TestRunRecordViewStatusFailClosed 脏状态对外是 failed。
func TestRunRecordViewStatusFailClosed(t *testing.T) {
	rec := RunRecord{ID: 7, TaskKey: "k", RawStatus: "weird", Attempt: 1,
		CreatedAt: testNow}
	if got := rec.View().Status; got != string(RunFailed) {
		t.Errorf("未知状态应显示 failed，实际 %q", got)
	}
}

// TestRunRecordViewStartedAtFallback started_at 缺失时回退到 queued_at / created_at。
func TestRunRecordViewStartedAtFallback(t *testing.T) {
	created := testNow.Add(-time.Hour)
	queued := testNow.Add(-30 * time.Minute)
	started := testNow.Add(-20 * time.Minute)

	rec := RunRecord{ID: 1, TaskKey: "k", RawStatus: dbRunRunning, Attempt: 1,
		CreatedAt: created, QueuedAt: &queued, StartedAt: &started}
	if got := rec.View().StartedAt; !got.Equal(started) {
		t.Errorf("有 started_at 时应用它，实际 %s", got)
	}

	rec = RunRecord{ID: 1, TaskKey: "k", RawStatus: dbRunQueued, Attempt: 1,
		CreatedAt: created, QueuedAt: &queued}
	if got := rec.View().StartedAt; !got.Equal(queued) {
		t.Errorf("缺 started_at 应回退 queued_at，实际 %s", got)
	}

	rec = RunRecord{ID: 1, TaskKey: "k", RawStatus: dbRunQueued, Attempt: 1, CreatedAt: created}
	if got := rec.View().StartedAt; !got.Equal(created) {
		t.Errorf("缺 started_at/queued_at 应回退 created_at，实际 %s", got)
	}
}

// ─────────────────────────────────────────────────────────────
// 任务列表
// ─────────────────────────────────────────────────────────────

// TestListTasksDefaults 无台账数据时全部任务都是 healthy 且无最近运行。
func TestListTasksDefaults(t *testing.T) {
	repo := newFakeRepo()
	svc := newTestService(t, repo)
	page, err := svc.ListTasks(context.Background(), TaskListQuery{}, 100, 0)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if page.Total != len(CoreTasks) {
		t.Fatalf("总数应为 %d，实际 %d", len(CoreTasks), page.Total)
	}
	for _, it := range page.Items {
		if it.Status != string(StatusHealthy) {
			t.Errorf("任务 %q 无运行记录时应为 healthy，实际 %q", it.ID, it.Status)
		}
		if it.LastRunAt != nil || it.LastRunStatus != nil {
			t.Errorf("任务 %q 无运行记录时 last_* 应为 null", it.ID)
		}
		if it.Source != string(SourceCore) {
			t.Errorf("任务 %q 来源应为 core，实际 %q", it.ID, it.Source)
		}
		if it.Cron == "" {
			t.Errorf("任务 %q 的 cron 不应为空", it.ID)
		}
		if it.NextRunAt == nil {
			t.Errorf("任务 %q 应有 next_run_at", it.ID)
		}
	}
}

// TestListTasksFailingAndLastRun 连续失败推导出 failing，并带回最近运行。
func TestListTasksFailingAndLastRun(t *testing.T) {
	repo := newFakeRepo()
	older := testNow.Add(-2 * time.Hour)
	repo.addRun(RunRecord{TaskKey: "service-auto-renew", RawStatus: dbRunSuccess, Attempt: 1, CreatedAt: older})
	lastFailed := testNow.Add(-time.Hour)
	repo.addRun(RunRecord{TaskKey: "service-auto-renew", RawStatus: dbRunFailed, Attempt: 1,
		CreatedAt: lastFailed, StartedAt: &lastFailed, Error: "boom"})
	svc := newTestService(t, repo)
	page, err := svc.ListTasks(context.Background(), TaskListQuery{}, 100, 0)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	item := findTask(t, page.Items, "service-auto-renew")
	if item.Status != string(StatusFailing) {
		t.Errorf("连续失败应为 failing，实际 %q", item.Status)
	}
	if item.ConsecutiveFailures != 1 {
		t.Errorf("连续失败次数应为 1，实际 %d", item.ConsecutiveFailures)
	}
	if item.LastRunAt == nil || !item.LastRunAt.Equal(lastFailed) {
		t.Errorf("last_run_at 应为 %s，实际 %v", lastFailed, item.LastRunAt)
	}
	if item.LastRunStatus == nil || *item.LastRunStatus != string(RunFailed) {
		t.Errorf("last_run_status 应为 failed，实际 %v", item.LastRunStatus)
	}
}

// TestListTasksStatusFilter 筛选在分页之前进行。
func TestListTasksStatusFilter(t *testing.T) {
	repo := newFakeRepo()
	repo.addRun(RunRecord{TaskKey: "service-auto-renew", RawStatus: dbRunFailed, Attempt: 1, CreatedAt: testNow})
	svc := newTestService(t, repo)
	page, err := svc.ListTasks(context.Background(), TaskListQuery{Status: StatusFailing}, 100, 0)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if page.Total != 1 {
		t.Fatalf("failing 任务应为 1 条，实际 %d", page.Total)
	}
	if page.Items[0].ID != "service-auto-renew" {
		t.Errorf("过滤结果应是 service-auto-renew，实际 %q", page.Items[0].ID)
	}

	// paused 恒为空（没有暂停存储）。
	paused, err := svc.ListTasks(context.Background(), TaskListQuery{Status: StatusPaused}, 100, 0)
	if err != nil {
		t.Fatalf("ListTasks(paused): %v", err)
	}
	if paused.Total != 0 || len(paused.Items) != 0 {
		t.Errorf("paused 应恒为空，实际 %d 条", paused.Total)
	}
}

// TestListTasksPagination 内存分页的边界。
func TestListTasksPagination(t *testing.T) {
	svc := newTestService(t, newFakeRepo())
	page, err := svc.ListTasks(context.Background(), TaskListQuery{}, 5, 0)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(page.Items) != 5 || page.Total != len(CoreTasks) {
		t.Fatalf("第一页应 5 条 / 总数 %d，实际 %d / %d", len(CoreTasks), len(page.Items), page.Total)
	}
	// 偏移超出范围：返回空列表而不是报错（与 SQL 分页语义一致）。
	page, err = svc.ListTasks(context.Background(), TaskListQuery{}, 5, 1000)
	if err != nil {
		t.Fatalf("ListTasks(越界): %v", err)
	}
	if len(page.Items) != 0 {
		t.Errorf("越界偏移应返回空列表，实际 %d 条", len(page.Items))
	}
}

// TestListTasksRejectsBadPaging 分页参数越界是 422。
func TestListTasksRejectsBadPaging(t *testing.T) {
	svc := newTestService(t, newFakeRepo())
	for _, c := range []struct{ limit, offset int }{{0, 0}, {101, 0}, {20, -1}} {
		_, err := svc.ListTasks(context.Background(), TaskListQuery{}, c.limit, c.offset)
		if err == nil {
			t.Errorf("limit=%d offset=%d 必须被拒绝", c.limit, c.offset)
			continue
		}
		if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
			t.Errorf("limit=%d offset=%d 应返回 422，实际 %v", c.limit, c.offset, err)
		}
	}
}

// TestListTasksSettingsOverride 平台设置覆盖四个任务的展示周期。
func TestListTasksSettingsOverride(t *testing.T) {
	repo := newFakeRepo()
	repo.settings = map[string]string{
		"billing_maintenance_schedule_mode": modeDaily,
		"billing_maintenance_schedule_time": "9:30:00",
		"ticket_auto_close_schedule_mode":   modeEveryThirtyMinutes,
	}
	svc := newTestService(t, repo)
	page, err := svc.ListTasks(context.Background(), TaskListQuery{}, 100, 0)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if got := findTask(t, page.Items, "billing-maintenance").Cron; got != "30 9 * * *" {
		t.Errorf("billing-maintenance 应为 30 9 * * *，实际 %q", got)
	}
	if got := findTask(t, page.Items, "ticket-auto-close").Cron; got != "15,45 * * * *" {
		t.Errorf("ticket-auto-close 应为 15,45 * * * *（绝对相位），实际 %q", got)
	}
	// 未被设置覆盖的任务保持注册表默认值。
	if got := findTask(t, page.Items, "log-archive").Cron; got != "0 2 * * *" {
		t.Errorf("log-archive 应保持默认，实际 %q", got)
	}
}

// TestListTasksSettingsUnavailableFallsBack 设置表不可用时走默认周期，列表仍可用。
func TestListTasksSettingsUnavailableFallsBack(t *testing.T) {
	repo := newFakeRepo()
	repo.settingsErr = ErrSettingsUnavailable
	svc := newTestService(t, repo)
	page, err := svc.ListTasks(context.Background(), TaskListQuery{}, 100, 0)
	if err != nil {
		t.Fatalf("设置表不可用时不应失败: %v", err)
	}
	if page.Total != len(CoreTasks) {
		t.Fatalf("总数应为 %d，实际 %d", len(CoreTasks), page.Total)
	}
	if got := findTask(t, page.Items, "billing-maintenance").Cron; got != "0 * * * *" {
		t.Errorf("应回落到默认 0 * * * *，实际 %q", got)
	}
}

// TestListTasksSettingsBadValueFallsBack 一条坏设置只影响该任务，不拖垮整页。
func TestListTasksSettingsBadValueFallsBack(t *testing.T) {
	repo := newFakeRepo()
	repo.settings = map[string]string{
		"billing_maintenance_schedule_mode": modeDaily,
		"billing_maintenance_schedule_time": "not-a-time",
	}
	svc := newTestService(t, repo)
	page, err := svc.ListTasks(context.Background(), TaskListQuery{}, 100, 0)
	if err != nil {
		t.Fatalf("坏设置不应让列表失败: %v", err)
	}
	if got := findTask(t, page.Items, "billing-maintenance").Cron; got != "0 * * * *" {
		t.Errorf("坏设置应回落到默认，实际 %q", got)
	}
}

// TestListTasksRepoFailure 仓储故障必须是错误，不得返回空列表。
func TestListTasksRepoFailure(t *testing.T) {
	for name, inject := range map[string]func(*fakeRepo){
		"lastIDs":  func(f *fakeRepo) { f.lastIDsErr = errRepoDown },
		"byIDs":    func(f *fakeRepo) { f.byIDsErr = errRepoDown },
		"failures": func(f *fakeRepo) { f.failuresErr = errRepoDown },
		"settings": func(f *fakeRepo) { f.settingsErr = errRepoDown },
	} {
		t.Run(name, func(t *testing.T) {
			repo := newFakeRepo()
			inject(repo)
			svc := newTestService(t, repo)
			if _, err := svc.ListTasks(context.Background(), TaskListQuery{}, 100, 0); err == nil {
				t.Fatalf("%s 故障必须返回错误", name)
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────
// 运行记录
// ─────────────────────────────────────────────────────────────

// TestListRunsUnknownTask unknown 键是 404，不是空页。
func TestListRunsUnknownTask(t *testing.T) {
	svc := newTestService(t, newFakeRepo())
	for _, key := range []string{"", "nope", "service-auto-renew-x"} {
		_, err := svc.ListRuns(context.Background(), key, "", 20, 0)
		if !errors.Is(err, ErrTaskNotFound) {
			t.Errorf("任务键 %q 应返回 ErrTaskNotFound，实际 %v", key, err)
		}
	}
}

// TestListRunsPagingAndFilter 分页与状态筛选。
func TestListRunsPagingAndFilter(t *testing.T) {
	repo := newFakeRepo()
	base := testNow.Add(-time.Hour)
	for i := 0; i < 5; i++ {
		repo.addRun(RunRecord{TaskKey: "service-auto-renew", RawStatus: dbRunSuccess, Attempt: 1,
			CreatedAt: base.Add(time.Duration(i) * time.Minute)})
	}
	repo.addRun(RunRecord{TaskKey: "service-auto-renew", RawStatus: dbRunFailed, Attempt: 1,
		CreatedAt: testNow, Error: "boom"})
	svc := newTestService(t, repo)

	page, err := svc.ListRuns(context.Background(), "service-auto-renew", "", 2, 0)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if page.Total != 6 || len(page.Items) != 2 {
		t.Fatalf("总数应为 6、第一页 2 条，实际 %d / %d", page.Total, len(page.Items))
	}
	// id 倒序：第一条应是最后写入的 failed。
	if page.Items[0].RawStatus != dbRunFailed {
		t.Errorf("应按 id 倒序，首条应是 failed，实际 %q", page.Items[0].RawStatus)
	}

	failed, err := svc.ListRuns(context.Background(), "service-auto-renew", RunFailed, 20, 0)
	if err != nil {
		t.Fatalf("ListRuns(failed): %v", err)
	}
	if failed.Total != 1 || len(failed.Items) != 1 {
		t.Fatalf("failed 应为 1 条，实际 %d / %d", failed.Total, len(failed.Items))
	}
}

// TestListRunsSanitizesError 失败原因必须脱敏并截断。
func TestListRunsSanitizesError(t *testing.T) {
	repo := newFakeRepo()
	repo.addRun(RunRecord{
		TaskKey: "service-auto-renew", RawStatus: dbRunFailed, Attempt: 1, CreatedAt: testNow,
		Error: "用户 13812345678 的邮箱 someone@example.com\n重置失败 " + strings.Repeat("长", 800),
	})
	svc := newTestService(t, repo)
	page, err := svc.ListRuns(context.Background(), "service-auto-renew", "", 20, 0)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(page.Items))
	}
	msg := page.Items[0].Error
	for _, leak := range []string{"13812345678", "someone@example.com", "\n"} {
		if strings.Contains(msg, leak) {
			t.Errorf("失败原因不得包含 %q，实际 %q", leak, msg)
		}
	}
	if n := len([]rune(msg)); n > maxErrorRunes+1 {
		t.Errorf("失败原因应截断到 %d 字符，实际 %d", maxErrorRunes, n)
	}
}

// TestListRunsRepoFailure 仓储故障必须是错误。
func TestListRunsRepoFailure(t *testing.T) {
	repo := newFakeRepo()
	repo.listRunsErr = errRepoDown
	svc := newTestService(t, repo)
	if _, err := svc.ListRuns(context.Background(), "service-auto-renew", "", 20, 0); err == nil {
		t.Fatal("列表故障必须返回错误")
	}
	repo = newFakeRepo()
	repo.countRunsErr = errRepoDown
	svc = newTestService(t, repo)
	if _, err := svc.ListRuns(context.Background(), "service-auto-renew", "", 20, 0); err == nil {
		t.Fatal("计数故障必须返回错误")
	}
}

// ─────────────────────────────────────────────────────────────
// 人工触发
// ─────────────────────────────────────────────────────────────

// TestTriggerWithoutExecutorCreatesAndFails 执行器未接入时：创建 → 立即失败。
func TestTriggerWithoutExecutorCreatesAndFails(t *testing.T) {
	repo := newFakeRepo()
	svc := newTestService(t, repo)
	res, err := svc.Trigger(context.Background(), "service-auto-renew", 42)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if len(repo.createInputs) != 1 {
		t.Fatalf("应创建 1 条记录，实际 %d", len(repo.createInputs))
	}
	in := repo.createInputs[0]
	if in.TaskKey != "service-auto-renew" || in.TaskName != "服务自动续费" {
		t.Errorf("创建参数错误: %+v", in)
	}
	if in.AdminID != 42 {
		t.Errorf("触发者应为 42，实际 %d", in.AdminID)
	}
	if !in.Now.Equal(testNow) {
		t.Errorf("入账时刻应为注入的时钟，实际 %s", in.Now)
	}
	if len(repo.failCalls) != 1 {
		t.Fatalf("应把记录标记失败 1 次，实际 %d", len(repo.failCalls))
	}
	if repo.failCalls[0].cause != ExecutorNotWiredCause {
		t.Errorf("失败原因应为执行器未接入，实际 %q", repo.failCalls[0].cause)
	}
	// 返回的必须是终态（不能留 queued）。
	if string(res.Run.Status()) != string(RunFailed) {
		t.Errorf("返回记录应为 failed，实际 %q", res.Run.Status())
	}
	if res.Run.Error == "" {
		t.Error("返回记录应带失败原因")
	}
}

// TestTriggerReclaimsStaleBeforeBusy 陈旧记录先回收，再判忙。
func TestTriggerReclaimsStaleBeforeBusy(t *testing.T) {
	repo := newFakeRepo()
	repo.reclaimResult = 1
	svc := newTestService(t, repo)
	res, err := svc.Trigger(context.Background(), "service-auto-renew", 42)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if len(repo.reclaimCalls) != 1 {
		t.Fatalf("应先回收 1 次，实际 %d", len(repo.reclaimCalls))
	}
	if got := repo.reclaimCalls[0].leaseSeconds; got != 960 {
		t.Errorf("租约应为注册表的 960，实际 %d", got)
	}
	if !repo.reclaimNow.Equal(testNow) {
		t.Errorf("回收截止时刻应基于注入时钟，实际 %s", repo.reclaimNow)
	}
	if res.Reclaimed != 1 {
		t.Errorf("回收条数应回传 1，实际 %d", res.Reclaimed)
	}
}

// TestTriggerBusyIsConflict 有活跃记录时 409，且不写新记录。
func TestTriggerBusyIsConflict(t *testing.T) {
	repo := newFakeRepo()
	repo.addRun(RunRecord{TaskKey: "service-auto-renew", RawStatus: dbRunRunning, Attempt: 1, CreatedAt: testNow})
	svc := newTestService(t, repo)
	_, err := svc.Trigger(context.Background(), "service-auto-renew", 42)
	if !errors.Is(err, ErrTaskBusy) {
		t.Fatalf("应返回 ErrTaskBusy，实际 %v", err)
	}
	if len(repo.createInputs) != 0 {
		t.Errorf("忙碌时不得写记录，实际 %d 条", len(repo.createInputs))
	}
}

// TestTriggerUnknownTask unknown 键是 404。
func TestTriggerUnknownTask(t *testing.T) {
	repo := newFakeRepo()
	svc := newTestService(t, repo)
	if _, err := svc.Trigger(context.Background(), "nope", 42); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("应返回 ErrTaskNotFound，实际 %v", err)
	}
	if len(repo.reclaimCalls) != 0 {
		t.Errorf("未知任务不得触发回收，实际 %d 次", len(repo.reclaimCalls))
	}
}

// TestTriggerRejectsZeroAdminID 触发者必须可追溯（0 直接 403）。
func TestTriggerRejectsZeroAdminID(t *testing.T) {
	repo := newFakeRepo()
	svc := newTestService(t, repo)
	_, err := svc.Trigger(context.Background(), "service-auto-renew", 0)
	if err == nil {
		t.Fatal("adminID=0 必须被拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeIDNForbidden {
		t.Errorf("应返回 403，实际 %v", err)
	}
	if len(repo.createInputs) != 0 {
		t.Errorf("被拒绝的触发不得写记录，实际 %d 条", len(repo.createInputs))
	}
}

// TestTriggerWithExecutorLeavesQueued 执行器已接入时保留 queued（响应 running）。
func TestTriggerWithExecutorLeavesQueued(t *testing.T) {
	repo := newFakeRepo()
	svc, err := NewService(ServiceDeps{
		Repository:    repo,
		Location:      time.UTC,
		ExecutorWired: true,
		Clock:         func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	res, err := svc.Trigger(context.Background(), "service-auto-renew", 42)
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if len(repo.failCalls) != 0 {
		t.Errorf("执行器已接入时不得标记失败，实际 %d 次", len(repo.failCalls))
	}
	if got := string(res.Run.Status()); got != string(RunRunning) {
		t.Errorf("queued 应对外显示 running，实际 %q", got)
	}
}

// TestTriggerCASMiss 执行器抢先认领时按回读的状态返回，不猜。
func TestTriggerCASMiss(t *testing.T) {
	repo := newFakeRepo()
	repo.failCASMiss = true
	svc := newTestService(t, repo)
	res, err := svc.Trigger(context.Background(), "service-auto-renew", 42)
	if err != nil {
		t.Fatalf("CAS 未命中不应报错: %v", err)
	}
	// 回读到的仍是 queued（fake 的 failCASMiss 不改状态），对外 running。
	if got := string(res.Run.Status()); got != string(RunRunning) {
		t.Errorf("CAS 未命中时应按回读状态返回 running，实际 %q", got)
	}
}

// TestTriggerRepoFailures 各步仓储故障必须上抛。
func TestTriggerRepoFailures(t *testing.T) {
	cases := map[string]func(*fakeRepo){
		"reclaim": func(f *fakeRepo) { f.reclaimErr = errRepoDown },
		"active":  func(f *fakeRepo) { f.activeErr = errRepoDown },
		"create":  func(f *fakeRepo) { f.createErr = errRepoDown },
		"fail":    func(f *fakeRepo) { f.failErr = errRepoDown },
		"get":     func(f *fakeRepo) { f.getErr = errRepoDown },
	}
	for name, inject := range cases {
		t.Run(name, func(t *testing.T) {
			repo := newFakeRepo()
			inject(repo)
			svc := newTestService(t, repo)
			if _, err := svc.Trigger(context.Background(), "service-auto-renew", 42); err == nil {
				t.Fatalf("%s 故障必须返回错误", name)
			}
		})
	}
}

// errRepoDown 是所有「依赖故障」用例共用的仓储错误。
var errRepoDown = errors.New("db down: SELECT ... 连接被重置")

// ─────────────────────────────────────────────────────────────
// 时间字段
// ─────────────────────────────────────────────────────────────

// TestTaskViewNextRunUTC next_run_at 必须输出 UTC（而非注入时区的本地时间）。
func TestTaskViewNextRunUTC(t *testing.T) {
	loc := mustLocation(t, "Asia/Shanghai")
	svc := newTestServiceAt(t, newFakeRepo(), loc)
	page, err := svc.ListTasks(context.Background(), TaskListQuery{}, 100, 0)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	item := findTask(t, page.Items, "log-archive")
	if item.NextRunAt == nil {
		t.Fatal("log-archive 应有 next_run_at")
	}
	if item.NextRunAt.Location() != time.UTC {
		t.Errorf("next_run_at 必须是 UTC，实际 %s", item.NextRunAt.Location())
	}
	// 02:00 Asia/Shanghai = 18:00 UTC 前一天（cron 按注入时区解释）。
	if got, want := item.NextRunAt.Format(time.RFC3339), "2026-11-21T18:00:00Z"; got != want {
		t.Errorf("期望 %s，实际 %s", want, got)
	}
}

// TestRunViewTimesAreUTC 所有时刻输出 UTC。
func TestRunViewTimesAreUTC(t *testing.T) {
	loc := mustLocation(t, "Asia/Shanghai")
	local := time.Date(2026, 11, 21, 18, 0, 0, 0, loc)
	rec := RunRecord{ID: 1, TaskKey: "k", RawStatus: dbRunFailed, Attempt: 1,
		CreatedAt: local, StartedAt: &local, FinishedAt: &local}
	view := rec.View()
	for name, at := range map[string]time.Time{
		"started_at": view.StartedAt, "finished_at": *view.FinishedAt,
	} {
		if at.Location() != time.UTC {
			t.Errorf("%s 必须是 UTC，实际 %s", name, at.Location())
		}
	}
}
