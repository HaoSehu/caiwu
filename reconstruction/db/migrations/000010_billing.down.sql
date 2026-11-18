-- 回滚 billing 域（按依赖逆序 DROP）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用。
--
-- 顺序依据 00010_billing.up.sql 的外键依赖：
--   billing_recharge_records   → orders / invoices / payments / self
--   billing_payment_callbacks  → payments
--   billing_payments           → invoices / orders
--   billing_invoice_items      → invoices
--   billing_invoices           → orders / self / coupons / user_coupons
--   billing_orders             → coupons / user_coupons
--   billing_user_coupons       → coupons
--   billing_coupons            ↔ billing_coupon_campaigns 为循环引用
--     （fk_coupon_campaign / fk_campaign_last_coupon）。
--     两张表在**同一条 DROP TABLE** 中删除，MySQL 会先解依赖再删，
--     无需先 ALTER ... DROP FOREIGN KEY（实测 8.0.29 通过）。
--     这同时保证「down 可重复执行」：表已不存在时 IF EXISTS 直接跳过。
--
-- billing_account_transactions 无外键，最先删（保持与 up 相反的顺序）。

DROP TABLE IF EXISTS billing_account_transactions;

DROP TABLE IF EXISTS billing_recharge_records;

DROP TABLE IF EXISTS billing_payment_callbacks;

DROP TABLE IF EXISTS billing_payments;

DROP TABLE IF EXISTS billing_invoice_items;

DROP TABLE IF EXISTS billing_invoices;

DROP TABLE IF EXISTS billing_orders;

DROP TABLE IF EXISTS billing_user_coupons;

DROP TABLE IF EXISTS billing_coupons, billing_coupon_campaigns;
