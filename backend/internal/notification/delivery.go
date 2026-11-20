package notification

// 投递任务的用例层：事务 Outbox 入队、租约领取、结果落定、过期回收。
//
// # 为什么「入队」要幂等，而不是「重复入队时去重」
//
// 发布方在业务事务里调用 Enqueue（C-NTF-002：投递任务与业务写入同事务落库）。
// 业务事务可能因为上游回滚、重试、或者消息被重复消费而执行多次，因此
// Enqueue 必须把「已经入过队」当成**正常结果**返回，而不是错误——
// 否则调用方要么吞掉错误（丢业务事务），要么把可重试的重复当成故障。
// 去重键有两层：`(recipient_id, channel)` 唯一（同一接收人同一渠道只一条任务）
// 与 `request_key` 唯一（同一发送请求重试不变）。适配器必须同时依赖两个唯一键，
// 服务层不假设是哪一层命中了冲突。
//
// # 为什么领取与状态迁移分在两层
//
// 「选一条到期任务并把它标成 processing」必须是**单条 SQL 的原子操作**
// （`UPDATE ... WHERE status='pending' AND next_attempt_at<=? ... LIMIT 1`，
// 或 `SELECT ... FOR UPDATE SKIP LOCKED` + 更新）。把这段放进 service 会让
// 两个 worker 同时读到同一条 pending 行，各自租约成功，同一条消息发两次。
// 因此原子性由投递仓储契约保证（ClaimDue），本层只负责入参校验、
// 状态机调用以及与尝试日志的配对。
//
// # 为什么结果落定要带 lease_key
//
// 租约是栅栏：worker A 领了任务后卡住（GC/网络），租约过期被回收，
// worker B 重新领取并发货成功；随后 A 醒来把结果写成 failed，
// 用户就会被通知两次。Save 带 expectedLeaseKey，适配器用
// `WHERE id=? AND lease_key=?` 做条件更新，命中 0 行即 ErrLeaseLost。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// LeaseExpiredCode 是租约过期回收时写入的安全错误编码。
//
// 用固定常量而不是拼接时间：按错误编码聚合告警时不会因为时间戳不同
// 而把同一类故障拆成上万条。
const LeaseExpiredCode = "worker_lease_expired"

// 默认重试参数。
//
// 上限 5 次是有意的保守值：通知不是资金操作，多次重试的边际收益很低，
// 而每次重试都可能产生渠道费用。退避 1 分钟起步、封顶 1 小时，
// 意味着最坏情况一条消息在 1+2+4+8 分钟内被尝试 5 次，
// 一小时内必然收敛到终态，不会在队列里堆积。
const (
	DefaultMaxAttempts = 5
	DefaultRetryBase   = time.Minute
	DefaultRetryMax    = time.Hour
)

// ErrDeliveryNotFound 表示投递任务不存在。
var ErrDeliveryNotFound = errors.New("notification: 投递任务不存在")

// ErrNoDueDelivery 表示当前没有可领取的到期投递。
//
// 用哨兵而不是业务错误：调度器每轮都会拿到它，这不是异常，
// 用业务错误码会让监控把「队列空」统计成故障。
var ErrNoDueDelivery = errors.New("notification: 没有到期的投递任务")

// ErrLeaseLost 表示当前 worker 已不再持有租约（过期被回收或被他人领取）。
//
// 迟到的结果必须丢弃——这正是栅栏要防的场景。
var ErrLeaseLost = errors.New("notification: 租约已失效，结果被拒绝")

// ErrDeliveryExists 表示同一接收人同一渠道的投递已存在（非错误，供调用方分支）。
var ErrDeliveryExists = errors.New("notification: 投递任务已存在")

// Clock 提供当前时间（UTC）。
//
// 时间必须可注入：租约与退避的正确性完全依赖时间的推进，
// 用 time.Now 会让「租约过期回收」的单测只能靠 sleep。
type Clock interface {
	Now() time.Time
}

// ClockFunc 把函数适配成 Clock。
type ClockFunc func() time.Time

