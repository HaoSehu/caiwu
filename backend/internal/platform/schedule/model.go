package schedule

// Package schedule 提供管理端「定时任务（automation）」域的只读视图与手动触发用例。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET  /api/v1/admin/schedules                     adminListSchedules
//	POST /api/v1/admin/schedules/{id}/trigger        adminTriggerSchedule
//	GET  /api/v1/admin/schedules/{id}/runs           adminListScheduleRuns
//
// # 任务清单从哪来（本包最重要的一条事实）
//
// 新库**没有**「定时任务定义」表：`db/migrations/` 里只有执行侧的三张表
//
//	platform_schedule_ticks       心跳
//	platform_schedule_task_runs   每次执行一行（状态、attempt、耗时、错误）
//	platform_schedule_run_logs    旧版执行日志
//
// 任务「有哪些、叫什么、按什么周期跑」在旧系统里同样不在数据库，而在代码的
// 注册表（`app/Services/Automation/Heartbeat/Providers/CoreScheduledTaskProvider.php`
// 的 19 个任务 + 插件/旧 Hook/上游三个 Provider）。因此本包照此实现：
// **任务清单是代码常量**（见 registry.go 的 CoreTasks），运行历史来自
// `platform_schedule_task_runs`。
//
// 这条选择有三个直接后果，必须知道：
//
//  1. `{id}` 是**任务键**（`service-auto-renew` 这类字符串），不是自增主键。
//     契约把路径参数声明为 `ResourceId`（「整数以字符串表示」），这里刻意
//     不遵守：给代码常量编一套自增 id 会在注册表增删时漂移，而且数据库里
//     没有任何一列能存它。旧管理端同样是按任务键触发（`?task=<key>`）。
//  2. `source` 恒为 `core`。`plugin` / `legacy_hook` 两类需要插件注册表与
//     旧 Hook 扫描器，Go 侧都还没有——把它们伪造成 core 之外的来源，
//     只会让运维以为插件任务已经在跑。
//  3. **没有「暂停」存储**。契约的 `paused` 状态在旧系统也没有对应字段
//     （任务停跑靠下线代码或关开关）。本包不对它做任何推断：
//     `?status=paused` 恒返回空页，而不是把「不允许人工触发」的任务伪装成暂停。
//
// # 执行器未接入（本批的真实状态，必须如实反映）
//
// Go 侧没有任何调度进程（`docs/QUEUE.md` 的 BLOCKED 条目已记录「Go 侧无
// scheduler」）。因此 `Trigger` 创建运行记录后**立即把它标记为失败**，
// 原因写明「执行器未接入」：
//
//	Create(queued) → Fail("执行器未接入…") → 返回终态
//
// 与 `internal/platform/database` 的桩执行器同一口径，理由也相同：
//
//   - **不能留 queued**：没有 worker 会认领它，而 `Trigger` 的「已有排队/运行中
//     记录则 409」会因此把该任务锁死到租约超时（默认十几分钟），表现为
//     「点了没反应，过一会儿才能再点」；
//   - **不能假装成功**：没有执行却返回 succeeded，运维会以为自动化在跑；
//   - **留痕可查**：失败记录留在台账里，把「点了没反应」变成「历史上明确
//     记录过：执行器未接入」。
//
// 执行器接入后，装配层把 `ServiceDeps.ExecutorWired` 置真即可让 Trigger
// 保留 queued（并在响应里以 `running` 呈现）——**但那时必须补一把分布式锁**，
// 见 service.go 的 Trigger 注释。
//
// # 与契约枚举的对齐（状态归一化）
//
// 台账的状态是六态闭集（000041 的 `ck_task_run_status`）：
//
//	queued / running / success / failed / skipped / cancelled
//
// 契约的 `ScheduleRun.status` 只有四态：running / succeeded / failed / skipped。
// 归一化表见 NormalizeRunStatus：未登记的状态一律降级为 `failed`（fail-closed，
// 未知状态不得显示成「正常」），`cancelled` 归到 `skipped`（未执行即终止，
// 与「跳过」同义，归成 failed 会把「人为取消」显示成「执行失败」）。
//
// # 不得写入 / 不得返回的内容
//
// 台账的 `summary`（JSON）与 `error_msg` 可能包含内部参数。契约没有 summary
// 字段，本包**不选不返**；`error_msg` 返回前过 `audit.Redact` 并截断——
// 失败原因常带「哪个用户的哪个号码」，原文下发等于泄露 PII。

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 领域哨兵错误。
//
// 用哨兵而不是业务错误码：它们是**状态机与资源存在性**判断，HTTP 层要按
// 404 / 409 分别翻译；errs 里没有「定时任务」专有码（本批边界不含 errs 改动）。
var (
	// ErrTaskNotFound 表示任务键不在注册表内（404）。
	ErrTaskNotFound = errors.New("schedule: 定时任务不存在")
	// ErrTaskBusy 表示该任务已有排队或运行中的记录，拒绝重复触发（409）。
	ErrTaskBusy = errors.New("schedule: 该任务已有排队或运行中的记录")
	// ErrManualTriggerDisabled 表示该任务不允许人工触发（409）。
	ErrManualTriggerDisabled = errors.New("schedule: 该任务不允许人工触发")
	// ErrSettingsUnavailable 表示平台设置表不可读（通常是没有跑完迁移）。
	//
	// 它**不是**故障而是部署状态：调用方按「全部走默认周期」降级，
	// 而不是让整个任务页 500（那会连带隐藏本来可用的运行历史）。
	ErrSettingsUnavailable = errors.New("schedule: 平台设置表不可用")
)

