---
status: current
updated: 2026-11-29
owner: backend-platform
---

# API 契约索引

**契约真源**：[`backend/api/openapi.yaml`](../../backend/api/openapi.yaml)（OpenAPI 3.1，354 个 path / 427 个 operation，全部 `x-implemented: true`）

**已挂路由**：[`backend/cmd/api/routes.go`](../../backend/cmd/api/routes.go) 的 `apiRoutes` 表，**423 条**。

> ⚠️ OpenAPI 里有但 `apiRoutes` 没有的端点 = **未实现**。不要凭 spec 判断功能可用。

> ⚠️ **本文档的逐条清单滞后于代码**：下方按域列出的表格是早期快照
> （约 83 行），而 `apiRoutes` 已达 423 条。**以 `apiRoutes` 与
> `go run ./cmd/spectest` 的输出为准**；下文清单只用于了解分组结构，
> 不要据此判断某端点是否已实现。
>
> 2026-11-27 实测（数据来自 `go run ./cmd/spectest`）：`wired=423`（全部由
> 真实 handler 服务）、`gated_503=0`、`not_registered_503=0`。

## 路径结构

```
/api/v1/{scope}/{domain}/{resource}
```

`scope` ∈ `client` / `admin` / `site` / `open`

## 早期快照（部分，按域；**非完整清单**）

### catalog（7）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/site/products` | public |
| GET | `/api/v1/site/products/{id}` | public |
| GET | `/api/v1/site/product_groups` | public |
| GET | `/api/v1/client/services` | client |
| GET | `/api/v1/client/services/overview` | client |
| GET | `/api/v1/client/services/{id}` | client |
| GET | `/api/v1/client/services/{id}/power_state` | client |
| GET | `/api/v1/admin/catalog/products` | admin |

### finance（4）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/client/finance/balance` | client |
| GET | `/api/v1/client/finance/ledger` | client |
| GET | `/api/v1/client/finance/services/{serviceId}/ledger` | client |
| GET | `/api/v1/admin/finance/ledger` | admin |

### billing（9）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/client/billing/orders` | client |
| GET | `/api/v1/client/billing/orders/{id}` | client |
| GET | `/api/v1/client/billing/invoices` | client |
| GET | `/api/v1/client/billing/invoices/{id}` | client |
| POST | `/api/v1/client/billing/invoices/{id}/pay/balance` | client |
| GET | `/api/v1/admin/billing/invoices/requiring_refund` | admin |
| POST | `/api/v1/admin/billing/invoices/{id}/refund_claim` | admin |
| POST | `/api/v1/admin/billing/invoices/{id}/refund` | admin |
| POST | `/api/v1/admin/billing/invoices/{id}/offset` | admin |

**注意**：退款在权益回收未接入前返回 `409 BIL_REFUND_REQUIRES_ENTITLEMENT`。

### 支付网关（2026-11-29 接入）

| 能力 | 路径 | 状态 |
| --- | --- | --- |
| 纯网关支付（整单） | `POST /api/v1/client/billing/invoices/{id}/payments`（`channel=alipay/wechat/yipay`，无 `mix`） | ✅ 201 + `pay_url` |
| 混合支付 | 同上（带 `mix`） | ✅ 201 + `pay_url` |
| 充值发起 | `POST /api/v1/client/recharges` | ✅ 201 + `qr_code`/`poll_token` |
| 充值状态 | `GET /api/v1/client/recharges/{payment_no}?poll_token=` | ✅ 支持主动查询回补 |
| 支付回调 | `POST /api/v1/client/webhooks/payments/{gateway}` | ✅ 验签 → 入账 → 分流（购买开通 / 充值加余额） |
| 主动查询回补 | `GET /api/v1/client/billing/invoices/{id}/payments/{payment_id}` | ✅ 网关已付则直接入账 |

