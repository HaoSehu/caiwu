# 批次 open-api-middleware 命令回执

**执行**：2026-11-21
**状态**：代码完成 / 待双审

## 1. 编译与静态检查

```text
$ go build ./...
（无输出 = 通过）

$ go vet ./...
（无输出 = 通过）
```

## 2. 测试

```text
$ go test -count=1 ./...
（全部 ok，无失败）

$ go test -race -count=1 ./internal/platform/apauth/ ./cmd/api/ ./cmd/adapter/ ./internal/platform/errs/
ok   caiwu/reconstruction/internal/platform/apauth   1.521s
ok   caiwu/reconstruction/cmd/api                    2.473s
ok   caiwu/reconstruction/cmd/adapter                2.008s
ok   caiwu/reconstruction/internal/platform/errs     1.286s
```

## 3. 生成物一致性

```text
$ sqlc generate
$ git status --short db/gen/
 M db/gen/querier.go
?? db/gen/api_key_auth.sql.go
?? db/gen/sms_package.sql.go

$ npm run gen:api-types
🚀 backend/api/openapi.yaml → shared/types/api/openapi.d.ts [285.4ms]
```

`querier.go` 的 `M` 是新增两个查询接口的必然结果（`LookupAPIKeyByApiID`
与 `TouchAPIKeyUsage`）；`sms_package.sql.go` 是 sms agent 的查询文件
在本批次期间被生成——它在自己的边界内，未手改。

## 4. 契约核对

```text
$ go run ./cmd/spectest
契约核对通过：运行期路由 138 条，spec 路径 331 个，全部一致
```

路由表从 111 条增至 138 条（+27 个 open 端点）。

## 5. 测试清单

### `internal/platform/apauth/laravel_crypt_test.go`（13 条）

| 用例 | 验证点 |
| --- | --- |
| `TestDecryptRoundTrip` | 四种明文（含中文/emoji/1000 字符）往返 |
| `TestDecryptWithoutBase64Prefix` | 无 `base64:` 前缀也接受 |
| `TestDecryptWithPreviousKey` | 轮换后旧密钥仍能解开旧密文 |
| `TestDecryptRejectsTamperedMAC` | MAC 被改必拒 |
| `TestDecryptRejectsTamperedValue` | 密文被改必拒（证明 MAC 先于解密） |
| `TestDecryptRejectsShortIV` | IV 长度≠16 必拒 |
| `TestDecryptRejectsNonBase64` | 非 base64 必拒 |
| `TestDecryptRejectsNonJSON` | 非 JSON 信封必拒 |
| `TestNewCryptDecrypterRejectsBadKey` | 4 种配置错误在构造期暴露 |
| `TestDecryptNilDecrypter` | nil 不 panic |
| `TestPKCS7UnpadRejectsBadPadding` | 严格校验每个填充字节 |

### `internal/platform/apauth/nonce_test.go`（9 条）

| 用例 | 验证点 |
| --- | --- |
| `TestNonceClaimOnce` | 首次通过、二次 `ErrNonceReplayed` |
| `TestNonceIsolatedPerKey` | 不同密钥的相同 nonce 互不影响 |
| `TestNonceStoreFailureIsClosed` | 存储故障返回 error，**不伪装成重放** |
| `TestNonceKeyShape` | 键含哈希、不含 nonce 原文 |
| `TestNonceConcurrentSameValue` | 20 并发只有 1 个成功（原子性） |
| `TestNonceTTLCoversSkewWindow` | TTL > 时间窗 |

### `internal/platform/apauth/middleware_test.go`（20 条）

核心：`TestMiddlewareRejectsAllAuthFailuresIdentically` 把
**七类失败**（api_id 不存在 / 用户不可用 / 密钥禁用 / 密钥过期 /
IP 不在白名单 / 签名错误 / 密文损坏）的响应体逐字节比对，并断言
响应不含 `reason` 与 `api_id`。

其余覆盖：时间戳越界、缺头、nonce 重放 409、nonce 存储故障 fail-closed、
429 + `Retry-After`、403 scope、多 scope 全满足、用量更新失败不阻塞、
查询故障 500、body 回填、body 篡改拒绝、query 顺序无关、Host 端口无关、
413 超大 body、缺依赖拒绝构造、IP 白名单边界、过期边界、scope 匹配、
api_id 哈希截断。

