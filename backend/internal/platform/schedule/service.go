package schedule

// 本文件是定时任务域的用例层：列表 / 手动触发 / 运行记录。
//
// # 三个用例的共同前提
//
// 任务清单是代码常量（registry.go），运行历史来自台账。因此：
//
//   - 「任务不存在」= 键不在注册表内（404），与台账里有没有记录无关；
//   - 「任务运行记录」先按注册表校验键（不存在的键返回 404，而不是空页）——
//     空页会让运维以为「这个任务没跑过」，而真正的原因是键写错了；
//   - 列表的分页是**内存分页**：19 条任务一次算完，再按 page/page_size 切片。
//     台账分页走 SQL（记录数无上限）。
//
// # 健康状态如何推导
//
//   - `failing`：末尾连续失败 ≥ 1 次（`ConsecutiveFailures`，SQL 按「最近一条
//     非失败记录之后有多少条 failed」统计）；
//   - `healthy`：其余情况（含「从未运行」——没有证据说明它坏了）；
//   - `paused`：恒不产生（没有暂停存储，见包注释）。
//
// `?status=` 过滤在内存里做，与分页顺序「先过滤、再分页」一致。
//
// # Trigger 的并发保护
//
// 触发前做两件事，顺序不能换：
//
//  1. **回收陈旧运行**（`ReclaimStale`）：一条租约超时的 queued/running 记录
//     会永久阻塞该任务的下一次人工触发。回收不自动重跑（进程是否已产生业务
//     副作用无法仅凭数据库判断），与旧系统 `reclaimStaleRunsForTask` 同一口径。
//  2. **查活跃记录**（`ActiveRunForTask`）：有则 409。这一步与插入之间**没有
//     分布式锁**——旧系统用 `Cache::lock` 把「查活跃 + 插入」包在一起。
//     当前触发结果是「创建即失败」，重复触发只会多一条失败记录，不会重复
//     执行任何业务动作，因此不加锁的后果有界。**执行器接入后必须先补锁**，
//     否则两个管理员同时点会各跑一次（例如重复发续费账单）。已记入
//     coordinatorTodo。
//
// # 执行器未接入时的收尾
//
// `ExecutorWired == false` 时：创建 → 立即 fail（CAS 仅当仍为 queued）。
// 这样做是为了不留下「永远没人认领的 queued」，见包注释。
// 返回的是**失败后的终态记录**（一次回读），契约的 202 语义不变——
// 「已受理」描述的是这次请求，不是任务的执行结果。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/audit"
	"caiwu/reconstruction/internal/platform/errs"
)

// 分页与截断约束。
const (
	// maxPageSize 与 httpx.MaxPageSize 一致（契约 PageSize 的 maximum）。
	maxPageSize = 100
	// maxErrorRunes 是运行记录 error 对外展示的字符上限。
	//
	// 600 是给人看的摘要，不是完整日志（完整原因在台账的 error_msg 与
	// 服务端日志里）。截断按**字符**计，避免切坏中文。
	maxErrorRunes = 600
)

// ServiceDeps 是用例层的依赖。
type ServiceDeps struct {
	// Repository 台账仓储（必填）。
	Repository Repository
	// Location 是 cron 与心跳槽位使用的时区（必填）。
	//
	// 必须与将来调度器使用的时区一致，否则「下次执行时间」会整体偏移。
	// 装配层用 `Asia/Shanghai`（旧系统 `app.timezone`）。nil 直接拒绝构造：
	// 静默回落 UTC 会让所有任务的下次执行时间差 8 小时，而没有任何报错。
	Location *time.Location
	// ExecutorWired 报告是否已有调度执行器。
	//
	// false（本批的真实状态）时 Trigger 把新建记录立即标记为失败并说明原因；
	// true 时保留 queued，响应以 running 呈现，等待 worker 认领。
	ExecutorWired bool
	// Clock 可为 nil（回落 time.Now）。
	Clock func() time.Time
}

// Service 是定时任务域的用例集。
type Service struct {
	repo     Repository
	loc      *time.Location
	tasks    []compiledTask
	byKey    map[string]*compiledTask
	executor bool
	clock    func() time.Time
}

// compiledTask 是一条注册表任务的编译结果。
type compiledTask struct {
	def TaskDefinition
	// base 是默认触发器（平台设置缺省时使用）。
	base compiledTrigger
	// settingPrefix 非空表示该任务的周期受平台设置驱动。
	settingPrefix string
}

