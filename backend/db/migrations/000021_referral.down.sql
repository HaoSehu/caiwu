-- 回滚 referral 域（三表互不引用、均无域内/跨域外键，DROP 顺序不敏感；
-- 仍按业务依赖逆序：流水 → 奖励 → 提现）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用。
-- 不 DROP referral_accounts：本迁移未创建它（见 00021_referral.up.sql 文件头注记）。

DROP TABLE IF EXISTS referral_referral_account_logs;
DROP TABLE IF EXISTS referral_referral_rewards;
DROP TABLE IF EXISTS referral_referral_withdrawals;
