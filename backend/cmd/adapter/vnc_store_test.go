package adapter

// vnc_store_test.go —— VNC 存储适配器的命令级测试。
//
// # 为什么用假 Redis 而不是 sqlmock
//
// 本适配器是纯 Redis：三条命令（SET / GETDEL / EXISTS）加一次 TxPipeline。
// sqlmock 完全不适用；引入 miniredis 又要为一个四命令的键值存储加依赖
// （与 `identity_mfa_test.go`、`billing_lock_redis_test.go` 同一取舍）。
//
// 这里用 go-redis 的 hook 机制包一个**不拨号**的 `*redis.Client`，
// 按命令类型分派到进程内 map。这样：
//
//   - 真正走 go-redis 的参数编码（键名、TTL、GETDEL 语义）；
//   - 能把「GETDEL 是单命令」与「PutTicket 同管道写墓碑」钉住；
//   - 不需要真实 Redis 实例。
//
// # 本文件钉死的三条安全性质
//
//  1. **TakeTicket 取即删**：第二次调用必须返回 ErrTicketNotFound。
//  2. **PutTicket 同时写墓碑**：票券与墓碑在同一 TxPipeline 里下发。
//  3. **键里只有摘要**：写入的 Redis 键不含票券原文（只有 sha256）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/vnc"
)

// fakeVNCStore 模拟本适配器用到的 Redis 命令。
type fakeVNCStore struct {
	mu   sync.Mutex
	data map[string]string
	ttl  map[string]time.Duration
	// 故障注入。
	setErr    error
	getDelErr error
	existsErr error
	// 记录：GETDEL 被调用的键（断言取的是票券键而非墓碑键）。
	getDelKeys []string
	// execCount 记录 TxPipeline.Exec 的成功次数。
	execCount int
	// pipelineErrs 在 TxPipeline 执行时报错。
	pipelineErrs error
}

func newFakeVNCStore() *fakeVNCStore {
	return &fakeVNCStore{data: map[string]string{}, ttl: map[string]time.Duration{}}
}

// vncStoreHook 把 go-redis 的命令路由到 fakeVNCStore。
type vncStoreHook struct{ store *fakeVNCStore }

func (h *vncStoreHook) DialHook(next redis.DialHook) redis.DialHook { return next }

// ProcessHook 对单命令走 handle；未登记的命令原样交给下一个 hook。
func (h *vncStoreHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if handled, err := h.store.handle(cmd); handled {
			return err
		}
		return next(ctx, cmd)
	}
}

// ProcessPipelineHook 只在**事务管道**上被调用。
//
// TxPipeline 的命令在 Exec 之前已经排进队列（尚未发给服务端），因此这里
// 逐条走 handle；MULTI/EXEC 是管道协议帧，直接忽略。
func (h *vncStoreHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		s := h.store
		s.mu.Lock()
		if s.pipelineErrs != nil {
			err := s.pipelineErrs
			s.mu.Unlock()
			return err
		}
		s.execCount++
		s.mu.Unlock()
		for _, cmd := range cmds {
			name, _ := cmd.Args()[0].(string)
			switch strings.ToUpper(name) {
			case "MULTI", "EXEC":
				// 事务帧：无数据面语义。
				if c, ok := cmd.(*redis.Cmd); ok {
					c.SetVal("OK")
				}
				continue
			}
			if handled, err := s.handle(cmd); handled && err != nil {
				return err
			}
		}
		return nil
	}
}

