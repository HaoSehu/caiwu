-- identity 域查询：会员、管理员与 RBAC、会员等级折扣、管理员登录审计
--
-- 依据：
--   - 表结构：db/migrations/000014_identity.up.sql（唯一真源，列名以它为准）
--   - 域契约：internal/identity/{user,admin,levels}.go 的 *Repository 接口
--
-- 约束（决策表 + 红线）：
--   - 金额一律 BIGINT 分（*_cents）；折扣比例用万分比 INT（discount_ratio_bp），
--     全程整数，本文件不做任何换算（换算在 Go 侧，且必须整数运算）
--   - 口令写操作只能 CAS（以旧哈希为条件），禁止「先读后无条件 UPDATE」
--   - 禁用/启用、改密前的状态判断必须用 FOR UPDATE 读，且锁与写在同一事务提交
--   - 软删：identity_users 有 deleted_at，除显式说明外一律过滤 deleted_at IS NULL；
--     identity_admin_users / identity_roles / identity_member_levels /
--     identity_admin_login_logs 无该列（硬删/追加），不要凭空加条件
--   - PII：列表接口只取 phone_masked，证件号密文 id_card_encrypted 只允许定点详情读取
--   - 时间列 DATETIME(3)，驱动按 UTC 解析，SQL 里不做时区转换
--
-- 命名：`-- name: <GoMethod> :one|:many|:exec|:execresult`

-- ---------------------------------------------------------------------------
-- 会员（identity_users）
-- ---------------------------------------------------------------------------

-- name: GetUserByID :one
-- 会话校验与资料回读的唯一定点查询。软删行按不存在处理——否则旧令牌仍能读到资料，
-- 而「删除账号」就只是隐藏了资料。
-- 必须回传 password_hash：会话校验后的惰性 rehash 与改密 CAS 都以它为条件，
-- 再查一次会多出一个竞态窗口，且多一次高敏列的读放大。
-- 调用方注意：password_hash 禁止写入日志、错误信息与指标标签。
SELECT id, account, password_hash, password_algo, email, phone, phone_masked,
       display_name, customer_type, member_level_id, company, real_name,
       id_card_encrypted, verification_status, verification_message, verified_at,
       referral_code, referrer_user_id, total_sales_cents, status,
       last_login_ip, last_login_at, deleted_at, created_at, updated_at
FROM identity_users
WHERE id = ? AND deleted_at IS NULL;

-- name: GetUserByEmail :one
-- 登录回退入口：用户把邮箱填进 account 字段时按 email 再查一次。
-- 为什么需要 LIMIT 1：email 没有唯一索引（软删要释放唯一性，见迁移注释），
-- 唯一性由应用层加锁保证，DB 无法兜底。取 id 最小的一条是确定性的，且对应
-- 「最早绑定该邮箱的账号」。
-- 调用方注意：命中后仍然必须校验口令；若同一邮箱存在多条 active 行，说明应用层
-- 唯一性失守（并发注册/ETL 导入），必须告警并人工处理，不能当成正常登录。
-- 同样必须回传 password_hash（理由同 GetUserByID）。
SELECT id, account, password_hash, password_algo, email, phone, phone_masked,
       display_name, customer_type, member_level_id, company, real_name,
       id_card_encrypted, verification_status, verification_message, verified_at,
       referral_code, referrer_user_id, total_sales_cents, status,
       last_login_ip, last_login_at, deleted_at, created_at, updated_at
FROM identity_users
WHERE email = ? AND deleted_at IS NULL
ORDER BY id ASC
LIMIT 1;

-- name: GetUserForUpdate :one
-- 禁用/启用、改密前的加锁读。
-- **必须在事务内调用**，且「读 → 校验 → UpdateStatus/UpdateUserPassword → 提交」
-- 必须落在同一事务里；否则锁在读取后立即释放，判断结果当场过期
-- （旧系统禁用与改密互相覆盖的缺陷正来源于此）。
-- 软删行同样按不存在处理：已删除账号不允许再改状态或改密。
-- 回传 password_hash 供 CAS 写入取旧值。
SELECT id, account, password_hash, password_algo, email, phone, phone_masked,
       display_name, customer_type, member_level_id, company, real_name,
       id_card_encrypted, verification_status, verification_message, verified_at,
       referral_code, referrer_user_id, total_sales_cents, status,
       last_login_ip, last_login_at, deleted_at, created_at, updated_at
FROM identity_users
WHERE id = ? AND deleted_at IS NULL
FOR UPDATE;

