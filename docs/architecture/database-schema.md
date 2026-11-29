---
status: current
updated: 2026-11-28
owner: backend-platform
---

# 数据库表结构

**真源**：[`backend/db/README.md`](../../backend/db/README.md)（迁移文件在 `backend/db/migrations/`，
共 **34 个 up 迁移**）

MySQL 8.0 · **121 张表**（旧库 111 张；按后缀匹配后仅
`finance_ledger_account_type_normalizations` 一张留证表未建，见
[审计快照](../planning/migration-audit-2026-11-28.md)）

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
| `finance_deduct_refs` | 余额扣款回补凭据（两态 committed；跨实例幂等，C-3） |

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

### identity（14 张）

`identity_users`、`identity_user_accounts`、`identity_admin_users`、`identity_roles`、`identity_admin_user_roles`、`identity_member_levels`、`identity_member_level_group_discounts`、`identity_verification_histories`、`identity_admin_login_logs`、`identity_user_notifications`、`identity_api_keys`（000034）、`identity_verification_challenges`（000035）、`identity_verification_sessions`（000035）、`identity_api_call_logs`（000037）

**联系方式唯一性（000047，认证红队 高-1）**

`identity_users` 新增两个 **STORED 生成列 + 唯一索引**，堵住「并发改绑同一号码 → 账号接管」：

| 列 / 索引 | 定义 | 作用 |
| --- | --- | --- |
| `phone_unique` → `uk_phone_unique` | `CASE WHEN deleted_at IS NULL THEN phone ELSE NULL END` | 活跃账号之间手机号唯一；已删行不参与 |
| `email_unique` → `uk_email_unique` | 同上（email） | 同上 |

原设计（000014 注释）称「冲突检测由应用层加锁完成」，但应用层只锁了改绑者自己那一行
（`LockClientUser WHERE id = ? FOR UPDATE`），目标号码所在行未加锁 —— 两个用户并发改绑同一号码
可双双通过 `CountClientUsersByPhone`，之后验证码登录按 `ORDER BY id ASC LIMIT 1` 取行会路由到
先注册的账号。现在由数据库唯一键兜底，适配器把 1062 按冲突键名翻译成
`ErrPhoneTaken`/`ErrEmailTaken`，服务层与外层预检一致返回 422。

迁移同时做了存量归一：空串 → NULL；真实重复号码/邮箱保留**最早注册**（`MIN(id)`，与验证码登录
取行的顺序一致）的一台，其余置 NULL 并需运营人工补绑 —— **不自动合并账号**（涉及余额、
订单、实名归属）。**被改动的原值先写入 `identity_contact_dedup_archive`**（迁移新建，
不参与业务、无外键，纯审计用途），因此数据修正可追溯、可手工回填；回滚只撤索引与生成列，
不删归档表。迁移的 DDL 段采用 `information_schema` 探测 + 动态 SQL（与 000002 同模式），
force 后重跑不会因 1060/1091 再次卡住数据库。

**双因素相关列（`identity_admin_users`，000014 建表，**无需新迁移**）**

| 列 | 类型 | 语义 |
| --- | --- | --- |
| `mfa_secret_encrypted` | `VARCHAR(512) NULL` | TOTP 密钥的 **Laravel `Crypt` 信封密文**（`adapter.LaravelCryptCipher` 加密，`apauth.CryptDecrypter` 同口径可解）。NULL = 未绑定 |
| `mfa_enabled_at` | `DATETIME(3) NULL` | 启用时刻。**NULL 是「未启用」的唯一判据**（`MFAEnabled` 由它派生）；绑定写库时以 `mfa_enabled_at IS NULL` 作 CAS 条件 |
| `mfa_recovery_codes` | `JSON NULL` | 8 条 bcrypt 哈希的字符串数组；明文只在 enable 响应里出现一次。消费必须「事务 + `SELECT … FOR UPDATE` + 锁内重读数组」 |

**审计落点**：MFA 绑定/解绑与代登录的签发/兑换写 `platform_activity_logs`
（000041），`module='identity'`，`description` 过 `platform/audit.Redact`。
`identity_admin_login_logs.failure_reason` 新增取值 `mfa_invalid`
（列宽 `VARCHAR(32)`，无需迁移）。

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
| referral | `referral_referral_rewards`、`referral_referral_withdrawals`、`referral_referral_account_logs`、`referral_accounts`（000045 补建） |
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
- `plugin_*`（4 张）

`referral_*` 三张表已由 `internal/referral` 提供**只读**仓储
（`cmd/adapter/referral_read.go`，覆盖奖励/流水/提现列表与 admin 全站概览）。
写路径（提现申请、管理端审核）仍未实现。

### referral 域的表（`referral_accounts` 已于 000045 补建）

`referral_accounts`（推荐账户余额真源：frozen/available/pending_withdrawal/withdrawn
四列 + version）在 `db/migrations/` **全目录零命中**。
`000021_referral.up.sql:38-42` 的文件头已明确记录该缺口待裁决后单独补迁移。

影响：

| 端点 | 状态 |
| --- | --- |
| `GET /client/referral/overview` | **已实现**：`referral.Service.MemberOverview` + `cmd/adapter/referral_member_overview.go` |
| `POST /client/referral/withdrawals` | **已实现**：事务内「搬余额（finance 行锁）→ 建单」，见 `internal/referral/withdrawal_create.go` |
| `GET /admin/referral/overview` | **已实现**（全站聚合不依赖该表，见下） |
| `GET /admin/referral_withdrawals` | **已实现（只读）**：`db/queries/finance/referral_withdrawals.sql` + `internal/finance/referral_withdrawal.go`。路由由 `finance.Handler.MountAdminReferralWithdrawals` 提供，尚待协调者并入 `cmd/api/routes.go` |
| `POST /admin/referral_withdrawals/{id}/payment_confirmations` | **已实现（不动余额）**：`db/queries/finance/referral_withdrawal_actions.sql` + `internal/finance/referral_withdrawal_action.go`。审核通过时资金已从 `pending_withdrawal` 记入 `withdrawn`，确认动作只回填凭证并把状态 approved → paid，因此不依赖本表 |
| `POST /admin/referral_withdrawals/{id}/{approve,reject,payment_failures}` | 未实现（三者都要改本表四列，属独立批次；表与承载接口已就绪） |

`admin` 概览的四个余额字段用等价推导，不依赖 `referral_accounts`：

```
frozen_cents        = Σ 奖励(status=0)
pending_withdrawal  = Σ 提现(status ∈ {0,1})
withdrawn_cents     = Σ 提现(status=3)
available_cents     = max(0, Σ 奖励(status=1) − pending_withdrawal − withdrawn)
```

补 `000043_referral_accounts` 后，会员概览与提现写入可直接解阻。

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
