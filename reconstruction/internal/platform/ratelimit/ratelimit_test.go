package ratelimit

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestBurstThenBlock 覆盖令牌桶的基本行为：突发用完后进入限流。
func TestBurstThenBlock(t *testing.T) {
	clk := newFakeClock()
	l := NewLimiter(clk.Now)
	lim := Limit{Burst: 3, Interval: time.Second}

	for i := 1; i <= 3; i++ {
		r := l.Allow("k", lim)
		if !r.Allowed {
			t.Fatalf("第 %d 次应放行", i)
		}
	}
	r := l.Allow("k", lim)
	if r.Allowed {
		t.Fatal("第 4 次应被限流")
	}
	if r.RetryAfter <= 0 {
		t.Error("限流时必须给出 RetryAfter")
	}
}

// TestRefill 覆盖「按间隔补充 1 个令牌」。
func TestRefill(t *testing.T) {
	clk := newFakeClock()
	l := NewLimiter(clk.Now)
	lim := Limit{Burst: 2, Interval: time.Second}

	l.Allow("k", lim)
	l.Allow("k", lim)
	if r := l.Allow("k", lim); r.Allowed {
		t.Fatal("应被限流")
	}

	clk.Advance(time.Second)
	if r := l.Allow("k", lim); !r.Allowed {
		t.Fatal("补充 1 个令牌后应放行")
	}
	if r := l.Allow("k", lim); r.Allowed {
		t.Fatal("只补充了 1 个，第二次应被限流")
	}
}

// TestRefillCappedAtBurst 令牌补充不得超过桶容量。
func TestRefillCappedAtBurst(t *testing.T) {
	clk := newFakeClock()
	l := NewLimiter(clk.Now)
	lim := Limit{Burst: 2, Interval: time.Second}

	l.Allow("k", lim)
	clk.Advance(time.Hour) // 远超容量
	// 只能放行 2 次（容量上限），第 3 次应被限
	if r := l.Allow("k", lim); !r.Allowed {
		t.Fatal("第 1 次应放行")
	}
	if r := l.Allow("k", lim); !r.Allowed {
		t.Fatal("第 2 次应放行")
	}
	if r := l.Allow("k", lim); r.Allowed {
		t.Fatal("容量已满，第 3 次应被限流（补充不得超过 Burst）")
	}
}

// TestKeysAreIndependent 不同 key 的计数互不影响。
func TestKeysAreIndependent(t *testing.T) {
	clk := newFakeClock()
	l := NewLimiter(clk.Now)
	lim := Limit{Burst: 1, Interval: time.Second}

	if r := l.Allow("a", lim); !r.Allowed {
		t.Fatal("a 第 1 次应放行")
	}
	if r := l.Allow("a", lim); r.Allowed {
		t.Fatal("a 第 2 次应被限")
	}
	if r := l.Allow("b", lim); !r.Allowed {
		t.Fatal("b 不应受 a 影响")
	}
}

// TestInvalidLimitFailsClosed 配置错误时必须拒绝，不能放行。
func TestInvalidLimitFailsClosed(t *testing.T) {
	l := NewLimiter(nil)
	for _, lim := range []Limit{{Burst: 0, Interval: time.Second}, {Burst: 10, Interval: 0}} {
		if r := l.Allow("k", lim); r.Allowed {
			t.Errorf("非法配置 %+v 应 fail-closed（拒绝），实际放行", lim)
		}
	}
}

// TestReset 覆盖清零。
func TestReset(t *testing.T) {
	clk := newFakeClock()
	l := NewLimiter(clk.Now)
	lim := Limit{Burst: 1, Interval: time.Hour}
	l.Allow("k", lim)
	if r := l.Allow("k", lim); r.Allowed {
		t.Fatal("应被限流")
	}
	l.Reset("k")
	if r := l.Allow("k", lim); !r.Allowed {
		t.Fatal("Reset 后应恢复")
	}
}

// TestRetryAfterIsReasonable 限流时 RetryAfter 不得超过补充间隔。
func TestRetryAfterIsReasonable(t *testing.T) {
	clk := newFakeClock()
	l := NewLimiter(clk.Now)
	lim := Limit{Burst: 1, Interval: 2 * time.Second}
	l.Allow("k", lim)
	r := l.Allow("k", lim)
	if r.Allowed {
		t.Fatal("应限流")
	}
	if r.RetryAfter <= 0 || r.RetryAfter > lim.Interval {
		t.Fatalf("RetryAfter = %v，应在 (0, %v] 内", r.RetryAfter, lim.Interval)
	}
}

// TestLimiterConcurrent 并发下总放行数不得超过 Burst。
func TestLimiterConcurrent(t *testing.T) {
	l := NewLimiter(nil) // 真实时钟
	lim := Limit{Burst: 50, Interval: time.Hour}

	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := l.Allow("k", lim); r.Allowed {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed > lim.Burst {
		t.Fatalf("放行 %d 次，超过容量 %d（并发下超发）", allowed, lim.Burst)
	}
}

// TestSize 覆盖诊断接口。
func TestSize(t *testing.T) {
	l := NewLimiter(nil)
	lim := Limit{Burst: 1, Interval: time.Second}
	l.Allow("a", lim)
	l.Allow("b", lim)
	if got := l.Size(); got != 2 {
		t.Fatalf("Size = %d，期望 2", got)
	}
}

// TestDistributedDelegates 分布式实现必须委托给 Store（保证跨实例一致）。
func TestDistributedDelegates(t *testing.T) {
	st := &fakeStore{}
	d, err := NewDistributed(st, newFakeClock().Now)
	if err != nil {
		t.Fatal(err)
	}
	lim := Limit{Burst: 1, Interval: time.Second}
	r, err := d.Allow(context.Background(), "k", lim)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Allowed {
		t.Fatal("Store 说放行就应放行")
	}
	if st.calls != 1 {
		t.Fatalf("Store 被调用 %d 次，期望 1", st.calls)
	}
}

// TestDistributedRejectsNilStore nil store 必须报错（不能静默降级为不限流）。
func TestDistributedRejectsNilStore(t *testing.T) {
	if _, err := NewDistributed(nil, nil); err == nil {
		t.Fatal("nil store 应报错")
	}
}

// TestDistributedInvalidLimitFailClosed 非法配置在分布式路径也要 fail-closed。
func TestDistributedInvalidLimitFailClosed(t *testing.T) {
	d, derr := NewDistributed(&fakeStore{}, nil)
	if derr != nil {
		t.Fatalf("NewDistributed: %v", derr)
	}
	r, err := d.Allow(context.Background(), "k", Limit{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Allowed {
		t.Fatal("非法配置应拒绝")
	}
}

type fakeStore struct {
	calls int
	err   error
}

func (f *fakeStore) Take(_ context.Context, _ string, _ Limit, _ time.Time) (Result, error) {
	f.calls++
	if f.err != nil {
		return Result{}, f.err
	}
	return Result{Allowed: true}, nil
}

// TestDistributedPropagatesStoreError 存储故障必须向上暴露，不能当成放行。
func TestDistributedPropagatesStoreError(t *testing.T) {
	d, derr := NewDistributed(&fakeStore{err: errors.New("redis down")}, nil)
	if derr != nil {
		t.Fatalf("NewDistributed: %v", derr)
	}
	if _, err := d.Allow(context.Background(), "k", Limit{Burst: 1, Interval: time.Second}); err == nil {
		t.Fatal("存储故障应向上返回")
	}
}
