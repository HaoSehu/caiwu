# 审查报告（第 2 道：红队视角）

- 审查对象：开放 API HMAC 鉴权中间件
- 审查方式：只读 + 攻击构造，未参与实现
- 快照：2026-11-21 04:49（审查期间文件被并行修改 4 次，本报告以 04:49 版本为准）

**快照哈希（可复现）**

```
ecb6bb81172e2367a75fc7c385eb783b  cmd/api/routes.go
0990fe9111fa902b1c242547cc0c7c8c  cmd/api/openapi_wiring.go
e4b6ab0a69f94cc0057bc088f10ae78d  internal/platform/apauth/middleware.go
1f2e07b74b471402e5f8aa4d93d46e47  internal/platform/apauth/laravel_crypt.go
1ef4ec6d9ae32b25c7661e8f7167ac37  internal/platform/apauth/nonce.go
5e78b75c8a007f70be2743ebf34c5ed2  cmd/adapter/openapi_redis.go
ff7431d7f5d48421f063b43b2186e4a7  cmd/adapter/apikey_auth.go
```

---

## 结论

**REQUEST_CHANGES**

核心密码学实现（Laravel 解密、HMAC 比较、规范串）质量高，fail-closed 贯彻得彻底，判定顺序与旧实现逐条一致。**不建议 BLOCK**：没有发现「立即失守」的漏洞。

但存在 **1 个高危攻击面**（空 secret 可被完全伪造）、**2 个中危运维回归**（限流上限钳制丢失、`last_used_at` 更新时机），以及**契约层大面积虚假声明**（27/27 open 端点标 `x-implemented: true`，但 25 个实际返回 503，且 spec 未声明 503 响应）。这些必须在对外交付前修正。

---

## 攻击面发现（按严重度）

### 严重

无。

> 说明：最初的怀疑「nonce TTL 与时间窗组合留出重放窗口」经精确计算**不成立**，详见下文「重放与 nonce」。重放保护的基本设计是对的。

---

### 高

#### H-1　解密后的 secret 为空串时，攻击者无需任何密钥即可伪造签名

**位置**：`internal/platform/apauth/middleware.go:260-284`

```go
secret, err := m.deps.Decrypt.Decrypt(key.SecretCiphertext)
if err != nil {
    m.fail(w, r, creds.APIID, "secret_decrypt_failed")
    return
}
// ← 这里没有 if secret == "" 的检查
...
if !Verify([]byte(secret), canonical, creds.Signature) { ... }
```

`Verify` 直接 `hmac.New(sha256.New, secret)`。当 `secret == ""` 时，HMAC 密钥是空字节串——**任何能计算 `HMAC-SHA256(key="", canonical)` 的人都能通过验签**，而 canonical 串完全由公开信息（method/path/query/host/timestamp/nonce/body）构成。

**复现（已实测）**

```go
canonical := "GET\n/api/v1/open/invoices\n\napi.example.com\n1700000000\nnonce\ndigest"
mac := hmac.New(sha256.New, []byte(""))
mac.Write([]byte(canonical))
// signature = 0fb4c582acd24fa9e2bccf07e0e4908e43b2a29ae36101334a1c85797101ad76
// Verify([]byte(""), canonical, 该签名) == true
```

**触发条件**（三者任一即可让 DB 中出现「解密后为空」的行）

1. `secret_ciphertext` 是 `Crypt::encryptString("")` 的合法密文。Laravel 的 PKCS#7 对空串填充整整一个块，解密 + `pkcs7Unpad` 后得到 `""`，**不报错**。
2. 迁移脚本把明文误写成空串后再加密。
3. 旧 Laravel 系统（仍在运行，`ApiKeyService` 与 Go 共用 `identity_api_keys`）出现脏数据。

**影响**：攻击者只需一把**有效的 api_id**（`AKID` + 16 位 base62，是对外公开标识，会出现在集成商代码、浏览器、日志、工单里），不需要任何 secret，即可通过完整鉴权，以该密钥归属用户身份读写其数据。且该签名对**所有**空 secret 的密钥通用。