// compiledTrigger 是一条已解析的触发器。
type compiledTrigger struct {
	spec TriggerSpec
	cron *cronExpr
	// display 是展示用 cron 串（心跳触发器会被推导成 cron；推导不出时为空）。
	display string
}

// NewService 构造用例集。
//
// **fail-closed**：Repository / Location 为 nil、注册表自相矛盾、
// 或任何一条 cron 在 5 年内不会触发，都直接拒绝构造。
// 注册表写错必须在启动期暴露——运行期才发现的表现是「任务页少一行」或
// 「某任务永远没有下次执行」，而那时没人会想到去查常量。
func NewService(deps ServiceDeps) (*Service, error) {
	if deps.Repository == nil {
		return nil, errs.New(errs.CodePLTInternal, "schedule: Repository 不能为 nil")
	}
	if deps.Location == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"schedule: Location 不能为 nil（缺它会静默把 cron 按 UTC 解释，下次执行时间整体偏移）")
	}
	if err := validateRegistry(CoreTasks); err != nil {
		return nil, errs.New(errs.CodePLTInternal, "schedule: 注册表非法: "+err.Error())
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}

	s := &Service{
		repo:     deps.Repository,
		loc:      deps.Location,
		tasks:    make([]compiledTask, 0, len(CoreTasks)),
		byKey:    make(map[string]*compiledTask, len(CoreTasks)),
		executor: deps.ExecutorWired,
		clock:    clock,
	}
	for _, def := range CoreTasks {
		// 深拷贝触发器切片：注册表是包级变量，服务不得持有可被外部改写的别名。
		def.Triggers = append([]TriggerSpec(nil), def.Triggers...)
		ct := compiledTask{
			def:           def,
			settingPrefix: automationSettingPrefixByTask[def.Key],
		}
		base, err := compileTrigger(def.Triggers[0], s.loc)
		if err != nil {
			return nil, errs.Newf(errs.CodePLTInternal,
				"schedule: 任务 %q 的默认触发器非法: %v", def.Key, err)
		}
		ct.base = base
		s.tasks = append(s.tasks, ct)
	}
	// 建索引必须在上面的循环之后：append 可能因扩容移动底层数组，
	// 循环内取 &s.tasks[i] 的指针会在下次 append 后失效。
	for i := range s.tasks {
		s.byKey[s.tasks[i].def.Key] = &s.tasks[i]
	}
	return s, nil
}

// compileTrigger 解析一条触发器。
//
// cron 必须「能触发」：`parseCron` + 一次 `Next` 试算。只做前者会放过
// `0 0 30 2 *`（2 月 30 日）这类永远不成立的表达式。
func compileTrigger(spec TriggerSpec, loc *time.Location) (compiledTrigger, error) {
	out := compiledTrigger{spec: spec}
	if spec.Cron != "" {
		expr, err := parseCron(spec.Cron)
		if err != nil {
			return compiledTrigger{}, err
		}
		if _, ok := expr.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, loc), loc); !ok {
			return compiledTrigger{}, fmt.Errorf("cron %q 在 5 年内不会触发", spec.Cron)
		}
		out.cron = expr
		out.display = expr.String()
		return out, nil
	}
	if spec.EveryTicks > 0 {
		if cron, ok := deriveTickCron(spec.EveryTicks, spec.Offset, loc); ok {
			out.display = cron
		}
		return out, nil
	}
	return compiledTrigger{}, fmt.Errorf("触发器必须有 cron 或 every_ticks")
}

// ─────────────────────────────────────────────────────────────
// 列表
// ─────────────────────────────────────────────────────────────

// TaskListQuery 是任务列表的筛选条件。
type TaskListQuery struct {
	// Status 为空表示不筛选。
	Status TaskStatus
}

// TaskPage 是一页任务。
type TaskPage struct {
	Items []TaskView
	Total int
}

