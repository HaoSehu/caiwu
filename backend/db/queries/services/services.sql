-- services 域：服务动作的写路径（改名/备注、自动续费、批量自定义主机名）
--
-- 结构真源：db/migrations/000011_catalog.up.sql 的 catalog_services。
--   本文件不建表、不改表；只对既有列做窄口子 UPDATE。
--
-- 为什么单独一个查询文件而不是并进 db/queries/catalog/：
--   读模型（列表/详情/到期扫描）归 catalog 域，写动作（改名、自动续费开关、
--   运营批量改主机名）归 services 域。两边的调用方与测试口径不同，混在一个
--   文件里会让「这条 UPDATE 谁在调」需要翻全仓才能回答。
--
-- 不变量（改动前必读）：
--   · `catalog_services` 属交易四表，**无 deleted_at**，不要给它加软删条件。
--   · 金额列 amount_cents 是 BIGINT 分，本文件不碰金额，任何换算都属账务规则。
--   · 时间列 DATETIME(3)，由驱动按 UTC 解析；`updated_at` 一律由调用方传入，
--     不用 UTC_TIMESTAMP()——sqlc 的 MySQL 解析器不认这个函数（全仓已有先例：
--     billing/client_ops.sql 的同类写法会直接让 generate 失败）。
--   · `provision_data` 是 JSON NULL；JSON_SET 遇 NULL 会返回 NULL，因此必须
--     COALESCE 成空对象再写，否则「给没有开通数据的服务设主机名」会把整块
--     provision_data 悄悄清成 NULL（凭据一起没了）。
--   · 批量主机名是**整键替换**：只动 `$.custom_hostname` 及其三个审计伴随键，
--     其余键原样保留（上游实例 id、加密凭据引用等都在里面）。

-- name: UpdateServiceBasic :execrows
-- 改服务名称/备注（客户端 PATCH /client/services/{id}）。
--
-- 调用方要注意：
--   · 归属校验**不在 SQL 里做**（`AND user_id = ?` 看似更安全，但管理端与
--     调度器也要复用同一条语句，把归属写死会逼出第二份 UPDATE）。归属由
--     服务层先读后判，读与写在同一个事务外也可接受：多改一次名字不是资金风险。
--   · `name` 传空串表示**不改**，由调用方在进 SQL 前把「不可空列」的语义收敛好；
--     本查询不做 COALESCE，避免「想清空却清不掉」与「不想改却被清空」的歧义。
--   · 受影响行数 0 有两义（不存在 / 值未变化），调用方必须先用 GetByID 判存在性，
--     不能拿 rows==0 当 404。
UPDATE catalog_services
SET name       = sqlc.arg('name'),
    remark     = sqlc.arg('remark'),
    updated_at = sqlc.arg('updated_at')
WHERE id = sqlc.arg('id');

-- name: UpdateServiceAutoRenew :execrows
-- 开关自动续费（客户端 PATCH /client/services/{id}/auto_renew）。
--
-- 只改 auto_renew 与 updated_at：不动 expires_at、不动 status。
-- 「开启自动续费」只是登记意愿，真正的扣费由调度器按余额充足度执行；
-- 在开关时顺手改到期时间会让「开关成功但没扣到钱」变成一台白嫖的机器。
UPDATE catalog_services
SET auto_renew = sqlc.arg('auto_renew'),
    updated_at = sqlc.arg('updated_at')
WHERE id = sqlc.arg('id');

-- name: SetServiceCustomHostname :execrows
-- 写入自定义主机名（运营批量维护，adminBatchUpdateServiceHostnames）。
--
-- 三个审计伴随键与旧系统 `ServiceHostname::writeCustomHostname` 一致
-- （custom_hostname_updated_at / _by_admin_id / _by_admin_name），
-- 便于旧前端与排障脚本按同一套键读。
--
-- `hostname` 可以是空串吗？**不可以**——清空走 DeleteServiceCustomHostname。
-- 空串写进 JSON 会让「有 custom_hostname 键但为空」被 `hasCustom()` 判成 false
-- 却又在 `JSON_EXTRACT IS NOT NULL` 判成 true，两种判据打架。
UPDATE catalog_services
SET provision_data = JSON_SET(
        COALESCE(provision_data, JSON_OBJECT()),
        '$.custom_hostname', CAST(sqlc.arg('hostname') AS CHAR(255)),
        '$.custom_hostname_updated_at', CAST(sqlc.arg('hostname_updated_at') AS CHAR(32)),
        '$.custom_hostname_updated_by_admin_id', CAST(sqlc.arg('admin_id') AS UNSIGNED),
        '$.custom_hostname_updated_by_admin_name', CAST(sqlc.arg('admin_name') AS CHAR(100))
    ),
    updated_at = sqlc.arg('updated_at')
WHERE id = sqlc.arg('id');

-- name: DeleteServiceCustomHostname :execrows
-- 清空自定义主机名：删键而不是写空串（理由见 SetServiceCustomHostname）。
--
-- JSON_REMOVE 对不存在的键是幂等的（不报错），因此对「本来就没有主机名」的
-- 服务执行也不会失败——这正是运营批量清空时需要的语义。
UPDATE catalog_services
SET provision_data = JSON_REMOVE(
        COALESCE(provision_data, JSON_OBJECT()),
        '$.custom_hostname',
        '$.custom_hostname_updated_at',
        '$.custom_hostname_updated_by_admin_id',
        '$.custom_hostname_updated_by_admin_name'
    ),
    updated_at = sqlc.arg('updated_at')
WHERE id = sqlc.arg('id');

-- ─────────────────────────────────────────────────────────────
-- 批量读取（运营批量维护主机名）
-- ─────────────────────────────────────────────────────────────

-- name: GetServicesByIDs :many
-- 按 ID 集合批量读服务实例。
--
-- 为什么不用 200 次点查：批量接口一次最多 200 条，逐条 Get 会打 200 次往返，
-- 且每条都是一次独立的连接借还。IN 列表全部走 `sqlc.slice('ids')` 参数展开
-- （不是字符串拼接），注入面为零。
--
-- 调用方要注意：
--   · 返回**不含** provision_data 之外的大字段吗？——含。批量主机名需要读
--     provision_data 里的 custom_hostname 做「是否变化」判定，这也是本查询
--     唯一的使用者；不做字段裁剪是因为裁掉它就得再点查一次，反而更慢。
--   · **缺失的 ID 不出现在结果里**（SQL 的 IN 语义天然如此），调用方按
--     「查不到 = 不存在」判定；补零值会让脏数据通过存在性检查。
SELECT id, user_id, product_id, order_id, invoice_id, name, domain,
       billing_cycle, amount_cents, locked_pricing, renew_coupon_id,
       renew_coupon_snapshot, status, provision_data, expires_at,
       auto_renew, suspended_reason, created_at, updated_at, remark,
       operator, trace_id, provision_lease_token, provision_lease_until,
       provision_attempts
FROM catalog_services
WHERE id IN (sqlc.slice('ids'));
