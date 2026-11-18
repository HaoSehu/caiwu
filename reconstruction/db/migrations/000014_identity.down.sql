-- 回滚 identity 域（按依赖逆序 DROP）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用

DROP TABLE IF EXISTS identity_admin_login_logs;
DROP TABLE IF EXISTS identity_member_level_group_discounts;
DROP TABLE IF EXISTS identity_verification_histories;
DROP TABLE IF EXISTS identity_user_notifications;
DROP TABLE IF EXISTS identity_user_accounts;
-- identity_users 对 member_levels 有外键、对自身有自引用外键，需先于等级表删除
DROP TABLE IF EXISTS identity_users;
DROP TABLE IF EXISTS identity_admin_user_roles;
DROP TABLE IF EXISTS identity_admin_users;
DROP TABLE IF EXISTS identity_roles;
DROP TABLE IF EXISTS identity_member_levels;
