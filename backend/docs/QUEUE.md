# 重构队列

> 每次只取**第一条** `TODO` 或 `DOING` 推进。`PASS` 必须同时具备
> 命令回执 + 两份冷启动审查 + 只读复验，缺一不算。

## 状态图例

| 状态 | 含义 |
| --- | --- |
| `TODO` | 排期中 |
| `DOING` | 进行中 |
| `REVIEW` | 代码完成，待双审 |
| `PASS` | 已验收（三项齐全） |
| `BLOCKED` | 外部条件未满足，已记录解除条件 |

## 队列

| # | 批次 | 状态 | 说明 |
| --- | --- | --- | --- |
| 1 | finance-ops-http | `REVIEW` | 滞留支付 + 新客户日报已实现；见 [执行卡](tasks/finance-ops-http.receipt.md)；`manual_adjustments` `BLOCKED` |
| 2 | billing-mixpay-http | `BLOCKED` | 混付 HTTP 已实现；本次补齐 `MixGatewayBridge` 与 `FinancePendingRestoreStore`。但 `PaymentService` 还需 `PaymentGatewayQuerier`（网关状态查询），Go 侧无实现 → 无法构造真实混付链路 |
| 3 | billing-callback-verifier | `TODO` | 回调验签器目前是显式拒绝桩，需真实网关公钥 |
| 4 | catalog-service-console | `TODO` | 剩余 19 个 `client/services/*` 端点，需上游插件客户端 |
| 5 | sms-domain | `TODO` | 47 个端点，需从零建 `internal/sms` 域 |
| 6 | open-api | `DOING` | 鉴权基础（HMAC 签名/规范串/时间窗）已实现并有 13 条测试；中间件与 23 个端点待做 |
| 7 | client-auth-remaining | `TODO` | 11 个（验证码、改绑、重置密码） |
| 8 | admin-identity-remaining | `TODO` | 9 个 |
| 9 | frontend-cutover | `TODO` | 前端清理旧 `/v2` 调用 |
| 10 | apifox-sync | `TODO` | 更新 Apifox 项目 9019820 |
| 11 | production-simulation | `TODO` | 用重构后数据库做生产模拟运行 |

## 域顺序硬约束

`finance → billing → catalog → …`。**财务域未通过双审不得启动 catalog**。

当前：finance 在 `REVIEW`，因此 `catalog-service-console`（#4）必须等 #1 通过。

## BLOCKED 清单

| 端点 | 解除条件 |
| --- | --- |
| `POST /admin/finance/accounts/{id}/manual_adjustments` | 需 `finance_adjustment_requests` 表 + 审批流，或产品确认免审批 |
| `POST /admin/finance/stuck_payments/{id}/replay` | 需 `MixPaymentService.ReplayPending` 注入到 finance handler（跨域） |
| `GET /client/services/{id}/metrics` | 需时序表或上游 metrics API |
| `GET /client/services/{id}/connection` | 需上游插件客户端 |
| `POST /client/billing/invoices/{id}/payments` 真实链路 | 需 `Precreator`（网关预下单）与 `PaymentGatewayQuerier`（状态查询）实现 |
| `POST /client/webhooks/payments/{gateway}` 真实验签 | 需网关公钥与签名算法 |
