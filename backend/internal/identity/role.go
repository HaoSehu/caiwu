// role.go —— 管理端角色的用例层（列表 / 新建 / 修改 / 删除 / 复制）。
//
// # 本文件与 admin.go 的分工
//
// admin.go 只管「登录时读角色、把权限码并集签进令牌」这条**读路径**；本文件是
// 角色的**写路径**（谁可以改角色、改成什么样）。两条路径共享 AdminRole 模型与
// AdminRole.Validate 的不变量，但仓储契约分开：写路径需要事务与行锁，
// 读路径不需要，混在一个接口里会让「登录路径」被迫依赖事务设施。
//
// # 契约 → 列的映射（**差异登记**，migration.md 要求）
//
//	契约 RoleInput          Go 字段        DB 列                   差异
//	──────────────────────────────────────────────────────────────────────────
//	name        ≤64         Name          identity_roles.name     DDL 是 VARCHAR(50)，
//	                                       VARCHAR(50)             契约 maxLength=64。
//	                                                               以 DDL 为准：入口按 50 校验
//	                                                               （超长返回 422），契约留待
//	                                                               契约批次收窄到 50。
//	description ≤255        Description   identity_roles.label    语义不同：label 是「显示名」，
//	                                       VARCHAR(100)            description 是「说明」。
//	                                                               本批不改迁移，description 暂
//	                                                               落到 label 列并受 100 上限约束；
//	                                                               该差异已登记在 coordinatorTodo
//	                                                               （要求补 description 列）。
//	permission_codes        Permissions   identity_roles.permissions  JSON 字符串数组，
//	                                                                原序保存、原序返回。
//
// 为什么不在本批把契约的 maxLength 从 64 改成 50：契约文件不归本批改（执行卡
// 明确禁止改 api/openapi.yaml）。因此 Go 侧按「DDL 是真源」在入口处 422，
// 契约收窄留待契约批次——**这是单向收窄**（50 < 64），不会放过任何真正越界的值。
//
// # is_system 与 staff_count 的口径
//
//   - is_system **不建列**：内置角色名是固定闭集（super_admin / admin / visitor），
//     建列会立刻产生「列说不是、名字说是」的第二真源。判定只看名字。
//   - staff_count 用「identity_admin_users.role_id ∪ identity_admin_user_roles.role_id
//     的 distinct admin_user_id 并集」，SQL 侧完成（见 db/queries/identity/roles.sql）。
//     旧库用 max(主角色数, 关联表数)，那是**低估**口径的已知缺陷，不照抄。
//
// # 权限授予的三条防线（对齐旧库 assertPermissionsGrantable）
//
//  1. 内置角色不可改 / 不可删（ErrRoleLocked）：它们由系统语义定义，
//     改掉 super_admin 的权限等于给所有人重新分配超管。
//  2. 通配符 `*` 只能由**持有 `*` 的操作者**授予；且已有 `*` 的角色不能失去它。
//     否则任何持 role.manage 的人都能自造超管再挂到自己身上。
//  3. 非超管操作者只能授予**自身已持有的权限子集**：堵住「今天加一个敏感码、
//     明天挂给自己」的渐进扩权路径。
//
// 三条防线都在**服务层**判定，不依赖 handler 是否记得调：HTTP 层只负责
// 把操作者的 claims 转成 OperatorScopes 传进来。
package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 角色写路径的常量。
const (
	// maxRoleDescriptionRunes 是 description 的上限。
	//
	// 契约写 255，但当前只能落到 identity_roles.label 列（VARCHAR(100)）。
	// 取两者较小值：写 255 会在严格模式下被 MySQL 拒绝、在非严格模式下被
	// 静默截断——两种失败都比入口 422 更难查。补列后把它改回 255。
	maxRoleDescriptionRunes = maxRoleLabelLen

	// permissionAll 是「全部权限」的通配符。
	//
	// 它**不是** ValidatePermissionCode 能接受的格式（无分隔符），所以任何
	// 把它当作普通权限码塞进 AdminRole.Validate 的路径都会拒绝它。本文件在
	// 校验前单独放行它，并在服务层用 assertPermissionsGrantable 把住授予条件。
	permissionAll = "*"
)

