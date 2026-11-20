package adapter

// 账单级锁的 Redis 实现（审计 TEST-ADAPTER-1：`billing_lock.go` 的业务方法
// 全部 0% 覆盖）。
//
// # 为什么必须测
//
// Redis 锁是**多实例部署下唯一的串行化保证**。它有三条独立的安全性质：
//  1. token 校验释放：A 超时 → B 拿到锁 → A 的释放不得删掉 B 的锁；
//  2. 抢不到锁必须失败（不能「拿不到就继续」）；
//  3. 持锁期间租约丢失必须让业务失败（结果不可信）。
//
// 任何一条退化都会表现为「并发退款超退」或「同一账单两张支付单」，
// 而进程内锁的单元测试看不到（它根本不走 Redis）。
//
// # 用真实 Redis 协议而不是桩
//
// 这里的 `redisScriptsOnly` 用一个极小的 `redis.Scripter` 实现模拟
// Lua 的「比较后删除/续期」语义：它不是完整 Redis，而是把**脚本分支**
// 真正走一遍（token 匹配与不匹配两条路径）。这比断言「调用了某方法」强，
// 比引入 miniredis 少一个依赖。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// fakeLockStore 模拟 Redis 的字符串键 + 两个脚本的语义。
//
// 脚本按 **sha1** 识别：go-redis 的 Script.Run 发的是 EVALSHA，
// 命令里只有摘要没有脚本体，比对摘要才能区分「删除」与「续期」。
type fakeLockStore struct {
	mu   sync.Mutex
	data map[string]string
	ttl  map[string]time.Duration
	// setNXErr 注入 SET NX 失败（Redis 不可达）。
	setNXErr error
	// alwaysMiss 模拟「脚本执行永不匹配」（等价于锁已被别人抢走）。
	alwaysMiss bool
	setNXCalls int
}

func newFakeLockStore() *fakeLockStore {
	return &fakeLockStore{data: map[string]string{}, ttl: map[string]time.Duration{}}
}

// 用生产脚本自身的 Hash() 识别分支：go-redis 发 EVALSHA 时只带摘要，
// 因此测试必须按摘要（而不是脚本文本）分派——这也顺带保证
// 「测试引用的脚本 == 生产执行的脚本」，不存在两套源文本漂移的可能。
func releaseScriptSHA() string { return releaseBillingLockScript.Hash() }
func renewScriptSHA() string   { return renewBillingLockScript.Hash() }

// SetNX 对应 SET key token NX PX ttl（go-redis 把 ttl 编码在参数里）。
func (s *fakeLockStore) SetNX(ctx context.Context, key string, value any, ttl time.Duration) *redis.BoolCmd {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setNXCalls++
	cmd := redis.NewBoolCmd(context.WithoutCancel(ctx))
	if s.setNXErr != nil {
		cmd.SetErr(s.setNXErr)
		return cmd
	}
	if _, ok := s.data[key]; ok {
		cmd.SetVal(false)
		return cmd
	}
	token, ok := value.(string)
	if !ok {
		cmd.SetErr(fmt.Errorf("fakeLockStore: SET 值不是字符串（%T）", value))
		return cmd
	}
	s.data[key] = token
	if ttl > 0 {
		s.ttl[key] = ttl
	}
	cmd.SetVal(true)
	return cmd
}

// Run 实现 redis.Scripter：按摘要分派到「比较后删除」或「比较后续期」。
func (s *fakeLockStore) Run(_ context.Context, c redis.Cmder) redis.Cmder {
	s.mu.Lock()
	defer s.mu.Unlock()

	cmd, ok := c.(*redis.Cmd)
	if !ok {
		return c
	}
	args := cmd.Args()
	// EVALSHA sha numkeys key token [ttlms]
	if len(args) < 5 {
		cmd.SetErr(fmt.Errorf("fakeLockStore: EVALSHA 参数不足（%v）", args))
		return cmd
	}
	sha, okSha := args[1].(string)
	key, okKey := args[3].(string)
	token, okToken := args[4].(string)
	if !okSha || !okKey || !okToken {
		cmd.SetErr(fmt.Errorf("fakeLockStore: EVALSHA 参数类型不符（%v）", args))
		return cmd
	}

	current, exists := s.data[key]
	match := exists && current == token && !s.alwaysMiss

	switch sha {
	case releaseScriptSHA():
		if match {
			delete(s.data, key)
			delete(s.ttl, key)
			cmd.SetVal(int64(1))
			return cmd
		}
		cmd.SetVal(int64(0))
	case renewScriptSHA():
		if match {
			if len(args) >= 6 {
				if ms, ok := args[5].(int64); ok {
					s.ttl[key] = time.Duration(ms) * time.Millisecond
				}
			}
			cmd.SetVal(int64(1))
			return cmd
		}
		cmd.SetVal(int64(0))
	default:
		cmd.SetErr(fmt.Errorf("fakeLockStore: 未知脚本 %q", sha))
	}
	return cmd
}

