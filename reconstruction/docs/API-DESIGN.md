---
status: draft-for-review
updated: 2026-11-16
owner: 编排者（P1 产出，待冷启动双审）
phase: P1
---

# API-DESIGN — RESTful 资源模型与接口约定

> **本文是破坏性重构后的新 API 设计**，不复刻旧系统风格。
> 依据：《重构任务文档》第二节技术决策表、第三节红线、P1 阶段要求；P0 的 `CAPABILITY-MATRIX.md`（246 条能力）与 `DOMAIN-MODEL.md`（16 个能力域、30 项风险）。
>
> **不复刻的旧风格（明确废弃）**：
> - `code/message/data/timestamp/request_id` 信封 → 改用 **RFC 9457 `application/problem+json`**
> - kebab-case 路径段 + 动词式子资源（`/invoices/{id}/cancellations`）→ 改用标准 HTTP 方法语义
> - `list/total/page/page_size` 平铺 → 改用 `data` + `meta` 分页块
> - 数字错误码（`42200` / `40300`）→ 改用 `DOMAIN_REASON` 字符串码

---

## 1. 全局约定

### 1.1 基础

| 项 | 约定 |
| --- | --- |
| 基础路径 | `/api/v1` |
| 按使用方分段 | `/api/v1/admin/*`、`/api/v1/client/*`、`/api/v1/site/*` |
| 传输 | HTTPS，`Content-Type: application/json`（上传为 `multipart/form-data`） |
| 字符集 | UTF-8 |
| 时间 | **RFC 3339 带时区偏移**（`2026-11-16T14:30:00+08:00`），全部 UTC 存储、按请求时区渲染 |
| 金额 | **整数最小货币单位（分）**，字段名统一 `_cents` 后缀，如 `amount_cents: 12345`。**禁止 float**（红线） |
| ID | 整数自增主键对外暴露为字符串（避免 JS 精度问题）：`"id": "3150"` |
| 空值 | 字段缺省用 `null`，不用空字符串 |
| 字段命名 | `snake_case`（与数据库列一致，减少映射层） |

### 1.2 分页

**请求**（query）：

| 参数 | 类型 | 默认 | 约束 |
| --- | --- | --- | --- |
| `page` | int | 1 | ≥1 |
| `page_size` | int | 按域（client 15 / admin 20） | 1–100（对齐旧系统 `Pagination::MAX_PAGE_SIZE`） |
| `sort` | string | 按域 | `-created_at`（`-` 前缀降序），多字段逗号分隔 |

**响应**（列表）：

```json
{
  "data": [ /* ... */ ],
  "meta": {
    "page": 1,
    "page_size": 20,
    "total": 544,
    "total_pages": 28
  },
  "links": {
    "self": "/api/v1/admin/orders?page=1&page_size=20",
    "next": "/api/v1/admin/orders?page=2&page_size=20",
    "prev": null
  }
}
```

> **为何改**：旧系统把 `list/total/page/page_size` 平铺在 `data` 里，导致「数据」与「元数据」混在一起，前端必须特判。新结构 `data` 永远是数组，元数据独立。

### 1.3 错误（RFC 9457 problem+json）

**所有非 2xx 响应**统一：

```json
{
  "type": "https://api.caiwu.example/problems/fin-insufficient-balance",
  "title": "余额不足",
  "status": 409,
  "detail": "账户可用余额 1000 分，本次需要 1500 分",
  "instance": "/api/v1/client/invoices/3150/payments",
  "code": "FIN_INSUFFICIENT_BALANCE",
  "request_id": "01JC8X2K3M4N5P6Q7R8S9T0V",
  "errors": [
    { "field": "amount_cents", "message": "必须大于 0" }
  ]
}
```

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `type` | 是 | 指向错误文档的 URI（可用于前端映射） |
| `title` | 是 | 简短人类可读标题（简体中文） |
| `status` | 是 | HTTP 状态码（与响应行一致） |
| `detail` | 否 | 本次错误的具体说明 |
| `instance` | 否 | 出错的请求路径 |
| `code` | 是 | **业务错误码 `DOMAIN_REASON`**（见 §1.4） |
| `request_id` | 是 | 请求级追踪 ID（由 `cmd/api` 的 request-id 中间件注入） |

> **`request_id` 目前只到 HTTP 层，不会落进资金台账（2026-11-19 核实，审计 `OPS-AUDIT-TRACE`）**：
> `finance_ledger_entries.trace_id` 列存在，`finance.LedgerEntry.TraceID` 字段也存在，
> 但**全仓没有任何写路径给它赋值**（`grep -rn "TraceID:" --include=*.go internal cmd`
> 命中的全是读取/映射，没有一处来自 `ctx`）；`internal/platform/audit` 也**没有被任何代码 import**。
> 后果：一笔资金变动发生后，无法用 `request_id` 从 HTTP 日志回溯到具体台账行，
> 只能靠 `remark` 文本。**这是当前「资金变动能否事后追溯」的答案：不能。**
> 本段如实记录，`request_id` 的字段定义不变——修的是实现，不是契约。
| `errors` | 否 | 字段级校验错误（仅 422） |

**状态码使用**：

| 场景 | 状态码 |
| --- | --- |
| 成功读取 | 200 |
| 创建成功 | 201（附 `Location` 头） |
| 异步受理 / 状态变更无返回体 | 202 / 204 |
| 参数校验失败 | 422 |
| 未认证 | 401 |
| 已认证但无权限 / 越权 | 403 |
| 资源不存在 | 404 |
| 状态冲突（余额不足、重复提交、状态机不允许） | 409 |
| 限流 | 429（附 `Retry-After`） |
| 服务端错误 | 500 |

