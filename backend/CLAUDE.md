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

已挂路由：认证、余额、流水（含服务流水）、账单查询与余额付款、工单、管理端多域。
**无路由**：下单、混合支付、支付回调、滞留预扣重放、手工调账（只有服务层）。

详见 [../docs/architecture/api-index.md](../docs/architecture/api-index.md)。
