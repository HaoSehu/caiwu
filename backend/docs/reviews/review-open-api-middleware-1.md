# 审查报告（第 1 道）

- **审查对象**：开放 API HMAC 鉴权中间件（批次 `open-api-middleware`）
- **审查方式**：只读 + 独立复现，未参与实现
- **审查基准（当前磁盘快照，2026-11-21 05:10 前）**

```
6ac73e6efe54544813a9f1561c8cac2988a0f69284d2f02d430722e033737a4f  internal/platform/apauth/middleware.go
3bb655a71aed5a17429c3cc5473c39da8cc99336592c142c8be09d5cefc142c0  internal/platform/apauth/laravel_crypt.go
7a9107f63a44ad42cf277b19071683fbba169ead48f29171cd4106131c84427a  internal/platform/apauth/nonce.go
a494a4b084eb7acab882ef581a88f7b5d7d894b61aa54b01d080230d65ea84dd  internal/platform/apauth/signature.go
e8ff049ea3c8e4ff5fa2c955a8b536db84bc676c07ad3c431e378603dd84ef60  cmd/adapter/apikey_auth.go
c9dfc6acfa2d7ed31eca9fe4b5e06fd43a0f062ce1e5684f0eb1e81174f2843f  cmd/adapter/openapi_redis.go
4db8c609bc4ad18a2d9de62d66439fdef11f379bc4f7ba2d2d405838da2efdae  cmd/api/openapi_wiring.go
bc450570cde199352d265be32a5bb4a955d8a12a564c48e8be04fafb07093518  cmd/api/routes.go
```

审查期间代码发生过多次变更（第 2 道审查的修复已合入）。本报告以**上述哈希**为准；若后续再改，结论需重跑。

---

## 结论

**REQUEST_CHANGES**

判定顺序、nonce 原子性、恒定时间比较、fail-closed、七类失败同响应等**骨架全部正确**，这部分做得很扎实。但存在 **2 个功能级阻断**（与真实 Laravel 密文不兼容，导致生产上 100% 验签失败；路径进签名用了解码后的值，含非 ASCII / 编码字符的请求永远验不过）、**1 个协议级阻断**（时间窗写死且与 nonce TTL 隐式耦合，配置一改就破坏重放保护；`timestamp_expired` 的独立文案还与注释/旧实现矛盾）、**1 个文档不一致**（nonce 键名三方各异，且 `redis-keys.md` 缺失该键——违反项目规范），必须先修。

---

## 阻断性问题（必须修）

### B-1　Laravel MAC 计算错误：拼的是 base64 字符串，Go 拼的是原始字节

**位置**：`internal/platform/apauth/laravel_crypt.go:192`、`:215-224`（`computeLaravelMAC`）

```go
// 现在（错）
expected := computeLaravelMAC(key, iv, cipherBytes)   // iv 与 value 都是 base64 解码后的原始字节
...
func computeLaravelMAC(key, iv, value []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(iv); mac.Write(value)
}
```

**Laravel 12 的实际做法**（`old_backend/vendor/laravel/framework/src/Illuminate/Encryption/Encrypter.php:104-131,219-222,293-298`）：

- `encrypt()` 先 `$iv = base64_encode($iv)`、`$value = openssl_encrypt(...)`（**base64 字符串**），
  再 `hash($iv, $value, $key)`，而 `hash()` 是 `hash_hmac('sha256', $iv.$value, $key)`。
- 即 MAC 的输入是 **JSON 里那两个 base64 字符串的拼接**，不是解码后的原始字节。
- 解密侧 `validMacForKey()` 同样用 `$payload['iv']` / `$payload['value']` 原始字符串。

**独立复现（已实测，非推断）**

用 `old_backend/vendor` 的真实 `Encrypter` 生成一份密文，再用 Go 侧同一套算法校验：

```
Go 实现(原始字节) MAC == 密文里的 mac:      false
Laravel 实际(base64串) MAC == 密文里的 mac: true
按 Laravel MAC 校验后解出的明文: "sk_live_real_secret_abc123"
```

复现脚本（可重跑）：PHP 端 `new Illuminate\Encryption\Encrypter($key,'AES-256-CBC')->encryptString(...)`；
Go 端按 `middleware.go` 的 `computeLaravelMAC` 对比 `payload.mac`。空明文与正常 secret 两种样本结果一致。

**为什么必然是问题**：`identity_api_keys.secret_ciphertext` 全部由 Laravel `EncryptedApiSecret` cast 写入。
按当前实现，**每一行**都会在 `decryptWithKey` 的 MAC 校验处失败 → 中间件走 `secret_decrypt_failed`
→ 所有开放 API 请求 401。这是一个 100% 复现的生产故障，而不是边缘情况。

**为什么现有测试没发现**：`laravel_crypt_test.go:28-56` 的 `encryptForTest` 是**照着 Go 的错误理解写的**
（第 42-44 行同样 `mac.Write(iv); mac.Write(encrypted)` 原始字节），加密侧与解密侧共享同一个错误假设，
自证通过。测试注释声称「独立实现避免自证」，但对 MAC 拼接这一关键点并没有真正独立。

**建议改法**

```go
// 用 payload 里的 base64 字符串（原样，不要 decode）
expected := computeLaravelMAC(key, []byte(payload.IV), []byte(payload.Value))
```

同时把测试改成**与真实 Laravel 对齐**：用 `old_backend/vendor` 的 `Encrypter`（或固定一份真实导出密文）
生成金标准样本，断言 `Decrypt` 能解出预期明文。这是唯一能挡住此类偏差的测试形态。

---

### B-2　时间戳窗口写死且与 nonce TTL 隐式耦合；`timestamp_expired` 的独立文案已丢失（与注释/旧实现矛盾）

**位置**：`internal/platform/apauth/signature.go:198-210`（`SkewTolerance` / `CheckTimestamp`）、
`nonce.go:31-36`（`NonceTTL = SkewTolerance * 2`）、`middleware.go:263-270`、`middleware.go:383-394`（`fail`）

