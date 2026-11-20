# Redis Key 设计

## 现状（2026-11-21 实测）

**当前 Go 后端没有任何业务 Redis key。**

Redis 仅用于：
- 连接管理与健康检查（`backend/internal/platform/cache/`）
- 限流的分布式存储（`backend/internal/platform/ratelimit/`，多实例时必用）

`cache` 包的注释明确说明：

> 业务缓存键的命名与语义由各域自行定义，本包不提供「万能缓存接口」
> （那会掩盖「哪些数据可以缓存、过期策略是什么」这些必须显式决策的问题）。

## 连接配置

```go
redis.NewClient(&redis.Options{
    Addr:         cfg.Addr,
    Password:     cfg.Password,
    DB:           cfg.DB,
    DialTimeout:  3 * time.Second,
    ReadTimeout:  2 * time.Second,
    WriteTimeout: 2 * time.Second,
    PoolSize:     20,
    MinIdleConns: 5,
})
```

## 限流

**算法**：令牌桶（非固定窗口——固定窗口在边界允许 2× 突发）。

| 实现 | 适用 |
| --- | --- |
| 内存 `Store` | 单实例 |
| Redis `Store` | **多实例必须用**，否则各实例独立计数，实际限额变 N 倍 |

配置项：
- `Burst`：桶容量（最大突发数）
- `Interval`：补充 1 个令牌的间隔（与 Burst 共同决定长期速率）

## 新增 key 的命名约定

将来需要缓存时，遵循：

```
caiwu:{域}:{实体}:{标识}
```

| 示例 | 用途 | TTL |
| --- | --- | --- |
| `caiwu:rl:{route}:{ip}` | 限流计数 | 窗口长度 |
| `caiwu:lock:invoice:{id}` | 账单支付锁 | 30s |
| `caiwu:cache:ledger:{serviceId}` | 服务流水缓存 | 300s + 抖动 |

**硬规则**
- 必须带 `caiwu:` 前缀
- 层级用 `:` 分隔
- **禁止**无 TTL 的 key（锁、计数、缓存都必须过期）
- 缓存 TTL 加 ±10% 随机抖动，避免同时失效

## 锁

- 用 `SET key value NX PX <ms>`，不用 `SETNX` + `EXPIRE`（非原子）
- 解锁必须校验 value（持有者令牌），防误删他人锁

## 当前不用 Redis 的场景

| 场景 | 当前方案 |
| --- | --- |
| 账单并发支付 | `LockManager`（应用层）+ DB 行锁 |
| 幂等 | `finance_idempotency` 表（DB） |
| 会话 | JWT（无状态） |

**为什么不用 Redis 锁**：账单锁与行锁必须和数据库事务同生命周期，Redis 锁无法参与回滚。

## 慢命令禁令

| 禁止 | 替代 |
| --- | --- |
| `KEYS *` | `SCAN` |
| `FLUSHALL` / `FLUSHDB` | 按前缀删 |
| 大 `HGETALL` | `HSCAN` |
| 大 `ZRANGE` | 分页 `LIMIT` |

<!-- TODO: 待人工确认：生产 Redis 是单实例、主从还是集群；是否有 maxmemory 策略 -->
