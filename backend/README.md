# Go 财务后端

本模块从删除提交 `c8f173fd` 的父提交 `7a6e2c9c` 恢复到原路径，是后端与 API 的开发入口。恢复范围是 Go API、适配器、领域代码、数据库迁移、OpenAPI 契约和测试；没有恢复旧前端、部署脚本或后台进程入口。Laravel 仅作历史基线，生产尚未切流。

仓库根目录提供 `npm run dev:api`、`npm run build:api`、`npm run test:api`。三端 Vite 开发代理把 `/api/v1` 发往 `GO_API_ORIGIN`（默认 `http://127.0.0.1:8080`）；生产构建没有 Vite 代理，需配置同源反向代理。不要把未迁移的客户端请求转发回 PHP。

## 从哪里继续开发

- [internal/finance](internal/finance/) 管理账户余额、流水、资金批次、消费分摊、退款和对账。账单结算通过 [cmd/adapter](cmd/adapter/) 在同一数据库事务内调用财务服务，不在账单域另写一套余额逻辑。
- [cmd/api/routes.go](cmd/api/routes.go) 是实际路由和依赖装配的依据，不能仅凭 OpenAPI 判断功能可用。目前已接入余额、全局流水、**按服务流水**、账单查询和账单余额付款。退款缺少权益回收时返回 `409 BIL_REFUND_REQUIRES_ENTITLEMENT`；下单、混付、支付回调、滞留预扣重放、手工调账**没有路由**（只有服务层）。
- [backend_go](../backend_go/README.md) 是独立的只读核验器，不是本模块的仓储或写账服务。

恢复保留了历史命名。后续修改 API、变量和模型时使用驼峰命名，需要分隔符时用 `_`，不为历史拼写增加别名。

## 服务流水（`GET /api/v1/client/finance/services/{serviceId}/ledger`）

服务维度对账单是 [000033 的视图](db/migrations/000033_finance_service_ledger.up.sql)，不是第二套记账。每种资金事件进视图的口径：

| 事件 | `source_type` | `source_id` 指向 | 如何找到服务 |
| --- | --- | --- | --- |
| 余额付款（含混付预扣） | `billing_invoice_payment` | 账单 ID | 直接 `billing_invoices.id` |
| 预扣回补 | `billing_payment_restore` | 账单 ID | 直接 `billing_invoices.id` |
| 退款入账 | `refund` | **退款单 ID** | 先 `finance_refunds.invoice_id` 再找账单 |

退款必须走两跳：台账行的 `source_id` 是退款单，不是账单。退款单 ID 与账单 ID 可能同号，视图靠 `source_id + source_type` 分流，不经类型直接 JOIN 账单会串账。`invoice_id` 为空的历史退款不猜归属，直接不进服务流水。**混付的余额预扣会以 `billing_invoice_payment` 出现在流水里**——它确实是从该账单扣的钱；网关回调成功后账单转 `paid`，失败则走 `billing_payment_restore` 回补，两者都在同一视图内可追溯。

汇总（收入/支出/退款）由独立 SQL 在**同一只读事务**内计算，与当前页无关，翻页不会改变它。金额经 `CAST(... AS CHAR)` 交给 Go 再转 int64：任何越界或非整数都报错，不回绕、不回零值。

## 会员控制台接入范围

密码登录、资料、退出及可用余额已经接入 Go。账单列表 `GET /api/v1/client/billing/invoices` 返回 `data` 和分页 `meta`，详情 `GET /api/v1/client/billing/invoices/{id}` 返回裸账单；ID 全程使用十进制字符串，金额为整数分。

余额付款 `POST /api/v1/client/billing/invoices/{id}/pay/balance` 无请求体，使用 `Idempotency-Key`。部分付款仍是 `unpaid`，本次只付 `payable_cents - paid_cents`。如果响应丢失，控制台先重读账单和余额，不自动再扣；同一标签页刷新后，对同一付款金额的显式重试复用原键。仪表盘按已付账单的支付时间和实付分数汇总；分页不完整或超过 2000 条读取上限时不显示部分合计。

服务控制台的「财务日志」标签走服务流水接口，**不再调用 `/v2/client/ledger`**（该路径在 `frontend-user-v4-console` 内已无任何调用点）。它一次请求同时拿到列表、分页和全服务汇总，不再单独拉汇总。仪表盘的聚合口径：本月充值只认正向 `recharge`；本月账单余额支出只认来源为 `billing_invoice_payment` 的负向 `consumption`；七日消费只认负向 `consumption` 与 `sms_payg`，按浏览器本地自然日分桶。加载失败时汇总与条数显示 `--`，不显示 0。

旧购物结算的账单创建、混付和支付宝付款不在此接入范围。不要将旧 PHP 用例或生成的 OpenAPI 路径当成已接入的证明。从 `frontend-user-v4-console/` 运行 `npm run test:unit` 和 `npm run test:e2e:go` 可验证上述客户端契约；浏览器用例使用模拟 HTTP 响应，不连接数据库。

## 浏览器层：服务控制台目前打不开（2026-11-21 实测）