**为什么不是严重**：正常写入路径（`old_backend/app/Services/Client/V2/ApiKeyService.php:40` `SECRET_RANDOM_LENGTH = 32`）不会产生空 secret，属于「脏数据 + 缺少防御性检查」的组合。但密钥体系的正确做法是**纵深防御**：最后一层不信任上游数据的合法性。

**建议**

```go
secret, err := m.deps.Decrypt.Decrypt(key.SecretCiphertext)
if err != nil { m.fail(...); return }
// 新增：secret 为空或过短一律拒绝（合法 secret 至少 32 字符）
if len(secret) < minSecretLen {
    m.fail(w, r, creds.APIID, "secret_empty_or_too_short")
    return
}
```

`minSecretLen` 建议取 16 或 32（旧实现为 32 位随机 + `sk_live_` 前缀）。同时建议在 `laravel_crypt_test.go` 增加一条用例：`Decrypt(encryptForTest(key, ""))` 应能解出空串，**并在中间件层被拒绝**（证明防御生效，而不是证明解密器不能解空串）。

---

### 中

#### M-1　限流上限钳制丢失（相对旧实现的行为回归）

**位置**：`cmd/adapter/openapi_redis.go:97-107`

```go
if perMinute <= 0 {
    return false, time.Minute, nil
}
lim := ratelimit.Limit{
    Burst:    perMinute,                                        // 直接使用 DB 值，无上限
    Interval: time.Duration(int64(time.Minute) / int64(perMinute)),
}
```

**旧实现有两层钳制**

```php
// old_backend/app/Http/Middleware/AuthenticateOpenApi.php:291-293
$max = max(1, (int) config('open_api.max_rate_limit', 600));
$perMinute = max(1, min((int) $apiKey->rate_limit_per_minute, $max));

// old_backend/app/Services/Client/V2/ApiKeyService.php:532-544
// 写入时也已 min($value, $max)
```

Go 版**只在写入侧**（当前根本没有写入端点，`handleCreateAPIKey` 返回 404）没有钳制，**读取侧也没有**。

**风险**

- `rate_limit_per_minute` 是 `SMALLINT UNSIGNED`，上限 65535。一旦该列被写成 65535（旧系统配置变更 / DBA 手工修正 / 迁移回填），令牌桶 `Burst = 65535`，单密钥可瞬时打 65535 个请求。
- 叠加「限流是进程内」+「多实例 × N」+「验签失败不消耗配额」，实际放大倍数 = `65535 × N`。
- 旧系统写入侧已钳制到 600，所以**当前数据大概率安全**；但读取侧不设防意味着任何绕过旧系统的写入路径都会直接生效。

**建议**：在 `OpenAPIRateLimiter.Allow` 内加读取侧钳制，值从配置读（与旧实现同名 `max_rate_limit`，默认 600）：

```go
const maxPerMinute = 600
if perMinute > maxPerMinute { perMinute = maxPerMinute }
```

#### M-2　`last_used_at` 在「配额耗尽」后不再更新，运维会误判密钥闲置

**位置**：`internal/platform/apauth/middleware.go:305-340`（限流在 305，`TouchUsage` 在 335）

判定顺序是「限流 → scope → TouchUsage」。后果：

- 正常集成商若持续打满配额（这是**最常见的生产状态**：批量同步任务），一旦触发 429，之后的请求都在第 305 行返回，`TouchUsage` 永不执行。
- 结果是 `last_used_at` 停留在「最后一次未超限的成功请求」时刻。若集成商改为长期满速运行，`last_used_at` 会看起来越来越旧。
- 控制台（`internal/identity/apikey.go:71` `LastUsedAt`）会展示这个字段，运维据此判断「这把密钥还要不要保留」时会得出错误结论。

**建议**（择一）

1. 把 `TouchUsage` 提到限流之前——代价是 429 请求也会写库（放大写压力，不推荐）。
2. 限流拒绝时也异步 `TouchUsage`（`context.WithoutCancel` + goroutine），保持「失败不影响响应」的语义。
3. 明确文档化「`last_used_at` 只在成功请求时更新」，并让控制台文案写明（成本最低，但运维仍需知道）。

