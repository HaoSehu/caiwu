# 管理端路由 → 权限码 完整清单

共 202 条 admin 路由：199 条定码，3 条自助端点（仅需 admin 令牌，无权限码）。

## /admin/alerts (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/alerts` | dashboard.view | 自拟 |

## /admin/coupon_campaigns (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/coupon_campaigns` | coupon.list | 旧库 |
| POST | `/admin/coupon_campaigns` | coupon.manage | 旧库 |

## /admin/coupons (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/coupons` | coupon.list | 旧库 |
| POST | `/admin/coupons` | coupon.manage | 旧库 |

## /admin/cpu_models (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/cpu_models` | product.list | 自拟 |
| POST | `/admin/cpu_models` | product.manage | 自拟 |

## /admin/integration_plugins (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/integration_plugins` | integration_plugin.view | 旧库 |

## /admin/log_archives (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/log_archives` | log.list | 自拟 |

## /admin/log_cleanups (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/log_cleanups` | log.list | 自拟 |
| POST | `/admin/log_cleanups` | log.manage | 旧库 |

## /admin/marketing_groups (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/marketing_groups` | product.list | 自拟 |
| POST | `/admin/marketing_groups` | product.manage | 自拟 |

## /admin/media_files (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/media_files` | content.list | 旧库 |
| POST | `/admin/media_files` | content.manage | 旧库 |

## /admin/member_levels (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/member_levels` | member_level.list | 旧库 |
| POST | `/admin/member_levels` | member_level.manage | 旧库 |

## /admin/message_scenes (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/message_scenes` | settings.view | 旧库 |
| POST | `/admin/message_scenes` | settings.manage | 自拟 |

## /admin/permissions (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/permissions` | permission.list | 旧库 |

## /admin/product_groups (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/product_groups` | product.list | 旧库 |
| POST | `/admin/product_groups` | product.manage | 旧库 |

## /admin/product_releases (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/product_releases` | release.list | 旧库 |
| POST | `/admin/product_releases` | release.publish | 自拟 |

## /admin/product_types (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/product_types` | product.list | 旧库 |
| POST | `/admin/product_types` | product.manage | 旧库 |

## /admin/promotion_ambassadors (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/promotion_ambassadors` | promotion_ambassador.list | 旧库 |
| POST | `/admin/promotion_ambassadors` | promotion_ambassador.manage | 旧库 |

## /admin/recharges (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/recharges` | invoice.list | 自拟 |

## /admin/referral_withdrawals (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/referral_withdrawals` | referral_withdrawal.list | 旧库 |

## /admin/roles (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/roles` | role.list | 旧库 |
| POST | `/admin/roles` | role.manage | 旧库 |

## /admin/schedule_queue_jobs (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/schedule_queue_jobs` | schedule.view | 旧库 |

## /admin/schedules (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/schedules` | schedule.view | 自拟 |

## /admin/settings (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/settings` | settings.view | 旧库 |
| PUT | `/admin/settings` | settings.manage | 自拟 |

## /admin/staff (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/staff` | staff.list | 旧库 |
| POST | `/admin/staff` | staff.manage | 旧库 |

## /admin/tickets (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/tickets` | ticket.list | 旧库 |

## /admin/verifications (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/verifications` | verification.list | 旧库 |

## alerts (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/alerts/{id}/acknowledge` | dashboard.view | 自拟 |
| POST | `/admin/alerts/{id}/resolve` | dashboard.view | 自拟 |

## auth (3)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/auth/mfa/disable` | *(自助，无码)* | 自拟 |
| POST | `/admin/auth/mfa/enable` | *(自助，无码)* | 自拟 |
| POST | `/admin/auth/mfa/setup` | *(自助，无码)* | 自拟 |

## billing (12)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/billing/invoices` | invoice.list | 自拟 |
| GET | `/admin/billing/invoices/requiring_refund` | invoice.list | 自拟 |
| GET | `/admin/billing/invoices/{id}` | invoice.detail | 旧库 |
| POST | `/admin/billing/invoices/{id}/manual_reversal` | finance.manual_reversal | 旧库 |
| POST | `/admin/billing/invoices/{id}/offset` | finance.manual_reversal | 自拟 |
| POST | `/admin/billing/invoices/{id}/refund` | finance.refund | 自拟 |
| POST | `/admin/billing/invoices/{id}/refund_claim` | finance.refund | 自拟 |
| DELETE | `/admin/billing/invoices/{id}/refund_requirement` | invoice.manage | 自拟 |
| POST | `/admin/billing/invoices/{id}/refunds` | finance.refund | 旧库 |
| GET | `/admin/billing/orders` | order.list | 自拟 |
| GET | `/admin/billing/orders/{id}` | order.detail | 旧库 |
| POST | `/admin/billing/orders/{id}/refunds` | finance.refund | 旧库 |

