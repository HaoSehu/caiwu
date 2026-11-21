-- plugin 域查询：插件注册表 + 插件配置 + 运行时日志
--
-- 结构真源：db/migrations/000022_plugin.up.sql（列名、类型、唯一键均以它为准）。
-- 本文件只覆盖 `admin/integration_plugins` 这一批端点用到的读写路径：
--   - 注册表读取（列表 / 单条 / 按域取已启用条数）
--   - 配置读取与写入（config_json 非敏感部分 + has_secret_json 投影）
--   - 运行时日志分页（按插件 + 可选 status）
--
-- 本域约束（写查询时逐条遵守）：
--   - 本域**无金额列**（迁移 000022 建模裁决 1），无可搬运的 `*_cents`。
--   - 两张表（plugins / configs）**均无 deleted_at**：不是软删域，停用用 status=0。
--     因此本文件所有查询都不带 `deleted_at IS NULL`——不是遗漏。
--   - `secret_json` 是**整块密文**（LONGTEXT）。**任何查询都不选它**：
--     本文件只读 `has_secret_json` 布尔投影（"配没配"），不读密钥内容。
--     写入侧本批也只写 config_json，见 UpsertPluginConfigNonSecret 的注释。
--   - 时间列 DATETIME(3)，UTC 存储；驱动按 UTC 解析，SQL 内不做时区换算。
--   - 唯一键冲突（uk_domain_slug / uk_domain_key）一律不吞：
--     本文件不含 INSERT 注册表，故无 1062 翻译义务。

-- name: ListPlugins :many
-- 管理端插件列表（**不分页**：契约 adminListIntegrationPlugins 的响应是
-- `{data: IntegrationPlugin[]}`，没有 total/page；插件总量是人工维护量级）。
--
-- 排序 (domain ASC, slug ASC) 与 uk_domain_slug 一致：同一份数据在两端
-- 呈现同样次序，管理端「按域分组」的折叠顺序也可复现。
--
-- 调用方注意：
--   1. **不选** `config_schema_json`（体积大，列表不渲染表单）与 `secret_json`；
--      详情页的表单 schema 走 GetPluginConfigSchema。
--   2. `manifest_hash` 可空（旧库未扫描过），调用方按「空 = 未登记指纹」处理。
--   3. domain 用 sqlc.arg + 空串哨兵表达「不过滤」：`domain = ''` 不是合法取值
--      （表上有 ck_plugin_domain），因此可以安全地做「空串即全部」。
SELECT id, domain, slug, plugin_key, name, version, manifest_hash,
       entry_class, capabilities_json, status,
       installed_at, enabled_at, disabled_at,
       created_at, updated_at
FROM plugin_integration_plugins
WHERE (sqlc.arg('domain') = '' OR domain = sqlc.arg('domain'))
ORDER BY domain ASC, slug ASC;

-- name: GetPluginByID :one
-- 按主键读插件。管理端配置读/写、运行日志三条路径的前置读取都走它。
--
-- 选 `config_schema_json`（与 ListPlugins 不同）：配置端点要据此派生字段清单，
-- 而 schema 是表单定义（几十行 JSON 量级），单条读取的代价可以忽略。
-- 列表端点不选它——一页 20+ 个插件的 schema 会让响应体膨胀数倍。
--
-- 调用方注意：不过滤 status——停用插件必须可读可编辑（管理员要能重新启用）。
-- 无行返回 sql.ErrNoRows，由适配器翻译成域哨兵 ErrNotFound。
SELECT id, domain, slug, plugin_key, name, version, manifest_hash,
       provider_class, entry_class, capabilities_json, config_schema_json,
       status, installed_at, enabled_at, disabled_at,
       installed_by, enabled_by, source_hash, created_at, updated_at
FROM plugin_integration_plugins
WHERE id = ?;

-- name: GetPluginByDomainSlug :one
-- 按 (domain, slug) 读插件。扫码/升级按清单定位注册表行时用（uk_domain_slug）。
SELECT id, domain, slug, plugin_key, name, version, manifest_hash,
       provider_class, entry_class, capabilities_json,
       status, installed_at, enabled_at, disabled_at,
       installed_by, enabled_by, source_hash, created_at, updated_at
FROM plugin_integration_plugins
WHERE domain = ? AND slug = ?;