#### M-3　`openBillingRoutes` 依赖 chi.Walk 的字符串格式，键失配时静默降级为 503

**位置**：`cmd/api/openapi_wiring.go:210-241`

```go
var handler http.Handler = notWiredHandler(rt.domain)   // 默认 503
if rt.wired && h.openBilling != nil {
    if strings.HasPrefix(rt.path, "/open/invoices") {
        if real, ok := openBillingRoutes(h.openBilling)[rt.key()]; ok {
            handler = real                              // 只有键精确匹配才替换
        }
    }
}
```

`openBillingRoutes` 用 `chi.Walk` 拿到的 `method + " " + route` 作为键，与 `apiRoute.key()` 比对。当前 chi v5.5.0 下两者一致（实测 `/open/invoices` 无前缀无尾斜杠），**接线是正确的**。但：

- 三层嵌套 `if` 全部失败时**静默**保留 503 桩，没有任何日志。
- 同时 `apiRoutes` 里这两条标 `wired=true`，`countRoutes` 会统计进 `wired`，启动日志显示「已接线」。
- 于是出现「spec 说 `x-implemented: true` + 路由表标 `wired=true` + 启动日志说已接线 + 实际返回 503」的四重矛盾，且**没有任何测试会发现**（见「测试盲区」T-1）。
- 触发条件：chi 升级改变 Walk 输出格式、`MountOpen` 里路径改名、`strings.HasPrefix` 与实际路径不同步。

**建议**

1. `openBillingRoutes` 返回映射后，对每条 `rt.wired==true` 的 open 路由断言「必须命中」，未命中直接 `return error`（`mountOpenRoutes` 改为返回 error，由 `mountAPIRoutes` 上抛），而不是退化到 503。
2. 加一条测试：用真实 `OpenBillingHandler` + 真实 `apiRoutes`，断言两条 invoices 路由的 handler 类型不是 `http.HandlerFunc(notWiredHandler)` 的产物（可用 `fmt.Sprintf("%p")` 或给 notWiredHandler 打标记）。

#### M-4　验签失败路径完全不消耗配额，构成 CPU + DB 的免费放大器

**位置**：`internal/platform/apauth/middleware.go:203-302`

「验签失败不消耗限流配额」是**正确的设计**（否则攻击者用错签名耗尽他人额度），但它把成本放在了限流**之前**。攻击者持有一个有效 api_id（公开标识）即可：

| 步骤 | 成本 | 是否被限流 |
| --- | --- | --- |
| 1. 解析头 | 正则 ×2 | 否 |
| 2. `LookupByAPIID` | **1 次 DB 往返**（`uk_api_id` 索引） | 否 |
| 3. 状态/IP/时间戳 | 纯计算 | 否 |
| 4. `Decrypt` | AES-CBC + HMAC | 否 |
| 5. `Verify` | HMAC-SHA256 | 否 |
| 6. `Claim`（nonce） | Redis 往返 | **不会到达**（签名已失败） |

实测单次解密+验签约 2.25 µs（本机），单核理论 44 万次/秒——CPU 不是瓶颈，**DB 才是**：每个错签名请求都产生一次 `identity_api_keys` 查询。若 DB 连接池上限 50，攻击者用几百 QPS 即可耗尽连接池，拖垮**全部**业务（不只是开放 API）。

**建议**（按性价比排序）

1. **novelty 限流**：对「验签失败」按 `api_id_hash + IP` 做独立的失败计数（如 1 分钟 20 次），超限直接 401（不告诉对方是被限流）。这不会让攻击者耗尽**合法**额度，因为计数键含 IP。
2. **IP 级前置限流**：在 `mountOpenRoutes` 外层套一层按 IP 的 `ratelimit.SiteIP` 粗粒度限制，先挡住绝大部分扫描。
3. 至少在文档与告警里记录这个面：`LookupByAPIID` 的 QPS 应设告警阈值。

#### M-5　27/27 open 端点「标 true 但返回 503」，且 spec 未声明 503

**位置**：`api/openapi.yaml`（open 段 9312-10060 行）与 `cmd/api/routes.go:342-367`

