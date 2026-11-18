---
status: draft-for-review
updated: 2026-11-16
owner: Claude Code 会话（编排 + 执行）
phase: P1
---

# MIGRATION-MAP — 旧表 → 新模型映射

> **覆盖范围**：112 张表（`docs/DATABASE.md` 的 111 张 + live 库独有的 `sms_signature_blacklists`）。
> 真源口径：live 库实测（P0 `ASSUMPTIONS.md` A-02），非文档记载。
>
> **本文只做映射设计，不写迁移脚本**（P5 才落地 ETL）。
> **红线**：任何旧表的数据不得静默丢弃、截断或类型降级；「丢弃」必须有明确理由并留档。

---

## 0. 全局处置分类

| 处置 | 含义 | 表数（实测） |
| --- | --- | --- |
| **迁移（MIGRATE）** | 数据结构与数据都迁到新模型 | **89** |
| **迁移+标记（MIGRATE+标记）** | 迁但加来源标记（如 `legacy_manual_mark`） | **1**（`refunds`） |
| **重构（REDESIGN）** | 数据迁，但表结构重新设计（拆表/合表/改语义） | **4** |
| **归档（ARCHIVE）** | 迁到冷存储，在线库不再保留（超保留期） | **11** |
| **丢弃（DROP-WITH-LOG）** | 不迁，但**必须**在 ETL 报告中列出表名+行数+理由 | **4** |
| **框架表（DROP）** | 框架内部表，新架构不需要 | **3**（`migrations`/`jobs`/`failed_jobs`） |
| **合计** | | **112** |

> **计数口径（P1 审查 MAJOR 修正）**：原文档写「约 78/18/6/10」是估算，与实测不符。上表为逐表清点的实测值，合计 112。

> **判定原则**：
> - 业务数据 → 迁移或重构
> - 框架内部表（`migrations`/`jobs`/`failed_jobs`/`sessions`/`password_reset_tokens`/`personal_access_tokens`）→ 丢弃（新系统用 golang-migrate + Asynq + JWT）
> - 超保留期日志 → 归档
> - 「功能已移除但仍有数据」→ **迁移并保留**（不得因功能移除而丢数据）

---

## 1. `finance` 域（9 表 + 1 归一表）

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `finance_accounts` | 420 | **MIGRATE** | `finance.accounts` | 金额 `DECIMAL(12,2)` → `BIGINT` 分（**字符串定点解析，禁 float**）；`version` 保留；`currency` 默认 `CNY` |
| `finance_ledger_entries` | 733 | **MIGRATE** | `finance.ledger_entries` | `change_amount`/`balance_after` → 分；`entry_no` 保留；**append-only，不重算 `balance_after`**（旧 `finance:rebuild` 规则 2） |
| `finance_funding_lots` | 91 | **MIGRATE** | `finance.funding_lots` | `amount`/`remaining_amount` → 分；`data_quality` 保留（`normal`/`legacy_restore` 等） |
| `finance_consumptions` | 128 | **MIGRATE** | `finance.consumptions` | `amount`/`restored_amount`/`refunded_amount` → 分；保留 `lot_id`/`entry_id` 关联 |
| `finance_operations` | 2 | **MIGRATE** | `finance.operations` | `ack_pending` 行**必须原样迁移**（P0 B-1：新系统需能核销） |
| `finance_reconciliation_diffs` | 7 | **MIGRATE** | `finance.reconciliation_diffs` | **7 条存量差异必须显式带出**，ETL 报告中逐条列明（P0 R-03） |
| `finance_refunds` | 3 | **MIGRATE** | `finance.refunds` | `amount` → 分 |
| `finance_refund_allocations` | 0 | **MIGRATE** | `finance.refund_allocations` | 空表，建结构即可 |
| `finance_ledger_account_type_normalizations` | 1054 | **ARCHIVE** | 不建新表 | **仅用于旧迁移回退**，新系统无此需求。但**必须归档留档**（含 `source_table`/`entry_id`，证明哪些行的 `account_type` 被改过） |
| `account_transactions` | 708 | **REDESIGN** | 合并入 `finance.ledger_entries` | **双表并存问题**（P0 R-14）：需与 `finance_ledger_entries` 去重合并。**先做行级比对**，确认 708 行中哪些是 `finance_ledger_entries` 的子集，避免重复计数 |
| `user_accounts`（部分） | 420 | **REDESIGN** | 拆分为 `finance.accounts`（现金）+ `referral.accounts`（推荐四列） | **`referral_frozen_balance` / `referral_available_balance` / `referral_pending_withdrawal_balance` / `referral_withdrawn_balance` 是独立资金真源**（P0 B-3），必须整体迁移，不得按「cash_balance 已废弃」一并丢弃 |