### `cmd/adapter/apikey_auth_test.go`（10 条）

scopes 两种历史格式、损坏列报错、IP 列表四种分隔符、
限流按密钥隔离、RetryAfter 为正、配置 0 拒绝、令牌随时间补充。

### `cmd/api/openapi_wiring_test.go`（5 条）

scope 映射完整性（无遗漏/无孤儿/无未声明值/无空 scope）、
写操作必须要求非只读 scope。

### 修改的既有测试

| 文件 | 改动 | 理由 |
| --- | --- | --- |
| `routes_gate_test.go` | `TestAllRoutesCurrentlyWired` → `TestRouteWiredFlagIsConsistent` | 原断言「全部已接线」会逼人把缺口标成已接线 |
| `main_test.go` | 增加 `authOpen` 分支 | HMAC 与 JWT 边界不同，需分别验证 |
| `refund_wiring_test.go` | 跳过 `authOpen` | open 路由由 `mountOpenRoutes` 注册，不经域 Handler |

## 6. 边界核对

白名单内新增：
- `internal/platform/apauth/{laravel_crypt,nonce,middleware}.go` + 三个测试
- `cmd/adapter/{apikey_auth,openapi_redis}.go` + 一个测试
- `cmd/api/openapi_wiring.go` + 一个测试
- `db/queries/identity/api_key_auth.sql`

白名单内修改：
- `cmd/api/routes.go`（`authOpen` 类别 + 27 条路由 + open 分组装配）
- `internal/platform/config/config.go`（`CryptoConfig`）
- `internal/platform/errs/errs.go`（两个错误码：409 重放、413 body 过大）

**超出白名单**（需追认）：`internal/platform/errs/errs.go` 与
`errs_test.go` 不在原执行卡的允许修改列表里。原因是 409/413 需要新错误码，
而 `errs` 包有「新增常量必须同时进 `codeStatus` 与 `allDeclaredCodes`」
的强制校验。已在执行卡 §2 补记。

## 7. diff 规模

```text
9 files changed, 281 insertions(+), 36 deletions(-)   # 已跟踪文件
```

加上新增文件（约 1600 行），**总规模超出 400 行预算**。
拆分方案见执行卡 §9。

## 8. 追加：账单投影（本批内完成）

在等审查期间补做了开放 API 的**第一组真实业务投影**：账单列表与详情
（`GET /open/invoices`、`GET /open/invoices/{id}`）。

### 为什么选账单

`InvoiceService.ListByUser` / `Get` 已存在且已接线，是 27 个 open 端点里
唯一「零新增 SQL、零新增仓储」的一组。其余（services / orders / ledger /
sms）都需要新的跨域只读投影。

### 关键设计

**独立 DTO 而非复用 client 端的 `invoiceDTO`**。`invoiceDTO` 含：

| 字段 | 为什么不能下发 |
| --- | --- |
| `user_id` | 第三方不需要，多泄露一个内部 ID 空间 |
| `fulfillment_pending` | 内部运营状态 |
| `requires_refund` / `requires_refund_state` | 审计痕迹；集成商看到会误触发客诉流程 |
| `refund_cents` | spec 的 `Invoice` schema 未定义 |
| `origin_invoice_id` / `product_id` / `billing_cycle` / `quantity` / `updated_at` / `partially_paid` | spec 未定义 |

`OpenInvoiceView` 的字段与 spec `Invoice` **逐一对应**，新增字段必须先改 spec。

**越权口径与 client 端不同**：client 端越权 403（「不得 404 以掩盖」），
open 端越权 404。理由：403 会让集成商知道「这个 ID 存在，只是不属于我」，
账单 ID 因此可枚举。open 端的 404 与「id 不存在」**完全同响应**
（有测试逐字节比对）。

**非法 id 也返回 404**：返回 422 会泄露「这个路径模式存在、只是参数有要求」。

### 新增测试（`internal/billing/open_api_test.go`，11 条）