实测统计（脚本比对 spec 与 `openScopeMap`）：

| 指标 | 结果 |
| --- | --- |
| open 端点数 | 27 |
| `x-implemented: true` | 27（**100%**） |
| 实际返回 200 的 | 2（`GET /open/invoices`、`GET /open/invoices/{id}`） |
| 实际返回 503 的 | **25** |
| spec 中声明了 `503` 响应的 | **0 / 27** |
| spec 中声明了 `401` 响应的 | 1 / 27 |
| spec 中声明了 `429` 响应的 | 1 / 27 |
| spec 中声明了 `403` 响应的 | **0 / 27** |

**从第三方集成商角度的实际后果**

1. 按文档写代码 → 拿到 503，但 spec 里根本没有 503 这个响应码，客户端 SDK 会把 503 当未知错误。
2. spec 的 `x-implemented` 语义说明（第 22-26 行）确实写了「open 端 true 表示鉴权链路可用，业务投影未落地返回 503」——这是一个**合理的设计意图**，但：
   - 集成商通常不读 spec 的顶层 description；
   - 真正的接口级契约（`responses`）里没有 503，等于**在机器可读的部分撒谎**；
   - `x-implemented: true` 是机器可读的布尔，而「鉴权可用」是散文，两者语义打架。
3. 更实际的问题：**401/429/403 几乎全缺**。这意味着即使业务上线，集成商也无法从 spec 生成正确的错误处理代码。

**判定：这比标 false 更糟还是更好？**

- 比标 `false` **好**：`false` 会让客户端根本不生成该端点，而集成商确实可以先用它联调签名。
- 但与当前写法（标 true + 无 503 声明）相比，**正确做法是两者都做**：保留 `true`（表达鉴权可用），同时给每个 open operation 补 `503`（表达当前返回码），并在 description 里写明「业务上线后返回 200」。这样机器和人都不会误判。

**建议**：给 27 个 open operation 统一补 `'503': $ref: '#/components/responses/ServiceUnavailable'`（该 response 组件已在 `/readyz` 处定义，可直接复用）；同时补齐 `401` 与 `429`（几乎所有 open 端点都会返回）。这是一次脚本化的 spec 修改，成本低、收益高。

---

### 低

#### L-1　`APP_PREVIOUS_KEYS` 无回收期限，构成长期有效面

**位置**：`internal/platform/apauth/laravel_crypt.go:76-92`、`internal/platform/config/config.go:52,320`

攻击者**不能**用旧 APP_KEY 伪造签名——`Decrypt` 只作用于**DB 里的** `secret_ciphertext`，请求里不携带密文。这一点实现是正确的，值得肯定。

但存在真实的持续性风险：

- 凡是历史上用旧密钥加密的 `secret_ciphertext` 行，只要旧密钥还在 `APP_PREVIOUS_KEYS` 里，就**永久**可解密、永久有效。
- 系统里**没有任何机制**强制「轮换后重加密所有存量行」或「旧密钥到期提醒」。
- 若旧 APP_KEY 曾泄露（例如它同时是 Laravel 的 `APP_KEY`，用于 session/cookie 加密），攻击者只要曾在库里植入过一份自己知道明文的密文，就能在轮换后继续持有有效 secret。

**建议**：在部署文档与密钥轮换 runbook 里写明「`APP_PREVIOUS_KEYS` 只应在轮换窗口内存在（如 30 天），到期必须重加密存量并移除」。可加一个启动告警：若 `len(PreviousKeys) > 0`，`slog.Warn` 提示「当前仍有旧密钥在用，请确认存量已重加密」。

#### L-2　`Decrypt` 返回「最后一把密钥的错误」，多密钥时日志会误导

**位置**：`internal/platform/apauth/laravel_crypt.go:122-130`

```go
var lastErr error
for _, key := range d.keys {
    plain, err := decryptWithKey(key, ciphertext)
    if err == nil { return plain, nil }
    lastErr = err
}
return "", lastErr
```

