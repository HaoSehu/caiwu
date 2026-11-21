package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
)

// 本文件把 `dbgen.Queries` 适配成 identity 域的四个仓储契约：
//
//	identity.UserRepository         （会员查询 / 口令 CAS / 状态 / 最近登录）
//	identity.VerificationRepository （会员读取 + 实名状态 CAS）
//	identity.AdminRepository        （管理员 / 角色 / 登录审计）
//	identity.LevelRepository        （会员等级与折扣）
//
// # 为什么拆成三个适配器类型
//
// UserRepository 与 AdminRepository 都有名为 `Get` 的方法，但返回类型不同
// （*identity.User vs *identity.AdminUser）；Go 没有重载，同一个类型无法同时满足
// 两者。会员与实名共用一个类型（两者的 `Get` 签名完全一致），管理员与等级各自
// 独立。四个编译期断言集中在文件末尾。
//
// # 为什么有手写 SQL
//
// db/gen/identity.sql.go 只生成了 16 条语句，而四个接口合计 18 个方法声明。
// 本批次硬约束禁止改 db/queries 与 db/gen，因此以下方法只能手写，列清单与
// sqlc 生成物**逐字一致**（列错位的后果是「类型都兼容、扫描不报错，只静默串列」，
// 所以 identityUserColumns / identityAdminColumns 直接照抄生成物）：
//
//	UserRepository.FindByAccount
//	UserRepository.RecordLogin
//	VerificationRepository.TransitionVerification
//	AdminRepository.Get / RoleByID / UpdateStatus / RecordLogin
//	LevelRepository.ListDiscountsByLevel
//
// 手写语句与生成语句共用同一套执行器选择：ctx 上挂了 txScope 就走同一事务，
// 否则走 *sql.DB（见 identityBase.executor / identityBase.queries）。
//
// 生成物里的 GetUserForUpdate / GetAdminForUpdate 是行锁读，但当前四个仓储接口
// 没有任何方法消费它们，故本文件**不暴露**未使用的 API；将来接口新增
// `GetForUpdate` 时，实现必须走 executor（同一事务）而不是 *sql.DB。
//
// # 职责边界
//
// 只做形状转换与事务绑定。口令是否正确、状态迁移是否合法、折扣形状是否满足
// CHECK 全部由 identity 域判定；本层不替域做业务裁决，也不在读取时「顺手修正」
// 坏数据——坏数据的暴露口径由域定义（例如角色权限码解析失败必须报错而不是
// 当成空数组放行）。
//
// errIdentityRepoNil 表示适配器未注入 DB。
//
// 用哨兵而不是裸 errors.New：装配错误（cmd/ 忘记构造）必须能和查询失败区分开，
// 否则会以 500 的形式伪装成服务端 bug。
var errIdentityRepoNil = errors.New(
	"adapter: identity 仓储未初始化（请用 NewIdentityUserRepo / NewIdentityAdminRepo / NewIdentityLevelRepo 构造）")

// errIdentityScopeQueriesNil 表示事务作用域里没有 Queries。
var errIdentityScopeQueriesNil = errors.New("adapter: identity 事务作用域里的 Queries 为 nil")

// errIdentityScopeTxNil 表示事务作用域里没有 *sql.Tx。
//
// 手写查询如果在这种情况下回落到 *sql.DB，会**静默脱离事务**（行锁当场释放），
// 所以必须显式报错而不是「尽量执行」。
var errIdentityScopeTxNil = errors.New("adapter: identity 事务作用域里的 *sql.Tx 为 nil")

// identityExecer 是手写 SQL 的执行器：`*sql.DB` 与 `*sql.Tx` 均满足。
type identityExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// identityScanner 是单行扫描入口：`*sql.Row` 与 `*sql.Rows` 均满足。
type identityScanner interface {
	Scan(dest ...any) error
}

// identityBase 是三个适配器共享的连接与事务选择逻辑。
type identityBase struct {
	db *sql.DB
	q  *dbgen.Queries
}

// newIdentityBase 构造共享基座；nil DB 直接拒绝（fail-closed）。
func newIdentityBase(db *sql.DB) (identityBase, error) {
	if db == nil {
		return identityBase{}, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return identityBase{db: db, q: dbgen.New(db)}, nil
}

// queries 返回「当前应当使用的 Queries」：有事务作用域就用事务内的。
//
// 所有走 sqlc 生成物的公开方法都必须经过它，否则事务绑定失效。
func (b *identityBase) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.q == nil {
			return nil, errIdentityScopeQueriesNil
		}
		return s.q, nil
	}
	if b == nil || b.q == nil {
		return nil, errIdentityRepoNil
	}
	return b.q, nil
}

// executor 返回手写 SQL 的执行器：事务作用域优先，否则用 DB。
//
// 作用域存在但 tx 为 nil 时**必须报错**：回落 *sql.DB 会让写操作脱离事务，
// 而调用方以为它在事务里（这正是「行锁 + CAS」被架空的方式）。
func (b *identityBase) executor(ctx context.Context) (identityExecer, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return nil, errIdentityScopeTxNil
		}
		return s.tx, nil
	}
	if b == nil || b.db == nil {
		return nil, errIdentityRepoNil
	}
	return b.db, nil
}