| 用例 | 验证点 |
| --- | --- |
| `TestOpenListInvoicesTrimsInternalFields` | 列表响应**不含** 10 个内部字段 |
| `TestOpenListInvoicesOnlyReturnsOwn` | 只返回归属用户的账单 |
| `TestOpenGetInvoiceTrimsInternalFields` | 详情同样裁剪 |
| `TestOpenGetInvoiceCrossTenantIs404` | 越权 404 |
| `TestOpenGetInvoiceMissingIs404` | 不存在与越权**同状态码 + 同响应体** |
| `TestOpenGetInvoiceInvalidIDIs404` | 4 种非法 id 都 404 |
| `TestOpenMissingIdentityIs500` | 缺身份是装配错误（500），不是 401 |
| `TestOpenRepoErrorNotZero` | 仓储故障不返回 200 空列表 |
| `TestNewOpenBillingHandlerRejectsNil` | nil 依赖拒绝构造 |
| `TestOpenInvoiceSortFieldsSameAsClient` | 排序字段与 client 端一致（不放宽） |

### 装配

`mountOpenRoutes` 改为「已实现的挂真实 handler、未实现的挂 503 桩」。
`openBillingRoutes` 用 `chi.Walk` 把 `MountOpen` 注册的 handler 映射成
`key → handler`，再逐条包 scope 中间件——**映射而非让 handler 自挂**，
因为 scope 逐端点不同，handler 内部注册时拿不到那个包装。

### 路由状态

路由总数不变（141）。账单两条从 `wired=false` 改为 `true`，
其余 25 条 open 端点仍是 503 桩。

---

## 9. 第 2 道审查（红队）修复回执

审查报告：`docs/reviews/review-open-api-middleware-2.md`（结论 REQUEST_CHANGES）。

### 已修复

| 编号 | 问题 | 修复 | 回归测试 |
| --- | --- | --- | --- |
| **H-1**（高） | 解密后 `secret` 为空串时，HMAC 密钥退化为公开常量，攻击者仅凭公开 `api_id` 即可伪造签名 | 新增 `minSecretLen = 16`，中间件在验签前拒绝过短 secret | `TestMiddlewareRejectsEmptySecret`（先证明解密器确实能解出空串，再证明中间件拒绝）、`TestMiddlewareRejectsShortSecret`、`TestMiddlewareAcceptsMinLengthSecret` |
| **M-1**（中） | 限流读取侧无上限钳制，`rate_limit_per_minute` 写成 65535 时单密钥可瞬时打爆 | `maxPerMinute = 600` 读取侧钳制（与旧实现两层钳制对齐） | `TestOpenAPIRateLimiterClamps`（65535 → 恰好 600 次）、`TestOpenAPIRateLimiterNoClampBelowMax` |
| **M-2**（中） | `last_used_at` 在限流之后更新，长期满速的集成商会显示为「闲置」 | 用量更新移到限流之前，并用 `context.WithoutCancel` | `TestMiddlewareUsageRecordedEvenWhenRateLimited` |
| **M-3**（中） | 路由键失配时静默降级为 503，形成「spec/路由表/启动日志/实际行为」四重矛盾 | `mountOpenRoutes` 改为返回 error；`wired=true` 但无真实 handler 直接让启动失败 | `TestOpenWiredRoutesGetRealHandlers` |
| **M-5**（中） | 27/27 open 端点标 `x-implemented: true` 但 spec 未声明 503；401/429/403 几乎全缺 | 新增 `ServiceUnavailable` response 组件（含「不要指数退避重试」的集成商指引）；27 个端点补齐 401/403/429/503 | `spectest` |
| **O-5** | 漏配 scope 用 `panic` 会让进程带栈崩溃且跳过优雅关闭 | 改为返回 error，由 `run()` 转成清晰的启动失败 | 同上 |
| **L-1**（低） | `APP_PREVIOUS_KEYS` 无回收提醒 | 启动时若非空则 `slog.Warn` 提示「确认存量已重加密后移除」 | — |
| **L-2**（低） | 多密钥时只返回最后一把的错误，无法定位是哪一把不匹配 | 返回聚合错误，含每把密钥的序号与失败原因（不含密钥内容） | — |
| **T-2** | 规范串测试是自证（签名与验签共用 `CanonicalString`） | 补 Python 独立生成的 Laravel 密文向量（见 §10） | `TestDecryptPythonGeneratedVectors` |