-- name: ListUsers :many
-- 管理端会员列表。分页 LIMIT/OFFSET；总数由 CountUsers 单独查
-- （不用 SQL_CALC_FOUND_ROWS：它要算全表再丢弃，且依赖会话状态）。
-- 只取 phone_masked，**不取 phone / id_card_encrypted**：列表页不需要完整 PII，
-- 多取一列就多一份泄露面；需要完整资料时走 GetUserByID 并记审计。
-- status 为 NULL 表示不过滤。注意 `? IS NULL OR status = ?` 这种写法会让
-- idx_status_id 失效（全表扫 + 排序），管理端每页 ≤100 行可以接受；若单表量级
-- 超过百万，应拆成「带 status」「不带 status」两条查询，而不是加索引提示硬扛。
-- 软删行不出现在列表里；要查看已删账号必须另建查询并走审计。
SELECT id, account, email, phone_masked, display_name, customer_type,
       member_level_id, company, verification_status,
       total_sales_cents, status, last_login_ip, last_login_at,
       created_at, updated_at
FROM identity_users
WHERE deleted_at IS NULL
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountUsers :one
-- ListUsers 的配对数。条件必须与 ListUsers **逐字一致**：两边一旦漂移，
-- 就会表现成「翻到最后一页仍显示还有 N 条」这类很难复现的分页错乱。
SELECT COUNT(*)
FROM identity_users
WHERE deleted_at IS NULL
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'));

-- name: UpdateUserPassword :execresult
-- 改密与惰性 rehash 共用的 CAS 写。
-- 为什么 CAS 哈希而不是 version / updated_at：
--   1. identity_users 没有 version 列；
--   2. updated_at 精度 DATETIME(3)，同一毫秒内的两次改密无法区分，而且它是
--      ON UPDATE 自动维护的，不适合作为并发判据；
--   3. password_hash 是调用方「读到的旧值」，天然构成 compare-and-swap。
-- 参数含义见 sqlc.arg 名（顺序由 sqlc 按首次出现生成）：new_hash / password_algo /
-- updated_at / id / old_hash。
-- 返回受影响行数：0 = 旧哈希已被并发修改，或行已软删。调用方必须放弃本次写入，
-- **不要**重试覆盖——重试等于把并发方的修改抹掉。
-- updated_at 显式传入而非交给 ON UPDATE：写入口径统一由调用方时钟给定，便于与审计对齐。
UPDATE identity_users
SET password_hash = sqlc.arg('new_hash'),
    password_algo = sqlc.arg('password_algo'),
    updated_at    = sqlc.arg('updated_at')
WHERE id = sqlc.arg('id')
  AND password_hash = sqlc.arg('old_hash')
  AND deleted_at IS NULL;

-- name: SetUserStatus :execresult
-- 禁用/启用。返回受影响行数 0 有两种含义：行不存在（含已软删），或状态本来就是这个值
-- （MySQL 默认返回「变更行数」而不是「匹配行数」）。**不要把 0 当成成功**；
-- 需要区分时先在事务内用 GetUserForUpdate 确认存在性。
-- 禁用成功后调用方必须吊销该用户的**全部**会话（SessionRevoker）：本查询只改状态位，
-- 不会让任何已签发令牌失效（红队 H-3）。
UPDATE identity_users
SET status = sqlc.arg('status')
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL;

-- ---------------------------------------------------------------------------
-- 管理员与 RBAC（identity_admin_users / identity_roles / identity_admin_user_roles）
-- ---------------------------------------------------------------------------

-- name: GetAdminByUsername :one
-- 管理员登录入口。
-- **故意不过滤 status**：禁用账号必须能被读出来，否则「口令正确但账号被禁用」无法
-- 回显 403（admin.go 的规则：只有口令校验通过后才暴露禁用状态），而 401/403 的差异
-- 本身就会变成「这个管理员账号存在」的探测信号。
-- 表没有 deleted_at（管理员是硬删，审计靠快照列保真），不要加软删条件。
-- 返回值含 password_hash 与 MFA 密文：禁止写日志；密文只交给解密器。
-- 恢复码（mfa_recovery_codes）不在登录主路径读取，由专门的 MFA 查询按需取。
SELECT id, username, password_hash, role_id, nickname, email, status,
       mfa_secret_encrypted, mfa_enabled_at, last_login_at, last_login_ip,
       created_at, updated_at
FROM identity_admin_users
WHERE username = ?;

