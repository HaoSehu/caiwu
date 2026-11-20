# 回执：finance-ops-http

**执行**：2026-11-21
**状态**：PASS（manual_adjustments 除外，见 BLOCKED）

## 命令回执

```
$ go build ./...
（无输出，exit 0）

$ go vet ./...
（无输出，exit 0）

$ go test -count=1 ./...
31 个包通过，0 失败

$ go run ./cmd/spectest
契约核对通过：运行期路由 111 条，spec 路径 331 个，全部一致

$ go run ./cmd/etl migrate up --dir db/migrations
（隔离库 13306）当前版本: 39 dirty=false → 迁移完成: 39 → 40
```

## 改动摘要

| 文件 | 类型 | 内容 |
| --- | --- | --- |
| `db/migrations/000040_finance_pending_restores.{up,down}.sql` | 新建 | 滞留回补表，含 ref 唯一键与金额 CHECK |
| `db/queries/finance/stuck_payment.sql` | 新建 | 6 条查询（列表/计数/详情/闭环/记错/插入） |
| `internal/finance/stuck_payment.go` | 新建 | 领域层 + `GET /admin/finance/stuck_payments` |
| `internal/finance/report_new_customer.go` | 新建 | 日报服务 + `GET /admin/finance/reports/new_customer_daily` |
| `internal/finance/stuck_payment_test.go` | 新建 | 13 个用例 |
| `cmd/adapter/finance_stuck_payment.go` | 新建 | 两个仓储实现 |
| `internal/finance/http.go` | 修改 | Handler 加两个可选依赖 + 2 条路由 |
| `internal/finance/http_test.go` | 修改 | 路由清单补日报 |
| `cmd/api/routes.go` | 修改 | 装配两个服务 + 2 条路由表条目 |
| `api/openapi.yaml` | 修改 | 2 个 operation 标 true |

## 关键设计

1. **ref 不进列表响应**：它是回补凭据（知道就能给账户加钱），只在内部 `Detail` 返回。
2. **已闭环拒绝重放**：`Detail` 检查 `ReplayedAt != nil` 即报错，防重复加钱。
3. **日报闭区间转半开**：`to + 1天`，避免 `<= to` 丢掉当天后半段。
4. **跨域读 identity_users**：只在 `cmd/adapter`，finance 域本身不 import identity。

## BLOCKED

`POST /admin/finance/accounts/{id}/manual_adjustments` —— 需财务调账审批表或产品确认免审批。
解除条件见执行卡第 5 节。
