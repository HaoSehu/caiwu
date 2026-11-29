---
status: current
updated: 2026-11-22
owner: docs-governance
---

# 数据库规范

MySQL 8.0 · 121 张表 · 34 个迁移文件（`backend/db/migrations/`）

## 分层

| 层 | 允许 | 禁止 |
| --- | --- | --- |
| `internal/<domain>/http.go` | 调用服务 | **写 SQL** |
| `internal/<domain>/*.go` | 领域规则 | 依赖 `database/sql` |
| `cmd/adapter/*.go` | sqlc 查询、事务、行锁 | 业务判断 |
| `db/queries/**/*.sql` | SQL 声明 | Go 代码 |

**核心原则**：handler 永不写 SQL，所有查询经 sqlc 生成。

## 迁移

```powershell
npm run migrate:api   # go -C reconstruction run ./cmd/etl migrate up --dir db/migrations
```

**硬规则**
- **只增不改**：已应用的迁移文件不得修改语句，变更用新迁移
- 财务域迁移**禁止回滚**（`migrate down` 会拒绝）
- 迁移文件命名：`NNNNNN_<域>.<up|down>.sql`
- 当前最新：`000033_finance_service_ledger`

## 字段约定

| 类型 | 规范 |
| --- | --- |
| 主键 | `id BIGINT UNSIGNED AUTO_INCREMENT` |
| 金额 | `BIGINT`（分），**禁止** `DECIMAL` 经 `float64` |
| 时间 | `DATETIME(3)`，Go 侧 `time.Time`（UTC） |
| 布尔 | `TINYINT(1)` |
| 枚举 | `VARCHAR` + `CHECK` 约束 |
| 外键 | 跨域**不建 FK**，只存 ID（域隔离） |

## 索引

- 外键列必须有索引
- 列表查询的过滤列 + 排序列建复合索引
- 唯一约束用 `UNIQUE KEY`，不靠应用层判重
- 索引命名：`idx_<表>_<列>` / `uk_<表>_<列>`

## 查询

- 金额聚合必须 `CAST(... AS CHAR)` 返回文本，Go 侧再转 `int64`
- 分页必须有 `LIMIT`，参数化
- 需要行锁：`SELECT ... FOR UPDATE`，且在事务内
- 视图用 `CREATE SQL SECURITY INVOKER`

## 测试

- 仓储方法：`sqlmock` 断言 SQL 文本 + 参数顺序 + 扫描目标
- 真实 SQL 语义（视图、JOIN、约束）：`//go:build integration` 实库用例
- 错误路径：DB 故障不得返回零值

## 实库测试

只用**隔离实例**（独立 datadir、回环地址、单独端口、独立测试库）。不连业务库，不读 Laravel `.env`。

```powershell
$env:DB_HOST="127.0.0.1"; $env:DB_PORT="13306"
$env:DB_USER="..."; $env:DB_PASSWORD="..."; $env:DB_NAME="..."
$env:CAIWU_TEST_DSN="user:pass@tcp(127.0.0.1:13306)/test_db?parseTime=true&loc=UTC"
```