// ExecutorNotWiredCause 是桩执行器写进运行记录的失败原因。
//
// 必须是**可行动的**一句话：运维看到它应当知道「不是坏了，是还没接」，
// 以及接上之后可以重试。与 `database.ExecutorNotWiredCause` 同一口径。
const ExecutorNotWiredCause = "调度执行器未接入：Go 侧尚无调度进程与队列 worker，" +
	"人工触发只登记运行记录，不会真正执行任务；执行器接入后重新触发即可"

// 任务来源（契约 ScheduleTask.source 的闭集）。
type TaskSource string

const (
	// SourceCore 系统内置任务（本包注册表全部是这一类）。
	SourceCore TaskSource = "core"
	// SourcePlugin 插件声明的任务（需要插件注册表，Go 侧尚未实现）。
	SourcePlugin TaskSource = "plugin"
	// SourceLegacyHook 旧 Hook 扫描出的任务（Go 侧尚未实现）。
	SourceLegacyHook TaskSource = "legacy_hook"
)

// Valid 报告来源是否在契约闭集内。
func (s TaskSource) Valid() bool {
	switch s {
	case SourceCore, SourcePlugin, SourceLegacyHook:
		return true
	default:
		return false
	}
}

// TaskStatus 是任务健康状态（契约 ScheduleTask.status 的闭集）。
//
// 本包的推导规则（Hygiene 见 service.go 的 taskStatus）：
//
//	healthy  最近没有连续失败
//	failing  末尾连续失败 ≥ 1 次
//	paused   **恒不产生**：新库没有暂停存储，见包注释第 3 条
type TaskStatus string

const (
	// StatusHealthy 健康。
	StatusHealthy TaskStatus = "healthy"
	// StatusFailing 连续失败中。
	StatusFailing TaskStatus = "failing"
	// StatusPaused 已暂停（当前无数据来源）。
	StatusPaused TaskStatus = "paused"
)

// Valid 报告任务状态是否在契约闭集内。
func (s TaskStatus) Valid() bool {
	switch s {
	case StatusHealthy, StatusFailing, StatusPaused:
		return true
	default:
		return false
	}
}

// RunStatus 是**对外**的运行状态（契约 ScheduleRun.status 的闭集）。
type RunStatus string

const (
	// RunRunning 排队中或执行中（契约没有 queued，归到 running）。
	RunRunning RunStatus = "running"
	// RunSucceeded 成功（台账里叫 success）。
	RunSucceeded RunStatus = "succeeded"
	// RunFailed 失败。
	RunFailed RunStatus = "failed"
	// RunSkipped 未执行（台账 skipped / cancelled）。
	RunSkipped RunStatus = "skipped"
)

// Valid 报告运行状态是否在契约闭集内。
func (s RunStatus) Valid() bool {
	switch s {
	case RunRunning, RunSucceeded, RunFailed, RunSkipped:
		return true
	default:
		return false
	}
}

// 台账（platform_schedule_task_runs.status）的六态闭集。
const (
	// dbRunQueued 已入队，等待 worker。
	dbRunQueued = "queued"
	// dbRunRunning 执行中。
	dbRunRunning = "running"
	// dbRunSuccess 成功。
	dbRunSuccess = "success"
	// dbRunFailed 失败。
	dbRunFailed = "failed"
	// dbRunSkipped 不满足条件而跳过。
	dbRunSkipped = "skipped"
	// dbRunCancelled 未执行即终止。
	dbRunCancelled = "cancelled"
)

