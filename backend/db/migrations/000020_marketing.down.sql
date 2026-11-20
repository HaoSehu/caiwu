-- 回滚 marketing 域（按依赖逆序）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用
-- 本域四表之间无外键，也无被本域其它表引用的域内父表；
-- 仅 marketing_release_rollouts / marketing_release_events 逻辑引用 catalog 域，故先删事件账本。

DROP TABLE IF EXISTS marketing_release_events;
DROP TABLE IF EXISTS marketing_release_rollouts;
DROP TABLE IF EXISTS marketing_promotion_ambassadors;
