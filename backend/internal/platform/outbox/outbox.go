// Package outbox 实现事务性发件箱（Transactional Outbox）。
//
// # 解决什么问题
//
// 跨域副作用（如「退款成功后回收权益」）没法放进同一个数据库事务——
// 权益在别的域、甚至别的服务。于是出现两种失败姿态：
//
//	A. 先做副作用再写本地记录：写本地失败 → 副作用已发生但无记录（幽灵操作）
//	B. 先写本地记录再做副作用：副作用失败 → 有记录但没生效（静默丢失）
//
// Outbox 消除这个二选一：**本地记录与 outbox 事件在同一事务内提交**，
// 副作用由投递器在事务外异步执行。事务提交 = 事件一定存在；
// 投递失败可重试；重试耗尽可由人工介入（事件不会丢）。
//
// # 不变式
//
//  1. **写 outbox 必须与业务变更在同一事务**（否则等于没做）
//  2. **投递必须幂等**（消费方按事件 ID 去重）
//  3. **投递失败不删除事件**（保留证据，供人工排查）
//  4. 事件按创建顺序投递（同一聚合的事件不能乱序）
//
// # 本包不负责什么
//
//   - 不定义事件类型（在 `platform/contract`）
//   - 不实现具体的消费端（各域自己实现 Handler）
//   - 不做跨库事务（只负责「本地事务 + 异步投递」这一段）
package outbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/contract"
)

// Status 是事件投递状态。
type Status string

const (
	// StatusPending 待投递
	StatusPending Status = "pending"
	// StatusProcessing 已被投递器取走、尚未回报终态（租约态）。
	//
	// 必须有这个状态：没有它，「取走」与「投递成功」之间的实例崩溃会让
	// 事件永久停在 pending 并被其它实例重复取走（或在取走期间被误判为未投递）。
	// 租约过期后允许被重新取走——投递器至少一次，消费方按事件 ID 去重。
	StatusProcessing Status = "processing"
	// StatusDelivered 已投递
	StatusDelivered Status = "delivered"
	// StatusFailed 投递失败（可重试）
	StatusFailed Status = "failed"
	// StatusDead 重试耗尽，需人工介入
	//
	// **必须存在**：没有这个状态，失败事件会永远在 pending/failed 之间循环，
	// 既不会被投递也不会被发现。
	StatusDead Status = "dead"
)

// Valid 报告状态是否合法。
func (s Status) Valid() bool {
	switch s {
	case StatusPending, StatusProcessing, StatusDelivered, StatusFailed, StatusDead:
		return true
	}
	return false
}

// Record 是 outbox 里的一条事件记录。
type Record struct {
	Event contract.Event
	// Status 是投递状态
	Status Status
	// Attempts 是已尝试投递次数
	Attempts int32
	// LastError 是最近一次失败原因（成功时为空）
	LastError string
	// NextAttemptAt 是下次重试时刻（退避）
	NextAttemptAt time.Time
	CreatedAt     time.Time
}

// Store 是 outbox 的持久化契约。
type Store interface {
	// Append **必须在调用方的业务事务内执行**。
	//
	// 这是整个模式的核心约束：`Append` 一旦脱离业务事务，
	// outbox 就退化成「另一个可能失败的写入」，模式失效。
	// 实现方应检查 ctx 是否处于事务中，不在事务中应返回错误（fail-closed）。
	Append(ctx context.Context, ev contract.Event) error

	// ClaimPending 原子地取出一批待投递事件并标记为「投递中」。
	//
	// 多实例部署时，同一事件只能被一个实例取到（用 `FOR UPDATE SKIP LOCKED`
	// 或等效机制）。这也是为什么不用「先查后改」两步。
	ClaimPending(ctx context.Context, limit int32) ([]Record, error)

	// MarkDelivered 标记投递成功。
	MarkDelivered(ctx context.Context, eventID string) error

	// MarkFailed 记录一次失败。
	//
	// attempts 达到上限时应转为 dead（由实现方判断，本包只给策略）。
	MarkFailed(ctx context.Context, eventID string, cause error, nextAttemptAt time.Time) error

	// MarkDead 标记为需人工介入。
	MarkDead(ctx context.Context, eventID string, cause error) error
}

// Handler 处理一种事件类型。
//
// **必须幂等**：同一事件可能被投递多次（至少一次语义）。
// 实现方应按 `event.ID` 去重。
type Handler interface {
	// EventType 返回本 Handler 处理的事件类型（如 `invoice.paid`）
	EventType() string
	// Handle 处理事件。
	//
	// 返回错误 → 事件会被重试（退避）或最终转 dead。
	Handle(ctx context.Context, ev contract.Event) error
}

// Dispatcher 是投递器。
type Dispatcher struct {
	store    Store
	handlers map[string]Handler
	// maxAttempts 是重试上限，达到后转 dead
	maxAttempts int32
	clock       func() time.Time
	// backoff 给定失败次数返回下次重试的延迟
	backoff func(attempts int32) time.Duration
}

// DispatcherConfig 配置投递器。
type DispatcherConfig struct {
	MaxAttempts int32
	Clock       func() time.Time
	Backoff     func(attempts int32) time.Duration
}

