-- provisioning 域：开通尝试证据链 / 连接快照 / 运行态快照
--
-- 结构真源：db/migrations/000012_provisioning.up.sql（列名以它为准，不猜）
--
-- 约束与裁决（与迁移文件头一致，改动前先读那一节）：
--   - 三张表**都没有 deleted_at**：开通尝试是 append-only 证据链，两张快照是
--     「每服务一行」的覆盖写表。所以本文件里没有、也不该出现 `deleted_at IS NULL`。
--   - 三张表**都没有金额列**，本域不做任何最小单位换算。
--   - `secret_encrypted` 是 MEDIUMBLOB 的 cw1 信封密文，本层**不做任何加解密 /
--     编码转换**：原样取出、原样写回，解密只在 service 层拿密钥做。
--     （sqlc 在 mysql 引擎下把 MEDIUMBLOB 映射成 sql.NullString 而不是 []byte；
--     Go 的 string 是字节容器，[]byte ↔ string 无损，因此这里仍然没有任何编码
--     转换。但**不要**把它当文本处理——不要 trim、不要大小写、不要拼日志。）
--   - 时间列一律 DATETIME(3)，由驱动按 UTC 解析；本层不做时区换算。
--   - 跨域的 service_id / service_upstream_binding_id / plugin_id 只有 ID 没有 FK，
--     孤儿行由应用层与 ETL 校验，不能指望数据库报错兜底。
--
-- 命名：`-- name: <GoMethod> :one|:many|:exec|:execresult`
-- upsert 与 CAS 全部用 `sqlc.arg()` 命名参数：同一个值在 INSERT 与 UPDATE 两段里
-- 只生成一个字段，避免 `..._2` 成对参数被调用方漏传/错传。

-- ─────────────────────────────────────────────────────────────
-- 1. 开通尝试（append-only 证据链）
-- ─────────────────────────────────────────────────────────────

-- name: InsertAttempt :execresult
-- 为什么需要：每次开通/续费/升配/流量包调用上游都要留一行请求应答摘要，
-- 供 retryFailedProvision 与人工排查回放。业务状态机**不**在本表（迁移头 §3）。
--
-- 调用方要注意：
--   · **失败尝试必须用独立事务提交**——与业务变更同事务时，回滚会把失败证据
--     一起吞掉；成功尝试才应与状态机变更同事务，保证「证据与状态同生共死」。
--   · `attempt_status` 恒由写入端显式赋值（列无默认值、无 CHECK）：常用
--     success / failed / recorded。值域不被数据库约束，写错只能靠审查兜住。
--   · request_meta_json / response_meta_json **禁止**放凭据明文（迁移头 §3.2）。
--   · created_at / updated_at 走列默认值，不要显式传时刻。
--   · 返回 sql.Result：取 LastInsertId() 作为尝试 id，供 MarkAttemptStatus 使用。
INSERT INTO provisioning_service_provision_attempts (
    service_id,
    service_upstream_binding_id,
    plugin_id,
    provider_key,
    action,
    attempt_status,
    trace_id,
    request_meta_json,
    response_meta_json,
    error_code,
    error_message,
    attempted_at
) VALUES (
    sqlc.arg('service_id'),
    sqlc.arg('service_upstream_binding_id'),
    sqlc.arg('plugin_id'),
    sqlc.arg('provider_key'),
    sqlc.arg('action'),
    sqlc.arg('attempt_status'),
    sqlc.arg('trace_id'),
    sqlc.arg('request_meta_json'),
    sqlc.arg('response_meta_json'),
    sqlc.arg('error_code'),
    sqlc.arg('error_message'),
    sqlc.arg('attempted_at')
);

-- name: GetAttemptByID :one
-- 为什么需要：按 id 取完整证据行——主要用于 CAS 抢占失败（MarkAttemptStatus
-- 返回 0 行）后重读，判断被谁先落成了终态。
--
-- 调用方要注意：request/response JSON 可能含订单号、上游实例标识，
-- 属于内部排障数据，**不得**直接序列化进用户可见的 API 响应。
SELECT id,
       service_id,
       service_upstream_binding_id,
       plugin_id,
       provider_key,
       action,
       attempt_status,
       trace_id,
       request_meta_json,
       response_meta_json,
       error_code,
       error_message,
       attempted_at,
       created_at,
       updated_at