财务标签的数据源已经切到 Go，但它挂在**服务控制台外壳**里，而外壳的详情、运行态、连接、监控、操作日志、安全组仍只打 `/api/v2/*`。共享 HTTP 客户端对 `/v2/...` 有硬拦截（`shared/runtime/http/client.ts`：路径必须以 `/client`、`/site` 或 `/admin` 开头，否则直接抛「该功能尚未接入 Go API」），请求在浏览器内就被拒绝，不会到达网络层。

后果：入口页拿不到详情 → 立刻退回「我的服务」列表 → 财务标签不可达。**补 mock 不能绕过**：mock 拦的是网络层，而拒绝发生在其之前。

这个事实由 [`e2e/go_service_ledger_blocked.spec.ts`](../frontend-user-v4-console/e2e/go_service_ledger_blocked.spec.ts) 固定：它断言 `/v2` 请求不会离开浏览器、入口会退回列表、侧栏不出现。控制台外壳接上 Go 之后这条用例会失败——那时应删掉它，换成真正的「切标签 → 看流水」用例，而不是让它悄悄变绿。

`e2e/service-console.spec.ts` 的 4 条用例同样依赖 `/v2`，因此当前必然失败，**不在** `test:e2e:go` 内；全部 v2 依赖见该文件头部注释。

服务流水的可执行断言因此落在不依赖浏览器的一侧：

| 断言 | 位置 |
| --- | --- |
| 字段解析、ID 保字符串、金额为整数分、汇总不自算 | `frontend-user-v4-console/tests/serviceLedger.test.mjs` |
| HTTP 错误映射（DB 故障、汇总溢出都不返回假零） | `internal/finance/http_test.go` |
| 真实 MySQL 归账（付款/退款同号/翻页/混付回补） | `cmd/adapter/integration_service_ledger_test.go` |

## 仍然走旧接口的入口（2026-11-21 核实）

`frontend-user-v4-console` 中走 Go 的只有 `/client/finance/*`、`/client/billing/invoices*`、`/client/auth/*`（登录、资料、改密）与 `/client/tickets*`。以下业务链**仍打 `/v2/...`（Laravel）**：

- 订单：`/v2/client/orders*`（列表、详情、取消）
- 后端购物结算：`/v2/client/invoices`（**注意与 Go 的 `/client/billing/invoices` 不是同一路径**）
- 充值与支付：`/v2/client/recharge*`、`/v2/client/payments*`
- 优惠券、返利、通知、公告、API Key、短信套餐、服务实例与监控

`frontend-admin-v4` 的账单与订单全部仍是 `/v2/admin/invoices`、`/v2/admin/orders`。`frontend-user-v3-www` 只有短信套餐下单 `/v2/client/sms/packages/orders`。

Go 侧对应能力：账单查询与余额付款已有路由；**下单、混付、支付回调、退款入口在 Go 只有服务层，没有挂路由**，因此这些链路目前无法切到 Go。


## 验证

在 `reconstruction/` 下执行，Go 版本要求见 [go.mod](go.mod)（1.26.11）：

```sh
go test -count=1 ./...
go vet ./...
go build ./...
```

实库测试会写入账务数据并领取待投递事件。**只在新建的隔离 MySQL 8 空库上运行**，不要加载 Laravel 的 `.env`。显式设置 `DB_HOST`、`DB_PORT`、`DB_USER`、`DB_PASSWORD`、`DB_NAME` 供迁移使用；`CAIWU_TEST_DSN` 必须指向同一测试库，并含 `parseTime=true`。

```sh
go run ./cmd/etl migrate up --dir db/migrations
go test -count=1 -tags integration -v ./cmd/adapter -run Integration
```

[实库用例](cmd/adapter/integration_test.go)验证：入账 10000 分、出账 3000 分后，账户余额和资金批次余量均为 7000 分，3000 分的消费分摊指向本次出账流水。该用例启用了严格批次校验；历史 HTTP 付款装配仍允许批次不足。通过这组测试不等于 HTTP 付款已可接管现有流量。

[服务流水实库用例](cmd/adapter/integration_service_ledger_test.go)在真实 MySQL 上验证视图的归账口径，这些是 sqlmock 无法证明的：

- 新付款进得了服务流水，且别的会员、别的服务不会串进来；
- 退款台账行的 `source_id` 是退款单 ID，视图经 `finance_refunds.invoice_id` 找到账单；**退款单与另一张账单同号时不会串账**（用例显式制造同号并断言前提成立）；
- 翻页不改变全服务汇总，越界页仍返回全量汇总；
- 数据库不可用时返回错误，不回零值。

生成物必须可重复生成（`db/gen/**`、`internal/gen/api.gen.go` 都入库）：

```sh
sqlc generate
oapi-codegen -config oapi-codegen.yaml api/openapi.yaml
```

两者再次执行后不得产生 diff。`oapi-codegen` 会调用 `go fmt`，若本机 `GOTOOLCHAIN=auto` 且 `GOSUMDB=off`，请先 `export GOTOOLCHAIN=local` 并把 1.26.11 的工具链目录放进 `PATH`，否则会因工具链校验失败而写出未格式化的文件。
