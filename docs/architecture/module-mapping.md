---
status: current
updated: 2026-11-29
owner: backend-platform
---

# PHP 模块 → Go 模块映射

> **2026-11-28 复核**：本表下方多处「未开始」已过时（sms / referral /
> provisioning 均已有实现）。端点级实测见
> [migration-audit-2026-11-28.md](../planning/migration-audit-2026-11-28.md)。

## 总览

| Laravel (`old_backend/app/Services/`) | Go (`backend/internal/`) | 状态 |
| --- | --- | --- |
| `Auth/` | `identity` | 🔄 部分（登录/资料/改密/验证码/API Key 已迁） |
| `User/` | `identity` | 🔄 部分（管理端聚合详情未迁） |
| `Verification/` | `identity` + `verification` | 🔄 部分（Go 是会话模型，前端待重做） |
| `Finance/` | `finance` | 🔄 部分（余额/流水/调账/对账/退款已迁） |
| `Order/` | `billing` | 🔄 部分（查询/下单/余额付/第三方网关已迁；退款权益回收未接线） |
| `Pricing/` | `catalog`（部分） | 🔄 部分 |
| `ProductCatalog/` | `catalog` | 🔄 部分（读已迁；运营写操作缺 11 条） |
| `ClientServiceConsole/` | `serviceconsole` + `services` | 🔄 部分（菜单与写操作已迁；监控时序缺） |
| `Provisioning/` | `provisioning` | 🔄 已有域代码与测试，HTTP 未挂 |
| `Sms/` | `sms` | ✅ 48 端点全通（2026-11-23） |
| `Ticket/` | `ticket` | 🔄 部分（核心已迁；service-options/撤回缺） |
| `Notification/` | `notification` | 🔄 部分 |
| `Messaging/` | `notification`（部分） | 🔄 部分 |
| `Mail/` | `notification`（部分） | 🔄 部分 |
| `Content/` | `content` | 🔄 部分 |
| `Site/` | `content` + `catalog` | 🔄 部分 |
| `Upstream/` | `upstream` | 🔄 部分 |
| `Referral/` | `referral` + `finance`（提现） | 🔄 部分（`referral_accounts` 已由 000045 建表） |
| `Admin/` | 分散到各域的 `MountAdmin` | 🔄 部分 |
| `Client/` | 分散到各域的 `MountClient` | 🔄 部分 |
| `Integrations/` | `upstream` + `plugin`（插件管理 7/7 端点；升级/扫描为异步受理 + 显式桩执行体，待清单真源裁决） | 🔄 部分 |
| `Automation/` | `platform/schedule` + `schedulequeue`（推测承担，待确认） | ❓ 待核 |
| `System/` | `platform` | 🔄 部分 |

## 关键对照点

### 账务

| PHP | Go | 说明 |
| --- | --- | --- |
| `Services/Finance/` | `internal/finance/` | 余额、台账、批次、退款 |
| `Services/Order/` | `internal/billing/` | 订单、账单、支付 |

**核心差异**：Go 把「账务」与「账单」拆成两个不互相 import 的域，通过 `cmd/adapter/` 桥接。PHP 中二者混在 `Services/Finance/` 与 `Services/Order/`。

### 服务控制台

| PHP | Go | 状态 |
| --- | --- | --- |
| `Services/ClientServiceConsole/`（15 个文件） | `internal/serviceconsole/`（菜单）+ `internal/services/`（控制台数据源） | 菜单与写操作已迁；**监控时序**（`monitor`）与删安全组缺 |

**当前阻塞**：监控需要时间序列（`provisioning_service_runtime_snapshots` 有
`uk_service` 唯一键，只存当前快照），需新表或接上游 metrics API。

### 短信

| PHP | Go |
| --- | --- |
| `Services/Sms/`（23 个文件） | `internal/sms/`（73 条路由，48 spec 端点全通） |

已实现，不再是缺口。剩余 18 条见审计快照（package-skus、signature-blacklists、
smart-check、notification-templates/sms 子域）。

## 未映射（PHP 有、Go 完全没有）

| PHP 模块 | 说明 |
| --- | --- |
| `Services/Automation/` | 待核（可能由 `platform/schedule` + `schedulequeue` 承担） |
| `Services/Integrations/Payments/` | ~~Go 无实现~~ → **2026-11-29 已接入**：易支付（`yipay`，生产唯一实际网关，含微信 `wxpay` 通道）的下单/查询/回调验签/充值/混付，见 `cmd/adapter/yipay_client.go` |
| `Services/Mail/` | 邮件投递通道 |
| `Services/Messaging/` | 消息通道（部分由 notification 承担） |

## 已废弃（Go 有、PHP 无）

| Go | 说明 |
| --- | --- |
| `internal/platform/*`（16 个包） | Go 特有的平台层：authz/errs/httpx/outbox/obs/ratelimit 等 |
| `internal/provisioning/` | 与 PHP 的 `Provisioning` 对应，已有代码与测试，HTTP 未挂 |

## 使用方法

迁移某模块时：

1. 在本表找到对应的 PHP 模块
2. 读 `old_backend/app/Http/Controllers/` 找控制器
3. 读 `old_backend/app/Services/<模块>/` 找业务逻辑
4. 按 [migration-plan.md](../planning/migration-plan.md) 的等价性验证流程实现

<!-- TODO: 待人工确认：各 PHP 控制器与 Go handler 的逐条对应关系（当前只到域级别） -->
