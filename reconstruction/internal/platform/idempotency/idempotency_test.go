package idempotency

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memStore 是并发安全的进程内实现，语义与 Redis SET NX 对齐。
type memStore struct {
	mu        sync.Mutex
	data      map[string]*Record
	expire    map[string]time.Time
	beginErr  error
	finishErr error
}

func newMemStore() *memStore {
	return &memStore{data: map[string]*Record{}, expire: map[string]time.Time{}}
}

// Begin 实现 Store 契约：不存在或状态为 failed 时可占用。
func (m *memStore) Begin(_ context.Context, key, fp string, ttl time.Duration) (Record, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.beginErr != nil {
		return Record{}, false, m.beginErr
	}
	if rec, ok := m.data[key]; ok {
		// 已存在：只有 failed 允许重新占用（对应真实 Redis 实现的 Lua 语义）
		if rec.Status != StatusFailed {
			return *rec, false, nil
		}
		// **不得用新指纹覆盖**：真实 Redis 实现需保留原指纹，
		// 否则 Manager 无法在重新占用路径上发现「同 key 异内容」。
		rec.Status = StatusProcessing
		rec.Result = nil
		m.expire[key] = time.Now().Add(ttl)
		return *rec, true, nil
	}
	rec := &Record{Key: key, Fingerprint: fp, Status: StatusProcessing}
	m.data[key] = rec
	m.expire[key] = time.Now().Add(ttl)
	return *rec, true, nil
}

func (m *memStore) Finish(_ context.Context, key, status string, result []byte, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finishErr != nil {
		return m.finishErr
	}
	rec, ok := m.data[key]
	if !ok {
		rec = &Record{Key: key}
		m.data[key] = rec
	}
	rec.Status = status
	rec.Result = result
	return nil
}

