# 表名映射：旧库 → 新库（域前缀）

由 P1-SCHEMA-REST 建表决策确定：新表名一律加域前缀。
ETL 脚本必须按此表改名。

| 域 | 旧表名 | 新表名 |
| --- | --- | --- |
| billing | `account_transactions` | `billing_account_transactions` |
| billing | `coupon_campaigns` | `billing_coupon_campaigns` |
| billing | `coupons` | `billing_coupons` |
| billing | `invoice_items` | `billing_invoice_items` |
| billing | `invoices` | `billing_invoices` |
| billing | `orders` | `billing_orders` |
| billing | `payment_callbacks` | `billing_payment_callbacks` |
| billing | `payments` | `billing_payments` |
| billing | `recharge_records` | `billing_recharge_records` |
| billing | `user_coupons` | `billing_user_coupons` |
| catalog | `catalog_attribute_schemas` | `catalog_attribute_schemas` |
| catalog | `first_product_groups` | `catalog_first_product_groups` |
| catalog | `second_product_groups` | `catalog_second_product_groups` |
| catalog | `third_product_groups` | `catalog_third_product_groups` |
| catalog | `marketing_product_groups` | `catalog_product_groups` |
| catalog | `marketing_product_group_items` | `catalog_product_group_items` |
| catalog | `product_releases` | `catalog_product_releases` |
| catalog | `product_types` | `catalog_product_types` |
| catalog | `product_upstream_bindings` | `catalog_product_upstream_bindings` |
| catalog | `products` | `catalog_products` |
| catalog | `services` | `catalog_services` |
| catalog | `service_tracking_records` | `catalog_service_tracking_records` |
| catalog | `service_upstream_bindings` | `catalog_service_upstream_bindings` |
| provisioning | `service_provision_attempts` | `provisioning_service_provision_attempts` |
| provisioning | `service_connection_snapshots` | `provisioning_service_connection_snapshots` |
| provisioning | `service_runtime_snapshots` | `provisioning_service_runtime_snapshots` |
| upstream | `suppliers` | `upstream_suppliers` |
| upstream | `supplier_plugin_bindings` | `upstream_supplier_plugin_bindings` |
| identity | `users` | `identity_users` |
| identity | `user_accounts` | `identity_user_accounts` |
| identity | `user_notifications` | `identity_user_notifications` |
| identity | `admin_users` | `identity_admin_users` |
| identity | `admin_user_roles` | `identity_admin_user_roles` |
| identity | `admin_login_logs` | `identity_admin_login_logs` |
| identity | `roles` | `identity_roles` |
| identity | `member_levels` | `identity_member_levels` |
| identity | `member_level_group_discounts` | `identity_member_level_group_discounts` |
| identity | `verification_histories` | `identity_verification_histories` |
| notification | `messages` | `notification_messages` |
| notification | `message_configurations` | `notification_message_configurations` |
| notification | `message_deliveries` | `notification_message_deliveries` |
| notification | `message_delivery_attempts` | `notification_message_delivery_attempts` |
| notification | `message_delivery_attempt_logs` | `notification_message_delivery_attempt_logs` |
| notification | `message_scene_templates` | `notification_message_scene_templates` |
| notification | `notification_templates` | `notification_notification_templates` |
| notification | `notice_reads` | `notification_notice_reads` |
| ticket | `tickets` | `tickets` |
| ticket | `ticket_replies` | `ticket_replies` |
| serviceconsole | `customer_menu_profiles` | `serviceconsole_customer_menu_profiles` |
| content | `content_articles` | `content_articles` |
| content | `content_categories` | `content_categories` |
| content | `media_files` | `content_media_files` |
| sms | `sms_accounts` | `sms_accounts` |
| sms | `sms_anomaly_events` | `sms_anomaly_events` |
| sms | `sms_channel_routes` | `sms_channel_routes` |
| sms | `sms_channels` | `sms_channels` |
| sms | `sms_guard_events` | `sms_guard_events` |
| sms | `sms_pack_transactions` | `sms_pack_transactions` |
| sms | `sms_package_skus` | `sms_package_skus` |
| sms | `sms_payg_charges` | `sms_payg_charges` |
| sms | `sms_pricing_rules` | `sms_pricing_rules` |
| sms | `sms_provider_templates` | `sms_provider_templates` |
| sms | `sms_resource_packs` | `sms_resource_packs` |
| sms | `sms_signatures` | `sms_signatures` |
| sms | `sms_templates` | `sms_templates` |
| catalog | `experience_templates` | `catalog_experience_templates` |
| marketing | `promotion_ambassadors` | `marketing_promotion_ambassadors` |
| marketing | `release_events` | `marketing_release_events` |
| marketing | `release_rollouts` | `marketing_release_rollouts` |
| referral | `referral_account_logs` | `referral_referral_account_logs` |
| referral | `referral_rewards` | `referral_referral_rewards` |
| referral | `referral_withdrawals` | `referral_referral_withdrawals` |
| plugin | `integration_plugins` | `plugin_integration_plugins` |
| plugin | `integration_plugin_bindings` | `plugin_integration_plugin_bindings` |
| plugin | `integration_plugin_configs` | `plugin_integration_plugin_configs` |
| plugin | `integration_plugin_runtime_logs` | `plugin_integration_plugin_runtime_logs` |

