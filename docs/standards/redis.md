---
status: current
updated: 2026-11-22
owner: docs-governance
---

# Redis 规范

客户端：`github.com/redis/go-redis/v9 v9.14.1`

## Key 命名

```
caiwu:{域}:{实体}:{标识}
```

| 示例 | 用途 | TTL |
| --- | --- | --- |
| `caiwu:sess:{userId}` | 会话 | 与 token 一致 |
| `caiwu:lock:invoice:{invoiceId}` | 账单支付锁 | 30s |
| `caiwu:rl:{route}:{ip}` | 限流计数 | 窗口长度 |
| `caiwu:cache:ledger:{serviceId}` | 服务流水缓存 | 300s |

**硬规则**
- 必须带 `caiwu:` 前缀，避免与同实例其他应用冲突
- 层级用 `:` 分隔，不用 `_` 或 `-`
- **禁止**无 TTL 的缓存 key（锁、计数器、缓存都必须过期）

## 数据结构选型

| 需求 | 结构 | 理由 |
| --- | --- | --- |
| 简单缓存 | `String` | 最省内存 |
| 对象多字段 | `Hash` | 可单独更新字段 |
| 排行榜 | `ZSet` | 天然有序 |
| 去重/判重 | `Set` | O(1) 判断 |
| 队列 | `List` / `Stream` | Stream 支持消费组 |
| 计数/限流 | `String` + `INCR` | 原子 |

## TTL

- 所有缓存 key **必须有 TTL**
- 锁的 TTL 必须大于业务最长执行时间，且需续期机制
- 缓存 TTL 加随机抖动（±10%），避免同时失效

## 连接池

```go
&redis.Options{
    PoolSize:     20,           // 按并发量调整
    MinIdleConns: 5,
    DialTimeout:  5 * time.Second,
    ReadTimeout:  3 * time.Second,
    WriteTimeout: 3 * time.Second,
}
```

## 慢命令禁令

| 禁止 | 原因 | 替代 |
| --- | --- | --- |
| `KEYS *` | O(N) 阻塞 | `SCAN` 游标 |
| `FLUSHALL` / `FLUSHDB` | 清空全库 | 按 key 前缀删 |
| `HGETALL` 大 hash | 阻塞 | `HSCAN` |
| 大 `ZRANGE` | 内存峰值 | 分页 `ZRANGE ... LIMIT` |

## 锁

- 用 `SET key value NX PX <ms>`，不用 `SETNX` + `EXPIRE`（非原子）
- 解锁必须校验 value（持有者令牌），防误删他人锁
- 锁超时后业务可能仍在执行，需幂等兜底

## 测试

- 单测用 `miniredis`（若引入）或替身接口
- 实库测试连隔离实例，不连业务 Redis

<!-- TODO: 待人工确认：是否使用集群模式、是否有主从 -->