### 1.4 业务错误码（`DOMAIN_REASON`）

格式：`<DOMAIN>_<REASON>`，全大写，下划线分隔。每个码**唯一映射一个 HTTP 状态码**，集中在 `platform/errs` 维护，禁止散落字符串。

| 域前缀 | 覆盖 |
| --- | --- |
| `FIN_` | finance |
| `BIL_` | billing |
| `CAT_` | catalog |
| `PRV_` | provisioning |
| `UPS_` | upstream |
| `IDN_` | identity |
| `NTF_` | notification |
| `TKT_` | ticket |
| `CNT_` | content |
| `SVC_` | serviceconsole |
| `PLG_` | plugin |
| `SMS_` | sms |
| `MKT_` | marketing |
| `REF_` | referral |
| `OPS_` | admin-ops |
| `AUT_` | automation |
| `PLT_` | platform（通用：限流、内部错误、版本不兼容） |

**首批必定义码**（从 P0 识别的关键失败路径提取）：

| Code | HTTP | 含义 | 来源 |
| --- | --- | --- | --- |
| `FIN_INSUFFICIENT_BALANCE` | 409 | 余额不足 | `FinanceAccountService.php:199-201` |
| `FIN_LOT_INSUFFICIENT` | 409 | 资金批次不足，无法说明支出资金来源 | `FundingLotAllocator.php:88-94` |
| `FIN_CONCURRENT_MODIFIED` | 409 | 账户余额已被并发修改 | `FinanceAccountService.php:288-290` |
| `FIN_IDEMPOTENCY_CONFLICT` | 409 | 同幂等键不同请求内容 | `FinanceIdempotencyService.php:16-26` |
| `FIN_ACK_PENDING` | 409 | 资金已提交但终态未确认，需人工核对 | 同上（`ack_pending`） |
| `BIL_INVOICE_STATUS_INVALID` | 409 | 账单状态不允许该操作 | `InvoiceStatus` 状态机 |
| `BIL_PAYMENT_GATEWAY_DISABLED` | 409 | 支付渠道未启用 | `MixPaymentService.php:62-64` |
| `BIL_PAYMENT_AMOUNT_OUT_OF_RANGE` | 422 | 余额支付额需大于 0 且小于待付额 | `MixPaymentService.php:93-95` |
| `BIL_ORDER_STATUS_INVALID` | 409 | 订单状态不允许该操作 | `OrderStatus` |
| `IDN_UNAUTHENTICATED` | 401 | 未认证 | `CheckPermission.php:20-22` |
| `IDN_FORBIDDEN` | 403 | 无操作权限 | 同上 |
| `IDN_ACCOUNT_DISABLED` | 403 | 账号已禁用 | `EnsureClientAuthenticated.php:26-28` |
| `IDN_SIGNATURE_INVALID` | 401 | 开放 API 签名验证失败（**统一码，不区分具体原因**） | `AuthenticateOpenApi.php:39-40` |
| `SMS_CHANNEL_UNAVAILABLE` | 422 | 无可用短信通道 | `SmsChannelService.php:54`/`:67` |
| `SMS_SIGNATURE_NOT_APPROVED` | 409 | 签名未通过审核 | `SmsSignature` 状态机 |
| `SMS_QUOTA_INSUFFICIENT` | 409 | 短信额度不足 | `SmsSendService` 第 ⑥ 步 |
| `PLT_RATE_LIMITED` | 429 | 触发限流 | — |
| `PLT_IDEMPOTENCY_KEY_INVALID` | 422 | 幂等键格式非法 | — |

> **安全约束**：`IDN_SIGNATURE_INVALID` 对外**必须是单一码**。旧系统已如此设计（不区分「密钥不存在/禁用/过期/IP 不符/时间戳偏移」），攻击者无法凭响应差异枚举有效 API ID。新系统**不得**细化该码。

### 1.5 幂等

写接口支持 `Idempotency-Key` 请求头：

| 规则 | 说明 |
| --- | --- |
| 键格式 | 客户端生成，`^[A-Za-z0-9_-]{16,128}$` |
| 无键时 | 按业务唯一键生成（如 `invoice:{id}:pay:{gateway}`），**但仍要求客户端提供**用于资金类写操作 |
| 同键同 payload | 返回**首次结果** + `Idempotent-Replay: true` 响应头 |
| 同键不同 payload | `409 FIN_IDEMPOTENCY_CONFLICT` |
| 保留期 | ≥24h |
| 资金类写操作 | **必须**要求 `Idempotency-Key`，缺失返回 `422 PLT_IDEMPOTENCY_KEY_INVALID` |

### 1.6 并发控制

| 场景 | 机制 |
| --- | --- |
| 资金类写操作 | 行锁（`SELECT ... FOR UPDATE`）+ 乐观锁（`version` 字段），**禁止无锁更新余额** |
| 普通资源更新 | `If-Match` 头 + `ETag`；版本冲突返回 `409` |
| 账单支付 | 账单级分布式锁（防同一账单交叉并发支付），键 `lock:pay:invoice:{id}` |

### 1.7 认证

