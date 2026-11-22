// admin_staff.go —— 管理端「员工账号」（RBAC 的管理员）用例层。
//
// # 为什么在 identity 域而不是新建 internal/staff
//
// 契约里的资源名是 staff，但 Go 侧「管理员 + 角色 + 权限」的全部模型、查询
// 与登录路径都已经在 identity 域（model.go 的 AdminUser / AdminRole、
// admin.go 的 AdminRepository / AdminService、db/queries/identity/identity.sql）。
// 新建 internal/staff 会把同一批表拆进两个域，直接违反「域之间不互相 import」。
//
// # 为什么不扩 AdminRepository
//
// 那个接口只服务**登录**（FindByUsername / Get / RolesByAdmin / AppendLoginLog /
// UpdateStatus / RecordLogin）。把 List / Insert / Delete / 口令写方法塞进去，
// 会让登录路径被迫依赖一批它永远不会调用的写方法——任何一次列表查询的签名
// 变动都会牵动登录的装配断言，而登录是全站唯一的身份入口。
// 因此这里另立 AdminStaffRepository，由同一个适配器实现（见 cmd/adapter）。
//
// # 不变量全部来自旧库 AdminStaffService.php
//
//  1. 不能停用 / 删除当前登录的管理员自己；
//  2. 最后一个启用中的超管：不能停用、不能删除、不能移除其超管角色；
//  3. 只能删除**已停用**的账号（契约 409）；
//  4. 非超管操作者不得指派超管角色，也不得指派含自身未持有权限的角色；
//  5. 重置他人口令必须是超管；
//  6. 任何状态变更与口令重置都必须吊销该管理员的**全部**会话。
//
// 旧库用 `AdminPermissions::ALL = '*'` 表示超管。这里保持同一判据（角色权限码
// 数组含字面量 "*"），因为角色数据是从旧库迁过来的，换一种表示会让存量超管
// 在切换瞬间失去权限。
package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/contract"
	"caiwu/reconstruction/internal/platform/errs"
)

// superAdminPermissionCode 是超管的权限码（旧库 AdminPermissions::ALL）。
//
// **刻意写成字面量而不是引用一个"任何权限都匹配"的通配实现**：
// 权限判定必须逐字比较，否则 `user.*` 这类前缀通配会让「持有 user.manage
// 的人自动获得 user.delete」——那是另一条需要单独裁决的授权模型。
const superAdminPermissionCode = "*"

// minAdminStaffPasswordRunes 是**管理端**新建/重置口令的长度下限。
//
// 与会员侧共用的 ValidateNewPassword（min 8）分开：契约 `adminCreateStaff` /
// `adminResetStaffPassword` 写的是 minLength: 12（openapi 5205 / 5326），
// 而会员侧的下限受存量短口令约束不能提高。把管理端加严放在本文件，
// **不得**去改 ValidateNewPassword 的共用下限（那会锁死存量会员）。
const minAdminStaffPasswordRunes = 12

// maxAdminStaffPasswordRunes 对齐契约的 maxLength: 128。
const maxAdminStaffPasswordRunes = 128

// 管理员账号允许的字符集（旧库 CreateStaffRequest 的 regex）。
//
// 只做「不含空白与控制字符」的宽松校验而不是照抄旧正则：旧正则排除了 `+`、
// 中文名等合法写法，而账号一旦创建就无法改名（本批 update 不接受 username）。
func validateAdminStaffUsername(raw string) (string, error) {
	username := strings.TrimSpace(raw)
	if username == "" {
		return "", invalidField("username", "不能为空")
	}
	if utf8.RuneCountInString(username) > maxAdminUsernameLen {
		return "", invalidField("username", fmt.Sprintf("长度超出上限（最多 %d 个字符）", maxAdminUsernameLen))
	}
	if strings.ContainsAny(username, " \t\r\n") {
		return "", invalidField("username", "不能含空白字符")
	}
	return username, nil
}

