# 工程规范（ADR-014）

> 本文件是 `reconstruction/` 的强制规范。新增域、改路由、写测试都必须遵守。
> 与既有代码冲突时，以本文件为准，并同步修正既有代码。
> 状态：2026-11-21 生效。

## 1. API 路径结构

### 1.1 唯一合法形状

```
/api/v1/{scope}/{domain}/{resource}
```

| 段 | 取值 | 示例 |
| --- | --- | --- |
| `api/v1` | 固定版本前缀 | `api/v1` |
| `scope` | `client` / `admin` / `site` / `open` | `admin` |
| `domain` | 与 `internal/<domain>` 同名 | `sms` |
| `resource` | 资源名，**下划线分隔** | `channel_routes` |

**正确**：`/api/v1/client/finance/balance`、`/api/v1/admin/sms/channel_routes`、`/api/v1/open/services/{id}/power_actions`

**禁止**：
- `/v2/client/...` —— Laravel 遗留结构，客户端守卫已拒绝
- `/api/client/...` —— 缺版本号
- `/api/client/v1/finance-balance` —— 版本号后置或连字符分隔

### 1.2 版本策略

四个作用域当前**共用 `v1`**。曾评估「按作用域独立版本」（`/api/{scope}/v1/...`）以允许
client 与 admin 各自演进，2026-11-21 决定不采用：当前无独立升版需求，
后置版本只会让路由表、Vite 代理与部署层重写规则同时复杂化。

真正需要独立升版时，改动点收敛在装配层一处：
- `cmd/api/routes.go` 的 `apiPrefix`
- `cmd/api/main.go` 的 `r.Route("/api/v1", ...)`
- 三端 Vite 代理与 `VITE_API_BASE_URL`
- `api/openapi.yaml` 的 `servers`

### 1.3 实现方式（单一常量）

版本前缀**只在装配层出现一次**，域 handler 内部只写作用域内相对路径：

```go
// cmd/api/routes.go
const apiPrefix = "/api/v1"
```

域 `MountXxx(r chi.Router)` 里的路径必须带 scope 段（`/client/auth/me`），
因为装配层为每个 scope 建立了独立的分组（不同鉴权中间件）。
**禁止**在任何域 handler 里写 `/api/` 字面量——版本前缀不属于域。

## 2. 分层

```
internal/<domain>/
  model.go      纯数据结构与不变量，无 I/O
  <use-case>.go 用例服务，构造期注入依赖，全部 fail-closed
  http.go       仅传输层：解析请求 → 调服务 → 写响应
  *_test.go     单测，用替身驱动，不碰数据库
cmd/adapter/    域间桥接与持久化实现（sqlc 查询 → 域仓储接口）
cmd/api/        装配：依赖注入 + 路由表
```

硬规则：
1. **域之间不互相 import**，跨域通过 `cmd/adapter` 桥接。
2. `http.go` 不出现 SQL、不出现账务规则。
3. 每个服务构造函数校验全部依赖非 nil，缺依赖在启动期炸掉，不做运行时降级。
4. 金额一律 `int64` 分；ID 对外用十进制字符串。

## 3. 命名

| 位置 | 规则 | 例 |
| --- | --- | --- |
| Go 导出名 | PascalCase | `ServiceLedgerEntry` |
| Go 内部变量 | camelCase | `serviceID` |
| JSON 字段 | snake_case | `change_cents` |
| 前端模型 | camelCase | `changeCents` |
| URL 固定段 | 下划线 | `channel_routes` |
| URL 参数段 | camelCase 占位符 | `{serviceId}` |

## 4. 错误

- 业务错误统一 `errs.New(errs.CodeXXX, msg)`，HTTP 层经 `errs.WriteProblem` 输出 `application/problem+json`。
- **禁止**把下游错误包成上游错误码（余额不足不能变成 `BIL_*`）。
- 错误响应**不得**携带成功字段（例如失败时不能有 `summary`）。
- 数据库故障、金额溢出必须冒泡成 5xx，**禁止**回退成零值。

## 5. 测试

每个域必须覆盖四类：
1. 成功路径（含字段映射）
2. 参数校验（越权参数、非法 ID、分页越界）
3. 依赖故障（DB 错误、下游返回错误）
4. 边界（金额溢出、超大 ID、空结果）

实库用例放 `*_integration_test.go`，带 `//go:build integration`，只连隔离测试库。

## 6. 生成物

- `db/gen/**`（sqlc）、`internal/gen/**`（oapi-codegen）**禁止手改**。
- 生成唯一入口：`sqlc generate`、`oapi-codegen -config oapi-codegen.yaml api/openapi.yaml`。
- 生成必须幂等：同一输入连续执行两次结果一致。
- 两个生成器都必须在 `GOTOOLCHAIN=local` 下运行（`oapi-codegen` 内部调 `go fmt`）。

## 7. 迁移

- 财务域迁移**禁止回滚**（`migrate down` 会拒绝）。
- 只增不改：已应用的迁移文件不得修改语句，变更用新迁移。
- 视图与生成物的一致性由实库用例保证。
