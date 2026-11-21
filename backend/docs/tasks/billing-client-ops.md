# 批次 billing-client-ops

**状态**：REVIEW（领域 + 适配器 + 查询 + 测试已落地；接线形态已修正为独立 Mount，
待协调者按 §7.3 三步收口）
**建立**：2026-11-21
**依据**：`docs/pending-by-domain.json` 的 `domain=billing`（6 个 operationId）

> **2026-11-22 更新**：`clientCancelOrder` 与 `adminClearRefundRequirement` 的
> 路由已拆成独立 Mount（`MountClientOrderCancel` / `MountAdminRefundRequirement`），
> 消除「已注册但不在 `apiRoutes` 表中」导致的装配期 panic。详见 §7。

## 0. 覆盖的 6 个 operationId

| operationId | 端点 | 本批状态 | 落点 |
| --- | --- | --- | --- |
| `clientCreateInvoice` | `POST /client/billing/invoices` | **已实现** | `internal/billing/invoice_create.go` + `client_extra_http.go` |
| `clientPayInvoice` | `POST /client/billing/invoices/{id}/payments` | **已实现**（balance/mix 分支；纯网关 409） | `internal/billing/pay_http.go` |
| `clientCancelInvoice` | `POST /client/billing/invoices/{id}/cancel` | **已实现** | `internal/billing/cancel.go` + `client_extra_http.go` |
| `clientGetInvoicePayment` | `GET /client/billing/invoices/{id}/payments/{payment_id}` | **已实现**（仅本地状态） | `internal/billing/payment_query.go` + `client_extra_http.go` |
| `clientCancelOrder` | `POST /client/billing/orders/{id}/cancel` | **已实现 + 边界测试齐**（401/403/404/409/500） | `internal/billing/cancel.go` + `client_extra_http.go` |
| `adminClearRefundRequirement` | `DELETE /admin/billing/invoices/{id}/refund_requirement` | **写路径已补行锁+事务**；缺口只剩 `routes.go` 一行 + spec 标记 | `internal/billing/admin_extra.go:1175` |

## 1. 交付物清单

领域层（`internal/billing/`）：

- `cancel.go` / `cancel_test.go` — 账单取消、订单取消（行锁 + CAS + 级联 + 审计）
- `payment_query.go` — 支付查询用例（归属校验 + `payment_no`）
- `invoice_create.go` / `invoice_create_test.go` — 下单（items[]、服务端定价、券、幂等、明细落库）
- `client_extra_http.go` / `client_extra_http_test.go` — 取消/查询/下单的 HTTP 层
- `pay_http.go` / `pay_http_test.go` — 统一支付入口（balance 复用 / mix 委托 / 纯网关 409）
- `payment_model.go`（改）— `Payment.PaymentNo` 字段、`PaymentCancelled` 枚举

适配器（`cmd/adapter/`）：

- `billing_client_ops.go` / `billing_client_ops_test.go`
  - `BillingInvoiceCancelRepo` → `InvoiceCancelWriter` / `PendingPaymentLister` / `InvoicePaymentReader`
  - `BillingOrderCancelRepo` → `OrderForUpdater` / `OrderCancelWriter`
  - `BillingInvoiceItemRepo` → `InvoiceItemWriter`
  - `BillingCreateIdempotency` → `CreateIdempotency`（复用 `finance_operations`）
- `billing_create_bridges.go`
  - `CatalogPricerRepo` → `ProductPricer`（读 `catalog_products.pricing`）
  - `BillingCouponResolver` → `CouponResolver` + `FirstOrderChecker`
- `billing.go`（改）— 支付列集加 `payment_no`（12 列），`failed/cancelled` 双向映射
- `sqlmock_test.go` / `sqlmock_read_test.go`（改）— 跟随 12 列扫描

查询声明（`db/queries/billing/client_ops.sql`，新增，供协调者 `sqlc generate`）。

