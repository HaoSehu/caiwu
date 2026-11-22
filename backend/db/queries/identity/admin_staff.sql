-- 管理端员工账号（管理员 + RBAC）的读写查询。
--
-- 依据：
--   - 表结构：db/migrations/000014_identity.up.sql
--     （identity_admin_users / identity_roles / identity_admin_user_roles）
--   - 域契约：internal/identity/admin_staff.go 的 AdminStaffRepository
--
-- 与 identity.sql 的分工：那个文件服务**登录**（GetAdminByUsername /
-- GetAdminForUpdate / ListAdminRoles / InsertAdminLoginLog），本文件服务
-- **管理端员工管理**（列表 / 增删改 / 启停 / 改密 / 最后超管计数）。
-- 拆开而不是往 identity.sql 里加，是为了让「登录读路径」的改动面保持最小：
-- 登录是全站唯一身份入口，任何一次查询变动都值得独立评审。
--
-- 约束（与 identity.sql 同口径）：
--   - identity_admin_users 无 deleted_at（管理员是硬删，审计靠快照列保真），
--     不要凭空加软删条件
--   - 角色绑定是双轨：identity_admin_users.role_id（主角色）+
--     identity_admin_user_roles（多角色）。读权限时两者都要取，写时保持两处一致
--       （主角色 = role_ids 的第一个）
--   - 口令只写哈希，本文件不出现明文；更新口令不 CAS（管理端重置是他人的口令，
--     调用方没有旧哈希可比），但**必须**与「吊销全部会话」配对使用
--   - 时间列 DATETIME(3)，驱动按 UTC 解析，SQL 里不做时区转换
--   - 超管判据沿用旧库 AdminPermissions::ALL：角色权限数组含字面量 "*"
--     （JSON_CONTAINS(permissions, '"*"')）。换一种表示会让存量超管在切换瞬间失权
--
-- 命名：`-- name: <GoMethod> :one|:many|:exec|:execresult|:execrows`

-- ---------------------------------------------------------------------------
-- 列表与详情
-- ---------------------------------------------------------------------------

-- name: ListAdminStaff :many
-- 员工列表（status / role_id / 关键字三条件都可选）。
--
-- 过滤用 `sqlc.narg(...) IS NULL OR ...` 而不是动态拼 SQL：动态 SQL 会让
-- 「某个条件忘了拼」变成静默返回全集，而分页的 total 与 items 用的是**同一段
-- WHERE**（见 CountAdminStaff），两处一旦分叉就会出现「有 total 无数据」的空尾页。
--
-- 关键字同时匹配 username / nickname / email（旧库 list 的三个字段），
-- 且 `role_id` 过滤匹配**主角色或关联表任一绑定**（旧库只比主角色，
-- 多角色员工会在按非主角色筛选时消失；差异在 admin_staff.go 里显式记录）。
-- 调用方传**已转义**的 `%kw%` 模式并用 `ESCAPE '!'`：不用反斜杠是因为
-- `NO_BACKSLASH_ESCAPES` 会话模式下反斜杠不是转义符（见 adapter 的 escapeLike）。
--
-- 排序 id DESC：与会员列表同口径（新员工在前），id 唯一保证分页稳定。
SELECT id, username, role_id, nickname, email, status,
       mfa_enabled_at, last_login_at, last_login_ip, created_at, updated_at
FROM identity_admin_users au
WHERE (sqlc.narg('status') IS NULL OR au.status = sqlc.narg('status'))
  AND (sqlc.narg('role_id') IS NULL
       OR au.role_id = sqlc.narg('role_id')
       OR EXISTS (SELECT 1 FROM identity_admin_user_roles aur
                  WHERE aur.admin_user_id = au.id
                    AND aur.role_id = sqlc.narg('role_id')))
  AND (sqlc.narg('keyword') IS NULL
       OR au.username LIKE sqlc.narg('keyword') ESCAPE '!'
       OR au.nickname LIKE sqlc.narg('keyword') ESCAPE '!'
       OR au.email LIKE sqlc.narg('keyword') ESCAPE '!')
