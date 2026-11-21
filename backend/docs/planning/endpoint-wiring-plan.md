# 232 个待接线端点的分批执行计划

**建立**：2026-11-21
**目标**：把 spec 里 232 个 `x-implemented: false` 的端点全部实现。

## 现状盘点

| 项 | 数量 |
| --- | --- |
| spec operation 总数 | 402 |
| 已实现 | 170 |
| **待实现** | **232** |
| 按 scope 分 | admin 150 / client 75 / site 7 |
| 域组数 | 56（合并跨 scope 同名域后） |

清单文件：`docs/pending-by-domain.json`（按域分组，含 operationId）

## 基座盘点（关键）

**好消息**：`backend/db/migrations/` 已有 **103 张表**，覆盖 13 个域包
（billing/catalog/content/finance/identity/notification/provisioning/
serviceconsole/sms/ticket/upstream/platform + tickets）。

**真正缺的表只有 9 张**（旧库有、新库无）：
`settings` / `activity_logs` / `automation_logs` / `gateway_logs` /
`marketing_product_group_items` / `schedule_run_logs` / `schedule_task_runs` /
`schedule_ticks` + 1 张故意不建（`finance_ledger_account_type_normalizations`，
新库已统一口径）。

→ 已在 `000041_platform_and_schedule.up.sql` 补齐（表名加 `platform_` /
`billing_` / `marketing_` 前缀）。

**另有 6 个域旧库也没有**（`log_archives` / `cpu_models` / `payment_gateways` /
`vnc_tickets` / `alerts` / `settings` 的部分子域）——这些是**新设计域**，
需要产品定义表结构后才能做，已标 BLOCKED。

## 批次划分

### 批次 1（87 个，运行中）
| 域 | 数量 |
| --- | --- |
| sms | 43 |
| services | 26 |
| identity | 10 |
| tickets | 8 |

### 批次 2（39 个，运行中）
catalog(8) / coupons(7) / integration_plugins(7) / billing(6) / referral(6) / roles(5)

### 批次 3（39 个，运行中）
database(7) / staff(6) / auth(5) / referral_withdrawals(5) / recharges(4) /
api_keys(4) / log_archives(4) / cpu_models(4)

### 批次 4+（剩余 67 个）
小的单域名：product_groups(3) / product_releases(3) / upstream(3) /
verifications(3) + 约 30 个 1-2 条的域。

## 域之间的冲突避免规则

每个 agent 只允许改：
- `internal/<它的域>/**`
- `cmd/adapter/<域>*_*.go`
- `db/queries/<域>/**`

**统一由协调者做**：
- `cmd/api/routes.go`（接线）
- `api/openapi.yaml`（标 `x-implemented: true`）
- `db/migrations/**`（建表）
- 跨域桥接（`cmd/adapter/` 里跨两个域的适配器）

## 每批完成后的收口步骤

1. `sqlc generate`（agent 写了新查询就要重新生成）
2. 在 `apiRoutes` 补路由条目
3. 在 `buildHandlers` 构造 handler 并挂载
4. `probeCovered` 同步加 Mount
5. 把 spec 的 `x-implemented` 改 true
6. `go build ./... && go vet ./... && go test ./... && go run ./cmd/spectest`
7. 更新 QUEUE / RUNLOG

## 已知阻塞（不做）

| 项 | 原因 |
| --- | --- |
| `client/services/{id}/metrics` | 需时序表 |
| `client/services/{id}/connection` | 需上游插件客户端 |
| `open/*` 剩余 25 条 | 需各域只读投影（账单 2 条已完成） |
| `billing` 混付真实链路 | 需网关预下单 + 状态查询 |
| `webhooks/payments` 真实验签 | 需网关公钥 |