## 2. 需要协调者收口（本 agent 不改 `routes.go` / `openapi.yaml`）

### 2.1 路由与装配

```
# cmd/api/routes.go 的 apiRoutes 增加：
{http.MethodPost, "/client/billing/invoices",                        authClient, "billing", true, ""},
{http.MethodPost, "/client/billing/invoices/{id}/payments",          authClient, "billing", true, ""},
{http.MethodPost, "/client/billing/invoices/{id}/cancel",            authClient, "billing", true, ""},
{http.MethodGet,  "/client/billing/invoices/{id}/payments/{payment_id}", authClient, "billing", true, ""},
{http.MethodPost, "/client/billing/orders/{id}/cancel",              authClient, "billing", true, ""},
# 既有缺口（会导致 verifyRouteTable 启动 panic）：
{http.MethodDelete, "/admin/billing/invoices/{id}/refund_requirement", authAdmin, "billing", true, ""},
```

装配（`cmd/api/routes.go` 的 `buildHandlers`）：

```go
invoiceCancelRepo, _ := adapter.NewBillingInvoiceCancelRepo(db)
orderCancelRepo,   _ := adapter.NewBillingOrderCancelRepo(db)
itemRepo,          _ := adapter.NewBillingInvoiceItemRepo(db)
pricerRepo,        _ := adapter.NewCatalogPricerRepo(db)
couponRepo,        _ := adapter.NewBillingCouponResolver(db)
opSvc,             _ := finance.NewOperationService(adapter.NewFinanceOperationRepo(db))
createGuard,       _ := adapter.NewBillingCreateIdempotency(opSvc)

invoiceCancelSvc, _ := billing.NewInvoiceCancelService(
    billingInvoices, invoiceCancelRepo, invoiceCancelRepo, billingTxRunner, billingAuditor)
orderCancelSvc, _ := billing.NewOrderCancelService(
    orderCancelRepo, orderCancelRepo, invoiceCancelRepo, billingTxRunner, billingAuditor)
paymentQuerySvc, _ := billing.NewInvoicePaymentQueryService(invoiceCancelRepo)
createSvc, _ := billing.NewInvoiceCreateService(
    billingOrders, billingInvoices, itemRepo, pricerRepo,
    couponRepo, couponRepo, createGuard, billingTxRunner, billingInvoices)

h.clientExtra, _ = billing.NewClientExtraHandler(billing.ClientExtraDeps{
    Base: h.billing, InvoiceCancel: invoiceCancelSvc, OrderCancel: orderCancelSvc,
    PaymentQuery: paymentQuerySvc, CreateInvoice: createSvc,
})

// 支付入口：与既有 MixPayHandler **二选一**（同一路径，同时挂会 panic）。
payRepo, _ := adapter.NewBillingPaymentRepo(db)
h.payHandler, _ = billing.NewPayHandler(billing.PayDeps{
    Base: h.billing, Balance: billingPaySvc, Mix: mixPaySvc, Payments: payRepo,
})
```

`mountAPIRoutes` / probe 里追加：

```go
if h.clientExtra != nil { h.clientExtra.MountClientExtra(r) }
if h.payHandler != nil  { h.payHandler.MountClientPayment(r) }   // 或 mixHandler.MountClientPayments(r)
```

### 2.2 spec 标记

`api/openapi.yaml`：把 `clientCreateInvoice` / `clientPayInvoice` / `clientCancelInvoice` /
`clientGetInvoicePayment` / `clientCancelOrder` / `adminClearRefundRequirement` 的
`x-implemented` 置 `true`（`spectest` 双向比对要求）。

**`clientPayInvoice` 需在 description 里写明两条限制**（契约规则禁止静默忽略参数）：
纯网关分支未实现（409 `BIL_PAYMENT_GATEWAY_DISABLED`）；`return_url` 不支持。

### 2.3 sqlc 生成

