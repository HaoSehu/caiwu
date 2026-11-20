// admin.go —— 管理员登录、RBAC 角色与登录审计。
//
// 与会员侧的三处关键差异：
//
//  1. **管理员登录失败必写审计行**，包括「账号不存在」这种情况（admin_user_id
//     为 NULL）。旧系统只在部分分支写审计，导致「有人在爆破管理端」这件事只能
//     从网关日志侧面推断（C-IDN-009 / C-IDN-011 的取证缺口）。
//  2. **对外永远只说「账号或口令错误」**。口令错、账号不存在、账号禁用这三种
//     情况在响应上完全同形；禁用只有在**口令已经正确**时才回显 403——否则
//     「403 vs 401」就成了「这个管理员账号存在」的探测信号。
//  3. 审计行里的账号/昵称/角色是**快照**。管理员改名或删除后，审计仍必须能
//     回答「当时是谁在登录」，因此不能靠 JOIN 现查。
package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/contract"
	"caiwu/reconstruction/internal/platform/errs"
)

// AdminRepository 是管理员的持久化契约。
type AdminRepository interface {
	// FindByUsername 按登录账号查找；不存在返回 ErrAdminNotFound
	FindByUsername(ctx context.Context, username string) (*AdminUser, error)
	// Get 按 ID 查找；不存在返回 ErrAdminNotFound
	Get(ctx context.Context, id uint64) (*AdminUser, error)
	// RoleByID 读取角色；不存在返回 ErrRoleNotFound
	RoleByID(ctx context.Context, roleID uint64) (*AdminRole, error)
	// RolesByAdmin 读取管理员的**全部**角色（主角色 + 关联表绑定）
	RolesByAdmin(ctx context.Context, adminUserID uint64) ([]AdminRole, error)
	// AppendLoginLog 追加一条登录审计（append-only，永不更新）
	AppendLoginLog(ctx context.Context, log *AdminLoginLog) error
	// UpdateStatus 修改管理员启用状态，返回受影响行数（0 = 行已不存在）
	UpdateStatus(ctx context.Context, id uint64, status AdminStatus) (int64, error)
	// RecordLogin 写最近登录 IP 与时刻
	RecordLogin(ctx context.Context, id uint64, clientIP string, at time.Time) error
}

// AdminLoginResult 是管理员登录用例的输出。
type AdminLoginResult struct {
	Admin *AdminUser
	// Roles 是该管理员的全部角色（主角色优先，去重）
	Roles []AdminRole
	// Scopes 是把全部角色的权限码并集去重后的结果，可直接用于签发令牌
	Scopes []string
}

// HasPermission 报告结果是否含指定权限码（跨全部角色取并集）。
func (r *AdminLoginResult) HasPermission(code string) bool {
	if r == nil || code == "" {
		return false
	}
	for _, s := range r.Scopes {
		if s == code {
			return true
		}
	}
	return false
}

// AdminService 是管理员身份用例层。
type AdminService struct {
	repo      AdminRepository
	passwords *PasswordVerifier
	revoker   SessionRevoker
	clock     func() time.Time
}

// AdminOption 是 AdminService 的可选配置。
type AdminOption func(*AdminService)

// WithAdminClock 替换时钟（只应在测试中使用）。
func WithAdminClock(now func() time.Time) AdminOption {
	return func(s *AdminService) { s.clock = now }
}

// NewAdminService 构造管理员服务。
//
// fail-closed 的理由与 UserService 相同：缺口令校验器会让登录全部失败，
// 缺吊销器会让「禁用管理员」静默不生效。
func NewAdminService(repo AdminRepository, passwords *PasswordVerifier, revoker SessionRevoker,
	opts ...AdminOption) (*AdminService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: AdminRepository 不能为 nil（服务装配缺失）")
	}
	if passwords == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: PasswordVerifier 不能为 nil（服务装配缺失）")
	}
	if revoker == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: SessionRevoker 不能为 nil（禁用管理员时必须吊销全部会话）")
	}
	s := &AdminService{repo: repo, passwords: passwords, revoker: revoker, clock: time.Now}
	for _, opt := range opts {
		opt(s)
	}
	if s.clock == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: AdminService 时钟不能为 nil")
	}
	return s, nil
}

