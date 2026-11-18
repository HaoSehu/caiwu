// Package cache 提供 Redis 连接与健康检查。
//
// 设计依据：
//   - docs/ENGINEERING.md §2「数据访问：Asynq（Redis）」、§5「密钥只从环境变量读取」
//   - docs/API-DESIGN.md §2.5「/readyz 就绪探针：DB + Redis 可连通才 200」
//
// 职责边界：只做「连接生命周期 + 健康检查 + 少量通用原语」。
// 业务缓存键的命名与语义由各域自行定义，本包不提供「万能缓存接口」
// （那会掩盖「哪些数据可以缓存、过期策略是什么」这些必须显式决策的问题）。
package cache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/platform/config"
)

// Open 建立 Redis 客户端并做一次连通性验证。
//
// 与 db.Open 同理：`redis.NewClient` 不建立连接，必须 ping 才能暴露配置错误。
func Open(ctx context.Context, cfg *config.RedisConfig) (*redis.Client, error) {
	c := redis.NewClient(&redis.Options{
		Addr:     cfg.Addr,
		Password: cfg.Password,
		DB:       cfg.DB,
		// 超时：避免 Redis 卡住时拖垮整个请求链路
		DialTimeout:  3 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
		// 连接池：默认值偏小，按常见并发量放大
		PoolSize:     20,
		MinIdleConns: 5,
	})

	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := c.Ping(pingCtx).Err(); err != nil {
		// 关闭失败不掩盖主错误：用 errors.Join 保留两者（都是 error）
		if cerr := c.Close(); cerr != nil {
			return nil, fmt.Errorf("cache: 连接失败: %w", errors.Join(err, cerr))
		}
		return nil, fmt.Errorf("cache: 连接失败: %w", err)
	}
	return c, nil
}

// Check 是就绪检查：Redis 可连通返回 nil。
//
// **必须区分 nil 客户端**：nil 表示「没配置 Redis」，
// 静默当成健康会让 /readyz 在依赖缺失时报 200。
func Check(ctx context.Context, c *redis.Client, timeout time.Duration) error {
	if c == nil {
		return errors.New("cache: Redis 客户端为 nil")
	}
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.Ping(pingCtx).Err()
}

// RevokerAdapter 把 Redis 客户端适配成 authz.RedisClient。
//
// 放在这里而不是 authz 包内：authz 不绑定具体 Redis 库（见其包注释），
// 由装配层提供适配。这样 authz 可单测，也不必拖入 go-redis 的生活周期。
//
// **三个原语都必须是原子的**：
//   - SetNXAt  → `SET key val NX EXAT <ts>`
//   - MGet     → `MGET k1 k2`
//   - SetMaxIntAt → Lua（max(旧值,新值) + EXAT），见 setMaxIntScript
type RevokerAdapter struct {
	c *redis.Client
}

// NewRevokerAdapter 构造适配器。
func NewRevokerAdapter(c *redis.Client) (*RevokerAdapter, error) {
	if c == nil {
		return nil, errors.New("cache: Redis 客户端不能为 nil")
	}
	return &RevokerAdapter{c: c}, nil
}

// SetNXAt 实现 authz.RedisClient。
//
// **必须用 EXAT（绝对秒），不能用 EX/PX（相对时长）**（第一道 B-2 / 红队 R-1）：
// `time.Until(expireAt)` 是 `expireAt − 本机now`，时钟快的实例算出的时长偏短，
// 吊销条目会提前消失，令牌在末尾 δ 内复活——R-1 的修复会在这一行被抵消。
// `SetArgs` 直接下发 `NX EXAT <unix>`，寿命只由 token 的 exp 与 Redis 服务器时钟决定。
func (a *RevokerAdapter) SetNXAt(ctx context.Context, key, value string, expireAt time.Time) (bool, error) {
	if expireAt.IsZero() {
		return false, errors.New("cache: SetNXAt 需要明确的过期时刻")
	}
	// **不做「已过期即跳过」的本机时钟判断**（红队 F-1）：
	// `if !expireAt.After(time.Now())` 正是 R-1 的原始形态——时钟快的实例会把
	// 「其实还没过期」的时刻误判成过去，于是静默不写，吊销失效。
	// 直接下发 EXAT：若时刻真在过去，Redis 自己会立即删 key（无害）；
	// 若调用方时钟只是偏移，`MIN_WATERLINE_TTL` 的下限保护（见 authz 包与 Lua）
	// 与存储侧时钟会兜住。**判断是否过期只能由存储侧做。**
	res, err := a.c.SetArgs(ctx, key, value, redis.SetArgs{
		Mode: "NX",
		TTL:  0, // TTL 与 ExpireAt 互斥，置 0
		// ExpireAt 走 EXAT（Redis ≥6.2）。go-redis 会拼成 `SET key val NX EXAT <unix>`。
		ExpireAt: expireAt,
	}).Result()
	if err != nil {
		// go-redis 在 NX 未命中时返回 redis.Nil
		if errors.Is(err, redis.Nil) {
			return false, nil
		}
		return false, err
	}
	return res == "OK", nil
}

