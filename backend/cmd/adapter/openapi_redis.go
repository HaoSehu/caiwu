// 开放 API 鉴权的 Redis 适配器。
//
// # 为什么拆成两个独立类型
//
// nonce 与限流是两件事，但都依赖 Redis、都在鉴权路径上、都必须 fail-closed。
// 放一起便于在本文件集中说明「哪些故障会导致请求被拒」。
//
// # fail-closed 的具体含义
//
// 两者在存储故障时都**返回错误**，由中间件转成 5xx。绝不做以下任何一种：
//   - 当作「未重放」放行（等于关掉重放保护）
//   - 当作「未超限」放行（等于关掉限流）
//   - 降级到进程内计数（多实例下限额被放大 N 倍，且 nonce 完全失去意义）
package adapter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// OpenAPINonceStore 实现 apauth.NonceSetNX。
type OpenAPINonceStore struct {
	c *redis.Client
}

// NewOpenAPINonceStore 构造；nil 客户端直接拒绝。
//
// **不允许 nil**：拿不到 Redis 就没有重放保护，此时应在装配层让
// 开放 API 整体不可用，而不是构造一个「总是放行」的守卫。
func NewOpenAPINonceStore(c *redis.Client) (*OpenAPINonceStore, error) {
	if c == nil {
		return nil, errors.New("adapter: Redis 客户端不能为 nil（开放 API 需要重放保护）")
	}
	return &OpenAPINonceStore{c: c}, nil
}

var _ apauth.NonceSetNX = (*OpenAPINonceStore)(nil)

// SetNX 用单条 `SET key val NX PX ttl` 原子占位。
//
// **必须是单命令**：拆成 EXISTS + SET 会让两个并发请求同时看到「不存在」
// 然后都写入，nonce 就被消费两次。
func (s *OpenAPINonceStore) SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, errors.New("adapter: nonce TTL 必须为正")
	}
	ok, err := s.c.SetNX(ctx, key, value, ttl).Result()
	if err != nil {
		return false, fmt.Errorf("adapter: nonce 占位失败: %w", err)
	}
	return ok, nil
}

// OpenAPIRateLimiter 实现 apauth.Limiter，复用 platform/ratelimit 的令牌桶。
//
// # 为什么用令牌桶而不是固定窗口
//
// 固定窗口在边界允许 2× 突发（窗口末尾打满 + 下窗口开头再打满）。
// 令牌桶以恒定速率补充，长期平均严格等于配置值，同时允许受控突发。
//
// # 多实例
//
// 通过 `ratelimit.AllowChecker` 抽象：装配层有 Redis 时注入 DistributedChecker
// （跨实例一致），否则退回 MemoryChecker。不再硬绑进程内实现
// （RATELIMIT-OPENAPI-INPROCESS-01）。
type OpenAPIRateLimiter struct {
	limiter ratelimit.AllowChecker
}

// NewOpenAPIRateLimiter 构造。limiter 由装配层传入（Redis 或进程内），便于测试注入。
func NewOpenAPIRateLimiter(limiter ratelimit.AllowChecker) (*OpenAPIRateLimiter, error) {
	if limiter == nil {
		return nil, errors.New("adapter: 限流器不能为 nil")
	}
	return &OpenAPIRateLimiter{limiter: limiter}, nil
}

var _ apauth.Limiter = (*OpenAPIRateLimiter)(nil)

// maxPerMinute 是单密钥每分钟请求数的**读取侧**上限。
//
// 与旧实现对齐（`AuthenticateOpenApi.php:291` 与 `ApiKeyService.php:544`
// 两层都钳到 600）。为什么必须有读取侧钳制：
//
//   - 列类型是 `SMALLINT UNSIGNED`，上限 65535。一旦被写成 65535
//     （DBA 手工修正 / 迁移回填 / 绕过旧写入路径的工具），
//     令牌桶容量就变成 65535——单密钥可瞬时打爆服务；
//   - 叠加「限流是进程内」后放大倍数是 `65535 × 实例数`。
//
// 旧系统写入侧已钳到 600，所以现有数据大概率安全；但**不能靠上游写入
// 路径的正确性来保证本侧的安全**——读取侧独立钳制是唯一可靠的保证。
const maxPerMinute = 600

// Allow 按密钥 ID 限流。
//
// perMinute 来自密钥配置（`identity_api_keys.rate_limit_per_minute`）。
// 换算成令牌桶：容量 = perMinute，每 (60s / perMinute) 补充一个令牌。
// 长期平均速率恰好是 perMinute 次/分钟，同时允许最多 perMinute 个瞬时突发
// ——后者是必要的：集成商一次批量拉取就可能在 1 秒内打满配额。
//
// key 里带 `openapi:` 前缀与密钥 ID：不带前缀会与其它限流器的键空间
// 混在一起；不带密钥 ID 会让所有集成商共享一份配额，一把密钥的滥用
// 会拖垮其它人。
func (l *OpenAPIRateLimiter) Allow(ctx context.Context, keyID uint64, perMinute int) (bool, time.Duration, error) {
	if perMinute <= 0 {
		// 配置异常（列有 CHECK > 0，理论不可达）：拒绝而不是放行。
		return false, time.Minute, nil
	}
	// 读取侧钳制：见 maxPerMinute 的注释。钳到 600 而不是拒绝请求，
	// 因为「配置写大了」不该让该密钥完全不可用。
	if perMinute > maxPerMinute {
		perMinute = maxPerMinute
	}
	lim := ratelimit.Limit{
		Burst:    perMinute,
		Interval: time.Duration(int64(time.Minute) / int64(perMinute)),
	}
	res, err := l.limiter.Allow(ctx, fmt.Sprintf("openapi:key:%d", keyID), lim)
	if err != nil {
		// 存储故障 fail-closed：放行会让限流形同虚设。
		return false, time.Minute, err
	}
	return res.Allowed, res.RetryAfter, nil
}