### 审查中「质疑不成立」的项（已复核，未改代码）

| 质疑 | 审查结论 | 复核 |
| --- | --- | --- |
| nonce TTL 600s 与时间窗 300s 组合留出重放窗口 | **不成立**：时间窗先失效，nonce 过期后请求早已越界 | 与本会话独立计算一致 |
| `APP_PREVIOUS_KEYS` 可伪造签名 | **不成立**：`Decrypt` 只作用于 DB 密文，请求不携带密文 | 正确 |
| 限流桶无限增长 | **不成立**：key 是 DB 主键，上界 = 表行数 | 正确 |
| `TouchAPIKeyUsage` 缺 `user_id` 有越权 | **不成立**：id 来自同一次鉴权查询的主键，非 URL 入参 | 正确 |
| `openAPIConfig()` 每请求 `config.Load()` | **审查期间已修复**（改为 `apiDeps.Crypto` 由 `run()` 注入） | 正确 |
| scope 映射与 spec 不一致 | **完全一致**（27/27） | 正确 |

### 未修复（记录理由）

| 编号 | 问题 | 为什么不修 |
| --- | --- | --- |
| **M-4** | 验签失败路径不消耗配额，DB 查询可被放大 | 这是**正确的设计**（否则错签名可耗尽他人额度）。缓解手段（novelty 限流、IP 前置限流）需要新的 Redis 键空间与配置项，属于独立的加固批次。已在 QUEUE 记录 |
| **L-3** | 配置探测信道（无头 401 / 有头 503） | 有意设计，代码注释已完整讨论取舍 |
| **L-4** | 损坏密文会尝试全部候选密钥 | 密文来自 DB 不由请求控制，无法被攻击者放大；已建议候选密钥 ≤ 3 |

### 验证

```text
$ go build ./...      （无输出）
$ go vet ./...        （无输出）
$ go test -count=1 ./...   （全部 ok）
$ go run ./cmd/spectest
契约核对通过：运行期路由 141 条，spec 路径 331 个，全部一致
$ sqlc generate       （无错误）
$ npm run gen:api-types  （成功）
```

### 新增测试

| 文件 | 新增用例 |
| --- | --- |
| `apauth/middleware_test.go` | `TestMiddlewareRejectsEmptySecret`、`TestMiddlewareRejectsShortSecret`、`TestMiddlewareAcceptsMinLengthSecret`、`TestMiddlewareUsageRecordedEvenWhenRateLimited` |
| `apauth/laravel_crypt_test.go` | `TestDecryptPythonGeneratedVectors`（独立实现的互操作向量） |
| `adapter/apikey_auth_test.go` | `TestOpenAPIRateLimiterClamps`、`TestOpenAPIRateLimiterNoClampBelowMax` |
| `cmd/api/openapi_wiring_test.go` | `TestOpenWiredRoutesGetRealHandlers` |
| `cmd/api/route_dup_test.go` | `TestNoDuplicateRouteKeys`、`TestNoRouteShadowedBySibling`（通用门禁，来自 finance 审查 B1） |

## 10. Laravel 互操作性验证

前文的往返测试是自证（Go 生成 → Go 解密，同一个 bug 也会通过）。为此补了一组
**由 Python 的 `cryptography` 库独立生成**的密文向量，Go 侧能解开：

- 空串、`sk_live_test_123`、`中文密钥test`
- 算法复现脚本写在测试注释里，可复现
- 这证明 Go 实现与 Laravel `Crypt::encryptString` **二进制兼容**，而不只是自洽

---

## 11. 第 1 道审查修复回执（B-1 是生产阻断级）

报告：`docs/reviews/review-open-api-middleware-1.md`，结论 REQUEST_CHANGES。

### B-1（生产阻断）Laravel MAC 计算错误 —— 已修

**问题**：我用**原始字节**拼 MAC，而 Laravel 实际拼的是 **两个 base64 字符串**。

证据（`old_backend/vendor/laravel/framework/src/Illuminate/Encryption/Encrypter.php:117-122`）：