// ─────────────────────────────────────────────────────────────
// 手写 SQL（列清单照抄 db/gen/identity.sql.go，禁止本地增删列）
// ─────────────────────────────────────────────────────────────

// identityUserColumns 是 identity_users 的完整列清单。
//
// 与 GetUserByID / GetUserByEmail / GetUserForUpdate 的选择列表逐字一致；
// 顺序必须与 identityUserRow 的字段顺序一致。
const identityUserColumns = `id, account, password_hash, password_algo, email, phone, phone_masked,
       display_name, customer_type, member_level_id, company, real_name,
       id_card_encrypted, verification_status, verification_message, verified_at,
       referral_code, referrer_user_id, total_sales_cents, status,
       last_login_ip, last_login_at, deleted_at, created_at, updated_at`

// identityFindUserByAccountSQL 是登录主入口。
//
// uk_account 唯一，故至多一行；软删行按不存在处理。
const identityFindUserByAccountSQL = `SELECT ` + identityUserColumns + `
FROM identity_users
WHERE account = ? AND deleted_at IS NULL`

// identityRecordUserLoginSQL 只写两个展示性列；不允许在此改 status/口令。
const identityRecordUserLoginSQL = `UPDATE identity_users
SET last_login_ip = ?, last_login_at = ?
WHERE id = ? AND deleted_at IS NULL`

// identityTransitionVerificationSQL 是实名状态 CAS：以**当前状态**为条件。
const identityTransitionVerificationSQL = `UPDATE identity_users
SET verification_status = ?, verification_message = ?
WHERE id = ? AND verification_status = ? AND deleted_at IS NULL`

// identityAdminColumns 是 identity_admin_users 的完整列清单。
//
// 与 GetAdminByUsername / GetAdminForUpdate 的选择列表逐字一致，顺序与
// identityAdminRow 的字段顺序一致。
const identityAdminColumns = `id, username, password_hash, role_id, nickname, email, status,
       mfa_secret_encrypted, mfa_enabled_at, last_login_at, last_login_ip,
       created_at, updated_at`

// identityGetAdminByIDSQL 是管理员定点读（Get 与权限判定共用）。
// 管理员表无 deleted_at（硬删），不要凭空加软删条件。
const identityGetAdminByIDSQL = `SELECT ` + identityAdminColumns + `
FROM identity_admin_users
WHERE id = ?`

// identityGetAdminRoleIDSQL 读管理员的主角色 ID（RolesByAdmin 用来「主角色优先」）。
const identityGetAdminRoleIDSQL = `SELECT role_id FROM identity_admin_users WHERE id = ?`

// identityUpdateAdminStatusSQL 只改状态位。
const identityUpdateAdminStatusSQL = `UPDATE identity_admin_users SET status = ? WHERE id = ?`

// identityRecordAdminLoginSQL 只写最近登录（展示性字段）。
const identityRecordAdminLoginSQL = `UPDATE identity_admin_users
SET last_login_ip = ?, last_login_at = ?
WHERE id = ?`

// identityGetRoleByIDSQL 读单个角色（权限码 JSON 原样取出，解析在转换函数里）。
const identityGetRoleByIDSQL = `SELECT id, name, label, permissions, created_at, updated_at
FROM identity_roles
WHERE id = ?`

// identityListDiscountsByLevelSQL 列出某等级的全部折扣。
//
// 域契约说顺序不限，但稳定顺序让管理端 diff 与测试断言有意义。
const identityListDiscountsByLevelSQL = `SELECT id, member_level_id, marketing_product_group_id, discount_type,
       discount_ratio_bp, discount_amount_cents, created_at, updated_at
FROM identity_member_level_group_discounts
WHERE member_level_id = ?
ORDER BY marketing_product_group_id, id`

// ─────────────────────────────────────────────────────────────
// 会员仓储（同时满足 UserRepository 与 VerificationRepository）
// ─────────────────────────────────────────────────────────────

// IdentityUserRepo 把会员与实名的查询适配到 `identity` 域。
type IdentityUserRepo struct {
	identityBase
}

// NewIdentityUserRepo 构造会员/实名适配器；nil DB 直接拒绝。
func NewIdentityUserRepo(db *sql.DB) (*IdentityUserRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityUserRepo{identityBase: base}, nil
}

// FindByAccount 按登录账号查找会员。
//
// **必须返回 password_hash**：登录校验与惰性重哈希都以它为条件；少取这一列
// 会让调用方再查一次，多出一个竞态窗口，也多一次高敏列的读放大。
//
// 软删行按不存在处理：返回 identity.ErrUserNotFound（与「真的没有」同形），
// 由域服务决定对外是 401 还是「账号或口令错误」。
func (r *IdentityUserRepo) FindByAccount(ctx context.Context, account string) (*identity.User, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	row, err := scanIdentityUser(ex.QueryRowContext(ctx, identityFindUserByAccountSQL, account))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrUserNotFound
		}
		return nil, fmt.Errorf("adapter: 按账号查询会员失败: %w", err)
	}
	return identityUserToDomain(row), nil
}