ORDER BY au.id DESC
LIMIT ? OFFSET ?;

-- name: CountAdminStaff :one
-- 与 ListAdminStaff **逐字相同**的 WHERE（改一处必须改两处）。
SELECT COUNT(*)
FROM identity_admin_users au
WHERE (sqlc.narg('status') IS NULL OR au.status = sqlc.narg('status'))
  AND (sqlc.narg('role_id') IS NULL
       OR au.role_id = sqlc.narg('role_id')
       OR EXISTS (SELECT 1 FROM identity_admin_user_roles aur
                  WHERE aur.admin_user_id = au.id
                    AND aur.role_id = sqlc.narg('role_id')))
  AND (sqlc.narg('keyword') IS NULL
       OR au.username LIKE sqlc.narg('keyword') ESCAPE '!'
       OR au.nickname LIKE sqlc.narg('keyword') ESCAPE '!'
       OR au.email LIKE sqlc.narg('keyword') ESCAPE '!');

-- name: GetAdminStaffByID :one
-- 员工详情（含 role_id 主角色，供 Go 侧把主角色排到角色列表最前）。
-- 不取 password_hash：详情页没有展示需求，少读一列就少一处高敏列的泄露面。
SELECT id, username, role_id, nickname, email, status,
       mfa_enabled_at, last_login_at, last_login_ip, created_at, updated_at
FROM identity_admin_users
WHERE id = ?;

-- name: ListAdminRolesForStaff :many
-- 批量读取一批员工的**全部**角色（主角色 + 关联表绑定），避免列表页 N+1。
--
-- 双轨绑定用 JOIN 的 OR 条件一次取全；`DISTINCT` 消除「主角色同时也在关联表」
-- 造成的重复行（旧库 syncPrimaryRole 会把主角色也插进关联表，所以重复是常态）。
-- 排序把主角色排到最前，其余按角色 id 升序 —— 与 admin.go RolesByAdmin 的
-- 「主角色优先」契约一致，调用方不必再重排。
SELECT DISTINCT au.id AS admin_user_id,
       r.id, r.name, r.label, r.permissions, r.created_at, r.updated_at
FROM identity_admin_users au
JOIN identity_roles r
  ON r.id = au.role_id
  OR r.id IN (SELECT aur.role_id FROM identity_admin_user_roles aur
              WHERE aur.admin_user_id = au.id)
WHERE au.id IN (sqlc.slice('admin_ids'))
ORDER BY au.id, (r.id = au.role_id) DESC, r.id;

-- name: ListAdminRolesByIDs :many
-- 按 ID 批量读角色（新建/改角色前验证 role_ids 是否都存在）。
-- 缺任何一个由调用方判错（**不得静默跳过**：静默跳过会让「保存成功但权限
-- 少了一项」成为权限系统里最难查的故障）。
SELECT id, name, label, permissions, created_at, updated_at
FROM identity_roles
WHERE id IN (sqlc.slice('role_ids'));

-- ---------------------------------------------------------------------------
-- 写路径
-- ---------------------------------------------------------------------------

-- name: InsertAdminStaff :execresult
-- 新建管理员。口令列只接受哈希（明文不得出现在本文件）。
-- status 显式写 1（启用）：迁移有 DEFAULT 1，但显式写让「新建即可登录」
-- 成为可断言的语句事实，而不是依赖 DDL 默认值。
INSERT INTO identity_admin_users (username, password_hash, role_id, nickname, email, status)
VALUES (?, ?, ?, ?, ?, 1);

-- name: UpdateAdminStaff :exec
-- 全量覆盖可写列（display_name / email / role_id）。
--
-- **列全量覆盖而不是动态 UPDATE**：动态 SET 会让「某个字段忘了传」变成
-- 「静默保留原值」，而调用方以为已经写入。NULL 的 email 由调用方显式传
-- sql.NullString{Valid:false}。
-- username 不在可写列里：本批契约的 PATCH 不接受它（改登录账号需要单独裁决）。
UPDATE identity_admin_users
SET nickname = ?, email = ?, role_id = ?
WHERE id = ?;

