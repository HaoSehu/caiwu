-- 回滚 sms 域（按依赖逆序）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用

DROP TABLE IF EXISTS sms_anomaly_events;
DROP TABLE IF EXISTS sms_guard_events;
DROP TABLE IF EXISTS sms_provider_templates;
DROP TABLE IF EXISTS sms_templates;
DROP TABLE IF EXISTS sms_signatures;
DROP TABLE IF EXISTS sms_payg_charges;
DROP TABLE IF EXISTS sms_pack_transactions;
DROP TABLE IF EXISTS sms_resource_packs;
DROP TABLE IF EXISTS sms_package_skus;
DROP TABLE IF EXISTS sms_channel_routes;
DROP TABLE IF EXISTS sms_accounts;
DROP TABLE IF EXISTS sms_channels;
DROP TABLE IF EXISTS sms_pricing_rules;