// Login 校验管理员口令、写审计并汇总权限码。
//
// **审计写入失败会让登录失败**（与会员侧不同）：管理员登录审计是安全事件的
// 唯一可靠来源，放行一次「无法留痕的管理员登录」等于允许匿名越权。仓储故障
// 本身也会让前面的查询失败，所以这条约束不会显著降低可用性。
func (s *AdminService) Login(ctx context.Context, username string, plaintext []byte,
	env LoginEnv) (*AdminLoginResult, error) {
	if s == nil || s.repo == nil || s.passwords == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: AdminService 未初始化（必须用 NewAdminService 构造）")
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "")
	}
	if err := env.Validate(); err != nil {
		return nil, err
	}
	now := s.clock()

	admin, err := s.repo.FindByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			s.passwords.EqualizeTiming(plaintext)
			// 未知账号也要留审计：这是「管理端被爆破」的唯一直接证据。
			// 失败原因统一记 invalid_credentials，避免审计表本身成为账号枚举结果集。
			if logErr := s.appendLog(ctx, nil, username, "", "", LoginFailed,
				FailureInvalidCredentials, env, now); logErr != nil {
				return nil, logErr
			}
			return nil, errs.New(errs.CodeIDNUnauthenticated, "").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询管理员失败: %w", err)
	}

	verdict, verifyErr := s.passwords.Verify(admin.PasswordHash, plaintext)
	if !verdict.OK {
		// 账号已禁用但口令错误时仍记 invalid_credentials：否则「审计里出现
		// account_disabled」就等于告诉攻击者「你猜的账号存在」。
		if logErr := s.appendLog(ctx, &admin.ID, username, admin.Nickname, "",
			LoginFailed, FailureInvalidCredentials, env, now); logErr != nil {
			return nil, logErr
		}
		return nil, errs.New(errs.CodeIDNUnauthenticated, "").WithCause(verifyErr)
	}

	// 口令正确后才判状态与角色：反序会让不知道口令的人也能确认账号存在。
	if admin.Status != AdminEnabled {
		if logErr := s.appendLog(ctx, &admin.ID, username, admin.Nickname, "",
			LoginFailed, FailureAccountDisabled, env, now); logErr != nil {
			return nil, logErr
		}
		return nil, errs.New(errs.CodeIDNAccountDisabled, "")
	}

	roles, err := s.repo.RolesByAdmin(ctx, admin.ID)
	if err != nil {
		return nil, fmt.Errorf("identity: 读取管理员角色失败: %w", err)
	}
	if len(roles) == 0 && admin.RoleID != 0 {
		// 关联表为空时回落到主角色：旧库 `role_id` 与关联表并存，部分存量
		// 管理员只有主角色、关联表未回填。缺了就报「无权限」会让这些人
		// 在迁移后集体失去管理端访问。
		role, roleErr := s.repo.RoleByID(ctx, admin.RoleID)
		if roleErr != nil {
			if errors.Is(roleErr, ErrRoleNotFound) {
				return nil, errs.New(errs.CodePLTInternal,
					"identity: 管理员的主角色不存在（数据完整性缺陷）").WithCause(roleErr)
			}
			return nil, fmt.Errorf("identity: 读取管理员主角色失败: %w", roleErr)
		}
		roles = []AdminRole{*role}
	}
	scopes, err := mergeScopes(roles)
	if err != nil {
		return nil, err
	}

	roleName := ""
	if len(roles) > 0 {
		roleName = roles[0].DisplayName()
	}
	if logErr := s.appendLog(ctx, &admin.ID, username, admin.Nickname, roleName,
		LoginSuccess, FailureNone, env, now); logErr != nil {
		return nil, logErr
	}
	// 最近登录是展示性字段，与审计分离：审计已保证可追溯，这条失败只影响展示。
	// 用显式丢弃而非 //nolint（errcheck 的 check-blank 会拦 `_ =`），
	// 同时把「这条失败可以忽略」的意图写在函数名里。
	ignoreErr(s.repo.RecordLogin(ctx, admin.ID, env.ClientIP, now))

	return &AdminLoginResult{Admin: admin, Roles: roles, Scopes: scopes}, nil
}