// ListTasks 返回一页任务（内存分页，见文件头）。
func (s *Service) ListTasks(ctx context.Context, q TaskListQuery, limit, offset int) (TaskPage, error) {
	if limit < 1 || limit > maxPageSize {
		return TaskPage{}, invalidf("page_size 必须在 1..%d 之间（收到 %d）", maxPageSize, limit).
			WithFields(fieldError("page_size", "超出允许范围"))
	}
	if offset < 0 {
		return TaskPage{}, invalidf("page 过大导致偏移溢出（offset=%d）", offset).
			WithFields(fieldError("page", "超出允许范围"))
	}

	lastIDs, err := s.repo.LastRunIDs(ctx)
	if err != nil {
		return TaskPage{}, fmt.Errorf("schedule: 查询最近运行记录失败: %w", err)
	}
	ids := make([]uint64, 0, len(lastIDs))
	for _, id := range lastIDs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	lastRuns, err := s.repo.RunsByIDs(ctx, ids)
	if err != nil {
		return TaskPage{}, fmt.Errorf("schedule: 回读最近运行记录失败: %w", err)
	}
	byID := make(map[uint64]*RunRecord, len(lastRuns))
	for i := range lastRuns {
		byID[lastRuns[i].ID] = &lastRuns[i]
	}
	failures, err := s.repo.ConsecutiveFailures(ctx)
	if err != nil {
		return TaskPage{}, fmt.Errorf("schedule: 统计连续失败失败: %w", err)
	}
	// 平台设置只影响四个任务的展示周期；读失败不回退成静默默认值——
	// 展示的周期与真实周期不一致比「列表 500」更难排查。
	settings, err := s.automationScheduleSettings(ctx)
	if err != nil {
		return TaskPage{}, err
	}

	now := s.clock().UTC()
	all := make([]TaskView, 0, len(s.tasks))
	for i := range s.tasks {
		ct := &s.tasks[i]
		var last *RunRecord
		if id, ok := lastIDs[ct.def.Key]; ok {
			last = byID[id]
		}
		item := s.buildTaskItem(ct, last, failures[ct.def.Key], settings, now)
		if q.Status != "" && TaskStatus(item.Status) != q.Status {
			continue
		}
		all = append(all, item)
	}
	total := len(all)
	start := offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	return TaskPage{Items: all[start:end], Total: total}, nil
}

// buildTaskItem 把一条任务的全部已知信息合成对外视图。
func (s *Service) buildTaskItem(
	ct *compiledTask, last *RunRecord, failures int,
	settings map[string]automationSetting, now time.Time,
) TaskView {
	trigger := s.resolveTrigger(ct, settings)
	status := StatusHealthy
	if failures > 0 {
		status = StatusFailing
	}
	view := TaskView{
		ID:                  ct.def.Key,
		Code:                ct.def.Key,
		Name:                ct.def.Name,
		Cron:                trigger.display,
		Status:              string(status),
		ConsecutiveFailures: failures,
		Source:              string(ct.def.Source),
	}
	if last != nil {
		at := last.CreatedAt
		if last.StartedAt != nil {
			at = *last.StartedAt
		}
		u := at.UTC()
		view.LastRunAt = &u
		if st := LastRunStatus(last); st != nil {
			v := string(*st)
			view.LastRunStatus = &v
		}
	}
	if next, ok := trigger.nextAfter(now.In(s.loc)); ok {
		u := next.UTC()
		view.NextRunAt = &u
	}
	return view
}

// automationSetting 是一个任务受平台设置驱动的周期。
type automationSetting struct {
	mode string
	// time 是 `HH:MM:SS`（只在 hourly / daily 下使用）。
	time string
}

// automationScheduleSettings 读取四个可配置任务的周期设置。
//
// 表不存在（尚未迁移）时返回空 map：此时全部走默认值。这条降级是**必要**的
// ——`platform_settings` 来自迁移 000041，而管理端可能在只跑了部分迁移的
// 库上启动；此时让整个任务页 500 会连带隐藏本来可用的运行历史。
func (s *Service) automationScheduleSettings(ctx context.Context) (map[string]automationSetting, error) {
	rows, err := s.repo.AutomationSettings(ctx, automationSettingsGroup)
	if err != nil {
		if errors.Is(err, ErrSettingsUnavailable) {
			return map[string]automationSetting{}, nil
		}
		return nil, fmt.Errorf("schedule: 读取自动化周期设置失败: %w", err)
	}
	out := make(map[string]automationSetting, len(automationModeDefaults))
	for prefix, def := range automationModeDefaults {
		mode := strings.TrimSpace(rows[prefix+"_mode"])
		if mode == "" {
			mode = def.mode
		}
		tm := strings.TrimSpace(rows[prefix+"_time"])
		if tm == "" {
			tm = def.time
		}
		out[prefix] = automationSetting{mode: normalizeMode(mode), time: tm}
	}
	return out, nil
}

