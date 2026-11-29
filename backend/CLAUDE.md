# backend/ — Go 新后端

**唯一活跃的后端开发入口**。Laravel 旧实现见 [`../old_backend/`](../old_backend/)（只读对照）。

## 技术栈

| 项 | 版本 |
| --- | --- |
| Go | **1.26.11**（以 `go.mod` 为准） |
| HTTP | `chi/v5 v5.5.0` |
| DB | `go-sql-driver/mysql v1.10.1` + `golang-migrate/v4` |
| Redis | `redis/go-redis/v9 v9.14.1` |
| 代码生成 | `sqlc`（SQL）+ `oapi-codegen`（OpenAPI） |

## 分层

```
cmd/api/          装配：依赖注入 + 路由表
cmd/adapter/      域间桥接 + 持久化实现
internal/<domain>/
  model.go        纯数据与不变量
  <use-case>.go   用例服务
  http.go         仅传输层
db/migrations/    迁移（唯一 schema 真源）
db/queries/       sqlc 查询
api/openapi.yaml  契约真源
```

**硬规则**
- 域之间不互相 import，跨域经 `cmd/adapter` 桥接
- `http.go` 不写 SQL、不算账务规则
- 禁止手改 `internal/gen/**` 与 `db/gen/**`
- 金额一律 `int64`（分），ID 内部 `uint64` / 对外 `string`

## 命令

```powershell
npm run dev:api        # 启动 API
npm run build:api      # go build ./...
npm run test:api       # go test -count=1 ./...
npm run migrate:api    # 执行迁移
```

CI 门禁：`go vet ./...` → `go build ./...` → `go test -race` → `go run ./cmd/spectest`

## 当前接入范围

已挂路由 **423 条**（`wired=true` 全量，spectest 双向核对通过），覆盖认证、余额、流水、
账单、下单、混付、支付回调、工单、管理端多域、短信、内容、商品、返利、插件等。

**真正的缺口不是路由，是实现**（2026-11-28 实测）：
- 第三方支付：回调验签 + **入账**已接（支付宝 RSA2 / 微信 APIv3 + AES-GCM →
  支付单 succeeded + 账单 paid；未配置渠道仍 fail-closed 5xx）；履约已装配
  （余额支付成功 / 回调入账 → 开通/证据链）；下单/查询/充值 `Placer` 仍缺（W1-5）
- 6 条真空壳（充值、实名回调配置、SMS 回执、日志归档恢复、日志查询等）
  + 11 条半空壳（桩执行器）
- 退款在权益回收未接线时 `409 BIL_REFUND_REQUIRES_ENTITLEMENT`（fail-closed）

完整清单与数字见
[../docs/planning/migration-audit-2026-11-28.md](../docs/planning/migration-audit-2026-11-28.md)。

另：本文件所指的「路由表」只描述依赖链齐备，**不代表 handler 能办事**——
详情见审计报告 4.0。