// NormalizeRunStatus 把台账状态归一为契约四态。
//
// 未登记的值一律 `failed`：把未知状态显示成 running / succeeded，会让运维
// 以为任务还在正常跑（或已经跑成功），而真正的问题（升级后新增状态、手工
// 改库写错）就此被掩盖。调用方不需要 warn 日志：原始值随行一起保留在
// `RunRecord.RawStatus`，排障时可直接查库。
func NormalizeRunStatus(raw string) RunStatus {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case dbRunQueued, dbRunRunning:
		return RunRunning
	case dbRunSuccess:
		return RunSucceeded
	case dbRunSkipped, dbRunCancelled:
		return RunSkipped
	case dbRunFailed:
		return RunFailed
	default:
		return RunFailed
	}
}

// DBRunStatusesFor 返回归一状态对应的台账状态集合，用于列表筛选。
//
// 筛选必须按**归一后的语义**匹配：契约的 `?status=running` 期望看到的是
// 「没结束的任务」，而台账把它们拆成 queued / running 两行状态；
// 只按字面 `status='running'` 查会漏掉所有还在排队的记录。
//
// `failed` 只匹配字面 failed：未登记的脏状态虽然对外显示为 failed，
// 但它们在 SQL 里无法用白名单表达（写 `NOT IN (...)` 会把新增的合法状态
// 也一起捞进来），因此不在筛选范围内——这是一条已记录的差异。
func DBRunStatusesFor(s RunStatus) []string {
	switch s {
	case RunRunning:
		return []string{dbRunQueued, dbRunRunning}
	case RunSucceeded:
		return []string{dbRunSuccess}
	case RunSkipped:
		return []string{dbRunSkipped, dbRunCancelled}
	case RunFailed:
		return []string{dbRunFailed}
	default:
		return nil
	}
}

// ParseRunStatusFilter 解析 `?status=` 筛选值；空串表示不筛选。
//
// 非法值返回 422 而不是静默忽略：忽略会让调用方以为筛选生效了
// （例如把 `?status=succeed` 的拼写错误当成「全部」）。
func ParseRunStatusFilter(raw string) (RunStatus, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	s := RunStatus(v)
	if !s.Valid() {
		return "", errs.Newf(errs.CodePLTValidationFailed, "status 只能是 running / succeeded / failed / skipped").
			WithFields(errs.FieldError{Field: "status", Message: "不支持的状态值: " + v})
	}
	return s, nil
}

// ParseTaskStatusFilter 解析任务列表的 `?status=`；空串表示不筛选。
func ParseTaskStatusFilter(raw string) (TaskStatus, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	s := TaskStatus(v)
	if !s.Valid() {
		return "", errs.Newf(errs.CodePLTValidationFailed, "status 只能是 healthy / failing / paused").
			WithFields(errs.FieldError{Field: "status", Message: "不支持的状态值: " + v})
	}
	return s, nil
}

// ─────────────────────────────────────────────────────────────
// 触发器
// ─────────────────────────────────────────────────────────────

// TriggerSpec 是注册表里的**未编译**触发声明。
//
// 分两步（声明 → 编译）的原因：注册表是包级常量，编译失败不能让进程
// 在 init 里 panic（那样装配层拿不到可读的错误），而应当在 `NewService`
// 里返回错误，由装配层把「注册表写错了」报成明确的启动失败。
type TriggerSpec struct {
	// Cron 是 5 段 cron 表达式（分 时 日 月 周），与 EveryTicks 二选一。
	Cron string
	// EveryTicks 是「每 N 个 15 分钟心跳槽位触发一次」；0 表示不是心跳触发。
	//
	// 为什么保留心跳语义而不是一律翻译成 cron：旧系统的 `EveryTicks(4)`
	// 按**绝对槽位序号**取模（`TickSlot::globalNumber`），相位由纪元决定，
	// 不是「每小时第 0 分钟」。翻译成 cron 会改变相位，属于静默行为变化。
	EveryTicks int
	// Offset 是心跳触发的相位偏移（旧 `EveryTicks(int $interval, int $offset)`）。
	Offset int
}

// TaskDefinition 是注册表里的一条任务。
type TaskDefinition struct {
	// Key 是任务键，同时作为对外 `id` 与 `code`。
	Key string
	// Name 是人类可读名称（旧系统 title）。
	Name string
	// Category 是分组（不进契约，仅用于注册表自检与排障）。
	Category string
	// Description 是说明（不进契约）。
	Description string
	// Source 是来源，见 TaskSource。
	Source TaskSource
	// Triggers 至少一条；为空视为注册表错误。
	Triggers []TriggerSpec
	// LeaseSeconds 是运行租约：超过该时长仍未结束的 queued/running 记录
	// 视为陈旧并回收为 failed（对应旧系统 `lockTtlSeconds`）。
	LeaseSeconds int
	// ManualTriggerable 报告是否允许人工触发。
	//
	// 旧系统里 `log-archive` 为 false（归档必须走 crontab，避免管理端点一次
	// 请求触发小时级 IO）。本包沿用该语义。
	ManualTriggerable bool
}

