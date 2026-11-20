# 数据库迁移

## 目录约定

```
db/
├── migrations/          # 迁移文件（唯一真源）
│   ├── 000001_init_finance.up.sql
│   ├── 000001_init_finance.down.sql
│   ├── 000002_finance_idempotency.up.sql
│   └── 000002_finance_idempotency.down.sql
├── queries/             # sqlc 查询定义
│   └── finance/accounts.sql
└── gen/                 # sqlc 生成物（勿手改）
```

**命名规则**：`000<序号>_<域>_<描述>.{up,down}.sql`

- 序号三位，从 001 开始，**只增不改**
- 已提交的迁移**永不修改**（改了会导致已部署环境与实际 schema 不一致）
- 每个 up 必须有对应的 down

## 迁移编号分配

| 编号 | 域 | 文件 |
| --- | --- | --- |
| 001 | finance | `init_finance` |
| 002 | finance | `finance_idempotency`（退款幂等键 + 批次来源唯一） |
| 010–022 | 其它 13 域 | 见 `docs/TABLE-MAP.md` |

## 执行方式

### 测试库（推荐）

```bash
DB_HOST=127.0.0.1 DB_USER=xxx DB_PASSWORD=xxx \
  go run ./ops/scripts/cmd/init-test-db -db idc_test -drop-first
```

该命令会：建库 → 跑全部 up 迁移 → **校验关键唯一索引** → 输出表数。
任一环节失败即退出非 0。

**安全闸**（内置，不可绕过）：
1. 库名必须含 `_test`
2. `DB_HOST` 必须是 `127.0.0.1` / `localhost` / `::1`
3. 系统库（`mysql` / `information_schema` / `performance_schema` / `sys`）一律拒绝

### 开发库

开发库（`idc`）的迁移建议走部署流程，不要用测试库脚本
——`init-test-db` 会拒绝不含 `_test` 的库名，这是刻意的。

### 回滚

```bash
# 手工按逆序执行 .down.sql
# 或（未来）用 golang-migrate
```

`000002` 的回滚会**重新打开**重复退款与重复批次的窗口，
只在确认要退回旧行为时执行。

## 关键约束（迁移必须保证）

| 约束 | 位置 | 为什么 |
| --- | --- | --- |
| `finance_refunds.uk_user_idem` = `UNIQUE(user_id, idempotency_key)` | 000002 | 并发提交同一账单的退款必须被 DB 拒绝，否则**重复退款** |
| `finance_funding_lots.uk_entry` = `UNIQUE(entry_id)` | 000002 | 一个入账台账行只能产生一个批次，否则 `Σ剩余 ≠ 余额` |
| `ck_ledger_account_by_type` | 000001 | cash 行必须有 account_id；非 cash 必须为 NULL |
| `ck_referral_nonneg` | 000001 | 推荐账户四列不得为负 |

**迁移不静默去重**：若存量数据违反新约束，迁移会失败。
这是期望行为——宁可暴露数据问题，也不要带着未知偏差上线。
迁移前先跑预检 SQL（见各迁移文件的注释）。

## 为什么不写触发器

旧库实测（2026-11-16）：本机 DB 用户**无 SUPER 权限**，创建触发器失败
（MySQL error 1419）。因此 append-only 的强制改由**应用层接口约束**
（`LedgerRepository` 只暴露 `Insert`）+ 定期审计脚本保证，详见 000001 的注释。

## 与 sqlc 的关系

`sqlc.yaml` 从 `db/migrations` 读取 schema，从 `db/queries` 读取查询。
改了迁移后必须重新生成：

```bash
GOSUMDB=sum.golang.org sqlc generate
```

生成物在 `db/gen/`，**不要手改**——下次生成会覆盖。
