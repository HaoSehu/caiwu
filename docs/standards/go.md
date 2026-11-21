---
status: current
updated: 2026-11-22
owner: docs-governance
---

# Go 开发规范

版本以 `backend/go.mod` 为准：**Go 1.26.11**。只用该版本及以下特性。

## 分层

```
cmd/api/          装配：依赖注入 + 路由表
cmd/adapter/      域间桥接 + 持久化实现（sqlc → 域仓储接口）
internal/<domain>/
  model.go        纯数据与不变量，无 I/O
  <use-case>.go   用例服务，构造期注入依赖，全部 fail-closed
  http.go         仅传输层
```

**硬规则**
- 域之间不互相 `import`，跨域经 `cmd/adapter` 桥接
- `http.go` 不写 SQL、不算账务规则
- 服务构造函数校验全部依赖非 nil，缺依赖启动期崩溃，不做运行时降级

## 错误处理

```go
// 正确：包装保留错误链
return fmt.Errorf("读取账单失败: %w", err)

// 错误：吞掉
_ = doSomething()

// 错误：丢失错误链
return errors.New("读取账单失败")
```

- 判定用 `errors.Is` / `errors.As`，不用字符串比较
- 业务错误统一 `errs.New(errs.CodeXXX, msg)`，HTTP 层经 `errs.WriteProblem` 输出 `problem+json`
- **禁止**把下游错误包成上游错误码（余额不足不能变成 `BIL_*`）

## context

- `context.Context` 必须是函数第一个参数
- 不得把 ctx 存进 struct
- 事务追踪经 `TxContext`（`cmd/adapter/txscope.go`），不用全局变量
- 需要行锁的查询必须在事务内

## 并发

- goroutine 必须有明确退出路径（ctx 取消、channel 关闭、`errgroup`）
- 共享 map 必须加锁或用 `sync.Map`
- 禁止在循环里 `defer`

## 测试

每个域必须覆盖四类：

| 类型 | 内容 |
| --- | --- |
| 成功路径 | 含字段映射 |
| 参数校验 | 越权参数、非法 ID、分页越界 |
| 依赖故障 | DB 错误、下游错误 |
| 边界 | 金额溢出、超大 ID、空结果 |

- 实库用例带 `//go:build integration`，只连隔离测试库
- 仓储方法至少一条 `sqlmock` 测试，断言 SQL 文本 + 参数顺序 + 扫描目标

## 生成物

```powershell
sqlc generate
oapi-codegen -config oapi-codegen.yaml api/openapi.yaml
```

- `db/gen/**`、`internal/gen/**` **禁止手改**
- 生成必须幂等：连续执行两次结果一致
- 两个生成器都需 `GOTOOLCHAIN=local`（`oapi-codegen` 内部调 `go fmt`）

## 金额与 ID

- 金额一律 `int64`，单位**分**
- ID 内部 `uint64`，对外 `string`
- SQL 返回的 `DECIMAL` 必须经 `CAST(... AS CHAR)` 转文本再解析，禁止经 `float64`