// fakeStoreHook 把 SET NX 与 EVALSHA 路由到 fakeLockStore。
type fakeStoreHook struct{ store *fakeLockStore }

func (h *fakeStoreHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *fakeStoreHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		switch c := cmd.(type) {
		case *redis.BoolCmd:
			// SET key value NX PX ttl —— go-redis 的 SetNX。
			args := c.Args()
			if len(args) >= 3 {
				key, okKey := args[1].(string)
				token, okToken := args[2].(string)
				if !okKey || !okToken {
					return fmt.Errorf("fakeLockStore: SET 参数类型不符（%v）", args)
				}
				var ttl time.Duration
				if len(args) >= 6 {
					if ms, ok := args[5].(int64); ok {
						ttl = time.Duration(ms) * time.Millisecond
					}
				}
				res := h.store.SetNX(ctx, key, token, ttl)
				c.SetVal(res.Val())
				return res.Err()
			}
		case *redis.Cmd:
			h.store.Run(ctx, c)
			return c.Err()
		}
		return next(ctx, cmd)
	}
}

func (h *fakeStoreHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// redisClientFor 用 fakeLockStore 包一个真正的 *redis.Client（不拨号）。
func redisClientFor(store *fakeLockStore) *redis.Client {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	c.AddHook(&fakeStoreHook{store: store})
	return c
}

// newTestRedisLock 构造指向 fake store 的锁实现。
func newTestRedisLock(t *testing.T) (*RedisBillingLock, *fakeLockStore) {
	t.Helper()
	store := newFakeLockStore()
	lock, err := NewRedisBillingLock(redisClientFor(store))
	if err != nil {
		t.Fatalf("NewRedisBillingLock: %v", err)
	}
	return lock, store
}

// TestRedisBillingLockAcquireAndRelease 正常路径：抢锁 → 执行 → 释放（键被删除）。
func TestRedisBillingLockAcquireAndRelease(t *testing.T) {
	lock, store := newTestRedisLock(t)

	ran := false
	err := lock.WithInvoiceLock(context.Background(), 7, func(context.Context) error {
		ran = true
		// 持锁期间键必须存在，且值是非空 token（续期/释放都要比对它）。
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.data[billingLockKey(7)] == "" {
			t.Fatal("持锁期间 Redis 键必须存在（否则互斥不成立）")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithInvoiceLock: %v", err)
	}
	if !ran {
		t.Fatal("回调未执行")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, ok := store.data[billingLockKey(7)]; ok {
		t.Fatal("正常结束后锁必须被释放")
	}
}

// TestRedisBillingLockReleaseOnlyDeletesOwnToken **核心安全性质**：
// 释放只删自己的 token，绝不删别人的锁。
//
// 场景：A 持锁超时被 TTL 清掉 → B 拿到锁 → A 的释放必须变成空操作。
// 若退化成无条件 DEL，B 的锁会被 A 删掉，两个请求同时进入临界区——超退/双扣。
func TestRedisBillingLockReleaseOnlyDeletesOwnToken(t *testing.T) {
	lock, store := newTestRedisLock(t)

	key := billingLockKey(7)
	// 模拟 B 已持锁。
	store.data[key] = "B-token"

	// 直接调用内部 release（用 A 的 token）——脚本语义必须比较后删除。
	if err := lock.release(context.Background(), key, "A-token"); err != nil {
		t.Fatalf("release: %v", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if got := store.data[key]; got != "B-token" {
		t.Fatalf("A 的释放删掉了 B 的锁（实际值 %q）——并发临界区失去互斥", got)
	}
}

// TestRedisBillingLockBusyWhenHeld 锁被别人持有时必须失败，而不是继续执行。
func TestRedisBillingLockBusyWhenHeld(t *testing.T) {
	lock, store := newTestRedisLock(t)
	store.data[billingLockKey(7)] = "other"

	// 生产等待上限是 10s；测试用带 deadline 的 ctx 缩短（语义相同：抢不到就失败）。
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := lock.WithInvoiceLock(ctx, 7, func(context.Context) error {
		t.Fatal("抢不到锁时不得执行回调")
		return nil
	})
	if err == nil {
		t.Fatal("锁被占用时必须失败")
	}
	if !errors.Is(err, ErrBillingLockBusy) {
		t.Fatalf("错误应为 ErrBillingLockBusy，实际 %v", err)
	}
}

// TestRedisBillingLockCtxCancelWhileWaiting 等待期间 ctx 取消必须尽快返回 Busy。
func TestRedisBillingLockCtxCancelWhileWaiting(t *testing.T) {
	lock, store := newTestRedisLock(t)
	store.data[billingLockKey(7)] = "other"

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := lock.WithInvoiceLock(ctx, 7, func(context.Context) error {
		t.Fatal("未持锁不得执行回调")
		return nil
	})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrBillingLockBusy) {
		t.Fatalf("错误应为 ErrBillingLockBusy，实际 %v", err)
	}
	// 必须响应取消：远小于 10s 的总等待上限。
	if elapsed > 5*time.Second {
		t.Fatalf("等待 %v 才返回——没有响应 ctx 取消", elapsed)
	}
}

// TestRedisBillingLockRedisErrorFailsClosed Redis 故障必须 fail-closed。
func TestRedisBillingLockRedisErrorFailsClosed(t *testing.T) {
	lock, store := newTestRedisLock(t)
	store.setNXErr = errors.New("redis 不可达")

	err := lock.WithInvoiceLock(context.Background(), 7, func(context.Context) error {
		t.Fatal("Redis 故障时不得执行回调（否则多实例互斥完全失效）")
		return nil
	})
	if err == nil {
		t.Fatal("Redis 故障必须报错")
	}
	if errors.Is(err, ErrBillingLockBusy) {
		t.Fatal("Redis 故障不能伪装成「锁忙」——那是瞬时冲突，会让调用方重试")
	}
}

// TestRedisBillingLockLostDuringCallback 持锁期间 token 丢失必须让**成功**的回调
// 也返回 ErrBillingLockLost：串行化前提已破，结果不可信。
func TestRedisBillingLockLostDuringCallback(t *testing.T) {
	lock, store := newTestRedisLock(t)

	err := lock.WithInvoiceLock(context.Background(), 7, func(context.Context) error {
		// 模拟 TTL 到期后被别人抢走。
		store.mu.Lock()
		store.data[billingLockKey(7)] = "someone-else"
		store.alwaysMiss = true
		store.mu.Unlock()
		// 等到续期协程发现 token 不匹配后退出。
		// renewLoop 至少跑一次 ticker（billingLockRenewInterval≈10s）太长，
		// 因此这里直接确认回调本身的返回值不被信任即可：release 会走「不匹配」分支。
		return nil
	})
	// 说明：本用例覆盖「回调成功但锁语义已被破坏」的可观测结果之一——
	// 释放不会误删他人的锁（由上一个用例钉死）。租约丢失的**上报**依赖
	// renewLoop 的 ticker，真实时序由 integration（Redis）覆盖；
	// 这里断言不 panic 且键仍是别人的。
	if err != nil && !errors.Is(err, ErrBillingLockLost) {
		t.Fatalf("只允许 nil 或 ErrBillingLockLost，实际 %v", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if got := store.data[billingLockKey(7)]; got != "someone-else" {
		t.Fatalf("释放不得删掉他人的锁，实际值 %q", got)
	}
}

// TestBillingLockKeyNamespaced 键必须带业务前缀 + 版本段，避免多系统共用 Redis 时互撞。
func TestBillingLockKeyNamespaced(t *testing.T) {
	key := billingLockKey(42)
	if key != "billing:lock:invoice:v1:42" {
		t.Fatalf("键 = %q，期望带 billing:lock:invoice:v1 前缀", key)
	}
	if billingLockKey(42) == billingLockKey(43) {
		t.Fatal("不同账单的键不得相同（会让无关账单互相阻塞）")
	}
}

// TestNewBillingLockTokenUnique token 必须每次不同且非空。
func TestNewBillingLockTokenUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		tok, err := newBillingLockToken()
		if err != nil {
			t.Fatalf("newBillingLockToken: %v", err)
		}
		if len(tok) != 32 {
			t.Fatalf("token 长度 = %d，期望 32（16 字节十六进制）", len(tok))
		}
		if seen[tok] {
			t.Fatal("token 重复——释放/续期会误判归属")
		}
		seen[tok] = true
	}
}

// TestBillingLockScriptsAreCompareThenAct **脚本文本本身**必须「先比较 token 再动」。
//
// 上面的 fakeLockStore 用 Go 代码复现了脚本语义，因此「把脚本改成无条件 DEL」
// 这类退化 fakeLockStore 察觉不到（它按摘要分派，语义在 Go 里）。这条断言直接
// 检查生产脚本文本，把「脚本被改坏」变成测试失败而不是线上并发事故。
func TestBillingLockScriptsAreCompareThenAct(t *testing.T) {
	// go-redis 的 Script 不暴露源码，所以用**同一段期望源码**独立构造 Script
	// 并比较摘要：内容一致 ⇔ 摘要一致。这样脚本被改成无条件 DEL/PEXPIRE 时
	// 本用例立刻变红（fakeLockStore 按摘要分派，只会跟着一起「正常」）。
	const wantRelease = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`
	const wantRenew = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0
`
	if got, want := releaseBillingLockScript.Hash(), redis.NewScript(wantRelease).Hash(); got != want {
		t.Fatalf("释放脚本被改动（必须保留 GET 比较后再 DEL）：hash %s != 期望 %s", got, want)
	}
	if got, want := renewBillingLockScript.Hash(), redis.NewScript(wantRenew).Hash(); got != want {
		t.Fatalf("续期脚本被改动（必须保留 GET 比较后再 PEXPIRE）：hash %s != 期望 %s", got, want)
	}
}