// validateAdminStaffPassword 是管理端口令策略（下限 12、上限 128）。
//
// 长度按 rune 计：中文口令按字符数判断才符合用户直觉（与 ValidateNewPassword 同口径）。
func validateAdminStaffPassword(plain string) error {
	if plain == "" {
		return invalidField("password", "不能为空")
	}
	n := utf8.RuneCountInString(plain)
	if n < minAdminStaffPasswordRunes {
		return invalidField("password",
			fmt.Sprintf("至少 %d 个字符（当前 %d）", minAdminStaffPasswordRunes, n))
	}
	if n > maxAdminStaffPasswordRunes {
		return invalidField("password",
			fmt.Sprintf("最多 %d 个字符（当前 %d）", maxAdminStaffPasswordRunes, n))
	}
	if len(plain) > maxPlaintextBytes {
		// bcrypt 前的硬上限（PH S0）：超长明文是 CPU 放大面，不是「更安全的口令」。
		return invalidField("password", "口令过长")
	}
	return nil
}

// validateAdminStaffEmail 校验邮箱（可空）。空串 / nil 表示「不填」。
//
// 复用 client_auth_extra.go 的 validateEmailAddress：它已经排除了空白、尖括号、
// 连续点与首尾点，并给出字段级 422。这里只额外把空值归一成 nil。
func validateAdminStaffEmail(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	v := strings.TrimSpace(*raw)
	if v == "" {
		return nil, nil
	}
	if err := validateEmailAddress(v); err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(v) > maxAdminEmailLen {
		return nil, invalidField("email",
			fmt.Sprintf("长度超出上限（最多 %d 个字符）", maxAdminEmailLen))
	}
	return &v, nil
}

// validateAdminStaffDisplayName 校验显示名（契约 display_name ↔ DB nickname）。
func validateAdminStaffDisplayName(raw *string) (string, error) {
	if raw == nil {
		return "", nil
	}
	v := strings.TrimSpace(*raw)
	if utf8.RuneCountInString(v) > maxAdminNicknameLen {
		return "", invalidField("display_name",
			fmt.Sprintf("长度超出上限（最多 %d 个字符）", maxAdminNicknameLen))
	}
	return v, nil
}

// AdminStaffListQuery 是员工列表的查询条件。
//
// Status 为 nil 表示不过滤；取值由 HTTP 层从枚举 active/disabled 翻译成
// AdminStatus，适配器不得再解释未知值。
type AdminStaffListQuery struct {
	Status *AdminStatus
	RoleID *uint64
	// Keyword 按 username / nickname / email 模糊搜索；空串表示不搜索。
	Keyword string
	Limit   int32
	Offset  int32
}