**金额转换规则（所有 finance 表通用）**：

```
输入：DECIMAL(12,2) 原文，如 "1234.56"
禁止：(int)(floatval("1234.56") * 100)   // 会得到 123455 或 123456，取决于浮点
正确：解析字符串 → 整数部分 * 100 + 小数部分（补足 2 位）
     "1234.56" → 1234*100 + 56 = 123456
     "-12.30"  → -(12*100 + 30) = -1230
舍入：新系统不再做舍入（旧值已是 2 位小数，直接搬）
```

---

## 2. `billing` 域（订单 / 账单 / 支付 / 充值）

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `orders` | 558 | **MIGRATE** | `billing.orders` | 金额列 → 分；`status` 数值 0/1/4/5 → 枚举 `pending/paid/cancelled/refunded`。**`requires_refund` 不在本表**（实测 `SHOW COLUMNS FROM orders LIKE 'requires_refund'` 为空，该列只在 `invoices`） |
| `invoices` | 3093 | **MIGRATE** | `billing.invoices` | **⚠ gross-up 必做（B-1）**：旧 `amount` 是**折后应付价**，新 `amount_cents` 是**目录价**。<br>证据：`Money::catalogAmountOf()` = `amount + discount + member_discount_amount`（`Money.php:59`）。<br>转换：<br>`new.amount_cents = old.amount + old.discount + old.member_discount_amount`<br>`new.payable_cents = old.amount`（应付价原样搬）<br>`new.discount_cents = old.discount`<br>`new.member_discount_cents = old.member_discount_amount`<br>`new.paid_cents = old.paid_amount`<br>校验：`new.payable_cents = new.amount_cents - new.discount_cents - new.member_discount_cents`<br><br>**⚠ `type` 必须归一（红队 P1 H3）**：实测旧库 `type` 分布为 `renew` 1912 / **`normal` 749** / `new` 308 / `recharge` 115 / `deduction` 6 / `referral_credit` 3。新 `ck_invoice_type` **不接受 `normal`**。<br>归一规则（与旧 `InvoiceType::normalize` 一致，`InvoiceType.php:34-37` 无条件 `normal → new`）：<br>`new.type = CASE WHEN old.type = 'normal' THEN 'new' ELSE old.type END`<br>注意：旧迁移 `2026_10_07_000002` 只归一时「关联订单为 new 类型」的部分；**ETL 必须归一全部 749 行**，否则违反 CHECK。<br><br>另：`status` 0/1/2/4/5 → 枚举（`partially_paid` 为派生，不落库）。<br><br>**⚠ `requires_refund` 生命周期映射（M1，必做）**：新 schema 有 `requires_refund_state` 等 4 列 + `ck_refund_state`。按文档字面「原样搬」会让 **41 行**触发 CHECK 失败。正确映射（已实测验证）：<br>`new.requires_refund       = old.requires_refund`<br>`new.requires_refund_state = CASE WHEN old.requires_refund = 1 THEN 'flagged' ELSE 'none' END`<br>`new.requires_refund_at    = CASE WHEN old.requires_refund = 1 THEN old.updated_at ELSE NULL END`<br>`new.requires_refund_cleared_at = NULL`（历史未清除）<br>`new.requires_refund_note  = ''` |
| `invoice_items` | 3010 | **MIGRATE** | `billing.invoice_items` | 金额 → 分 |
| `payments` | 442 | **MIGRATE** | `billing.payments` | 金额 → 分；**只迁真实第三方资金流入**（`gateway_key` ∈ 第三方清单）；`gateway_key=balance/manual/free` 的行需**单独裁决**（P0 红线：不得进 payments） |
| `payment_callbacks` | 484 | **MIGRATE** | `billing.payment_callbacks` | 审计凭证，原样迁移 |
| `recharge_records` | 130 | **MIGRATE** | `billing.recharge_records` | 金额 → 分；外键 `refund_id` 需重指（旧系统迁移规则 1：保留旧主键） |
| `refunds`（旧） | 3 | **MIGRATE + 标记** | 合并入 `billing.refunds` | `manual_mark` 行以 `funds_moved=0` + `data_origin=legacy_manual_mark` **只读保留**，不参与可退额计算（P0 R-12 已确认语义） |
| `gateway_logs` | 42 | **ARCHIVE** | 冷存储 | 超保留期；但**归档前确认无在途支付单依赖** |