// Now 实现 Clock。
func (f ClockFunc) Now() time.Time { return f() }

// RetryPolicy 是失败重试策略。
//
// 零值不可用：NewDeliveryService 会拒绝非法策略。设计成显式结构
// 而不是「三个可选参数」，是为了让调用方在 `cmd/` 里集中看到并确认
// 重试上限——无限重试的破坏性远比多写一行配置大。
type RetryPolicy struct {
	// MaxAttempts 是最大领取次数（含第一次），必须 ≥ 1。
	MaxAttempts uint32
	// Base 是第一次失败后的等待时长。
	Base time.Duration
	// Max 是退避封顶。
	Max time.Duration
}

// DefaultRetryPolicy 返回默认策略。
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts: DefaultMaxAttempts,
		Base:        DefaultRetryBase,
		Max:         DefaultRetryMax,
	}
}

// Validate 校验策略。
func (p RetryPolicy) Validate() error {
	if p.MaxAttempts == 0 {
		return errs.New(errs.CodePLTValidationFailed, "重试上限必须 ≥ 1")
	}
	if p.Base <= 0 {
		return errs.New(errs.CodePLTValidationFailed, "重试退避 base 必须为正")
	}
	if p.Max < p.Base {
		return errs.New(errs.CodePLTValidationFailed, "重试退避 max 必须 ≥ base")
	}
	return nil
}

// DeliveryRepository 是投递任务的持久化契约。
//
// # 适配器必须满足的语义
//
//  1. **CreateIfAbsent 不修改已存在行**。命中 `(recipient_id, channel)` 或
//     `request_key` 唯一键时应返回已有行并置 created=false。**绝不能**把
//     已存在行的状态重置为 pending：已 delivered 的通知被「复活」会重复发送，
//     已 failed 的通知被复活会突破重试上限。
//  2. **ClaimDue 必须原子**。返回一条已写入租约、状态为 processing 的行，
//     或在同事务内完成「选行 + 置 processing + 写 attempts 尝试日志」。
//     并发调用不得返回同一条任务。无到期任务时返回 ErrNoDueDelivery。
//  3. **Save 必须做租约条件更新**（`WHERE id=? AND lease_key=?`），
//     0 行受影响返回 ErrLeaseLost。直接按主键覆盖会破坏栅栏。
//  4. 尝试日志按 `(delivery_id, attempt_no)` 唯一；Closing 一次尝试必须
//     条件更新 `WHERE status='processing'`，否则重复上报会篡改审计事实。
type DeliveryRepository interface {
	// CreateIfAbsent 幂等入队。
	CreateIfAbsent(ctx context.Context, d *Delivery) (created bool, existing *Delivery, err error)
	// Load 按主键读取；不存在返回 ErrDeliveryNotFound。
	Load(ctx context.Context, id uint64) (*Delivery, error)
	// ClaimDue 原子领取一条到期任务，并在同一事务写入 processing 尝试日志。
	ClaimDue(ctx context.Context, leaseKey string, now time.Time, ttl time.Duration) (*Delivery, error)
	// Save 以 leaseKey 为栅栏保存任务。
	Save(ctx context.Context, d *Delivery, leaseKey string) error
	// CloseAttempt 关闭指定 (delivery_id, attempt_no) 的尝试日志。
	CloseAttempt(ctx context.Context, l *AttemptLog) error
	// ListExpiredLeases 扫描 status=processing 且 lease_until<=now 的任务。
	// limit 封顶单轮回收量，避免一次性锁住大量行拖慢在线写入。
	ListExpiredLeases(ctx context.Context, now time.Time, limit uint32) ([]*Delivery, error)
}

// EnqueueInput 是入队参数。
type EnqueueInput struct {
	// RecipientID 是「消息-接收人」行 ID（不是用户 ID）。
	RecipientID uint64
	// RequestKey 是固定请求 UUID；重试必须复用同一个值。
	RequestKey string
	Channel    Channel
	// ChannelName 是通道名称快照（通道配置改名后历史仍可读）。
	ChannelName string
	// PayloadEncrypted 是收件地址与渲染结果的密文；本域不解析。
	PayloadEncrypted string
}