## P1 设计新增的表（无旧表对应）

以下表由 P1 设计文档提出，**不来自旧库**，因此无「旧名→新名」映射。
schema agent 建表时需一并创建：

| 新表 | 来源设计 | 用途 | 迁移文件（2026-11-19 实测） |
| --- | --- | --- | --- |
| `platform_secrets` | `design/p1/ENCRYPTED-SECRETS.md` | 收敛 10 类散落加密存储点；**无行 = 未配置**，与「有行但解密失败」结构可分 | `000030_platform.up.sql` ✓ |
| `platform_archive_batches` | `design/p1/LEGACY-TABLES.md` | 归档批次 | `000030_platform.up.sql` ✓ |
| `platform_archive_items` | `design/p1/LEGACY-TABLES.md` | 归档条目 | `000030_platform.up.sql` ✓ |
| `platform_archive_audit_logs` | `design/p1/LEGACY-TABLES.md` | 归档审计（含 `key_kids` 列） | `000030_platform.up.sql` ✓ |
| `platform_outbox` | 审计 `BE-OUTBOX-1` | 事务性发件箱（业务方在**自己的事务内** `Append`） | `000031_platform_outbox.up.sql` ✓ |
| `finance_refund_allocations_orphans` | 审计 `FIN-REF-2` | 退款分摊孤儿行留证（`000032` 清洗时记录，人工核对） | `000032_finance_refund_alloc_fk.up.sql` ✓ |

**注意**：`platform_*` 表属于横切层，不归属任何业务域。
建表迁移实际放在 `000030_platform.up.sql`（在所有域之后）与 `000031_platform_outbox.up.sql`。

## 表名规范的最终说明（2026-11-17 / 2026-11-19 修正）

**规则**：域名前缀 + 旧表名，但**旧表名已含域词根时不重复加**。

此前本文件有 7 处按机械规则生成的名字与实际建表不符，已修正：

| 错误 | 正确 |
| --- | --- |
| `catalog_catalog_attribute_schemas` | `catalog_attribute_schemas` |
| `catalog_marketing_product_groups` | `catalog_product_groups` |
| `catalog_marketing_product_group_items` | `catalog_product_group_items` |
| `ticket_tickets` | `tickets` |
| `ticket_ticket_replies` | `ticket_replies` |
| `content_content_articles` | `content_articles` |
| `content_content_categories` | `content_categories` |

**2026-11-19 再修 13 处**：`sms` 段整列把 `sms_*` 错写成 `sms_sms_*`
（同一毛病：机械加前缀，没看旧表名已含词根）。已按 `000019_sms.up.sql`
的 `CREATE TABLE` 逐条改正。审计 `DOC-TABLEMAP-SMS`。