**`payments.gateway_key` 分流规则（红线）**：

| gateway_key | 处置 |
| --- | --- |
| `alipay` / `yipay` / `wechat` / `stripe` / `alipay_f2f` | **迁入 `billing.payments`**（真实第三方资金流入） |
| `balance` / `manual` / `free` | **不迁入 payments**。若行数 > 0，必须单独列表并说明这些是历史误记，迁到 `finance.ledger_entries` 或标记为 `legacy_non_third_party` |

> **P5 必查**：`payment:audit-third-party-boundary` 命令的基线是「非第三方记录 66 条」（`PaymentBoundaryAuditService.php:15`）。ETL 必须复核这个数字。

---

## 3. `catalog` 域（商品 / 分组 / 定价 / 发布）

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `products` | 133 | **MIGRATE** | `catalog.products` | 价格 → 分；`deleted_at` 软删保留（P0 R-20） |
| `first_product_groups` | 6 | **MIGRATE** | `catalog.product_groups`（`level=1`） | `code` **必须保留**（P0 R-15：分组按一级菜单 code） |
| `second_product_groups` | 15 | **MIGRATE** | 同上（`level=2`） | 父子关系 |
| `third_product_groups` | 25 | **MIGRATE** | 同上（`level=3`） | |
| `product_types` | 8 | **MIGRATE** | `catalog.product_types` | `product_type` 值与 `app/Constants/ProductType.php` 对齐 |
| `product_releases` | 129 | **MIGRATE** | `catalog.product_releases` | 不可变快照，原样迁移 |
| `release_events` | 131 | **MIGRATE** | `catalog.release_events` | append-only，原样迁移 |
| `release_rollouts` | 0 | **MIGRATE** | `catalog.release_rollouts` | 空表 |
| `approval_requests` | 0 | **MIGRATE** | `catalog.approval_requests` | 空表 |
| `catalog_attribute_schemas` | 0 | **MIGRATE** | `catalog.attribute_schemas` | 空表 |
| `product_upstream_bindings` | 134 | **MIGRATE** | `catalog.product_upstream_bindings` | |
| `marketing_product_groups` | 0 | **MIGRATE** | `marketing.product_groups` | |
| `marketing_product_group_items` | 0 | **MIGRATE** | `marketing.product_group_items` | |
| `member_levels` | 3 | **MIGRATE** | `marketing.member_levels` | |
| `member_level_group_discounts` | 0 | **MIGRATE** | `marketing.member_level_discounts` | 折扣是「保留比例」（90 = 九折），**不是百分比**，迁移时不得转换 |
| `experience_templates` | 5 | **MIGRATE** | `catalog.experience_templates` | `ProductRegistryController` 在用，**不是半死表** |
| `customer_menu_profiles` | 0 | **MIGRATE** | `identity.customer_menu_profiles` | 菜单键下发 |
| `coupons` | 3 | **MIGRATE** | `marketing.coupons` | 金额 → 分；`deleted_at` 保留 |
| `coupon_campaigns` | 0 | **MIGRATE** | `marketing.coupon_campaigns` | |
| `user_coupons` | 36 | **MIGRATE** | `marketing.user_coupons` | |

---

## 4. `provisioning` + `upstream` 域

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `services` | 170 | **MIGRATE** | `provisioning.services` | 金额 → 分；`status` 0/1/2/3/4 → 枚举 |
| `service_provision_attempts` | 4180 | **ARCHIVE**（近期保留） | `provisioning.provision_attempts` | 保留最近 6 个月，其余归档 |
| `service_connection_snapshots` | 195 | **MIGRATE** | `provisioning.connection_snapshots` | **加密列**（`Crypt`）需用旧 `APP_KEY` 解密后重加密（P0 R-23） |
| `services.provision_data`（JSON 列内的 `connection_secret`） | 170 | **MIGRATE** | `provisioning.services.provision_data` | **R-23 ⑨ 的隐藏存储点**（红队 P1 HIGH）：`provision_data` 是 JSON 列，其中 `connection_secret` 字段是 `Crypt::encryptString` 密文（`ProvisionService.php:1545`、`:350`）。**JSON 列内的加密字段最容易被迁移脚本漏掉**——不能只扫顶层列名，必须解析 JSON → 解密 → 重加密 → 回写。且 `ServiceStatusSyncService.php:849-853`、`ServiceTransformService.php:603-607` 解密失败时**静默返回 `[]`/部分降级**，校验要能识别 |
| `service_runtime_snapshots` | 201 | **MIGRATE** | `provisioning.runtime_snapshots` | |
| `service_upstream_bindings` | 210 | **MIGRATE** | `provisioning.upstream_bindings` | 含加密凭据（同上） |
| `service_tracking_records` | 0 | **MIGRATE** | `provisioning.tracking_records` | 空表 |
| `suppliers` | 2 | **MIGRATE** | `upstream.suppliers` | |
| `supplier_plugin_bindings` | 2 | **MIGRATE** | `upstream.supplier_plugin_bindings` | |