FROM provisioning_service_provision_attempts
WHERE id = ?;

-- name: ListAttemptsByService :many
-- 为什么需要：管理端按服务回放开通历史（时间倒序），也是 ETL 对账入口。
--
-- 调用方要注意：
--   · 分页用 LIMIT/OFFSET，**不用** SQL_CALC_FOUND_ROWS；总数另行 COUNT。
--   · 排序必须带 `id DESC` 兜底：created_at 是 DATETIME(3)，同毫秒多条尝试会
--     并列，只按时间排序会导致分页跳行/重行。
--   · 有意**不选** request_meta_json / response_meta_json：列表页只要结论与错误
--     摘要，整包 JSON 会让一页响应体膨胀；要看完整请求证据按 id 调 GetAttemptByID。
--   · 本查询不按 action 过滤；要按动作筛选请另加 `action = ?` 的查询以命中
--     idx_service_action_time，不要在这个查询上叠可选条件（会让执行计划退化）。
--   · service_id 可空（旧 FK 为 SET NULL），等值匹配天然不返回 NULL 行。
SELECT id,
       service_id,
       service_upstream_binding_id,
       plugin_id,
       provider_key,
       action,
       attempt_status,
       trace_id,
       error_code,
       error_message,
       attempted_at,
       created_at
FROM provisioning_service_provision_attempts
WHERE service_id = ?
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountAttemptsByService :one
-- 为什么需要：`ListAttemptsByService` 用 LIMIT/OFFSET 分页，
-- 分页元数据（total）必须由独立 COUNT 给出；SQL_CALC_FOUND_ROWS 已废弃。
--
-- 调用方要注意：
--   · service_id 可空（旧 FK 为 SET NULL），等值匹配天然不返回 NULL 行；
--   · 与 ListAttemptsByService 使用**同一** WHERE 条件，否则会出现
--     「最后一页之后仍显示有数据」。
SELECT COUNT(*) FROM provisioning_service_provision_attempts WHERE service_id = ?;

-- name: MarkAttemptStatus :execresult
-- 为什么需要：把一次「已记录、结果待定」的尝试落成终态（recorded → success /
-- failed），或补 settle 上游异步回调的结果。
--
-- 调用方要注意：
--   · 这是迁移头「append-only，repository 只暴露 Insert」的**唯一窄口子**，
--     改这里前先读迁移头 §3。口子只允许 CAS 断言前置状态，
--     绝不提供无条件 UPDATE / DELETE。
--   · **必须在事务内调用**；返回受影响行数 0 表示前置状态已被别人改掉或 id 不存在，
--     调用方必须用 GetAttemptByID 重读后决定是否放弃，**不要**盲目重试成覆盖写。
--   · 只允许单向前进（recorded → success/failed）；把前置状态作为参数传进来，
--     success/failed 之间互改就会命中 0 行。
--   · SET 段是整包替换：调用方必须传本次落定后的完整结论。落成 success 时
--     error_code / error_message 传 NULL 清掉旧错误，避免「成功却带错误码」。
--   · updated_at 恒写 CURRENT_TIMESTAMP(3)，审计时可据此判断最后一次落定时间。
UPDATE provisioning_service_provision_attempts
SET attempt_status     = sqlc.arg('to_status'),
    response_meta_json = sqlc.arg('response_meta_json'),
    error_code         = sqlc.arg('error_code'),
    error_message      = sqlc.arg('error_message'),
    attempted_at       = sqlc.arg('attempted_at'),
    updated_at         = CURRENT_TIMESTAMP(3)
WHERE id = sqlc.arg('id')
  AND attempt_status = sqlc.arg('from_status');

-- ─────────────────────────────────────────────────────────────
-- 2. 服务连接快照（每服务每连接类型一行）
-- ─────────────────────────────────────────────────────────────