## catalog (10)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/catalog/attribute_schemas` | product.list | 自拟 |
| POST | `/admin/catalog/attribute_schemas` | product.manage | 自拟 |
| GET | `/admin/catalog/console_templates` | product.list | 自拟 |
| POST | `/admin/catalog/console_templates` | product.manage | 自拟 |
| GET | `/admin/catalog/products` | product.list | 自拟 |
| POST | `/admin/catalog/products` | product.manage | 自拟 |
| GET | `/admin/catalog/products/{id}` | product.list | 旧库 |
| PATCH | `/admin/catalog/products/{id}` | product.manage | 自拟 |
| DELETE | `/admin/catalog/products/{id}` | product.manage | 旧库 |
| POST | `/admin/catalog/products/{id}/restore` | product.manage | 自拟 |

## content (8)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/content/articles` | content.list | 旧库 |
| POST | `/admin/content/articles` | content.manage | 旧库 |
| GET | `/admin/content/articles/{id}` | content.list | 旧库 |
| PATCH | `/admin/content/articles/{id}` | content.manage | 自拟 |
| DELETE | `/admin/content/articles/{id}` | content.manage | 旧库 |
| POST | `/admin/content/articles/{id}/publish` | content.manage | 自拟 |
| GET | `/admin/content/categories` | content.list | 旧库 |
| POST | `/admin/content/categories` | content.manage | 旧库 |

## coupons (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| PATCH | `/admin/coupons/{id}` | coupon.manage | 自拟 |
| PUT | `/admin/coupons/{id}/status` | coupon.manage | 自拟 |

## cpu_models (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| PATCH | `/admin/cpu_models/{id}` | product.manage | 自拟 |
| DELETE | `/admin/cpu_models/{id}` | product.manage | 自拟 |

## dashboard (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/dashboard/summary` | dashboard.view | 自拟 |

## database (7)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/database/backups` | database.view | 自拟 |
| POST | `/admin/database/backups` | database.manage | 旧库 |
| GET | `/admin/database/backups/{id}/download` | database.manage | 旧库 |
| POST | `/admin/database/backups/{id}/restore_drill` | database.manage | 自拟 |
| POST | `/admin/database/backups/{id}/verify` | database.manage | 自拟 |
| POST | `/admin/database/optimizations` | database.manage | 旧库 |
| GET | `/admin/database/status` | database.view | 旧库 |

## finance (10)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/finance/accounts/{id}/manual_adjustments` | finance.manual_reversal | 自拟 |
| GET | `/admin/finance/ack_pending_operations` | finance.report | 自拟 |
| POST | `/admin/finance/ack_pending_operations/{id}/resolve` | finance.manual_reversal | 自拟 |
| GET | `/admin/finance/ledger` | finance.report | 自拟 |
| GET | `/admin/finance/reconciliation_diffs` | finance.report | 自拟 |
| POST | `/admin/finance/reconciliation_diffs/{id}/resolve` | finance.manual_reversal | 自拟 |
| GET | `/admin/finance/reports/new_customer_daily` | finance.report | 自拟 |
| GET | `/admin/finance/reports/product_income` | finance.report | 自拟 |
| GET | `/admin/finance/stuck_payments` | finance.report | 自拟 |
| POST | `/admin/finance/stuck_payments/{id}/replay` | finance.manual_reversal | 自拟 |