**生产网关是易支付（`yipay`）**，不是支付宝/微信直连：
旧库 `plugins/gateways/` 只有 `ali_pay` / `yi_pay` / `demo_pay`，微信支付的唯一
在线入口是易支付的 `payment_type=wxpay`。凭据存插件表（`config_json` 非敏感项 +
`platform_secrets` 加密项），**不读** `PAYMENT_*` 环境变量。

未接入时（插件未装/未启用/凭据不全）：纯网关与混付返回 409，
充值返回 501，回调 fail-closed 5xx——不会静默降级。

### identity（20 + auth 域 5 条待接线）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| POST | `/api/v1/client/auth/login` | public |
| POST | `/api/v1/admin/auth/login` | public |
| POST | `/api/v1/client/auth/logout` | client |
| GET | `/api/v1/admin/auth/me` | admin（自助，不校验权限码） |
| POST | `/api/v1/admin/auth/logout` | admin（自助，不校验权限码） |
| GET | `/api/v1/client/auth/me` | client |
| PATCH | `/api/v1/client/auth/me` | client |
| POST | `/api/v1/client/auth/me/password` | client |
| GET | `/api/v1/client/api_keys` | client |
| POST | `/api/v1/client/api_keys` | client |
| PATCH | `/api/v1/client/api_keys/{id}` | client |
| DELETE | `/api/v1/client/api_keys/{id}` | client |
| POST | `/api/v1/client/api_keys/{id}/disable` | client |
| POST | `/api/v1/client/api_keys/{id}/enable` | client |
| GET | `/api/v1/client/api_keys/{id}/call_logs` | client |
| PUT | `/api/v1/client/auth/me/password` | client |
| GET | `/api/v1/admin/identity/users` | admin |
| GET | `/api/v1/admin/identity/users/{id}` | admin |
| POST | `/api/v1/admin/identity/users/{id}/disable` | admin |
| POST | `/api/v1/admin/identity/users/{id}/enable` | admin |
| GET | `/api/v1/admin/identity/users/{id}/services` | admin |
| GET | `/api/v1/admin/identity/verifications` | admin |
| POST | `/api/v1/admin/identity/verifications/{id}/approve` | admin |
| POST | `/api/v1/admin/identity/verifications/{id}/reject` | admin |

#### auth 域：双因素与代登录兑换（**已实现，待装配层接线**）

以下 5 条在 `internal/identity/mfa_http.go`（`MFAHandler`）与
`internal/identity/login_as.go` 中已实现并通过测试，但 `api/openapi.yaml` 的
`x-implemented` 与 `cmd/api/routes.go` 由协调者在批次收口时统一改（本批次
硬规则禁止触碰这两个共享文件）。**接线前调用会得到 404。**

| 方法 | 路径 | 鉴权 | 契约 operationId |
| --- | --- | --- | --- |
| POST | `/api/v1/admin/auth/login/mfa` | public（挑战凭证即凭据） | `adminLoginMfa` |
| POST | `/api/v1/admin/auth/mfa/setup` | admin | `adminMfaSetup` |
| POST | `/api/v1/admin/auth/mfa/enable` | admin | `adminMfaEnable` |
| POST | `/api/v1/admin/auth/mfa/disable` | admin | `adminMfaDisable` |
| POST | `/api/v1/admin/auth/login_as/exchange` | public（一次性兑换码即凭据） | `adminExchangeLoginAs` |

**契约偏差（收口时必须同步 openapi）**：

1. `adminLoginMfa` 的请求字段契约写 `mfa_token`，已上线前端发 `challenge_token`；
   实现**两者都接受**（同时出现以 `challenge_token` 为准）。`adminLogin` 的
   响应补 `challenge_token`（只增字段）。
2. `adminMfaDisable` 契约只要求 `code`，实现**额外要求 `password`**（缺则 422）。
   省掉密码校验等于让解绑退化成单因子。
3. `adminMfaEnable` 契约声明 204，实现返回 **200 + `{recovery_codes}`**：
   恢复码「仅此一次可见」必须有出口，204 会让它永远无法送达管理员。