// handle 处理本适配器用到的四条命令；handled=false 表示未登记。
//
// 抽成方法而不是在两条 hook 里各写一份：两份实现迟早在「GETDEL 未命中是否
// 返回 redis.Nil」这种细节上分叉，而分叉后测试就不再证明生产行为。
func (s *fakeVNCStore) handle(cmd redis.Cmder) (bool, error) {
	args := cmd.Args()
	name, _ := args[0].(string)
	switch strings.ToUpper(name) {
	case "SET":
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.setErr != nil {
			return true, s.setErr
		}
		key, _ := args[1].(string)
		// 值可能是 string 或 []byte（生产传 []byte）。两种都要接受：
		// 只断言 string 会让 fake 把 []byte 载荷静默存成空串，
		// 而测试仍然「通过」——那正是假测试的典型形态。
		var val string
		switch v := args[2].(type) {
		case string:
			val = v
		case []byte:
			val = string(v)
		default:
			s.mu.Unlock()
			return true, fmt.Errorf("fakeVNCStore: SET 的值类型不支持（%T）", args[2])
		}
		s.data[key] = val
		// go-redis v9 的 SET 编码是 ["set", key, value, "ex"|"px", <数字>]：
		// 单位在 args[3]，数值在 args[4]（int64 毫秒或秒）。**不能**把 args[4]
		// 断言成 time.Duration——那会让生产里合法的 SET 被测试静默跳过 TTL 记录。
		if len(args) >= 5 {
			if unit, ok := args[3].(string); ok {
				if n, okNum := args[4].(int64); okNum {
					switch strings.ToLower(unit) {
					case "px":
						s.ttl[key] = time.Duration(n) * time.Millisecond
					case "ex":
						s.ttl[key] = time.Duration(n) * time.Second
					}
				}
			}
		}
		if c, ok := cmd.(*redis.StatusCmd); ok {
			c.SetVal("OK")
		}
		return true, nil
	case "GETDEL":
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.getDelErr != nil {
			return true, s.getDelErr
		}
		key, _ := args[1].(string)
		s.getDelKeys = append(s.getDelKeys, key)
		val, ok := s.data[key]
		if !ok {
			// 与真实 Redis 一致：GETDEL 未命中返回 redis.Nil。
			if c, isCmd := cmd.(*redis.StringCmd); isCmd {
				c.SetErr(redis.Nil)
			}
			return true, redis.Nil
		}
		delete(s.data, key)
		delete(s.ttl, key)
		if c, isCmd := cmd.(*redis.StringCmd); isCmd {
			c.SetVal(val)
		}
		return true, nil
	case "EXISTS":
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.existsErr != nil {
			return true, s.existsErr
		}
		n := int64(0)
		for _, a := range args[1:] {
			if k, ok := a.(string); ok {
				if _, exists := s.data[k]; exists {
					n++
				}
			}
		}
		if c, isCmd := cmd.(*redis.IntCmd); isCmd {
			c.SetVal(n)
		}
		return true, nil
	}
	return false, nil
}

// vncClientFor 用 fakeVNCStore 包一个不拨号的 *redis.Client。
func vncClientFor(store *fakeVNCStore) *redis.Client {
	c := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	c.AddHook(&vncStoreHook{store: store})
	return c
}

func newTestVNCStore(t *testing.T) (*RedisVNCStore, *fakeVNCStore) {
	t.Helper()
	store := newFakeVNCStore()
	s, err := NewRedisVNCStore(vncClientFor(store))
	if err != nil {
		t.Fatalf("NewRedisVNCStore: %v", err)
	}
	return s, store
}

// ── 构造 ────────────────────────────────────────────────────────────────

// TestNewRedisVNCStoreRejectsNil nil 客户端必须拒绝（进程内 map 不成立）。
func TestNewRedisVNCStoreRejectsNil(t *testing.T) {
	if _, err := NewRedisVNCStore(nil); err == nil {
		t.Fatal("nil Redis 客户端必须被拒绝")
	}
}

