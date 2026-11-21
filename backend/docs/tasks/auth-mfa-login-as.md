# 批次 auth-mfa-login-as 交付说明

**执行**：2026-11-21
**状态**：领域层 + 适配器 + 测试完成；**装配层（routes.go / openapi.yaml /
sqlc 生成物）按 BATCH-PLAN 规则留给协调者串行收口**

## 1. 覆盖的 operation（`docs/pending-by-domain.json` 的 domain=auth，5 条）

| operationId | 实现位置 | 状态 |
| --- | --- | --- |
| `adminMfaSetup` | `internal/identity/mfa.go` `MFAService.BeginSetup` + `mfa_http.go` | 已实现 |
| `adminMfaEnable` | `MFAService.Enable` + `mfa_http.go` | 已实现 |
| `adminMfaDisable` | `MFAService.Disable` + `mfa_http.go` | 已实现 |
| `adminLoginMfa` | `AdminService.CompleteMFA`（`admin.go`）+ `mfa_http.go` | 已实现 |
| `adminExchangeLoginAs` | `LoginAsService.Exchange`（`login_as.go`）+ `mfa_http.go` | 已实现 |

**前置能力（本批次顺带补齐，原先均缺失）**：

- `internal/identity/totp.go` —— RFC 4226/6238，SHA-1 / 30s / 6 位 / ±1 窗口 /
  20 字节 Base32 密钥 / 常量时间比较，与 `old_backend/app/Support/Security/TotpService.php`
  逐行等价（RFC 官方向量测试钉住）。
- `cmd/adapter.LaravelCryptCipher.Decrypt` —— Laravel `Crypt` 的**解密侧**，
  与既有 `Encrypt` 对称（TOTP 密钥也用同一信封落库）。
- Redis 三件套适配器 `adapter.IdentityMFAStore`（`GETDEL` 一次性消费）。
- `identity.FailureReason` 增加 `mfa_invalid`（列宽 VARCHAR(32) 够，无需迁移）。

## 2. 验证

```text
$env:GOTOOLCHAIN="local"; go build ./internal/identity/ ./cmd/adapter/   通过
$env:GOTOOLCHAIN="local"; go vet   ./internal/identity/ ./cmd/adapter/   通过
$env:GOTOOLCHAIN="local"; go test -count=1 ./internal/identity/ ./cmd/adapter/
  ok  caiwu/reconstruction/internal/identity
  ok  caiwu/reconstruction/cmd/adapter
go build ./...                                                           通过
```

新增测试：
- `internal/identity/totp_test.go` —— RFC 6238 六个官方向量、±1 窗口、
  非法输入、分组密钥、otpauth URI。
- `internal/identity/mfa_test.go` —— 构造器 fail-closed、绑定三步、
  恢复码一次性/并发、密码+动态码双因子、解密失败回退恢复码。
- `internal/identity/admin_mfa_login_test.go` —— 第一步只发挑战不签令牌、
  第二步与第一步共用收尾、挑战取即删、UA 不符、MFA 未装配时拒绝降级。
- `internal/identity/mfa_http_test.go` —— 路由/入参/同形 401/429/两种字段名兼容。
- `cmd/adapter/identity_mfa_test.go` —— sqlmock 断言 SQL 文本 + 参数顺序 +
  扫描目标；审计 actor_type 白名单与 PII 脱敏；加密往返；控制台地址校验。

## 3. 未完成 / 需协调者处理

### 3.1 装配（必须做，否则端点 404）

1. `cmd/api/routes.go`：`apiRoutes` 增 5 条；`buildHandlers` 构造
   `IdentityMFARepo` / `IdentityMFAStore` / `MFAService` / `LoginAsService` /
   `MFAHandler`，并在公开组挂 `MountPublic`、管理组挂 `MountAdmin`。
   `probeCovered` 也要补一次 `MountPublic`/`MountAdmin`（否则路由自检 panic）。