// EnqueueResult 是入队结果。
type EnqueueResult struct {
	Delivery *Delivery
	// Created 为 false 表示命中了既有投递（幂等命中，不是失败）。
	Created bool
}

// Completion 是一次结果落定的输出。
type Completion struct {
	Delivery *Delivery
	// Retry 表示失败后退回 pending、等待下一轮领取。
	Retry bool
}

// Outcome 是 worker 上报的一次尝试结果。
type Outcome struct {
	// Status 是尝试结果：success / failed / unknown。
	Status AttemptStatus
	// Final 仅 Status=success 时使用，必须是 accepted 或 delivered。
	Final DeliveryStatus
	// ErrorCode 是安全错误编码；failed/unknown 必填。
	ErrorCode string
	// DurationMS 是本次发送耗时（毫秒）。
	DurationMS uint32
	// Retryable 仅 Status=failed 时使用：false 表示不可重试，直接 failed 终态。
	Retryable bool
}

// DeliveryService 是投递用例层。
type DeliveryService struct {
	repo   DeliveryRepository
	clock  Clock
	policy RetryPolicy
}

// NewDeliveryService 构造投递服务。
//
// **fail-closed**：仓储、时钟缺失或策略非法时拒绝构造。时钟缺失在这里不是
// 「用 time.Now 兜底」能解决的问题——租约与退避一旦与可注入时钟不一致，
// 单测与生产行为就会分叉，而租约错判会直接导致重复发送。
func NewDeliveryService(repo DeliveryRepository, clock Clock, policy RetryPolicy) (*DeliveryService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"notification: DeliveryRepository 不能为 nil（服务装配缺失）")
	}
	if clock == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"notification: Clock 不能为 nil（租约与退避必须使用可注入时钟）")
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	return &DeliveryService{repo: repo, clock: clock, policy: policy}, nil
}

// Enqueue 幂等入队。
//
// 已存在时返回 created=false 与既有行，且**不改动既有行**（见仓储契约）。
// 调用方据此可以安全地在业务事务重试中重复调用。
func (s *DeliveryService) Enqueue(ctx context.Context, in EnqueueInput) (*EnqueueResult, error) {
	if s == nil || s.repo == nil || s.clock == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"notification: DeliveryService 未初始化（必须用 NewDeliveryService 构造）")
	}
	if in.RecipientID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "投递接收对象 ID 不能为 0")
	}
	if !validUUID36(in.RequestKey) {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"request_key 必须是 36 位 UUID，实际 %q", in.RequestKey)
	}
	if !in.Channel.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "投递渠道非法：%q", in.Channel)
	}
	if len(in.ChannelName) > maxChannelNameLen {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "通道名称不超过 %d 字", maxChannelNameLen)
	}
	if in.PayloadEncrypted == "" {
		return nil, errs.New(errs.CodePLTValidationFailed, "投递归载荷密文不能为空")
	}
	now := s.clock.Now()
	d := &Delivery{
		RecipientID:      in.RecipientID,
		RequestKey:       in.RequestKey,
		Channel:          in.Channel,
		ChannelName:      in.ChannelName,
		PayloadEncrypted: in.PayloadEncrypted,
		Status:           DeliveryPending,
		// 立即到期：首次投递不应再等一个退避周期。
		NextAttemptAt: now,
		QueueAfter:    now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	created, existing, err := s.repo.CreateIfAbsent(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("notification: 投递入队失败: %w", err)
	}
	if !created {
		if existing == nil {
			// 契约要求命中时返回既有行；返回 nil 说明适配器实现有缺陷。
			// 这里不能伪造一行返回——那会让调用方以错误的 ID 继续流程。
			return nil, errs.New(errs.CodeNTFDeliveryFailed,
				"投递入队幂等命中但仓储未返回既有行（实现缺陷）")
		}
		return &EnqueueResult{Delivery: existing, Created: false}, nil
	}
	return &EnqueueResult{Delivery: d, Created: true}, nil
}