| 使用方 | 方案 |
| --- | --- |
| `admin` | JWT（access 15min + refresh 7d）+ 权限码校验（`IDN_FORBIDDEN`） |
| `client` | JWT（同上）+ 资源归属校验（越权返回 `403`，**不得返回 404 以掩盖**） |
| `site` | 匿名，IP 级限流 |
| 开放 API（`client` 下 `/open/*` 或独立段） | HMAC-SHA256，见 §1.8 |

**JWT 载荷**：

```json
{
  "sub": "508",
  "typ": "client",
  "jti": "01JC8X2K...",
  "iss": "caiwu",
  "iat": 1763267400,
  "exp": 1763268300,
  "scopes": ["invoice:read", "invoice:pay"]
}
```

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `sub` | 是 | 主体 ID（会员 ID / 管理员 ID） |
| `typ` | 是 | 令牌端：`admin` / `client`，**两端令牌不得互用** |
| `jti` | 是 | 令牌唯一 ID，吊销列表以它为键；字符集 `[A-Za-z0-9_-]`，≤128 |
| `iss` | 是 | 签发方。**服务端强制校验**，与 `JWT_ISSUER` 不一致即 `IDN_UNAUTHENTICATED` |
| `iat` / `exp` | 是 | Unix 秒。`exp` 必须晚于 `iat`；`iat` 允许最多 60s 超前（时钟偏差），**`exp` 不放宽** |
| `scopes` | 否 | 权限码列表，≤128 项（P0 实测管理端权限码 80 个） |

**实现约束**（`internal/platform/authz`）：

| 约束 | 值 | 理由 |
| --- | --- | --- |
| 算法 | 仅 HS256 | 算法由服务端固定，**不按 token 自述的 `alg` 选路**（防算法混淆） |
| token 总长 | ≤8192 字节 | 未认证路径的内存放大防护，**在解码之前**拒绝 |
| 载荷解码后 | ≤4096 字节 | 在 JSON 解析之前拒绝 |
| `scopes` 条数 | ≤128 | 与总长上限自洽 |

**吊销**：`jti` 写入 Redis 吊销列表（TTL = token 剩余有效期）。**用户被禁用时立即把该用户全部 `jti` 加入吊销列表**（P0 `C-IDN-025`，旧系统缺失）。

禁用用户这种「服务端不掌握该用户已有 jti 集合」的场景，实现采用**主体水位**：
`authz:revoked:sub:<typ>:<sub>` 存「该时刻之前签发的令牌一律失效」，判定为 `iat < waterline`。
完整设计与已知限制见 `ASSUMPTIONS.md` A-11。

### 1.8 开放 API 签名（沿用旧系统的正确设计，但路径重排）

```
Authorization: CAIWU-HMAC-SHA256 api_id=<id>, timestamp=<unix>, nonce=<随机串>, signature=<hex>
```

**规范串**（`\n` 连接）：

```
METHOD
/path（不含 query 与域名）
规范化 query（按 key 字典序，k=v 以 & 连接，RFC3986 编码；无 query 时保留空行）
HOST（小写，不含端口）
timestamp
nonce
sha256_hex(raw body)
```

**判定顺序（顺序即安全，不得调整）**：
`存在 → 用户可用 → 禁用/过期 → IP → 时间戳 → 签名 → nonce → 限流 → scope`

- **签名必须先于 nonce 消费**，否则攻击者可用错签名抢占 nonce 把真实请求判成重放（零成本 DoS）
- 前五类失败对外统一 `401 IDN_SIGNATURE_INVALID`，真实原因只进日志

### 1.9 版本与弃用

| 规则 | 说明 |
| --- | --- |
| 路径版本 | `/api/v1`。破坏性变更升 `/api/v2`，**两版本并行 ≥6 个月** |
| 弃用标记 | `Deprecation`（RFC 8594）+ `Sunset` 响应头 |
| 兼容性 | 只增字段不删；新增必填参数视为破坏性 |

---

## 2. 资源模型（按使用方分段）

### 2.1 命名与结构规则

1. **资源用名词复数**：`/invoices`、`/services`，不用动词（旧系统 `/invoices/{id}/cancellations` 这类「动词式子资源」废弃）
2. **状态变更用 `POST` 到子资源动作**（当无法用 `PATCH` 表达语义时）：`POST /invoices/{id}/cancel`（单数动词，表示一次性动作）
3. **嵌套不超过一层**：`/services/{id}/nat-rules`，不用 `/users/{uid}/services/{sid}/nat-rules/{rid}`
4. **归属用路径表达**：admin 段用 `/admin/users/{id}/...`，client 段自动限定为当前用户，**不暴露 user_id**

### 2.2 `/api/v1/client/*` — 用户中心（+ App）

> 对应 P0 能力域：`identity`、`billing`、`finance`、`serviceconsole`、`ticket`、`content`、`sms`、`marketing`、`referral`
> **App 适配要求**：以下标 `[App]` 的端点必须存在（P0 §17.5 的 57 条路径映射）

#### 认证