// DefaultMaxAttempts 是默认重试上限。
//
// 取 10：配合指数退避约覆盖 24 小时，足以跨越常见的临时故障窗口。
const DefaultMaxAttempts int32 = 10

// NewDispatcher 构造投递器。
//
// **handlers 不得为空**：没有消费者的投递器只会把事件堆积到 dead。
// 这是刻意的 fail-fast——启动时就该发现配置错误，而不是等事件堆积。
func NewDispatcher(store Store, handlers []Handler, cfg DispatcherConfig) (*Dispatcher, error) {
	if store == nil {
		return nil, errors.New("outbox: Store 不能为 nil")
	}
	if len(handlers) == 0 {
		return nil, errors.New("outbox: 至少需要一个 Handler（否则事件只会堆积到 dead）")
	}
	m := make(map[string]Handler, len(handlers))
	for _, h := range handlers {
		if h == nil {
			return nil, errors.New("outbox: Handler 不能为 nil")
		}
		t := h.EventType()
		if t == "" {
			return nil, errors.New("outbox: Handler 的 EventType 不能为空")
		}
		if _, dup := m[t]; dup {
			// 同类型多个 Handler 会产生「谁先投递」的歧义，明确拒绝
			return nil, fmt.Errorf("outbox: 事件类型 %q 注册了多个 Handler", t)
		}
		m[t] = h
	}

	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	backoff := cfg.Backoff
	if backoff == nil {
		backoff = defaultBackoff
	}
	return &Dispatcher{
		store: store, handlers: m,
		maxAttempts: maxAttempts, clock: clock, backoff: backoff,
	}, nil
}

// defaultBackoff 是默认的指数退避：1s, 2s, 4s … 上限 10 分钟。
//
// 上限很重要：不设上限会让重试间隔涨到几天，事件事实上不再被投递。
func defaultBackoff(attempts int32) time.Duration {
	const maxDelay = 10 * time.Minute
	// attempts 从 1 开始，2^(attempts-1) 秒
	shift := attempts - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 10 { // 2^10 秒 ≈ 17 分钟，已超上限
		return maxDelay
	}
	// shift 已在前面限定在 [0,10]，用 uint 转换不会溢出，
	// 但 gosec 看不到这个前提。改用查表避免转换：
	// 2^0..2^10 秒，与 1<<shift 等价。
	backoffSeconds := [...]int{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024}
	if int(shift) >= len(backoffSeconds) {
		return maxDelay
	}
	d := time.Duration(backoffSeconds[int(shift)]) * time.Second
	if d > maxDelay {
		d = maxDelay
	}
	return d
}

// Result 是一次投递循环的结果。
type Result struct {
	// Claimed 本次取到的事件数
	Claimed int
	// Delivered 投递成功数
	Delivered int
	// Failed 投递失败但可重试的数量
	Failed int
	// Dead 转为需人工介入的数量
	Dead int
	// Skipped 没有对应 Handler 的数量
	Skipped int
}

// DispatchOnce 执行一次投递循环（取一批 → 逐条投递 → 更新状态）。
//
// **不做无限循环**：调用方（scheduler）按自己的节奏反复调用。
// 这样投递失败不会阻塞进程，也便于测试。
func (d *Dispatcher) DispatchOnce(ctx context.Context, limit int32) (*Result, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	records, err := d.store.ClaimPending(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: 取待投递事件失败: %w", err)
	}
	res := &Result{Claimed: len(records)}

	for i := range records {
		rec := &records[i]
		if cerr := ctx.Err(); cerr != nil {
			// 上下文取消：剩余事件保持「投递中」状态，下次会被重新取到
			// （实现方应保证 ClaimPending 的租约有超时）
			return res, cerr
		}

		h, ok := d.handlers[rec.Event.Type]
		if !ok {
			// 没有消费者的类型：不算失败，但要计数并告警
			// （配置遗漏的信号，不能静默忽略）
			res.Skipped++
			if err := d.store.MarkFailed(ctx, rec.Event.ID,
				fmt.Errorf("no handler registered for event type %q", rec.Event.Type),
				d.clock().Add(d.backoff(rec.Attempts+1))); err != nil {
				return res, fmt.Errorf("outbox: 标记未处理事件失败: %w", err)
			}
			continue
		}

		herr := h.Handle(ctx, rec.Event)
		if herr == nil {
			if err := d.store.MarkDelivered(ctx, rec.Event.ID); err != nil {
				return res, fmt.Errorf("outbox: 标记投递成功失败: %w", err)
			}
			res.Delivered++
			continue
		}

		// 失败：判断是否已耗尽重试
		nextAttempts := rec.Attempts + 1
		if nextAttempts >= d.maxAttempts {
			if err := d.store.MarkDead(ctx, rec.Event.ID, herr); err != nil {
				return res, fmt.Errorf("outbox: 标记 dead 失败: %w", err)
			}
			res.Dead++
			continue
		}
		if err := d.store.MarkFailed(ctx, rec.Event.ID, herr,
			d.clock().Add(d.backoff(nextAttempts))); err != nil {
			return res, fmt.Errorf("outbox: 标记失败状态失败: %w", err)
		}
		res.Failed++
	}
	return res, nil
}