三件事必须一起看：

**(a) 独立文案已丢失（行为漂移，且注释自相矛盾）**

`middleware.go:263-266` 的注释明确写着：

```go
// 单独文案是**旧实现的明确例外**：时钟漂移是最常见的接入问题，
// 与「签名错误」混在一起会让集成商排查方向完全跑偏。
```

`signature.go:28-29` 也写着「时间戳检查在验签之前：…先报它能省掉大量『签名对不上』的无效排查」——
「先报它」只有在文案不同时才有意义。

但实际代码调用的是 `m.fail(w, r, creds.APIID, "timestamp_expired")`，而 `fail()`（`:386-394`）
**对所有 reason 统一写 `CodeIDNSignatureInvalid` + 「签名验证失败」**——reason 只进日志。
旧实现（`old_backend/app/Http/Middleware/AuthenticateOpenApi.php:93-98`）返回的是
`ApiResponseBuilder::error(40100, '请求时间戳已过期，请校准服务器时间', null, 401)`，**文案是不同的**。

所以当前实现把旧实现刻意保留的唯一例外也抹平了：集成商时钟漂移时只会看到「签名验证失败」，
按注释自己的说法「排查方向完全跑偏」。**要么改代码恢复独立文案，要么改注释并同步 `openapi.yaml`**——
两者现在必有一个是错的。

**(b) 窗口长度写死 300，旧实现是配置项**

旧实现 `$skew = max(0, (int) config('open_api.timestamp_skew', 300));`（`config/open_api.php:36` 可配），
Go 侧 `SkewTolerance = 5 * time.Minute`（`signature.go:201`）是编译期常量，`config.CryptoConfig`
里没有对应键。迁移期若旧系统曾把该值调大（集成商时钟普遍偏差时是常见操作），
切换后会出现「旧系统能过、新系统全拒」。

**(c) `NonceTTL` 与 `SkewTolerance` 的「≥ 2 倍」关系是隐式常量推导，没有启动期校验**

`nonce.go:31-36` 的注释写明「**必须 ≥ 时间窗 ×2**：TTL 短于或等于时间窗时，nonce 在
『仍可作为合法签名的一部分』的时段内就过期了，同一请求就能被重放一次」。
当前 `NonceTTL = SkewTolerance * 2` 恰好满足。**一旦按 (b) 把窗口改成可配置**，
只要有人只改时间窗不改 TTL（或反过来），重放窗口就会重新打开，而**没有任何检查会报错**。
`nonce_test.go:145-149` 的 `TestNonceTTLCoversSkewWindow` 只能测常量关系，测不到配置组合。

**关于「时间戳检查在验签之前是否泄露密钥有效性」（用户问题 8）**：**不泄露**。
时间戳检查只依赖请求头与服务器时钟；且 `key == nil`（`middleware.go:237`）在时间戳检查（`:267`）**之前**返回，
不存在的 api_id 永远得到 `api_id_not_found`，不会被时间戳分支区分出来。这一点实现是正确的。

**建议改法**

1. 新增 `OPEN_API_TIMESTAMP_SKEW`（默认 300s）与 `OPEN_API_NONCE_TTL`（默认 2×skew），
   由 `MiddlewareDeps` 注入 `CheckTimestamp` / `NonceGuard`；
2. 在 `NewMiddleware` / `NewNonceGuard` 构造期断言 `nonceTTL >= 2*skew`，不满足就拒绝启动；
3. 二选一：恢复 `timestamp_expired` 的独立 401 文案（与旧实现一致），或把 `middleware.go:263-266`
   的注释改掉、并在 `openapi.yaml` 里写明「时间戳错误与签名错误同响应」——**不能维持现状**。

---

### B-3　路径参与签名用 `r.URL.Path`（解码后），而 chi 路由与 PHP 用的是原始/解码前的路径

**位置**：`internal/platform/apauth/middleware.go:292-300`（`CanonicalString(..., r.URL.Path, ...)`）

`CanonicalString` 的第 2 段传的是 `r.URL.Path`。Go 的 `net/http` 在解析请求行时会**对路径做百分号解码**
（`URL.Path` 是解码后的结果，`URL.RawPath` 才保留原始编码，且仅在「解码后无法原样重编码」时才非空）。

旧实现用的是 `'/'.ltrim($request->path(), '/')`，而 Symfony 的 `Request::path()`
（`vendor/symfony/http-foundation/Request.php:186-191`）返回的是 **`getPathInfo()` 的原文**——
`preparePathInfo()`（`:2034-2058`）直接从 `REQUEST_URI` 切掉 query string，**不做 `rawurldecode`**
（解码版是单独的 `decodedPath()`）。也就是说 **PHP 签名的是编码后的路径**。

两边对比：

| 请求行 | Go `r.URL.Path`（进签名） | PHP `path()`（进签名） |
| --- | --- | --- |
| `GET /api/v1/open/services/a%2Fb` | `/api/v1/open/services/a/b` | `/api/v1/open/services/a%2Fb` |
| `GET /api/v1/open/sms/messages/%E4%B8%AD` | `/api/v1/open/sms/messages/中` | `/api/v1/open/sms/messages/%E4%B8%AD` |
| `GET /api/v1/open/services/%41`（`A` 的可选编码） | `/api/v1/open/services/A` | `/api/v1/open/services/%41` |

**影响**：任何路径段含需要编码字符的请求，客户端按文档对它实际发送的 URI 签名 → Go 用解码后的路径验签 → **永远对不上**。
而 chi 自己路由用的是 `r.URL.RawPath` 优先（`chi/v5@v5.2.1/mux.go:453-461`），
所以「路由命中了但签名对不上」这种组合是可能出现的。

**当前 spec 下的暴露程度**：所有 open 端点都只接受 `type: string` 的 ID 参数（`openapi.yaml`
的 `parameters` 段），**没有 `pattern` 约束**。按项目约定 ID 是「整数以字符串表示」，
所以**正常流量不会触发**。但：

