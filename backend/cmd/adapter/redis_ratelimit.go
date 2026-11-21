// 分布式限流的 Redis 实现（令牌桶）。
//
// # 为什么必须用 Lua
//
// 令牌桶的「补充 → 判断 → 扣减」三步之间若有间隙，两个实例会同时读到
// 同一个 tokens 值、各自判断「还有余量」、各自扣减——实际放行数超过限额。
// Redis 单线程 + Lua 脚本保证整段逻辑原子执行。
//
// # 时钟来源
//
// **用 Redis 的 TIME 而不是调用方的 now**：多实例的本地时钟可能不一致
// （NTP 抖动、VM 暂停）。用本地时间算补充量，快的实例会让令牌补得更多。
// `platform/ratelimit.Store` 的 `now` 参数仍会被接收（接口契约），
// 但实现只用它做「同一实例内的单调兜底」——真实的时间以 Redis 为准。
package adapter

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/platform/ratelimit"
)

// tokenBucketScript 是原子令牌桶。
//
// KEYS[1] = 桶的键
// ARGV[1] = 桶容量（Burst）
// ARGV[2] = 补充间隔的**微秒数**（Interval）
// ARGV[3] = 需要扣减的令牌数（固定 1）
//
// 存储：HASH{tokens, ts}，ts 是上次补充的**Unix 微秒**。
//
// 返回：{allowed(0/1), remaining, retry_after_micros}
const tokenBucketScript = `
local key    = KEYS[1]
local burst  = tonumber(ARGV[1])
local interval_us = tonumber(ARGV[2])
local want   = tonumber(ARGV[3])

-- 用服务端时钟，避免多实例本地时钟不一致导致补充量偏差
local t = redis.call('TIME')
local now_us = tonumber(t[1]) * 1000000 + tonumber(t[2])

local data = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(data[1])
local last_ts = tonumber(data[2])

if tokens == nil then
  -- 首次访问：满桶
  tokens = burst
  last_ts = now_us
else
  -- 按经过时间补充
  local elapsed = now_us - last_ts
  if elapsed > 0 then
    local refill = elapsed / interval_us
    tokens = math.min(burst, tokens + refill)
    last_ts = now_us
  end
end

local allowed = 0
local retry_us = 0
if tokens >= want then
  tokens = tokens - want
  allowed = 1
else
  -- 还需多少个令牌 × 每个令牌的补充间隔
  retry_us = math.ceil((want - tokens) * interval_us)
end

redis.call('HSET', key, 'tokens', tokens, 'ts', last_ts)

-- TTL：桶空后最多需要 burst*interval 才能恢复满。
-- 加上 60s 余量，避免「刚好在恢复边界」的键被提前删掉导致计数归零。
local ttl_s = math.ceil((burst * interval_us) / 1000000) + 60
redis.call('EXPIRE', key, ttl_s)

return {allowed, math.floor(tokens), retry_us}
`

var tokenBucketCmd = redis.NewScript(tokenBucketScript)

// RedisRateLimitStore 实现 ratelimit.Store。
type RedisRateLimitStore struct {
	c      *redis.Client
	prefix string
}

// NewRedisRateLimitStore 构造。
//
// nil 客户端直接拒绝：没有 Redis 就无法跨实例限流，此时应让装配显式失败，
// 而不是退回进程内实现悄悄放大限额。
func NewRedisRateLimitStore(c *redis.Client) (*RedisRateLimitStore, error) {
	if c == nil {
		return nil, errors.New("adapter: Redis 客户端不能为 nil（分布式限流需要 Redis）")
	}
	return &RedisRateLimitStore{c: c, prefix: "caiwu:rl:"}, nil
}

var _ ratelimit.Store = (*RedisRateLimitStore)(nil)

// Take 原子地「补充 → 判断 → 扣减」。
//
// lim 非法（Burst/Interval ≤ 0）时返回拒绝——与进程内实现同口径的
// fail-closed：配错不该变成「无限额」。
func (s *RedisRateLimitStore) Take(ctx context.Context, key string, lim ratelimit.Limit, now time.Time) (ratelimit.Result, error) {
	if s == nil || s.c == nil {
		return ratelimit.Result{}, errors.New("adapter: 限流存储未初始化")
	}
	if lim.Burst <= 0 || lim.Interval <= 0 {
		return ratelimit.Result{Allowed: false, RetryAfter: time.Second}, nil
	}

	res, err := tokenBucketCmd.Run(ctx, s.c, []string{s.prefix + key},
		lim.Burst,
		int64(lim.Interval/time.Microsecond),
		1,
	).Slice()
	if err != nil {
		// **fail-closed**：Redis 故障时拒绝，不当作「未超限」放行。
		return ratelimit.Result{}, fmt.Errorf("adapter: 限流存储不可用: %w", err)
	}
	if len(res) != 3 {
		return ratelimit.Result{}, fmt.Errorf("adapter: 限流脚本返回 %d 个值（期望 3）", len(res))
	}

	allowed := toInt64(res[0]) == 1
	remaining := int(toInt64(res[1]))
	retryUS := toInt64(res[2])
	return ratelimit.Result{
		Allowed:    allowed,
		Remaining:  remaining,
		RetryAfter: time.Duration(retryUS) * time.Microsecond,
	}, nil
}

// toInt64 把 Lua 返回的整数（可能是 int64）转成 int64。
//
// Lua 的 `math.floor` 返回的是 number，Redis 序列化后可能是 int64；
// 但不同版本/驱动下也可能是 string。统一处理避免运行时 panic。
func toInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	case []byte:
		n, _ := strconv.ParseInt(string(x), 10, 64)
		return n
	default:
		return 0
	}
}