// Get 按 ID 读取会员（软删视为不存在）。
func (r *IdentityUserRepo) Get(ctx context.Context, id uint64) (*identity.User, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetUserByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrUserNotFound
		}
		return nil, fmt.Errorf("adapter: 查询会员失败: %w", err)
	}
	// **逐字段构造而非类型转换**：sqlc 的行结构体字段名是 LastLoginIp，
	// 本文件的副本是 LastLoginIP（Go 命名惯例），两者不可直接转换。
	rw := identityUserRow{
		ID: row.ID, Account: row.Account,
		PasswordHash: row.PasswordHash, PasswordAlgo: row.PasswordAlgo,
		Email: row.Email, Phone: row.Phone, PhoneMasked: row.PhoneMasked,
		DisplayName: row.DisplayName, CustomerType: row.CustomerType,
		MemberLevelID: row.MemberLevelID, Company: row.Company,
		RealName: row.RealName, IDCardEncrypted: row.IDCardEncrypted,
		VerificationStatus:  row.VerificationStatus,
		VerificationMessage: row.VerificationMessage,
		VerifiedAt:          row.VerifiedAt, ReferralCode: row.ReferralCode,
		ReferrerUserID: row.ReferrerUserID, TotalSalesCents: row.TotalSalesCents,
		Status: row.Status, LastLoginIP: row.LastLoginIp,
		LastLoginAt: row.LastLoginAt, DeletedAt: row.DeletedAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	return identityUserToDomain(&rw), nil
}

// UpdatePasswordCAS 以旧哈希为条件写回新哈希，返回受影响行数。
//
// **CAS 语义由 SQL 保证**（`WHERE id=? AND password_hash=? AND deleted_at IS NULL`），
// 本层只搬运参数：0 行表示旧哈希已被并发修改或行已软删，调用方必须放弃本次写入，
// 不得重试覆盖。时间原样搬运，不做时区换算。
func (r *IdentityUserRepo) UpdatePasswordCAS(ctx context.Context, id uint64, oldHash, newHash string,
	algo identity.PasswordAlgo, at time.Time) (int64, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	res, err := q.UpdateUserPassword(ctx, dbgen.UpdateUserPasswordParams{
		NewHash:      newHash,
		PasswordAlgo: string(algo),
		UpdatedAt:    at,
		ID:           id,
		OldHash:      oldHash,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: CAS 更新会员口令失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取会员口令 CAS 受影响行数失败: %w", err)
	}
	return affected, nil
}

// UpdateStatus 修改会员启用状态，返回受影响行数。
//
// MySQL 默认返回「变更行数」：0 可能是「行不存在/已软删」也可能是「状态本来
// 就是该值」。域服务先 Get 确认存在性，本层不擅自解释 0。
func (r *IdentityUserRepo) UpdateStatus(ctx context.Context, id uint64, status identity.UserStatus) (int64, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	res, err := q.SetUserStatus(ctx, dbgen.SetUserStatusParams{
		Status: int8(status),
		ID:     id,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 更新会员状态失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取会员状态更新受影响行数失败: %w", err)
	}
	return affected, nil
}

// RecordLogin 写最近登录 IP 与时刻。
//
// 这是展示性字段，写失败可被调用方忽略（域服务只记标记）。时间原样搬运，
// 不做时区换算；IP 是文本列，按存储字节写入。
func (r *IdentityUserRepo) RecordLogin(ctx context.Context, id uint64, clientIP string, at time.Time) error {
	ex, err := r.executor(ctx)
	if err != nil {
		return err
	}
	if _, err := ex.ExecContext(ctx, identityRecordUserLoginSQL, clientIP, at, id); err != nil {
		return fmt.Errorf("adapter: 写入会员最近登录信息失败: %w", err)
	}
	return nil
}

// TransitionVerification 以当前实名状态为条件原子推进状态，返回受影响行数。
//
// 条件更新而不是读-判-写：回调并发到达时，两条都读到 Pending 会让「已认证」
// 与「失败」各写一次。0 行表示状态已被并发回调修改，调用方必须重读后再判，
// **不得**在不回读的情况下重试覆盖。message 原样写回（长度由域校验）。
func (r *IdentityUserRepo) TransitionVerification(ctx context.Context, userID uint64,
	from, to identity.VerificationStatus, message string) (int64, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	res, err := ex.ExecContext(ctx, identityTransitionVerificationSQL,
		int8(to), message, userID, int8(from))
	if err != nil {
		return 0, fmt.Errorf("adapter: 推进实名状态失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取实名状态 CAS 受影响行数失败: %w", err)
	}
	return affected, nil
}

// ─────────────────────────────────────────────────────────────
// 管理员 / RBAC / 登录审计
// ─────────────────────────────────────────────────────────────

// IdentityAdminRepo 把管理员、角色与登录审计适配到 `identity` 域。
type IdentityAdminRepo struct {
	identityBase
}

// NewIdentityAdminRepo 构造管理员适配器；nil DB 直接拒绝。
func NewIdentityAdminRepo(db *sql.DB) (*IdentityAdminRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityAdminRepo{identityBase: base}, nil
}

// FindByUsername 按登录账号查找管理员。
//
// 走生成查询 GetAdminByUsername：**故意不过滤 status**——禁用账号必须能被读出来，
// 否则「口令正确但账号被禁用」无法回显 403。password_hash 必须回传，理由同会员侧。
// 不存在返回 identity.ErrAdminNotFound。
func (r *IdentityAdminRepo) FindByUsername(ctx context.Context, username string) (*identity.AdminUser, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetAdminByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrAdminNotFound
		}
		return nil, fmt.Errorf("adapter: 按账号查询管理员失败: %w", err)
	}
	// **逐字段构造**：同 identityUserRow 的理由（sqlc 的 Ip vs 本文件的 IP）。
	rw := identityAdminRow{
		ID: row.ID, Username: row.Username,
		PasswordHash: row.PasswordHash, RoleID: row.RoleID,
		Nickname: row.Nickname, Email: row.Email, Status: row.Status,
		MfaSecretEncrypted: row.MfaSecretEncrypted,
		MfaEnabledAt:       row.MfaEnabledAt, LastLoginAt: row.LastLoginAt,
		LastLoginIP: row.LastLoginIp, CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt,
	}
	return identityAdminToDomain(&rw), nil
}