若配置了 3 把密钥（当前 + 2 旧），而密文实际用第 1 把以外的方式损坏，返回的 `lastErr` 来自**最后一把旧密钥**。日志里会看到「MAC 校验失败（APP_KEY 不匹配或密文被篡改）」，但无法判断是**哪一把**不匹配。排查「轮换是否漏配」时会浪费一轮。

**建议**：返回聚合错误（含每把密钥的失败原因与密钥序号，**不含密钥本身**），或至少在密钥数量 > 1 时记 `slog.Warn` 说明「多密钥下无法定位具体不匹配项」。

#### L-3　配置探测信道（有意的设计，但值得记录）

**位置**：`cmd/api/openapi_wiring.go:175-195`

无 `Authorization` → 401；有任意 `Authorization` → 503。攻击者可据此判断「服务是否处于缺配置状态」。**注释（第 172-185 行）已经完整讨论了这个取舍**，并给出了「若该状态会长期存在，应改成一律 503」的处置。评价：**设计是有意识的，不是疏漏**。列为低风险仅因为它是需要运维知晓的信息面。

补充一个注释未提及的点：这个分支**完全不限流**，攻击者可在服务缺配置期无限量打。但此时服务本身已不可用，DoS 意义有限，风险可接受。

#### L-4　`Decrypt` 在密文损坏时会尝试全部候选密钥

**位置**：`internal/platform/apauth/laravel_crypt.go:123`

MAC 校验失败会继续尝试下一把密钥，N 把密钥 = N 次 base64 解码 + JSON 解析 + HMAC。攻击者**无法**触发这条放大（密文来自 DB，不由请求控制）；只有「DB 里存在损坏的 `secret_ciphertext` 行」时才会发生。属于可接受的实现代价，但若将来密钥数量增长到 10+ 且出现过损坏行，单请求成本会显著上升。建议在那里加个注释说明「候选密钥数量应保持 ≤ 3」。

---

## 运维风险

### O-1　多实例下限流是 N 倍——**已如实标注**（正面评价）

- `cmd/adapter/openapi_redis.go:68-72` 注释明确写了「多实例当前每实例独立计数，实际限额放大 N 倍」；
- `docs/QUEUE.md:49` 已登记为待办（需 `platform/ratelimit.Store` 的 Redis Lua 实现）。

**没有悄悄忽略**，这一点做得好。需要补的是：把这条从 QUEUE 提到**部署检查单**，并在多实例扩容时设为阻断项，而不是「记得要做」。

### O-2　限流桶永不清理——**上界受 DB 行数约束，不是无限增长**

实测 `ratelimit.Limiter.buckets` 是纯 map，无 TTL、无 GC。但桶的 key 是 `openapi:key:{keyID}`，而 `keyID` 来自 `identity_api_keys.id`（DB 主键），**不是客户端可控输入**。因此：

- 桶数上界 = `identity_api_keys` 行数；
- 当前**没有创建密钥的 API**（`internal/identity/apikey.go:222-227` `handleCreateAPIKey` 返回 404），也**没有删除密钥的 API**（只有 disable/enable），因此行数只会缓慢增长。

**结论：不是当前风险**。但一旦开放「用户自助创建/删除密钥」，且旧系统允许删除，就会变成慢性内存泄漏。建议在 `ratelimit.Limiter` 加一个空闲清理（如 10 分钟未被访问则删除），成本很低。

### O-3　Redis 故障切换 / 重启会丢失 nonce

**位置**：`cmd/adapter/openapi_redis.go:50-59`

`SetNX` 写主库，主从延迟不影响原子性（正确）。真正的风险在**故障场景**：

- Redis 主库宕机且 nonce 未同步到从库 → 哨兵提升从库 → 该批 nonce 消失；
- Redis 未开 AOF 而重启 → 10 分钟内全部 nonce 消失。

后果：时间窗（±5 分钟）内，**同一请求可被重放一次**。这是 Redis 作为 nonce 存储的固有局限，不是本实现缺陷。`docs/deployment/production.md:17` 已要求「Redis 7.x，持久化开启」，但**没有具体要求 AOF 模式**。建议明确写成 `appendonly yes` + `appendfsync everysec`，并说明理由（nonce 重放保护依赖它）。