1. `string` 类型在 spec 里**允许**任何字符，第三方按 spec 生成客户端时不会做 ASCII 校验；
2. 一旦某个 ID 含需要编码的字符（脏数据、上游返回的 UUID 带非 ASCII、将来的 slug 化路径），
   表现为「签名总是错」，而服务端日志显示 `signature_mismatch`——排查方向完全错误；
3. 这与旧实现的行为**不一致**，迁移期若旧系统能过的请求在新系统被拒，属于不可接受的回归。

因此定级为**阻断**（协议一致性），而不是「潜在风险」——修复成本只有 10 行。

**已在本机实测确认**（`httptest.NewRequest` + `net/url` 解析，Go 1.26.11）：

```
raw=/api/v1/open/services/a%2Fb          URL.Path="/api/v1/open/services/a/b"      RequestURI="...a%2Fb"
raw=/api/v1/open/sms/messages/%E4%B8%AD  URL.Path="/api/v1/open/sms/messages/中"    RequestURI="...%E4%B8%AD"
raw=/api/v1/open/services/%41            URL.Path="/api/v1/open/services/A"         RequestURI="...%41"
```

即 `URL.Path` 确实是解码后的，`RequestURI` 与 `EscapedPath()` 才是原始编码。

**为什么现有测试没发现**：`middleware_test.go` 全部用纯 ASCII 路径（`/api/v1/open/services`、`/x`），
`signInput.path` 取的也是 `req.URL.Path`（`middleware_test.go:139`），**签名侧与验签侧同为解码值**，
又是自证。

**建议改法**

```go
// 与 PHP path() / chi 路由口径一致：优先原始编码
path := r.URL.EscapedPath()   // RawPath 非空时用它，否则用 Path 的规范编码
```

`EscapedPath()` 在 `RawPath` 为空时会对 `Path` 重新编码，可能仍与客户端原始字节不同
（例如客户端写 `%41` 而规范编码是 `A`）。**真正与客户端逐字节一致的来源是 `r.RequestURI`**：
取 `r.RequestURI` 中 `?` 之前的部分即可（HTTP/2 没有 `RequestURI`，需要用 `r.URL.RawPath`/`EscapedPath` 兜底）。
无论选哪种，**必须在 `openapi.yaml` 里写死「路径取原始请求行中的编码形式」**，并加一条含
`%E4%B8%AD` / `%2F` 的金标准向量（与 N-4 合并做）。

### B-4　nonce 键前缀与执行卡、前批次文档不一致

**位置**：`internal/platform/apauth/nonce.go:69-74`

实现是 `caiwu:openapi:nonce:{keyID}:{sha256(nonce) hex}`，而两份批次文档写的是
`caiwu:apikey:nonce:...`：

- `backend/docs/tasks/open-api-auth.md:51`：`caiwu:apikey:nonce:{keyID}:{nonce}`
- `backend/docs/tasks/open-api-middleware.md:73`：`caiwu:apikey:nonce:{keyID}:{sha256(nonce)} true NX EX ttl`

这不是安全问题（只要实现自身一致），但有两层实际影响：

1. **运维按文档去 Redis 里查 nonce 会查不到**（`SCAN caiwu:apikey:nonce:*` 结果为空），
   排查「为什么报重放」时方向直接跑偏；
2. 按 CLAUDE.md「涉及 Redis 变更必须同步更新 `docs/architecture/redis-keys.md`」，
   该文档（`docs/architecture/redis-keys.md:49-59`）目前**只列了 `caiwu:rl:` / `caiwu:lock:` / `caiwu:cache:` 三类键**，
   **完全没有**开放 API 的 nonce 键——这条规范要求未被满足。

**建议**：定一个名字（建议就用实现的 `caiwu:openapi:nonce:`），同步改 3 处文档 + 补 `redis-keys.md` 条目。

---

## 非阻断建议

### N-1　`AllowsIP` 的 IPv4-mapped IPv6 行为与旧实现不同（当前不可利用）

`middleware.go:93` 用 `net.IPNet.Contains`。Go 标准库会先做 `ip.To4()`（`$GOROOT/src/net/ip.go:482`），
所以：

| 配置（白名单） | 客户端 IP | Go 结果 | PHP `allowsIp` 结果 |
| --- | --- | --- | --- |
| `1.2.3.4` | `::ffff:1.2.3.4` | **放行** | 拒绝（`inet_pton` 长度 16 vs 4，`ApiKey.php:187`） |
| `::ffff:1.2.3.4` | `1.2.3.4` | **放行** | 拒绝 |
| CIDR `::ffff:0:0/96` | 任意 IPv4 | **放行** | 拒绝（族不同） |

也就是 Go 比旧实现**更宽松**。当前不可利用：生产 `ClientIP` 取 `RemoteAddr`，而 `httpx.RealIP`
`net.ParseIP` 后的地址族取决于对端实际连接（不会凭空出现 mapped 形式）。但这是**未来**
「加一层 IPv6 入口 / 双栈监听」时的静默放宽。**建议**：在 `AllowsIP` 里显式拒绝
`ip.To4() != nil && len(ip) != net.IPv4len` 的 mapped 形式，或在注释里写清「映射地址按 IPv4 处理是刻意的」。

### N-2　`hostWithoutPort` 与 PHP `getHost()` 不完全等价

`middleware.go:438-448` 只处理「有端口」与「带方括号的 IPv6」两种形态。
Symfony `getHost()`（`vendor/symfony/http-foundation/Request.php:1205`）是
`strtolower(preg_replace('/:\d+$/', '', trim($host)))`，且会先经过 `isHostValid` 校验（不合法直接抛异常/返回空）。

差异点：

- `Host: EXAMPLE.com` → Go 的 `CanonicalString` 里会 `strings.ToLower`（`signature.go:137`），结果一致；
- `Host: " example.com "`（带空格）→ Go 的 `net.SplitHostPort` 失败、直接返回原串（含空格），
  进规范串后与客户端算的 `example.com` 不一致；Symfony 会 `trim`。HTTP/1.1 的 Host 头理论上不含空格，
  实际中间件/代理可能带。**建议**：`hostWithoutPort` 入口先 `strings.TrimSpace`。