---

## 5. `identity` 域

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `users` | 508 | **MIGRATE** | `identity.users` | **`password` 三层兼容**（P0 R-28）：bcrypt 原样 + `###`+md5 legacy 标记 + 登录时惰性 rehash；`id_card` 是 `LegacyEncrypted`（**解密失败会返回密文**，P0 R-23）；`deleted_at` 保留 |
| `admin_users` | 3 | **MIGRATE** | `identity.admin_users` | `mfa_secret` 是 `Crypt` 加密（P0 R-23 已正）；`password` 同上 |
| `admin_user_roles` | 2 | **MIGRATE** | `identity.admin_user_roles` | |
| `roles` | 4 | **REDESIGN** | `identity.roles` | 权限数组格式重设计（旧 `permission_ids` JSON → 新权限码表） |
| `personal_access_tokens` | 43 | **DROP-WITH-LOG** | 不迁 | 新系统用 JWT + Redis 吊销。**必须在 ETL 报告列出：43 条 token 作废，用户需重新登录** |
| `password_reset_tokens` | 0 | **DROP-WITH-LOG** | 不迁 | 框架内部表 |
| `sessions` | 0 | **DROP-WITH-LOG** | 不迁 | 框架内部表 |
| `verification_histories` | 124 | **MIGRATE** | `identity.verification_histories` | `id_card` 是 `LegacyEncrypted`（同上） |
| `verification_challenges` | 0 | **DROP-WITH-LOG** | 不迁 | 短期挑战，仅存 HMAC 摘要 |
| `api_keys` | 0 | **MIGRATE** | `identity.api_keys` | `secret_ciphertext` 是 `EncryptedApiSecret`（需重加密）；空表 |
| `api_call_logs` | 30 | **ARCHIVE** | 冷存储 | 90 天保留期 |

---

## 6. `sms` 域（16 表，最高风险）

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `sms_accounts` | 1 | **MIGRATE** | `sms.accounts` | 与 `users` 1:1；含按量开关、观察期 |
| `sms_channels` | 0 | **MIGRATE** | `sms.channels` | 空表，但**结构必须建**（P0 R-29：运行时在用） |
| `sms_channel_routes` | 0 | **MIGRATE** | `sms.channel_routes` | 同上；解析链第 1-3 级 |
| `sms_signatures` | 1 | **MIGRATE** | `sms.signatures` | 状态机；`is_platform` 列保留 |
| `sms_signature_blacklists` | 0 | **MIGRATE** | `sms.signature_blacklists` | **live 库独有**（`docs/DATABASE.md` 未收录） |
| `sms_templates` | 29 | **MIGRATE** | `sms.templates` | 含平台预置（`is_platform=true`）与租户模板 |
| `sms_provider_templates` | 0 | **MIGRATE** | `sms.provider_templates` | 运营商模板映射 |
| `sms_messages` | 0 | **MIGRATE** | `sms.messages` | 批次表；`(user_id, idempotency_key)` 唯一 |
| `sms_message_recipients` | 0 | **MIGRATE** | `sms.message_recipients` | `recipient` 是 `LegacyEncrypted`（回退密文风险） |
| `sms_resource_packs` | 0 | **MIGRATE** | `sms.resource_packs` | FEFO 扣减；`expires_at` 是可用性判据 |
| `sms_pack_transactions` | 0 | **MIGRATE** | `sms.pack_transactions` | 只增流水，`Σ delta_count` 可重算剩余 |
| `sms_payg_charges` | 0 | **MIGRATE** | `sms.payg_charges` | 关联台账行 |
| `sms_pricing_rules` | 1 | **MIGRATE** | `sms.pricing_rules` | 阶梯单价 |
| `sms_package_skus` | 1 | **MIGRATE** | `sms.package_skus` | 货架 |
| `sms_guard_events` | 0 | **MIGRATE** | `sms.guard_events` | 防刷命中记录 |
| `sms_anomaly_events` | 0 | **MIGRATE** | `sms.anomaly_events` | 智能检查记录 |