-- name: GetEnabledPluginInDomain :one
-- 取同域内**另一条**已启用插件（单启用域互斥校验的前置查询）。
--
-- 本查询**不加** FOR UPDATE：调用方必须在写事务里先对目标行加锁
-- （GetPluginByIDForUpdate），再执行本查询；行锁在目标行上，本查询只读快照。
-- 这里不用 `LIMIT 1` 之外的排序手段——`ORDER BY id` 让冲突提示稳定指向
-- 最早启用的那条，与旧系统 `orderBy('id')` 一致（PluginInstaller.php:297）。
--
-- 调用方注意：`exclude_id = 0` 表示「不排除自己」（新建/无目标行时用不到）；
-- 本批只需要「排除自身」语义，故不提供兜底分支。
SELECT id, domain, slug, plugin_key, name, version, manifest_hash,
       entry_class, capabilities_json, status, installed_at, enabled_at,
       disabled_at, created_at, updated_at
FROM plugin_integration_plugins
WHERE domain = sqlc.arg('domain')
  AND status = 1
  AND id <> sqlc.arg('exclude_id')
ORDER BY id ASC
LIMIT 1;

-- name: GetPluginForUpdate :one
-- 按主键读插件并加行锁（写路径专用）。
--
-- **必须在事务内调用**：行锁随事务提交/回滚释放，事务外调用等于没锁
-- （autocommit 下每条语句各自一个事务）。
-- 锁的用途：单启用域互斥（两个管理员同时启用同域两个插件时，
-- 后到者必须看到先到者已提交的 status=1，否则两边都通过校验）。
SELECT id, domain, slug, plugin_key, name, version, manifest_hash,
       provider_class, entry_class, capabilities_json, status,
       installed_at, enabled_at, disabled_at, installed_by, enabled_by,
       created_at, updated_at
FROM plugin_integration_plugins
WHERE id = ?
FOR UPDATE;

-- name: UpdatePluginStatus :execresult
-- 启用/停用插件。
--
-- 三个时间/操作人列用 COALESCE(narg, 原值) 表达「本次不设置则保持原值」：
-- 启用时只传 enabled_at + actor_id，停用时只传 disabled_at。
-- 这样停用**不会清空** enabled_at（迁移列注释：「最近启用时间」是历史痕迹），
-- 也避免把「状态判断」写进 SQL（状态机归域服务，SQL 只落值）。
--
-- 参数全部用 sqlc.arg 命名：同一参数在 SET 里出现多次时，裸 `?` 会让
-- sqlc 生成无意义的 `Column2/Column4/Column6`，调用方只能靠位置硬记。
--
-- 调用方注意：
--   1. 显式写 updated_at：ON UPDATE 只在列值实际变化时生效。
--   2. 不同步 plugin_integration_plugin_bindings.status：旧系统停用会级联置 0
--      （IntegrationPluginService.php:352-363），但本批端点范围不含绑定写，
--      级联策略属产品裁决，登记为已知差异（见任务卡）。
UPDATE plugin_integration_plugins
SET status      = sqlc.arg('status'),
    enabled_at  = COALESCE(sqlc.narg('enabled_at'), enabled_at),
    disabled_at = COALESCE(sqlc.narg('disabled_at'), disabled_at),
    enabled_by  = COALESCE(sqlc.narg('actor_id'), enabled_by),
    updated_at  = sqlc.arg('now')
WHERE id = sqlc.arg('id');

-- name: GetPluginConfigByPluginID :one
-- 读插件配置（1:1，uk_plugin）。
--
-- **不选 secret_json**：密文一旦离开存储就多一份可离线爆破的副本，
-- 而本批的读端点只需要「配没配」（has_secret_json 投影）与脱敏预览。
-- 无行返回 sql.ErrNoRows——"从未保存过配置"是合法状态（不是错误），
-- 适配器翻译成"空配置"由服务层决定如何呈现。
SELECT id, plugin_id, config_json, has_secret_json,
       updated_by, created_at, updated_at
FROM plugin_integration_plugin_configs
WHERE plugin_id = ?;

