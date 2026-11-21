---
status: current
updated: 2026-11-22
owner: backend-platform
---

# Redis Key 设计

## 现状（2026-11-21 实测）

当前 Go 后端已在用三类业务键（见下文「已在用的键」）：开放 API nonce、
令牌吊销（jti + 主体水位）、管理端双因素（绑定草稿 / 登录挑战 / 代登录兑换码）。

Redis 除此之外仅用于：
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
| `caiwu:openapi:nonce:{keyID}:{sha256(nonce)}` | 开放 API 重放保护（一次性消费） | 600s |

### 已在用的键

| 键 | 写入方 | TTL | 说明 |
| --- | --- | --- | --- |
| `caiwu:openapi:nonce:{keyID}:{sha256(nonce)}` | `adapter.OpenAPINonceStore.SetNX` | 600s | 值为 `"1"`；`SET ... NX PEMX` 单命令原子占位。**键里是 nonce 的 sha256**，不是原文——nonce 是客户端可控的任意字符串，直接拼键会制造大键并在键列表里泄露客户端输入。TTL 必须 ≥ 时间窗 ×2（当前 600s vs ±300s），否则 nonce 过期后同一请求可被重放 |
| `caiwu:authz:revoked:*` | `authz.Manager` / `cache.RevokerAdapter` | 随令牌 exp | 令牌吊销（jti 黑名单）与主体水位 |
| `caiwu:idempotency:*` | 幂等中间件 | 见配置 | 幂等键占位 |
| `caiwu:auth:admin_mfa_setup:{adminID}` | `adapter.IdentityMFAStore.PutSetupSecret` | 600s | MFA 绑定草稿（**只存 TOTP 密钥明文**，仅在「已生成、待确认」的 10 分钟内存在；确认后加密落库并删除草稿）。键里是管理员 ID（服务端生成），不含客户端输入 |
| `caiwu:auth:admin_mfa_challenge:{sha256(token)}` | `adapter.IdentityMFAStore.PutChallenge` / `TakeChallenge` | 300s | 登录第二步的一次性挑战。值为 `{admin_id, ua_digest, issued_at}`——**不含任何可直接使用的凭据**；UA 摘要是归一化后的 sha256（IP 刻意不绑定，见 `internal/identity/mfa.go`）。消费走 `GETDEL`，取即删、失败不复活 |
| `caiwu:auth:admin_login_as:{sha256(code)}` | `adapter.IdentityMFAStore.PutCode` / `TakeCode` | 120s | 代登录一次性兑换码。值为 `{user_id, admin_id, ua_digest, issued_at}`。同样 `GETDEL` 消费；键里是摘要而非原文（原文是 256 bit 随机 base64url，出现在管理端响应与客户端 postMessage 里各一次） |
| `caiwu:vnc:v1:ticket:{sha256(ticket)}` | `adapter.RedisVNCStore.PutTicket` / `TakeTicket` | 300s | VNC 一次性票券。值为 `{uid, sid, up}`——`up` 是 relay 建连参数（可能含 VNC 密码），**只在存储里**。消费走 `GETDEL`（Redis ≥ 6.2）：取即删，并发兑换至多一次成功。键里是 sha256 摘要，不是票券原文（原文是 64 位小写十六进制，出现在 `GET /client/services/{id}/vnc_ticket` 的响应里一次） |
| `caiwu:vnc:v1:used:{sha256(ticket)}` | `adapter.RedisVNCStore.PutTicket` / `HasTombstone` | 900s | 票券墓碑：值为 `"1"`，与票券键**同一 TxPipeline** 写入。唯一用途是把 `GET /client/vnc_tickets/{ticket}` 的 404（从未签发）与 410（曾签发但已过期/已兑换）区分开。TTL 必须严格大于票券 TTL（900s > 300s），由 `vnc.TombstoneTTL()` 单点定义 |
| `caiwu:vnc:v1:session:{sha256(token)}` | `adapter.RedisVNCStore.PutSession` | 60s | relay 一次性会话令牌。值为 `{uid, sid, up}`。只写不读：消费方是 relay 进程（**仓库内尚无 `cmd/vnc-relay`**，见 `internal/vnc/doc.go` 的解除条件）。令牌原文是 48 位十六进制，只在兑换响应里出现一次 |

**硬规则**
- 必须带 `caiwu:` 前缀
- 层级用 `:` 分隔
- **禁止**无 TTL 的 key（锁、计数、缓存都必须过期）
- **一次性凭证的键里放 sha256 摘要**，不放假文明文（nonce、MFA 挑战、代登录兑换码三处一致）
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