// TestRedisVNCStoreZeroValueFailsClosed 零值适配器必须返回装配错误而不是 panic。
func TestRedisVNCStoreZeroValueFailsClosed(t *testing.T) {
	ctx := context.Background()
	var s RedisVNCStore
	if err := s.PutTicket(ctx, "t", []byte("x"), time.Minute); !errors.Is(err, errVNCStoreNotReady) {
		t.Fatalf("PutTicket err = %v", err)
	}
	if _, err := s.TakeTicket(ctx, "t"); !errors.Is(err, errVNCStoreNotReady) {
		t.Fatalf("TakeTicket err = %v", err)
	}
	if _, err := s.HasTombstone(ctx, "t"); !errors.Is(err, errVNCStoreNotReady) {
		t.Fatalf("HasTombstone err = %v", err)
	}
	if err := s.PutSession(ctx, "tok", []byte("x"), time.Minute); !errors.Is(err, errVNCStoreNotReady) {
		t.Fatalf("PutSession err = %v", err)
	}
}

// ── PutTicket：票券 + 墓碑同管道 ────────────────────────────────────────

// TestPutTicketWritesTombstoneInSamePipeline 一次 TxPipeline 写两个键。
func TestPutTicketWritesTombstoneInSamePipeline(t *testing.T) {
	s, store := newTestVNCStore(t)
	const ticket = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := s.PutTicket(context.Background(), ticket, []byte(`{"uid":1}`), 5*time.Minute); err != nil {
		t.Fatalf("PutTicket: %v", err)
	}
	if store.execCount != 1 {
		t.Fatalf("必须走一次 TxPipeline（票券 + 墓碑同管道），实际 %d 次", store.execCount)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, ok := store.data[vnc.TicketKey(ticket)]; !ok {
		t.Fatal("票券键未写入")
	}
	if _, ok := store.data[vnc.TombstoneKey(ticket)]; !ok {
		t.Fatal("墓碑键未写入")
	}
	// 键里只有摘要：不得出现票券原文。
	for key := range store.data {
		if strings.Contains(key, ticket) {
			t.Fatalf("Redis 键包含票券原文：%s", key)
		}
	}
}

// TestPutTicketRejectsBadInput 空票券 / 非正 TTL 必须在发命令前拒绝。
func TestPutTicketRejectsBadInput(t *testing.T) {
	s, store := newTestVNCStore(t)
	if err := s.PutTicket(context.Background(), "", []byte("x"), time.Minute); err == nil {
		t.Fatal("空票券必须被拒绝")
	}
	if err := s.PutTicket(context.Background(), "t", []byte("x"), 0); err == nil {
		t.Fatal("TTL=0 必须被拒绝")
	}
	if store.execCount != 0 {
		t.Fatal("校验失败不得发命令")
	}
}

// TestPutTicketPropagatesPipelineError 管道失败必须冒泡（不得静默成功）。
func TestPutTicketPropagatesPipelineError(t *testing.T) {
	s, store := newTestVNCStore(t)
	boom := errors.New("redis down")
	store.pipelineErrs = boom
	if err := s.PutTicket(context.Background(), "t", []byte("x"), time.Minute); !errors.Is(err, boom) {
		t.Fatalf("应冒泡管道错误，实际 %v", err)
	}
}

// ── TakeTicket：GETDEL 单命令 ───────────────────────────────────────────

// TestTakeTicketIsGetDel 取值走 GETDEL，且第二次未命中返回 ErrTicketNotFound。
func TestTakeTicketIsGetDel(t *testing.T) {
	s, store := newTestVNCStore(t)
	const ticket = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := s.PutTicket(context.Background(), ticket, []byte(`{"uid":1}`), time.Minute); err != nil {
		t.Fatalf("PutTicket: %v", err)
	}

	raw, err := s.TakeTicket(context.Background(), ticket)
	if err != nil {
		t.Fatalf("TakeTicket: %v", err)
	}
	if string(raw) != `{"uid":1}` {
		t.Fatalf("载荷 = %s", raw)
	}
	// 取的是票券键（不是墓碑键）。
	store.mu.Lock()
	if len(store.getDelKeys) != 1 || store.getDelKeys[0] != vnc.TicketKey(ticket) {
		store.mu.Unlock()
		t.Fatalf("GETDEL 的键有误：%v", store.getDelKeys)
	}
	store.mu.Unlock()

	// 第二次：票券已被取走 → ErrTicketNotFound（不是 redis.Nil 裸错）。
	if _, err := s.TakeTicket(context.Background(), ticket); !errors.Is(err, vnc.ErrTicketNotFound) {
		t.Fatalf("第二次应 ErrTicketNotFound，实际 %v", err)
	}
}

// TestTakeTicketPropagatesRedisError Redis 故障必须冒泡，不得伪装成「不存在」。
func TestTakeTicketPropagatesRedisError(t *testing.T) {
	s, store := newTestVNCStore(t)
	boom := errors.New("redis down")
	store.getDelErr = boom
	_, err := s.TakeTicket(context.Background(), "t")
	if !errors.Is(err, boom) {
		t.Fatalf("应冒泡 Redis 错误，实际 %v", err)
	}
	if errors.Is(err, vnc.ErrTicketNotFound) {
		t.Fatal("Redis 故障不得被误判成「票券不存在」")
	}
}

// ── HasTombstone ────────────────────────────────────────────────────────

// TestHasTombstone 墓碑存在返回 true，不存在返回 false。
func TestHasTombstone(t *testing.T) {
	s, store := newTestVNCStore(t)
	const ticket = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	got, err := s.HasTombstone(context.Background(), ticket)
	if err != nil {
		t.Fatalf("HasTombstone: %v", err)
	}
	if got {
		t.Fatal("未签发时不应有墓碑")
	}
	if err := s.PutTicket(context.Background(), ticket, []byte("x"), time.Minute); err != nil {
		t.Fatalf("PutTicket: %v", err)
	}
	if got, err = s.HasTombstone(context.Background(), ticket); err != nil || !got {
		t.Fatalf("签发后应查得到墓碑：%v %v", got, err)
	}
	// 票券被取走后墓碑仍在（这正是 410 的数据来源）。
	if _, err := s.TakeTicket(context.Background(), ticket); err != nil {
		t.Fatalf("TakeTicket: %v", err)
	}
	if got, err = s.HasTombstone(context.Background(), ticket); err != nil || !got {
		t.Fatalf("取走票券后墓碑必须仍在：%v %v", got, err)
	}
	_ = store
}

// TestHasTombstonePropagatesError EXISTS 失败必须冒泡。
func TestHasTombstonePropagatesError(t *testing.T) {
	s, store := newTestVNCStore(t)
	boom := errors.New("redis down")
	store.existsErr = boom
	if _, err := s.HasTombstone(context.Background(), "t"); !errors.Is(err, boom) {
		t.Fatalf("应冒泡 EXISTS 错误，实际 %v", err)
	}
}

// ── PutSession ──────────────────────────────────────────────────────────

// TestPutSessionWritesDigestKey 会话键是摘要，且 TTL 原样下发。
func TestPutSessionWritesDigestKey(t *testing.T) {
	s, store := newTestVNCStore(t)
	const token = "abcdef0123456789abcdef0123456789abcdef0123456789"

	if err := s.PutSession(context.Background(), token, []byte(`{"sid":1}`), 60*time.Second); err != nil {
		t.Fatalf("PutSession: %v", err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	key := vnc.SessionKey(token)
	if _, ok := store.data[key]; !ok {
		t.Fatal("会话键未写入")
	}
	if strings.Contains(key, token) {
		t.Fatalf("会话键包含令牌原文：%s", key)
	}
	if got := store.ttl[key]; got != 60*time.Second {
		t.Fatalf("TTL = %v，应为 60s", got)
	}
}

// TestPutSessionRejectsBadInput 空令牌 / 非正 TTL 必须拒绝。
func TestPutSessionRejectsBadInput(t *testing.T) {
	s, _ := newTestVNCStore(t)
	if err := s.PutSession(context.Background(), "", []byte("x"), time.Minute); err == nil {
		t.Fatal("空令牌必须被拒绝")
	}
	if err := s.PutSession(context.Background(), "t", []byte("x"), -1); err == nil {
		t.Fatal("负 TTL 必须被拒绝")
	}
}
