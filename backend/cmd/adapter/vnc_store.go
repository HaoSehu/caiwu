package adapter

// vnc_store.go —— VNC 票券与会话的 Redis 持久化（`vnc.Store`）。
//
// # 对应关系
//
//	RedisVNCStore → vnc.Store（= vnc.TicketStore + vnc.SessionStore）
//
// # 三条实现约束
//
//  1. **TakeTicket 必须是单命令 GETDEL**。先 GET 再 DEL 会让两个并发兑换都读到
//     同一票券、各签发一份 relay 会话——那正是「一次性」失效的形态。GETDEL 要求
//     Redis ≥ 6.2；更老的版本会返回 unknown command，此时必须**报错**而不是
//     退化成两步写法（退化会静默削弱安全性质，且没有任何信号）。
//  2. **PutTicket 必须同时写墓碑**。用 TxPipeline 把 SET(票券) + SET(墓碑)
//     一次下发：两步独立下发时，若第一次成功、第二次失败，该票券过期后将
//     退化成 404（用户看到「链接无效」而不是「请重新获取」）。
//  3. **失败即错误**。Redis 故障必须冒泡成 500；绝不能因为「读不到」就当成
//     「票券不存在」——后者会把一次 Redis 抖动变成「全站链接突然失效」，
//     且日志里看不到任何异常。
//
// # 键由域层构造
//
// 本文件调用 `vnc.TicketKey` / `vnc.SessionKey` / `vnc.TombstoneKey`，
// **不自己拼前缀也不自己做摘要**：摘要算法与版本前缀是域层不变量，
// 两处各写一份必然漂移，而漂移的表现是「签发侧写入、兑换侧永远查不到」
// ——一次全站 VNC 故障。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/vnc"
)

// RedisVNCStore 是 VNC 票券与会话的 Redis 存储。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewRedisVNCStore 构造。
type RedisVNCStore struct {
	c *redis.Client
}

// NewRedisVNCStore 构造；nil 客户端直接拒绝（fail-closed）。
//
// 为什么不允许「nil 即单实例内存实现」：VNC 票券由 API 实例签发、由 relay
// （另一个进程）消费。进程内 map 在单实例下也不成立——relay 根本看不到它。
func NewRedisVNCStore(c *redis.Client) (*RedisVNCStore, error) {
	if c == nil {
		return nil, errors.New("adapter: Redis 客户端不能为 nil（VNC 票券必须跨进程共享）")
	}
	return &RedisVNCStore{c: c}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ vnc.Store = (*RedisVNCStore)(nil)

// errVNCStoreNotReady 是零值适配器被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 handler 里会被兜底成 500，
// 把装配错误伪装成服务端 bug。
var errVNCStoreNotReady = errors.New(
	"adapter: VNC 存储未初始化（请用 NewRedisVNCStore 构造）")

// PutTicket 写入票券，并在同一管道里写墓碑。
func (s *RedisVNCStore) PutTicket(ctx context.Context, ticket string, payload []byte, ttl time.Duration) error {
	if err := s.ready(); err != nil {
		return err
	}
	if ticket == "" {
		return errors.New("adapter: 票券不能为空")
	}
	if ttl <= 0 {
		return errors.New("adapter: 票券 TTL 必须为正")
	}

	pipe := s.c.TxPipeline()
	pipe.Set(ctx, vnc.TicketKey(ticket), payload, ttl)
	// 墓碑 TTL 取域层常量（严格大于票券寿命），不在这里写死。
	pipe.Set(ctx, vnc.TombstoneKey(ticket), "1", vnc.TombstoneTTL())
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("adapter: 保存 VNC 票券失败: %w", err)
	}
	return nil
}

// TakeTicket 原子取走票券载荷（GETDEL）。
func (s *RedisVNCStore) TakeTicket(ctx context.Context, ticket string) ([]byte, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if ticket == "" {
		return nil, errors.New("adapter: 票券不能为空")
	}
	raw, err := s.c.GetDel(ctx, vnc.TicketKey(ticket)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, vnc.ErrTicketNotFound
		}
		return nil, fmt.Errorf("adapter: 消费 VNC 票券失败: %w", err)
	}
	return []byte(raw), nil
}

// HasTombstone 报告该票券是否曾签发过。
func (s *RedisVNCStore) HasTombstone(ctx context.Context, ticket string) (bool, error) {
	if err := s.ready(); err != nil {
		return false, err
	}
	if ticket == "" {
		return false, errors.New("adapter: 票券不能为空")
	}
	n, err := s.c.Exists(ctx, vnc.TombstoneKey(ticket)).Result()
	if err != nil {
		return false, fmt.Errorf("adapter: 读取 VNC 票券墓碑失败: %w", err)
	}
	return n > 0, nil
}

// PutSession 写入 relay 会话。
func (s *RedisVNCStore) PutSession(ctx context.Context, token string, payload []byte, ttl time.Duration) error {
	if err := s.ready(); err != nil {
		return err
	}
	if token == "" {
		return errors.New("adapter: 会话令牌不能为空")
	}
	if ttl <= 0 {
		return errors.New("adapter: 会话 TTL 必须为正")
	}
	if err := s.c.Set(ctx, vnc.SessionKey(token), payload, ttl).Err(); err != nil {
		return fmt.Errorf("adapter: 保存 VNC 会话失败: %w", err)
	}
	return nil
}

// ready 报告适配器已初始化。
func (s *RedisVNCStore) ready() error {
	if s == nil || s.c == nil {
		return errVNCStoreNotReady
	}
	return nil
}