// Claim 领取一条到期投递。
//
// 无到期任务返回 ErrNoDueDelivery（调度器据此空闲等待，不记故障）。
func (s *DeliveryService) Claim(ctx context.Context, leaseKey string, ttl time.Duration) (*Delivery, error) {
	if s == nil || s.repo == nil || s.clock == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"notification: DeliveryService 未初始化（必须用 NewDeliveryService 构造）")
	}
	if err := validateLeaseKey(leaseKey); err != nil {
		return nil, err
	}
	if ttl <= 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "租约时长必须为正")
	}
	d, err := s.repo.ClaimDue(ctx, leaseKey, s.clock.Now(), ttl)
	if err != nil {
		if errors.Is(err, ErrNoDueDelivery) {
			return nil, ErrNoDueDelivery
		}
		return nil, fmt.Errorf("notification: 领取投递失败: %w", err)
	}
	if d == nil {
		return nil, ErrNoDueDelivery
	}
	// 防御适配器漏写租约：以未持有租约的行继续投递会让栅栏失效。
	if d.Status != DeliveryProcessing || d.LeaseKey != leaseKey || d.LeaseUntil == nil {
		return nil, errs.New(errs.CodeNTFDeliveryFailed,
			"领取投递返回了不一致的状态（适配器未按契约写入租约）")
	}
	return d, nil
}

// Complete 落定一次尝试结果。
//
// status=success → accepted/delivered 终态；
// status=failed  → 可重试则回到 pending（受策略上限约束），否则 failed 终态；
// status=unknown → unknown 终态（不自动重发）。
//
// 无论结果如何，都先以 lease_key 栅栏保存任务、再关闭尝试日志：
// 顺序反了会出现「日志显示成功、任务仍是 processing」的悬空窗口，
// 排障时会误判为 worker 崩溃。
func (s *DeliveryService) Complete(
	ctx context.Context,
	deliveryID uint64,
	leaseKey string,
	out Outcome,
) (*Completion, error) {
	if s == nil || s.repo == nil || s.clock == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"notification: DeliveryService 未初始化（必须用 NewDeliveryService 构造）")
	}
	if deliveryID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "投递 ID 不能为 0")
	}
	if err := validateLeaseKey(leaseKey); err != nil {
		return nil, err
	}
	d, err := s.repo.Load(ctx, deliveryID)
	if err != nil {
		if errors.Is(err, ErrDeliveryNotFound) {
			return nil, errs.Newf(errs.CodePLTNotFound, "投递 %d 不存在", deliveryID)
		}
		return nil, fmt.Errorf("notification: 读取投递失败: %w", err)
	}
	// 先做栅栏判断，避免对已被回收的任务做任何状态迁移。
	if d.LeaseKey != leaseKey {
		return nil, ErrLeaseLost
	}
	// 结果与其附带的错误码必须自洽：success 带错误码时必须在**写库前**拒绝。
	// 否则任务已保存为 delivered、尝试日志却因校验失败而消失，
	// 留下一个「成功但没有审计行」的洞，事后无法解释。
	if out.Status == AttemptSuccess && out.ErrorCode != "" {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"成功的尝试不应携带错误编码 %q", out.ErrorCode)
	}
	now := s.clock.Now()
	var (
		retry      bool
		attemptRes AttemptStatus
	)
	switch out.Status {
	case AttemptSuccess:
		if err := d.FinishSuccess(out.Final, now); err != nil {
			return nil, err
		}
		attemptRes = AttemptSuccess
	case AttemptFailed:
		if !out.Retryable {
			if err := d.FailPermanently(out.ErrorCode, now); err != nil {
				return nil, err
			}
			attemptRes = AttemptFailed
			break
		}
		var ferr error
		retry, ferr = d.FinishFailure(out.ErrorCode, now,
			s.policy.MaxAttempts, s.policy.Base, s.policy.Max)
		if ferr != nil {
			return nil, ferr
		}
		attemptRes = AttemptFailed
	case AttemptUnknown:
		if err := d.MarkUnknown(out.ErrorCode, now); err != nil {
			return nil, err
		}
		attemptRes = AttemptUnknown
	case AttemptProcessing:
		// processing 是「尝试进行中」的内部状态，worker 不可能把它作为结果上报。
		return nil, errs.New(errs.CodePLTValidationFailed,
			"不能把尝试结果上报为 processing（该状态由领取动作写入）")
	default:
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"非法的尝试结果 %q（只允许 success/failed/unknown）", out.Status)
	}
	if err := s.repo.Save(ctx, d, leaseKey); err != nil {
		if errors.Is(err, ErrLeaseLost) {
			return nil, ErrLeaseLost
		}
		return nil, fmt.Errorf("notification: 保存投递结果失败: %w", err)
	}
	// 尝试日志关闭失败不回滚任务状态：任务状态是发送事实，日志是审计补充。
	// 但必须把错误带回给调用方，否则「日志缺失」会长期无人发现。
	attempt := &AttemptLog{
		DeliveryID: deliveryID,
		AttemptNo:  d.Attempts,
		Status:     attemptRes,
		ErrorCode:  out.ErrorCode,
		DurationMS: out.DurationMS,
		CreatedAt:  now,
	}
	finished := now
	attempt.FinishedAt = &finished
	if err := attempt.Validate(); err != nil {
		return nil, err
	}
	if err := s.repo.CloseAttempt(ctx, attempt); err != nil {
		return nil, fmt.Errorf("notification: 投递结果已保存但关闭尝试日志失败（审计缺口）: %w", err)
	}
	return &Completion{Delivery: d, Retry: retry}, nil
}