### O-4　`openAPIConfig()` 每次调用 `config.Load()` —— 已在审查期间修复

审查开始时（04:31 版本）`openapi_wiring.go` 里有 `openAPIConfig = func() config.CryptoConfig { config.Load() ... }`，且 `buildOpenAPIMiddleware` 调用它。**该问题已在 04:36 的版本中被修复**：改为 `cfg := deps.Crypto`，由 `run()` 加载一次并通过 `apiDeps.Crypto` 注入（`cmd/api/main.go:136`）。当前版本注释也明确写了「由 run() 从已加载的 Config 传入，而不是在装配层重新读环境变量」的理由。

**结论：无需再改。** 记录在此是因为它印证了 `apiDeps.Crypto` 的设计意图，也说明审查期间确实有并行修复。

### O-5　`openScopeMap` 漏配导致**启动期 panic**（不是运行期）

**位置**：`cmd/api/openapi_wiring.go:205-209`

`mountOpenRoutes` 在 `panic("开放 API 路由缺 scope 映射: ...")`。调用链是同步的：

```
run() → newRouterWithDeps() → r.Route("/api/v1", func) → mountAPIRoutes() → api.Group(func) → mountOpenRoutes()
```

chi 的 `Route`/`Group` 同步执行闭包，因此 panic 发生在**构造 router 期间**，即 `run()` 内部。`httpx.Recover`（`internal/platform/httpx/middleware.go:67`）只包请求处理阶段，**覆盖不到**；`main()` 只有 `slog.Error + os.Exit(1)`，**没有 recover**。

**后果**：进程启动即崩溃（CrashLoopBackOff），而非 503。这比「运行期 panic」好（不会在服务中途崩），也比「静默开放端点」好得多（fail-closed 正确）。

但仍有改进空间：`mountAPIRoutes` **已经返回 error**，panic 绕过了这条更优雅的路径。建议改成 `return fmt.Errorf(...)` 由 `run()` 记录并 `exit(1)`，这样日志是结构化的、可控的，而不是带 goroutine 栈的 panic 输出（后者会让运维误以为是运行时 bug）。

### O-6　`db/queries/identity/api_key_auth.sql` 的 `TouchAPIKeyUsage` 无 `user_id` 条件——**无越权风险**

**位置**：`db/queries/identity/api_key_auth.sql:35-42`

```sql
UPDATE identity_api_keys
SET last_used_at = CURRENT_TIMESTAMP(3), last_used_ip = ?
WHERE id = ?;
```

对比 `cmd/adapter/identity_apikey.go:76-88` 的 `SetDisabled`（带 `AND user_id = ?`），这里确实少了 `user_id`。但**不构成越权**：

- `id` 来自 `LookupAPIKeyByApiID` 返回的 `row.ID`，即刚刚按 `api_id`（唯一索引）查出的那一行主键；
- 调用方 `TouchUsage(ctx, key.ID, ip)` 的 `key.ID` 就是该行 ID，**没有任何客户端可控输入参与**；
- 唯一效果是把刚验签成功那把密钥的 `last_used_at` 写成当前时间——即使发生，写入的也是同一行。

**结论：正确**。`SetDisabled` 需要 `user_id` 是因为 `keyID` 直接来自 URL 参数（用户可控）；这里 `keyID` 来自 DB 查询结果。两者的差异是**合理的**，建议在 SQL 注释里补一句「id 来自同一次鉴权查询的主键，非请求入参」，避免后续审查者重复质疑。

---

## 契约诚实性

### 总体判定：**当前写法对外是不诚实的**，但根因是 spec 不完整，不是恶意

1. **`x-implemented: true` 的语义被稀释。** spec 顶层 description（第 22-26 行）为 open 端点单独定义了「true = 鉴权可用」，这与其它端点的「true = 返回真实数据」形成两套语义。机器消费方（`oapi-codegen`、`openapi-typescript`）只看布尔值，不看散文，因此生成的客户端会认为这些端点可用。

2. **`responses` 里没有 503。** 实测 27/27 缺失。这是最实质的问题：即使集成商理解了「true = 鉴权可用」，SDK 生成器仍不知道 503 是合法响应。**修这一条就能把「虚假承诺」降级为「诚实的半成品声明」。**