4. `adminMfaSetup` 响应同时给出契约形状（`qr_code_url` / `recovery_codes`）与
   已上线前端读的形状（`otpauth_uri` / `issuer` / `expires_in`）；`qr_code_url`
   与 `otpauth_uri` 同值（后端不渲染二维码图片）。
5. `adminExchangeLoginAs` 响应除 `TokenPair` 字段外另给兼容字段 `token`（同值）
   与 `user`（id/account/nickname）——已上线控制台从 `data.token` 取令牌。

**限流**：`adminLoginMfa` / `adminMfaSetup` / `adminExchangeLoginAs` 各自按
**客户端 IP** 每分钟 10 次（令牌桶，Burst=10、每 6 秒补 1 个），超限返回
429 `PLT_RATE_LIMITED` + `Retry-After`。**限流器当前是进程内的**：多实例部署时
实际限额放大 N 倍（与 `OpenAPIRateLimiter` 同一已知限制）。

#### verification 域：管理端实名记录旧路径（**已实现，待装配层接线**）

旧路径 `admin*Verifications`（与新契约 `admin*IdentityVerifications` 并存，
是旧 Laravel 管理端 `routes/v2-admin.php` 的等价端点）。实现在
`internal/identity/verification_admin.go`（用例层）与
`internal/identity/verification_admin_http.go`（`VerificationAdminHandler`），
写路径在 `cmd/adapter/identity_verification_admin.go`。**接线前调用会得到 404。**

| 方法 | 路径 | 鉴权 | 契约 operationId |
| --- | --- | --- | --- |
| GET | `/api/v1/admin/verifications` | admin | `adminListVerifications` |
| GET | `/api/v1/admin/verifications/{user_id}` | admin | `adminGetVerification` |
| POST | `/api/v1/admin/verifications/{user_id}/unbindings` | admin | `adminUnbindVerification` |

**装配方式**（协调者收口时）：

```go
verificationAdminRepo, err := adapter.NewIdentityVerificationAdminRepo(db)
verificationAdminSvc, err := identity.NewVerificationAdminService(identityUserRepo, verificationSessions, verificationAdminRepo)
h.verificationAdmin, err = identity.NewVerificationAdminHandler(identity.VerificationAdminHandlerDeps{
    Service: verificationAdminSvc, Directory: adminOps,
    Auditor: <AdminActionAuditor>, ClaimsFrom: claimsFromContext,
})
// 管理端分组内：handlers.verificationAdmin.MountAdmin(r)
```

**路径参数是 `{user_id}`**（不是 `{id}`）：`cmd/spectest` 按字符串精确比对，
spec 里该路径的参数名就是 `user_id`。

**PII 口径**：
- 列表与详情的姓名都过 `MaskRealName`（首尾各留 1 字，`王某某` → `王*某`）。
  旧库 `AdminPrivacy::name` 是「保留首字 + 其余全 `*`」（`王**`），本实现**有意
  复用域内唯一掩码函数**，避免两套脱敏实现漂移成两种泄露强度。
- `id_card` 恒为 `null`：`identity_users.id_card_encrypted` 是密文，平台没有
  解密设施；`id_card_masked` 取最近一条认证会话算好的「前 4 后 4」。
- 解绑审计的说明只含脱敏姓名与原因，落库前再经 `audit.Redact`。

**行为差异**：
- 解绑成功后状态回落到 **0（未认证）** 而不是旧库的 **5（已解绑）**：
  `identity_users.verification_status` 的 CHECK 闭集是 0..3（000014 迁移），
  没有 5。解绑原因写进 `verification_message`，并清空 `verification_certify_id`
  与 `verified_at`（否则迟到的渠道回调会把用户写回「已认证」）。
- 「未认证不可解绑」与「CAS 并发冲突」都返回 **409 `IDN_CONFLICT`**
  （旧库是 422 业务异常）；「会员不存在」是 404。
- `privacy.view_raw` 权限**未被读取**：它解锁的是明文证件号，而明文在本批
  不存在。接入解密设施后再加受该权限保护的分支，不得把密文当「原始值」返回。