-- name: GetConnectionSnapshotByService :one
-- 为什么需要：上游探测 / 同步 / 展示都要拿某个服务当前的连接端点与凭据信封。
--
-- 调用方要注意：
--   · `connection_type` 是唯一键 uk_service_connection_type(service_id,
--     connection_type) 的第二列，**必须一并传入**（现有写入路径固定 'default'）。
--     只按 service_id 查无法在多连接扩展位下定行，故本查询不接受单列条件。
--   · `secret_encrypted` 原样返回 cw1 信封，可能为 NULL：NULL = 尚未配置凭据，
--     与「配了但打不开」是两种状态（ENCRYPTED-SECRETS §2.1 S5）。
--     **禁止**写日志、进错误信息、序列化到任何对外 API 响应。
--   · `connection_json` 是业务明细（hostname/assigned_ips 等），旧数据曾混入
--     凭据旁路，读侧不要假定里面一定没有敏感字段。
SELECT id,
       service_id,
       service_upstream_binding_id,
       plugin_id,
       provider_key,
       connection_type,
       hostname,
       ip_address,
       port,
       connection_json,
       secret_encrypted,
       has_secret_json,
       checked_at,
       created_at,
       updated_at
FROM provisioning_service_connection_snapshots
WHERE service_id = ?
  AND connection_type = ?;

-- name: UpsertConnectionSnapshot :execresult
-- 为什么需要：上游同步是「有则覆盖、无则新建」，靠唯一键
-- uk_service_connection_type 做幂等锚点，一次往返完成（旧代码 updateOrInsert
-- 的等价语义，见迁移头 §1 注释）。缺这个唯一键并发同步会写出重复行。
--
-- 调用方要注意：
--   · **必须在事务内调用**；同一服务/连接类型的并发同步会在此行上互相等待，
--     不要在持锁期间调上游 HTTP（长事务会拖垮整个同步队列）。
--   · 除 `secret_encrypted` 外所有列都是整包替换：不下发的字段会写回 NULL，
--     调用方必须传当前**完整**状态，而不是只传差异字段。
--   · `secret_encrypted` 是唯一例外，用 COALESCE 保护：传 NULL 表示
--     「本次不同步凭据」，保留库里已有密文。要**清空**凭据不允许走本查询
--     （NULL 与「有密文」是两种业务状态，清空需要单独审批的显式语句）。
--   · 写入的密文必须满足 CHECK：NULL 或 OCTET_LENGTH >= 40 的 cw1 信封。
--     空串 / 短 blob 会被数据库拒绝，本层不做填充或截断。
--   · `has_secret_json` 是派生投影（只含「某凭据键是否存在」的布尔），必须由
--     调用方按解密后的键集合重建，不要拿现成值回填。
--   · 不使用 `VALUES(col)` / 行别名语法：前者在 MySQL 8.0.20+ 已废弃，
--     后者 sqlc 解析不了；命名参数同时让插入/更新两段共用一个字段。
INSERT INTO provisioning_service_connection_snapshots (
    service_id,
    service_upstream_binding_id,
    plugin_id,
    provider_key,
    connection_type,
    hostname,
    ip_address,
    port,
    connection_json,
    secret_encrypted,
    has_secret_json,
    checked_at,
    created_at,
    updated_at
) VALUES (
    sqlc.arg('service_id'),
    sqlc.arg('service_upstream_binding_id'),
    sqlc.arg('plugin_id'),
    sqlc.arg('provider_key'),
    sqlc.arg('connection_type'),
    sqlc.arg('hostname'),
    sqlc.arg('ip_address'),
    sqlc.arg('port'),
    sqlc.arg('connection_json'),
    sqlc.arg('secret_encrypted'),
    sqlc.arg('has_secret_json'),
    sqlc.arg('checked_at'),
    CURRENT_TIMESTAMP(3),
    CURRENT_TIMESTAMP(3)
)
ON DUPLICATE KEY UPDATE
    service_upstream_binding_id = sqlc.arg('service_upstream_binding_id'),
    plugin_id                   = sqlc.arg('plugin_id'),
    provider_key                = sqlc.arg('provider_key'),
    hostname                    = sqlc.arg('hostname'),
    ip_address                  = sqlc.arg('ip_address'),
    port                        = sqlc.arg('port'),
    connection_json             = sqlc.arg('connection_json'),
    secret_encrypted            = COALESCE(sqlc.arg('secret_encrypted'), secret_encrypted),
    has_secret_json             = sqlc.arg('has_secret_json'),
    checked_at                  = sqlc.arg('checked_at'),
    updated_at                  = CURRENT_TIMESTAMP(3);