| 方法 | 路径 | 说明 | 能力 |
| --- | --- | --- | --- |
| POST | `/client/auth/login` | 密码登录 `[App]` | C-IDN-001 |
| POST | `/client/auth/login/code` | 验证码登录 `[App]` | C-IDN-002 |
| POST | `/client/auth/register` | 注册 `[App]` | C-IDN-001 |
| POST | `/client/auth/logout` | 登出 `[App]` | C-IDN-001 |
| POST | `/client/auth/token/refresh` | 刷新 access token | C-IDN-001 |
| POST | `/client/auth/password/reset` | 重置密码（凭验证码）`[App]` | C-IDN-003 |
| GET | `/client/auth/me` | 当前用户信息 `[App]` | C-IDN-004 |
| PATCH | `/client/auth/me` | 更新资料 `[App]` | C-IDN-004 |
| PUT | `/client/auth/me/password` | 改密码（**吊销全部会话**）`[App]` | C-IDN-004b |
| PATCH | `/client/auth/me/phone` | 换绑手机 | C-IDN-004 |
| PATCH | `/client/auth/me/email` | 换绑邮箱 | C-IDN-004 |
| GET/PATCH | `/client/auth/me/notification-preferences` | 通知偏好 `[App]` | C-IDN-005 |
| GET/PATCH | `/client/auth/me/alipay-account` | 支付宝收款账号 | C-IDN-005 |
| POST | `/client/auth/codes/sms` | 发短信验证码 `[App]` | C-IDN-002 |
| POST | `/client/auth/codes/email` | 发邮件验证码 `[App]` | C-IDN-002 |
| GET | `/client/auth/captcha/config` | 人机验证配置 | C-EXT-004 |

#### 账单 / 支付 / 充值

| 方法 | 路径 | 说明 | 能力 |
| --- | --- | --- | --- |
| GET | `/client/invoices` | 账单列表 `[App]` | C-BIL-025 |
| POST | `/client/invoices` | 创建账单（下单）`[App]` | C-BIL-004 |
| GET | `/client/invoices/{id}` | 账单详情 `[App]` | C-BIL-025 |
| POST | `/client/invoices/{id}/cancel` | 取消账单 `[App]` | C-BIL-016 |
| POST | `/client/invoices/{id}/payments` | 发起支付（body 含 `channel`/`amount_cents`/`mix`）`[App]` | C-BIL-005/006/007 |
| GET | `/client/invoices/{id}/payments/{payment_id}` | 查询支付状态 `[App]` | C-BIL-015 |
| GET | `/client/orders` | 订单列表 `[App]` | C-BIL-025 |
| GET | `/client/orders/{id}` | 订单详情 `[App]` | C-BIL-025 |
| POST | `/client/orders/{id}/cancel` | 取消订单 `[App]` | C-BIL-017 |
| GET | `/client/payments` | 支付记录 `[App]` | C-BIL-025 |
| GET | `/client/payments/{id}` | 支付详情 `[App]` | C-BIL-025 |
| GET | `/client/recharges/channels` | 可用充值渠道 `[App]` | C-BIL-023 |
| POST | `/client/recharges` | 发起充值 `[App]` | C-BIL-023 |
| GET | `/client/recharges/{payment_no}` | 充值状态 `[App]` | C-BIL-023 |
| GET | `/client/ledger-entries` | 资金流水 `[App]` | C-FIN-014 |

> **关键设计变化**：旧系统 `POST /invoices/{id}/pay/{balance,mix,alipay}` 三条路径 → 合并为 `POST /invoices/{id}/payments`，用请求体 `channel` 区分（`balance` / `alipay` / `mix`）。这样新增渠道不改路径。混合支付通过 `mix: { balance_cents, gateway }` 表达。

> **混合支付的幂等键粒度（红队 P1 HIGH 要求明确）**：
>
> 同一账单**可以有多笔支付**（余额付一部分 → 网关付剩余），因此幂等键**不能按账单 ID 生成**，必须：
>
> | 规则 | 说明 |
> | --- | --- |
> | 键的作用域 | `scope = "payment:{invoice_id}"`，键由**客户端每次意图生成** |
> | 每次新的支付意图 | **必须用新键**。同一账单两次支付（余额一次、网关一次）是两个不同意图，键必须不同 |
> | 重试同一意图 | **必须复用同一个键**。网络超时后重试，键不变，服务端返回首次结果（`Idempotent-Replay: true`） |
> | 服务端兜底 | 若客户端未带键，服务端**拒绝**（`422 PLT_IDEMPOTENCY_KEY_INVALID`），**不**按 `invoice_id` 自动生成——那会把两次合法支付判成重复 |
>
> **反例（禁止）**：`key = "invoice:{id}:pay"`。这会让「先余额付 300、再网关付 700」的第二笔被判成重复请求，直接拒绝。

#### 服务控制台