## identity (18)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/identity/users` | user.list | 自拟 |
| GET | `/admin/identity/users/{id}` | user.detail | 旧库 |
| POST | `/admin/identity/users/{id}/disable` | user.manage | 自拟 |
| POST | `/admin/identity/users/{id}/enable` | user.manage | 自拟 |
| GET | `/admin/identity/users/{id}/finance_account` | user.detail | 自拟 |
| POST | `/admin/identity/users/{id}/login_as` | user.login_as | 旧库 |
| POST | `/admin/identity/users/{id}/manual_invoices` | invoice.manual_entry | 旧库 |
| POST | `/admin/identity/users/{id}/manual_orders` | order.manual_entry | 旧库 |
| GET | `/admin/identity/users/{id}/services` | user.detail | 旧库 |
| POST | `/admin/identity/users/{id}/services/refresh_statuses` | user.manage | 旧库 |
| GET | `/admin/identity/users/{id}/services/{service_id}/operation_logs` | user.detail | 旧库 |
| GET | `/admin/identity/users/{id}/services/{service_id}/tracking_records` | user.detail | 旧库 |
| POST | `/admin/identity/users/{id}/services/{service_id}/tracking_records` | user.manage | 旧库 |
| POST | `/admin/identity/users/{id}/services/{service_id}/transfers` | user.manage | 旧库 |
| PATCH | `/admin/identity/users/{id}/status` | user.manage | 自拟 |
| GET | `/admin/identity/verifications` | verification.list | 自拟 |
| POST | `/admin/identity/verifications/{id}/approve` | verification.list | 自拟 |
| POST | `/admin/identity/verifications/{id}/reject` | verification.list | 自拟 |

## integration_plugins (6)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/integration_plugins/{id}/config` | integration_plugin.view | 自拟 |
| PUT | `/admin/integration_plugins/{id}/config` | integration_plugin.manage | 旧库 |
| GET | `/admin/integration_plugins/{id}/runtime_logs` | integration_plugin.view | 自拟 |
| POST | `/admin/integration_plugins/{id}/scans` | integration_plugin.manage | 自拟 |
| PUT | `/admin/integration_plugins/{id}/status` | integration_plugin.manage | 自拟 |
| POST | `/admin/integration_plugins/{id}/upgrade` | integration_plugin.manage | 自拟 |

## log_archives (3)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/log_archives/{batch}/restore_check` | log.manage | 自拟 |
| POST | `/admin/log_archives/{batch}/restore_requests` | log.manage | 自拟 |
| GET | `/admin/log_archives/{batch}/sample` | log.list | 自拟 |

## log_summaries (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/log_summaries/{channel}` | log.list | 旧库 |

## logs (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/logs/{channel}` | log.list | 旧库 |

## media (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/media/migrations` | content.manage | 自拟 |
| GET | `/admin/media/storage_drivers` | content.list | 自拟 |

## notification (3)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/notification/deliveries` | settings.view | 自拟 |
| POST | `/admin/notification/deliveries/{id}/retry` | settings.manage | 自拟 |
| GET | `/admin/notification/templates` | settings.view | 自拟 |

## product_approvals (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/product_approvals/{id}/approve` | release.approve | 自拟 |
| POST | `/admin/product_approvals/{id}/reject` | release.approve | 自拟 |

## product_groups (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| PATCH | `/admin/product_groups/{id}` | product.manage | 自拟 |
| DELETE | `/admin/product_groups/{id}` | product.manage | 旧库 |

## product_releases (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/product_releases/{id}/publish` | release.publish | 自拟 |
| POST | `/admin/product_releases/{id}/rollback` | release.rollback | 自拟 |

## referral (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/referral/overview` | referral.list | 旧库 |

## referral_withdrawals (4)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/referral_withdrawals/{id}/approve` | finance.withdraw | 自拟 |
| POST | `/admin/referral_withdrawals/{id}/payment_confirmations` | finance.withdraw | 旧库 |
| POST | `/admin/referral_withdrawals/{id}/payment_failures` | finance.withdraw | 旧库 |
| POST | `/admin/referral_withdrawals/{id}/reject` | finance.withdraw | 自拟 |

## roles (3)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| PATCH | `/admin/roles/{id}` | role.manage | 自拟 |
| DELETE | `/admin/roles/{id}` | role.manage | 旧库 |
| POST | `/admin/roles/{id}/copies` | role.manage | 旧库 |

## schedule_queue_jobs (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/schedule_queue_jobs/{id}/retry` | schedule.queue_manage | 自拟 |

## schedules (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/schedules/{id}/runs` | schedule.view | 自拟 |
| POST | `/admin/schedules/{id}/trigger` | schedule.trigger | 自拟 |

## serviceconsole (3)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/serviceconsole/menu_profiles` | product.list | 自拟 |
| PUT | `/admin/serviceconsole/menu_profiles` | product.manage | 自拟 |
| PUT | `/admin/serviceconsole/menu_profiles/{customerType}` | product.manage | 旧库 |

## services (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/services/custom_hostnames/batch` | user.manage | 旧库 |

## settings (1)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| PUT | `/admin/settings/{group}/secrets/{key}` | settings.secret_reveal | 自拟 |

