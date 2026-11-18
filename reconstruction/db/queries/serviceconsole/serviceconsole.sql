-- serviceconsole 域查询：客户类型菜单模板（C-SVC-001~012 的「下发什么」一半）
--
-- 结构真源：db/migrations/000017_serviceconsole.up.sql（列名、类型、唯一键以它为准）。
--
-- 本域约束（写查询时逐条遵守）：
--   - 本域**无金额列**；若将来出现按动作计费的配置，金额一律 `*_cents BIGINT`。
--   - 表**没有 deleted_at**（不是软删域），也没有 status：模板只有「有/没有」两种状态。
--     因此本文件所有查询都不带 `deleted_at IS NULL`——不是遗漏，是表上根本没有这一列。
--   - 每个 customer_type 最多一行（uk_customer_type），保存必须走**单条原子 upsert**，
--     禁止先 SELECT 再 INSERT/UPDATE（并发保存会互覆盖且 version 停滞）。
--   - `menu_keys_json` / `action_whitelist_json` 是 JSON 列，库上有 CHECK 保证是 ARRAY；
--     应用层只传序列化好的数组，**不要**传 `null` 字面量给 menu_keys_json（NOT NULL 列）。
--     白名单允许 SQL NULL（= 不额外限制），空数组 `[]` 表示「明确禁止全部动作」，
--     两者语义不同，不要合并。
--   - 时间列 DATETIME(3)，UTC 存储；驱动按 UTC 解析，SQL 内不做时区换算。
--   - 查询不动 `id` 的业务含义；它是自增代理键，跨域逻辑外键用 customer_type。

-- name: GetMenuProfileByCustomerType :one
-- 按客户类型读一份菜单模板。管理端详情页与客户端导航求值（Resolve）都走它。
-- 调用方注意：
--   1. 无行时 sqlc 返回 sql.ErrNoRows，适配器必须映射成 `(nil, nil)`——
--      「没有配置」是正常状态（回落默认菜单），不是故障；
--   2. 不加锁：读路径不加锁，写路径也不靠「读到的 version」做乐观锁，
--      全部由 UpsertMenuProfile 的原子语句保证，故此处无需 FOR UPDATE；
--   3. 不过滤任何状态列（表上没有），也不按 version 过滤：version 只作缓存键，
--      调用方要判断新鲜度请自行比对，库不替你挡旧版本。
SELECT id, customer_type, menu_keys_json, action_whitelist_json,
       version, created_at, updated_at
FROM serviceconsole_customer_menu_profiles
WHERE customer_type = ?;

-- name: UpsertMenuProfile :execresult
-- 保存一份菜单模板：不存在则插入（version 取列默认值 1），已存在则覆盖两个 JSON 列
-- 并把 version 加一。**单条语句原子完成**，`先查后写` 在这里是竞态缺陷。
--
-- 调用方注意：
--   1. **必须在事务内调用**，且在同一事务里紧接着调 GetMenuProfileByCustomerType
--      读回落库行（含库生成的 updated_at）——MySQL 没有 RETURNING，
--      事务外的二次读取可能读到另一个请求覆盖后的结果；
--   2. `id = LAST_INSERT_ID(id)` 让「更新」分支也把既有主键回填到 LastInsertId，
--      否则更新路径的 LastInsertId 为 0，调用方无法区分「新建」与「覆盖」；
--   3. 不要用 affected rows 判断新旧：新建返回 1，更新因 version 必变返回 2，
--      这是 MySQL 语义而非本查询的承诺；要区分请比较 LastInsertId 与传入 id；
--   4. 显式写 updated_at 而不依赖 ON UPDATE：ON UPDATE 只在值实际变化时触发，
--      version 每次都变所以两种写法等价，但显式写让「返回库时间」成为可见契约，
--      也避免将来有人去掉 version 自增后时间戳静默停滞；
--   5. action_whitelist_json 传 NULL 表示「不额外限制」，传 `[]` 表示「禁止全部动作」；
--      严禁把 nil 归一成 `[]`；
--   6. 约束冲突不吞：JSON 非数组触发 ck_*_array（3819），customer_type 超 16 字符
--      在 STRICT 模式下触发 1406——都原样冒到 service 层映射为 400，不要在这里截断。
INSERT INTO serviceconsole_customer_menu_profiles (
    customer_type, menu_keys_json, action_whitelist_json
) VALUES (?, sqlc.narg('menu_keys_json'), sqlc.narg('action_whitelist_json'))
ON DUPLICATE KEY UPDATE
    menu_keys_json        = sqlc.narg('menu_keys_json'),
    action_whitelist_json = sqlc.narg('action_whitelist_json'),
    version               = version + 1,
    updated_at            = CURRENT_TIMESTAMP(3),
    id                    = LAST_INSERT_ID(id);

-- name: ListMenuProfiles :many
-- 管理端列表：返回全部客户类型模板。
--
-- 刻意**不分页**：customer_type 是闭集枚举（personal/enterprise/channel，
-- 见 internal/serviceconsole/model.go 的 CustomerType），行数上限就是业务分群数，
-- 加 LIMIT/OFFSET 只会让调用方多传两个无意义参数。若将来分群数量增长到需要分页，
-- 改成 LIMIT ? OFFSET ? 并新增 CountMenuProfiles —— **禁止** SQL_CALC_FOUND_ROWS。
--
-- 排序 customer_type ASC, id ASC：服务层会再按自己的顺序规则排一次，
-- 这里保证的是「两次请求之间顺序稳定」，不承担业务排序职责。
-- 调用方注意：不返回空集 = nil（生成物开了 emit_empty_slices，返回空切片）。
SELECT id, customer_type, menu_keys_json, action_whitelist_json,
       version, created_at, updated_at
FROM serviceconsole_customer_menu_profiles
ORDER BY customer_type ASC, id ASC;