| 方法 | 路径 | 说明 | 能力 |
| --- | --- | --- | --- |
| GET | `/client/services` | 服务列表（按一级菜单 code 分组）`[App]` | C-SVC-001 |
| GET | `/client/services/overview` | 分组概览 `[App]` | C-SVC-001 |
| GET | `/client/services/{id}` | 详情（含 `allowed_actions`）`[App]` | C-SVC-002/012 |
| PATCH | `/client/services/{id}` | 改名称/备注 `[App]` | C-SVC-003 |
| GET | `/client/services/{id}/power-state` | 电源状态 `[App]` | C-SVC-004 |
| POST | `/client/services/{id}/power-actions` | 开/关/重启 `[App]` | C-SVC-004 |
| POST | `/client/services/{id}/password-resets` | 重置密码 `[App]` | C-SVC-005 |
| GET | `/client/services/{id}/reinstall-options` | 可重装系统 `[App]` | C-SVC-006 |
| POST | `/client/services/{id}/reinstallations` | 执行重装 `[App]` | C-SVC-006 |
| GET | `/client/services/{id}/vnc-ticket` | 取 VNC 一次性票据 `[App]` | C-SVC-007 |
| GET | `/client/vnc-tickets/{ticket}` | 兑换 VNC 连接参数 `[App]` | C-SVC-007 |
| GET | `/client/services/{id}/metrics` | 监控图表 `[App]` | C-SVC-008 |
| GET | `/client/services/{id}/connection` | 连接信息 `[App]` | C-SVC-009 |
| GET | `/client/services/{id}/operation-logs` | 操作日志 `[App]` | C-SVC-009 |
| GET | `/client/services/{id}/module-status` | 模块状态 `[App]` | C-SVC-014 |
| GET/POST | `/client/services/{id}/nat-rules` | NAT 转发列表/创建 `[App]` | C-SVC-010 |
| DELETE | `/client/services/{id}/nat-rules/{rule_id}` | 删除 NAT 规则 `[App]` | C-SVC-010 |
| GET/POST | `/client/services/{id}/security-groups` | 安全组 | C-SVC-011 |
| POST | `/client/services/{id}/security-groups/{gid}/apply` | 应用安全组 | C-SVC-011 |
| GET/POST | `/client/services/{id}/security-groups/{gid}/rules` | 规则 | C-SVC-011 |
| GET/POST | `/client/services/{id}/traffic-packages` | 流量包预览/下单 | C-SVC-013 |
| POST | `/client/services/{id}/traffic-packages/quotes` | 流量包报价 | C-SVC-013 |
| GET/POST | `/client/services/{id}/renewals` | 续费预览/下单 `[App]` | C-PRV-005/006 |
| PATCH | `/client/services/{id}/auto-renew` | 开关自动续费 `[App]` | C-PRV-007 |
| GET/POST | `/client/services/{id}/upgrades` | 升降配预览/报价/下单 | C-PRV-009 |

#### 工单 / 内容 / 通知

| 方法 | 路径 | 说明 | 能力 |
| --- | --- | --- | --- |
| GET/POST | `/client/tickets` | 工单列表/创建 `[App]` | C-TKT-001/004 |
| GET | `/client/tickets/{id}` | 工单详情 `[App]` | C-TKT-004 |
| GET/POST | `/client/tickets/{id}/replies` | 回复列表/新增 `[App]` | C-TKT-002 |
| POST | `/client/tickets/{id}/close` | 关闭 | C-TKT-003 |
| POST | `/client/tickets/{id}/reopen` | 重开 | C-TKT-003 |
| POST | `/client/tickets/attachments` | 上传图片 | C-TKT-001 |
| GET | `/client/notices` | 公告列表 `[App]` | C-CNT-007 |
| GET | `/client/notices/{id}` | 公告详情 `[App]` | C-CNT-007 |
| PUT | `/client/notices/{id}/read-state` | 标记已读 `[App]` | C-CNT-007 |
| POST | `/client/notices/read-all` | 全部已读 `[App]` | C-CNT-007 |
| GET | `/client/notifications` | 站内通知 `[App]` | C-NTF-006 |
| GET | `/client/notifications/feed` | 通知 Feed `[App]` | C-NTF-007 |
| GET | `/client/notifications/unread-count` | 未读数 `[App]` | C-NTF-006 |
| PUT | `/client/notifications/{id}/read-state` | 标记已读 | C-NTF-006 |
| GET | `/client/help-articles` | 帮助文章 | C-CNT-006 |
| GET | `/client/help-articles/{id}` | 帮助详情 | C-CNT-006 |
| GET | `/client/navigation` | 菜单键（按客户类型） | C-IDN-021 |

#### 短信（商品化）

| 方法 | 路径 | 说明 | 能力 |
| --- | --- | --- | --- |
| GET | `/client/sms/account` | 短信账户概览 | C-SMS-001 |
| POST | `/client/sms/test-sends` | 在线测试发送（限 10 号） | C-SMS-002 |
| GET/POST | `/client/sms/signatures` | 签名列表/提交 | C-SMS-003 |
| GET/PATCH/DELETE | `/client/sms/signatures/{id}` | 签名详情/修改/删除 | C-SMS-003/004 |
| POST | `/client/sms/signatures/{id}/submit` | 提交审核 | C-SMS-003 |
| POST | `/client/sms/signatures/{id}/sync` | 同步上游状态 | C-SMS-006 |
| POST | `/client/sms/signatures/{id}/offline` | 下线 | C-SMS-005 |
| GET/POST | `/client/sms/templates` | 模板列表/提交 | C-SMS-007 |
| GET | `/client/sms/templates/platform` | 平台预置模板 | C-SMS-008 |
| GET/PATCH/DELETE | `/client/sms/templates/{id}` | 模板详情/修改/删除 | C-SMS-007 |
| POST | `/client/sms/templates/{id}/submit` | 提交审核 | C-SMS-007 |
| POST | `/client/sms/templates/{id}/sync` | 同步上游 | C-SMS-007 |
| GET | `/client/sms/messages` | 发送批次 | C-SMS-013 |
| GET | `/client/sms/messages/{id}` | 批次详情 | C-SMS-013 |
| GET | `/client/sms/messages/{id}/recipients` | 号码级明细 | C-SMS-013 |
| GET | `/client/sms/messages/aggregates` | 聚合指标 | C-SMS-014 |
| GET | `/client/sms/packages/catalog` | 资源包货架 | C-SMS-009 |
| GET | `/client/sms/packages` | 我的资源包 | C-SMS-009 |
| POST | `/client/sms/packages/orders` | 购买资源包 | C-SMS-009 |
| GET | `/client/sms/packages/{id}/transactions` | 资源包流水 | C-SMS-012 |
| GET/PATCH | `/client/sms/settings/anti-abuse` | 防刷设置 | C-SMS-017 |
| GET | `/client/sms/settings/anti-abuse/events` | 防刷命中 | C-SMS-017 |
| GET/PATCH | `/client/sms/settings/smart-check` | 智能检查设置 | C-SMS-020 |
| GET | `/client/sms/settings/smart-check/events` | 触发事件 | C-SMS-020 |
| GET | `/client/sms/access-info` | 接入信息 | C-SMS-021 |