// 角色写路径的领域哨兵。
var (
	// ErrRoleLocked 内置角色不可改 / 不可删。
	ErrRoleLocked = errors.New("identity: 内置角色不可编辑或删除")
	// ErrRoleNameTaken 角色标识已被占用（uk_name）。
	ErrRoleNameTaken = errors.New("identity: 角色标识已被占用")
	// ErrRoleInUse 角色仍被管理员使用，不能删除。
	ErrRoleInUse = errors.New("identity: 角色仍被管理员使用")
	// ErrRolePermissionDenied 操作者无权授予 / 移除指定的权限码。
	//
	// 与 ErrRoleLocked 分开：前者是「这个角色不许动」（409），后者是
	// 「你没资格这么动」（403）。状态码不同，客户端据此给出的处置提示也不同。
	ErrRolePermissionDenied = errors.New("identity: 无权授予或移除该权限")
)

// Role 是管理端角色的写路径视图（比 AdminRole 多 description 与 staff_count）。
//
// 不复用 AdminRole 的原因：AdminRole 是**鉴权路径**的模型，多出来的
// Description / StaffCount 对签发令牌毫无用处；把它们塞进 AdminRole 会让
// `Validate` 的调用方（mergeScopes）莫名其妙地开始校验展示字段。
type Role struct {
	ID   uint64
	Name string
	// Description 是角色说明；空串表示未填写（对外输出 null）。
	Description string
	// Permissions 是权限码数组，**保持调用方给的顺序**（JSON 列原样存取）。
	Permissions []string
	// StaffCount 是绑定到该角色的管理员人数（并集口径，见文件头）。
	StaffCount int64
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// IsSystem 报告该角色是否为内置角色。
//
// 只看名字：内置角色名是闭集，且**不可能**被重命名（改名会被 ErrRoleLocked
// 挡在服务层），所以「名字是内置名」与「这一行是内置角色」等价。
func (r *Role) IsSystem() bool { return IsBuiltinRoleName(r.Name) }

// builtinRoleNames 是内置角色的名字闭集（对齐旧库 AdminPermissions::builtInRoleNames）。
//
// 这里只维护名字与展示名，**不维护权限集**：内置角色的权限由旧库的
// builtInRolePermissions 定义，Go 侧尚未迁移（见 coordinatorTodo）。
// 写路径只需要知道「哪些名字不许创建 / 不许编辑 / 不许删除」。
var builtinRoleNames = map[string]string{
	"super_admin": "超级管理员",
	"admin":       "普通管理员",
	"visitor":     "访客",
}

// IsBuiltinRoleName 报告 name 是否为内置角色名（trim 后比较）。
func IsBuiltinRoleName(name string) bool {
	_, ok := builtinRoleNames[strings.TrimSpace(name)]
	return ok
}

// BuiltinRoleLabel 返回内置角色的展示名；非内置名返回空串。
func BuiltinRoleLabel(name string) string {
	return builtinRoleNames[strings.TrimSpace(name)]
}

// RoleListQuery 是角色列表的查询条件。
type RoleListQuery struct {
	Limit  int32
	Offset int32
}

// RoleRepository 是角色写路径的持久化契约。
//
// 事务由 Create / Update / Delete / Copy 各自开启（实现侧负责 txScope）：
// 每个方法都必须是原子的，把「读-判-写」暴露给调用方拼装会让行锁失效。
type RoleRepository interface {
	// List 分页列出角色（含 staff_count），返回同条件总数。
	List(ctx context.Context, q RoleListQuery) ([]Role, int64, error)
	// Get 按 ID 读取（含 staff_count）；不存在返回 ErrRoleNotFound。
	Get(ctx context.Context, id uint64) (*Role, error)
	// Create 新建角色并回填 ID；name 冲突返回 ErrRoleNameTaken。
	Create(ctx context.Context, role *Role) error
	// Update 整行更新（name / description / permissions）；不存在返回 ErrRoleNotFound。
	Update(ctx context.Context, role *Role) error
	// Delete 删除角色；不存在返回 ErrRoleNotFound，仍被使用返回 ErrRoleInUse。
	Delete(ctx context.Context, id uint64) error
	// CountUsers 返回绑定到该角色的管理员人数（并集口径）。
	CountUsers(ctx context.Context, id uint64) (int64, error)
	// NameExists 报告角色标识是否已被占用（**不含** id 相同的行）。
	//
	// 语义是「Create 会不会撞 uk_name」以及「Update 改名后会不会撞」：
	// 因此比较时排除自身 ID，由实现决定怎么排除（SQL 侧 `AND id <> ?` 或内存判断）。
	NameExists(ctx context.Context, name string, exceptID uint64) (bool, error)
}

// OperatorScopes 是**执行写操作的管理员**的权限快照。
//
// 只带需要的两样东西：管理员 ID（用于日志与「不能删除自己所属角色」之外的
// 未来判定）与权限码并集。不传 *authz.Claims：域层不 import platform/authz，
// 否则域与鉴权实现绑定，测试也得伪造整套 claims 结构。
type OperatorScopes struct {
	AdminID uint64
	Scopes  []string
}

// Has 报告操作者是否持有指定权限码。
func (o OperatorScopes) Has(code string) bool {
	for _, s := range o.Scopes {
		if s == code {
			return true
		}
	}
	return false
}

// IsSuper 报告操作者是否持有通配符权限。
func (o OperatorScopes) IsSuper() bool { return o.Has(permissionAll) }

// RoleService 是角色写路径的用例实现。
type RoleService struct {
	repo  RoleRepository
	clock func() time.Time
}

// RoleOption 是 RoleService 的可选配置。
type RoleOption func(*RoleService)

// WithRoleClock 替换时钟（只应在测试中使用）。
func WithRoleClock(now func() time.Time) RoleOption {
	return func(s *RoleService) { s.clock = now }
}

// NewRoleService 构造角色服务；仓储为 nil 直接拒绝（fail-closed）。
func NewRoleService(repo RoleRepository, opts ...RoleOption) (*RoleService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: RoleRepository 不能为 nil（角色写路径无处落库）")
	}
	s := &RoleService{repo: repo, clock: time.Now}
	for _, opt := range opts {
		opt(s)
	}
	if s.clock == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: RoleService 时钟不能为 nil")
	}
	return s, nil
}