// AdminStaff 是员工列表 / 详情的**脱敏视图**。
//
// 刻意不含 PasswordHash / MFASecretEncrypted：列表一次返回 N 行，任何一次把
// AdminUser 直接透出都会把口令哈希带进前端缓存。角色按「主角色优先」排序，
// 与 RolesByAdmin 的契约一致。
type AdminStaff struct {
	ID          uint64
	Username    string
	DisplayName string
	Email       *string
	Status      AdminStatus
	Roles       []AdminRole
	MFAEnabled  bool
	LastLoginAt *time.Time
	LastLoginIP *string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// PrimaryRoleID 返回主角色 ID（首个角色）；无角色返回 0。
func (s *AdminStaff) PrimaryRoleID() uint64 {
	if s == nil || len(s.Roles) == 0 {
		return 0
	}
	return s.Roles[0].ID
}

// HasPermission 报告员工的角色并集是否含指定权限码。
//
// 超管（任一角色含 "*"）对任何非空权限码都返回 true——这是旧库
// `hasPermission` 的语义，必须保留：存量超管的角色里只有 "*"，逐字比较会让
// 他们在切换瞬间失去全部权限。
func (s *AdminStaff) HasPermission(code string) bool {
	if s == nil || code == "" {
		return false
	}
	for i := range s.Roles {
		if s.Roles[i].HasPermission(superAdminPermissionCode) {
			return true
		}
		if s.Roles[i].HasPermission(code) {
			return true
		}
	}
	return false
}

// IsSuperAdmin 报告员工是否持有超管角色。
func (s *AdminStaff) IsSuperAdmin() bool {
	return s.HasPermission(superAdminPermissionCode)
}

// AdminStaffCreate 是新建员工的输入（已由 HTTP 层解析、此处再校验）。
type AdminStaffCreate struct {
	Username    string
	Password    string
	DisplayName *string
	Email       *string
	RoleIDs     []uint64
}

// AdminStaffPatch 是修改员工的输入。
//
// 用「Set + 指针值」而不是裸指针区分三种情形：未提供（Set=false，保持原值）、
// 显式置空（Set=true 且 Value=nil，写 NULL）、显式设值（Set=true 且 Value 非 nil）。
// 裸指针无法同时表达后两者——而契约 PATCH 的 `display_name: null` 与「不传
// display_name」是两种不同的意图，混为一谈会让「清空昵称」永远做不到。
// RoleIDs 同理：nil 表示不改角色；非 nil 时**全量替换**（与旧库 syncPrimaryRole
// 的「删光再插」一致）。
type AdminStaffPatch struct {
	DisplayName    string
	DisplayNameSet bool
	Email          *string
	EmailSet       bool
	RoleIDs        []uint64
}

// AdminStaffRepository 是管理端员工用例的持久化契约。
//
// 与 AdminRepository 分开的理由见文件头。所有写方法都要求调用方已在事务内
// （InTx）——「改主表 + 改关联表 + 写审计」必须原子，否则会留下
// 「角色换了但主角色没换」这类两处不一致的行。
type AdminStaffRepository interface {
	// List 按条件分页列出员工（含角色并集），返回同条件的总数。
	List(ctx context.Context, q AdminStaffListQuery) ([]AdminStaff, int64, error)
	// Get 按 ID 读取单个员工（含角色）；不存在返回 ErrAdminNotFound。
	Get(ctx context.Context, id uint64) (*AdminStaff, error)
	// InTx 在一个事务内执行 fn（写路径专用）。
	InTx(ctx context.Context, fn func(ctx context.Context) error) error
	// Insert 新建管理员，返回新 ID（主表 + 主角色列）。
	Insert(ctx context.Context, in AdminStaffCreate, roleID uint64, passwordHash string) (uint64, error)
	// Update 全量覆盖可写列（display_name / email / role_id / status）。
	//
	// 列全量覆盖而不是动态 SQL：动态 UPDATE 会让「某个字段忘了传」变成
	// 「静默保留原值」，而调用方以为已经写入。
	Update(ctx context.Context, id uint64, displayName string, email *string, roleID uint64) error
	// Delete 硬删管理员（表无 deleted_at，与旧库 $staff->delete() 一致）。
	Delete(ctx context.Context, id uint64) error
	// ReplaceRoles 全量替换关联表绑定（删光再插，与旧库 syncPrimaryRole 一致）。
	ReplaceRoles(ctx context.Context, id uint64, roleIDs []uint64) error
	// UpdateStatus 修改启用状态，返回受影响行数（0 = 行已不存在）。
	UpdateStatus(ctx context.Context, id uint64, status AdminStatus) (int64, error)
	// UpdatePassword 写入新的口令哈希。
	UpdatePassword(ctx context.Context, id uint64, passwordHash string) error
	// CountOtherActiveSuperAdmins 统计**除 id 之外**仍处于启用状态的超管数。
	//
	// 这是「最后一个超管」保护的唯一判据：它在事务内执行，与随后的写操作
	// 共享同一快照。判据放在这里而不是 Go 循环里，是因为「把全部启用管理员
	// 读出来再过滤」在管理员数量增长后会变成一次全表扫描 + 权限 JSON 解析。
	CountOtherActiveSuperAdmins(ctx context.Context, id uint64) (int64, error)
	// LockOtherActiveSuperAdminIDs 行锁读取「除 id 外、启用且持超管角色」的管理员 ID。
	//
	// 与 CountOtherActiveSuperAdmins 的区别是**加行锁**（`SELECT ... FOR UPDATE`）：
	// 两个并发的「移除最后一个超管」事务在此串行，先到者改完后后到者重新计数
	// 看不到对方，从而被正确拒绝（IDN-SUPERADMIN-TX-07）。**必须在事务内调用**。
	LockOtherActiveSuperAdminIDs(ctx context.Context, id uint64) ([]uint64, error)
	// RolesByIDs 按 ID 读取角色（用于校验 role_ids 是否都存在）。
	//
	// 返回顺序不保证；缺任何一个都返回 ErrRoleNotFound——静默跳过不存在的
	// 角色会让「保存成功但权限没生效」成为运维黑洞。
	RolesByIDs(ctx context.Context, roleIDs []uint64) ([]AdminRole, error)
}

// AdminStaffService 是员工管理用例层。
type AdminStaffService struct {
	staff     AdminStaffRepository
	passwords *PasswordVerifier
	revoker   SessionRevoker
	clock     func() time.Time
}

// AdminStaffOption 是 AdminStaffService 的可选配置。
type AdminStaffOption func(*AdminStaffService)

// WithAdminStaffClock 替换时钟（只应在测试中使用）。
func WithAdminStaffClock(now func() time.Time) AdminStaffOption {
	return func(s *AdminStaffService) { s.clock = now }
}

// NewAdminStaffService 构造员工管理服务。
//
// fail-closed 的理由与 NewAdminService 相同：缺口令校验器会让「创建员工」
// 写入无法校验的凭据；缺吊销器会让「停用员工」静默不生效（旧系统的缺陷
// C-IDN-025 正是这个形态）。
func NewAdminStaffService(repo AdminStaffRepository, passwords *PasswordVerifier,
	revoker SessionRevoker, opts ...AdminStaffOption) (*AdminStaffService, error) {
	switch {
	case repo == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: AdminStaffRepository 不能为 nil（服务装配缺失）")
	case passwords == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: PasswordVerifier 不能为 nil（服务装配缺失）")
	case revoker == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: SessionRevoker 不能为 nil（停用/重置口令时必须吊销全部会话）")
	}
	s := &AdminStaffService{staff: repo, passwords: passwords, revoker: revoker, clock: time.Now}
	for _, opt := range opts {
		opt(s)
	}
	if s.clock == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: AdminStaffService 时钟不能为 nil")
	}
	return s, nil
}