// RecoverExpired 回收过期租约。
//
// 每轮最多回收 limit 条：回收会改写多行，无上限会让一次扫描的长事务
// 阻塞在线投递写入。返回实际回收（迁移了状态）的条数。
func (s *DeliveryService) RecoverExpired(ctx context.Context, limit uint32) (int, error) {
	if s == nil || s.repo == nil || s.clock == nil {
		return 0, errs.New(errs.CodePLTInternal,
			"notification: DeliveryService 未初始化（必须用 NewDeliveryService 构造）")
	}
	if limit == 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, "回收批量上限必须 ≥ 1")
	}
	now := s.clock.Now()
	expired, err := s.repo.ListExpiredLeases(ctx, now, limit)
	if err != nil {
		return 0, fmt.Errorf("notification: 扫描过期租约失败: %w", err)
	}
	recovered := 0
	for _, d := range expired {
		if d == nil {
			continue
		}
		leaseKey := d.LeaseKey
		if _, rerr := d.RecoverExpiredLease(now,
			s.policy.MaxAttempts, s.policy.Base, s.policy.Max); rerr != nil {
			// 单行异常不阻断整批：一条形状不对的行会让整个回收轮次停摆，
			// 积压的租约最终会让所有 worker 都不敢领取。
			// 这里的错误不上抛，交由任务状态与日志暴露（下一轮仍会看到它）。
			continue
		}
		if serr := s.repo.Save(ctx, d, leaseKey); serr != nil {
			// 回收竞态（别人先回收了）不是故障：跳过即可。
			continue
		}
		attempt := &AttemptLog{
			DeliveryID: d.ID,
			AttemptNo:  d.Attempts,
			Status:     AttemptFailed,
			ErrorCode:  LeaseExpiredCode,
			CreatedAt:  now,
		}
		finished := now
		attempt.FinishedAt = &finished
		if aerr := attempt.Validate(); aerr != nil {
			continue
		}
		if cerr := s.repo.CloseAttempt(ctx, attempt); cerr != nil {
			continue
		}
		// 是否退回 pending 由 RecoverExpiredLease 依据重试预算决定；
		// 计数只用于观测，流程无需区分（下一轮调度自然按状态扫描）。
		recovered++
	}
	return recovered, nil
}