> **sms 域的特殊性**：全部为 0 行或 1 行（业务刚上线）。但**结构必须完整迁移**，否则 C-SMS-* 24 条能力无法实现。

---

## 7. `notification` / `messaging` 域（8 表）

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `message_configurations` | 33 | **MIGRATE** | `notification.configurations` | `configuration_encrypted` 是 `Crypt`（P0 R-23 静默退化：解密失败返回 `[]`） |
| `message_deliveries` | 91 | **MIGRATE** | `notification.deliveries` | Outbox；`payload_encrypted` 同上 |
| `message_delivery_attempts` | 58 | **MIGRATE** | `notification.delivery_attempts` | |
| `message_delivery_attempt_logs` | 99 | **ARCHIVE** | 冷存储 | 明细日志 |
| `message_logs` | 394 | **ARCHIVE** | 冷存储 | 「半死表」（P0 R-19） |
| `message_recipients` | 48 | **ARCHIVE** | 冷存储 | 同上 |
| `messages` | 48 | **MIGRATE** | `notification.messages` | 业务消息流水 |
| `message_scene_templates` | 100 | **MIGRATE** | `notification.scene_templates` | |
| `notification_templates` | 93 | **MIGRATE** | `notification.templates` | |
| `user_notifications` | 548 | **MIGRATE** | `notification.user_notifications` | |

---

## 8. `ticket` / `content` / `marketing` 域

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `tickets` | 83 | **MIGRATE** | `ticket.tickets` | |
| `ticket_replies` | 212 | **MIGRATE** | `ticket.replies` | |
| `content_articles` | 14 | **MIGRATE** | `content.articles` | `deleted_at` 保留 |
| `content_categories` | 4 | **MIGRATE** | `content.categories` | |
| `media_files` | 13 | **MIGRATE** | `content.media_files` | |
| `notice_reads` | 325 | **MIGRATE** | `content.notice_reads` | |
| `promotion_ambassadors` | 0 | **MIGRATE** | `referral.ambassadors` | |
| `referral_rewards` | 6 | **MIGRATE** | `referral.rewards` | 金额 → 分 |
| `referral_account_logs` | 6 | **MIGRATE** | `referral.account_logs` | |
| `referral_withdrawals` | 0 | **MIGRATE** | `referral.withdrawals` | 金额 → 分 |

---

## 9. `plugin` 域

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `integration_plugins` | 9 | **REDESIGN** | `plugin.plugins` | 旧 `manifest_hash`（sha256）在新架构下由**编译期注册表**取代，字段可保留作历史 |
| `integration_plugin_configs` | 8 | **MIGRATE** | `plugin.configs` | **加密凭据**需重加密（`PluginConfigRepository` 解密失败返回 `[]`） |
| `integration_plugin_bindings` | 10 | **MIGRATE** | `plugin.bindings` | 旧「五表模型」重新设计（P0 第四节） |
| `integration_plugin_runtime_logs` | 28,405 | **ARCHIVE** | 冷存储 | 超保留期 |

---

## 10. 框架内部表（全部 DROP-WITH-LOG）

| 旧表 | 行数 | 处置 | 理由 |
| --- | --- | --- | --- |
| `migrations` | 298 | **DROP** | 新系统用 golang-migrate，自有账本 |
| `jobs` | 0 | **DROP** | 新系统用 Asynq（Redis） |
| `failed_jobs` | 0 | **DROP** | 同上 |

> ETL 报告必须列出这三张表（即使 0 行），证明「已评估且有意不迁」。

---

## 11. `ops` 域（日志 / 调度 / 归档 / 系统）

