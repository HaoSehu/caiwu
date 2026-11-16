-- 回滚 finance 域（按依赖倒序）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用

DROP TABLE IF EXISTS finance_refund_allocations;
DROP TABLE IF EXISTS finance_refunds;
DROP TABLE IF EXISTS finance_reconciliation_diffs;
DROP TABLE IF EXISTS finance_operations;
DROP TABLE IF EXISTS finance_consumptions;
DROP TABLE IF EXISTS finance_funding_lots;
DROP TABLE IF EXISTS finance_ledger_entries;
DROP TABLE IF EXISTS finance_accounts;
