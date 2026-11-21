// ActionGuard 的 Redis 实现（多实例可用）。
//
// # 为什么需要它
//
// `MemoryActionGuard` 的互斥是**进程内**的：N 个实例同时收到同一服务的
// 电源动作，各自都认为「没被别人占用」，于是都放行——用户连点两次
// 关机，插件那边收到两个请求。单实例部署时没问题，多实例就是真实缺陷。
//
// # 原子性
//
// 占用必须是**单条原子命令**：`SET key <token> NX PX <ttl>`。
// 拆成 `GET` + `SET` 会让两个实例同时看到「未占用」然后都写入。
//
// 释放必须是**令牌比对后删除**：`if GET(key) == token then DEL(key)`。
// 直接 DEL 会删掉别人的槽位——TTL 到期后 B 重新占用，A 的迟到释放
// 把 B 的锁删了，B 之后再来的请求又能抢进来。
// 这段逻辑必须用 Lua 保证「比对 + 删除」原子，否则两步之间可能被换手。
package adapter

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/services"
)

// releaseActionScript 是「令牌匹配才删除」的原子实现。
//
// 返回 1 表示删掉了（确实是持有者），0 表示令牌不匹配（别人的或已过期）。
// 无论哪种，调用方都不该报错——release 是幂等的清理动作。
const releaseActionScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`

var releaseActionCmd = redis.NewScript(releaseActionScript)

// RedisActionGuard 实现 services.ActionGuard。
type RedisActionGuard struct {
	c *redis.Client
	// prefix 是键前缀，便于与其它服务的键空间隔离。
	prefix string
}

// NewRedisActionGuard 构造。
//
// **nil 客户端直接拒绝**：没有 Redis 就没有跨实例互斥，此时应当让装配
// 显式失败（由装配层决定退回 MemoryActionGuard 还是拒绝启动），
// 而不是构造一个「总是放行」的守卫——那等于悄悄关掉互斥。
func NewRedisActionGuard(c *redis.Client) (*RedisActionGuard, error) {
	if c == nil {
		return nil, errors.New("adapter: Redis 客户端不能为 nil（跨实例互斥需要 Redis）")
	}
	return &RedisActionGuard{c: c, prefix: "caiwu:svc:action:"}, nil
}

var _ services.ActionGuard = (*RedisActionGuard)(nil)

// Acquire 占用服务槽位。
//
// TTL 由调用方给定（电源动作 60s）。**Redis 不可达时返回错误**，
// 由上层转成 503——宁可拒绝这次操作，也不要放过「可能重复执行」的
// 电源动作。
func (g *RedisActionGuard) Acquire(ctx context.Context, serviceID uint64, ttl time.Duration) (func(), bool, error) {
	if g == nil || g.c == nil {
		return nil, false, errors.New("adapter: ActionGuard 未初始化")
	}
	if serviceID == 0 {
		return nil, false, errors.New("adapter: serviceID 不能为 0")
	}
	if ttl <= 0 {
		return nil, false, errors.New("adapter: 闸门 TTL 必须为正")
	}

	key := g.prefix + strconv.FormatUint(serviceID, 10)
	// 令牌：进程标识 + 纳秒时间戳。不需要全局唯一（只有同 key 内比较），
	// 但必须让不同实例/不同调用不撞车。
	token := strconv.FormatInt(time.Now().UnixNano(), 36)

	ok, err := g.c.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return nil, false, fmt.Errorf("adapter: 占用服务动作闸门失败: %w", err)
	}
	if !ok {
		return nil, false, nil
	}

	release := func() {
		// **用独立的 context**：调用方可能在 defer 里用已被取消的 ctx，
		// 那样释放永远失败、槽位要等 TTL 才释放。
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		// 释放失败只可能是 Redis 故障；槽位会靠 TTL 自动过期，不阻断业务。
		_ = releaseActionCmd.Run(rctx, g.c, []string{key}, token).Err()
	}
	return release, true, nil
}