// normalizeMode 把未知模式归一到默认的 hourly。
//
// 与旧 `AutomationScheduleExpression::normalizeMode` 同口径：非法值不报错
// （设置是运营填的字符串，报错会让任务页整体不可用），而是按 hourly 展示，
// 但**只影响展示**——真正的执行周期由将来的调度器决定。
func normalizeMode(mode string) string {
	switch mode {
	case modeEveryFifteenMinutes, modeEveryThirtyMinutes, modeHourly, modeDaily:
		return mode
	default:
		return modeHourly
	}
}

// resolveTrigger 计算任务的有效触发器（平台设置优先，缺省用注册表默认值）。
func (s *Service) resolveTrigger(ct *compiledTask, settings map[string]automationSetting) compiledTrigger {
	if ct.settingPrefix == "" {
		return ct.base
	}
	setting, ok := settings[ct.settingPrefix]
	if !ok {
		return ct.base
	}
	spec, err := triggerSpecForSetting(setting)
	if err != nil {
		// 设置值非法（例如 `daily` 配了畸形时刻）：退回默认触发器并**保留**
		// 默认展示——不能因为一条坏设置让整个列表失败。
		return ct.base
	}
	compiled, err := compileTrigger(spec, s.loc)
	if err != nil {
		return ct.base
	}
	return compiled
}

// triggerSpecForSetting 把设置（模式 + 时刻）翻译成触发器声明。
//
// 与旧 `ScheduleRule::automation` 逐条对应：
//
//	every_fifteen_minutes → everyTicks(1)
//	every_thirty_minutes  → everyTicks(2)
//	hourly                → cron `m * * * *`
//	daily                 → cron `m h * * *`
func triggerSpecForSetting(setting automationSetting) (TriggerSpec, error) {
	switch setting.mode {
	case modeEveryFifteenMinutes:
		return TriggerSpec{EveryTicks: 1}, nil
	case modeEveryThirtyMinutes:
		return TriggerSpec{EveryTicks: 2}, nil
	}
	hour, minute, err := parseClock(setting.time)
	if err != nil {
		return TriggerSpec{}, err
	}
	if setting.mode == modeDaily {
		return TriggerSpec{Cron: fmt.Sprintf("%d %d * * *", minute, hour)}, nil
	}
	return TriggerSpec{Cron: fmt.Sprintf("%d * * * *", minute)}, nil
}

// parseClock 解析 `HH:MM[:SS]`。
//
// 容忍单数字小时（`9:05:00`）：旧库 `getScheduleTime` 存的就是这种格式，
// 用 `time.Parse("15:04:05")` 会拒绝它，而这属于「格式差异、语义相同」。
func parseClock(raw string) (hour, minute int, err error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, fmt.Errorf("时刻 %q 不是 HH:MM[:SS] 格式", raw)
	}
	h, herr := parseUint0(parts[0])
	m, merr := parseUint0(parts[1])
	if herr != nil || merr != nil || h > 23 || m > 59 {
		return 0, 0, fmt.Errorf("时刻 %q 超出 00:00:00..23:59:59", raw)
	}
	if len(parts) == 3 {
		s, serr := parseUint0(parts[2])
		if serr != nil || s > 59 {
			return 0, 0, fmt.Errorf("时刻 %q 的秒非法", raw)
		}
	}
	return h, m, nil
}

// parseUint0 解析非负整数（不接受空串）。
func parseUint0(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, fmt.Errorf("空数字段")
	}
	n := 0
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("非数字: %q", raw)
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}

// nextAfter 返回严格晚于 now 的下一次触发时刻。
func (t compiledTrigger) nextAfter(now time.Time) (time.Time, bool) {
	if t.cron != nil {
		return t.cron.Next(now, now.Location())
	}
	if t.spec.EveryTicks > 0 {
		return nextTickAfter(now, t.spec.EveryTicks, t.spec.Offset), true
	}
	return time.Time{}, false
}