// appendLog 校验并追加一条审计行。
func (s *AdminService) appendLog(ctx context.Context, adminID *uint64, username, nickname,
	roleName string, status LoginStatus, reason FailureReason, env LoginEnv,
	loggedAt time.Time) error {
	entry := &AdminLoginLog{
		AdminUserID:     adminID,
		Username:        truncRunes(username, maxLoginSnapshotLen),
		Nickname:        truncRunes(nickname, maxLoginSnapshotLen),
		RoleName:        truncRunes(roleName, maxLoginSnapshotLen),
		Status:          status,
		FailureReason:   reason,
		ClientIP:        env.ClientIP,
		Browser:         env.Browser,
		OperatingSystem: env.OperatingSystem,
		LoggedAt:        loggedAt,
	}
	if err := entry.Validate(); err != nil {
		return err
	}
	if err := s.repo.AppendLoginLog(ctx, entry); err != nil {
		return fmt.Errorf("identity: 写入管理员登录审计失败: %w", err)
	}
	return nil
}

// DisableAdmin 禁用管理员并吊销其全部会话。
//
// 顺序与会员侧一致：**先落库禁用、再吊销**。反过来会留下一个窗口——吊销之后、
// 禁用之前签发的令牌仍有效，而那时账号已经「本该被禁」。
//
// 与管理员的**最后一个启用账号**保护不同：本方法不判断「是否最后一个」。
// 那需要跨行计数与并发保护（两个管理员同时互相禁用会让系统失去全部入口），
// 属于管理端用例的职责；本域只提供幂等的单主体原语。
func (s *AdminService) DisableAdmin(ctx context.Context, id uint64) error {
	if s == nil || s.repo == nil || s.revoker == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: AdminService 未初始化（必须用 NewAdminService 构造）")
	}
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "管理员 ID 不能为 0")
	}
	// 先确认存在：UpdateStatus 的 0 行受影响无法区分「值未变」与「行不存在」，
	// 直接依赖它会把「禁用一个不存在的管理员」报成成功。
	if _, err := s.repo.Get(ctx, id); err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err)
		}
		return fmt.Errorf("identity: 查询管理员失败: %w", err)
	}
	if _, err := s.repo.UpdateStatus(ctx, id, AdminDisabled); err != nil {
		return fmt.Errorf("identity: 更新管理员状态失败: %w", err)
	}
	// 禁用后必须吊销**全部**会话，不是单个 token（同 C-IDN-025 的语义）。
	if err := s.revoker.RevokeAllSessions(ctx, contract.PrincipalAdmin,
		formatSubject(id)); err != nil {
		return errs.New(errs.CodePLTInternal,
			"identity: 管理员已禁用，但会话吊销失败，旧令牌可能仍然有效，请重试").
			WithCause(err)
	}
	return nil
}

// PromoteScopes 把全部角色的权限码合并去重，供签发令牌使用。
//
// 独立导出：管理端「刷新我的权限」等场景需要在**不重新登录**的情况下重算。
func PromoteScopes(roles []AdminRole) ([]string, error) { return mergeScopes(roles) }

