package apauth

// nonce 一次性消费测试。
//
// 关键属性：
//   - 首次通过、二次拒绝
//   - 不同密钥的 nonce 命名空间互相独立
//   - **存储故障必须 fail-closed**（返回 error 而不是「当作没重放」）

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeNonceStore 是进程内的 SetNX 实现（仅测试用）。
type fakeNonceStore struct {
	mu   sync.Mutex
	seen map[string]time.Time
	// failWith 非 nil 时所有调用返回该错误（模拟 Redis 不可用）
	failWith error
	calls    atomic.Int32
}

func newFakeNonceStore() *fakeNonceStore {
	return &fakeNonceStore{seen: map[string]time.Time{}}
}

func (s *fakeNonceStore) SetNX(_ context.Context, key, _ string, ttl time.Duration) (bool, error) {
	s.calls.Add(1)
	if s.failWith != nil {
		return false, s.failWith
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.seen[key]; exists {
		return false, nil
	}
	s.seen[key] = time.Now().Add(ttl)
	return true, nil
}

// TestNonceClaimOnce nonce 首次通过、二次拒绝。
func TestNonceClaimOnce(t *testing.T) {
	g, err := NewNonceGuard(newFakeNonceStore())
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	ctx := context.Background()

	if err := g.Claim(ctx, 1, "abc"); err != nil {
		t.Fatalf("首次应通过: %v", err)
	}
	if err := g.Claim(ctx, 1, "abc"); !errors.Is(err, ErrNonceReplayed) {
		t.Fatalf("二次应返回 ErrNonceReplayed，实际 %v", err)
	}
}

// TestNonceIsolatedPerKey 不同密钥的相同 nonce 互不影响。
//
// 集成商的 nonce 可能碰撞（尤其用时间戳做 nonce 的实现）。
// 不隔离会让 A 的请求把 B 判成重放。
func TestNonceIsolatedPerKey(t *testing.T) {
	g, _ := NewNonceGuard(newFakeNonceStore())
	ctx := context.Background()

	if err := g.Claim(ctx, 1, "same-nonce"); err != nil {
		t.Fatalf("密钥 1 首次应通过: %v", err)
	}
	if err := g.Claim(ctx, 2, "same-nonce"); err != nil {
		t.Fatalf("密钥 2 的相同 nonce 应通过（命名空间独立）: %v", err)
	}
}

// TestNonceStoreFailureIsClosed 存储故障必须返回 error，不能放行。
//
// 若把故障当成「没见过这个 nonce」，Redis 一挂就等于关掉重放保护。
func TestNonceStoreFailureIsClosed(t *testing.T) {
	store := newFakeNonceStore()
	store.failWith = errors.New("redis: connection refused")
	g, _ := NewNonceGuard(store)

	err := g.Claim(context.Background(), 1, "abc")
	if err == nil {
		t.Fatal("存储故障必须返回错误（fail-closed）")
	}
	if errors.Is(err, ErrNonceReplayed) {
		t.Fatal("存储故障不能伪装成「重放」——调用方会返回 409 掩盖 500")
	}
}

// TestNonceKeyShape 键的形状固定且含哈希。
func TestNonceKeyShape(t *testing.T) {
	key := NonceKey(42, "my-nonce")
	if !strings.HasPrefix(key, "caiwu:openapi:nonce:42:") {
		t.Fatalf("键前缀不符: %q", key)
	}
	// 哈希是 64 位 hex
	parts := strings.Split(key, ":")
	digest := parts[len(parts)-1]
	if len(digest) != 64 {
		t.Fatalf("nonce 摘要应为 64 字符 hex，实际 %d: %q", len(digest), digest)
	}
	// 原文不得出现在键里（否则日志/键列表泄露客户端输入）
	if strings.Contains(key, "my-nonce") {
		t.Fatal("键里不得含 nonce 原文")
	}
}

// TestNonceKeyDifferentNoncesDiffer 不同 nonce 得到不同键。
func TestNonceKeyDifferentNoncesDiffer(t *testing.T) {
	if NonceKey(1, "a") == NonceKey(1, "b") {
		t.Fatal("不同 nonce 的键必须不同")
	}
	if NonceKey(1, "a") == NonceKey(2, "a") {
		t.Fatal("不同密钥的键必须不同")
	}
}

// TestNewNonceGuardRejectsNil 无存储时不得构造。
//
// 允许 nil store 等于「静默关闭重放保护」，必须在装配期就拒绝。
func TestNewNonceGuardRejectsNil(t *testing.T) {
	if _, err := NewNonceGuard(nil); err == nil {
		t.Fatal("nil 存储必须构造失败")
	}
}

// TestNonceClaimRejectsEmpty nonce 为空必须拒绝。
func TestNonceClaimRejectsEmpty(t *testing.T) {
	g, _ := NewNonceGuard(newFakeNonceStore())
	if err := g.Claim(context.Background(), 1, ""); err == nil {
		t.Fatal("空 nonce 必须拒绝")
	}
}

// TestNonceTTLCoversSkewWindow TTL 必须覆盖两倍时间窗。
//
// TTL ≤ 时间窗时，nonce 在「仍可作为合法签名一部分」的时段内就过期，
// 同一请求可被重放一次。
func TestNonceTTLCoversSkewWindow(t *testing.T) {
	if NonceTTL <= SkewTolerance {
		t.Fatalf("NonceTTL(%v) 必须大于 SkewTolerance(%v)", NonceTTL, SkewTolerance)
	}
}

// TestNonceConcurrentSameValue 并发同 nonce 只能有一个成功。
//
// 这条验证的是「原子性假设」：伪存储用 mutex 保证，真实实现必须用
// Redis 的 SET NX 单命令（见包注释）。
func TestNonceConcurrentSameValue(t *testing.T) {
	g, _ := NewNonceGuard(newFakeNonceStore())
	const workers = 20
	var success atomic.Int32

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := g.Claim(context.Background(), 1, "race"); err == nil {
				success.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := success.Load(); got != 1 {
		t.Fatalf("并发 %d 个请求只能 1 个成功，实际 %d", workers, got)
	}
}
