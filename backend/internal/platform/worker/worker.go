// Package worker 是后台任务的执行循环。
//
// # 它解决什么
//
// `platform_background_tasks` 表、认领查询（含 `FOR UPDATE SKIP LOCKED`）、
// 状态机服务全都在，但**没有任何进程去消费 pending 任务**：插件扫描/升级、
// 媒体迁移、日志清理创建后永远停在 pending，运维只能看到一条不动的记录。
//
// # 为什么是独立进程（`cmd/worker`）而不是 API 内的 goroutine
//
//   - 任务是**长操作**（备份、扫描、批量迁移），放进 API 会与请求争 CPU/连接池；
//   - 重启 API 不应中断正在执行的任务；
//   - 多实例部署时 worker 数量应与 API 实例数解耦（3 个 API + 1 个 worker 是常态）。
//
// # 租约与卡死
//
// worker 崩溃会让任务停在 running。本包不改状态机（那是 background 包的职责），
// 而是通过 `CountStaleRunningTasks` 暴露「有多少条 running 超时」，
// 由监控告警 → 运维人工处置。**不自动把 running 改回 pending**：
// 任务可能已产生副作用（备份写了一半、迁移删了源文件），自动重跑会二次执行。
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"caiwu/reconstruction/internal/platform/background"
)

// Handler 执行某一类任务。
//
// 返回值：
//   - result：写进 `result_json` 的结构（可为 nil）；
//   - error：非 nil 时任务被标记为 failed（错误文本截断后落库）。
//
// **实现必须可被 ctx 取消**：worker 关闭时要能中断正在执行的任务。
type Handler interface {
	// Kind 报告本处理器负责的任务类型。
	Kind() background.TaskKind
	// Handle 执行任务。progress 用于上报进度（0..100）。
	Handle(ctx context.Context, task *background.Task, progress func(percent uint8)) (result any, err error)
}

// Registry 是「任务类型 → 处理器」的映射。
type Registry struct {
	handlers map[background.TaskKind]Handler
}

// NewRegistry 构造空注册表。
func NewRegistry() *Registry {
	return &Registry{handlers: map[background.TaskKind]Handler{}}
}

// Register 注册处理器。重复注册同一 kind 会覆盖（便于测试替换）。
func (r *Registry) Register(h Handler) error {
	if h == nil {
		return errors.New("worker: Handler 不能为 nil")
	}
	kind := h.Kind()
	if kind == "" {
		return errors.New("worker: Handler.Kind() 不能为空")
	}
	r.handlers[kind] = h
	return nil
}

// Lookup 取处理器。
func (r *Registry) Lookup(kind background.TaskKind) (Handler, bool) {
	h, ok := r.handlers[kind]
	return h, ok
}

// Kinds 返回已注册的类型（用于启动日志）。
func (r *Registry) Kinds() []background.TaskKind {
	out := make([]background.TaskKind, 0, len(r.handlers))
	for k := range r.handlers {
		out = append(out, k)
	}
	return out
}

// TaskQueue 是 worker 需要的仓储能力（只取认领与读取，避免依赖整个 Repository）。
type TaskQueue interface {
	// ClaimNext 原子地取一条 pending 任务并改为 running；没有任务返回 (nil, nil)。
	ClaimNext(ctx context.Context, startedAt time.Time) (*background.Task, error)
	Progress(ctx context.Context, id uint64, percent uint8) error
	Complete(ctx context.Context, id uint64, result any) error
	Fail(ctx context.Context, id uint64, cause error) error
}

// Runner 是执行循环。
type Runner struct {
	queue    TaskQueue
	registry *Registry
	// pollInterval 是空闲时的轮询间隔。
	pollInterval time.Duration
	// logger 可为 nil（用 slog.Default）。
	logger *slog.Logger
}

// RunnerDeps 是构造依赖。
type RunnerDeps struct {
	Queue    TaskQueue
	Registry *Registry
	// PollInterval 是空闲轮询间隔；零值用 2 秒。
	PollInterval time.Duration
	Logger       *slog.Logger
}

// NewRunner 构造。
func NewRunner(deps RunnerDeps) (*Runner, error) {
	if deps.Queue == nil {
		return nil, errors.New("worker: TaskQueue 不能为 nil")
	}
	if deps.Registry == nil {
		return nil, errors.New("worker: Registry 不能为 nil")
	}
	interval := deps.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{queue: deps.Queue, registry: deps.Registry,
		pollInterval: interval, logger: logger}, nil
}