-- name: UpdateAdminStaffStatus :execrows
-- 只改状态位。返回受影响行数：0 表示行已不存在（调用方据此报 404，
-- 而不是把「禁用一个不存在的管理员」报成成功）。
UPDATE identity_admin_users SET status = ? WHERE id = ?;

-- name: UpdateAdminStaffPassword :exec
-- 写新口令哈希。**必须**与「吊销该管理员全部会话」配对（域服务保证顺序：
-- 先落库、再吊销）。
UPDATE identity_admin_users SET password_hash = ? WHERE id = ?;

-- name: DeleteAdminStaff :exec
-- 硬删管理员（表无 deleted_at，与旧库 `$staff->delete()` 一致）。
-- 关联表由 ON DELETE CASCADE 清理，但调用方仍应显式先删关联行：外键在
-- 分库/去外键的部署里不一定存在，显式删除让「删了哪些行」可被断言。
DELETE FROM identity_admin_users WHERE id = ?;

-- name: DeleteAdminUserRolesByStaff :exec
-- 清空某管理员的关联表绑定（ReplaceRoles 的第一步）。
DELETE FROM identity_admin_user_roles WHERE admin_user_id = ?;

-- name: InsertAdminUserRole :exec
-- 追加一条关联表绑定（ReplaceRoles 的第二步，逐条插入）。
-- 唯一键 uk_admin_role 保证同一 (admin_user_id, role_id) 不会重复；
-- 重复插入会报错而不是静默忽略——调用方已去重，报错说明有缺陷。
INSERT INTO identity_admin_user_roles (admin_user_id, role_id) VALUES (?, ?);

-- name: CountOtherActiveSuperAdmins :one
-- 「最后一个超管」保护的唯一判据：除 exclude_id 之外仍启用、且持有超管角色的
-- 管理员数。0 表示排他后系统将失去全部入口。
--
-- 超管判据：任一绑定角色（主角色或关联表）的 permissions 含 "*"。
-- 用 EXISTS 而不是把角色读出来在 Go 侧过滤：后者在管理员数量增长后会变成
-- 一次全表扫描 + 每条一次 JSON 解析。
--
-- **必须在事务内调用**：与「改角色 / 停用」同一事务，才能保证判定与写入看到
-- 一致的超管集合（IDN-SUPERADMIN-TX-07：事务外计数会让并发操作各自通过）。
SELECT COUNT(*)
FROM identity_admin_users au
WHERE au.id <> sqlc.arg('exclude_id')
  AND au.status = 1
  AND EXISTS (
        SELECT 1 FROM identity_roles r
        WHERE (r.id = au.role_id
               OR r.id IN (SELECT aur.role_id FROM identity_admin_user_roles aur
                           WHERE aur.admin_user_id = au.id))
          AND JSON_CONTAINS(r.permissions, '"*"')
      );

-- name: LockActiveSuperAdminIDs :many
-- 行锁读取除 exclude_id 外「启用且持超管角色」的管理员 ID（`SELECT ... FOR UPDATE`）。
--
-- 用于并发下串行化「最后一个超管」判定：`COUNT(*)` 本身不能加 FOR UPDATE，
-- 改为先锁住这些行再计数。两个并发的「移除超管」事务会在此串行：
-- 先到者改完后，后到者重新计数时已看不到对方，因而被正确拒绝。
SELECT au.id
FROM identity_admin_users au
WHERE au.id <> sqlc.arg('exclude_id')
  AND au.status = 1
  AND EXISTS (
        SELECT 1 FROM identity_roles r
        WHERE (r.id = au.role_id
               OR r.id IN (SELECT aur.role_id FROM identity_admin_user_roles aur
                           WHERE aur.admin_user_id = au.id))
          AND JSON_CONTAINS(r.permissions, '"*"')
      )
FOR UPDATE;