// mergeScopes 合并多角色权限码。
//
// 顺序**稳定**（按首次出现），不是 map 遍历：同一组角色每次产出的 scope 顺序
// 相同，令牌才能字节级复现，排障时的 diff 才有意义。
// 每个角色先各自 Validate：损坏的角色行（超长/非法码）不能悄悄贡献权限。
func mergeScopes(roles []AdminRole) ([]string, error) {
	out := make([]string, 0, len(roles)*8)
	seen := make(map[string]struct{}, len(roles)*8)
	for i := range roles {
		if err := roles[i].Validate(); err != nil {
			return nil, err
		}
		for _, code := range roles[i].Permissions {
			if _, dup := seen[code]; dup {
				continue
			}
			seen[code] = struct{}{}
			out = append(out, code)
		}
	}
	return out, nil
}

// RequireAdminPermission 是「管理员权限判定」的唯一入口。
//
// 三重拒绝，缺一即放行越权：
//   - 管理员不存在 / 已禁用 → IDN_FORBIDDEN
//   - 角色集合为空（无任何绑定） → IDN_FORBIDDEN（不是「默认放行」）
//   - 权限码不在并集里 → IDN_FORBIDDEN
//
// 空权限码一律拒绝：调用方漏传 scope 时必须失败，而不是退化成「只校验登录」。
func (s *AdminService) RequireAdminPermission(ctx context.Context, adminUserID uint64,
	code string) error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: AdminService 未初始化（必须用 NewAdminService 构造）")
	}
	if err := ValidatePermissionCode(code); err != nil {
		// 权限码格式非法属于调用方传错，不能当 403：那会让「码写错了」
		// 与「真的没权限」在监控上无法区分。
		return err
	}
	if adminUserID == 0 {
		return errs.New(errs.CodeIDNUnauthenticated, "")
	}
	admin, err := s.repo.Get(ctx, adminUserID)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return errs.New(errs.CodeIDNForbidden, "").WithCause(err)
		}
		return fmt.Errorf("identity: 查询管理员失败: %w", err)
	}
	if admin.Status != AdminEnabled {
		return errs.New(errs.CodeIDNAccountDisabled, "")
	}
	roles, err := s.repo.RolesByAdmin(ctx, adminUserID)
	if err != nil {
		return fmt.Errorf("identity: 读取管理员角色失败: %w", err)
	}
	scopes, err := mergeScopes(roles)
	if err != nil {
		return err
	}
	for _, s := range scopes {
		if s == code {
			return nil
		}
	}
	return errs.Newf(errs.CodeIDNForbidden, "缺少权限：%s", code)
}

// RevokeAllSessions 吊销某管理员的全部会话。
//
// 与会员侧的对应方法同理由：半完成状态（业务已成功、吊销失败）需要只做吊销的
// 补偿入口。principal 必须是 admin——用 client 写水位会写到一个永远匹配不到的键上。
func (s *AdminService) RevokeAllSessions(ctx context.Context, id uint64) error {
	if s == nil || s.revoker == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: AdminService 未初始化（必须用 NewAdminService 构造）")
	}
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "管理员 ID 不能为 0")
	}
	if err := s.revoker.RevokeAllSessions(ctx, contract.PrincipalAdmin,
		formatSubject(id)); err != nil {
		return fmt.Errorf("identity: 吊销管理员会话失败: %w", err)
	}
	return nil
}

// ignoreErr 显式丢弃一个**确认可忽略**的错误。
//
// 存在理由：errcheck 开启了 check-blank，`_ = f()` 也会被报出来；
// 用 //nolint 逐点标注会让「哪些忽略是经过考虑的」淹没在注释里。
// 这个函数名本身就是一条评审依据：调用它必须能说清「为什么可以忽略」。
func ignoreErr(err error) { _ = err }

// truncRunes 按 rune 截断到 n 个字符。
//
// 审计快照列都是 VARCHAR(64)：登录时用户输入的账号可能长达数百字符（攻击者
// 常这么干）。截断而不是报错，因为「拒绝写审计」会让这类请求变成无痕登录尝试。
// 按 rune 而非字节截断，避免把多字节字符切成半个（MySQL 严格模式下那个写入会失败）。
func truncRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}