### content（7）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/site/articles` | public |
| GET | `/api/v1/site/articles/{slug}` | public |
| GET | `/api/v1/site/article_categories` | public |
| GET | `/api/v1/admin/content/articles` | admin |
| POST | `/api/v1/admin/content/articles` | admin |
| PATCH | `/api/v1/admin/content/articles/{id}` | admin |
| POST | `/api/v1/admin/content/articles/{id}/publish` | admin |

### ticket（8）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/client/tickets` | client |
| POST | `/api/v1/client/tickets` | client |
| GET | `/api/v1/client/tickets/{id}` | client |
| POST | `/api/v1/client/tickets/{id}/replies` | client |
| POST | `/api/v1/client/tickets/{id}/close` | client |
| GET | `/api/v1/admin/tickets` | admin |
| POST | `/api/v1/admin/tickets/{id}/assign` | admin |
| POST | `/api/v1/admin/tickets/{id}/transition` | admin |

### notification（4）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/admin/notification/templates` | admin |
| GET | `/api/v1/admin/notification/deliveries` | admin |
| POST | `/api/v1/admin/notification/deliveries/{id}/retry` | admin |
| GET | `/api/v1/client/notifications/notice_reads` | client |

### serviceconsole（3）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/client/console/menu` | client |
| GET | `/api/v1/admin/serviceconsole/menu_profiles` | admin |
| PUT | `/api/v1/admin/serviceconsole/menu_profiles/{customerType}` | admin |

### upstream（6）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/admin/upstream/suppliers` | admin |
| POST | `/api/v1/admin/upstream/suppliers` | admin |
| GET | `/api/v1/admin/upstream/suppliers/{id}` | admin |
| POST | `/api/v1/admin/upstream/suppliers/{id}/status` | admin |
| GET | `/api/v1/admin/upstream/suppliers/{id}/bindings` | admin |
| POST | `/api/v1/admin/upstream/bindings` | admin |

### referral（4）

| 方法 | 路径 | 鉴权 |
| --- | --- | --- |
| GET | `/api/v1/client/referral/rewards` | client |
| GET | `/api/v1/client/referral/ledger_entries` | client |
| GET | `/api/v1/client/referral/withdrawals` | client |
| GET | `/api/v1/admin/referral/overview` | admin |

未实现（缺 `referral_accounts` 表，见 [database-schema.md](database-schema.md)）：

| 端点 | 原因 |
| --- | --- |
| `GET /api/v1/client/referral/overview` | 四个必填余额字段无真源 |
| `POST /api/v1/client/referral/withdrawals` | 资金写路径，需行锁记账 |
| `POST /api/v1/admin/referral_withdrawals/{id}/approve` | 改推荐账户四列，缺表即无行锁/version |
| `POST /api/v1/admin/referral_withdrawals/{id}/reject` | 同上 |
| `POST /api/v1/admin/referral_withdrawals/{id}/payment_failures` | 同上（withdrawn → available） |

已实现但**待协调者接线**（`x-implemented` 仍为 false，路由在
`finance.Handler.MountAdminReferralWithdrawals`，需同批改 `cmd/api/routes.go`
的 apiRoutes / mountAPIRoutes / probeCovered 三处；打款确认那条**只在
`HandlerDeps.ReferralWithdrawalActions` 已装配时注册**，因此两条表行必须同批加，
否则 `verifyRouteTable` 启动期 panic）：

| 端点 | 实现位置 |
| --- | --- |
| `GET /api/v1/admin/referral_withdrawals` | `internal/finance/referral_withdrawal.go` + `db/queries/finance/referral_withdrawals.sql` |
| `POST /api/v1/admin/referral_withdrawals/{id}/payment_confirmations` | `internal/finance/referral_withdrawal_action.go` + `db/queries/finance/referral_withdrawal_actions.sql`（不动任何余额，故可在缺 `referral_accounts` 时独立落地） |