// MGet 实现 authz.RedisClient。
func (a *RevokerAdapter) MGet(ctx context.Context, keys []string) (values []string, found []bool, err error) {
	res, err := a.c.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, nil, err
	}
	values, found = normalizeMGet(res)
	return values, found, nil
}

// normalizeMGet 把 go-redis 的 MGET 结果（[]any，nil 表示 key 不存在）
// 转成 (values, found) 两个等长切片。
//
// 抽成独立函数是为了**可单测**：真实 Redis 不可用时，这段转换逻辑
// 仍应被验证——它决定了「key 存在但值不可读」这类边界是否被正确归类。
func normalizeMGet(res []any) (values []string, found []bool) {
	values = make([]string, len(res))
	found = make([]bool, len(res))
	for i, v := range res {
		if v == nil {
			continue
		}
		sv, ok := v.(string)
		if !ok {
			// 非字符串值（如被外部写成整数）：视为「存在」，由上层按损坏处理
			found[i] = true
			continue
		}
		values[i], found[i] = sv, true
	}
	return values, found
}

// setMaxIntScript 原子实现「值与过期时刻都取 max」。
//
// 为什么必须 Lua：若拆成 GET → 比较 → SET，两次往返回之间另一个实例
// 可能写入更大的值，从而被覆盖（水位被写低 = 吊销范围缩小）。
//
// **TTL 也必须取 max**（红队 A-1）：若后写方来自时钟慢的实例，
// 它的 expireAt 更早；无条件覆盖会让水位的 `before` 值提前退化或消失。
// maxWaterlineSkew 是水位线**值**允许的最大时钟偏斜。
//
// 取 5 分钟：远大于正常 NTP 偏差（秒级），又远小于「禁用后仍能用一小时」的程度。
// 落后超过它的实例会写偏高的水位（偏严），这是可接受的方向。
const maxWaterlineSkew = 5 * time.Minute

// setMaxIntScriptSrc 是脚本文本本身。
//
// 单独抽成常量是为了让测试能直接断言脚本内容（§4.2：生产逻辑要有直测），
// 否则只能靠真实 Redis 才能验证「TTL 取 max / 用服务端 TIME」这两条保护存在。
const setMaxIntScriptSrc = `
local cur = redis.call('GET', KEYS[1])
local want = tonumber(ARGV[1])
local set = want
local exp = tonumber(ARGV[2])

-- 下限保护（红队 A-1）：用**存储侧时钟**把过期时刻抬到
-- max(请求值, serverNow + minTTL)。调用方时钟落后时，它算出的 exp
-- 可能在服务端看来已过去 —— 那会让 SET ... EXAT 立即删 key，
-- 禁用/改密码完全失效。minTTL 由 ARGV[3] 传入（毫秒转秒）。
local t = redis.call('TIME')
local serverNow = tonumber(t[1])
local minTTL = tonumber(ARGV[3])
if exp < serverNow + minTTL then exp = serverNow + minTTL end

-- 值下限保护（第二道终审发现）：水位线**值**也必须以存储侧时钟为准。
--
-- 攻击路径：掉队实例时钟落后 δ（VM 暂停 / NTP 失败），它写 before = 本地now，
-- 比真实时刻小 δ 秒。于是「禁用用户」只覆盖到 δ 秒之前签发的令牌，
-- 这 δ 秒内签发的令牌在禁用后**仍然可用** —— 禁用变成静默 no-op。
--
-- 修法：把 want 抬到 serverNow - maxSkew。maxSkew 是**允许的最大时钟偏斜**
-- （由 ARGV[4] 传入的秒数）。落后超过 maxSkew 的实例会写一个偏高的水位
-- ——「偏严」是安全的（多吊销几秒内的令牌，用户重新登录即可），
-- 「偏松」才是危险的（禁用无效）。
local maxSkew = tonumber(ARGV[4])
local floorVal = serverNow - maxSkew
if want < floorVal then
  want = floorVal
  if set < floorVal then set = floorVal end
end

if cur then
  local old = tonumber(cur)
  if not old then
    return redis.error_reply('waterline corrupted')
  end
  if old > want then set = old end
  local curExp = redis.call('EXPIRETIME', KEYS[1])
  if curExp and curExp > exp then exp = curExp end
end
redis.call('SET', KEYS[1], set, 'EXAT', exp)
return set
`

var setMaxIntScript = redis.NewScript(setMaxIntScriptSrc)

// SetMaxIntAt 实现 authz.RedisClient：max(现有值, value) 且设置绝对过期时刻。
func (a *RevokerAdapter) SetMaxIntAt(ctx context.Context, key string, value int64, expireAt time.Time, minTTL time.Duration) (int64, error) {
	// ARGV[3] 是水位最小存活秒数：**由调用方传入**，本包不定义、不手抄。
	// 这样 cache 不依赖 authz（第一道 G-2 指出的回滚顺序问题随之消失）。
	res, err := setMaxIntScript.Run(ctx, a.c, []string{key}, value, expireAt.Unix(),
		int64(minTTL/time.Second), int64(maxWaterlineSkew/time.Second)).Int64()
	if err != nil {
		return 0, err
	}
	return res, nil
}