func (m *memStore) Release(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

// setStatus 把某键的状态改成指定值（模拟「上次执行失败」的既有记录）。
func (m *memStore) setStatus(key, fp, status string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = &Record{Key: key, Fingerprint: fp, Status: status}
}

const testKey = "abcdefghijklmnop" // 16 位，符合格式

func newManager(t *testing.T) (*Manager, *memStore) {
	t.Helper()
	st := newMemStore()
	m, err := New(st, MinTTL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return m, st
}

// TestFirstRequestExecutes 首次请求必须执行 fn。
func TestFirstRequestExecutes(t *testing.T) {
	m, _ := newManager(t)
	calls := 0
	rep, err := m.Do(context.Background(), testKey, []byte("p"), func(context.Context) ([]byte, error) {
		calls++
		return []byte("ok"), nil
	})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if calls != 1 {
		t.Fatalf("fn 调用次数 = %d，期望 1", calls)
	}
	if rep.Hit {
		t.Error("首次请求 Hit 应为 false")
	}
	if string(rep.Result) != "ok" {
		t.Errorf("result = %q", rep.Result)
	}
}

// TestSameKeySamePayloadReplays 同键同 payload 必须重放首次结果且**不重复执行**。
//
// 这是幂等的核心价值：网络超时后客户端重试，不能重复扣款。
func TestSameKeySamePayloadReplays(t *testing.T) {
	m, _ := newManager(t)
	payload := []byte(`{"amount_cents":100}`)
	calls := 0
	fn := func(context.Context) ([]byte, error) {
		calls++
		return []byte("first-result"), nil
	}

	if _, err := m.Do(context.Background(), testKey, payload, fn); err != nil {
		t.Fatalf("首次 Do: %v", err)
	}
	for i := 0; i < 3; i++ {
		rep, err := m.Do(context.Background(), testKey, payload, fn)
		if err != nil {
			t.Fatalf("第 %d 次重放: %v", i+1, err)
		}
		if !rep.Hit {
			t.Errorf("第 %d 次重放 Hit 应为 true", i+1)
		}
		if string(rep.Result) != "first-result" {
			t.Errorf("第 %d 次重放结果 = %q", i+1, rep.Result)
		}
	}
	if calls != 1 {
		t.Fatalf("fn 调用次数 = %d，期望 1（重放不得重复执行）", calls)
	}
}

// TestSameKeyDifferentPayloadConflicts 同键异 payload 必须 409，且**不执行也不覆盖**。
func TestSameKeyDifferentPayloadConflicts(t *testing.T) {
	m, _ := newManager(t)
	calls := 0
	fn := func(context.Context) ([]byte, error) {
		calls++
		return []byte("r"), nil
	}

	if _, err := m.Do(context.Background(), testKey, []byte("payload-A"), fn); err != nil {
		t.Fatalf("首次 Do: %v", err)
	}
	_, err := m.Do(context.Background(), testKey, []byte("payload-B"), fn)
	if err == nil {
		t.Fatal("同键异 payload 应冲突")
	}
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("错误码 = %v，期望 %s", e, errs.CodeFINIdempotencyConflict)
	}
	if calls != 1 {
		t.Fatalf("冲突时不得执行 fn，实际调用 %d 次", calls)
	}
	if got := errs.Status(e.Code); got != 409 {
		t.Errorf("status = %d，期望 409", got)
	}
}

// TestProcessingConflict 同键仍在执行中必须 409（防并发双执行）。
func TestProcessingConflict(t *testing.T) {
	m, st := newManager(t)
	st.setStatus(testKey, Fingerprint([]byte("p")), StatusProcessing)

	_, err := m.Do(context.Background(), testKey, []byte("p"), func(context.Context) ([]byte, error) {
		t.Fatal("不应执行 fn")
		return nil, nil
	})
	if err == nil {
		t.Fatal("processing 状态应冲突")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("错误码不符: %v", e)
	}
}

// TestFailedAllowsRetry 上次失败后，同键允许重试（§2.1.3）。
func TestFailedAllowsRetry(t *testing.T) {
	m, st := newManager(t)
	fp := Fingerprint([]byte("p"))
	st.setStatus(testKey, fp, StatusFailed)

	calls := 0
	rep, err := m.Do(context.Background(), testKey, []byte("p"), func(context.Context) ([]byte, error) {
		calls++
		return []byte("retried"), nil
	})
	if err != nil {
		t.Fatalf("failed 状态应允许重试: %v", err)
	}
	if calls != 1 {
		t.Fatalf("应执行 1 次，实际 %d", calls)
	}
	if rep.Hit {
		t.Error("重试成功不算重放，Hit 应为 false")
	}
}

// TestFnErrorPropagates 业务失败必须向上返回，并记录 failed 便于重试。
func TestFnErrorPropagates(t *testing.T) {
	m, st := newManager(t)
	boom := errors.New("余额不足")
	_, err := m.Do(context.Background(), testKey, []byte("p"), func(context.Context) ([]byte, error) {
		return nil, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("应返回原始错误，实际 %v", err)
	}
	if rec := st.data[testKey]; rec == nil || rec.Status != StatusFailed {
		t.Fatalf("应记录 failed 状态，实际 %+v", rec)
	}
}

// TestKeyFormat 覆盖键格式校验（§1.5 的 `^[A-Za-z0-9_-]{16,128}$`）。
func TestKeyFormat(t *testing.T) {
	cases := []struct {
		key    string
		valid  bool
		reason string
	}{
		{"abcdefghijklmnop", true, "16 位边界"},
		{strings.Repeat("a", 128), true, "128 位边界"},
		{strings.Repeat("a", 129), false, "超长"},
		{"short", false, "过短"},
		{"", false, "空"},
		{"has space here!!", false, "含非法字符"},
		{"abcdefghijklmno-", true, "含连字符"},
		{"abcdefghijklmno_", true, "含下划线"},
		{"abcdefghijklmnop.", false, "含点"},
	}
	for _, tc := range cases {
		err := ValidateKey(tc.key)
		if tc.valid && err != nil {
			t.Errorf("%s（%q）应合法: %v", tc.reason, tc.key, err)
		}
		if !tc.valid {
			if err == nil {
				t.Errorf("%s（%q）应非法", tc.reason, tc.key)
				continue
			}
			if e := errs.As(err); e == nil || e.Code != errs.CodePLTIdempotencyKeyInvalid {
				t.Errorf("%s 的错误码不符: %v", tc.reason, e)
			}
			if got := errs.Status(errs.CodePLTIdempotencyKeyInvalid); got != 422 {
				t.Errorf("status = %d，期望 422", got)
			}
		}
	}
}

// TestTTLFloor 保留期不得低于 24h（§1.5）。
func TestTTLFloor(t *testing.T) {
	m, err := New(newMemStore(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if m.ttl < MinTTL {
		t.Fatalf("ttl = %v，应被抬到 ≥%v", m.ttl, MinTTL)
	}
}

// TestStoreFailurePropagates 存储故障必须向上暴露，不能被当成「没有记录」。
func TestStoreFailurePropagates(t *testing.T) {
	st := newMemStore()
	st.beginErr = errors.New("redis down")
	m, merr := New(st, MinTTL)
	if merr != nil {
		t.Fatalf("New: %v", merr)
	}
	_, err := m.Do(context.Background(), testKey, []byte("p"), func(context.Context) ([]byte, error) {
		t.Fatal("存储故障时不应执行 fn")
		return nil, nil
	})
	if err == nil {
		t.Fatal("存储故障应向上返回")
	}
}

// TestConcurrentSameKeyExecutesOnce 并发同键只执行一次（幂等的本质）。
func TestConcurrentSameKeyExecutesOnce(t *testing.T) {
	m, _ := newManager(t)
	payload := []byte("p")

	var wg sync.WaitGroup
	var mu sync.Mutex
	calls := 0
	successes := 0
	conflicts := 0

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Do(context.Background(), testKey, payload, func(context.Context) ([]byte, error) {
				mu.Lock()
				calls++
				mu.Unlock()
				time.Sleep(2 * time.Millisecond) // 放大竞态窗口
				return []byte("ok"), nil
			})
			mu.Lock()
			if err == nil {
				successes++
			} else if e := errs.As(err); e != nil && e.Code == errs.CodeFINIdempotencyConflict {
				conflicts++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if calls != 1 {
		t.Fatalf("fn 被调用 %d 次，期望恰好 1 次", calls)
	}
	if successes+conflicts != 20 {
		t.Fatalf("成功 %d + 冲突 %d != 20（出现了非预期错误）", successes, conflicts)
	}
}

// TestDoFailedRetryWithDifferentPayloadConflicts **HIGH 回归**。
//
// 场景：首次失败 → 用同一 Idempotency-Key 提交**不同 payload**。
// 必须 409。曾经的 bug：failed 重新占用返回 acquired=true，
// 而摘要比对写在 !acquired 分支内 → 不同 payload 被执行。
func TestDoFailedRetryWithDifferentPayloadConflicts(t *testing.T) {
	store := newMemStore()
	m, err := New(store, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 首次：payload A，失败
	_, doErr := m.Do(ctx, "test-key-0123456789abcdef", []byte("A"), func(context.Context) ([]byte, error) {
		return nil, errors.New("boom")
	})
	if doErr == nil {
		t.Fatal("首次应失败")
	}

	// 同 key 提交 payload B：必须 409，且 fn 不得执行
	executed := false
	_, err = m.Do(ctx, "test-key-0123456789abcdef", []byte("B"), func(context.Context) ([]byte, error) {
		executed = true
		return nil, nil
	})
	if err == nil {
		t.Fatal("failed 后同 key 不同 payload 必须 409")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("应返回 FIN_IDEMPOTENCY_CONFLICT，实际 %v", err)
	}
	if executed {
		t.Fatal("冲突时 fn 绝不应执行（会执行另一笔业务操作）")
	}
}

// TestDoFailedRetrySamePayloadProceeds 同 key 同 payload 在 failed 后仍可重试。
func TestDoFailedRetrySamePayloadProceeds(t *testing.T) {
	store := newMemStore()
	m, err := New(store, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	_, firstErr := m.Do(ctx, "test-key-zyxwvu9876543210", []byte("A"), func(context.Context) ([]byte, error) {
		return nil, errors.New("boom")
	})
	if firstErr == nil {
		t.Fatal("首次应失败")
	}

	replay, err := m.Do(ctx, "test-key-zyxwvu9876543210", []byte("A"), func(context.Context) ([]byte, error) {
		return []byte("ok"), nil
	})
	if err != nil {
		t.Fatalf("同 payload 重试应允许: %v", err)
	}
	if string(replay.Result) != "ok" {
		t.Errorf("结果 = %q", replay.Result)
	}
}