## 已知缺口（OpenAPI 有、路由没有）

### 已实现但待接线：`plugin`（7 条）

`internal/plugin` 的 7 条管理端路由全部实现（5 条同步 + 2 条异步受理），
但「已挂路由」计数（109）不包含它们：`cmd/api/routes.go` 尚未接线，
`x-implemented` 仍为 `false`。

| 端点 | 实现位置 |
| --- | --- |
| `GET /api/v1/admin/integration_plugins` | `internal/plugin/http.go` `handleList` |
| `GET /api/v1/admin/integration_plugins/{id}/config` | 同上 `handleGetConfig` |
| `PUT /api/v1/admin/integration_plugins/{id}/config` | 同上 `handleUpdateConfig`（仅非敏感字段） |
| `PUT /api/v1/admin/integration_plugins/{id}/status` | 同上 `handleUpdateStatus` |
| `GET /api/v1/admin/integration_plugins/{id}/runtime_logs` | 同上 `handleListRuntimeLogs` |
| `POST /api/v1/admin/integration_plugins/{id}/upgrade` | `internal/plugin/tasks.go` `RequestUpgrade`（202 + BackgroundTask） |
| `POST /api/v1/admin/integration_plugins/{id}/scans` | 同上 `RequestScan`（202 + BackgroundTask） |

**升级与扫描的执行体是显式桩**：任务受理后 worker 认领即失败，原因固定为
「清单真源未定义」（`ErrManifestSourceUndefined`）。缺的是可比对的第二份指纹真源
（编译期注册表或文件系统清单目录），不是任务表。**不要**把这理解成「已具备扫描能力」：
在裁决落地前，任何「扫描通过」的结论都是编造的。详见
[backend/docs/tasks/integration-plugins.md](../../backend/docs/tasks/integration-plugins.md) §2.3。

接线后需同步：`apiRoutes` 7 条（`authAdmin`/wired）、`probeCovered`、
`apiHandlers.plugin` 字段、7 条 `x-implemented: true`，并把本节的 109 计数改掉。

### 已实现但待接线：`database`（7 条）

`internal/platform/database` 的 7 条管理端路由全部实现，但「已挂路由」
计数不包含它们：`cmd/api/routes.go` 尚未接线，`x-implemented` 仍为 `false`。

| 端点 | 实现位置 |
| --- | --- |
| `GET /api/v1/admin/database/status` | `internal/platform/database/http.go` `handleStatus` |
| `POST /api/v1/admin/database/optimizations` | 同上 `handleCreateOptimization`（202 + BackgroundTask） |
| `GET /api/v1/admin/database/backups` | 同上 `handleListBackups` |
| `POST /api/v1/admin/database/backups` | 同上 `handleCreateBackup`（202 + DatabaseBackup） |
| `POST /api/v1/admin/database/backups/{id}/verify` | 同上 `handleVerifyBackup` |
| `POST /api/v1/admin/database/backups/{id}/restore_drill` | 同上 `handleRestoreDrill`（202 + BackgroundTask，需 Idempotency-Key） |
| `GET /api/v1/admin/database/backups/{id}/download` | 同上 `handleDownloadBackup`（对象存储未接入时 500） |

**执行体是显式桩**：备份 / OPTIMIZE / 恢复演练受理后立即认领并标记失败，
原因固定为「执行器未接入」（`database.ExecutorNotWiredCause`）。缺的是
mysqldump 执行器、OPTIMIZE 执行器、临时库恢复器与对象存储，不是任务表。
校验端点（verify）是**真实实现**：它真的读文件重算 sha256 并与记录比对；
状态端点（status）读 `information_schema` + `schema_migrations`，不依赖备份。
下载端点只在签名能力（对象存储预签名 URL）装配后可用。

数据落在 `platform_background_tasks`（kind=`db_backup`），三类任务用
`payload_json.op` 区分（`backup` / `optimize` / `restore_drill`）。
`db/gen/**` 本批禁改，因此适配器用手写 SQL 常量；真源是
`db/queries/platform/database.sql`（与常量逐字一致，`sqlc generate` 后可删常量）。