- `Host: "[::1]:8080"` → Go 返回 `::1`，PHP 的正则`:\d+$` 会把 `[::1]:8080` 变成 `[::1]`，
  **保留方括号**。这是**有意的不一致**（Go 剥括号更合理），但意味着**旧系统签过名的请求在新系统
  验不过**（仅当集成商用 IPv6 字面量 Host 直连时）。建议在迁移文档里写明这条差异。

### N-3　规范化 query 的排序：PHP 对纯数字串做**数值比较**，Go 做字节比较（已实测）

PHP 8 的 `<=>` 在比较两个「数字字符串」时走数值比较（`"2" <=> "10"` 返回 -1，而字节比较 `"2" > "10"`）。
所以旧实现 `usort(... [$l[0],$l[1]] <=> [$r[0],$r[1]])`（`AuthenticateOpenApi.php:281-283`）对
`k=10&k=2` 的排序结果是 `k=2&k=10`，而 Go 的 `sort.Slice`（`signature.go:162-167`）字节序得到 `k=10&k=2`。

实测（PHP 8.3.8 与本机 Go 1.26.11）：

```
PHP : k=10&k=2                    => k=2&k=10
Go  : k=10&k=2                    => k=10&k=2
PHP : page=10&page_size=2&page=2  => page=2&page=10&page_size=2
Go  : page=10&page_size=2&page=2  => page=10&page=2&page_size=2
```

**影响**：只有当**同名参数的值是纯数字且位数不同**（如 `page=10` 与 `page=2` 同时出现，
或 `k=10&k=2`）时，两边规范串才不同。分页参数是**不同名**的（`page` / `page_size`），
所以当前 spec 的端点实际不会触发；但任何第三方把自己实现的「按字节序排序」当规范时，
两边会错——**这正是 spec 必须固定的地方**。

**建议**：规范串是跨实现协议，不能靠「PHP 恰好这样」。正确做法是
**在 `openapi.yaml` 里写死规范化算法**（「按 UTF-8 字节序排序」），并补一组金标准向量
（见 N-4）。Go 实现应作为协议真源，PHP 旧实现的反而是「历史行为」。

### N-4　规范串是自证的：缺金标准向量（golden vector）

`middleware_test.go:163-168` 的 `signInput.signature()` 调用生产代码的 `CanonicalString` 与 `BodyDigest`；
`signature_test.go` 只断言「7 段」「某几段的首字符」，**没有断言完整字节序列**。
后果：`CanonicalString` 若段顺序错、host 未小写、query 编码错，签名侧与验签侧共享同一错误，测试全绿，
而第三方按文档实现全部失败。

**建议**：加一组固定输入 → 固定输出的金标准向量（包含 query 排序、同名参数、百分号编码、
空 query、IPv6 Host、非 ASCII body），并把该向量写进 `openapi.yaml` 的描述或引用文件，
供集成商自测。这条对开放 API 的重要性高于普通端点。

### N-5　`readBody` 的 `Content-Length` 与实际字节不符时不报错

`middleware.go:412-432` 用 `io.LimitReader(r.Body, maxBodyBytes+1)` 读完 body。
Go 的 `net/http` 服务端在 `Content-Length` 与实收不符时，读取会返回 `io.ErrUnexpectedEOF`
→ 走 `:423` 的 `PLT_VALIDATION_FAILED`（422），不会静默放过。**chunked encoding 也正常**：
`io.ReadAll` 读到 `\r\n0\r\n\r\n` 结束，读到的是解码后的字节——这与「客户端签名时算的是原始 body」
一致。唯一缺口：`Content-Length` **大于**实收且连接被提前关闭时，`readBody` 拿到部分字节后
`io.ReadAll` 报 `unexpected EOF`，处理正确。结论：**当前实现是安全的**，但缺少针对性测试
（`TestMiddlewareOversizeBodyRejected` 只测了超限）。建议补一条「`Content-Length` 与实际不符 → 422」的用例。

### N-6　`DefaultClientIP` 与装配层的 `remoteIP` 重复，且注释在说反话

`middleware.go:450-459` 的 `defaultClientIP` 与 `openapi_wiring.go:153-160` 的 `remoteIP` 逻辑完全相同。
装配层注入了 `remoteIP`，`defaultClientIP` 永远不会被执行（除非有人手工构造 `MiddlewareDeps`）。
另外 `middleware.go:452-453` 注释说「真实部署由 nginx 用 `X-Real-IP` 覆盖写，由装配层注入 ClientIP 覆盖本默认值」，
而装配层的注释（`openapi_wiring.go:139-142`）说「取 RemoteAddr 而不是重读请求头」——两句都自洽，
但站在一起会让人误以为默认值会读 `X-Real-IP`。**建议**：删除 `defaultClientIP` 或在注释里写明
「仅在未注入 `ClientIP` 时使用，生产永不走到」。

### N-7　`WithRawBody` 是无调用方的导出死代码

`middleware.go:494-500` 的 `WithRawBody` 在整个仓库里**没有任何调用方**（`grep` 仅命中自身定义）。
同时 `readBody` 的 `rawBodyCtxKey` 分支（`:417-419`）也因此永远不会命中
（因为没有地方把值放进去）。这是为「将来多层嵌套」预留的代码，但**当前是死路径**，
且注释与实现不一致（注释说「目前只有中间件内部使用」，实际中间件内部也不用）。
**建议**：删除，或补一个真正使用它的调用点（例如验签后把 body 放进 context，
而不是靠 `r.Body = io.NopCloser(...)` 回填——两种机制目前并存，容易让后来者困惑）。

### N-8　`WithOpenIdentity` 被导出，生产代码不应调用（已在注释声明，但无技术约束）