-- name: GetAdminForUpdate :one
-- 管理员状态变更（禁用/启用）与改密前的加锁读。
-- **必须在事务内**，与随后的 UPDATE 同事务提交；否则锁形同虚设。
-- 行不存在时返回 sql.ErrNoRows，调用方按 IDN_* 的 not-found 处理，不要退化成「新建」。
-- 同样不过滤 status（禁用中的管理员也要能被启用/改密）。
SELECT id, username, password_hash, role_id, nickname, email, status,
       mfa_secret_encrypted, mfa_enabled_at, last_login_at, last_login_ip,
       created_at, updated_at
FROM identity_admin_users
WHERE id = ?
FOR UPDATE;

-- name: ListAdminRoles :many
-- 管理员的**全部**角色：主角色（admin_users.role_id）与关联表绑定两处都要取
-- （admin.go RolesByAdmin 契约）。旧库两种绑定方式并存：只读关联表会漏掉主角色，
-- 只读主角色会漏掉多角色授权，两种漏法都会让权限判定失真。
-- 结果以角色表为基表查询，天然去重；按 id 升序，主角色不保证排在最前，调用方需要
-- 「主角色优先」时自行按 admin_users.role_id 重排。
-- 管理员不存在时返回空集而非报错：调用方应先用 GetAdminByUsername/Get 判定存在性。
-- 角色是权限真源，读一次即可签发令牌，禁止每个请求都查（审计与权限页除外）。
SELECT r.id, r.name, r.label, r.permissions, r.created_at, r.updated_at
FROM identity_roles r
WHERE r.id = (
        SELECT au.role_id FROM identity_admin_users au
        WHERE au.id = sqlc.arg('admin_user_id')
      )
   OR r.id IN (
        SELECT aur.role_id FROM identity_admin_user_roles aur
        WHERE aur.admin_user_id = sqlc.arg('admin_user_id')
      )
ORDER BY r.id;

-- name: ListRolePermissions :one
-- 角色的权限码数组。迁移阶段权限仍是 identity_roles.permissions 这一个 JSON 列
-- （P3 才可能拆 role_permissions 表），所以这里是整列读取，解析放 Go 侧。
-- 调用方注意：
--   - 必须校验为 JSON 字符串数组并过滤空串/超长码（authz 的 maxScopes）；
--   - 解析失败或类型不符时**按无权限处理并报错**（fail-closed），不得当成空数组放行；
--   - 不存在的 role_id 返回 sql.ErrNoRows，按 IDN_ROLE_NOT_FOUND 处理。
SELECT permissions
FROM identity_roles
WHERE id = ?;

-- ---------------------------------------------------------------------------
-- 会员等级与折扣（identity_member_levels / identity_member_level_group_discounts）
-- ---------------------------------------------------------------------------

-- name: ListMemberLevels :many
-- 全部等级（含停用），供 LevelService.ListEnabled 在 Go 侧过滤。
-- **不在 SQL 里过滤 status**：停用等级在管理端配置页仍要可见；存量用户还挂着该等级，
-- 列表里看不到行会让人误判成数据丢失。
-- 表无软删列（配置数据硬删，用户侧由外键 ON DELETE SET NULL 保护），不要加
-- deleted_at 条件。顺序按 id 保证管理端列表稳定，不依赖名称排序（可改名）。
SELECT id, name, status, remark, created_at, updated_at
FROM identity_member_levels
ORDER BY id;

-- name: GetMemberLevelByID :one
-- 单等级详情。调用方用于回读用户等级、以及定价前确认等级是否仍启用。
-- 不存在返回 sql.ErrNoRows，按 IDN_MEMBER_LEVEL_NOT_FOUND 处理。
SELECT id, name, status, remark, created_at, updated_at
FROM identity_member_levels
WHERE id = ?;

-- name: GetGroupDiscount :one
-- 「等级 × 营销组」折扣（唯一键 uk_level_group 保证至多一行）。
-- marketing_product_group_id 是 marketing 域 ID，跨域只存 ID 不建 FK：目标分组可能已被
-- 删除，消费方不得假设「有 ID 就有分组」，查不到分组时按「无折扣」走原价。
-- 两列互斥由 CHECK 保证：discount_type=1 只读 discount_ratio_bp（万分比），
-- discount_type=2 只读 discount_amount_cents（分）。必须按 type 取列，
-- **禁止把 NULL 当 0**（把「无固定减免」当成「减免 0 元」会把价格算错）。
-- 表无软删列，不要加 deleted_at 条件。
SELECT id, member_level_id, marketing_product_group_id, discount_type,
       discount_ratio_bp, discount_amount_cents, created_at, updated_at
FROM identity_member_level_group_discounts
WHERE member_level_id = ? AND marketing_product_group_id = ?;