// List 返回角色分页。
//
// 不做任何过滤：契约里 adminListRoles 只有 page / page_size 两个参数。
// 旧库支持 keyword，但契约没有——加一个契约外的参数会让前端以为它生效了。
func (s *RoleService) List(ctx context.Context, q RoleListQuery) ([]Role, int64, error) {
	if s == nil || s.repo == nil {
		return nil, 0, errs.New(errs.CodePLTInternal,
			"identity: RoleService 未初始化（必须用 NewRoleService 构造）")
	}
	rows, total, err := s.repo.List(ctx, q)
	if err != nil {
		return nil, 0, fmt.Errorf("identity: 读取角色列表失败: %w", err)
	}
	return rows, total, nil
}

// Get 读取单个角色（契约外的补充端点，见 role_http.go 的决策说明）。
func (s *RoleService) Get(ctx context.Context, id uint64) (*Role, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: RoleService 未初始化（必须用 NewRoleService 构造）")
	}
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "角色 ID 不能为 0")
	}
	return s.repo.Get(ctx, id)
}

// RoleInput 是新建 / 修改角色的输入（已做语法校验，未做授权判定）。
//
// 与 HTTP 层的 DTO 分开：HTTP 层负责 JSON 形状与长度，服务层负责授权与
// 与库内现状的比对。两者混在一起会让「能不能改」的判定散落在 decode 里。
type RoleInput struct {
	Name        string
	Description string
	Permissions []string
}

// Create 新建角色。
//
// 校验顺序（先便宜的、后需要查库的）：
//  1. 角色名不能是内置名（否则会出现一条「名字是 super_admin 的自定义角色」，
//     is_system 判定、内置保护、令牌签发三处会同时失真）；
//  2. 语法校验（名字长度、权限码格式与数量、description 长度）；
//  3. 授权校验（权限授予的三条防线）；
//  4. 唯一性预检 → 插入（1062 与预检走同一个错误出口）。
func (s *RoleService) Create(ctx context.Context, in RoleInput, op OperatorScopes) (*Role, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: RoleService 未初始化（必须用 NewRoleService 构造）")
	}
	role, err := s.normalizeInput(in, 0)
	if err != nil {
		return nil, err
	}
	if IsBuiltinRoleName(role.Name) {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"系统默认角色编码不可用于自定义角色：%q", role.Name)
	}
	if err := assertPermissionsGrantable(role.Permissions, op); err != nil {
		return nil, err
	}
	exists, err := s.repo.NameExists(ctx, role.Name, 0)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, ErrRoleNameTaken
	}
	if err := s.repo.Create(ctx, role); err != nil {
		return nil, err
	}
	return role, nil
}