`middleware.go:476-483` 导出了 `WithOpenIdentity`，仅供 `billing/open_api_test.go:131` 使用。
注释已写明「生产代码不应调用它」，但**没有任何机制阻止**。当前业务 handler 都是
`OpenIdentityFrom(r.Context())`，而 `WithOpenIdentity` 出现在业务包里就等于可以伪造身份。
**建议**：把测试改用 `httptest` 走完整中间件（更真实），或把 `WithOpenIdentity` 降为包内
（测试放同包）。当前风险低（只在测试里），但这是一个「未来某天会被误用」的 API 面。

### N-9　`TouchUsage` 同步调用在热路径上，且 429 也写库（M-2 修复的代价）

第 2 道审查的 M-2 修复把 `TouchUsage` 提前到限流之前并改用 `context.WithoutCancel`
（`middleware.go:324-343`）。正确性没问题，但带来两个新问题：

1. **每个成功验签的请求（含最终 429 的请求）都在响应前同步执行一次 DB UPDATE**。
   批量同步型集成商打满配额时，等于每个请求多一次写库——这正是限流要挡的场景。
   M-2 的注释说「代价可控」，但没有给出量级估算。建议：
   改为**异步**（goroutine + `context.WithoutCancel`，失败只记日志），或加节流
   （同一 key 每 N 秒最多写一次）。
2. 异步化后要确保 goroutine 不泄漏（用带超时的 ctx），否则 DB 慢时会堆积。

### N-10　限流存储是进程内令牌桶，多实例放大 N 倍（已在 QUEUE 记录，但应升级为部署阻断项）

`cmd/adapter/openapi_redis.go:61-127` 的 `OpenAPIRateLimiter` 用的是 `ratelimit.NewLimiter(nil)`
（进程内），而注释与 `docs/QUEUE.md:49` 都写明了限制。这个「如实标注」值得肯定，
但**当前装配层没有任何机制阻止多实例部署**（`openapi_wiring.go:128` 无条件构造进程内限流器）。
建议：在 `buildOpenAPIMiddleware` 里检查 `deps` 是否声明了「多实例」环境变量（或至少 `slog.Warn`
在 `cfg.Proxy.TrustedProxies` 非空时提示），把「扩容即失效」变成启动期可见的警告，
而不是只在文档里。

### N-11　`Decrypt` 的聚合错误里含密钥序号，属于可接受的信息面

`laravel_crypt.go:145` 的聚合错误含「第 N 把」与原因。这是第 2 道审查 L-2 的修复，
只进日志（`middleware.go:231` 的 `error` 字段），不进响应。**正确**。记录在此仅说明已核对。

### N-12　gofmt 未通过（5 个文件）

`gofmt -l` 报告：

```
internal/platform/apauth/middleware_test.go
internal/platform/apauth/signature.go
internal/platform/apauth/signature_test.go
cmd/api/openapi_wiring.go
cmd/api/routes.go
```

前 3 个是**对齐/CRLF**问题（`signature.go` 整个文件是 CRLF），后 2 个是缩进。
虽然 CI 门禁（`go vet → go build → go test -race → spectest`）不含 gofmt，但
`docs/standards/README.md` 的自检清单要求「生成物未手改」之外还有代码风格一致性。
**建议**：提交前统一 `gofmt -w`（注意 CRLF 转 LF 会让 diff 变大，建议单独一个格式化提交）。

---

## 已确认正确的点（简述）

逐项核对用户问题的答案：