// Get 按 ID 读取管理员（禁用中的管理员同样要能读出）。
func (r *IdentityAdminRepo) Get(ctx context.Context, id uint64) (*identity.AdminUser, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	row, err := scanIdentityAdmin(ex.QueryRowContext(ctx, identityGetAdminByIDSQL, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrAdminNotFound
		}
		return nil, fmt.Errorf("adapter: 查询管理员失败: %w", err)
	}
	return identityAdminToDomain(row), nil
}

// RoleByID 读取角色；不存在返回 identity.ErrRoleNotFound。
//
// permissions 是 JSON 列：解析失败必须**报错**（fail-closed），不得当成空数组
// 放行——那会把一条坏角色行变成「合法但无权限」或更糟的「默认放行」。
func (r *IdentityAdminRepo) RoleByID(ctx context.Context, roleID uint64) (*identity.AdminRole, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	var (
		row identityRoleRow
		raw []byte
	)
	if err := ex.QueryRowContext(ctx, identityGetRoleByIDSQL, roleID).Scan(
		&row.ID, &row.Name, &row.Label, &raw, &row.CreatedAt, &row.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrRoleNotFound
		}
		return nil, fmt.Errorf("adapter: 查询角色失败: %w", err)
	}
	return identityRoleToDomain(&row, json.RawMessage(raw))
}

// RolesByAdmin 读取管理员的**全部**角色（主角色 + 关联表绑定）。
//
// 走生成查询 ListAdminRoles：以角色表为基表，两处绑定都取、天然去重，按 id 升序。
// 域契约要求「主角色优先」，生成查询明确不保证这一点，所以这里读一次
// admin_users.role_id 把主角色提到最前（其余保持 id 升序）。
//
// 管理员不存在时**返回空集而不是错误**（与生成查询注释一致）：存在性判定由
// FindByUsername/Get 负责，本方法只回答「绑定了哪些角色」。
func (r *IdentityAdminRepo) RolesByAdmin(ctx context.Context, adminUserID uint64) ([]identity.AdminRole, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListAdminRoles(ctx, dbgen.ListAdminRolesParams{AdminUserID: adminUserID})
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询管理员角色失败: %w", err)
	}
	roles := make([]identity.AdminRole, 0, len(rows))
	for i := range rows {
		role, convErr := identityRoleToDomain(&identityRoleRow{
			ID:        rows[i].ID,
			Name:      rows[i].Name,
			Label:     rows[i].Label,
			CreatedAt: rows[i].CreatedAt,
			UpdatedAt: rows[i].UpdatedAt,
		}, rows[i].Permissions)
		if convErr != nil {
			return nil, convErr
		}
		roles = append(roles, *role)
	}
	if len(roles) < 2 {
		return roles, nil
	}
	// 主角色优先：只做重排，不改变集合内容（去重已由 SQL 保证）。
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	var primaryID uint64
	if err := ex.QueryRowContext(ctx, identityGetAdminRoleIDSQL, adminUserID).Scan(&primaryID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return roles, nil
		}
		return nil, fmt.Errorf("adapter: 读取管理员主角色失败: %w", err)
	}
	return identityPrimaryRoleFirst(roles, primaryID), nil
}