-- ─────────────────────────────────────────────────────────────
-- 3. 服务运行态快照（每服务一行）
-- ─────────────────────────────────────────────────────────────

-- name: GetRuntimeSnapshotByService :one
-- 为什么需要：列表/详情展示上游状态与资源规格，也是同步任务判断
-- 「是否超期未同步」的读取入口（配合 idx_plugin_synced）。
--
-- 调用方要注意：
--   · `status_key` 是上游自定义字符串（running/suspended/...），**不是**本系统
--     枚举，不要在 Go 侧 switch 出全量分支——未知值必须能原样透传与展示。
--   · 三份 JSON（resource/metrics/snapshot）结构由上游决定，本层不校验；
--     对外 API 需裁剪后再下发，别把 snapshot_json 原样吐给前端。
--   · synced_at 为 NULL 表示从未同步成功过，与「同步过但上游没给状态」不同。
SELECT id,
       service_id,
       service_upstream_binding_id,
       plugin_id,
       provider_key,
       status_key,
       status_text,
       resource_json,
       metrics_json,
       snapshot_json,
       synced_at,
       created_at,
       updated_at
FROM provisioning_service_runtime_snapshots
WHERE service_id = ?;

-- name: UpsertRuntimeSnapshot :execresult
-- 为什么需要：运行态同步以 service_id 为幂等键（uk_service）覆盖写，每服务仅一行，
-- 避免状态同步写出重复行（迁移头 §2）。
--
-- 调用方要注意：
--   · **必须在事务内调用**；与连接快照同理，不要在事务里做上游 HTTP。
--   · 所有列整包替换，不下发的字段写回 NULL，调用方要传当前完整状态。
--     `provider_key` / `service_upstream_binding_id` / `plugin_id` 最容易漏传，
--     漏传会把归属抹成 NULL，之后按 plugin 的同步筛选就再也捞不到这行。
--   · `synced_at` 语义是「本次同步**成功**的时间」。同步失败时**不要**调用本查询，
--     否则旧的 synced_at 会被覆盖成失败时刻，掩盖真实超期状态。
--   · 同样不用 VALUES()/行别名，原因见 UpsertConnectionSnapshot。
INSERT INTO provisioning_service_runtime_snapshots (
    service_id,
    service_upstream_binding_id,
    plugin_id,
    provider_key,
    status_key,
    status_text,
    resource_json,
    metrics_json,
    snapshot_json,
    synced_at,
    created_at,
    updated_at
) VALUES (
    sqlc.arg('service_id'),
    sqlc.arg('service_upstream_binding_id'),
    sqlc.arg('plugin_id'),
    sqlc.arg('provider_key'),
    sqlc.arg('status_key'),
    sqlc.arg('status_text'),
    sqlc.arg('resource_json'),
    sqlc.arg('metrics_json'),
    sqlc.arg('snapshot_json'),
    sqlc.arg('synced_at'),
    CURRENT_TIMESTAMP(3),
    CURRENT_TIMESTAMP(3)
)
ON DUPLICATE KEY UPDATE
    service_upstream_binding_id = sqlc.arg('service_upstream_binding_id'),
    plugin_id                   = sqlc.arg('plugin_id'),
    provider_key                = sqlc.arg('provider_key'),
    status_key                  = sqlc.arg('status_key'),
    status_text                 = sqlc.arg('status_text'),
    resource_json               = sqlc.arg('resource_json'),
    metrics_json                = sqlc.arg('metrics_json'),
    snapshot_json               = sqlc.arg('snapshot_json'),
    synced_at                   = sqlc.arg('synced_at'),
    updated_at                  = CURRENT_TIMESTAMP(3);