// guard 报告服务是否已构造（零值调用一律报装配错误，不 panic）。
func (s *AdminStaffService) guard() error {
	if s == nil || s.staff == nil || s.passwords == nil || s.revoker == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: AdminStaffService 未初始化（必须用 NewAdminStaffService 构造）")
	}
	return nil
}

// List 分页列出员工。
func (s *AdminStaffService) List(ctx context.Context, q AdminStaffListQuery) ([]AdminStaff, int64, error) {
	if err := s.guard(); err != nil {
		return nil, 0, err
	}
	if q.Limit <= 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "分页大小必须为正")
	}
	if q.Offset < 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "分页偏移不能为负")
	}
	return s.staff.List(ctx, q)
}

// Get 读取单个员工。
func (s *AdminStaffService) Get(ctx context.Context, id uint64) (*AdminStaff, error) {
	if err := s.guard(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "管理员 ID 不能为 0")
	}
	target, err := s.staff.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询管理员失败: %w", err)
	}
	return target, nil
}

// Create 新建员工。
//
// 顺序：校验账号 / 口令 / 角色 → 校验操作者有权指派这些角色 → 事务内
// 插入主表 + 替换关联表。**口令先做策略校验再哈希**，避免为一条注定被拒的
// 请求消耗一次 bcrypt（≈200ms 的 CPU 放大面）。
func (s *AdminStaffService) Create(ctx context.Context, operator uint64,
	in AdminStaffCreate) (*AdminStaff, error) {
	if err := s.guard(); err != nil {
		return nil, err
	}
	if operator == 0 {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "")
	}
	username, err := validateAdminStaffUsername(in.Username)
	if err != nil {
		return nil, err
	}
	if err := validateAdminStaffPassword(in.Password); err != nil {
		return nil, err
	}
	displayName, err := validateAdminStaffDisplayName(in.DisplayName)
	if err != nil {
		return nil, err
	}
	email, err := validateAdminStaffEmail(in.Email)
	if err != nil {
		return nil, err
	}
	roleIDs, err := normalizeRoleIDs(in.RoleIDs)
	if err != nil {
		return nil, err
	}

	op, err := s.loadOperator(ctx, operator)
	if err != nil {
		return nil, err
	}
	roles, err := s.staff.RolesByIDs(ctx, roleIDs)
	if err != nil {
		return nil, err
	}
	if err := ensureAssignableRoles(op, roles); err != nil {
		return nil, err
	}

	hash, err := s.passwords.Hash([]byte(in.Password))
	if err != nil {
		// Hash 内部会再跑一次 ValidateNewPassword（min 8），这里已经加严到 12，
		// 所以走到错误分支只可能是 bcrypt 生成失败 —— 按内部错误处理。
		return nil, errs.New(errs.CodePLTInternal, "生成口令哈希失败").WithCause(err)
	}

	primaryRoleID := roleIDs[0]
	var newID uint64
	txErr := s.staff.InTx(ctx, func(txCtx context.Context) error {
		id, insErr := s.staff.Insert(txCtx, AdminStaffCreate{
			Username: username, DisplayName: &displayName, Email: email,
		}, primaryRoleID, hash)
		if insErr != nil {
			return insErr
		}
		if repErr := s.staff.ReplaceRoles(txCtx, id, roleIDs); repErr != nil {
			return repErr
		}
		newID = id
		return nil
	})
	if txErr != nil {
		// 唯一键冲突翻译成 409（不是 500，也不是 422）：
		// 参数本身合法，只是这个账号名已经被占用。
		if errors.Is(txErr, ErrAdminUsernameTaken) {
			return nil, errs.New(errs.CodeIDNConflict, "登录账号已存在").WithCause(txErr)
		}
		return nil, txErr
	}
	return s.Get(ctx, newID)
}

