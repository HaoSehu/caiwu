# 批次 open-api-middleware

**状态**：PASS（代码完成、测试全绿、双审修复完毕）
**建立**：2026-11-21
**前置**：[open-api-auth](open-api-auth.md)（签名算法与规范串，已完成）

## 1. 目标

落地开放 API 的 **HMAC 鉴权中间件本体**，把签名算法接上真实请求：
密钥查询 → Laravel `Crypt` 解密 → 系列判定 → nonce 去重 → 限流 → scope → 注入身份。

本批**只做中间件与装配**，23 个 `open/*` 业务端点留到下一批（`open-services`）。

## 2. 范围（白名单）

允许新建：

- `backend/internal/platform/apauth/laravel_crypt.go` + `_test.go`（密文解密）
- `backend/internal/platform/apauth/nonce.go` + `_test.go`（nonce 一次性消费）
- `backend/internal/platform/apauth/middleware.go` + `_test.go`
- `backend/cmd/adapter/apikey_auth.go` + `_test.go`（密钥查询与用量更新）
- `backend/cmd/adapter/openapi_redis.go`（Redis nonce 与限流适配）
- `backend/cmd/api/openapi_wiring.go` + `_test.go`（装配）
- `backend/db/queries/identity/api_key_auth.sql`

允许修改：

- `backend/cmd/api/routes.go`（新增 `authOpen` 类别与 open 分组装配）
- `backend/internal/platform/config/config.go`（新增 `APP_KEY` / `APP_PREVIOUS_KEYS`）
- `backend/internal/platform/errs/errs.go` + `errs_test.go`（**原卡遗漏**：
  409 重放与 413 body 过大需要新错误码，且该包有「新增常量必须同时进
  `codeStatus` 与 `allDeclaredCodes`」的强制校验，绕不过去）

禁止：`internal/gen/**`、`db/gen/**`、`db/migrations/**`（表已存在）、其它域。

## 3. 关键实现

### 3.1 密钥解密：Laravel `Crypt` 而非 cw1

`identity_api_keys.secret_ciphertext` 是 Laravel `Crypt::encryptString` 的产物：

```
base64( json{ iv: base64(16B), value: base64(密文), mac: hex(HMAC-SHA256(iv||value, key)) } )
key = base64decode(APP_KEY 去掉 "base64:" 前缀)
```

**必须 fail-closed**：解密失败（APP_KEY 错配、列被篡改）→ 按验签失败处理并记日志，
**绝不把密文当明文参与 HMAC**。这是旧实现 `EncryptedApiSecret` 的明确取舍
（`old_backend/app/Casts/EncryptedApiSecret.php:14-18`）。

轮换支持：`APP_PREVIOUS_KEYS` 逗号分隔，逐个试解。

### 3.2 判定顺序（不可调换）

```
存在 → 用户可用 → 禁用/过期 → IP 白名单 → 时间戳 → 签名 → nonce → 限流 → scope
```

两条关键约束（旧实现注释已写明原因）：

1. **签名先于 nonce 消费**：反过来则攻击者可用错签名抢先占用 nonce，
   把用户真实请求判成重放——零成本 DoS。
2. **验签失败不消耗限流配额**：否则攻击者用错签名就能耗尽他人额度。

### 3.3 失败响应

前五类（存在/用户/禁用/过期/IP/时间戳/签名）对外**一律** `401` 且响应体逐字节相同，
只有真实原因进服务端日志（`reason` + `api_id` 的 sha256 前 16 位）。
nonce 重放是 `409`，限流是 `429` + `Retry-After`，scope 不足是 `403`。

### 3.4 nonce 与限流存储

- nonce：Redis `SET caiwu:openapi:nonce:{keyID}:{sha256(nonce)} true NX EX ttl`
- 限流：复用 `platform/ratelimit`，按 `rate_limit_per_minute` 构造 `Limit{Burst: n, Interval: 60s/n}`

**Redis 不可用时 fail-closed**：nonce 写不进去就拒绝请求，不能「存不了就放行」
（否则重放保护静默失效）。限流同理。

### 3.5 身份注入

鉴权成功后把密钥归属用户注入 context：
- `openKeyID`（`uint64`）：密钥 ID，供审计与限流
- `openUserID`（`uint64`）：密钥归属会员 ID，业务 handler 用它做数据归属
- `openScopes`（`[]string`）：已授权的 scope 列表

**不签发 JWT**：开放 API 无会话概念，每次请求独立验签。