| # | 问题 | 结论 |
| --- | --- | --- |
| 1 | 验签与 nonce 顺序 | **正确**。`middleware.go:301` 验签在 `:307` `Claim` 之前。构造攻击路径（窃听 nonce → 抢先发错签名 → 占住 nonce → 真实请求被判 409）被阻断。`TestMiddlewareNonceReplayReturns409` 覆盖。 |
| 2 | 七类失败响应字节相同 | **正确**（对 7 类而言）。`fail()` 统一 `errs.New(CodeIDNSignatureInvalid)`，`WriteProblem` 的 `instance` 是 `r.URL.Path`（同一路径），`request_id` 来自 context（同一请求）。`TestMiddlewareRejectsAllAuthFailuresIdentically` 实测通过。**注意**：`timestamp_expired` 是同函数处理的第 8 类，响应体与 7 类相同——这**否定了** `middleware.go:263-266` 与 `signature.go:26-29` 注释宣称的「单独文案」（见 B-2(a)）。`lookup_error` / `nonce_store_error` / `rate_limit_error` 返回 5xx，与 401 不同——但这些是**系统故障**，不是「鉴权失败」，区分它们是正确的（否则集成商会把服务故障当成自己配错）。 |
| 3 | MAC 先于解密 | **顺序正确**（`laravel_crypt.go:192-195` 先校验 MAC，`:204-205` 才 CBC 解密）。顺序若反，padding 错误会先于 MAC 暴露，构成 padding oracle；当前实现无此问题。**但 MAC 本身算错了**（B-1），所以这条的「正确性」在当前实现里没有实际意义。 |
| 4 | 恒定时间比较 | **正确**。`signature.go:195` 用 `hmac.Equal`；`laravel_crypt.go:193` 用 `hmac.Equal`。全仓 grep 未发现用 `==` / `bytes.Equal` / 字符串比较签名或 MAC。 |
| 5 | nonce 原子性 | **正确**。生产用 `redis.Client.SetNX`（`openapi_redis.go:54`），单命令原子；测试用 mutex 伪存储（`nonce_test.go:33-45`），`TestNonceConcurrentSameValue` 20 并发只 1 成功。**但**：伪存储不验证「真 Redis 在集群/主从切换下的语义」，属可接受的测试边界。 |
| 6 | 限流绕过 | **正确**。验签失败在 `:302` 返回，不会走到 `:346` 的 `Allow`，**不消耗配额**；nonce 存储故障在 `:320` 返回 5xx，**也不会走到限流**（但会拒绝请求——这是 fail-closed，正确）。注意：`TouchUsage` 现在在限流**之前**（M-2 修复），所以验签通过但被限流的请求**会**写一次库——这是刻意的，见 N-9。 |
| 7 | IP 白名单 | **基本正确**。`net.ParseIP` 对空串返回 nil → 拒绝（`middleware.go:84-86`）；CIDR 用 `net.ParseCIDR`；空条目跳过。**IPv4-mapped 差异见 N-1**（当前不可利用）。 |
| 8 | timing 侧信道 | **不泄露**。时间戳检查只依赖请求头与服务器时钟，与 api_id 是否存在无关；且 `api_id_not_found`（`:237`）与 `timestamp_expired`（`:267`）都在**查库之后**，两者对不存在的 api_id 都返回 `api_id_not_found`（`key == nil` 先返回），所以攻击者无法用时间戳探测密钥存在性。 |
| 9 | body 回填 | **正确**。`readBody` 用 `io.LimitReader(maxBodyBytes+1)`，超限 413；`r.Body` 被回填（`:430`），下游可重读；chunked 与 `Content-Length` 不符都由 `io.ReadAll` 处理（N-5 补测试）。 |
| 10 | Laravel Crypt 兼容性 | **JSON 字段名正确**（`iv`/`value`/`mac`，忽略 `tag` 是安全的——CBC 下 Laravel 的 `tag` 是空串，`ensureTagIsValid` 对非 AEAD 且 tag 为字符串会抛异常，但 `encryptString` 写的是 `""` 不是 `null`，所以 Go 忽略 `tag` 字段是兼容的）。**base64 层次正确**（外层 base64 → JSON → 内层 base64）。**MAC 计算错误**（B-1）。**`APP_KEY` 解码正确**（`laravel_crypt.go:99-109` 与 `EncryptionServiceProvider.php:62-65` 的 `base64:` 前缀处理一致）。 |
| 11 | 规范化 | **格式正确，但路径段有阻断级差异**（B-3），query 排序语义有差异（N-3）。RFC3986 编码用 `%20` 而非 `+`（`signature.go:213-227`），与 PHP `rawurlencode` 一致；同名参数按值排序正确；空 query 保留空行正确。 |
| 12 | Host 处理 | **基本正确**（N-2 记录了 trim 与 IPv6 方括号差异）。 |
| 13 | 过期边界 | **正确**。`IsExpired` 用 `now.After(expiresAt)`（严格大于 → expiresAt == now 不算过期），与 Carbon `isPast()` 的 `lessThan(now)`（严格小于 → 等于不算过去）语义一致。`TestAPIKeyIsExpired` 覆盖四个边界。**但**：时间值本身的时区处理有隐患（见「未覆盖 / 无法验证」）。 |
| 14 | scope 映射 | **逐条正确**。脚本比对 27 个 spec operation 与 `openScopeMap`：27/27 一致（method + path + scope 全部匹配），无孤儿、无漏配。`TestOpenScopesAreKnown` 把 8 个 scope 硬编码为白名单，能挡拼写错误。 |

其它已确认正确：

- **fail-closed 彻底（用户问题 15）**：`NewMiddleware` 四个依赖任一 nil 即拒绝构造；`NewNonceGuard(nil)` 拒绝；
  `NewCryptDecrypter` 无密钥拒绝；`NewOpenAPIKeyRepo(nil)` 拒绝；`NewOpenAPINonceStore(nil)` 拒绝；
  `buildOpenAPIMiddleware` 缺 DB / Redis / APP_KEY 任一即返回 error，路由挂 503
  （`openapi_wiring.go:88-101`）。`Decrypt` 失败绝不回退密文原文（`laravel_crypt.go:125-149`）。
  逐条 grep「悄悄放行」分支：**未发现任何**「存储/依赖故障 → 放行」的路径。
  `Usage` 是唯一的「失败不影响请求」分支，它本来就只是审计信息（`:335-343` 注释明确）。
- **错误信息泄露（用户问题 16）**：日志里 `api_id` 用 `hashAPIID`（sha256 前 8 字节 hex，`middleware.go:400-406`）；
  `secret` 不出现在任何日志、任何错误消息、任何响应；响应里 `PLT_INTERNAL` 的 detail 被 `WriteProblem` 清空
  （`errs.go:28-30`）。**一处可接受的信息面**：`middleware.go:231-233` 的 `lookup_error` 日志含
  `err.Error()`，而适配层 `apikey_auth.go:55` 的错误含 SQL 上下文（`查询开放 API 密钥失败: ...`），
  会把**数据库错误文本**写进日志（可能含表名/列名，不含凭据）。属低风险，记录备查。
  `CryptError.Reason`（`laravel_crypt.go:53`）不含密文或密钥，安全。
- **DoS 面（用户问题 17）**：解密在 `api_id` 存在且通过前四道检查后才执行（`:273`），
  **`api_id` 不存在时不会解密**（`:237` 已返回）。错签名请求的成本是：1 次 DB 查询
  （`LookupByAPIID`）+ 1 次解密 + 1 次 HMAC——CPU 很低（实测约 µs 级），真正的放大面是
  **DB 查询**（每个错签名请求一次 `uk_api_id` 查询）。第 2 道审查 M-4 已记录，QUEUE 已登记，
  属「已知且有意延后」的加固项。本审查同意该判断：**当前不阻断**，但应在业务上线前补
  「按 api_id_hash + IP 的失败计数限流」。
  另：`Decrypt` 对多密钥会逐把尝试（`laravel_crypt.go:136-148`），密文来自 DB 不由请求控制，
  攻击者无法用它放大 CPU；但若库里存在损坏行且配置了 3 把密钥，单请求会做 3 次 base64+JSON+HMAC。
  当前密钥数 ≤ 2，可忽略。
- **第 2 道审查的修复已确认合入**：`minSecretLen = 16`（`:169`、`:282-285`）含空 secret 与短 secret 测试；
  `TouchUsage` 顺序（`:324-343`）；限流读取侧钳制（`openapi_redis.go:99,118-120`）；
  `mountOpenRoutes` 返回 error（`openapi_wiring.go:229-261`，`routes.go:583-591` 上抛）；
  spec 27/27 补齐 401/403/429/503（脚本统计：`ops=27, 401=27, 403=27, 429=27, 503=27`）；
  `APP_PREVIOUS_KEYS` 启动告警（`openapi_wiring.go:107-115`）。

