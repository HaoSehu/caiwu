---
status: current
updated: 2026-11-22
owner: backend-platform
---

# PHP 模块 → Go 模块映射

## 总览

| Laravel (`old_backend/app/Services/`) | Go (`backend/internal/`) | 状态 |
| --- | --- | --- |
| `Auth/` | `identity` | 🔄 部分（登录/资料/改密已迁） |
| `User/` | `identity` | 🔄 部分 |
| `Verification/` | `identity`（未实现） | ⬜ 未开始 |
| `Finance/` | `finance` | 🔄 部分（余额/流水已迁；调账/对账未迁） |
| `Order/` | `billing` | 🔄 部分（查询已迁；下单未迁） |
| `Pricing/` | `catalog`（部分） | ⬜ 未开始 |
| `ProductCatalog/` | `catalog` | 🔄 部分（站点产品已迁） |
| `ClientServiceConsole/` | `serviceconsole` | 🔄 部分（菜单已迁） |
| `Provisioning/` | `provisioning` | ⬜ **有域代码，无 HTTP 层** |
| `Sms/` | （无） | ⬜ **未开始** |
| `Ticket/` | `ticket` | 🔄 部分（核心已迁） |
| `Notification/` | `notification` | 🔄 部分 |
| `Messaging/` | `notification`（部分） | ⬜ 未开始 |
| `Mail/` | `notification`（部分） | ⬜ 未开始 |
| `Content/` | `content` | 🔄 部分 |
| `Site/` | `content` + `catalog` | 🔄 部分 |
| `Upstream/` | `upstream` | 🔄 部分 |
| `Referral/` | （无） | ⬜ 未开始 |
| `Admin/` | 分散到各域的 `MountAdmin` | 🔄 部分 |
| `Client/` | 分散到各域的 `MountClient` | 🔄 部分 |
| `Integrations/` | `upstream` + `plugin`（插件管理 7/7 端点；升级/扫描为异步受理 + 显式桩执行体，待清单真源裁决） | 🔄 部分 |
| `Automation/` | （无） | ⬜ 未开始 |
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
| `Services/ClientServiceConsole/`（15 个文件） | `internal/serviceconsole/`（6 个文件） | 菜单已迁，控制台数据源未迁 |

**当前阻塞**：控制台的详情/监控/安全组/操作日志在 Go 侧**无实现**。

### 短信

| PHP | Go |
| --- | --- |
| `Services/Sms/`（23 个文件） | **无** |

47 个 OpenAPI 端点、13 张表已就绪，Go 侧零代码。

## 未映射（PHP 有、Go 完全没有）

| PHP 模块 | 说明 |
| --- | --- |
| `Services/Sms/` | 短信全域 |
| `Services/Referral/` | 返利 |
| `Services/Automation/` | 自动化任务 |
| `Services/Integrations/` | 部分（插件注册表/配置/启停/运行日志/升级受理/扫描受理已迁；升级与扫描的执行体待「清单真源」架构裁决，当前固定失败并写明原因；凭据写入未迁） |
| `Services/Mail/` | 邮件 |
| `Services/Messaging/` | 消息 |

## 已废弃（Go 有、PHP 无）

| Go | 说明 |
| --- | --- |
| `internal/platform/*`（16 个包） | Go 特有的平台层：authz/errs/httpx/outbox/obs/ratelimit 等 |
| `internal/provisioning/` | 与 PHP 的 `Provisioning` 对应，但尚无 HTTP |

## 使用方法

迁移某模块时：

1. 在本表找到对应的 PHP 模块
2. 读 `old_backend/app/Http/Controllers/` 找控制器
3. 读 `old_backend/app/Services/<模块>/` 找业务逻辑
4. 按 [migration-plan.md](../planning/migration-plan.md) 的等价性验证流程实现

<!-- TODO: 待人工确认：各 PHP 控制器与 Go handler 的逐条对应关系（当前只到域级别） -->