| 旧表 | 行数 | 处置 | 新模型 | 关键转换规则 |
| --- | --- | --- | --- | --- |
| `settings` | 114 | **MIGRATE** | `platform.settings` | 加密项（`enc:` 前缀）需重加密；**解密失败静默返回空串**（P0 R-23） |
| `activity_logs` | 32,281 | **ARCHIVE**（近期保留） | `platform.audit_logs` | 保留 ≥1 年要求；超出归档 |
| `admin_login_logs` | 35 | **MIGRATE** | `identity.admin_login_logs` | |
| `schedule_ticks` | 2,883 | **MIGRATE** | `automation.ticks` | 槽位序号可推导（`TickSlot`），但**历史序号需保留** |
| `schedule_task_runs` | 30,269 | **ARCHIVE**（近期保留） | `automation.task_runs` | |
| `schedule_run_logs` | 28,358 | **ARCHIVE** | 冷存储 | 「已停写但仍读」（P0 R-19） |
| `automation_logs` | 567 | **MIGRATE** | `automation.logs` | |
| `archive_audit_logs` | 552 | **MIGRATE** | `platform.archive_audit_logs` | **审计账本，不得丢弃** |
| `archive_items` | 0 | **MIGRATE** | `platform.archive_items` | |
| `system_installation` | 0 | **MIGRATE** | `platform.system_version` | 版本账本 |
| `system_upgrade_runs` | 0 | **MIGRATE** | `platform.upgrade_runs` | |

---

## 12. 丢弃清单（必须留档）

| 旧表 | 行数 | 弃置理由 | 用户影响 |
| --- | --- | --- | --- |
| `personal_access_tokens` | 43 | JWT 替代 | **43 个 token 作废，用户需重新登录**（需提前公告） |
| `password_reset_tokens` | 0 | JWT 替代 | 无 |
| `sessions` | 0 | 无状态 JWT | 无 |
| `verification_challenges` | 0 | 短期数据 | 无 |
| `jobs` / `failed_jobs` | 0 | Asynq 替代 | 无 |
| `migrations` | 298 | golang-migrate 替代 | 无（仅迁移记录） |
| `finance_ledger_account_type_normalizations` | 1054 | 仅旧迁移回退用 | 无（但**必须归档**） |

**合计丢弃 7 张表（2 张有数据：43 + 1054 行）**。

---

## 13. ETL 执行约束（P5 落地时必守）

### 13.1 插入拓扑序（外键约束，P0 R-21）

**完整拓扑序（P1 审查 MAJOR 修正：原顺序把 `product_groups` 写在 `products` 之后，且未处理 `services ↔ orders/invoices` 环）**：

```
① 无外键依赖的根
   users, admin_users, roles, suppliers, product_types,
   product_groups（含一级/二级/三级）, member_levels, settings

② 依赖 roots
   finance_accounts          ← users
   referral_accounts         ← users
   marketing_product_groups  ← （无）
   coupons                   ← （无）

③ 依赖 accounts
   finance_ledger_entries    ← finance_accounts
   products                  ← product_groups, product_types, suppliers
   marketing_product_group_items ← marketing_product_groups, products
   member_level_group_discounts  ← member_levels, marketing_product_groups

④ 依赖 entries/products
   finance_funding_lots      ← finance_ledger_entries
   product_releases          ← products
   product_upstream_bindings ← products, suppliers

⑤ 依赖 lots
   finance_consumptions      ← finance_funding_lots, finance_ledger_entries

⑥ 交易主链
   billing_orders            ← users, products
   billing_invoices          ← users, billing_orders
   billing_invoice_items     ← billing_invoices, products
   billing_payments          ← users, billing_invoices, billing_orders
   billing_payment_callbacks ← billing_payments
   billing_recharge_records  ← users, billing_invoices, billing_payments
   billing_refunds           ← billing_invoices
   billing_refund_allocations← billing_refunds, finance_consumptions

⑦ 服务（与交易形成环，**必须两阶段**）
   provisioning_services     ← users, products, billing_orders（`order_id` 可空）
   -- 回填 billing_orders.service_id ← provisioning_services.id（**第二遍 UPDATE**）
   -- 回填 billing_invoices.service_id ← provisioning_services.id（**第二遍 UPDATE**）

⑧ 服务附属
   provisioning_*_snapshots  ← provisioning_services
   provisioning_upstream_bindings ← provisioning_services, suppliers

⑨ 其余域（无跨域 FK，顺序自由）
   sms_* / notification_* / ticket_* / content_* / plugin_* / platform_*
```

**关键点（`services` 环）**：
`provisioning_services.order_id → billing_orders.id`，而 `billing_orders.service_id → provisioning_services.id`。**不能同时建**。

处理方式：**两阶段**
1. 先建 `billing_orders`（`service_id` 允许 NULL）
2. 再建 `provisioning_services`（`order_id` 允许 NULL），插入数据
3. **第二遍 UPDATE** 回填 `billing_orders.service_id`
4. 最后加 `NOT NULL` 约束（如果有）

