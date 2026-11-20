package adapter

// billing 域账单级锁的实现（C-BIL-008）。
//
// # 为什么需要真实实现
//
// `billing.LockManager` 是**并发控制**，不是可选优化：同一账单的
// 「读账单 → 查询 pending → 插入支付单」「读累计退款 → 写入退款单」都必须
// 串行。没有锁时两个并发请求会各自读到相同快照，于是：
//   - 支付：插入两张待支付单，用户被两次跳转收银台；
//   - 退款：各自通过上限校验 → 超退。
//
// # 两种实现与选择依据
//
// 1. **进程内锁（默认）**：零依赖、本地可跑通。代价是**仅单实例有效**——
//    多实例部署时每个进程各持一把锁，串行化失效。
// 2. **Redis 锁（多实例）**：`SET key token NX PX ttl` + Lua 释放
//    （比较 token 再删），保证跨进程互斥；另加一层「自动续期」避免业务超过
//    TTL 后锁被他人取得。
//
// 装配层**必须**按部署形态选择：prod 多实例下用进程内锁等于没锁。
// `NewBillingLock` 因此要求调用方显式传入 `*redis.Client`（可为 nil 表示
// 单实例），而不是悄悄回退。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/billing"
)

// billingLockTTL 是单次持锁的租约上限。
//
// 取 30 秒：账单级临界区只做「几次读写 + 一次网关预下单」，正常远小于此；
// 取太长会让崩溃进程留下的锁长时间堵住同一账单，取太短则业务超时后可能被
// 他人取得（续期机制兜住后者，但不能完全消除）。
const billingLockTTL = 30 * time.Second

// billingLockRenewInterval 是续期间隔（TTL 的 1/3，留两次续期余量）。
const billingLockRenewInterval = billingLockTTL / 3

// billingLockWaitTimeout 是等待他人释放锁的总时长。
//
// 同一账单的支付请求本就该很快结束；等待超过 10 秒说明前一个持有者已经卡住，
// 此时**必须失败**而不是无限期阻塞（否则连接池会被排队请求占满）。
const billingLockWaitTimeout = 10 * time.Second

// billingLockRetryInterval 是抢锁失败后的重试间隔。
const billingLockRetryInterval = 20 * time.Millisecond

var (
	// ErrBillingLockBusy 表示等待锁超时（同一账单正被其他请求处理）。
	ErrBillingLockBusy = errors.New("adapter: 账单锁等待超时（同一账单正被处理）")

	// ErrBillingLockLost 表示持锁期间租约丢失（Redis 不可达或超时未续期）。
	//
	// **必须让业务失败**：锁丢失后其它实例可能已进入同一账单的临界区，
	// 继续提交会破坏串行化前提。
	ErrBillingLockLost = errors.New("adapter: 账单锁租约丢失")
)

// ─────────────────────────────────────────────────────────────
// 进程内实现
// ─────────────────────────────────────────────────────────────

// MemoryBillingLock 是**仅单实例可用**的账单锁。
//
// 用带缓冲的 channel 实现互斥 + 按 ctx 超时等待：相比 sync.Mutex 可以
// 响应请求取消（用户在浏览器里关掉页面时不必继续排队）。
type MemoryBillingLock struct {
	mu    sync.Mutex
	locks map[uint64]chan struct{}
}

// NewMemoryBillingLock 构造进程内锁。
func NewMemoryBillingLock() *MemoryBillingLock {
	return &MemoryBillingLock{locks: map[uint64]chan struct{}{}}
}

// 编译期断言。
var _ billing.LockManager = (*MemoryBillingLock)(nil)

// WithInvoiceLock 在持有账单锁时执行 fn。
//
// 锁按 invoiceID 惰性创建；同一 ID 的并发调用串行。**不回收** map 里的
// channel：删除一个仍被等待者持有的 channel 会让后来者拿到一把全新的锁，
// 与新持有者之间失去互斥——条目数等于「历史上出现过的账单数」，可接受。
func (m *MemoryBillingLock) WithInvoiceLock(ctx context.Context, invoiceID uint64, fn func(context.Context) error) error {
	if fn == nil {
		return errors.New("adapter: 账单锁的回调不能为 nil")
	}
	ch := m.chanFor(invoiceID)
	select {
	case ch <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("%w: 等待被取消: %w", ErrBillingLockBusy, ctx.Err())
	}
	defer func() { <-ch }()
	return fn(ctx)
}

// chanFor 取（或创建）指定账单的互斥 channel。
func (m *MemoryBillingLock) chanFor(invoiceID uint64) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.locks[invoiceID]
	if !ok {
		// 缓冲 1：channel 本身充当「已持有」标志，不需要额外状态。
		ch = make(chan struct{}, 1)
		m.locks[invoiceID] = ch
	}
	return ch
}

// ─────────────────────────────────────────────────────────────
// Redis 实现
// ─────────────────────────────────────────────────────────────

// releaseBillingLockScript 只在 token 匹配时删除，避免「A 超时 → B 拿到锁 →
// A 的释放删掉 B 的锁」。比较与删除必须原子（单脚本）。
var releaseBillingLockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