`db/queries/billing/client_ops.sql` 的 10 条查询需要 `sqlc generate`（`db/gen/querier.go`
与 `models.go` 是全局聚合文件，只能串行重生成）。**适配器当前不依赖生成物**。

## 3. 已知缺口（写进 `needsMigration` / `coordinatorTodo`）

| 缺口 | 影响 | 解除条件 |
| --- | --- | --- |
| `finance_deduct_refs` 表不存在 | 余额扣款的 ref 只在 `BalanceBridge` 进程内 map；重启后混付回补找不到凭据 | 补表（`ref`/`invoice_id`/`user_id`/`amount_cents`/`committed_at`） |
| `PaymentGatewayQuerier` 无生产实现 | `clientPayInvoice` 纯网关分支 409；`clientGetInvoicePayment` 只能回本地状态 | 接真实网关 SDK（预下单 + 状态查询） |
| 券**占用/核销**未实现 | 同一张券可被重复用于多张未付账单（当前只在账单上记录 `user_coupon_id` 快照） | 补 `billing_user_coupons` 的占用（`reserved_until`）与核销（`status=2`）两个写入点，以及取消时的释放 |
| 账单 `remark` 未落库 | 下单请求的 `remark` 被校验但不写入（`Invoice` 域模型没有该字段） | 给 `billing.Invoice` 补 `Remark` + 适配器写入 |
| 券字段（`user_coupon_id` / `coupon_code` / `coupon_snapshot`）未落库 | DB 有列（`000010_billing.up.sql:353-357`），但 `billing.Invoice` 无对应字段、`insertBillingInvoiceSQL` 也不写；下单时券只影响 `discount_cents`，无法事后追溯用了哪张券 | 同 `remark`：给域模型补字段 + 扩适配器列集（跨 `internal/billing` 与 `cmd/adapter` 的单批改动） |
| 初装费不计入 | `catalog_products.setup_fee_cents` 未进账单 | 需要独立的明细行语义（新增 `item_type=setup`） |
| 部分支付不支持 | `clientCancelInvoice` 对 `partially_paid` 一律 409（本仓无部分支付写入点） | 先补「部分支付」能力，再放开取消口径 |

## 4. 规范自检

- [x] 金额一律 `int64`（分），无 float
- [x] 错误 `errs.WriteProblem`，成功 `httpx.WriteJSON` / `httpx.Created` / `httpx.NoContent`
- [x] 分页：本批 5 个端点都不返回列表（无分页需求）
- [x] 身份只从 claims 取；越权统一 **404**（硬规则）
- [x] `internal/billing/*_http.go` 不含 SQL；SQL 全在 `cmd/adapter/billing*.go`
- [x] 域之间不互相 import：catalog / finance 能力全部经 `cmd/adapter` 桥接
- [x] 未改 `cmd/api/routes.go`、`api/openapi.yaml`、`internal/gen/**`、`db/gen/**`、`db/migrations/**`
- [x] Go 代码无 `_ = err` 吞错（`abandon` 的错误经 `joinAbandon` 与主错误合并）
- [ ] `npm run build:api && npm run test:api` — **待协调者**在装配收口后执行
- [ ] `npm run gen:api-types` — 待 spec 标记更新后执行

## 5. 验证回执（本 agent 实际执行）

### 5.0 第八批补强：支付路径行锁（2026-11-21 晚）

任务卡「资金写操作铁律」要求**行锁（`SELECT ... FOR UPDATE`）+ 事务 + 幂等键**三者齐备。
复核既有实现时发现两处偏离，已修复：

| 位置 | 修复前 | 修复后 |
| --- | --- | --- |
| `InvoicePaymentService.PayWithBalance` | 事务内 `repo.Get`（**无行锁**），仅靠 `LockManager` 应用锁 | 事务内 `locked.GetForUpdate` |
| `MixPaymentService.Pay` | 事务内 `invoices.Get`（**无行锁**） | 事务内 `locked.GetForUpdate` |