#### 营销 / 推荐 / 开放 API 密钥

| 方法 | 路径 | 说明 | 能力 |
| --- | --- | --- | --- |
| GET | `/client/coupons` | 我的优惠券 `[App]` | C-MKT-002 |
| GET | `/client/coupons/public` | 可领取优惠券 | C-MKT-001 |
| POST | `/client/coupons/{id}/claim` | 领取 | C-MKT-001 |
| GET | `/client/referral/overview` | 推荐概览 `[App]` | C-REF-001 |
| GET | `/client/referral/rewards` | 奖励列表 | C-REF-001 |
| GET | `/client/referral/ledger-entries` | 推荐流水 | C-REF-003 |
| GET/POST | `/client/referral/withdrawals` | 提现记录/申请 | C-REF-004 |
| GET/POST | `/client/api-keys` | 开放 API 密钥列表/创建 | C-IDN-015 |
| PATCH/DELETE | `/client/api-keys/{id}` | 修改/删除 | C-IDN-015 |
| POST | `/client/api-keys/{id}/disable` | 禁用 | C-IDN-015 |
| POST | `/client/api-keys/{id}/enable` | 启用 | C-IDN-015 |
| GET | `/client/api-keys/{id}/call-logs` | 调用记录 | C-IDN-020 |

#### 实名

| 方法 | 路径 | 说明 | 能力 |
| --- | --- | --- | --- |
| GET | `/client/verification` | 当前实名状态 | C-EXT-001 |
| GET | `/client/verification/fee-config` | 收费标准 | C-EXT-002 |
| POST | `/client/verification/sessions` | 发起认证 | C-EXT-001 |
| GET | `/client/verification/sessions/{id}` | 查询状态 | C-EXT-001 |
| POST | `/client/verification/sessions/{id}/restart` | 重启 | C-EXT-001 |
| POST | `/client/verification/sessions/{id}/close` | 关闭 | C-EXT-001 |

#### 上传（公开回调，无需认证）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/client/webhooks/payments/{gateway}` | 支付回调（验签，限流在验签前） |
| POST | `/client/webhooks/verification` | 实名回调 |
| POST | `/client/messages/{id}/receipt` | 消息投递回执（内部） |

> **注意**：支付回调路径从旧 `/payment/notify/{gateway}` 改为 `/client/webhooks/payments/{gateway}`。**回调地址由网关插件在发起支付时逐笔生成**（P0 R-27 实测：旧系统 `.env` 无 `ALIPAY_NOTIFY_URL`，由 `AlipayClient::resolveNotifyUrl` 拼接），新系统需保证该生成规则可配置且迁移时不丢。

### 2.3 `/api/v1/admin/*` — 管理端

> 对应 P0 能力域：全部 16 个域的管理侧。权限码在 `platform/authz` 集中维护（P0 旧系统 80 个权限码，需重新设计为新命名）。

#### 管理端特有约束

- **每条路由必须挂权限中间件**（旧系统有 `AuditAdminRoutePermissions` 强制；新系统用 `depguard` + 测试强制）
- 敏感操作（改余额、退款、核销 `ack_pending`、插件密钥）需**二次审计**并记录操作人
- 不暴露 `user_id` 以外的敏感字段；PII 脱敏（手机号 `138****5678`、身份证、银行卡）

#### 资源清单（概要，完整见 OpenAPI）