// renewBillingLockScript 同理：只有仍持有 token 才续期。
var renewBillingLockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0
`)

// RedisBillingLock 是跨实例的账单锁。
type RedisBillingLock struct {
	c *redis.Client
}

// NewRedisBillingLock 构造 Redis 账单锁；nil 客户端直接拒绝。
func NewRedisBillingLock(c *redis.Client) (*RedisBillingLock, error) {
	if c == nil {
		return nil, errors.New("adapter: Redis 客户端不能为 nil")
	}
	return &RedisBillingLock{c: c}, nil
}

// 编译期断言。
var _ billing.LockManager = (*RedisBillingLock)(nil)

// WithInvoiceLock 抢锁 → 执行 → 释放。
//
// 失败语义：
//   - 等锁超时（billingLockWaitTimeout）→ ErrBillingLockBusy（业务层按 409 处理）；
//   - 持锁期间租约丢失 → 回调结束后返回 ErrBillingLockLost（**即使回调成功**），
//     因为串行化前提已被破坏，结果不可信。
func (l *RedisBillingLock) WithInvoiceLock(ctx context.Context, invoiceID uint64, fn func(context.Context) error) error {
	if fn == nil {
		return errors.New("adapter: 账单锁的回调不能为 nil")
	}
	token, err := newBillingLockToken()
	if err != nil {
		return err
	}
	key := billingLockKey(invoiceID)

	waitCtx, cancel := context.WithTimeout(ctx, billingLockWaitTimeout)
	defer cancel()
	if err := l.acquire(waitCtx, key, token); err != nil {
		return err
	}

	// 续期协程：业务超过 TTL 时把租约续到当前时刻之后。
	// lost 只在「续期发现 token 已不匹配」或「续期报错」时被关闭，
	// 用于把「锁丢了」这一事实回传给调用方。
	lost := make(chan struct{})
	stop := make(chan struct{})
	renewDone := make(chan struct{})
	go l.renewLoop(ctx, key, token, lost, stop, renewDone)

	fnErr := fn(ctx)

	close(stop)
	<-renewDone

	// 释放：即使续期已判定丢失也要尝试（token 不匹配时脚本是空操作）。
	if rerr := l.release(ctx, key, token); rerr != nil {
		// 释放失败不影响互斥性（TTL 会兜住），但要让调用方知道
		// 「这把锁可能被别人持有一段时间」。
		return errors.Join(fnErr, fmt.Errorf("adapter: 释放账单锁失败（将由 TTL 自动过期）: %w", rerr))
	}

	select {
	case <-lost:
		// 回调可能在锁已丢失的情况下完成了写入——这正是必须报错的原因：
		// 调用方（资金路径）应把本次结果视为不可信并走对账/重试。
		return errors.Join(fnErr, ErrBillingLockLost)
	default:
	}
	return fnErr
}

// acquire 在 waitCtx 内重试抢锁，直到成功、超时或 ctx 取消。
func (l *RedisBillingLock) acquire(ctx context.Context, key, token string) error {
	for {
		ok, err := l.c.SetNX(ctx, key, token, billingLockTTL).Result()
		if err != nil {
			// Redis 故障：不能当成「拿不到锁就继续」，必须失败。
			return fmt.Errorf("adapter: 获取账单锁失败: %w", err)
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return ErrBillingLockBusy
			}
			return fmt.Errorf("%w: 等待被取消: %w", ErrBillingLockBusy, ctx.Err())
		// 用 Timer 而不是 Ticker：每次重试独立计时，避免慢 Redis 下
		// ticker 积压唤醒。
		case <-time.After(billingLockRetryInterval):
		}
	}
}

// renewLoop 周期性续期，直到 stop 关闭或判定丢失。
func (l *RedisBillingLock) renewLoop(ctx context.Context, key, token string, lost, stop, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(billingLockRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			// 续期必须活到回调结束，即使调用方 ctx 已被取消
			// （取消往往正是业务提前返回，锁仍需正常释放/续期）。
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), billingLockRenewInterval)
			res, err := renewBillingLockScript.Run(rctx, l.c, []string{key}, token,
				billingLockTTL.Milliseconds()).Int64()
			cancel()
			if err != nil || res == 0 {
				// 续期失败或 token 不匹配：锁已经不属于我们。
				// 关闭 lost 让主流程在回调结束后报错；本协程随即退出。
				close(lost)
				return
			}
		}
	}
}

// release 按 token 删除锁。
func (l *RedisBillingLock) release(ctx context.Context, key, token string) error {
	// 释放用独立 ctx：调用方 ctx 可能已取消，但锁仍应被尽快释放
	// （否则同一账单要白等 TTL）。
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_, err := releaseBillingLockScript.Run(rctx, l.c, []string{key}, token).Result()
	if err != nil {
		return err
	}
	return nil
}

// billingLockKey 是账单锁的 Redis 键。
//
// 命名带业务前缀与版本段：同一 Redis 实例被多个系统共用时，
// 键空间冲突会让两个系统的锁互相阻塞。
func billingLockKey(invoiceID uint64) string {
	return fmt.Sprintf("billing:lock:invoice:v1:%d", invoiceID)
}

// newBillingLockToken 生成锁持有者令牌（释放/续期时校验）。
func newBillingLockToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("adapter: 生成账单锁令牌失败（熵源不可用）: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