为什么这是资损风险：`LockManager` 在多实例（进程内实现）或 Redis 租约丢失时
失去互斥；混付的网关单在事务**之外**创建，CAS 兜不住并发 —— 两个请求都通过预检时
会各扣一次余额 + 各建一张可支付的网关单。行锁是数据库层最后一道防线。

实现方式：新增 `billing.InvoiceLockedReader` 接口，两个构造函数在**装配期**断言
传入的 `InvoiceRepository` 同时实现了它（缺失即启动失败，而不是运行期偶发双扣）。
`cmd/api/routes.go` 与 `cmd/adapter/billing.go` 的调用**无需改动**：
`*adapter.BillingInvoiceRepo` 本来就有 `GetForUpdate`（`InvoiceFreshReader`），
新增了编译期断言 `_ billing.InvoiceLockedReader = (*BillingInvoiceRepo)(nil)` 固定这一点。

新增回归用例：`TestPayWithBalanceReadsInvoiceForUpdate` / `TestMixPayReadsInvoiceForUpdate`
（断言主路径走行锁读且不走普通读）、`...RejectsNil/locked`（仓储缺行锁能力 → 构造失败）。

### 5.1 命令回执

环境：`GOTOOLCHAIN=local`，`go1.26.11 windows-amd64`。任务卡要求的三条命令：

```
$ go build ./internal/billing/ ./cmd/adapter/          → BUILD=0
$ go vet   ./internal/billing/ ./cmd/adapter/          → VET=0
$ go test -count=1 ./internal/billing/ ./cmd/adapter/  → TEST=0
    ok  caiwu/reconstruction/internal/billing   1.281s
    ok  caiwu/reconstruction/cmd/adapter        0.462s
```

额外（race 检测）：

```
$ go test -race -count=1 ./internal/billing/           → ok  1.723s（无 DATA RACE）
```

本 agent 的用例（按 `-run` 精确执行，全部通过）：

```
TestInvoiceCancel* / TestOrderCancel* / TestPaymentQuery*                → ok
TestCreateInvoice* / TestJoinAbandon / TestLineAmount / TestItemMeta     → ok
TestTotalQuantity / TestNewInvoiceCreateService / TestNew*CancelService  → ok
TestClientExtra* / TestPayHTTP* / TestNewClientExtraHandler              → ok
TestNewPayHandler / TestNewInvoicePaymentQueryService                    → ok
TestSQLCancel* / TestSQLInsertItems* / TestInsertItems*                  → ok
TestCreateIdempotency* / TestDecodeCreateReplay / TestParsePricingCents  → ok
TestSQLCatalogPricer* / TestSQLCouponResolve* / TestSQLIsFirstOrder      → ok
TestClientOpsAdaptersRejectNilDB                                         → ok
```

**并行批次干扰记录**（非本 agent 缺陷，已逐项核实归属；收尾时均已自行恢复）：

| 现象 | 归属 | 处理 |
| --- | --- | --- |
| `internal/identity/service_ops.go` / `apikey.go` 不可编译 | 并行 agent（identity 域） | 不处理（边界外），已恢复 |
| `internal/billing/coupon_test.go` 与 `Auditor` 签名不符 | 并行 agent（coupons 域） | 不处理（边界外），已恢复 |
| `TestClientGetRechargeOwnership` FAIL | 并行 agent（recharge） | 不处理（边界外），已恢复 |
| `db/gen/plugin.sql.go` / `querier.go` 出现 `UU` 合并标记 | 并行 agent 的 `git stash pop` | 不处理（生成物禁手改），已由对方解决 |
| `cmd/adapter/ticket_extra.go` 缺 SQL 常量 | 并行 agent（ticket 域） | 不处理（边界外），已恢复 |

因此 `npm run test:api` 的全仓门禁需在**协调者收口后**执行；本 agent 已在
`internal/billing` 与 `cmd/adapter` 两个包上分别验证通过。