// AppendLoginLog 追加一条登录审计（append-only，永不更新）。
//
// 审计写入失败必须由调用方当成登录失败处理（管理员侧的安全红线），所以这里
// 不做任何「尽力而为」的吞错。失败登录同样必须能落库：admin_user_id 为 NULL
// 时写 SQL NULL（不建 FK 就是为此）。快照列由域在落库前截断/校验。
func (r *IdentityAdminRepo) AppendLoginLog(ctx context.Context, log *identity.AdminLoginLog) error {
	if log == nil {
		return errors.New("adapter: 登录审计不能为 nil")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if err := q.InsertAdminLoginLog(ctx, dbgen.InsertAdminLoginLogParams{
		AdminUserID:     identityUint64PtrToNull(log.AdminUserID),
		Username:        log.Username,
		Nickname:        log.Nickname,
		RoleName:        log.RoleName,
		Status:          uint8(log.Status),
		FailureReason:   string(log.FailureReason),
		ClientIp:        log.ClientIP,
		Browser:         log.Browser,
		OperatingSystem: log.OperatingSystem,
		LoggedAt:        log.LoggedAt,
	}); err != nil {
		return fmt.Errorf("adapter: 写入管理员登录审计失败: %w", err)
	}
	return nil
}

// UpdateStatus 修改管理员启用状态，返回受影响行数（0 = 行不存在）。
func (r *IdentityAdminRepo) UpdateStatus(ctx context.Context, id uint64, status identity.AdminStatus) (int64, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	res, err := ex.ExecContext(ctx, identityUpdateAdminStatusSQL, int8(status), id)
	if err != nil {
		return 0, fmt.Errorf("adapter: 更新管理员状态失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取管理员状态更新受影响行数失败: %w", err)
	}
	return affected, nil
}

// RecordLogin 写管理员最近登录 IP 与时刻（展示性字段，失败可忽略）。
func (r *IdentityAdminRepo) RecordLogin(ctx context.Context, id uint64, clientIP string, at time.Time) error {
	ex, err := r.executor(ctx)
	if err != nil {
		return err
	}
	if _, err := ex.ExecContext(ctx, identityRecordAdminLoginSQL, clientIP, at, id); err != nil {
		return fmt.Errorf("adapter: 写入管理员最近登录信息失败: %w", err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 会员等级与折扣
// ─────────────────────────────────────────────────────────────

// IdentityLevelRepo 把会员等级与折扣查询适配到 `identity` 域。
type IdentityLevelRepo struct {
	identityBase
}

// NewIdentityLevelRepo 构造等级适配器；nil DB 直接拒绝。
func NewIdentityLevelRepo(db *sql.DB) (*IdentityLevelRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityLevelRepo{identityBase: base}, nil
}

// ListLevels 返回全部等级（含停用）；停用过滤由域在 Go 侧完成。
func (r *IdentityLevelRepo) ListLevels(ctx context.Context) ([]identity.MemberLevel, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListMemberLevels(ctx)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询会员等级失败: %w", err)
	}
	out := make([]identity.MemberLevel, 0, len(rows))
	for i := range rows {
		out = append(out, *identityMemberLevelToDomain(&rows[i]))
	}
	return out, nil
}

// GetLevel 按 ID 读取等级；不存在返回 identity.ErrMemberLevelNotFound。
func (r *IdentityLevelRepo) GetLevel(ctx context.Context, id uint64) (*identity.MemberLevel, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetMemberLevelByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrMemberLevelNotFound
		}
		return nil, fmt.Errorf("adapter: 查询会员等级失败: %w", err)
	}
	return identityMemberLevelToDomain(&row), nil
}

// ListDiscountsByLevel 返回某等级的全部折扣配置。
//
// 无数据返回**空切片而非 nil**：域服务用整包遍历/校验，nil 会让「没有配置」
// 与「查询失败后零值」在某些调用方难以区分。
func (r *IdentityLevelRepo) ListDiscountsByLevel(ctx context.Context, levelID uint64) ([]identity.GroupDiscount, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := ex.QueryContext(ctx, identityListDiscountsByLevelSQL, levelID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询等级折扣失败: %w", err)
	}
	defer rows.Close()

	out := make([]identity.GroupDiscount, 0, 8)
	for rows.Next() {
		row, scanErr := scanIdentityDiscountRow(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描等级折扣行失败: %w", scanErr)
		}
		out = append(out, *identityDiscountToDomain(row))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历等级折扣失败: %w", err)
	}
	return out, nil
}

// GetDiscount 读取「等级 × 营销组」的唯一折扣；不存在返回 identity.ErrDiscountNotFound。
func (r *IdentityLevelRepo) GetDiscount(ctx context.Context, levelID, groupID uint64) (*identity.GroupDiscount, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetGroupDiscount(ctx, dbgen.GetGroupDiscountParams{
		MemberLevelID:           levelID,
		MarketingProductGroupID: groupID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrDiscountNotFound
		}
		return nil, fmt.Errorf("adapter: 查询等级折扣失败: %w", err)
	}
	return identityDiscountToDomain(&identityDiscountRow{
		ID:                      row.ID,
		MemberLevelID:           row.MemberLevelID,
		MarketingProductGroupID: row.MarketingProductGroupID,
		DiscountType:            row.DiscountType,
		DiscountRatioBp:         row.DiscountRatioBp,
		DiscountAmountCents:     row.DiscountAmountCents,
		CreatedAt:               row.CreatedAt,
		UpdatedAt:               row.UpdatedAt,
	}), nil
}

// ─────────────────────────────────────────────────────────────
// 编译期断言：适配器必须真的满足域接口
// ─────────────────────────────────────────────────────────────

var (
	_ identity.UserRepository         = (*IdentityUserRepo)(nil)
	_ identity.VerificationRepository = (*IdentityUserRepo)(nil)
	_ identity.AdminRepository        = (*IdentityAdminRepo)(nil)
	_ identity.LevelRepository        = (*IdentityLevelRepo)(nil)
)

// 实名管理端的三条依赖必须由**同一个** adapter 类型链满足：
//
//	VerificationAdminService(users, sessions, repo)
//	                          ↑        ↑        ↑
//	                 IdentityUserRepo  │   IdentityVerificationAdminRepo
//	                                   IdentityVerificationSessionRepo
//
// 三条断言分开写（而不是并进上面的对照块）是为了让「装配时缺哪一个」
// 在编译期就看得出来：它们分别由三个构造器产出，而 verification_admin.go
// 的构造函数要求三者同时非 nil。
var (
	_ identity.VerificationUserReader        = (*IdentityUserRepo)(nil)
	_ identity.VerificationSessionRepository = (*IdentityVerificationSessionRepo)(nil)
	_ identity.VerificationAdminRepository   = (*IdentityVerificationAdminRepo)(nil)
)

// ─────────────────────────────────────────────────────────────
// 行 → 域模型
// ─────────────────────────────────────────────────────────────

// identityUserRow 是手写会员查询的扫描目标。
//
// 字段名、类型、顺序与 dbgen.GetUserByIDRow / GetUserByEmailRow /
// GetUserForUpdateRow 完全一致，因此生成行可以直接转换成本类型，
// 共用同一个转换函数（两个转换函数一旦分叉，两条读路径的字段映射必然漂移）。
type identityUserRow struct {
	ID                  uint64
	Account             string
	PasswordHash        string
	PasswordAlgo        string
	Email               sql.NullString
	Phone               sql.NullString
	PhoneMasked         sql.NullString
	DisplayName         string
	CustomerType        string
	MemberLevelID       sql.NullInt64
	Company             string
	RealName            string
	IDCardEncrypted     sql.NullString
	VerificationStatus  int8
	VerificationMessage string
	VerifiedAt          sql.NullTime
	ReferralCode        sql.NullString
	ReferrerUserID      sql.NullInt64
	TotalSalesCents     int64
	Status              int8
	// LastLoginIP 用全大写缩写（Go 惯例）；本行豁免 revive 是因为
	// 该结构体必须与 sqlc 生成的 GetUserByIDRow 逐字段一致才能直接转换，
	// 而 sqlc 把 last_login_ip 转成了 LastLoginIp。
	LastLoginIP sql.NullString
	LastLoginAt sql.NullTime
	DeletedAt   sql.NullTime
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// scanIdentityUser 按 identityUserColumns 的顺序扫描一行。
func scanIdentityUser(s identityScanner) (*identityUserRow, error) {
	var row identityUserRow
	if err := s.Scan(
		&row.ID,
		&row.Account,
		&row.PasswordHash,
		&row.PasswordAlgo,
		&row.Email,
		&row.Phone,
		&row.PhoneMasked,
		&row.DisplayName,
		&row.CustomerType,
		&row.MemberLevelID,
		&row.Company,
		&row.RealName,
		&row.IDCardEncrypted,
		&row.VerificationStatus,
		&row.VerificationMessage,
		&row.VerifiedAt,
		&row.ReferralCode,
		&row.ReferrerUserID,
		&row.TotalSalesCents,
		&row.Status,
		&row.LastLoginIP,
		&row.LastLoginAt,
		&row.DeletedAt,
		&row.CreatedAt,
		&row.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &row, nil
}

// identityUserToDomain 把扫描行搬成域模型。
//
// **只做字段搬运**：NULL ↔ nil、枚举强转、金额原样（分，int64）。
// 不做 Validate——域服务在入口处决定校验时机，适配器提前失败会让「读到一个
// 坏行」与「查询失败」在调用方无法区分。
func identityUserToDomain(row *identityUserRow) *identity.User {
	if row == nil {
		return nil
	}
	return &identity.User{
		ID:                  row.ID,
		Account:             row.Account,
		PasswordHash:        row.PasswordHash,
		PasswordAlgo:        identity.PasswordAlgo(row.PasswordAlgo),
		Email:               identityNullToStringPtr(row.Email),
		Phone:               identityNullToStringPtr(row.Phone),
		PhoneMasked:         identityNullToStringPtr(row.PhoneMasked),
		DisplayName:         row.DisplayName,
		CustomerType:        identity.CustomerType(row.CustomerType),
		MemberLevelID:       identityNullToUint64Ptr(row.MemberLevelID),
		Company:             row.Company,
		RealName:            row.RealName,
		IDCardEncrypted:     identityNullToStringPtr(row.IDCardEncrypted),
		VerificationStatus:  identity.VerificationStatus(row.VerificationStatus),
		VerificationMessage: row.VerificationMessage,
		VerifiedAt:          identityNullToTimePtr(row.VerifiedAt),
		ReferralCode:        identityNullToStringPtr(row.ReferralCode),
		ReferrerUserID:      identityNullToUint64Ptr(row.ReferrerUserID),
		TotalSalesCents:     row.TotalSalesCents,
		Status:              identity.UserStatus(row.Status),
		LastLoginIP:         identityNullToStringPtr(row.LastLoginIP),
		LastLoginAt:         identityNullToTimePtr(row.LastLoginAt),
		DeletedAt:           identityNullToTimePtr(row.DeletedAt),
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
	}
}

// identityAdminRow 是手写管理员查询的扫描目标。
//
// 与 dbgen.GetAdminByUsernameRow / GetAdminForUpdateRow 字段名、类型、顺序一致。
// 域模型 AdminUser 没有 MFA 密文字段：密文只在 MFA 用例里按需读取，登录主路径
// 不应把它带进内存（少一处泄露面），故这里扫描后丢弃。
type identityAdminRow struct {
	ID                 uint64
	Username           string
	PasswordHash       string
	RoleID             uint64
	Nickname           sql.NullString
	Email              sql.NullString
	Status             int8
	MfaSecretEncrypted sql.NullString
	MfaEnabledAt       sql.NullTime
	LastLoginAt        sql.NullTime
	LastLoginIP        sql.NullString
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// scanIdentityAdmin 按 identityAdminColumns 的顺序扫描一行。
func scanIdentityAdmin(s identityScanner) (*identityAdminRow, error) {
	var row identityAdminRow
	if err := s.Scan(
		&row.ID,
		&row.Username,
		&row.PasswordHash,
		&row.RoleID,
		&row.Nickname,
		&row.Email,
		&row.Status,
		&row.MfaSecretEncrypted,
		&row.MfaEnabledAt,
		&row.LastLoginAt,
		&row.LastLoginIP,
		&row.CreatedAt,
		&row.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &row, nil
}

// identityAdminToDomain 把管理员行搬成域模型。
//
// Nickname 在库里是 NULL，但域模型是 string（空串=未设置）：NULL 与空串在
// 展示语义上等价，这里归一成空串；其余可空列保持 NULL ↔ nil。
// MFAEnabled 由 mfa_enabled_at 是否非空推导——与迁移注释「NULL 表示未启用」一致。
func identityAdminToDomain(row *identityAdminRow) *identity.AdminUser {
	if row == nil {
		return nil
	}
	mfaEnabledAt := identityNullToTimePtr(row.MfaEnabledAt)
	return &identity.AdminUser{
		ID:           row.ID,
		Username:     row.Username,
		PasswordHash: row.PasswordHash,
		RoleID:       row.RoleID,
		Nickname:     identityNullToString(row.Nickname),
		Email:        identityNullToStringPtr(row.Email),
		Status:       identity.AdminStatus(row.Status),
		MFAEnabled:   mfaEnabledAt != nil,
		MFAEnabledAt: mfaEnabledAt,
		LastLoginAt:  identityNullToTimePtr(row.LastLoginAt),
		LastLoginIP:  identityNullToStringPtr(row.LastLoginIP),
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}
}

// identityRoleRow 是角色查询的扫描目标（permissions 单独处理）。
type identityRoleRow struct {
	ID        uint64
	Name      string
	Label     sql.NullString
	CreatedAt time.Time
	UpdatedAt time.Time
}

// identityRoleToDomain 把角色行 + 权限码 JSON 搬成域模型。
//
// 权限码解析是**唯一需要判断的转换**：
//   - NULL / 空字节 → 视为空数组（角色可以合法地没有任何权限）；
//   - 非数组、含非字符串元素、含空串 → 报错（fail-closed）。空串权限码在
//     AdminRole.HasPermission("") 下恒为 false，但保留它会让域模型 Validate
//     失败于更晚的写路径，错误信息也更难定位。
//
// 不在这里做去重/排序：域契约要求「重复即报错」，静默去重会掩盖数据缺陷。
func identityRoleToDomain(row *identityRoleRow, raw json.RawMessage) (*identity.AdminRole, error) {
	if row == nil {
		return nil, errors.New("adapter: 角色行为 nil")
	}
	perms := make([]string, 0, 8)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &perms); err != nil {
			return nil, fmt.Errorf("adapter: 角色 %d 的权限码不是 JSON 字符串数组: %w", row.ID, err)
		}
	}
	for _, code := range perms {
		if code == "" {
			return nil, fmt.Errorf("adapter: 角色 %d 的权限码含空串（数据损坏）", row.ID)
		}
	}
	return &identity.AdminRole{
		ID:          row.ID,
		Name:        row.Name,
		Label:       identityNullToString(row.Label),
		Permissions: perms,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}, nil
}

// identityPrimaryRoleFirst 把主角色提到最前，其余保持原序。
//
// 只做重排：不增删元素，因此不会改变权限并集。主角色不在集合里（关联表绑定了
// 其它角色但主角色行缺失）时保持原序——那属于数据完整性问题，由域决定怎么报。
func identityPrimaryRoleFirst(roles []identity.AdminRole, primaryID uint64) []identity.AdminRole {
	if primaryID == 0 {
		return roles
	}
	idx := -1
	for i := range roles {
		if roles[i].ID == primaryID {
			idx = i
			break
		}
	}
	if idx <= 0 {
		return roles
	}
	out := make([]identity.AdminRole, 0, len(roles))
	out = append(out, roles[idx])
	out = append(out, roles[:idx]...)
	out = append(out, roles[idx+1:]...)
	return out
}

// identityMemberLevelToDomain 转换等级行。
func identityMemberLevelToDomain(row *dbgen.IdentityMemberLevel) *identity.MemberLevel {
	if row == nil {
		return nil
	}
	return &identity.MemberLevel{
		ID:        row.ID,
		Name:      row.Name,
		Status:    identity.MemberLevelStatus(row.Status),
		Remark:    identityNullToStringPtr(row.Remark),
		CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt,
	}
}

// identityDiscountRow 是折扣行的扫描目标。
type identityDiscountRow struct {
	ID                      uint64
	MemberLevelID           uint64
	MarketingProductGroupID uint64
	DiscountType            int8
	DiscountRatioBp         sql.NullInt32
	DiscountAmountCents     sql.NullInt64
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// scanIdentityDiscountRow 按 identityListDiscountsByLevelSQL 的顺序扫描一行。
func scanIdentityDiscountRow(s identityScanner) (*identityDiscountRow, error) {
	var row identityDiscountRow
	if err := s.Scan(
		&row.ID,
		&row.MemberLevelID,
		&row.MarketingProductGroupID,
		&row.DiscountType,
		&row.DiscountRatioBp,
		&row.DiscountAmountCents,
		&row.CreatedAt,
		&row.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &row, nil
}

// identityDiscountToDomain 转换折扣行。
//
// **两列互斥，禁止把 NULL 当 0**：discount_type=1 只读 ratio_bp，=2 只读
// amount_cents。把 NULL 伪造成 0 会让「无固定减免」变成「减免 0 元」（金额没错，
// 但形状校验会误判成合法），而类型未知时的错由域 Validate 报出。
func identityDiscountToDomain(row *identityDiscountRow) *identity.GroupDiscount {
	if row == nil {
		return nil
	}
	return &identity.GroupDiscount{
		ID:                      row.ID,
		MemberLevelID:           row.MemberLevelID,
		MarketingProductGroupID: row.MarketingProductGroupID,
		Type:                    identity.DiscountType(row.DiscountType),
		RatioBp:                 identityNullInt32ToPtr(row.DiscountRatioBp),
		AmountCents:             identityNullToInt64Ptr(row.DiscountAmountCents),
	}
}

// ─────────────────────────────────────────────────────────────
// 可空列互转（前缀 identity 避免与同包其它域适配器重名）
// ─────────────────────────────────────────────────────────────

// identityNullToStringPtr 可空字符串 → 指针；NULL 保持 nil。
func identityNullToStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

// identityNullToString 可空字符串 → 值；NULL 归一成空串。
//
// 仅用于域模型本身就是 string 的列（如 AdminUser.Nickname / AdminRole.Label），
// 这种情况下「NULL」与「空串」在展示语义上等价。
func identityNullToString(v sql.NullString) string {
	if !v.Valid {
		return ""
	}
	return v.String
}

// identityNullToUint64Ptr 可空无符号 ID → 指针；NULL 保持 nil。
//
// **不做 NULL → 0**：域模型明确 0 是非法的假引用（如 MemberLevelID 的
// 「nil = 未分级，不是 0 级」）。
func identityNullToUint64Ptr(v sql.NullInt64) *uint64 {
	// **负值与非正值都返回 nil**：DB 里 BIGINT UNSIGNED 的列被 sqlc 映射成
	// sql.NullInt64 时，理论上不会出现负数；但若出现（脏数据/驱动异常），
	// 直接转 uint64 会回绕成极大值，导致「引用到不存在的 ID」。
	if !v.Valid || v.Int64 <= 0 {
		return nil
	}
	n := v.Int64
	return ptrUint64(n)
}

// ptrUint64 把已确认 >0 的 int64 转成 *uint64。
func ptrUint64(n int64) *uint64 {
	// 走字符串往返：`strconv.ParseUint` 的返回值是 uint64，
	// 全程没有 int64→uint64 的显式窄化，因此不需要边界断言也不会溢出。
	// 代价是一次分配，但这条路径只在读行时用，不在热路径上。
	u, err := strconv.ParseUint(strconv.FormatInt(n, 10), 10, 64)
	if err != nil {
		// n > 0 已保证可解析
		return nil
	}
	return &u
}

// identityUint64PtrToNull 指针 → 可空无符号 ID；nil 保持 NULL。
func identityUint64PtrToNull(v *uint64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	// uint64 → int64：域模型的 ID 来自 DB 的 BIGINT UNSIGNED，
	// 实际值远小于 MaxInt64；但仍做上界检查，超界返回 NULL 而不是回绕成负数。
	const maxInt64 = uint64(1)<<63 - 1
	if *v > maxInt64 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

// identityNullToInt64Ptr 可空 int64 → 指针；NULL 保持 nil（金额列原样，分）。
func identityNullToInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

// identityNullInt32ToPtr 可空 int32 → 指针；NULL 保持 nil（万分比列原样）。
func identityNullInt32ToPtr(v sql.NullInt32) *int32 {
	if !v.Valid {
		return nil
	}
	n := v.Int32
	return &n
}

// identityNullToTimePtr 可空时间 → 指针；NULL 保持 nil。
//
// 不把 NULL 伪造成零值时间：零值会参与「最近登录」排序与过期判断，
// 语义与「从未发生」完全不同。
func identityNullToTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time
	return &t
}

// 编译期断言：三个适配器必须满足 identity 域的仓储契约。
//
// **这条断言是唯一能保证「适配器真的实现了接口」的静态手段**——
// 没有它，漏实现一个方法只会在运行时被调用时才暴露。
var (
	_ identity.UserRepository  = (*IdentityUserRepo)(nil)
	_ identity.AdminRepository = (*IdentityAdminRepo)(nil)
	_ identity.LevelRepository = (*IdentityLevelRepo)(nil)
)