// Update 修改角色。
//
// 「先读现状」是必须的：三条判定都依赖库内值——
//   - 内置角色名不可改（现状是内置名 → 直接锁死）；
//   - 已有 `*` 的角色不能失去它（否则一次 PATCH 就能把超管降级成普通角色，
//     而此时已经没有别的超管能改回来）；
//   - 改名撞 uk_name 要给 409 而不是 500。
//
// 目标名本身也不能是内置名：把自定义角色改名为 `admin` 会让「按名字判定
// 内置角色」的所有路径把它当成内置角色。
func (s *RoleService) Update(ctx context.Context, id uint64, in RoleInput, op OperatorScopes) (*Role, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: RoleService 未初始化（必须用 NewRoleService 构造）")
	}
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "角色 ID 不能为 0")
	}
	current, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.IsSystem() {
		return nil, fmt.Errorf("%w：%q", ErrRoleLocked, current.Name)
	}
	next, err := s.normalizeInput(in, id)
	if err != nil {
		return nil, err
	}
	if IsBuiltinRoleName(next.Name) {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"系统默认角色编码不可用于自定义角色：%q", next.Name)
	}
	// 不能移除已有通配符：判定基于**库内现状**，不是请求体。
	if containsCode(current.Permissions, permissionAll) && !containsCode(next.Permissions, permissionAll) {
		return nil, errs.New(errs.CodePLTValidationFailed, "不能移除超级角色的全部权限")
	}
	if err := assertPermissionsGrantable(next.Permissions, op); err != nil {
		return nil, err
	}
	if next.Name != current.Name {
		exists, nerr := s.repo.NameExists(ctx, next.Name, id)
		if nerr != nil {
			return nil, nerr
		}
		if exists {
			return nil, ErrRoleNameTaken
		}
	}
	if err := s.repo.Update(ctx, next); err != nil {
		return nil, err
	}
	return next, nil
}

// Delete 删除角色。
//
// 两道判定都在仓储的同一事务内完成（实现侧用行锁串行化）：
//   - 内置角色不可删；
//   - 仍有人使用 → ErrRoleInUse（409）。**不**依赖外键 RESTRICT 兜底：
//     那样会以 MySQL 1451 的形式变成 500，运维看到的会是「服务端故障」。
func (s *RoleService) Delete(ctx context.Context, id uint64) error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: RoleService 未初始化（必须用 NewRoleService 构造）")
	}
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "角色 ID 不能为 0")
	}
	current, err := s.repo.Get(ctx, id)
	if err != nil {
		return err
	}
	if current.IsSystem() {
		return fmt.Errorf("%w：%q", ErrRoleLocked, current.Name)
	}
	if current.StaffCount > 0 {
		return ErrRoleInUse
	}
	return s.repo.Delete(ctx, id)
}

// Copy 复制角色。
//
// 契约要求请求体带 name（旧库不收 body、自动用 `<name>_copy` 命名）：以契约为准，
// 收调用方给的 name，冲突返回 409 而**不**自动加后缀——自动改名会让「我点复制
// 得到的是哪个角色」变得不可预期，前端也无法在冲突时提示用户。
//
// 复制出的角色必须是自定义角色：源是内置角色时，新名字不能是内置名（否则
// normalizeInput 之后的 IsBuiltinRoleName 会拒绝）。
func (s *RoleService) Copy(ctx context.Context, sourceID uint64, name string, op OperatorScopes) (*Role, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: RoleService 未初始化（必须用 NewRoleService 构造）")
	}
	if sourceID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "角色 ID 不能为 0")
	}
	src, err := s.repo.Get(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	// 复制内置角色是**允许**的（这是自定义「像 admin 但少几个权限」的正规路径）；
	// 但复制**出**的名字不能是内置名，由下面的 normalizeInput + 内置名判定负责。
	desc := src.Description
	if desc == "" {
		desc = strings.TrimSpace(src.Name + " 副本")
	}
	role, err := s.normalizeInput(RoleInput{
		Name:        name,
		Description: desc,
		Permissions: append([]string(nil), src.Permissions...),
	}, 0)
	if err != nil {
		return nil, err
	}
	if IsBuiltinRoleName(role.Name) {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"系统默认角色编码不可用于自定义角色：%q", role.Name)
	}
	// 复制会把源角色的权限**原样**授予新角色，因此同样受「只能授予自身已持有的
	// 权限子集」约束：否则非超管可以复制超管角色，得到一份等价的权限。
	if err := assertPermissionsGrantable(role.Permissions, op); err != nil {
		return nil, err
	}
	exists, err := s.repo.NameExists(ctx, role.Name, 0)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, ErrRoleNameTaken
	}
	if err := s.repo.Create(ctx, role); err != nil {
		return nil, err
	}
	return role, nil
}