-- ---------------------------------------------------------------------------
-- 管理员登录审计（identity_admin_login_logs）
-- ---------------------------------------------------------------------------

-- name: InsertAdminLoginLog :exec
-- 追加一条登录审计（append-only：本域没有任何 UPDATE/DELETE 它的查询）。
-- 调用方注意：
--   1. **失败登录也必须写**，包括账号不存在的情况（admin_user_id 为 NULL）。
--      该表故意不建外键，就是为了让未知账号的审计行能落库。
--   2. 不要把它包进「登录失败就回滚」的事务——审计丢失比一次登录失败严重得多；
--      失败分支用独立事务或 autocommit 写入。
--   3. username/nickname/role_name 是**快照**，必须传入「登录当时」的值，不能留空
--      指望之后 JOIN 现查：管理员改名或删除后审计就再也对不上了。
--   4. client_ip 列宽 45（IPv6），browser/operating_system 列宽 64，超长必须在 Go 侧
--      先校验/截断，否则严格模式下整行插入失败、审计静默丢失。
--   5. :exec 不返回自增 ID；审计行不需要回读，需要时另加 :execresult。
INSERT INTO identity_admin_login_logs (
    admin_user_id, username, nickname, role_name, status, failure_reason,
    client_ip, browser, operating_system, logged_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListAdminLoginLogs :many
-- 管理端登录审计列表（分页）。
-- 排序与 idx_logged_at_id 对齐：同一毫秒的多次尝试用 id 兜底，否则翻页时会出现
-- 行漂移/重复。不要按 created_at 排（写入时间与登录尝试时间可能不同）。
-- admin_user_id 为 NULL 表示不过滤（查看全局登录流水）；给定值时看单个管理员的
-- 登录历史。注意 OR 形式会让 idx_admin_logged_at 失效，审计表追加速度快，
-- 超过千万行时应改为按 logged_at 范围查询或归档，而不是继续在这一条上加重条件。
-- 不过滤 status：失败记录正是这个页面的主要用途。
SELECT id, admin_user_id, username, nickname, role_name, status, failure_reason,
       client_ip, browser, operating_system, logged_at, created_at
FROM identity_admin_login_logs
WHERE (sqlc.narg('admin_user_id') IS NULL OR admin_user_id = sqlc.narg('admin_user_id'))
ORDER BY logged_at DESC, id DESC
LIMIT ? OFFSET ?;

-- ---------------------------------------------------------------------------
-- 管理端会员列表 + 会员自助改资料
-- ---------------------------------------------------------------------------

-- name: ListUsersForAdmin :many
-- 管理端会员列表（status / customer_type / 关键字三重可选过滤）。
--
-- 与 ListUsers 并存而不是替换：那条查询只按 status 过滤，已有多处调用方依赖它；
-- 新接口（identity.UserDirectory）要求「真正应用全部非 nil 过滤条件」，
-- 静默忽略任一条件都会让「筛选没生效」变成难查的线上问题。
--
-- 参数：
--   status        —— 0 禁用 / 1 正常；NULL = 全部
--   customer_type —— personal / enterprise / channel；NULL = 全部
--   keyword       —— 账号 / 手机号 / 邮箱模糊搜索；NULL = 不搜索。
--                    **转义后的 LIKE 模式**由调用方给出（`%kw%`），把用户输入
--                    直接拼进 LIKE 是注入面；ESCAPE '!' 见 adapter 的转义函数。
--
-- 只取 phone_masked，**不取 phone / id_card_encrypted / password_hash**：
-- 列表页不需要完整 PII，多取一列就多一份泄露面。
-- 软删行不得出现在列表里。
-- 排序 `id DESC`（新注册在前）；id 唯一，分页稳定。
-- 分页 LIMIT/OFFSET；总数由 CountUsersForAdmin 单独查，WHERE 必须逐字一致。
SELECT id, account, display_name, customer_type, member_level_id,
       phone_masked, verification_status, total_sales_cents, status, created_at
FROM identity_users
WHERE deleted_at IS NULL
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('customer_type') IS NULL OR customer_type = sqlc.narg('customer_type'))
  AND (sqlc.narg('keyword') IS NULL
       OR account LIKE sqlc.narg('keyword') ESCAPE '!'
       OR phone   LIKE sqlc.narg('keyword') ESCAPE '!'
       OR email   LIKE sqlc.narg('keyword') ESCAPE '!')
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountUsersForAdmin :one
-- ListUsersForAdmin 的配对数。WHERE 必须与列表**逐字一致**，
-- 否则分页会出现「最后一页为空 / 越界仍显示有数据」。
SELECT COUNT(*)
FROM identity_users
WHERE deleted_at IS NULL
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('customer_type') IS NULL OR customer_type = sqlc.narg('customer_type'))
  AND (sqlc.narg('keyword') IS NULL
       OR account LIKE sqlc.narg('keyword') ESCAPE '!'
       OR phone   LIKE sqlc.narg('keyword') ESCAPE '!'
       OR email   LIKE sqlc.narg('keyword') ESCAPE '!');