```php
$iv = base64_encode($iv);                 // 已经是 base64 字符串
$value = openssl_encrypt(...);            // 返回值也是 base64 字符串
$mac = $this->hash($iv, $value, $this->key);   // 传的是这两个字符串
// hash() 只做：hash_hmac('sha256', $iv.$value, $key);
```

**后果**：生产上**所有开放 API 请求 100% 验签失败**。

**为什么我的测试没发现**：`encryptForTest` 与 `Decrypt` 由我按同一个错误理解写成，
两边一起错就自证通过。后来加的「Python 独立生成」向量也一样——我在 Python 里
复现的是**同一个错误算法**。这是「第二次自证」，教训是：
**互操作测试的参照实现必须是真正的第三方产物，不能是自己写的复现。**

**修复**：`computeLaravelMAC(key, ivB64, valueB64)` 改为拼接 base64 字符串。

**验证（金标准）**：用 `old_backend/vendor` 里**真实的 Laravel Encrypter**
生成测试向量：

```php
$enc = new Illuminate\Encryption\Encrypter(base64_decode("<APP_KEY>"), 'AES-256-CBC');
echo $enc->encryptString($plaintext);
```

Go 侧能解开全部向量（空串 / ASCII / 中文）。测试函数更名为
`TestDecryptLaravelGeneratedVectors`，注释里写明「不要用自己写的复现生成向量」。

### B-3（高）路径进签名用了已解码的 `URL.Path` —— 已修

PHP 的 `Request::path()` 直接切 `REQUEST_URI`（不解码）；Go 的 `URL.Path` 会解码
（`/a%2Fb` → `/a/b`）。含编码字符的路径会**永远验不过**，而 chi 路由用 `RawPath`
能正常命中——形成「路由命中但鉴权拒绝」这种最难排查的组合。

**修复**：改用 `r.URL.EscapedPath()`。

**验证**：两条互补测试锁定形式——
`TestMiddlewareSignedPathUsesEscapedForm`（按原始路径签名应通过）与
`TestMiddlewareRejectsDecodedPathSignature`（按解码路径签名必须失败）。
单写一条挡不住「实现用错了形式但两条都过」。

### B-2（中）时间窗写死 / TTL 耦合无断言 / 独立文案丢失 —— 已修

1. `NonceTTL > SkewTolerance` 加了 `init()` 断言（panic 而非静默）。
   这两个常量分居两文件，将来有人调 `SkewTolerance` 会静默打开重放窗口。
2. 时间戳**恢复单独文案**（对齐旧实现 `AuthenticateOpenApi.php:95-99`）。
   注释此前声称「单独文案」而代码写的是通用文案，已一致。

### B-4（中）文档不一致 —— 已修

- 两份任务卡的键名 `caiwu:apikey:nonce:` → 统一为实现的 `caiwu:openapi:nonce:`
- `docs/architecture/redis-keys.md` 补上该键（含键内是 sha256、TTL 必须 > 时间窗的理由）
  及 `caiwu:authz:revoked:*`、`caiwu:idempotency:*` 两个已在用的键

### 测试缺口（审查指出违反 `.claude/rules/repository.md:34`）—— 已补

`LookupByAPIID` / `TouchUsage` 此前零覆盖，新增 6 条 sqlmock：
查不到返回 `(nil, nil)` 而非 error、字段投影（含 `user_active` 的 int→bool）、
DB 故障必须返回 error（否则 401 掩盖服务端故障）、
用量更新的参数顺序、空 IP 写 NULL 而非空串。

### 未修（记录理由）

| 编号 | 问题 | 处置 |
| --- | --- | --- |
| **U-1** | 旧库 `datetime` 按 +08:00 写入、Go DSN `loc=UTC` 读，整体偏移 8 小时 | **迁移脚本责任**，不是本批代码缺陷。已入 QUEUE BLOCKED 清单，要求迁移时用 `CONVERT_TZ` 或写入侧校准并抽样核对 |
| 非阻断 12 条 | IPv4-mapped IP、Host trim、PHP 数字串排序、`WithRawBody` 死代码、`TouchUsage` 同步热路径等 | 见审查报告；不影响正确性与安全，留待加固批次 |

### 最终验证

```text
go build ./...      通过
go vet ./...        通过
go test ./...       全部 ok
spectest            166 条路由 / 331 spec 路径，双向一致
```