接线后需同步：`apiRoutes` 7 条（`authAdmin`/wired）、`probeCovered`、
`apiHandlers.database` 字段、7 条 `x-implemented: true`，并把本节的计数改掉。

### 已实现但待接线：`settings`（3 条）

`internal/platform/settings` 的 3 条管理端路由全部实现，但「已挂路由」
计数不包含它们：`cmd/api/routes.go` 尚未接线，`x-implemented` 仍为 `false`。

| 端点 | 实现位置 |
| --- | --- |
| `GET /api/v1/admin/settings?group=` | `internal/platform/settings/http.go` `list` |
| `PUT /api/v1/admin/settings` | 同上 `update`（按分组批量保存） |
| `PUT /api/v1/admin/settings/{group}/secrets/{key}` | 同上 `updateSecret`（204，写入后不回显） |

数据落在 `platform_settings`（迁移 `000041`），语句已由 sqlc 从
`db/queries/platform/settings.sql` 生成，本批未新增迁移或查询。

**安全边界**：敏感键（`sms_secret_key` / `alipay_private_key` 等 7 个，词表
与旧库 `Setting::SENSITIVE_KEYS` 逐字一致）的明文永不出现在任何响应里——
列表只回 `value_preview: "******"` 与 `configured`，`value` 为 `null`；
批量更新接口收到非空敏感值一律 422（必须走 secrets 端点）；
secrets 端点写入前加密成 `enc:` + Laravel 信封（与旧库逐字节兼容，
可被 `apauth.CryptDecrypter` 解开）。域层**没有解密能力**。

**与旧库的口径差异**（有意）：未知分组且库里无行 → 404（旧实现回空列表，
无法区分「分组名拼错」与「尚无配置」）；插件托管的组（`message_limit`）
写入 → 409（旧实现静默忽略）。

**响应形状与契约不一致**：契约这三个端点的响应不带信封，而全仓成功出口
`httpx.WriteJSON` 恒加 `{code,message,data}`。实现沿用信封（ADR-014 §4.1），
待协调者把 `api/openapi.yaml` 改为 `allOf: [Envelope, …]` 后重跑
`npm run gen:api-types`。详见
[backend/docs/tasks/settings-domain.md](../../backend/docs/tasks/settings-domain.md)。

接线后需同步：`apiRoutes` 3 条（`authAdmin`/wired）、`probeCovered`、
`apiHandlers.settings` 字段、3 条 `x-implemented: true`，并把本节的计数改掉。
**`APP_KEY` 未配置时** `NewSettingsSecretCipher` 会失败；此时应把 3 条标
`wired=false`（503），而不是让整个 API 拒绝启动。

### 其余缺口

| 能力 | 缺什么 |
| --- | --- |
| 下单 | `POST /client/billing/orders` |
| 混合支付 | `POST /client/billing/invoices/{id}/pay/mixed` |
| 支付回调 | `POST /callbacks/{channel}` |
| 滞留预扣重放 | `POST /admin/billing/pending_restores/*` |
| 对账差异 | `GET/POST /admin/finance/reconciliations/*` |
| 服务控制台 | `client/services/*` 22 个端点 |
| referral 概览与提现 | `GET /client/referral/overview`、`POST /client/referral/withdrawals`（缺 `referral_accounts`） |

已补齐（2026-11-23）：sms 全域 48 个端点、手工调账
`POST /admin/finance/accounts/{id}/manual_adjustments`、open API 全部端点。
短信计费口径为本地计费（上游接受数）；送达回执入口
`POST /open/sms/receipts` 为骨架，验签器未注入时返回 501。

已补齐（2026-11-25）：经营看板两条端点
`GET /admin/dashboard/stats`、`GET /admin/dashboard/monthly_revenue`
（`internal/platform/dashboardview`）。与既有的 `/admin/dashboard/summary`
**分工不同**：summary 是运维摘要（告警 / 对账差异 / 待核销 / 待退款），
看板两条是经营指标（营业额 / 用户 / 账单 / 服务 / 待办）。两者字段无交集。

