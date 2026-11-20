# 批次 finance-ops-http

**状态**：TODO
**建立**：2026-11-21
**上一批**：（无，本卡是执行卡体系的首批）

## 1. 目标

补齐 `admin/finance` 剩余 4 个未实现端点的 HTTP 层，使财务域在 spec 里达到 100% `x-implemented: true`（`manual_adjustments` 除外，见第 5 节阻塞）。

## 2. 范围（白名单，超出即停）

允许修改：

- `backend/internal/finance/stuck_payment.go`（新建）
- `backend/internal/finance/stuck_payment_test.go`（新建）
- `backend/internal/finance/report_new_customer.go`（新建）
- `backend/internal/finance/report_new_customer_test.go`（新建）
- `backend/cmd/adapter/finance_stuck_payment.go`（新建）
- `backend/cmd/adapter/finance_stuck_payment_test.go`（新建）
- `backend/db/queries/finance/stuck_payment.sql`（新建）
- `backend/db/migrations/000040_finance_pending_restores.{up,down}.sql`（新建）
- `backend/internal/finance/http.go`（仅在 `MountAdmin` 内追加两行路由）

禁止修改：`cmd/api/routes.go`、`internal/gen/**`、`db/gen/**`（由协调者统一收口）、其它域、`old_backend/**`。

## 3. 端点清单与数据来源

| 端点 | 数据来源 | 可实现 |
| --- | --- | --- |
| `GET /admin/finance/stuck_payments` | 新表 `finance_pending_restores` | ✅ |
| `POST /admin/finance/stuck_payments/{id}/replay` | 同上 + `MixPaymentService.ReplayPending` 语义 | ✅ |
| `GET /admin/finance/reports/new_customer_daily` | `identity_users.created_at` 按日聚合 | ✅ |
| `POST /admin/finance/accounts/{id}/manual_adjustments` | `finance_operations` + `LedgerService` | ⚠️ **BLOCKED** |

## 4. 关键约束

- **金额一律 int64 分**，SQL 聚合用 `CAST(... AS CHAR)` 避免 DECIMAL 经 float64
- **重放必须幂等**：同一 `(pending_id, Idempotency-Key)` 重复提交返回首次结果，不重复回补
- **重放只走已有入账通道**：`AccountService.ApplyDeltaWithLock` + `LedgerService.Write` + `LotService.CreateLot`，不得新写一套加钱逻辑
- **手工调账是高危操作**：必须在同事务内完成「余额变动 + 台账 + 批次 + 审计」，缺一不可
- 管理端身份只来自 claims，`operator_id` 从 claims 取

## 5. 阻塞：manual_adjustments

**状态**：BLOCKED

**原因**：该端点要求「调账前必须写审计 + 审批记录」，spec 描述里提到「审批单号」。当前 Go 侧：
- `catalog_approval_requests` 是**商品**审批，语义不匹配；
- 没有专门的财务调账审批表；
- 强行复用会混淆两类审批的审计口径。

**解除条件**（满足任一）：
1. 产品确认「财务调账不需要审批单，只需审计日志」→ 用 `finance_operations` + `platform_audit_logs` 实现；
2. 新增 `finance_adjustment_requests` 表并定义审批流；
3. spec 修订该端点，去掉审批要求。

在解除前，该端点保持 `x-implemented: false`，调用返回 404。

## 6. 验证命令

```powershell
cd E:\caiwu\backend
$env:GOTOOLCHAIN="local"
$GO = "C:\Users\cerbo\go\pkg\mod\golang.org\toolchain@v0.0.1-go1.26.11.windows-amd64\bin\go.exe"
& $GO build ./...
& $GO vet ./...
& $GO test -count=1 ./internal/finance/ ./cmd/adapter/
& $GO run ./cmd/spectest
```

实库验证（隔离实例，端口 13306）：

```powershell
$env:DB_HOST="127.0.0.1"; $env:DB_PORT="13306"
$env:DB_USER="caiwu_it"; $env:DB_PASSWORD="caiwu_it_pw"; $env:DB_NAME="caiwu_go_it"
& $GO run ./cmd/etl migrate up --dir db/migrations
```

## 7. 验收标准

- [ ] 3 个可实现端点返回 200，且有四类测试（成功/校验/故障/边界）
- [ ] 重放幂等有测试证明：同 key 两次调用只回补一次
- [ ] 新表迁移在隔离库通过，CHECK 约束（金额>0、状态闭集）实测生效
- [ ] `spectest` 通过（新增 3 条路由）
- [ ] `go build/vet/test` 全绿
- [ ] 两份冷启动审查报告落盘

## 8. 已知风险

- **重放会真实加钱**：`ReplayPending` 调用 `Restore`，若 ref 已被认领会报错。测试必须覆盖「重复重放不重复加钱」。
- **日报表口径**：`new_customer_daily` 的「新客户」定义需确认是「注册」还是「首单」。本卡按 spec 取「注册时间」。
