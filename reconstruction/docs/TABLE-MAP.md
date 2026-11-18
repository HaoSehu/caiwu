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
| sms | `sms_accounts` | `sms_sms_accounts` |
| sms | `sms_anomaly_events` | `sms_sms_anomaly_events` |
| sms | `sms_channel_routes` | `sms_sms_channel_routes` |
| sms | `sms_channels` | `sms_sms_channels` |
| sms | `sms_guard_events` | `sms_sms_guard_events` |
| sms | `sms_pack_transactions` | `sms_sms_pack_transactions` |
| sms | `sms_package_skus` | `sms_sms_package_skus` |
| sms | `sms_payg_charges` | `sms_sms_payg_charges` |
| sms | `sms_pricing_rules` | `sms_sms_pricing_rules` |
| sms | `sms_provider_templates` | `sms_sms_provider_templates` |
| sms | `sms_resource_packs` | `sms_sms_resource_packs` |
| sms | `sms_signatures` | `sms_sms_signatures` |
| sms | `sms_templates` | `sms_sms_templates` |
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

| 新表 | 来源设计 | 用途 |
| --- | --- | --- |
| `platform_secrets` | `design/p1/ENCRYPTED-SECRETS.md` | 收敛 10 类散落加密存储点；**无行 = 未配置**，与「有行但解密失败」结构可分 |
| `platform_archive_batches` | `design/p1/LEGACY-TABLES.md` | 归档批次 |
| `platform_archive_items` | `design/p1/LEGACY-TABLES.md` | 归档条目 |
| `platform_archive_audit_logs` | `design/p1/LEGACY-TABLES.md` | 归档审计（含 `key_kids` 列） |

**注意**：`platform_*` 表属于横切层，不归属任何业务域。
建表迁移建议放在 `000030_platform.up.sql`（在所有域之后）。

## 表名规范的最终说明（2026-11-17 修正）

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

**权威来源是迁移文件**（`db/migrations/*.up.sql` 的 `CREATE TABLE`），
本文件只是索引。两者冲突时以迁移为准。