// normalizeInput 做语法归一与校验，返回待落库的 Role（ID 由调用方决定）。
//
// **不做**去重：重复权限码是调用方拼装错误，静默去重会掩盖缺陷（同
// AdminRole.Validate 的立场）。**不做**排序：契约要求「原序返回」。
func (s *RoleService) normalizeInput(in RoleInput, id uint64) (*Role, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, invalidFieldErr("name", "角色标识不能为空")
	}
	// 长度按 DDL 的 VARCHAR(50) 判定（见文件头的差异登记）。
	if utf8.RuneCountInString(name) > maxRoleNameLen {
		return nil, invalidFieldErr("name", fmt.Sprintf("角色标识超长（上限 %d）", maxRoleNameLen))
	}
	desc := strings.TrimSpace(in.Description)
	if utf8.RuneCountInString(desc) > maxRoleDescriptionRunes {
		return nil, invalidFieldErr("description",
			fmt.Sprintf("角色说明超长（上限 %d）", maxRoleDescriptionRunes))
	}

	perms := make([]string, 0, len(in.Permissions))
	seen := make(map[string]struct{}, len(in.Permissions))
	for _, raw := range in.Permissions {
		code := strings.TrimSpace(raw)
		// `*` 单独放行：它不是 group.action 格式，但它是合法且必须能保存的值。
		if code != permissionAll {
			if err := ValidatePermissionCode(code); err != nil {
				// 附上字段定位：纯业务错误没有 Field，HTTP 422 就只说「参数校验失败」，
				// 调用方不知道是哪一个权限码错了。错误码保持原样（PLT_VALIDATION_FAILED）。
				return nil, invalidFieldErr("permission_codes", permissionCodeDetail(err))
			}
		}
		if _, dup := seen[code]; dup {
			return nil, invalidFieldErr("permission_codes", fmt.Sprintf("权限码重复：%q", code))
		}
		seen[code] = struct{}{}
		perms = append(perms, code)
	}
	// 数量上限与 authz.maxScopes 对齐：超过后角色能保存但登录会失败，
	// 那是把故障推迟到最不该出现的时刻。
	if len(perms) > maxRolePermissions {
		return nil, invalidFieldErr("permission_codes",
			fmt.Sprintf("权限码数量 %d 超过上限 %d", len(perms), maxRolePermissions))
	}
	// 通配符只能单独出现：`["*", "user.manage"]` 语义等价于 `["*"]`，
	// 但会以两条记录进 JSON 列并随令牌签发；收敛成单元素避免第二真源。
	if containsCode(perms, permissionAll) && len(perms) > 1 {
		perms = []string{permissionAll}
	}
	return &Role{
		ID:          id,
		Name:        name,
		Description: desc,
		Permissions: perms,
	}, nil
}

// assertPermissionsGrantable 判定操作者是否有资格把 perms 授予某个角色。
//
// 三条规则（对齐旧库 AdminRoleService::assertPermissionsGrantable）：
//
//  1. `*` 只能由已持有 `*` 的操作者授予；
//  2. 持有 `*` 的操作者可以授予任意权限（他就是超管）；
//  3. 其余操作者只能授予自身已持有的权限子集。
//
// 空操作者（AdminID=0 且无 scopes）按「无任何权限」处理：装配层漏传 claims
// 时必须失败关闭，而不是当成「系统调用、放行一切」。
func assertPermissionsGrantable(perms []string, op OperatorScopes) error {
	if containsCode(perms, permissionAll) && !op.IsSuper() {
		return fmt.Errorf("%w：只有超级管理员可以授予全部权限（*）", ErrRolePermissionDenied)
	}
	if op.IsSuper() {
		return nil
	}
	var excessive []string
	for _, code := range perms {
		if code == "" {
			continue
		}
		if !op.Has(code) {
			excessive = append(excessive, code)
		}
	}
	if len(excessive) > 0 {
		return fmt.Errorf("%w：不能授予自身未持有的权限：%s",
			ErrRolePermissionDenied, strings.Join(excessive, ", "))
	}
	return nil
}

// containsCode 报告 codes 中是否含 target。
func containsCode(codes []string, target string) bool {
	for _, c := range codes {
		if c == target {
			return true
		}
	}
	return false
}

// invalidFieldErr 构造带字段定位的 422（与 transport 层的 invalidField 同形，
// 但域层不能依赖 httpx，所以这里直接构造 errs.FieldError）。
func invalidFieldErr(field, msg string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s：%s", field, msg).
		WithFields(errs.FieldError{Field: field, Message: msg})
}

// permissionCodeDetail 取出权限码校验错误的可读说明（去掉 "code: " 前缀）。
//
// ValidatePermissionCode 返回的是 *errs.Error，Detail 已经含「为什么非法」
// （超长 / 格式非法）。直接把它拼进字段错误，调用方才能在 422 里看到
// 具体是哪一个码、为什么。非业务错误退回空串（不会走到，但保持 fail-safe）。
func permissionCodeDetail(err error) string {
	if e := errs.As(err); e != nil && e.Detail != "" {
		return e.Detail
	}
	return "权限码格式非法"
}
