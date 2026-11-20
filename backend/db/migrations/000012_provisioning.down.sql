-- 回滚 provisioning 域（按依赖逆序）
-- 注意：生产环境不自动执行 down；仅在测试/演练环境使用
--
-- 顺序依据：本迁移三张表之间**没有外键**（跨域一律不建 FK，见 up.sql 裁决 2），
-- 因此按建表逆序释放即可；证据链表最后创建，最先 DROP。

DROP TABLE IF EXISTS provisioning_service_provision_attempts;
DROP TABLE IF EXISTS provisioning_service_runtime_snapshots;
DROP TABLE IF EXISTS provisioning_service_connection_snapshots;