**违反顺序会直接 FK 失败**。

### 13.0 迁移前的前置校验：热备漂移（BLOCKER-2，必做）

**问题**：旧系统 `user_accounts.cash_balance` 是切换期热备列，**无 version 保护**，且历史存在「重建直写新表不走内核」的路径（P0 R-15）。若该列与真源 `finance_accounts.available_amount` 已漂移，ETL 取哪个作准都会错。

**更严重的连锁**：P1 自己定义了对账门禁「**Σ 台账 = Σ 账户余额**」。若迁移前不修漂移，**迁移跑完门禁即刻变红**，且无前置修复路径。

**必做命令（迁移前，只读）**：

```bash
# 三方比对：finance_accounts.available_amount == Σ finance_funding_lots.remaining_amount == user_accounts.cash_balance
./caiwu-etl finance hot-standby-drift --json
```

对应旧系统 `finance:hot-standby-drift`（`FinanceHotStandbyDriftCommand.php:14-35`）：

| 选项 | 作用 |
| --- | --- |
| 默认 | **dry-run**，只报告漂移，退出码：有未解决漂移即失败 |
| `--repair` | 按 `finance_accounts` 真源回写热备列（**不动台账与批次**） |
| `--json` | JSON 输出 |

**迁移前门禁（任一不满足禁止开工）**：

| # | 条件 | 检查 |
| --- | --- | --- |
| 1 | 三方无未解决漂移 | `hot-standby-drift` 退出码 0 |
| 2 | `Σ 台账 balance_after` = `Σ 账户 available_amount` | `finance:audit-ledger-consistency --strict` |
| 3 | `Σ 批次 remaining` = `Σ 账户 available_amount` | **⚠ 现成命令已覆盖**（M3 修正）：`finance:hot-standby-drift` 的**三方比对**正是「账户余额 / 批次剩余合计 / 热备列」（`FinanceHotStandbyDriftCommand.php:14-35`），`--json` 输出、退出码非零即漂移。<br>**无需另写脚本**；P5 直接复用该命令即可。<br>补充校验（该命令未覆盖的）：<br>`SELECT a.id, a.available_amount, COALESCE(SUM(l.remaining_amount),0) FROM finance_accounts a LEFT JOIN finance_funding_lots l ON l.account_id=a.id GROUP BY a.id HAVING a.available_amount <> COALESCE(SUM(l.remaining_amount),0)`<br>唯一例外：`data_quality LIKE 'calibration%'` 的负批次需特殊处理（见 P0 `FinanceLedgerService::restore` 的 `legacy_restore` 补批次逻辑） |
| 4 | 7 条对账差异已逐条裁决 | `finance_reconciliation_diffs` 全为 `resolved` 或有书面处置意见 |

**若漂移存在**：
- 先 `--repair` 修热备列（真源是 `finance_accounts`）；
- 若台账与账户本身不符（不是热备漂移），**必须先人工裁决**，不得直接迁移——这是存量账实不符（P0 R-03），迁移不会自愈。

### 13.2 必守规则

| # | 规则 | 来源 |
| --- | --- | --- |
| **0** | **迁移前必须跑热备漂移三方核对**（见下 §13.0） | P0 R-15 + 红队 P1 BLOCKER-2 |
| 1 | **保留旧主键**（`recharge_records.refund_id` 等外键依赖） | 旧 `finance:rebuild` 规则 1 |
| 2 | **不重算历史 `balance_after`**，差额用 `calibration` 行表达 | 旧 `finance:rebuild` 规则 2 |
| 3 | **不为历史虚高消费伪造批次**，差异只登记 | 旧 `finance:rebuild` 规则 3 |
| 4 | 金额从 `DECIMAL` 字符串解析为分，**禁 float 中转** | P0 §2.1.4 |
| 5 | 加密列用**旧 `APP_KEY` 解密 → 新密钥重加密 → 逐条校验非回退值** | P0 R-23 |
| 6 | 450 个 NOT NULL 无默认值列**必须严格按原值插入** | P0 R-21 |
| 7 | 软删行（`deleted_at` 非空）**必须显式裁决**：迁或弃，不得默认全迁 | P0 R-20 |
| 8 | 幂等可重跑：同一批数据跑两次结果一致 | P5 要求 |
| 9 | dry-run 先产出差异报告，人审后再 `--execute` | 旧 `finance:rebuild` 模式 |
| **10** | **非 cash 台账行的 `account_id` 必须在迁移时置 NULL**（BLOCKER-1） | 见下 §13.1a |
| **11** | **`billing_invoices` 的 `amount_cents` 必须 gross-up**（B-1） | 见 §2 的 `invoices` 行 |

