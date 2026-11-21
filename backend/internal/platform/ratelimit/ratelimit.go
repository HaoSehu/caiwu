// Package ratelimit 提供统一限流。
//
// 设计依据：
//   - docs/API-DESIGN.md §1.3（429 + `Retry-After` 头）
//   - docs/ENGINEERING.md §2「统一限流 → platform/ratelimit」
//
// 算法：**令牌桶**。选它而非固定窗口，原因：
//   - 固定窗口在边界处允许 2× 突发（窗口末尾打进 N 个 + 下窗口开头 N 个）
//   - 令牌桶以恒定速率补充，天然限制长期平均速率，且允许受控突发
//
// 存储：内存实现（单实例）+ Redis 实现（多实例，见 Store 契约）。
// 生产多实例必须用 Redis，否则各实例独立计数，实际限额变成 N 倍。
package ratelimit

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
)

// Limit 描述一个限流策略。
type Limit struct {
	// Burst 是桶容量，即允许的最大突发请求数。
	Burst int
	// Interval 是「每隔多久补充 1 个令牌」。与 Burst 共同决定长期速率。
	Interval time.Duration
}

// 常用策略。命名与实际业务语义对应，避免散落的魔法数字。
var (
	// SiteIP 是官网匿名的 IP 级限流（API-DESIGN.md §1.7「site 匿名，IP 级限流」）。
	SiteIP = Limit{Burst: 60, Interval: time.Second}
	// ClientWrite 是用户端写接口的限流。
	ClientWrite = Limit{Burst: 20, Interval: 500 * time.Millisecond}
	// AdminWrite 是管理端写接口的限流。
	AdminWrite = Limit{Burst: 30, Interval: 300 * time.Millisecond}
	// AuthAttempt 是登录/验证码的限流（防撞库）。
	AuthAttempt = Limit{Burst: 5, Interval: 12 * time.Second}
)

// Result 是一次限流判定的结果。
type Result struct {
	// Allowed 为 false 时调用方应返回 429。
	Allowed bool
	// Remaining 是本次判定后桶内剩余令牌数。
	Remaining int
	// RetryAfter 是「建议多久后重试」：仅在 Allowed=false 时有意义。
	RetryAfter time.Duration
}

// bucket 是令牌桶状态。
type bucket struct {
	tokens   float64   // 当前令牌数（浮点以便按速率连续补充）
	lastFill time.Time // 上次补充时刻
}

// Limiter 是进程内限流器。
//
// 并发安全。多实例部署必须改用 Redis 实现，否则限额会被放大 N 倍。
type Limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	clock   func() time.Time
}

// NewLimiter 构造进程内限流器；clock 为 nil 时用 time.Now。
func NewLimiter(clock func() time.Time) *Limiter {
	if clock == nil {
		clock = time.Now
	}
	return &Limiter{buckets: map[string]*bucket{}, clock: clock}
}

// Allow 判定 key 是否放行。
//
// key 的粒度由调用方决定（IP / 用户 ID / `user:endpoint` 组合）。
func (l *Limiter) Allow(key string, lim Limit) Result {
	if lim.Burst <= 0 || lim.Interval <= 0 {
		// 配置错误：拒绝而不是放行（fail-closed），避免「配错就无限额」
		return Result{Allowed: false, Remaining: 0, RetryAfter: lim.Interval}
	}
	now := l.clock()

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: float64(lim.Burst), lastFill: now}
		l.buckets[key] = b
	} else {
		// 按经过时间补充令牌
		elapsed := now.Sub(b.lastFill)
		if elapsed > 0 {
			refill := float64(elapsed) / float64(lim.Interval)
			b.tokens = math.Min(float64(lim.Burst), b.tokens+refill)
			b.lastFill = now
		}
	}

	if b.tokens >= 1 {
		b.tokens--
		return Result{Allowed: true, Remaining: int(b.tokens)}
	}

	// 不足 1 个令牌：算出还需多久长出一个
	need := 1 - b.tokens
	wait := time.Duration(need * float64(lim.Interval))
	if wait <= 0 {
		wait = lim.Interval
	}
	return Result{Allowed: false, Remaining: 0, RetryAfter: wait}
}

// Reset 清除某个 key 的计数（测试与「成功后清零」场景用）。
func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, key)
}

// Size 返回当前跟踪的 key 数（用于诊断内存占用）。
func (l *Limiter) Size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// Store 是分布式限流的存储契约（多实例部署用）。
//
// 语义：原子地「按 elapsed 补充令牌 → 尝试扣 1 → 返回结果」。
// 必须原子（Redis 侧用 Lua），否则并发下会超发。
type Store interface {
	Take(ctx context.Context, key string, lim Limit, now time.Time) (Result, error)
}

// Distributed 是基于 Store 的限流器。
type Distributed struct {
	store Store
	clock func() time.Time
}

// NewDistributed 构造分布式限流器；store 不得为 nil。
func NewDistributed(store Store, clock func() time.Time) (*Distributed, error) {
	if store == nil {
		return nil, errors.New("ratelimit: store 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &Distributed{store: store, clock: clock}, nil
}

// Allow 判定 key 是否放行（委托给 Store，保证跨实例一致）。
func (d *Distributed) Allow(ctx context.Context, key string, lim Limit) (Result, error) {
	if lim.Burst <= 0 || lim.Interval <= 0 {
		return Result{Allowed: false, RetryAfter: lim.Interval}, nil
	}
	return d.store.Take(ctx, key, lim, d.clock())
}

// AllowChecker 是**统一限流入口**，单实例与分布式实现都满足。
//
// # 为什么需要这个接口
//
// `Limiter.Allow` 不带 ctx 与 error，`Distributed.Allow` 带。调用方
// （HTTP handler）需要在两种实现间切换而不改签名，因此引入本接口。
//
// 语义统一为「带 ctx、可能返回 error」：
//   - error 非 nil 表示**存储故障**，调用方必须 fail-closed（拒绝请求）；
//   - 内存实现永不返回 error（它没有外部依赖），但为统一契约保留该返回值。
type AllowChecker interface {
	Allow(ctx context.Context, key string, lim Limit) (Result, error)
}

// MemoryChecker 把进程内 Limiter 适配成 AllowChecker。
type MemoryChecker struct {
	l *Limiter
}

// NewMemoryChecker 构造；nil 时用默认时钟新建一个。
func NewMemoryChecker(l *Limiter) *MemoryChecker {
	if l == nil {
		l = NewLimiter(nil)
	}
	return &MemoryChecker{l: l}
}

// Allow 实现 AllowChecker（内存实现没有存储故障）。
func (m *MemoryChecker) Allow(_ context.Context, key string, lim Limit) (Result, error) {
	return m.l.Allow(key, lim), nil
}

// DistributedChecker 把 Distributed 适配成 AllowChecker。
//
// Distributed 的 Allow 签名本来就匹配，这里只做一层命名与 nil 保护。
type DistributedChecker struct {
	d *Distributed
}

// NewDistributedChecker 构造；nil 返回 error（fail-closed）。
func NewDistributedChecker(d *Distributed) (*DistributedChecker, error) {
	if d == nil {
		return nil, errors.New("ratelimit: Distributed 不能为 nil")
	}
	return &DistributedChecker{d: d}, nil
}

// Allow 实现 AllowChecker。
func (c *DistributedChecker) Allow(ctx context.Context, key string, lim Limit) (Result, error) {
	return c.d.Allow(ctx, key, lim)
}

// 编译期断言：两种实现都满足统一接口。
var (
	_ AllowChecker = (*MemoryChecker)(nil)
	_ AllowChecker = (*DistributedChecker)(nil)
)