// 注册表的自检边界。
const (
	// maxTaskKeyLen 与台账列宽 `task_key VARCHAR(120)` 一致。
	maxTaskKeyLen = 120
	// minLeaseSeconds 是租约下限（1 分钟）：更短的租约会把正常执行误判为陈旧。
	minLeaseSeconds = 60
	// maxEveryTicks 是心跳间隔上限（96 = 24 小时）。
	//
	// 上限存在的理由：展示用的 cron 串由「扫描 7 天槽位」推导（见 cron.go），
	// 间隔超过一天时 7 天窗口不再覆盖完整周期，推导会给出错误的表达式。
	maxEveryTicks = 96
)

// ─────────────────────────────────────────────────────────────
// 运行记录
// ─────────────────────────────────────────────────────────────

// RunRecord 是台账 `platform_schedule_task_runs` 的一行（已按列裁剪）。
type RunRecord struct {
	// ID 是运行记录主键。
	ID uint64
	// TaskKey 是任务键。
	TaskKey string
	// RawStatus 是台账原始状态（六态闭集，可能被改库写脏）。
	RawStatus string
	// Attempt 是第几次尝试（台账 CHECK 保证 ≥ 1）。
	Attempt int
	// DurationMS 是耗时毫秒；未结束为 nil。
	DurationMS *int64
	// Error 是失败原因（已脱敏、已截断；成功时为空）。
	Error string
	// QueuedAt / StartedAt / FinishedAt 是生命周期时刻，未到达的为 nil。
	QueuedAt   *time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
	// CreatedAt 是入账时刻（台账列非空）。
	CreatedAt time.Time
}

// Status 返回归一后的对外状态。
func (r *RunRecord) Status() RunStatus {
	if r == nil {
		return RunFailed
	}
	return NormalizeRunStatus(r.RawStatus)
}

// RunView 是契约 `ScheduleRun` 的对外形状。
//
// 字段与契约逐字对齐：id / task_id / status / started_at 必填；
// attempt / duration_ms / error / finished_at 可选。可空字段用指针且**不带
// omitempty**——客户端拿到的永远是显式 `null`，而不是缺字段（缺字段会让
// 「没失败」与「还没跑完」在解析层混为一谈）。
type RunView struct {
	ID         string     `json:"id"`
	TaskID     string     `json:"task_id"`
	Status     string     `json:"status"`
	Attempt    int        `json:"attempt"`
	DurationMS *int64     `json:"duration_ms"`
	Error      *string    `json:"error"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

// View 把台账行映射为对外 DTO。
//
// `started_at` 在契约里是必填，但台账允许为 NULL（还没被 worker 认领）。
// 回退顺序 started_at → queued_at → created_at：三者都是「这条运行进入系统
// 的时刻」，选第一个非空的即最接近真实的开始时间。**不伪造 now()**：
// 那会让一条从未启动的记录看起来「刚刚开始跑」。
//
// 所有时刻统一转 UTC：数据库按 UTC 存储（DSN `loc=UTC`），响应若带本地
// 时区偏移，前端按浏览器时区再渲染一次就会多减/多加一个时区。
func (r *RunRecord) View() RunView {
	if r == nil {
		return RunView{}
	}
	started := r.CreatedAt
	switch {
	case r.StartedAt != nil:
		started = *r.StartedAt
	case r.QueuedAt != nil:
		started = *r.QueuedAt
	}
	var errText *string
	if r.Error != "" {
		s := r.Error
		errText = &s
	}
	var finished *time.Time
	if r.FinishedAt != nil {
		u := r.FinishedAt.UTC()
		finished = &u
	}
	return RunView{
		ID:         strconv.FormatUint(r.ID, 10),
		TaskID:     r.TaskKey,
		Status:     string(r.Status()),
		Attempt:    r.Attempt,
		DurationMS: r.DurationMS,
		Error:      errText,
		StartedAt:  started.UTC(),
		FinishedAt: finished,
	}
}

// LastRunStatus 把最近一次运行归一成契约 `last_run_status` 的枚举。
func LastRunStatus(r *RunRecord) *RunStatus {
	if r == nil {
		return nil
	}
	s := r.Status()
	return &s
}

// ─────────────────────────────────────────────────────────────
// 任务视图
// ─────────────────────────────────────────────────────────────

// TaskView 是契约 `ScheduleTask` 的对外形状。
//
// `Cron` 与 `ConsecutiveFailures` 虽为可选字段也**始终输出**：它们由注册表
// 与台账直接得出，省略只会让客户端多写一套默认值逻辑。
// `LastRunAt` / `LastRunStatus` / `NextRunAt` 显式为 `null`（从未运行 /
// 没有下一次）。
type TaskView struct {
	ID                  string     `json:"id"`
	Code                string     `json:"code"`
	Name                string     `json:"name"`
	Cron                string     `json:"cron"`
	Status              string     `json:"status"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastRunAt           *time.Time `json:"last_run_at"`
	LastRunStatus       *string    `json:"last_run_status"`
	NextRunAt           *time.Time `json:"next_run_at"`
	Source              string     `json:"source"`
}