| 资源 | 路径 | 关键能力 |
| --- | --- | --- |
| 仪表盘 | `/admin/dashboard/*` | C-OPS-*（统计） |
| 订单 | `/admin/orders`、`/admin/orders/{id}` | C-BIL-028 |
| 账单 | `/admin/invoices`、`/admin/invoices/{id}` | C-BIL-028/030 |
| 退款 | `/admin/invoices/{id}/refunds`、`/admin/orders/{id}/refunds` | C-BIL-031 |
| 充值 | `/admin/recharges` | C-FIN-027 |
| **财务运营** | `/admin/finance/reconciliation-diffs`、`/admin/finance/stuck-payments`、`/admin/finance/ledger-entries`、`/admin/finance/ack-pending-operations` | **C-FIN-012b/015b/023b、C-BIL-009b**（新增，旧系统皆无） |
| 用户 | `/admin/users`、`/admin/users/{id}` | C-IDN-014/024 |
| 用户状态 | `PATCH /admin/users/{id}/status` | C-IDN-024（禁用即吊销会话 C-IDN-025） |
| 会员服务 | `/admin/users/{uid}/services/*`（含 transfer/tracking/operation-logs） | C-SVC-015/016/017 |
| 商品 | `/admin/products`、`/admin/product-groups`、`/admin/product-types` | C-CAT-001/002/003 |
| 发布 | `/admin/product-releases`、`/admin/product-releases/{id}/publish` | C-CAT-007~011 |
| 发布审批 | `/admin/product-approvals/{id}/approve`、`/reject` | C-CAT-008 |
| 属性 Schema | `/admin/catalog/attribute-schemas` | C-CAT-012 |
| 控制台模板 | `/admin/catalog/console-templates`、`/menu-profiles` | C-CAT-013 |
| 供应商 | `/admin/suppliers`、`/admin/suppliers/{id}/balance` | C-UPS-001/003 |
| 优惠券 | `/admin/coupons`、`/admin/coupon-campaigns` | C-MKT-003/004 |
| 会员等级 | `/admin/member-levels` | C-CAT-016 |
| 营销组 | `/admin/marketing-groups` | C-CAT-017 |
| 推荐 | `/admin/referral/overview`、`/admin/referral-withdrawals` | C-REF-005/007 |
| 推广大使 | `/admin/promotion-ambassadors` | C-REF-006 |
| 工单 | `/admin/tickets`、`/admin/tickets/{id}/assign` | C-TKT-005/006 |
| 内容 | `/admin/content/articles`、`/admin/content/categories` | C-CNT-001 |
| 媒体库 | `/admin/media-files`、`/admin/media/storage-drivers` | C-CNT-002/003 |
| 站点 | `/admin/site/hero` | C-CNT-004 |
| 通知模板 | `/admin/notification-templates` | C-NTF-008 |
| 消息场景 | `/admin/message-scenes` | C-NTF-009 |
| 短信 | `/admin/sms/*`（账户/签名审核/模板/监控/设置/定价/通道） | C-SMS-022~025 |
| **短信通道** | `/admin/sms/channels`、`/admin/sms/channel-routes` | **C-SMS-025**（新增，旧系统路由已删） |
| 插件 | `/admin/integration-plugins`、`/admin/integration-plugins/{id}/config` | C-PLG-001~006 |
| 设置 | `/admin/settings`、`/admin/settings/{group}/secrets/{key}` | C-OPS-001 |
| 日志 | `/admin/logs/{channel}` | C-OPS-002 |
| 日志归档 | `/admin/log-archives`、`/admin/log-archives/{batch}/restore-check` | C-OPS-005/006 |
| 数据库 | `/admin/database/status`、`/admin/database/backups` | C-OPS-004 |
| **备份校验** | `POST /admin/database/backups/{id}/verify`、`POST /admin/database/backups/{id}/restore-drill` | **C-OPS-004b**（新增） |
| RBAC | `/admin/staff`、`/admin/roles`、`/admin/permissions` | C-IDN-010~013 |
| 调度 | `/admin/schedules`、`/admin/schedule-queue-jobs` | C-AUT-006 |
| 告警 | `/admin/alerts` | **C-OPS-010**（新增） |

### 2.4 `/api/v1/site/*` — 公开站点（官网）

| 方法 | 路径 | 说明 | 能力 |
| --- | --- | --- | --- |
| GET | `/site/config` | 站点配置 | C-CNT-005 |
| GET | `/site/home` | 首页聚合 | C-CNT-005 |
| GET | `/site/product-groups` | 商品分组 | C-CAT-020 |
| GET | `/site/product-groups/{id}/children` | 子分组 | C-CAT-020 |
| GET | `/site/product-groups/{id}/products` | 分组下商品 | C-CAT-020 |
| GET | `/site/products` | 商品列表 | C-CAT-020 |
| GET | `/site/products/{id}` | 商品详情 | C-CAT-020 |
| GET | `/site/products/{id}/stock` | 实时库存 | C-CAT-020 |
| POST | `/site/products/{id}/quotes` | 询价 | C-CAT-021 |
| GET | `/site/purchase-context` | 购买上下文 | C-CAT-022 |
| GET | `/site/sms-packages` | 短信资源包货架 | C-CAT-023 |
| GET | `/site/product-types` | 产品类型 | C-CAT-003 |
| GET | `/site/notices`、`/site/notices/{id}` | 公告 | C-CNT-006 |
| GET | `/site/help-articles`、`/site/help-articles/{id}` | 帮助 | C-CNT-006 |
| GET | `/site/content/overview` | 内容概览 | C-CNT-008 |

**SEO 要求（门禁第 6 条）**：
- 官网用 Next.js App Router，上述数据在构建期（ISR）获取，**首屏不得依赖客户端 JS**
- `sitemap.xml` / `robots.txt` / canonical / 结构化数据（`JSON-LD`）由 Next.js Metadata API 生成
- 这些端点在 `site` 段须支持 **ETag + Cache-Control**（`public, s-maxage=60, stale-while-revalidate=300`）

> **⚠️ 现状与本节要求不符（2026-11-19 核实，审计 `DOC-DOMAINMODEL-STACK`）**：
> `frontend/www` 实际是 **Vite + React 19 的纯客户端 SPA**（`package.json`
> 无 `next` 依赖，`scripts.build` = `tsc --noEmit && vite build`），
> **不是** Next.js App Router。因此：
>
> - 首屏**依赖客户端 JS**（不满足「不得依赖」）；
> - `sitemap.xml` / `robots.txt` / JSON-LD **均未实现**；
> - 后端 `site` 段的 ETag / Cache-Control 是否已设，需逐端点复核。
>
> 本节保留为**目标要求**（门禁第 6 条不能因实现偷懒而删）。补齐方式有两条：
> ① 把 www 改为 SSR/SSG（Next.js 或 Vite SSG + 预渲染）；② 明确降级并重审
> 门禁第 6 条。**在做出裁决前，本项按「未满足」记录，不得标 PASS。**