**权威来源是迁移文件**（`db/migrations/*.up.sql` 的 `CREATE TABLE`），
本文件只是索引。两者冲突时以迁移为准。

## 已知偏差与覆盖缺口（2026-11-19 实测）

逐条按 `db/migrations/*.up.sql` 的 `CREATE TABLE` 与 `docs/AUDIT-2026-11-18.json`
核对；**不粉饰**。

| # | 偏差 | 证据 | 处置 |
| --- | --- | --- | --- |
| 1 | **finance 8 张表不在本文件**（`finance_accounts` / `finance_ledger_entries` / `finance_funding_lots` / `finance_consumptions` / `finance_operations` / `finance_reconciliation_diffs` / `finance_refunds` / `finance_refund_allocations`） | `000001_init_finance.up.sql` 建了 8 表；本文件无对应行 | 这些表的旧名与 finance 域同名（`finance_accounts` → `finance_accounts`），且 `MIGRATION-MAP.md:44-52` 已有完整映射。**本文件不重复登记**，以 `MIGRATION-MAP.md` 为准 |
| 2 | `finance_refund_allocations_orphans` 不在任何映射文档 | `000032_finance_refund_alloc_fk.up.sql:25` 新建的留证表 | **不来自旧库**，无需映射。上线前应检查为空 |
| 3 | `platform_outbox` 不在本文件 | `000031_platform_outbox.up.sql` | 同上：新架构表，无旧名 |
| 4 | `platform_secrets` / `platform_archive_*` 在本文件「P1 设计新增」节列出，但**未标迁移编号** | 实际在 `000030_platform.up.sql` | 见该节：已注明编号。`platform_outbox` 在 `000031_platform_outbox.up.sql` |
| 5 | **`sms_signature_blacklists` 既不在本文件、也不在迁移里** | `MIGRATION-MAP.md:162` 标 MIGRATE（live 库独有）；`grep blacklist db/migrations/*.up.sql` 零命中 | **真实缺口**：ETL 迁到这张表会失败。已开 `QUEUE.md` 的 `P4-SMS-BLACKLIST` |
| 6 | `serviceconsole_customer_menu_profiles` 已列在本文件；`000017_serviceconsole.up.sql` 只建 1 张表（就是它） | 映射正确，无缺口 | 仅记录：serviceconsole 只有 1 张表 |
| 7 | `sms` / `marketing` / `referral` / `plugin` 四个域的表已在迁移里建好，但 `internal/` 下**没有对应域包** | `000019`~`000022`；`ls internal/` 只有 10 个业务域 | 域实现未开始（`DOMAIN-MODEL.md` 把它们算在 16 个业务域里）。见审计 `API-EXPORT-SURFACE` 与 `DOC-DOMAINMODEL-STACK` |

> **覆盖口径（2026-11-19 实测）**：迁移文件共 **90 张表**，本文件映射 **76 行**，
> 差集 **14 张**，逐张说明如下（无「漏登记」）：
>
> - **finance 8 张**（`finance_accounts` / `finance_ledger_entries` /
>   `finance_funding_lots` / `finance_consumptions` / `finance_operations` /
>   `finance_reconciliation_diffs` / `finance_refunds` / `finance_refund_allocations`）：
>   旧名与新名同名，映射在 `MIGRATION-MAP.md:44-52`，本文件不重复登记；
> - **`finance_refund_allocations_orphans`**：`000032` 新建的留证表，无旧名；
> - **platform 5 张**（`platform_secrets` / `platform_archive_batches` /
>   `platform_archive_items` / `platform_archive_audit_logs` / `platform_outbox`）：
>   新架构表，无旧名，见本文件「P1 设计新增的表」节。
>
> 因此修完 sms 段后，本文件的**映射侧已无错名**；真正的缺口只剩迁移侧
> 缺席的 `sms_signature_blacklists`（`MIGRATION-MAP` 要求迁、库里有、迁移没建）。