看板的口径与旧 Laravel `/v2/admin/dashboard/*` 的差异（**均为有意为之**）：

| 项 | 旧（Laravel） | 新（Go） | 理由 |
| --- | --- | --- | --- |
| 金额单位 | 元（float） | **整数分**（`*_cents`） | 全仓金额硬规则；float 汇总有分位误差 |
| 净收入 | `paid_amount − 退款` | `paid_cents − refund_cents` | 新库 `paid_cents` 即实收投影（ETL 一对一映射） |
| 收入排除类型 | recharge/deduction/referral_credit/refund | 同 | 与 `finance.ProductIncome` 报表同源白名单 |
| 待审实名 | `verification_status = 4` | **`= 1`** | 真实库该列是 `0..3` 闭集，**不存在 4**（旧 PHP 常量与库结构不符，按 4 查恒为 0，会把真实待办永远藏起来） |
| 路径命名 | `monthly-revenue` | `monthly_revenue` | 仓库规则要求路径段用下划线 |

> ⚠️ 前端消费方必须**解 `{code,message,data}` 信封**：旧 `/v2` 的响应体就是
> 业务 payload，Go 是信封。漏解包不会报错，只会静默渲染成一片 0。

### 账单详情新增投影（2026-11-25）

`GET /admin/billing/invoices/{id}` 的 `AdminInvoice` 增加两个数组：

| 字段 | 来源 | 说明 |
| --- | --- | --- |
| `items` | `billing_invoice_items` | 明细行（商品/配置/优惠）。**只在详情端点有内容**，列表端点恒为 `[]` |
| `payments` | `billing_payments` | 支付记录，按 `id ASC`（资金时间线）。同样只在详情有内容 |

两者金额均为整数分（`*_cents`）。列表端点不查这两张表：逐条账单查明细会让
一页 N 条账单变成 2N 次查询。

**仍缺的投影**：账单的 `logs`（操作日志）——Go 侧没有对应聚合，前端保持空数组。
`can_cancel` / `can_refund_to_balance` 等在契约里仍未显式提供，前端按
「已支付且有可退余额」自行推导，与后端判定口径可能漂移。

## 管理端路由级权限

`/admin/*` 路由除校验 `typ=admin` 令牌外，**每条路由还按业务动作校验一个权限码**：

- 映射表：[`backend/cmd/api/admin_permissions.go`](../../backend/cmd/api/admin_permissions.go) 的 `adminRoutePermissions`（键 = `<METHOD> <path>`）。
- 中间件：`requireAdminPermission`（`cmd/api/routes.go`），挂在 admin 分组、`captureClaims` 之后；**判定数据源是令牌 scopes**（`authz.RequireScope` → `Claims.HasPermission`），零查库。角色变更即时生效依赖在改角色处吊销该管理员会话。
- 超管通配：持有 `*` 的角色对所有权限码放行（`authz.Claims.HasPermission`）；`AdminRole.Validate` 放行 `*`（否则存量超管角色无法登录）。
- 自助端点（MFA setup/enable/disable）仅需 admin 令牌、不校验权限码，登记在 `adminSelfServiceRoutes`。
- 完整性由 `TestAdminPermissionMapComplete` 保证：每条 admin 路由必须有码或登记为自助，且码都在权限目录内。
- 逐条归类清单：[`docs/reviews/admin-permission-map.md`](../reviews/admin-permission-map.md)。

## 响应格式

见 [../standards/api-contract.md](../standards/api-contract.md)。

## 变更规则

改任何 API 字段，四者必须同步：

1. `backend/api/openapi.yaml`
2. Go DTO（`backend/internal/<domain>/http.go`）
3. `npm run gen:api-types` → `shared/types/api/openapi.d.ts`
4. 前端 API 层
