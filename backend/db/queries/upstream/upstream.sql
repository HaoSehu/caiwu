-- upstream 域查询：供应商主数据 + 供应商插件绑定
--
-- 结构真源：db/migrations/000013_upstream.up.sql（列名、类型、唯一键均以它为准）。
--
-- 本域约束（写查询时逐条遵守）：
--   - 本域**无金额列**；若二期引入余额快照，一律 `*_cents BIGINT`，禁 DECIMAL/FLOAT。
--   - 两张表**均无 deleted_at**（不是软删域，迁移头部裁决 5）：停用用 status=0，
--     因此本文件所有查询都不带 `deleted_at IS NULL`——不是遗漏。
--   - `secret_json` 是整块 JSON 密文（api_key / web_session_cookie 等）。
--     任何查询都不把它交给列表/日志路径，避免密文扩散；读取密文由下一批
--     单独的凭据访问查询承担（P1 ENCRYPTED-SECRETS）。允许 NULL = 未配置。
--   - 时间列 DATETIME(3)，UTC 存储；驱动按 UTC 解析，SQL 内不做时区换算。
--   - 唯一键冲突（suppliers.uk_code、bindings.uk_supplier_plugin_env）一律不吞：
--     让 MySQL 1062 冒到 service 层映射为 409，禁止 INSERT IGNORE / ON DUPLICATE KEY。

-- name: GetSupplierByID :one
-- 按主键读供应商。管理端详情页与「绑定 → 供应商」反查用。
-- 调用方注意：不过滤 status，停用供应商也要能读到（管理员要能看到并重新启用）。
SELECT id, name, code, contact_name, contact_phone, contact_email, website,
       status, sort_order, notes, created_at, updated_at
FROM upstream_suppliers
WHERE id = ?;

-- name: GetSupplierByCode :one
-- 按 code 读供应商（code 全局唯一，uk_code）。ETL 导入、按编码幂等重放时用。
-- 调用方注意：命中唯一键冲突时不要在这里重试，用本查询先查后插/更新。
SELECT id, name, code, contact_name, contact_phone, contact_email, website,
       status, sort_order, notes, created_at, updated_at
FROM upstream_suppliers
WHERE code = ?;

-- name: ListSuppliers :many
-- 管理端供应商列表：分页 + 可选 status 过滤（NULL = 不过滤）。
-- 排序 sort_order ASC, id ASC：sort_order 不是唯一值，必须加 id 兜底，
-- 否则同一 sort_order 的行在 LIMIT/OFFSET 翻页时可能重复或漏出。
-- 调用方注意：
--   1. 不返回 notes（TEXT），列表不展示长文本，详情页走 GetSupplierByID；
--   2. 总数必须单独调 CountSuppliers（同一组过滤条件），不用 SQL_CALC_FOUND_ROWS；
--   3. status 传 NULL 表示「全部」，不是「停用」；
--   4. status 非空时 idx_status_sort 可覆盖过滤；status 为空时按全表排序，
--      供应商总量是人工维护量级（<千行），暂不另建索引。
SELECT id, name, code, contact_name, contact_phone, contact_email, website,
       status, sort_order, created_at, updated_at
FROM upstream_suppliers
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
ORDER BY sort_order ASC, id ASC
LIMIT ? OFFSET ?;

-- name: CountSuppliers :one
-- 列表总数。过滤条件必须与 ListSuppliers 保持一致，否则分页页数会抖。
SELECT COUNT(*) FROM upstream_suppliers
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'));

