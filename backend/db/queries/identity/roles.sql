-- roles：管理端角色的增删改查（identity_roles / identity_admin_users /
-- identity_admin_user_roles）。
--
-- # 为什么单独一个文件
--
-- identity.sql 承载的是登录与鉴权路径（读角色权限码签发令牌），本文件承载的是
-- 管理端的**写路径**（角色 CRUD）。两者错开可以让「登录路径不动」成为显式事实：
-- 本批新增的语句不会被 GetAdminByUsername / ListAdminRoles 之类复用。
--
-- # 契约 → 列的映射（差异见 domain 层 role.go 的文件头）
--
--   RoleInput.name            → identity_roles.name      VARCHAR(50)
--   RoleInput.description     → identity_roles.label     VARCHAR(100)
--   RoleInput.permission_codes→ identity_roles.permissions JSON 数组
--
-- description 没有独立列：本批不得改迁移，见 role.go 文件头的差异登记。
--
-- # staff_count 的口径
--
-- 旧库的角色人数是 max(主角色数, 关联表数)，**低估**：同一个管理员既可能是
-- 某角色的主角色持有者、又可能经关联表绑定同一角色，也可能只经其中一种绑定。
-- 这里一律用「两处绑定的 distinct admin_user_id 并集」：
--   COUNT(DISTINCT u.id) WHERE u.role_id = ? OR u.id IN (关联表里该角色)
-- 条件里的 OR 把两个集合合并后去重，正是并集的定义；写 COUNT(*) 才会重复计数。
--
-- ---------------------------------------------------------------------------
-- 角色读路径
-- ---------------------------------------------------------------------------

-- name: ListRoles :many
-- 管理端角色列表（真分页）。总数由 CountRoles 单独查，两条语句的过滤条件必须
-- **逐字一致**（本批无过滤条件，故两者都是全表）。
-- staff_count 用相关子查询而不是 JOIN + GROUP BY：JOIN 两个绑定来源会产生
-- 笛卡尔积（一个管理员两种绑定都命中时被计两次），去重又要再套一层 DISTINCT，
-- 可读性与正确性都不如子查询。
-- 排序按 id 升序：与旧库一致，且角色量极小（内置 3 + 自定义），排序稳定即可。
SELECT r.id, r.name, r.label, r.permissions, r.created_at, r.updated_at,
       (SELECT COUNT(DISTINCT u.id)
          FROM identity_admin_users u
         WHERE u.role_id = r.id
            OR u.id IN (SELECT aur.admin_user_id
                          FROM identity_admin_user_roles aur
                         WHERE aur.role_id = r.id)) AS staff_count
FROM identity_roles r
ORDER BY r.id ASC
LIMIT ? OFFSET ?;

-- name: CountRoles :one
-- ListRoles 的配对数。**不得**带任何额外过滤：一旦与 ListRoles 漂移，就会
-- 表现成「翻到最后一页仍显示还有 N 条」这类很难复现的分页错乱。
SELECT COUNT(*)
FROM identity_roles;

-- name: GetRoleByID :one
-- 单个角色（含 staff_count）。不存在返回 sql.ErrNoRows，调用方翻译成
-- identity.ErrRoleNotFound（HTTP 404）。
-- 列清单与 ListRoles 逐字一致：同一个 DTO 由两处扫描，列顺序漂移会静默串列。
SELECT r.id, r.name, r.label, r.permissions, r.created_at, r.updated_at,
       (SELECT COUNT(DISTINCT u.id)
          FROM identity_admin_users u
         WHERE u.role_id = r.id
            OR u.id IN (SELECT aur.admin_user_id
                          FROM identity_admin_user_roles aur
                         WHERE aur.role_id = r.id)) AS staff_count
FROM identity_roles r
WHERE r.id = ?;

-- name: GetRoleByName :one
-- 角色标识唯一性预检（uk_name 是唯一键，这里只是为了给出 409 而不是 500）。
-- 只回 id：调用方只需要「是否已被占用」，回整行会诱使调用方把它当成读接口。
-- **预检不是并发保证**：两个请求同时通过预检后，仍会有一个撞上 uk_name 的 1062，
-- 适配器必须把 1062 也翻译成同一个「标识已占用」错误（见 identity_role.go）。
SELECT id
FROM identity_roles
WHERE name = ?;

-- name: GetRoleForUpdate :one
-- 行锁读，**必须在事务内**执行（否则语句一结束锁就释放，等于没加锁）。
-- 供改 / 删 / 复制使用：先锁行再判定「内置角色不可改」「是否仍有人使用」，
-- 否则判定与写入之间会被并发请求穿透。
-- 不带 staff_count：人数判定走 CountRoleUsers 的独立语句，口径与列表一致，
-- 而把聚合并进 FOR UPDATE 会让加锁范围扩大到 identity_admin_users 的行。
-- 不存在返回 sql.ErrNoRows（调用方翻译成 ErrRoleNotFound）。
SELECT id, name, label, permissions, created_at, updated_at
FROM identity_roles
WHERE id = ?
FOR UPDATE;

-- name: InsertRole :execresult
-- 新建角色。created_at / updated_at 走列默认值：DB 时钟是审计时间的唯一真源，
-- 不在 Go 侧赋值（否则多实例时钟偏移会让「创建时间」倒挂）。
-- uk_name 冲突（MySQL 1062）必须被适配器识别并翻译成 ErrRoleNameTaken，
-- **不要**像早期 content 批次那样把裸 1062 冒成 500。
INSERT INTO identity_roles (name, label, permissions)
VALUES (?, ?, ?);

-- name: UpdateRole :execresult
-- 整行更新（name / label / permissions 三个可写列）。
-- updated_at 交给列的 ON UPDATE 维护：本语句不参与 CAS（并发判定由
-- GetRoleForUpdate 的行锁承担），显式赋值只会造出第二个时间来源。
-- 返回受影响行数；MySQL 默认返回「变更行数」而不是「匹配行数」，
-- 所以 0 可能表示「行不存在」或「新值与旧值完全相同」——调用方不得据此判 404，
-- 存在性由事务内的 GetRoleForUpdate 判定。
UPDATE identity_roles
SET name        = ?,
    label       = ?,
    permissions = ?
WHERE id = ?;

-- name: DeleteRole :execrows
-- 删除角色。两条外键都是 ON DELETE RESTRICT（identity_admin_users.role_id、
-- identity_admin_user_roles.role_id），因此「仍有人使用」在并发下会以 MySQL
-- 1451 的形式兜住；适配器必须把它翻译成 ErrRoleInUse 而不是 500。
-- 返回受影响行数：0 = 行已不存在。
DELETE FROM identity_roles
WHERE id = ?;

-- name: CountRoleUsers :one
-- 绑定到该角色的管理员人数（主角色 ∪ 关联表，distinct）。
-- 删除前的「仍有人使用」判定与列表里的 staff_count 必须用**同一个口径**：
-- 分成两套写法会让「列表显示 2 人、删除却说没人用」变成无法解释的现象。
-- 不存在返回 0（删除流程已在事务内用 GetRoleForUpdate 判定存在性）。
SELECT COUNT(DISTINCT u.id)
FROM identity_admin_users u
WHERE u.role_id = sqlc.arg('role_id')
   OR u.id IN (SELECT aur.admin_user_id
                 FROM identity_admin_user_roles aur
                WHERE aur.role_id = sqlc.arg('role_id'));