3. **401/429/403 覆盖近乎为零。** 27 个端点里只有 `GET /open/services` 声明了 401 和 429，0 个声明 403。而中间件**必然**会返回 401（签名错误）、429（限流）、403（scope 不足）。这会导致集成商的错误处理代码全部写错。

4. **scope 声明与实现逐条一致——正面评价。** 脚本比对结果：27/27 完全一致，无宽窄偏差，无孤儿条目，无漏配。`openapi_wiring_test.go` 的四条静态校验（覆盖、孤儿、已知 scope、写操作要求写 scope）设计得当，且 `TestOpenScopesAreKnown` 把 8 个 scope 硬编码为白名单——这是好的，能挡住拼写错误。

5. **建议的修复优先级**：(a) 补 503 到 27 个 operation；(b) 补 401/429；(c) 考虑把 `x-implemented` 拆成 `x-implemented`（业务）+ `x-auth-ready`（鉴权），让机器可读的部分不再歧义。

---

## 测试盲区

### T-1　`mountOpenRoutes` 与 `openBillingRoutes` **零测试覆盖**

`cmd/api/openapi_wiring_test.go` 只测静态映射表（4 条），**从未调用** `mountOpenRoutes` 或 `openBillingRoutes`。后果：

- M-3 的「键失配静默降级为 503」无任何测试能发现；
- `GET /open/invoices` 在**有 DB 的装配**下是否真的返回 200，从未被验证。`main_test.go:184-192` 的 authOpen 分支只覆盖「无 DB → 401/503」路径。

**建议**：加一条装配级测试，用真实 `apiRoutes` + `stub OpenBillingHandler`，断言两条 invoices 路由注册的 handler **不是** 503 桩，其余 25 条**是** 503 桩。

### T-2　规范串（`CanonicalString`）是**自证**的

`middleware_test.go:163-168` 的 `signInput.signature()` 用标准库 HMAC **独立计算签名**（这一步是对的），但它调用的是**生产代码的** `CanonicalString()` 与 `BodyDigest()`。

于是：若 `CanonicalString` 有 bug（例如段顺序错、`host` 未小写、query 排序错），**签名侧和验签侧同时用同一个错误实现，测试仍然全绿**，而真实第三方按文档实现会全部失败。

`signature_test.go` 里的 `TestCanonicalStringHasSevenSegments` 只断言「7 段」和几个字段的首字符，**没有断言完整字节序列**。

**建议**：加**金标准向量**（golden vector）——给定 `(method, path, query, host, ts, nonce, body, secret)`，断言 `CanonicalString` 的**精确输出**与 `Verify` 的**精确签名 hex**。这组向量必须同时写进 `openapi.yaml`（或在 spec 里引用一个 `.md`），供第三方集成商自测。这不是可有可无的测试美化——**规范串是整个协议的地基，必须有跨实现可比对的固定值**。

### T-3　`laravel_crypt_test.go` **不是**自证（正面评价），但缺真实样本

`encryptForTest`（第 24-56 行）独立实现了**加密方向**，生产代码是**解密方向**，互为逆运算——这个写法是**正确**的，注释的自我说明也准确。`TestDecryptRejectsTamperedMAC` / `RejectsTamperedValue` 证明「MAC 先于解密」，`TestNewCryptDecrypterRejectsBadKey` 证明配置错误在构造期暴露，覆盖质量高。

**但缺**：没有使用**真实旧系统导出的密文样本**做金标准。若 Laravel 的 JSON 字段名（`iv`/`value`/`mac`）或序列化方式与假设不符，测试仍会通过而生产全挂。建议从 `old_backend` 现有 `api_keys` 表导出一行真实密文（脱敏后）作为测试固定输入。

### T-4　空 secret 攻击**未测**（对应 H-1）

`middleware_test.go` 覆盖了「密文损坏」（`secret_decrypt_failed`），但**没有**「解密成功但明文为空」的用例。这正是 H-1 能存活的原因。

### T-5　限流与 nonce 的**边界组合**未测