---

## 6. billing(2) 收尾批（2026-11-22）

本批只处理两个 operationId：`clientCancelOrder`、`adminClearRefundRequirement`。
二者服务层此前已存在，本批补的是**资金写操作铁律**与**边界测试**。

### 6.1 改了什么

| 项 | 改动 | 理由 |
| --- | --- | --- |
| `cmd/adapter/billing_admin_extra.go` `ClearRefundRequirement` | 改为 **事务 + `SELECT … FOR UPDATE` 行锁重读 + 锁内复核 + CAS** | 原实现直接 CAS，读快照到提交之间无互斥；与退款结算（推 `resolved`）、打标（`flagged`）不是强串行。现在与 `InsertManualReversal` 同一保护口径 |
| 新增 `lockInvoiceRefundStateSQL` / `db/queries/billing/admin_extra.sql: LockInvoiceRefundState` | 只锁一列 `requires_refund_state` | 本操作用不到其余列，避免列集随 schema 漂移 |
| `internal/billing/client_endpoints_gate_test.go` | 新增 `clientCancelOrder` 的 403 / 404 / 409 / 500 用例 | 原只有 204 / 404 / 401，缺「非法状态迁移 409」与「存储故障 500」 |
| `internal/billing/admin_extra_test.go` | 新增清除标记的 401 / 403 / 409(已有) / 404(已有) / 500（仓储故障 + 审计失败）/ 422(路径 ID) | 资金端点四类边界补全 |
| `cmd/adapter/billing_admin_extra_test.go` | 两条既有 sqlmock 用例改为 `Begin → 行锁 → CAS → Commit`；新增「锁内状态已变不发 UPDATE」「行锁无行 → `ErrInvoiceNotFound`」 | 钉住新事务形状，防止被"简化"回纯 CAS |

`clientCancelOrder` 的服务层/HTTP/适配器**未改**：`cancel.go` 已满足行锁 + 事务 +
幂等（已取消幂等返回、重复取消不写审计），`BillingOrderCancelRepo` 的
`NOT EXISTS (paid/refunded)` 与 `paid_cents` 前置条件也已到位。

### 6.2 协调者待办（本 agent 禁改）

1. `cmd/api/routes.go` 的 `apiRoutes` 补两条（否则 `verifyRouteTable` 启动 panic）：
   ```
   {http.MethodPost,   "/client/billing/orders/{id}/cancel",              authClient, "billing", true, ""},
   {http.MethodDelete, "/admin/billing/invoices/{id}/refund_requirement", authAdmin,  "billing", true, ""},
   ```
2. `api/openapi.yaml`：`clientCancelOrder` 与 `adminClearRefundRequirement` 的
   `x-implemented` 置 `true`（`cmd/spectest` 双向比对要求）。
3. `sqlc generate`：新增的 `LockInvoiceRefundState` 需生成到 `db/gen/`。
   **适配器不依赖生成物**（走参数化常量 SQL），生成失败不阻塞运行期。
4. 删除并行 agent 遗留的未跟踪探针 `cmd/api/zz_tmp_probe_test.go`（它会让
   `go test ./cmd/api/` 以 `verifyRouteTable` panic 失败；其输出恰好确认了上面第 1 条）。

### 6.3 已知偏差（登记，需产品/规范侧裁定）

`adminClearRefundRequirement` 的 `resolution` 与前置状态白名单是**本仓的收紧口径**，
比 spec 更严：spec 只枚举了 `resolution` 三个值，未规定各值对应的前置状态；
本仓在 `fromStates()` 里绑定（`refunded→resolved`、`offset_by_credit_note→offset`、
`written_off→flagged|in_progress`）。spec 的正文示例也提到"如尚未退款 → 409"，
因此这是对 spec 意图的实现化，而不是背离——但**契约层面没有可机读的表达**，
建议后续把这张对应表写进 spec description。