// Run 持续执行任务，直到 ctx 被取消。
//
// 语义：
//   - 有任务就继续取（直到取空），然后睡 pollInterval 再轮询——
//     「取到一条就睡」会让积压任务排队变慢；
//   - ctx 取消后**等待当前任务结束**再返回（不中断已开始的副作用）；
//   - 单条任务的 panic 被 recover 成 failed，不影响循环（一个坏任务
//     不该让 worker 整个退出）。
func (r *Runner) Run(ctx context.Context) {
	r.logger.Info("后台任务 worker 启动", slog.Any("kinds", r.registry.Kinds()))
	for {
		select {
		case <-ctx.Done():
			r.logger.Info("后台任务 worker 停止")
			return
		default:
		}

		ran, err := r.drainOnce(ctx)
		if err != nil {
			// 取任务失败（DB 故障）：记日志后按轮询间隔重试，不退出。
			r.logger.WarnContext(ctx, "领取后台任务失败", slog.String("error", err.Error()))
			if !sleepCtx(ctx, r.pollInterval) {
				r.logger.Info("后台任务 worker 停止")
				return
			}
			continue
		}
		if ran {
			continue // 还有任务，立刻继续取
		}
		if !sleepCtx(ctx, r.pollInterval) {
			r.logger.Info("后台任务 worker 停止")
			return
		}
	}
}

// drainOnce 取并执行至多一条任务；返回是否执行了任务。
func (r *Runner) drainOnce(ctx context.Context) (bool, error) {
	task, err := r.queue.ClaimNext(ctx, time.Now().UTC())
	if err != nil {
		return false, err
	}
	if task == nil {
		return false, nil
	}
	r.execute(ctx, task)
	return true, nil
}

// execute 执行一条任务并写终态。
func (r *Runner) execute(ctx context.Context, task *background.Task) {
	logger := r.logger.With(
		slog.Uint64("task_id", task.ID), slog.String("kind", string(task.Kind)))

	handler, ok := r.registry.Lookup(task.Kind)
	if !ok {
		// 没有处理器：标失败并说明原因。这比「留在 running 直到超时」更好——
		// 运维在任务列表里直接看到「该类型无处理器」，而不是等告警。
		r.fail(ctx, logger, task.ID,
			fmt.Errorf("worker: 没有注册处理 %q 的处理器", task.Kind))
		return
	}

	progress := func(percent uint8) {
		if err := r.queue.Progress(ctx, task.ID, percent); err != nil {
			// 进度上报失败不影响执行：它只是展示信息。
			logger.WarnContext(ctx, "上报任务进度失败", slog.String("error", err.Error()))
		}
	}

	result, herr := r.safeHandle(ctx, handler, task, progress)
	if herr != nil {
		r.fail(ctx, logger, task.ID, herr)
		return
	}
	if err := r.queue.Complete(ctx, task.ID, result); err != nil {
		// 完成写失败：任务停在 running，由卡死告警发现。不能重试——
		// 任务本身已经执行完了，重试会二次执行副作用。
		logger.ErrorContext(ctx, "任务已完成但写状态失败（需人工核对）",
			slog.String("error", err.Error()))
		return
	}
	logger.Info("后台任务完成")
}

// safeHandle 把处理器 panic 转成 error。
func (r *Runner) safeHandle(ctx context.Context, h Handler,
	task *background.Task, progress func(uint8)) (result any, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("worker: 任务执行 panic: %v", rec)
			result = nil
		}
	}()
	return h.Handle(ctx, task, progress)
}

// fail 把任务标失败（错误文本由服务层截断到列宽）。
func (r *Runner) fail(ctx context.Context, logger *slog.Logger, id uint64, cause error) {
	if err := r.queue.Fail(ctx, id, cause); err != nil {
		logger.ErrorContext(ctx, "写入任务失败状态失败", slog.String("error", err.Error()))
		return
	}
	logger.Warn("后台任务失败", slog.String("error", cause.Error()))
}

// sleepCtx 睡 d，期间可被 ctx 取消（返回 false 表示被取消）。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// PayloadAs 把任务 payload 解到 v。
//
// 放这里而不是让每个 handler 自己 json.Unmarshal：错误信息会更一致，
// 且能统一处理「payload 为空」这种（空 payload 视为「无参数」）。
func PayloadAs(task *background.Task, v any) error {
	if len(task.Payload) == 0 {
		return nil // 无参数：保持零值
	}
	if err := json.Unmarshal(task.Payload, v); err != nil {
		return fmt.Errorf("worker: 解析任务参数失败: %w", err)
	}
	return nil
}
