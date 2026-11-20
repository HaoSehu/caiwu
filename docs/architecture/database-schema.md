# 数据库表结构

**真源**：[`backend/db/migrations/`](../../backend/db/migrations/)（33 个迁移文件）

MySQL 8.0 · **92 张表**

## 按域分组

### finance（资金核心，9 张）

| 表 | 职责 |
| --- | --- |
| `finance_accounts` | 账户（余额、版本号用于 CAS） |
| `finance_ledger_entries` | **台账（append-only）**，所有余额变动的唯一记录 |
| `finance_funding_lots` | 资金批次（FIFO 消费来源） |
| `finance_consumptions` | 消费映射（出账台账 → 批次） |
| `finance_operations` | 资金操作记录 |
| `finance_refunds` | 退款单（`invoice_id` 关联账单） |
| `finance_refund_allocations` | 退款分摊（来源证据） |
| `finance_refund_allocations_orphans` | 孤儿分摊（迁移期归档） |
| `finance_reconciliation_diffs` | 对账差异 |

**核心不变量**：`Σ finance_funding_lots.remaining_cents = finance_accounts.available_cents`

### billing（8 张）

| 表 | 职责 |
| --- | --- |
| `billing_invoices` | **账单（资金域真源）** |
| `billing_invoice_items` | 账单明细（FK → invoices） |
| `billing_orders` | 订单（下单快照） |
| `billing_payments` | 第三方支付记录 |
| `billing_payment_callbacks` | 支付回调审计 |
| `billing_recharge_records` | 充值记录 |
| `billing_coupons` / `billing_user_coupons` / `billing_coupon_campaigns` | 优惠券 |

**关键字段**：`billing_invoices.service_id`（关联服务，用于服务流水）、`payable_cents`、`paid_cents`

### identity（10 张）

`identity_users`、`identity_user_accounts`、`identity_admin_users`、`identity_roles`、`identity_admin_user_roles`、`identity_member_levels`、`identity_member_level_group_discounts`、`identity_verification_histories`、`identity_admin_login_logs`、`identity_user_notifications`

### catalog（14 张）

产品与三级分组：`catalog_products`、`catalog_product_groups`（+ first/second/third）、`catalog_product_types`、`catalog_product_releases`、`catalog_services`（**服务实例**）、`catalog_service_upstream_bindings` 等。

### ticket（2 张）

`tickets`、`ticket_replies`

### notification（8 张）

`notification_messages`、`notification_message_deliveries`、`notification_message_delivery_attempts`、`notification_message_delivery_attempt_logs`、`notification_message_scene_templates`、`notification_notification_templates`、`notification_message_configurations`、`notification_notice_reads`

### content（3 张）

`content_articles`、`content_categories`、`content_media_files`

### sms（13 张，**未实现任何 Go 代码**）

`sms_accounts`、`sms_signatures`、`sms_templates`、`sms_provider_templates`、`sms_package_skus`、`sms_resource_packs`、`sms_pack_transactions`、`sms_payg_charges`、`sms_pricing_rules`、`sms_channels`、`sms_channel_routes`、`sms_guard_events`、`sms_anomaly_events`

### 其他

| 域 | 表 |
| --- | --- |
| platform | `platform_outbox`、`platform_audit_logs`、`platform_secrets`、`platform_archive_*` |
| provisioning | `provisioning_service_provision_attempts`、`*_runtime_snapshots`、`*_connection_snapshots` |
| serviceconsole | `serviceconsole_customer_menu_profiles` |
| upstream | `upstream_suppliers`、`upstream_supplier_plugin_bindings` |
| referral | `referral_referral_rewards`、`referral_referral_withdrawals`、`referral_referral_account_logs` |
| marketing | `marketing_promotion_ambassadors`、`marketing_release_events`、`marketing_release_rollouts` |
| plugin | `plugin_integration_plugins`、`*_configs`、`*_bindings`、`*_runtime_logs` |

## 视图

| 视图 | 用途 |
| --- | --- |
| `finance_service_ledger` | 服务维度流水（迁移 000033） |

视图逻辑见 [../standards/database.md](../standards/database.md) 与 [data-flow.md](data-flow.md)。

## 字段约定

| 类型 | 规范 |
| --- | --- |
| 主键 | `BIGINT UNSIGNED AUTO_INCREMENT` |
| 金额 | `BIGINT`（**分**） |
| 时间 | `DATETIME(3)` |
| 跨域引用 | 只存 ID，**不建 FK** |

## 迁移列表

`000001` – `000033`。关键迁移：

| 版本 | 内容 |
| --- | --- |
| `000001_init_finance` | 财务域基础表 |
| `000010_billing` | 账单、订单、支付 |
| `000033_finance_service_ledger` | 服务流水视图 |

**财务域迁移禁止回滚**（`migrate down` 会拒绝）。

## 未实现的表

以下域有表但**无任何 Go 代码**：

- `sms_*`（13 张）
- `marketing_*`（3 张）
- `referral_*`（3 张）
- `plugin_*`（4 张）

<!-- TODO: 待人工确认：各表的索引设计是否需要单独文档 -->

## 与 Laravel 真实库的差异（2026-11-21 核对）

权威来源：[`old_backend/database/schema/mysql-schema.sql`](../../old_backend/database/schema/mysql-schema.sql)
（baseline-meta 记录：111 张表 / 324 个迁移）。

**Go 侧原 92 张，真实库 111 张。** 已补 12 张业务表（000034/000037/000038/000039），
剩 1 张 `verification_challenges` 待补。7 张框架内置无需迁移。

### 框架内置（7，无需迁移）

`migrations`、`sessions`、`password_reset_tokens`、`personal_access_tokens`、
`failed_jobs`、`jobs`、`settings` —— Laravel 运行时表，Go 用别的机制替代。

### 业务必须迁移（12）

| 表 | 归属 | 影响 |
| --- | --- | --- |
| `api_keys` | identity | 会员 API 密钥（000034 已补） |
| `api_call_logs` | identity | 密钥调用日志（000037 已补为 `identity_api_call_logs`） |
| `approval_requests` | catalog | 商品发布审批（000037 已补为 `catalog_approval_requests`） |
| `verification_challenges` | identity | 实名认证挑战（6 个端点） |
| `sms_messages` / `sms_message_recipients` | sms | 短信批次与号码明细（000039 已补） |
| `message_recipients` / `message_logs` | notification | 消息收件人与投递日志（000039 已补为 `notification_*`） |
| `marketing_product_groups` | marketing | 营销分组本体（000037 已补）；明细表在 Go 侧名为 `catalog_product_group_items` |
| `system_installation` / `system_upgrade_runs` | system | 安装与升级记录（000038 已补） |

### 审计/日志类（6）

`activity_logs`、`automation_logs`、`gateway_logs`、`schedule_run_logs`、
`schedule_task_runs`、`schedule_ticks` —— 需评估是并入 `platform_audit_logs`
还是独立建表。

### 财务迁移期（1）

`finance_ledger_account_type_normalizations` —— 迁移期归一化台账，
见 [[caiwu-ledger-527-normalization]] 的 527 行归一化问题。

<!-- TODO: 待人工确认：审计/日志类 6 张表是否并入 platform_audit_logs -->