## site (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/site/hero` | site.view | 自拟 |
| PUT | `/admin/site/hero` | site.manage | 自拟 |

## sms (25)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/sms/accounts` | sms_account.list | 旧库 |
| GET | `/admin/sms/accounts/{user_id}` | sms_account.list | 旧库 |
| PATCH | `/admin/sms/accounts/{user_id}` | sms_account.manage | 旧库 |
| POST | `/admin/sms/accounts/{user_id}/package_grants` | sms_package.adjust | 旧库 |
| GET | `/admin/sms/channel_routes` | sms_settings.manage | 自拟 |
| POST | `/admin/sms/channel_routes` | sms_settings.manage | 自拟 |
| POST | `/admin/sms/channel_routes/resolve_preview` | sms_settings.manage | 自拟 |
| PATCH | `/admin/sms/channel_routes/{id}` | sms_settings.manage | 自拟 |
| DELETE | `/admin/sms/channel_routes/{id}` | sms_settings.manage | 自拟 |
| GET | `/admin/sms/channels` | sms_settings.manage | 自拟 |
| POST | `/admin/sms/channels` | sms_settings.manage | 自拟 |
| GET | `/admin/sms/channels/{id}` | sms_settings.manage | 自拟 |
| PATCH | `/admin/sms/channels/{id}` | sms_settings.manage | 自拟 |
| DELETE | `/admin/sms/channels/{id}` | sms_settings.manage | 自拟 |
| GET | `/admin/sms/monitor/events` | sms_monitor.view | 自拟 |
| GET | `/admin/sms/monitor/overview` | sms_monitor.view | 旧库 |
| GET | `/admin/sms/pricing` | sms_settings.manage | 旧库 |
| PUT | `/admin/sms/pricing` | sms_settings.manage | 旧库 |
| GET | `/admin/sms/signatures` | sms_signature.review | 旧库 |
| POST | `/admin/sms/signatures/{id}/approve` | sms_signature.review | 自拟 |
| POST | `/admin/sms/signatures/{id}/offline` | sms_signature.review | 自拟 |
| POST | `/admin/sms/signatures/{id}/reject` | sms_signature.review | 自拟 |
| GET | `/admin/sms/templates` | sms_template.review | 旧库 |
| POST | `/admin/sms/templates/{id}/approve` | sms_template.review | 自拟 |
| POST | `/admin/sms/templates/{id}/reject` | sms_template.review | 自拟 |

## staff (4)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| PATCH | `/admin/staff/{id}` | staff.manage | 自拟 |
| DELETE | `/admin/staff/{id}` | staff.manage | 旧库 |
| POST | `/admin/staff/{id}/password_resets` | staff.manage | 旧库 |
| PUT | `/admin/staff/{id}/status` | staff.manage | 自拟 |

## tickets (7)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/tickets/summary` | ticket.list | 旧库 |
| GET | `/admin/tickets/{id}` | ticket.list | 旧库 |
| POST | `/admin/tickets/{id}/assign` | ticket.manage | 自拟 |
| POST | `/admin/tickets/{id}/close` | ticket.manage | 自拟 |
| POST | `/admin/tickets/{id}/reopen` | ticket.manage | 旧库 |
| POST | `/admin/tickets/{id}/replies` | ticket.reply | 旧库 |
| POST | `/admin/tickets/{id}/transition` | ticket.manage | 自拟 |

## upstream (9)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| POST | `/admin/upstream/bindings` | supplier.manage | 自拟 |
| GET | `/admin/upstream/suppliers` | supplier.list | 自拟 |
| POST | `/admin/upstream/suppliers` | supplier.manage | 自拟 |
| GET | `/admin/upstream/suppliers/{id}` | supplier.detail | 旧库 |
| PATCH | `/admin/upstream/suppliers/{id}` | supplier.manage | 自拟 |
| GET | `/admin/upstream/suppliers/{id}/balance` | supplier.sync | 旧库 |
| GET | `/admin/upstream/suppliers/{id}/bindings` | supplier.detail | 自拟 |
| GET | `/admin/upstream/suppliers/{id}/products` | supplier.sync | 旧库 |
| POST | `/admin/upstream/suppliers/{id}/status` | supplier.manage | 自拟 |

## verifications (2)

| 方法 | 路径 | 权限码 | 依据 |
| --- | --- | --- | --- |
| GET | `/admin/verifications/{user_id}` | verification.list | 旧库 |
| POST | `/admin/verifications/{user_id}/unbindings` | verification.unbind | 旧库 |