## 4. 验收

- [ ] 合法签名通过并注入身份
- [ ] api_id 不存在 / 密钥禁用 / 密钥过期 / 用户禁用 / IP 不在白名单 / 时间戳越界 / 签名错误：
      七种情况响应体**字节相同**
- [ ] nonce 重放返回 409
- [ ] 限流超限返回 429 且带 `Retry-After`
- [ ] scope 不足返回 403
- [ ] Redis 故障时 fail-closed（nonce 与限流都拒绝）
- [ ] 解密失败按验签失败处理，不泄露「密钥损坏」
- [ ] 轮换密钥（`APP_PREVIOUS_KEYS`）能解开旧密文
- [ ] 恒定时间比较（`hmac.Equal`）

## 5. 测试计划

单测（`internal/platform/apauth`）：
- Laravel Crypt 解密：自造密文往返、MAC 不匹配、IV 长度错、非 base64、空串
- nonce：首次通过、二次拒绝、不同密钥独立、Redis 故障拒绝
- 中间件：上表七种失败同响应、成功注入身份、scope 匹配、限流

适配器测（`cmd/adapter`）：
- 密钥查询：不存在返回 nil 不返回 error、禁用/过期字段正确投影
- 用量更新：失败不影响请求（只记日志）

## 6. 风险

- **APP_KEY 必须与 Laravel 一致**：不一致则全部密钥解不开，表现为「所有签名都失败」。
  启动时若配置了 APP_KEY 但格式非法（长度不是 32 字节解码后），直接拒绝启动。
- **nonce 的 TTL 必须 ≥ 时间窗 ×2**：TTL 短于时间窗时，nonce 过期后同一请求可被重放。
  取 `SkewTolerance * 2 = 10 分钟`。
- **限流键必须含密钥 ID**：不含则不同密钥共享额度，一把密钥的滥用会拖垮其它集成商。
- **last_used_at 更新不应阻塞**：失败只记日志，绝不因用量更新失败而拒绝合法请求。

## 7. 与旧实现的差异（必须记录）

| 项 | 旧实现 | Go 实现 | 理由 |
| --- | --- | --- | --- |
| 限流算法 | Laravel `RateLimiter`（固定窗口） | 令牌桶 | 固定窗口在边界允许 2× 突发 |
| 限流存储 | Laravel cache | **进程内**（单实例） | Redis Store 的 Lua 未写；多实例会放大 N 倍，见 §8 |
| 时间戳越界提示 | 单独文案「请校准服务器时间」 | 同左 | 保留：时钟漂移是最常见的接入问题 |
| 密文解密 | `Crypt::decryptString` | 同算法自行实现 | Go 侧无 Laravel |
| 失败响应 | 40100 业务码 | RFC 9457 `IDN_SIGNATURE_INVALID` | 全站统一错误格式 |

## 8. 已知限制

**限流是进程内的**：多实例部署时每个实例独立计数，实际限额 ×N。
接口层已定义为 `apauth.Limiter`，替换实现即可；`platform/ratelimit.Store`
的 Redis Lua 落地后应改用它。这不是遗漏，已记入 QUEUE 的 BLOCKED 清单。

## 9. diff 规模超限的处理

**实际规模**：12 个新增文件约 1260 行 + 9 个修改文件 +281/−36 行。

**为什么没有再拆**：本批是**单一功能边界**——解密、nonce、中间件、装配
四者缺一不可，拆开任何一块都无法独立验收（例如只交解密与 nonce，
没有中间件就无法证明「七类失败同响应」这条核心安全属性）。

**但确实可以拆出一个更小的第一块**，且它是可独立验收的：

| 子批 | 内容 | 可独立验收的证明 |
| --- | --- | --- |
| `open-api-crypt` | `laravel_crypt.go` + `nonce.go` + 测试（约 310 行） | 解密往返 / 篡改拒绝 / 轮换 / nonce 原子性——全部是纯函数与纯存储契约，不依赖 HTTP |
| `open-api-middleware` | `middleware.go` + 装配 + 适配器（约 950 行） | 七类失败同响应 / 限流 / scope / 身份注入 |

**结论**：本批复盘时按两子批记录，但**不追溯拆 commit**——两部分已同时
通过全量测试与 spectest，且中间件依赖解密与 nonce 才能编译。
把它拆成两个 commit 只会让「回滚其中一半」变得不可能（另一半必然编译失败）。
下次从零做同类批次时应先落地 `open-api-crypt`。