- `nonce_test.go:145-149` `TestNonceTTLCoversSkewWindow` 只断言 `NonceTTL > SkewTolerance`，**没有断言精确的重放窗口**（即「时间窗内 nonce 必然还在」这一安全属性）。
- 没有测试「nonce 在 TTL 边界过期后，同一请求是否真的被时间窗拒绝」。
- `TestNonceConcurrentSameValue` 验证了原子性假设，但用的是 mutex 伪存储——真实 `redis.SetNX` 的原子性没有集成测试（可接受，属于 Redis 保证）。

### T-6　其它安全属性的覆盖情况（正面）

已有覆盖且质量好的：七类失败响应字节相同（`TestMiddlewareRejectsAllAuthFailuresIdentically`）、`hmac.Equal` 恒定时间、query 顺序无关、Host 端口剥离、body 篡改拒绝、超限 body 413、缺依赖构造失败、`hashAPIID` 不含原文。这些不是空跑测试，都是有效断言。

---

## 与第 1 道可能重叠的点（不必重复展开）

以下问题第 1 道大概率会提，此处只列出不展开：

- **中间件判定顺序与旧实现逐条对照**是否完全等价（含 `timestamp_expired` 单独文案这一例外）。
- **`TouchUsage` 同步调用在热路径上**——每个成功请求都多一次 DB UPDATE，且串行在响应前（性能，而非安全）。
- **`readBody` 的 1 MiB 上限**与 spec 中 `POST /open/sms/messages`（最多 1000 个号码 + 500 字内容）的实际 body 大小是否留足余量。
- **`WithRawBody` 导出但无调用方**（`middleware.go:457-463`），属于为将来预留的死代码。
- **`billing/open_api.go` 的 `handleGet` 用 404 而非 403** 的越权语义选择（代码注释已充分论证，属设计取舍）。
- **`apiDeps.Crypto` 的注入时机**（审查期间已从 `config.Load()` 改为 `run()` 注入，已修复）。

---

## 附：审查期间发现的「文件在被改动」

审查开始时（04:31）与结束前（04:49）的 `openapi_wiring.go` 有 3 次内容变化：

| 时间 | 变化 |
| --- | --- |
| 04:31 | 初版：`openAPIConfig()` 每次 `config.Load()`；27 条全 503；`mountOpenRoutes` 不接收 handlers |
| 04:36 | 改为 `deps.Crypto` 注入（修复 O-4）；`openAuthUnavailableHandler` 补探测风险注释 |
| 04:42 | 新增 `openBillingRoutes` + `openBilling` handler，`GET /open/invoices` 两条改为 `wired=true` |
| 04:49 | `openScopeMap` 等细节微调（md5 再次变化） |

**本报告以 04:49 快照为准**。若并行修改仍在进行，建议在实现冻结后重新跑一次 `md5sum` 比对，确认上述结论对应的代码未再变化。

---

## 建议的最小修复集（按优先级）

| 序 | 项 | 位置 | 工作量 |
| --- | --- | --- | --- |
| 1 | 解密后检查 `secret` 非空且长度 ≥ 16，否则拒绝（H-1） | `middleware.go:260` | 5 行 + 1 测试 |
| 2 | `OpenAPIRateLimiter` 读取侧钳制到 600（M-1） | `openapi_redis.go:97` | 3 行 + 1 测试 |
| 3 | spec 给 27 个 open operation 补 `503`/`401`/`429`（M-5） | `openapi.yaml` | 脚本，~30 分钟 |
| 4 | `mountOpenRoutes` 改返回 error，wired 路由未命中真实 handler 时报错（M-3） | `openapi_wiring.go:194` | 15 行 + 1 装配测试 |
| 5 | 加规范串金标准向量（T-2） | `signature_test.go` + spec | 半天 |
| 6 | `TouchUsage` 在 429 时也更新（M-2） | `middleware.go:313` | 异步 goroutine |
| 7 | 失败签名按 `api_id + IP` 独立计数（M-4） | `middleware.go` + 新 limiter | 1 天（可延后到业务上线前） |

前 3 项合计不到 1 小时，能消除本报告中全部高危与主要契约风险。