---

## 7. 接线形态修正：两条路由拆成独立 Mount（2026-11-22，本批）

### 7.1 实测发现的问题

用惰性 DB 走真实 `mountAPIRoutes` 时发现：`MountClientExtra` 与 `MountAdminExtra`
各自的一条路由已在 handler 侧注册，但**不在 `apiRoutes` 表中**：

```
已注册但不在 apiRoutes 表中：2 条
  DELETE /admin/billing/invoices/{id}/refund_requirement
  POST /client/billing/orders/{id}/cancel
```

`verifyRouteTable` 对这种情况**在装配期 panic**（「已注册但不在 apiRoutes 表中」），
即生产启动会直接崩掉整个服务。而本批边界禁止改 `cmd/api/routes.go`。

### 7.2 处理方式

沿用 ticket 的 `MountClientReopen` / `MountAdminReopen` 与 notification 的
`MountClientNoticeFeed` 三个已落地先例，把这两条拆成独立 Mount：

| 方法 | 路由 |
| --- | --- |
| `ClientExtraHandler.MountClientOrderCancel` | `POST /client/billing/orders/{id}/cancel` |
| `AdminExtraHandler.MountAdminRefundRequirement` | `DELETE /admin/billing/invoices/{id}/refund_requirement` |

`MountClientExtra` 的另外 3 条、`MountAdminExtra` 的另外 7 条**已在 `apiRoutes` 表中**，
不能一起挪走，因此拆分只针对这两条。拆分后服务在「表里还没有这两条」时也能正常启动：
两条路径落回 `registerLeftovers` 的 503（而不是启动 panic），
缺口由 `spectest` 与启动日志的 `not_registered_503` 计数可见。

### 7.3 协调者接线步骤（修正 6.2 的第 1 条）

```
# cmd/api/routes.go 的 apiRoutes 追加（domain=billing、wired=true）：
{http.MethodPost,   "/client/billing/orders/{id}/cancel",              authClient, "billing", true, ""},
{http.MethodDelete, "/admin/billing/invoices/{id}/refund_requirement", authAdmin,  "billing", true, ""},
```

```go
// mountAPIRoutes 的 client 组：
handlers.billingClient.MountClientOrderCancel(r)
// mountAPIRoutes 的 admin 组：
handlers.billingAdmin.MountAdminRefundRequirement(r)
// probeCovered 同步追加同两行
```

三条（表条目 / 挂载 / spec 标记）必须同批，缺一条会被现有机制发现：
少表条目 → 启动 panic；少挂载 → 路由 503；少 spec 标记 → `spectest` 报双向漂移。

**当前状态（本批交付时）**：拆分已完成、`go build ./...` / `go vet` / `go test`
与 `cmd/spectest`（335 条运行期路由 ↔ 331 个 spec 路径，全部一致）全绿；
上述三步接线仍为协调者待办——两条路由在接线前以 503 提供服务。

### 7.4 本批新增的回归用例

| 用例 | 钉住的事实 |
| --- | --- |
| `TestClientOrderCancelIsSeparateMount` | 取消订单不得写进 `MountClientExtra`；独立 Mount 挂上后 401（路由存在）；用例为 nil 时不注册 |
| `TestAdminRefundRequirementIsSeparateMount` | 退款标记清除不得写进 `MountAdminExtra`；挂上后 401 |
| `TestAdminReopen_MissingIs404`（ticket 域） | 员工重开不存在的工单 → 404 `TKT_NOT_FOUND`（补齐本批四类测试中 admin reopen 唯一缺的 404） |

三个用例的结构与 ticket 的 `TestReopenRoutesAreSeparateMounts` 一致：
先证明「只挂主 Mount 时路径不可达」，再证明「挂上独立 Mount 后路由存在」。
任何人把路由挪回主 Mount，第一条断言即变红——而不是等到线上启动 panic。