### 2.5 健康检查（无版本前缀）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/healthz` | 存活探针（进程活着即 200，不查依赖） |
| GET | `/readyz` | 就绪探针（DB + Redis 可连通才 200） |
| GET | `/metrics` | Prometheus 指标（内网限定） |

---

## 3. 与 P0 能力矩阵的对应

| 能力域 | 能力数 | 主要 API 段 | 覆盖状态 |
| --- | --- | --- | --- |
| `finance` | 31 | `/admin/finance/*`、`/client/ledger-entries` | 设计完成 |
| `billing` | 38 | `/client/{invoices,orders,payments,recharges}`、`/admin/{invoices,orders}` | 设计完成 |
| `catalog` | 24 | `/site/products*`、`/admin/products*` | 设计完成 |
| `provisioning` | 9 | `/client/services/*/{renewals,upgrades,traffic-packages}` | 设计完成 |
| `upstream` | 8 | `/admin/suppliers*` | 设计完成 |
| `identity` | 26 | `/client/auth/*`、`/admin/{staff,roles}` | 设计完成 |
| `notification` | 9 | `/client/notifications*`、`/admin/notification-templates` | 设计完成 |
| `ticket` | 8 | `/client/tickets*`、`/admin/tickets*` | 设计完成 |
| `content` | 10 | `/site/*`、`/admin/content/*` | 设计完成 |
| `serviceconsole` | 17 | `/client/services/*` | 设计完成 |
| `plugin` | 6 | `/admin/integration-plugins*` | 设计完成 |
| `sms` | 25 | `/client/sms/*`、`/admin/sms/*` | 设计完成 |
| `marketing` | 7 | `/client/coupons*`、`/admin/coupons*` | 设计完成 |
| `referral` | 7 | `/client/referral*`、`/admin/referral*` | 设计完成 |
| `admin-ops` | 13 | `/admin/{settings,logs,database,alerts}` | 设计完成 |
| `automation` | 8 | `/admin/schedules*` | 设计完成 |

**覆盖说明（P1 审查 B-5 修正）**：

初版声称「未覆盖：无」是**虚报**。经审查实际存在以下缺口，**已在同一轮补齐**：

| 缺口 | 现状 |
| --- | --- |
| 开放 API `/api/v1/open/*`（旧 `open-v1.php` 37 路由） | ✅ **已补 23 条路径**（service/network/billing/sms 四组 scope + call-logs） |
| 管理员登录与 MFA（C-IDN-006/007） | ✅ 已补 `/admin/auth/login`、`/login/mfa`、`/mfa/{setup,enable,disable}` |
| 账单手工冲正（C-BIL-030） | ✅ 已补 `/admin/invoices/{id}/manual-reversal` |
| CPU 型号目录（C-CAT-014） | ✅ 已补 `/admin/cpu-models` 的 GET/POST/PATCH/DELETE |
| 实名管理（C-EXT-003） | ✅ 已补 `/admin/verifications`、`/{user}`、`/{user}/unbindings` |
| 工单召回、插件绑定 | 已在既有路径中以动作子资源表达（`/replies/{id}/recall` 等） |

**当前口径**：OpenAPI 共 **303 条路径 / 372 个操作**，覆盖 246 条能力 + 开放 API 23 条 + 管理端运维能力。

---

## 4. 待定项（P1 内部决策，需在审查中确认）

| # | 待定 | 选项 | 倾向 |
| --- | --- | --- | --- |
| D-1 | 开放 API 挂在 `/api/v1/client/open/*` 还是独立 `/api/v1/open/*` | 独立段更清晰；同段复用客户端 JWT 中间件链 | **独立 `/api/v1/open/*`**（见待补章节） |
| D-2 | 管理端权限码命名 | 沿用 `user.manage` 风格 vs 改为 `admin:user:manage` | 待定 |
| D-3 | `PATCH` vs `PUT` 的边界 | 全部 `PATCH`（部分更新）vs 严格区分 | **`PATCH` 为主**，`PUT` 仅用于「整体替换」（如改密码） |
| D-4 | 列表筛选参数命名 | `filter[name]=x` vs 直接 `name=x` | **直接命名**（简单、可缓存），复杂筛选用 `q=` |
| D-5 | 批量操作 | `/batch` 子资源 vs 单条循环 | 单条优先；仅审核类提供 `POST /{resource}/batch-approve` |

---

## 5. P1 完成条件自检

| 条件 | 状态 |
| --- | --- |
| 资源、方法、状态码、错误类型、分页与筛选约定 | ✅ 本文 §1、§2 |
| 全部挂载 `/api/v1`，分 `admin`/`client`/`site` 三段 | ✅ |
| 与 P0 的 246 条能力对应 | ✅ §3 |
| OpenAPI 3.1 可被 `oapi-codegen` 生成 | ✅ **实测通过**：`api/openapi.yaml` 现为 **327 路径 / 398 操作 / 181 schema**（2026-11-19 实测）；oapi-codegen v2.8.2 生成 exit 0。**每个 operation 都带 `x-implemented`**（398/398 全覆盖）：`true` 60、`false` 338，由 `cmd/spectest` 校验真假与路由的一致性（ADR-013） |
| `MIGRATION-MAP.md` 覆盖全部业务表 | ✅ 112/112 张表全覆盖（脚本验证缺失 0） |