// ─────────────────────────────────────────────────────────────
// 仓储契约
// ─────────────────────────────────────────────────────────────

// ManualRunInput 是一条人工触发运行记录的写入参数。
type ManualRunInput struct {
	// TaskKey / TaskName 来自注册表。
	TaskKey  string
	TaskName string
	// Queue 是任务队列名（旧系统默认 automation）。
	Queue string
	// AdminID 是触发者（写进 summary 供追溯，不进响应）。
	AdminID uint64
	// Now 是入账时刻（由用例层注入，便于测试）。
	Now time.Time
}

// Repository 是台账的持久化契约，由 `cmd/adapter` 实现。
//
// 所有方法的上限/偏移都由调用方校验过（limit 1..100，offset ≥ 0），
// 实现只负责执行；返回的 `RunRecord` 必须只含 `RunRecord` 声明的列
// （**不得**选 summary，见包注释「不得返回的内容」）。
type Repository interface {
	// LastRunIDs 返回每个任务的最近一条运行记录 id（无记录的任务不出现在 map 里）。
	LastRunIDs(ctx context.Context) (map[string]uint64, error)
	// RunsByIDs 按 id 批量取运行记录（用于补全最近一次的详情）。
	// ids 为空时返回空切片，不得报错。
	RunsByIDs(ctx context.Context, ids []uint64) ([]RunRecord, error)
	// ConsecutiveFailures 返回每个任务「末尾连续失败」的次数。
	ConsecutiveFailures(ctx context.Context) (map[string]int, error)
	// ListRunsForTask 按任务键分页取运行记录，按 id 倒序。
	// dbStatuses 为空表示不筛状态。
	ListRunsForTask(ctx context.Context, taskKey string, dbStatuses []string, limit, offset int) ([]RunRecord, error)
	// CountRunsForTask 统计条数，WHERE 必须与 ListRunsForTask 逐字一致。
	CountRunsForTask(ctx context.Context, taskKey string, dbStatuses []string) (int, error)
	// ActiveRunForTask 返回该任务未结束（queued / running）的最新一条记录；
	// 没有则返回 nil。
	ActiveRunForTask(ctx context.Context, taskKey string) (*RunRecord, error)
	// ReclaimStale 把该任务租约超时仍未结束的记录收敛为 failed，返回回收条数。
	// 影响 0 行是正常情况（没有陈旧记录），不得报错。
	ReclaimStale(ctx context.Context, taskKey string, leaseSeconds int, now time.Time) (int, error)
	// AutomationSettings 读取某个分组下的全部平台设置（item_key → item_value）。
	//
	// 表不存在（尚未迁移）时**必须**返回 ErrSettingsUnavailable，而不是空 map：
	// 空 map 与「表存在但一条配置都没有」在本域都要走默认值，但后者是正常状态、
	// 前者说明部署不完整，值得在日志里区分（调用方目前都按默认值降级）。
	AutomationSettings(ctx context.Context, groupKey string) (map[string]string, error)
	// CreateManualRun 插入一条 queued 的人工触发记录，返回新行 id。
	CreateManualRun(ctx context.Context, in ManualRunInput) (uint64, error)
	// FailQueuedRun 把一条 queued 记录推进到 failed（CAS：仅当仍为 queued）。
	// 返回是否影响了 1 行；0 行表示记录已被别的执行方改动（调用方按冲突处理）。
	FailQueuedRun(ctx context.Context, runID uint64, cause string, now time.Time) (bool, error)
	// GetRun 按 id 取一条记录；不存在返回 ErrTaskNotFound（调用方已保证 id 来自本域）。
	GetRun(ctx context.Context, id uint64) (*RunRecord, error)
}
