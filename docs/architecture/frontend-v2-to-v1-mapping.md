---
status: current
updated: 2026-11-22
owner: backend-platform
---

# 前端 /v2 → /api/v1 路径映射

**用途**：切换前端时逐条核对。自动生成；「置信度」高的可直接改，低的必须人工看字段。

| 旧路径 | 新路径 | 置信度 |
| --- | --- | --- |
| `/v2/client/api-keys` | `/api/v1/client/api_keys` | ✅ 高 |
| `/v2/client/api-keys/${id}` | `/api/v1/client/api_keys` | ⚠ 中（75%） |
| `/v2/client/api-keys/${id}/call-logs` | `/api/v1/client/api_keys/{id}/call_logs` | ⚠ 中（83%） |
| `/v2/client/api-keys/${id}/disablings` | `/api/v1/client/api_keys` | ⚠ 中（60%） |
| `/v2/client/api-keys/${id}/enablings` | `/api/v1/client/api_keys` | ⚠ 中（60%） |
| `/v2/client/auth/alipay-account` | `/api/v1/client/auth/me/alipay_account` | ⚠ 中（80%） |
| `/v2/client/auth/captcha-config` | `/api/v1/client/auth/captcha/config` | ⚠ 中（100%） |
| `/v2/client/auth/email` | `/api/v1/client/auth/codes/email` | ⚠ 中（75%） |
| `/v2/client/auth/email-code` | `/api/v1/client/auth/codes/email` | ⚠ 中（75%） |
| `/v2/client/auth/email/verify-bound-code` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/auth/login-as/exchange` | `/api/v1/admin/auth/login_as/exchange` | ⚠ 中（80%） |
| `/v2/client/auth/login-by-code` | `/api/v1/client/auth/login/code` | ⚠ 中（80%） |
| `/v2/client/auth/notification-preferences` | `/api/v1/client/auth/me/notification_preferences` | ⚠ 中（80%） |
| `/v2/client/auth/phone` | `/api/v1/client/auth/me/phone` | ⚠ 中（75%） |
| `/v2/client/auth/phone-code` | `/api/v1/client/auth/login/code` | ⚠ 中（75%） |
| `/v2/client/auth/phone/verify-bound-code` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/auth/profile` | `/api/v1/client/auth/login` | ⚠ 中（67%） |
| `/v2/client/auth/reset-password` | `/api/v1/client/auth/password/reset` | ⚠ 中（100%） |
| `/v2/client/content/overview` | `/api/v1/client/referral/overview` | ⚠ 中（67%） |
| `/v2/client/coupons` | `/api/v1/client/coupons` | ✅ 高 |
| `/v2/client/coupons/${couponId}/claim` | `/api/v1/client/coupons/{id}/claim` | ⚠ 中（75%） |
| `/v2/client/coupons/public` | `/api/v1/client/coupons/public` | ✅ 高 |
| `/v2/client/coupons/public/summary` | `/api/v1/client/coupons/public` | ⚠ 中（75%） |
| `/v2/client/coupons/summary` | `/api/v1/client/coupons` | ⚠ 中（67%） |
| `/v2/client/help-articles` | `/api/v1/client/help_articles` | ✅ 高 |
| `/v2/client/help-articles/${id}` | `/api/v1/client/help_articles` | ⚠ 中（75%） |
| `/v2/client/invoices` | `/api/v1/client/billing/invoices` | ⚠ 中（67%） |
| `/v2/client/notices` | `/api/v1/client/notices` | ✅ 高 |
| `/v2/client/notices/${id}` | `/api/v1/client/notices` | ⚠ 中（67%） |
| `/v2/client/notices/${id}/read-state` | `/api/v1/client/notices/{id}/read_state` | ⚠ 中（80%） |
| `/v2/client/notices/mark-all-read` | `/api/v1/client/notices/read_all` | ⚠ 中（80%） |
| `/v2/client/notices/unread-count` | `/api/v1/client/notifications/unread_count` | ⚠ 中（75%） |
| `/v2/client/notifications` | `/api/v1/client/notifications` | ✅ 高 |
| `/v2/client/notifications/${id}/read-state` | `/api/v1/client/notifications/{id}/read_state` | ⚠ 中（80%） |
| `/v2/client/notifications/feed` | `/api/v1/client/notifications/feed` | ✅ 高 |
| `/v2/client/notifications/mark-all-read` | `/api/v1/client/notices/read_all` | ⚠ 中（60%） |
| `/v2/client/notifications/unread-count` | `/api/v1/client/notifications/unread_count` | ✅ 高 |
| `/v2/client/orders` | `/api/v1/client/billing/orders` | ⚠ 中（67%） |
| `/v2/client/orders/${id}` | `/api/v1/client/billing/orders` | ⚠ 中（67%） |
| `/v2/client/orders/${id}/cancellations` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/password` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/payments` | `/api/v1/client/payments` | ✅ 高 |
| `/v2/client/payments/${id}` | `/api/v1/client/payments` | ⚠ 中（67%） |
| `/v2/client/recharge` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/recharge/${paymentNo}/status` | `（无对应）` | ❌ 低（40%） |
| `/v2/client/recharge/gateways` | `（无对应）` | ❌ 低（33%） |
| `/v2/client/referral/account-logs` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/referral/direct-referrals` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/referral/overview` | `/api/v1/client/referral/overview` | ✅ 高 |
| `/v2/client/referral/rewards` | `/api/v1/client/referral/rewards` | ✅ 高 |
| `/v2/client/referral/withdrawals` | `/api/v1/client/referral/withdrawals` | ✅ 高 |
| `/v2/client/register` | `/api/v1/client/auth/register` | ⚠ 中（67%） |
| `/v2/client/services` | `/api/v1/client/services` | ✅ 高 |
| `/v2/client/services/${id}` | `/api/v1/client/services` | ⚠ 中（67%） |
| `/v2/client/services/${id}/config` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/services/${id}/connection` | `/api/v1/client/services/{id}/connection` | ⚠ 中（75%） |
| `/v2/client/services/${id}/module-status` | `/api/v1/client/services/{id}/module_status` | ⚠ 中（80%） |
| `/v2/client/services/${id}/monitor` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/services/${id}/monitor/batch` | `（无对应）` | ❌ 低（40%） |
| `/v2/client/services/${id}/name` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/services/${id}/nat-forwardings` | `/api/v1/client/services/{id}/nat_rules` | ⚠ 中（60%） |
| `/v2/client/services/${id}/nat-forwardings/${forwardingId}` | `/api/v1/client/services/{id}/nat_rules` | ⚠ 中（60%） |
| `/v2/client/services/${id}/operation-logs` | `/api/v1/client/services/{id}/operation_logs` | ⚠ 中（80%） |
| `/v2/client/services/${id}/password-resets` | `/api/v1/client/services/{id}/password_resets` | ⚠ 中（80%） |
| `/v2/client/services/${id}/power-actions` | `/api/v1/client/services/{id}/power_actions` | ⚠ 中（80%） |
| `/v2/client/services/${id}/power-status` | `/api/v1/client/services/{id}/module_status` | ⚠ 中（60%） |
| `/v2/client/services/${id}/reinstallations` | `/api/v1/client/services/{id}/reinstallations` | ⚠ 中（75%） |
| `/v2/client/services/${id}/reinstallations/options` | `/api/v1/client/services/{id}/reinstall_options` | ⚠ 中（60%） |
| `/v2/client/services/${id}/remark` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/services/${id}/renewals` | `/api/v1/client/services/{id}/renewals` | ⚠ 中（75%） |
| `/v2/client/services/${id}/renewals/auto` | `/api/v1/client/services/{id}/auto_renew` | ⚠ 中（60%） |
| `/v2/client/services/${id}/runtime` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/services/${id}/security-groups` | `/api/v1/client/services/{id}/security_groups` | ⚠ 中（80%） |
| `/v2/client/services/${id}/security-groups/${groupId}` | `/api/v1/client/services/{id}/security_groups` | ⚠ 中（80%） |
| `/v2/client/services/${id}/security-groups/${groupId}/apply` | `/api/v1/client/services/{id}/security_groups/{gid}/apply` | ⚠ 中（83%） |
| `/v2/client/services/${id}/security-groups/${groupId}/rules` | `/api/v1/client/services/{id}/security_groups/{gid}/rules` | ⚠ 中（83%） |
| `/v2/client/services/${id}/security-groups/${groupId}/rules/${ruleId}` | `/api/v1/client/services/{id}/security_groups/{gid}/rules` | ⚠ 中（83%） |
| `/v2/client/services/${id}/traffic-packages` | `/api/v1/client/services/{id}/traffic_packages` | ⚠ 中（80%） |
| `/v2/client/services/${id}/traffic-packages/orders` | `/api/v1/client/services/{id}/traffic_packages` | ⚠ 中（67%） |
| `/v2/client/services/${id}/traffic-packages/quote` | `/api/v1/client/services/{id}/traffic_packages` | ⚠ 中（67%） |
| `/v2/client/services/${id}/vnc` | `/api/v1/client/services/{id}/vnc_ticket` | ⚠ 中（60%） |
| `/v2/client/services/grouped-overview` | `/api/v1/client/services/overview` | ⚠ 中（75%） |
| `/v2/client/sms/access-info` | `/api/v1/client/sms/access_info` | ✅ 高 |
| `/v2/client/sms/anti-abuse/events` | `/api/v1/client/sms/settings/anti_abuse/events` | ⚠ 中（83%） |
| `/v2/client/sms/messages` | `/api/v1/client/sms/messages` | ✅ 高 |
| `/v2/client/sms/messages/aggregates` | `/api/v1/client/sms/messages/aggregates` | ✅ 高 |
| `/v2/client/sms/overview` | `/api/v1/client/referral/overview` | ⚠ 中（67%） |
| `/v2/client/sms/packages` | `/api/v1/client/sms/packages` | ✅ 高 |
| `/v2/client/sms/packages/${id}/transactions` | `/api/v1/client/sms/packages/{id}/transactions` | ⚠ 中（80%） |
| `/v2/client/sms/send-options` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/sms/settings/anti-abuse` | `/api/v1/client/sms/settings/anti_abuse` | ✅ 高 |
| `/v2/client/sms/settings/smart-check` | `/api/v1/client/sms/settings/smart_check` | ✅ 高 |
| `/v2/client/sms/signatures` | `/api/v1/client/sms/signatures` | ✅ 高 |
| `/v2/client/sms/signatures/${id}` | `/api/v1/client/sms/signatures` | ⚠ 中（75%） |
| `/v2/client/sms/signatures/${id}/offlinings` | `/api/v1/client/sms/signatures` | ⚠ 中（60%） |
| `/v2/client/sms/signatures/${id}/submissions` | `/api/v1/client/sms/signatures` | ⚠ 中（60%） |
| `/v2/client/sms/signatures/${id}/upstream-syncs` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/sms/smart-check/events` | `/api/v1/client/sms/settings/smart_check/events` | ⚠ 中（83%） |
| `/v2/client/sms/test-sends` | `/api/v1/client/sms/test_sends` | ✅ 高 |
| `/v2/client/tickets` | `/api/v1/client/tickets` | ✅ 高 |
| `/v2/client/tickets/${id}` | `/api/v1/client/tickets` | ⚠ 中（67%） |
| `/v2/client/tickets/${id}/closures` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/tickets/${id}/replies` | `/api/v1/client/tickets/{id}/replies` | ⚠ 中（75%） |
| `/v2/client/tickets/${id}/replies/${replyId}/recalls` | `/api/v1/client/tickets/{id}/replies` | ⚠ 中（60%） |
| `/v2/client/tickets/service-options` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/tickets/upload-images` | `（无对应）` | ❌ 低（50%） |
| `/v2/client/verification/close` | `/api/v1/client/verification` | ⚠ 中（67%） |
| `/v2/client/verification/fee-config` | `/api/v1/client/verification/fee_config` | ✅ 高 |
| `/v2/client/verification/init` | `/api/v1/client/verification` | ⚠ 中（67%） |
| `/v2/client/verification/qrcode` | `/api/v1/client/verification` | ⚠ 中（67%） |
| `/v2/client/verification/restart` | `/api/v1/client/verification` | ⚠ 中（67%） |
| `/v2/client/verification/status` | `/api/v1/client/verification` | ⚠ 中（67%） |
| `/v2/client/vnc-tokens/${token}` | `（无对应）` | ❌ 低（50%） |
| `/v2/site/config` | `/api/v1/site/config` | ✅ 高 |

**合计**：114 条旧路径 —— 高置信 24，中置信 69，无对应 21。