// nextTickAfter 计算严格晚于 now 的下一个心跳命中时刻。
//
// 直接按槽位推进（最多 maxEveryTicks 步）：每一步就是一个真实槽位，
// 不存在「跨日边界」的特殊处理，也不会像 cron 推导那样受「周期是否整除
// 一天」的限制。
func nextTickAfter(now time.Time, interval, offset int) time.Time {
	if interval <= 0 {
		return time.Time{}
	}
	k := int(now.Unix() / tickSeconds)
	for i := 0; i < interval+1; i++ {
		k++
		if tickDue(k, interval, offset) {
			return time.Unix(int64(k)*tickSeconds, 0).In(now.Location())
		}
	}
	return time.Time{}
}

// ─────────────────────────────────────────────────────────────
// 运行记录
// ─────────────────────────────────────────────────────────────

// RunPage 是一页运行记录。
type RunPage struct {
	Items []RunRecord
	Total int
}

// ListRuns 返回一个任务的运行记录分页。
//
// 任务键不在注册表内 → ErrTaskNotFound（404），不是空页（见文件头）。
func (s *Service) ListRuns(ctx context.Context, taskKey string, status RunStatus, limit, offset int) (RunPage, error) {
	ct, err := s.task(taskKey)
	if err != nil {
		return RunPage{}, err
	}
	if limit < 1 || limit > maxPageSize {
		return RunPage{}, invalidf("page_size 必须在 1..%d 之间（收到 %d）", maxPageSize, limit).
			WithFields(fieldError("page_size", "超出允许范围"))
	}
	if offset < 0 {
		return RunPage{}, invalidf("page 过大导致偏移溢出（offset=%d）", offset).
			WithFields(fieldError("page", "超出允许范围"))
	}
	var dbStatuses []string
	if status != "" {
		dbStatuses = DBRunStatusesFor(status)
		if len(dbStatuses) == 0 {
			// 已由 ParseRunStatusFilter 拦截；这里兜底防「新增枚举忘了加映射」，
			// 静默返回全量会让筛选看起来生效了却给出错误集合。
			return RunPage{}, errs.Newf(errs.CodePLTValidationFailed, "不支持的状态值: %s", string(status))
		}
	}
	rows, err := s.repo.ListRunsForTask(ctx, ct.def.Key, dbStatuses, limit, offset)
	if err != nil {
		return RunPage{}, fmt.Errorf("schedule: 查询运行记录失败: %w", err)
	}
	total, err := s.repo.CountRunsForTask(ctx, ct.def.Key, dbStatuses)
	if err != nil {
		return RunPage{}, fmt.Errorf("schedule: 统计运行记录失败: %w", err)
	}
	for i := range rows {
		rows[i].Error = sanitizeErrorText(rows[i].Error)
	}
	return RunPage{Items: rows, Total: total}, nil
}

// sanitizeErrorText 对失败原因做脱敏与截断。
//
// 两步都不能省：
//   - `audit.Redact`：失败原因常带「哪个用户的哪个号码/邮箱」，原文下发等于泄露 PII；
//   - 截断：超长堆栈会让一页 20 行变成数百 KB 响应。
func sanitizeErrorText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// 压平换行：多行堆栈在前端一行展示里会被挤成乱码。
	s = strings.Join(strings.Fields(s), " ")
	s = audit.Redact(s)
	return truncateRunes(s, maxErrorRunes)
}

// ─────────────────────────────────────────────────────────────
// 手动触发
// ─────────────────────────────────────────────────────────────

// TriggerResult 是一次人工触发的结果。
type TriggerResult struct {
	// Run 是新建（并可能已收尾）的运行记录。
	Run RunRecord
	// Reclaimed 是本次触发前被回收的陈旧记录数（0 表示没有）。
	Reclaimed int
}