---

## 未覆盖 / 无法验证的点

### U-1　旧库 `DATETIME` 的时区假设未经验证（可能造成过期判断偏移 8 小时）

**关键事实（已从真实文件读到的）**：

- 旧库 `api_keys.expires_at` / `disabled_at` / `last_used_at` 是 **`datetime`（无精度、无时区）**
  （`old_backend/database/schema/mysql-schema.sql:166-186`）；
- Laravel 连接配置 `'timezone' => env('DB_TIMEZONE', '+08:00')`（`old_backend/config/database.php:19`），
  `old_backend/.env` **没有** `DB_TIMEZONE`（`.env.example:50` 里是注释掉的注释行）→ **实际用 `+08:00`**。
  即 Laravel 写入的 `expires_at` 字面值是**北京时间**。
- Go 侧业务连接固定 `time_zone='+00:00'` + `loc=UTC`（`internal/platform/db/db.go:62`），
  读到的同一个字面值 `2026-11-21 12:00:00` 会被解释成 **UTC 12:00**。

若 `identity_api_keys` 的行是**旧库原始行直接迁过来**（`000034` 只建表、无数据迁移，
`backend/cmd/etl/` 只有结构迁移工具），则 `IsExpired` 判断会比实际**晚 8 小时**：

- 密钥本应在北京时间 12:00 过期，Go 认为 UTC 12:00 才过期 = **北京时间 20:00**，多活 8 小时；
- 反向场景（禁用时间 `disabled_at` 非 NULL 即拒）不受影响（只判非空）；
- `last_used_at` 写入用 `CURRENT_TIMESTAMP(3)`（`api_key_auth.sql:40`），会话时区是 UTC，
  所以 **Go 写入的值与旧库写入的值时区不同**——同一列混存两种时区，后续统计会错。

**本审查无法验证**：这个表是「新系统从零开始用」还是「旧库数据已迁移」。若为后者，必须在迁移时
把 `datetime` 字面值减去 8 小时（或把表迁移脚本的会话时区设为 `+08:00` 读出后再写 UTC）。

**建议**：在 `000034` 迁移注释或部署文档里写死「旧库 `api_keys` 数据的时区转换规则」，
并加一条 `//go:build integration` 用例：插入 `expires_at='2026-11-21 12:00:00'`，
断言 `IsExpired` 在 UTC 04:00（北京时间 12:00）时返回 true。

### U-2　`AuthenticateOpenApi.php` 的 `findByApiId` 用 `->with('user')->first()`，PII 与 UserActive 口径对齐未验证

Go 侧 `api_key_auth.sql:27-30` 的 `CASE WHEN u.id IS NOT NULL AND u.deleted_at IS NULL AND u.status = 1` 与
PHP `:68` 的 `! $user instanceof User || (int) $user->status !== 1 || $user->trashed()` 语义一致。
但**没有**考虑「用户存在但 status 为其它值」（旧库 `status` 列是否只有 0/1？）——New schema
`identity_users.status` 有 `CHECK (status IN (0,1))`，旧库如果有 2 等值，ETL 可能转换。
属可接受的迁移假设，记录备查。

### U-3　`secret_hint` 列未取，不影响鉴权——已确认

`APIKey` 结构体不含 `secret_hint`（`middleware.go:52-64` 注释明确），`LookupAPIKeyByApiID` 也没 SELECT 它。
这是正确的「最小投影」原则。

### U-4　`openapi.yaml` 的 `security` 声明——已用脚本验证完整

脚本统计 27 个 open operation 的 `security:` 块：**27/27 都声明了 `hmacAuth: []`**，无遗漏。

### U-5　测试有效性（用户问题 18/19）

**能通过的无效断言（即使实现有 bug 也会绿）**：

1. `laravel_crypt_test.go` 全系列——因 `encryptForTest` 与生产代码共享同一 MAC 错误（B-1），
   所有「往返成功」类断言都是自证。**这是本批最严重的测试失效**。
2. `middleware_test.go:163-168` 的 `signInput.signature()` 用生产 `CanonicalString`，
   规范串若错，测试与实现同错（N-4）。
3. `serve()`（`middleware_test.go:201-214`）结尾的 `if nextCalled && rec.Code == http.StatusOK { return rec }`
   与后面的 `return rec` 完全等价——死代码，但不影响断言有效性。
4. `TestMiddlewareRejectsAllAuthFailuresIdentically` 用 `reference` 变量跨 subtest 共享，
   且 subtest 是串行执行（`t.Run` 无 `t.Parallel`），所以比较有效。但**它只比较响应体**，
   **没有比较 header**——`Content-Type` 相同（都是 problem+json），但 `Retry-After` 等只在 429 出现，
   不在七类内，所以不影响。**建议**：显式断言七类的 header 集合相同（当前碰巧相同）。

**完全没测的关键路径**：

1. **真实 Laravel 密文**（B-1 的直接原因）——必须补。
2. **`Content-Length` 与实际不符**（N-5）。
3. **`openScopeMap` 与 `openapi.yaml` 的自动比对**——当前 `openapi_wiring_test.go` 只测映射表内部一致性
   （覆盖、孤儿、白名单），**不读 spec**。本次审查用脚本人工比对 27/27 一致，但**这条不会随代码演进自动守门**。
   建议加测试：解析 `openapi.yaml` 的 open 段，逐条比对 `openScopeMap`。
4. **`mountOpenRoutes` 的 error 路径**（键失配时返回 error）——`TestOpenWiredRoutesGetRealHandlers`
   只验证映射键格式，**没有**构造「键失配 → error」的用例。