-- name: InsertSupplier :execresult
-- 新建供应商。:execresult 是为了拿 LastInsertId 回填给调用方。
-- 调用方注意：
--   1. code 冲突由 uk_code 抛出 1062，映射为 409，**不要**先查后插做乐观判断
--      （并发下先查后插仍会撞键）；
--   2. 不写 created_at/updated_at：列有 DEFAULT CURRENT_TIMESTAMP(3)；
--   3. status 只接受 0/1（表上有 ck_supplier_status，非法值在 DB 层被拒）。
INSERT INTO upstream_suppliers (
    name, code, contact_name, contact_phone, contact_email, website,
    status, sort_order, notes
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateSupplierStatus :execresult
-- 启用/停用供应商（不做整行更新；改名等编辑走 UpdateSupplier）。
-- 调用方注意：
--   1. 显式写 updated_at，避免 MySQL「值未变化 → affected rows=0」与「行不存在」
--      无法区分；返回 0 行即可判为不存在（404）；
--   2. updated_at 列可空 → 参数是 NullTime，**传 NULL 会把时间清空**（历史数据
--      污染）。调用方必须传非空 UTC 时间，不要指望 DB 默认值（只在 INSERT 生效）；
--   3. 停用供应商**不会**级联停用绑定（无 DB 触发器，迁移裁决 4）；
--      需要一并停用由 service 层在同一事务里调 UpdateBindingStatus。
UPDATE upstream_suppliers
SET status = ?, updated_at = ?
WHERE id = ?;

-- name: UpdateSupplier :execresult
-- 修改供应商的整行可编辑字段（PATCH /admin/upstream/suppliers/{id}）。
-- 调用方注意：
--   1. **不含 code**：编码是上游侧的稳定标识（legacy_supplier_code、插件回指、
--      历史订单快照都按它对齐），服务层已在写入前拒绝任何改动，SQL 层再少一列
--      做双保险——即使将来有人绕过服务层直接调仓储，也改不到编码；
--   2. 可空列传 NULL 表示清空（PATCH 的显式 null 语义），空串由服务层拒绝
--      （「未配置」与「配置为空」必须可区分）；
--   3. updated_at 由调用方传入非空 UTC 时间（列可空，传 NULL 会清空时间）；
--      created_at 不动；
--   4. 0 行 = 行不存在（服务层映射 404）；值未变化时 MySQL 可能返回 0 行
--      （默认 changed-rows 语义），适配器需回查主键区分，见 cmd/adapter。
UPDATE upstream_suppliers
SET name = ?,
    contact_name = ?,
    contact_phone = ?,
    contact_email = ?,
    website = ?,
    status = ?,
    sort_order = ?,
    notes = ?,
    updated_at = ?
WHERE id = ?;

-- name: GetBindingByID :one
-- 按主键读绑定（管理端编辑页、排障时按 id 定位）。
-- 调用方注意：不返回 secret_json 密文；has_secret_json 只给「配没配」的布尔投影。
SELECT id, supplier_id, plugin_id, provider_key, environment, status, priority,
       base_url, account_name, config_json, has_secret_json,
       last_checked_at, last_check_status, last_check_error,
       created_by, updated_by, created_at, updated_at
FROM upstream_supplier_plugin_bindings
WHERE id = ?;

-- name: ListBindingsBySupplier :many
-- 某供应商下的全部绑定（含停用），管理端供应商详情页「插件接入」区块。
-- 调用方注意：
--   1. 不分页：同供应商 × 插件的绑定数量是人工维护量级（<百级），
--      且唯一键已限制为「同插件同环境一条」；
--   2. 排序按 priority DESC（数值大优先，见迁移列注释），id 兜底稳定；
--   3. 停用行也要返回，页面要能重新启用。
SELECT id, supplier_id, plugin_id, provider_key, environment, status, priority,
       base_url, account_name, config_json, has_secret_json,
       last_checked_at, last_check_status, last_check_error,
       created_by, updated_by, created_at, updated_at
FROM upstream_supplier_plugin_bindings
WHERE supplier_id = ?
ORDER BY priority DESC, id ASC;

-- name: ListEnabledBindingsBySupplier :many
-- 运行时选路用：某供应商下 status=1 的绑定，供上游调用按 priority 取第一条可用。
-- 调用方注意：
--   1. 走 uk_supplier_plugin_env 的 supplier_id 前缀定位，再按 status 过滤行；
--      单供应商绑定数为人工维护量级，无需另建 (supplier_id, status) 索引；
--   2. **不得跨请求缓存**（启用/停用无需重启即生效），每次调用现查；
--   3. 返回空集 = 该供应商无可调通道，调用方必须让位到下一个供应商，
--      不要在这里回落到停用绑定。
SELECT id, supplier_id, plugin_id, provider_key, environment, status, priority,
       base_url, account_name, config_json, has_secret_json,
       last_checked_at, last_check_status, last_check_error,
       created_at, updated_at
FROM upstream_supplier_plugin_bindings
WHERE supplier_id = ? AND status = 1
ORDER BY priority DESC, id ASC;

-- name: InsertBinding :execresult
-- 新建绑定（supplier × plugin × environment 唯一）。
-- 调用方注意：
--   1. 唯一键 uk_supplier_plugin_env 冲突抛 1062，由调用方映射 409，
--      不可用 ON DUPLICATE KEY UPDATE 覆盖——会连带覆盖凭据密文；
--   2. secret_json 传密文（cw1 信封）或 NULL（未配置）。传 NULL 表示「没有凭据」，
--      **不要**传空串冒充；密文严禁进日志。has_secret_json 由应用层按同一份
--      明文投影生成（只含布尔键，不含值）；
--   3. plugin_id 是跨域逻辑外键，DB 不校验存在性，调用方需先经 plugin 域接口确认；
--   4. config_json / has_secret_json 是 JSON NULL 列：nil 切片即写入 NULL
--      （不是空 JSON `{}`）；has_secret_json 传 NULL 表示「未知」，不是「无密钥」；
--   5. 不写 created_at/updated_at（列有 DEFAULT）。
INSERT INTO upstream_supplier_plugin_bindings (
    supplier_id, plugin_id, provider_key, environment, status, priority,
    base_url, account_name, config_json, secret_json, has_secret_json,
    created_by, updated_by
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateBindingStatus :execresult
-- 启用/停用单条绑定（管理端开关；供应商停用时由 service 层批量调用）。
-- 调用方注意：
--   1. 显式写 updated_at，语义同 UpdateSupplierStatus：0 行 = 绑定不存在；
--      updated_at 参数同为 NullTime，调用方必须传非空 UTC 时间，禁止传 NULL 清空时间；
--   2. 只改 status，不动 last_check_*（历史检查结论保留，便于排障）；
--   3. 供应商停用与绑定停用必须同一事务，避免中途失败留下「供应商停用但绑定仍启用」。
UPDATE upstream_supplier_plugin_bindings
SET status = ?, updated_at = ?
WHERE id = ?;

-- name: RecordBindingCheck :exec
-- 记录一次连通性检查结果（last_checked_at + last_check_status + 错误摘要）。
-- 调用方注意：
--   1. 时间由调用方传入 UTC（不用 NOW()，避免 DB 会话时区影响）；
--      last_checked_at 参数是 NullTime：传 NULL 会把上次检查时间清空，
--      正常路径必须传非空时间；
--   2. last_check_status 应用只写 'success' / 'failed'（列宽 30，无 CHECK）；
--      三列均可空，传 NULL 表示「清空该结论」（如手工重置检查状态）；
--   3. last_check_error 必须是**已脱敏**摘要且 ≤500 字符（列宽 500，超长会被截断
--      或在严格模式下报错）；严禁写入凭据、cookie、API key；
--   4. 检查失败**只**记录，不改 status——是否自动摘除通道由运维决定；
--   5. :exec 不返回行数：绑定被并发删除时静默无操作是可接受的。
UPDATE upstream_supplier_plugin_bindings
SET last_checked_at = ?, last_check_status = ?, last_check_error = ?
WHERE id = ?;