// Trigger 人工触发一个任务。
//
// 步骤顺序见文件头「Trigger 的并发保护」。
func (s *Service) Trigger(ctx context.Context, taskKey string, adminID uint64) (TriggerResult, error) {
	ct, err := s.task(taskKey)
	if err != nil {
		return TriggerResult{}, err
	}
	if !ct.def.ManualTriggerable {
		return TriggerResult{}, fmt.Errorf("%w: 任务 %s 只允许由调度器触发（避免小时级 IO 占用管理端点）",
			ErrManualTriggerDisabled, ct.def.Key)
	}
	if adminID == 0 {
		// 触发者身份必须可追溯：0 在审计里等于「没人点过」。
		return TriggerResult{}, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID")
	}

	now := s.clock().UTC()
	reclaimed, err := s.reclaimStale(ctx, ct, now)
	if err != nil {
		return TriggerResult{}, err
	}
	active, err := s.repo.ActiveRunForTask(ctx, ct.def.Key)
	if err != nil {
		return TriggerResult{}, fmt.Errorf("schedule: 查询活跃运行记录失败: %w", err)
	}
	if active != nil {
		return TriggerResult{}, fmt.Errorf("%w: 任务 %s 的运行记录 #%d 仍在 %s",
			ErrTaskBusy, ct.def.Key, active.ID, string(active.Status()))
	}

	runID, err := s.repo.CreateManualRun(ctx, ManualRunInput{
		TaskKey:  ct.def.Key,
		TaskName: ct.def.Name,
		Queue:    "automation",
		AdminID:  adminID,
		Now:      now,
	})
	if err != nil {
		return TriggerResult{}, fmt.Errorf("schedule: 创建运行记录失败: %w", err)
	}

	if !s.executor {
		ok, ferr := s.repo.FailQueuedRun(ctx, runID, ExecutorNotWiredCause, now)
		if ferr != nil {
			return TriggerResult{}, fmt.Errorf("schedule: 收尾未接执行器的运行记录失败: %w", ferr)
		}
		if !ok {
			// 记录已被别的执行方改动（理论上不可能：刚创建、且在活跃检查之后）。
			// 不猜它的状态，回读当前值交给调用方展示。
			run, gerr := s.repo.GetRun(ctx, runID)
			if gerr != nil {
				return TriggerResult{}, fmt.Errorf("schedule: 回读运行记录失败: %w", gerr)
			}
			return TriggerResult{Run: withSanitizedError(run), Reclaimed: reclaimed}, nil
		}
	}

	run, err := s.repo.GetRun(ctx, runID)
	if err != nil {
		return TriggerResult{}, fmt.Errorf("schedule: 回读运行记录失败: %w", err)
	}
	return TriggerResult{Run: withSanitizedError(run), Reclaimed: reclaimed}, nil
}

// reclaimStale 回收该任务租约超时仍未结束的记录，返回回收条数。
func (s *Service) reclaimStale(ctx context.Context, ct *compiledTask, now time.Time) (int, error) {
	reclaimed, err := s.repo.ReclaimStale(ctx, ct.def.Key, ct.def.LeaseSeconds, now)
	if err != nil {
		return 0, fmt.Errorf("schedule: 回收陈旧运行记录失败: %w", err)
	}
	return reclaimed, nil
}

// withSanitizedError 返回一份 error 已脱敏的记录副本。
func withSanitizedError(r *RunRecord) RunRecord {
	if r == nil {
		return RunRecord{}
	}
	out := *r
	out.Error = sanitizeErrorText(out.Error)
	return out
}

// ─────────────────────────────────────────────────────────────
// 内部工具
// ─────────────────────────────────────────────────────────────

// task 按键取编译后的任务；不存在 → ErrTaskNotFound（404）。
func (s *Service) task(taskKey string) (*compiledTask, error) {
	key := strings.TrimSpace(taskKey)
	if key == "" {
		return nil, ErrTaskNotFound
	}
	ct, ok := s.byKey[key]
	if !ok {
		return nil, ErrTaskNotFound
	}
	return ct, nil
}

// LeaseSeconds 返回任务的运行租约（测试与装配期自检用）。
func (s *Service) LeaseSeconds(taskKey string) (int, bool) {
	ct, err := s.task(taskKey)
	if err != nil {
		return 0, false
	}
	return ct.def.LeaseSeconds, true
}

// TaskKeys 返回注册表里的全部任务键（有序，与列表顺序一致）。
func (s *Service) TaskKeys() []string {
	out := make([]string, len(s.tasks))
	for i := range s.tasks {
		out[i] = s.tasks[i].def.Key
	}
	return out
}

// invalidf 构造 422 业务错误。
func invalidf(format string, args ...any) *errs.Error {
	return errs.Newf(errs.CodePLTValidationFailed, format, args...)
}

// fieldError 构造字段级错误。
func fieldError(field, msg string) errs.FieldError {
	return errs.FieldError{Field: field, Message: msg}
}

// truncateRunes 按字符截断（不切坏多字节字符）。
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}