-- name: UpsertPluginConfigNonSecret :exec
-- 保存**非敏感**配置项。
--
-- 语义边界（本批最重要的一条）：
--   - 只写 config_json，**不触碰 secret_json**：
--     Go 侧当前没有任何加密实现（只有 apauth 的 Decrypt），
--     把明文凭据写进 secret_json 是明确禁止的（迁移列注释「禁止明文」）。
--   - 因此本方法的调用方必须**先拒绝**任何含敏感字段的提交（422），
--     而不是静默丢弃——静默丢弃会让管理员以为凭据已保存。
--
-- # 为什么 ON DUPLICATE KEY UPDATE **不**碰 has_secret_json
--
-- 这是本查询唯一的防损坏设计。`has_secret_json` 是「密文键存在性」的派生投影，
-- 只有**写凭据的一方**（当前不存在，未来是凭据加密写入路径）有资格重算它。
-- 本批既不读密文也不写密文，若在这里顺手覆盖投影，会把旧库里
-- `has_secret_json IS NULL 但 secret_json 非空` 的行（旧系统某些路径没写投影）
-- 永久改成 `{}` —— 从此「配过凭据」这个事实再也没人知道，
-- 管理员会看到空表单并重新录入，而旧密文仍指向已轮换的密钥。
--
-- 代价：新建行必须显式给 `has_secret_json`（INSERT 分支的列里保留它，
-- 传 `{}` 表示「确实没有任何凭据」）。这是准确的，因为新建配置行时
-- 不可能同时存在密文（本批无法写密文）。
--
-- 唯一键 uk_plugin(plugin_id) 用 ON DUPLICATE KEY 保证「不存在则建、存在则改」
-- 的原子性：先查后插在并发下仍会撞键（两个管理员同时首次保存）。
--
-- 用 `VALUES(col)` 而不是 MySQL 8.0.19+ 的别名行（`AS new` + `new.col`）：
-- sqlc v1.31.1 的 MySQL 解析器不接受别名行语法（实测报
-- `syntax error near "AS new"`），而 `VALUES()` 在该解析器下正常。
-- `VALUES()` 在 8.0.20 起被标记为 deprecated（仍可用），
-- 升级 sqlc 解析器后应换成别名行——本文件其余查询风格仍是 VALUES()，
-- 与 db/queries/platform/settings.sql:26 保持一致。
--
-- 调用方注意：updated_at 显式写：ON UPDATE 只在列值实际变化时生效，
-- 而 JSON 列比较在 MySQL 里是按值比较的，同值写入不会触发自动更新。
INSERT INTO plugin_integration_plugin_configs
  (plugin_id, config_json, has_secret_json, updated_by, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
  config_json = VALUES(config_json),
  updated_by  = VALUES(updated_by),
  updated_at  = VALUES(updated_at);

-- name: CountRuntimeLogsByPlugin :one
-- 运行日志分页总数。WHERE 必须与 ListRuntimeLogsByPlugin **逐字一致**，
-- 否则分页元数据与实际条数不符（最后一页凭空多出或缺失）。
--
-- status_csv 是逗号分隔的落库状态串（本批只会传 'ok,failed,timeout' 或
-- 'success' 的形式）；空串表示不过滤。用 FIND_IN_SET 而不是 IN (sqlc.slice)：
-- 后者要求至少一个值，无法表达「不过滤」，调用方就得为两种情形各写一条查询。
-- 这样写还有一个好处：`success`→`ok` 的映射可以在**调用方**做陈旧的
-- 历史值兼容（存量 ETL 过来的行是 success），无需改表。
SELECT COUNT(*)
FROM plugin_integration_plugin_runtime_logs
WHERE plugin_id = ?
  AND (sqlc.arg('status_csv') = '' OR FIND_IN_SET(status, sqlc.arg('status_csv')));

-- name: ListRuntimeLogsByPlugin :many
-- 运行日志分页列表（按 created_at DESC, id DESC）。
--
-- id 兜底排序：created_at 是毫秒精度，同一毫秒内的多条日志
-- 若只按时间排序，LIMIT/OFFSET 翻页会重复或漏出行。
--
-- **不选** request_meta_json / response_meta_json：契约的 PluginRuntimeLog
-- 只需要 request_digest（派生摘要），原文体量大且可能含业务数据。
SELECT id, trace_id, action, status, duration_ms,
       error_code, error_message, created_at
FROM plugin_integration_plugin_runtime_logs
WHERE plugin_id = ?
  AND (sqlc.arg('status_csv') = '' OR FIND_IN_SET(status, sqlc.arg('status_csv')))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: ListRuntimeLogsWithRequestMetaByPlugin :many
-- 与 ListRuntimeLogsByPlugin 同形，但额外取 request_meta_json。
--
-- 单独一条查询的理由：request_digest 是**派生字段**（对入参摘要求 sha256），
-- 而摘要只能由 Go 侧计算。把 request_meta_json 塞进主列表查询会让
-- 「不需要摘要」的调用方也要搬运可能很大的 JSON 列；分开两条，
-- 由 handler 按契约需要决定用哪条——本批固定用这条（契约要求 request_digest
-- 是 required 之外的可选字段，但前端展示它，故必须算）。
--
-- 与 ListRuntimeLogsByPlugin 的 WHERE / ORDER / LIMIT 必须**逐字一致**，
-- 否则「摘要列表」与「总数」会来自不同结果集。
SELECT id, trace_id, action, status, duration_ms,
       error_code, error_message, request_meta_json, created_at
FROM plugin_integration_plugin_runtime_logs
WHERE plugin_id = ?
  AND (sqlc.arg('status_csv') = '' OR FIND_IN_SET(status, sqlc.arg('status_csv')))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;