2. `api/openapi.yaml`：5 个 operation 的 `x-implemented` 改 `true`；
   按 §3.2 的偏差修契约。
3. `npm run gen:api-types`（`shared/types/api/openapi.d.ts`）。
4. `sqlc generate`：`db/queries/identity/mfa.sql` 已登记 6 条语句；
   生成后把 `cmd/adapter/identity_mfa.go` 的手写 SQL 常量换成生成方法
   （SQL 文本/参数顺序已逐字对齐）。

### 3.2 契约偏差（收口时必须改 openapi）

| # | 端点 | 偏差 | 原因 |
| --- | --- | --- | --- |
| 1 | `adminLoginMfa` | 请求字段 `mfa_token` vs 前端 `challenge_token` | 实现两者都收；`adminLogin` 响应需补 `challenge_token`（只增字段） |
| 2 | `adminMfaDisable` | 契约只要 `code`，实现**还要 `password`** | 省掉密码 = 解绑退化成单因子 |
| 3 | `adminMfaEnable` | 契约 204，实现 **200 + `{recovery_codes}`** | 恢复码仅此一次可见，204 无法送达 |
| 4 | `adminMfaSetup` | 响应形状两套并存 | `qr_code_url`/`otpauth_uri` 同值；`recovery_codes` 恒空数组 |
| 5 | `adminExchangeLoginAs` | 响应多 `token`/`user` | 已上线控制台读 `data.token` 与 `user` |

### 3.3 未做 / 已知限制

- **代登录签发端未接线**：`adminCreateLoginAs`（`POST /api/v1/admin/identity/users/{id}/login_as`）
  属于 identity 域，`LoginAsService.Issue` 已实现并通过测试，但该端点的
  handler 归属 identity 域的 `adminCreateLoginAs` 批次，本批次**未挂载**。
  因此 `adminExchangeLoginAs` **无法单独端到端验收**（只能用手工构造的
  兑换码在测试里验证）。
- **代登录令牌 TTL**：旧库 30 分钟专用令牌；`platform/authz` 只按统一的
  `AccessTTL`（默认 15 分钟）签发，**无法 per-issue 延长**。这是产品裁决项：
  若必须 30 分钟，需要给 authz 增加 per-issue TTL 能力。
- **代登录 scope**：沿用旧库的 `client:read` + `client:service-actions`。
  这两个码不在当前 `platform/authz` 的已知 scope 白名单里（若将来收紧校验，
  需要同步登记）。
- **限流是进程内的**：多实例部署时实际限额放大 N 倍（与
  `OpenAPIRateLimiter` 同一已知限制，见 `docs/QUEUE.md`）。
- **MFA 未装配时的行为**：管理员已启用双因素但服务未装配 → 第一步**拒绝登录**
  （`PLT_INTERNAL`，不降级为单因子）。这是刻意的，但意味着「Redis 组件缺失
  时，所有启用了双因数的管理员都进不来」——部署时必须确认 Redis 可用。
- **审计 fail-open**：审计写失败只记 ERROR 日志，不阻断业务（与
  `AuthExtraHandler.audit` 口径一致）。契约只写了「写审计」，未规定
  fail-closed；若要求 fail-closed，改 `MFAService.audit` / `LoginAsService.audit`
  的返回即可。
- **未改动 `old_backend/`**。

## 4. Redis 键（已同步 `docs/architecture/redis-keys.md`）

| 键 | TTL | 说明 |
| --- | --- | --- |
| `caiwu:auth:admin_mfa_setup:{adminID}` | 600s | 绑定草稿（仅待确认密钥） |
| `caiwu:auth:admin_mfa_challenge:{sha256(token)}` | 300s | 登录挑战，`GETDEL` 一次性 |
| `caiwu:auth:admin_login_as:{sha256(code)}` | 120s | 代登录兑换码，`GETDEL` 一次性 |