5. **`nonce` 在 TTL 边界的行为**（`TestNonceTTLCoversSkewWindow` 只测常量大小）。
6. **`Allow` 的 `perMinute > maxPerMinute` 钳制**——`openapi_redis_test.go`（在 `cmd/adapter`）
   有 `TestOpenAPIRateLimiterInvalidConfig` 测 `perMinute=0`，但**没有**测 `perMinute=65535` 被钳到 600。
7. **`mountOpenAuthUnavailable` 的 401/503 语义**——`main_test.go:180-195` 覆盖了，
   但只是「任一 Authorization 头 → 503」，没有测「格式正确的 HMAC 头 → 503」。
8. **仓储方法 `LookupByAPIID` / `TouchUsage` 没有 sqlmock 单测**。
   `.claude/rules/repository.md:34` 要求「每个仓储方法至少一条 `sqlmock` 单测，断言 SQL 文本 + 参数顺序 + 扫描目标」。
   `apikey_auth_test.go` 只测了 `decodeScopes` / `splitIPList` / 限流器 / 构造函数，
   **对两个 db 方法零覆盖**。同类仓储（如 `billing_admin_extra_test.go:16`）是遵守这条规则的。
   后果：SQL 列序变化（如 sqlc 重新生成时列顺序变了）、`sql.NullString` 的 `Valid` 语义写错，
   都不会被单测发现——而 `TouchUsage` 的 `sql.NullString{Valid: ip != ""}`（`apikey_auth.go:84`）
   正是「ip 为空时写 NULL」这种容易写错的逻辑。
9. **`decodeScopes` 的 `null` 分支与空字符串分支**：测试覆盖了，但**没测**「scopes 列是 JSON 对象/数字」
   这类损坏形态（`TestDecodeScopesCorrupt` 只测了对象）。
10. **`minSecretLen` 的边界**：新增的 `TestMiddlewareRejectsShortSecret` / `TestMiddlewareAcceptsMinLengthSecret`
   覆盖了 15/16 边界，**但没有测 `minSecretLen - 1` 与 `minSecretLen` 的中间值**（当前用 1 和 15，够了）。

---

## 规范自检（按 `docs/standards/README.md`）

| 项 | 状态 |
| --- | --- |
| `npm run build:api` | ✅ `go build ./...` 通过 |
| `npm run test:api` | ✅ `go test` 三个相关包通过（`apauth` / `adapter` / `api`） |
| 无 `_` 吞 error | ✅ 审查范围内未见（`r.Body = io.NopCloser(...)` 是正常用法） |
| 新代码有测试 | ⚠️ 大部分有，但关键路径缺测（U-5） |
| 生成物未手改 | ✅ `db/gen/api_key_auth.sql.go` 由 sqlc v1.31.1 生成 |
| 仓储 sqlmock 单测 | ❌ `LookupByAPIID` / `TouchUsage` 两条仓储方法零 sqlmock 覆盖，违反 `.claude/rules/repository.md:34`（U-5 #8） |
| `openapi.yaml` 四者同步 | ⚠️ spec 已改（340 行），`shared/types/api/openapi.d.ts` 已改（124 行），但本审查未验证前端 API 层 |
| Redis key 文档 | ❌ `docs/architecture/redis-keys.md` **没有**记录 `caiwu:openapi:nonce:{keyID}:{sha256}` 这个新键（grep 无命中）。按 CLAUDE.md「涉及 Redis 变更必须同步更新 redis-keys.md」，这是**规范违反**。 |

---

## 建议的最小修复集（按优先级）

| 序 | 项 | 位置 | 工作量 |
| --- | --- | --- | --- |
| 1 | **修 MAC 计算：用 base64 字符串而非原始字节**（B-1） | `laravel_crypt.go:192,219-224` + 测试改用真实 Laravel 样本 | 2 行 + 测试重写 |
| 2 | **路径改用原始编码**（`r.RequestURI` 截 `?` 前，或 `EscapedPath()`）（B-3） | `middleware.go:292-300` + spec 写明 + 金标准向量 | 10 行 + 测试 |
| 3 | 时间戳窗口改为可配置 + 构造期断言 `nonceTTL >= 2*skew` + 恢复独立文案或改注释（B-2） | `signature.go:198-210` + `nonce.go:31-36` + `config.go` + `middleware.go:263-266` | 半天 |
| 4 | 补 `redis-keys.md` 的 nonce 键 + 统一文档命名（B-4 / 规范违反） | `docs/architecture/redis-keys.md` + 2 份任务卡 | 10 分钟 |
| 5 | 澄清旧库 `expires_at` 时区迁移规则（U-1） | `000034` 注释或部署文档 | 1 小时 |
| 6 | 加规范串金标准向量（N-4） | `signature_test.go` + spec | 半天 |
| 7 | 加 `openScopeMap` ↔ `openapi.yaml` 自动比对测试（U-5 #3） | `openapi_wiring_test.go` | 2 小时 |
| 8 | `gofmt -w`（N-12） | 5 个文件 | 5 分钟（单独提交） |

前 2 项合计 20 分钟，能消除两个「生产上 100% 失败」的阻断性问题；前 4 项不到 1 天，能清掉全部阻断项。

---

## 审查结论依据（可复现命令）

```bash
# B-1：用真实 Laravel 生成密文，Go 侧按 middleware.go 的 computeLaravelMAC 校验
#      结果：Go 实现 false，Laravel 实际 true（见 B-1 复现段）
php -r 'require "old_backend/vendor/autoload.php";
  $k=str_repeat("\x11\x22\x33\x44",8);
  echo (new Illuminate\Encryption\Encrypter($k,"AES-256-CBC"))->encryptString("sk_live_x");'

# B-3：路径解码行为
go test -run TestPathDecodingObservation  # 临时用例，观测后已删

# scope 映射：脚本比对 openapi.yaml 与 openScopeMap
#      结果：27/27 一致

# spec 错误响应：脚本统计
#      结果：27 ops，401/403/429/503 各 27

# 编译与测试
go build ./... && go test -count=1 ./internal/platform/apauth/ ./cmd/adapter/ ./cmd/api/
#      结果：全部通过（这也说明现有测试挡不住 B-1/B-3）
```