### 13.1a 非 cash 台账行的 `account_id` 置 NULL（BLOCKER-1，必做）

**实测存量（2026-11-16）**：

| account_type | 行数 | account_id 非空数 | account_id 值域 |
| --- | --- | --- | --- |
| `cash` | 722 | 722 | 1..420 |
| `referral` | 6 | **6** | **全为 314** |
| `referral_frozen` | 3 | **3** | **全为 314** |
| `referral_available` | 3 | **3** | **全为 314** |

**问题**：旧契约要求「`account_id` 只指向现金账户，返利等非现金子账户必须为空」，但**存量 12 行被历史回填成了现金账户 314**。新 schema 的 `ck_ledger_account_by_type` 会拒绝这 12 行。

**ETL 必做**：

```sql
-- 迁移时对非 cash 行强制置 NULL
INSERT INTO finance_ledger_entries (account_id, user_id, account_type, ...)
SELECT
  CASE WHEN old.account_type = 'cash' THEN :cash_account_id ELSE NULL END,
  old.user_id, old.account_type, ...
FROM account_transactions old ...
```

**为什么不能保留 314**：`RebuildFinanceLedgerCommand.php:274-286` 的注释明确警告——「历史行此前被回填成现金账户 id，按 `account_id` 聚合会把返利流水混入现金视图」。若不置 NULL，现金对账会把 12 行返利流水算进去。

**校验**：迁移后 `SELECT COUNT(*) FROM finance_ledger_entries WHERE account_type <> 'cash' AND account_id IS NOT NULL` 必须为 **0**。

### 13.3 校验清单（P5 门禁）

| 校验 | 方法 |
| --- | --- |
| 行数一致 | 每表 `SELECT COUNT(*)` 旧 vs 新 |
| 主键完整 | 无孤儿、无重复 |
| 外键完整 | 无悬空引用 |
| **金额校验和** | `SUM(amount_cents)` 旧（从 DECIMAL 重算）vs 新 |
| **财务恒等式** | `Σ 台账 = Σ 账户余额`；`Σ 批次剩余 = Σ 账户余额` |
| 抽样字段级比对 | 每表随机 100 行逐字段对比 |
| 加密列可解密 | 逐列尝试解密，结果非空串/非密文/非 `[]` |

---

## 14. P1 完成条件自检

| 条件 | 状态 |
| --- | --- |
| 覆盖全部业务表（112 张） | ✅ 全部列出 |
| 含丢失字段处置说明 | ✅ 丢弃清单（§12）+ 归档清单 |
| 字段映射 | ✅ 关键表给出转换规则 |
| 类型转换规则 | ✅ 金额、枚举、加密、软删 |
| 校验和规则 | ✅ §13.3 |
| 与 `DOMAIN-MODEL.md` 的 30 项风险对应 | ✅ R-12/14/19/20/21/23/28/30 均有对应处置 |


---

## 15. 软删行的逐表裁决（P1 审查 MAJOR 补充）

旧库有 `deleted_at` 的表（实测 `grep -rln "deleted_at" database/migrations/`）：

| 表 | 软删含义 | ETL 处置 | 理由 |
| --- | --- | --- | --- |
| `users` | 用户注销/删除 | **迁移并保留 `deleted_at`** | 注销用户的历史订单/账单/台账仍须可查（财务/审计要求） |
| `products` | 商品下架删除 | **迁移并保留** | 历史订单/账单引用其快照，删了会断链 |
| `coupons` | 优惠券作废 | **迁移并保留** | 已领取的 `user_coupons` 需能回溯券信息 |
| `content_articles` | 文章删除 | **迁移并保留** | 公告已读记录（`notice_reads`）引用它 |

**新系统必须保留软删语义**（`deleted_at` 列 + 查询默认过滤）。**不得**因「已删除」而不迁——那会复活已删数据或造成悬空引用。

**交易四表无软删**（`services`/`invoices`/`orders`/`payments`）——旧系统已于 2026-10-25 移除（`2026_10_25_110100_remove_soft_deletes_from_trade_tables.php`），新 schema 同样不使用。