// Update 修改员工资料与角色。
//
// 旧库把「改账号 / 改邮箱」限制为超管，本批契约的 PATCH 不接受 username，
// 因此只剩「邮箱只能由超管改」这一条需要保留（旧库 update 的
// `array_key_exists('email', $data)` 分支）。其余字段任何持有 staff.manage
// 的管理员都可以改——但受「不能停用自己」「最后一个超管」两条不变量约束。
func (s *AdminStaffService) Update(ctx context.Context, operator, id uint64,
	patch AdminStaffPatch) (*AdminStaff, error) {
	if err := s.guard(); err != nil {
		return nil, err
	}
	if operator == 0 {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "")
	}
	target, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	op, err := s.loadOperator(ctx, operator)
	if err != nil {
		return nil, err
	}

	displayName := target.DisplayName
	if patch.DisplayNameSet {
		name := patch.DisplayName
		if displayName, err = validateAdminStaffDisplayName(&name); err != nil {
			return nil, err
		}
	}
	email := target.Email
	if patch.EmailSet {
		if !op.IsSuperAdmin() {
			return nil, errs.New(errs.CodeIDNForbidden, "只有超级管理员可以修改员工邮箱")
		}
		if email, err = validateAdminStaffEmail(patch.Email); err != nil {
			return nil, err
		}
	}

	roleIDs := make([]uint64, 0, len(target.Roles))
	for i := range target.Roles {
		roleIDs = append(roleIDs, target.Roles[i].ID)
	}
	rolesChanged := patch.RoleIDs != nil
	if rolesChanged {
		if roleIDs, err = normalizeRoleIDs(patch.RoleIDs); err != nil {
			return nil, err
		}
	}

	var nextRoles []AdminRole
	if rolesChanged {
		if nextRoles, err = s.staff.RolesByIDs(ctx, roleIDs); err != nil {
			return nil, err
		}
		if err = ensureAssignableRoles(op, nextRoles); err != nil {
			return nil, err
		}
	}

	// 「最后一个超管」的保护：操作后若 target 不再是超管，则它必须是
	// **已停用**的（已停用的超管不计入「启用超管数」，删掉它的超管角色
	// 不会让系统失去入口），否则要求至少还有另一个启用超管。
	//
	// **判定放进事务内**：与改角色/停用同事务并加行锁，否则两个并发操作会
	// 各自读到「还有对方」而都通过，最终系统失去全部超管（IDN-SUPERADMIN-TX-07）。
	guardLastSuper := target.IsSuperAdmin() && target.Status == AdminEnabled &&
		(rolesChanged && !rolesHaveSuperAdmin(nextRoles))

	primaryRoleID := roleIDs[0]
	txErr := s.staff.InTx(ctx, func(txCtx context.Context) error {
		if guardLastSuper {
			ids, lErr := s.staff.LockOtherActiveSuperAdminIDs(txCtx, id)
			if lErr != nil {
				return fmt.Errorf("identity: 锁定其他超管失败: %w", lErr)
			}
			if len(ids) == 0 {
				return errs.New(errs.CodeIDNConflict,
					"不能移除最后一个超级管理员的超级权限")
			}
		}
		if upErr := s.staff.Update(txCtx, id, displayName, email, primaryRoleID); upErr != nil {
			return upErr
		}
		if rolesChanged {
			if repErr := s.staff.ReplaceRoles(txCtx, id, roleIDs); repErr != nil {
				return repErr
			}
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return s.Get(ctx, id)
}

// Delete 删除**已停用**的员工。
//
// 三条前置按旧库顺序：不能删自己 → 只能删已停用 → 不能删最后一个超管。
// 会话吊销放在事务内提交前还是提交后：旧库是「先删令牌再删行、同一事务」。
// 这里保持同一顺序：事务内先删行，提交后吊销——理由与 DisableAdmin 相反，
// 因为删除是**终态**，吊销失败时账号已经不存在，重试吊销不需要账号存在
// （水位吊销只依赖 subject 字符串）。吊销失败会如实返回 500，不报成功。
func (s *AdminStaffService) Delete(ctx context.Context, operator, id uint64) error {
	if err := s.guard(); err != nil {
		return err
	}
	if operator == 0 {
		return errs.New(errs.CodeIDNUnauthenticated, "")
	}
	if operator == id {
		return errs.New(errs.CodeIDNConflict, "不能删除当前登录管理员")
	}
	target, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	op, err := s.loadOperator(ctx, operator)
	if err != nil {
		return err
	}
	if !op.IsSuperAdmin() {
		return errs.New(errs.CodeIDNForbidden, "只有超级管理员可以删除员工")
	}
	if target.Status != AdminDisabled {
		return errs.New(errs.CodeIDNConflict, "只能删除已停用的员工")
	}
	guardLastSuper := target.IsSuperAdmin()
	txErr := s.staff.InTx(ctx, func(txCtx context.Context) error {
		// 「最后一个超管」判定在事务内加锁：并发删除两个超管时串行化，
		// 避免两者都通过检查后系统失去全部入口（IDN-SUPERADMIN-TX-07）。
		if guardLastSuper {
			ids, lErr := s.staff.LockOtherActiveSuperAdminIDs(txCtx, id)
			if lErr != nil {
				return fmt.Errorf("identity: 锁定其他超管失败: %w", lErr)
			}
			if len(ids) == 0 {
				return errs.New(errs.CodeIDNConflict, "不能删除最后一个超级管理员")
			}
		}
		// 关联表有 ON DELETE CASCADE，但显式删除让「删了哪些行」在适配器层
		// 可断言，也不依赖 DDL 细节（迁移里的外键可能因分库被去掉）。
		if repErr := s.staff.ReplaceRoles(txCtx, id, nil); repErr != nil {
			return repErr
		}
		return s.staff.Delete(txCtx, id)
	})
	if txErr != nil {
		return txErr
	}
	if revErr := s.revoker.RevokeAllSessions(ctx, contract.PrincipalAdmin,
		formatSubject(id)); revErr != nil {
		return errs.New(errs.CodePLTInternal,
			"identity: 管理员已删除，但会话吊销失败，旧令牌可能仍然有效，请重试").
			WithCause(revErr)
	}
	return nil
}

// SetStatus 启停员工。
//
// 顺序沿用 DisableAdmin：**先落库、再吊销**。反过来会留下一个窗口——
// 吊销之后、禁用之前签发的令牌仍有效，而那时账号已经「本该被禁」。
// 启用不吊销（禁用期间的会话已被吊销且水位仍在有效期内）。
func (s *AdminStaffService) SetStatus(ctx context.Context, operator, id uint64,
	status AdminStatus) error {
	if err := s.guard(); err != nil {
		return err
	}
	if operator == 0 {
		return errs.New(errs.CodeIDNUnauthenticated, "")
	}
	if !status.Valid() {
		return invalidField("status", "只能是 active 或 disabled")
	}
	target, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if status == AdminDisabled && operator == id {
		return errs.New(errs.CodeIDNConflict, "不能停用当前登录管理员")
	}
	guardLastSuper := status == AdminDisabled && target.Status == AdminEnabled && target.IsSuperAdmin()
	if target.Status == status {
		// 幂等：值未变时不写库、不吊销（重复停用不该把刚登录的会话踢掉）。
		return nil
	}
	// 状态变更与「最后一个超管」判定放进同一事务并加行锁，防并发停用两个超管
	// 导致系统失去全部入口（IDN-SUPERADMIN-TX-07）。
	txErr := s.staff.InTx(ctx, func(txCtx context.Context) error {
		if guardLastSuper {
			ids, lErr := s.staff.LockOtherActiveSuperAdminIDs(txCtx, id)
			if lErr != nil {
				return fmt.Errorf("identity: 锁定其他超管失败: %w", lErr)
			}
			if len(ids) == 0 {
				return errs.New(errs.CodeIDNConflict, "不能停用最后一个超级管理员")
			}
		}
		if _, upErr := s.staff.UpdateStatus(txCtx, id, status); upErr != nil {
			return fmt.Errorf("identity: 更新管理员状态失败: %w", upErr)
		}
		return nil
	})
	if txErr != nil {
		return txErr
	}
	if status == AdminDisabled {
		if revErr := s.revoker.RevokeAllSessions(ctx, contract.PrincipalAdmin,
			formatSubject(id)); revErr != nil {
			return errs.New(errs.CodePLTInternal,
				"identity: 管理员已禁用，但会话吊销失败，旧令牌可能仍然有效，请重试").
				WithCause(revErr)
		}
	}
	return nil
}

// ResetPassword 重置**他人**口令（必须是超管），并吊销其全部会话。
//
// 口令策略走管理端的 12 位下限（见 minAdminStaffPasswordRunes）。哈希在写库
// 前生成；写库与吊销的顺序与 DisableAdmin 一致（先落库、再吊销）。
func (s *AdminStaffService) ResetPassword(ctx context.Context, operator, id uint64,
	newPassword string) error {
	if err := s.guard(); err != nil {
		return err
	}
	if operator == 0 {
		return errs.New(errs.CodeIDNUnauthenticated, "")
	}
	if err := validateAdminStaffPassword(newPassword); err != nil {
		return err
	}
	// 先确认目标存在（口令重置不看状态：禁用账号也要能被改密）。
	if _, err := s.Get(ctx, id); err != nil {
		return err
	}
	op, err := s.loadOperator(ctx, operator)
	if err != nil {
		return err
	}
	if !op.IsSuperAdmin() {
		return errs.New(errs.CodeIDNForbidden, "只有超级管理员可以重置员工密码")
	}

	hash, err := s.passwords.Hash([]byte(newPassword))
	if err != nil {
		return errs.New(errs.CodePLTInternal, "生成口令哈希失败").WithCause(err)
	}
	if upErr := s.staff.UpdatePassword(ctx, id, hash); upErr != nil {
		return fmt.Errorf("identity: 更新管理员口令失败: %w", upErr)
	}
	if revErr := s.revoker.RevokeAllSessions(ctx, contract.PrincipalAdmin,
		formatSubject(id)); revErr != nil {
		return errs.New(errs.CodePLTInternal,
			"identity: 口令已重置，但会话吊销失败，旧令牌可能仍然有效，请重试").
			WithCause(revErr)
	}
	return nil
}

// loadOperator 读取操作者并汇总其权限码。
//
// 操作者不存在 / 已禁用一律按 403（不是 404）：调用方已通过令牌鉴权，
// 此时「账号被删了」与「没有权限」对外应该是同一个结果，否则会泄露
// 「这个 ID 曾经是管理员」。
func (s *AdminStaffService) loadOperator(ctx context.Context, operator uint64) (*AdminStaff, error) {
	op, err := s.staff.Get(ctx, operator)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return nil, errs.New(errs.CodeIDNForbidden, "").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询操作者失败: %w", err)
	}
	if op.Status != AdminEnabled {
		return nil, errs.New(errs.CodeIDNAccountDisabled, "")
	}
	return op, nil
}

// ensureAssignableRoles 校验操作者有权指派这些角色。
//
// 旧库规则（AdminStaffService::ensureAssignableRole）：
//   - 超管可以指派任何角色；
//   - 非超管不得指派超管角色（否则持 staff.manage 即可一步拿到全部权限）；
//   - 非超管不得指派含自身未持有权限的角色（否则可以把高权限角色挂到同伙身上）。
func ensureAssignableRoles(op *AdminStaff, roles []AdminRole) error {
	if op.IsSuperAdmin() {
		return nil
	}
	for i := range roles {
		role := &roles[i]
		if role.HasPermission(superAdminPermissionCode) {
			return errs.New(errs.CodeIDNForbidden, "只有超级管理员可以指派超级管理员角色")
		}
		for _, code := range role.Permissions {
			if !op.HasPermission(code) {
				return errs.Newf(errs.CodeIDNForbidden,
					"不能指派包含自身未持有权限的角色（%s 缺少 %s）", role.DisplayName(), code)
			}
		}
	}
	return nil
}

// roleIDsHaveSuperAdmin 报告角色集合里是否有超管角色。
func rolesHaveSuperAdmin(roles []AdminRole) bool {
	for i := range roles {
		if roles[i].HasPermission(superAdminPermissionCode) {
			return true
		}
	}
	return false
}

// normalizeRoleIDs 校验并去重角色 ID 列表。
//
// 去重**不静默**：重复 ID 是调用方拼装错误，静默去重会让「保存后角色数量变了」
// 无法解释（与 AdminRole.Validate 对重复权限码的口径一致）。
func normalizeRoleIDs(ids []uint64) ([]uint64, error) {
	if len(ids) == 0 {
		return nil, invalidField("role_ids", "至少需要一个角色")
	}
	if len(ids) > maxRolePermissions {
		return nil, invalidField("role_ids",
			fmt.Sprintf("角色数量超出上限（最多 %d 个）", maxRolePermissions))
	}
	seen := make(map[uint64]struct{}, len(ids))
	out := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			return nil, invalidField("role_ids", "角色 ID 不能为 0")
		}
		if _, dup := seen[id]; dup {
			return nil, invalidField("role_ids", fmt.Sprintf("角色 ID 重复：%d", id))
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}