-- name: UpdateUserProfile :execresult
-- 会员自助改资料：**字段级选择性更新 + 旧值 CAS**。
--
-- 为什么不用 version：`identity_users` **没有 version 列**（000014 迁移只在
-- `identity_user_accounts` 上有）。迁移文件在本批次是只读的，因此乐观锁必须
-- 落在「本次要改的列」上：调用方先读出当前行，再把读到的旧值全部作为 CAS
-- 条件，一次 UPDATE 同时完成「比对 + 写入」。
--
-- 为什么 CAS 值必须参与 WHERE：两个并发的自助改资料（手机 App 与网页）各自
-- 读到同一份旧资料，无条件 UPDATE 会让后提交者把前者的修改静默抹掉，且两人的
-- 响应都是 200。返回受影响行数 0 = 行已变更或已软删，调用方必须重读。
--
-- 可写列：display_name（昵称）、email、phone。
--
-- **email / phone 用「set 标志 + 值」两参数**，因为这两列可空，而 NULL 在这里
-- 有两种完全不同的含义：
--   - 标志 = 0  → 不改这一列（调用方没提供）；
--   - 标志 = 1 且值为 NULL → 清空该列（用户解绑邮箱/手机号）；
--   - 标志 = 1 且值为空串 → 写入空串（与 NULL 不同，见迁移里「软删释放唯一性」
--     的口径：空串是「已设置但为空」，NULL 是「未设置」）。
-- 用单个 COALESCE(narg, col) 无法表达「清空」，会把解绑操作悄悄变成 no-op。
--
-- company 用 COALESCE(narg, company)：它 NOT NULL DEFAULT ''，不存在「清空 vs
-- 未设置」的分歧，空串本身就是「清空公司名」这一合法操作。
-- Timezone 在库里没有对应列，由适配器拒绝（422）而不是假装成功。
--
-- email / phone 同时参与 CAS（expected_email / expected_phone）：它们可能被管理端
-- 或实名流程并发修改，不纳入比对就会在「改昵称」时把这些改动一并覆盖掉。
-- CAS 用 NULL-safe 的 `<=>`：`= NULL` 永远不成立，会让 CAS 对所有「原本没有
-- 邮箱/手机号」的行恒失败。
-- 不写 account（登录标识）、status、password_hash、实名状态。
-- updated_at 由调用方时钟给定（而不是交给列上的 ON UPDATE）：写入口径统一，
-- 便于与审计日志的时间戳对齐；本层已通过 CAS 保证不会覆盖并发修改。
UPDATE identity_users
SET display_name = COALESCE(sqlc.narg('display_name'), display_name),
    company      = COALESCE(sqlc.narg('company'), company),
    email        = IF(CAST(sqlc.arg('set_email') AS SIGNED) = 1,
                      sqlc.narg('email'), email),
    phone        = IF(CAST(sqlc.arg('set_phone') AS SIGNED) = 1,
                      sqlc.narg('phone'), phone),
    updated_at   = sqlc.arg('updated_at')
WHERE id = sqlc.arg('id')
  AND deleted_at IS NULL
  AND display_name = sqlc.arg('expected_display_name')
  AND company      = sqlc.arg('expected_company')
  AND email       <=> sqlc.narg('expected_email')
  AND phone       <=> sqlc.narg('expected_phone');

-- name: ListAPIKeysByUser :many
-- 为什么需要：会员控制台列出自己的 API 密钥（分页）。
-- 调用方要注意：
--   · **不选 secret_ciphertext**：列表页只需名称与提示位，密文一律不出库；
--   · 排序带 id DESC 兜底，避免同毫秒创建的多条密钥分页跳行。
SELECT id, user_id, name, api_id, secret_hint, scopes, allowed_ips,
       rate_limit_per_minute, expires_at, last_used_at, last_used_ip,
       disabled_at, created_at, updated_at
FROM identity_api_keys
WHERE user_id = ?
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountAPIKeysByUser :one
SELECT COUNT(*) FROM identity_api_keys WHERE user_id = ?;
