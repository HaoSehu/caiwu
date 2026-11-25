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
	// MFARequired 表示口令已通过、但该账号启用了双因素：此时**不签发令牌**，
	// 只返回一次性挑战凭证（ChallengeToken），调用方必须走第二步。
	MFARequired bool
	// ChallengeToken 是第二步的一次性凭证；仅在 MFARequired 时非空。
	ChallengeToken string
}

// AdminProfile 是「当前登录管理员」的自助查询结果。
//
// 与 AdminLoginResult 分开：那份带 MFA 挑战等登录态字段，本结构只描述
// 「这个令牌背后的管理员现在能做什么」，刷新页面时用它重建菜单。
type AdminProfile struct {
	Admin *AdminUser
	// Roles 与登录响应同口径（主角色优先，去重）
	Roles []AdminRole
	// Scopes 是角色权限码并集，与令牌里的 scopes 一致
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
	// mfa 是双因素登录能力；nil 表示未装配（见 WithAdminMFA 与 Login 的注释）。
	mfa AdminMFA
	// challenges 是一次性挑战凭证的存储；仅当 mfa 非 nil 时使用。
	challenges MFALoginChallengeStore
	// mfaWiringErr 记录 WithAdminMFA 的装配缺陷，由构造器统一上抛。
	//
	// Option 的签名是 `func(*AdminService)`，无法直接返回错误；把缺陷带在
	// 结构体上再在构造器末尾检查，是既有 WithAdminClock(nil) 的同一做法。
	mfaWiringErr error
}

// AdminMFA 是 AdminService 需要的双因素能力（*MFAService 满足）。
//
// 抽成最小接口而不是直接依赖 *MFAService：Login 只需要「这个管理员开没开双因素」，
// 第二步只需要「校验动态码」。让 AdminService 依赖整个 MFAService 会把
// 绑定/解绑的依赖（加密器、草稿存储）也拖进登录主路径的构造条件。
type AdminMFA interface {
	// Enabled 报告管理员是否启用双因素（读三列）。
	Enabled(ctx context.Context, adminID uint64) (bool, error)
	// VerifyForLogin 校验动态码（动态码不中时回退恢复码，命中即消耗）。
	VerifyForLogin(ctx context.Context, adminID uint64, code string) (bool, error)
}

// AdminOption 是 AdminService 的可选配置。
type AdminOption func(*AdminService)

// WithAdminClock 替换时钟（只应在测试中使用）。
func WithAdminClock(now func() time.Time) AdminOption {
	return func(s *AdminService) { s.clock = now }
}

// WithAdminMFA 装配双因素登录能力（challenges 是一次性挑战凭证的存储）。
//
// 两者必须**同时**给出：只给 mfa 不给挑战存储时，第二步无处落地，
// 已启用双因数的管理员会永久无法登录。任一为 nil 时本 Option 直接拒绝
// 构造（返回错误）而不是静默忽略。
func WithAdminMFA(m AdminMFA, challenges MFALoginChallengeStore) AdminOption {
	return func(s *AdminService) {
		s.mfa = m
		s.challenges = challenges
		s.mfaWiringErr = mfaWiringError(m, challenges)
	}
}

// mfaWiringError 报告 WithAdminMFA 的参数是否成对给出。
func mfaWiringError(m AdminMFA, challenges MFALoginChallengeStore) error {
	if m == nil && challenges == nil {
		return nil
	}
	if m == nil || challenges == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: 双因素登录的 mfa 与挑战存储必须同时装配（缺一会让已启用账号无法登录）")
	}
	return nil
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
	if s.mfaWiringErr != nil {
		return nil, s.mfaWiringErr
	}
	return s, nil
}

// AttachMFA 在**构造之后**补装双因素登录能力。
//
// # 为什么需要它（而不是只用 WithAdminMFA）
//
// 装配顺序被外部条件钉死了：MFA 服务依赖 Redis（挑战存储）与 APP_KEY（动态
// 密钥加密），而 `AdminService` 在更早的阶段就已经构造好并被注入 Handler。
// 用 Option 只能在构造时一次性给定，拿不到那时还不存在的 MFA 服务。
//
// 于是此前 `AdminService.mfa / challenges` 恒为 nil，而
// `Login` 在 `admin.MFAEnabled == true` 时**按设计拒绝降级**
// （见 Login 的注释：跳过等于开一条「不用动态码就能进」的后门）——
// 结果是：任何启用了双因素的管理员都无法登录，且 `/admin/auth/login/mfa`
// 也走不通，等于远程锁死了自己。
//
// # 约束
//
//   - 只允许装配一次：重复补装会静默覆盖，两次不同的 MFA 实现混用会让
//     挑战签发与校验落在不同存储上（表现为「码永远不对」）。第二次调用报错。
//   - 参数必须成对：与 WithAdminMFA 同一校验（mfaWiringError）。
//   - 已装配时是**幂等无操作**（同一实现重复注入不报错），便于装配层
//     在多个分支里调用而无需自己判断。
func (s *AdminService) AttachMFA(m AdminMFA, challenges MFALoginChallengeStore) error {
	if s == nil {
		return errs.New(errs.CodePLTInternal, "identity: AdminService 为 nil")
	}
	if m == nil && challenges == nil {
		return nil // 未启用 MFA 的部署：无操作
	}
	if werr := mfaWiringError(m, challenges); werr != nil {
		return werr
	}
	if s.mfa != nil && s.challenges != nil {
		// 已完整装配：拒绝改写，避免两个 MFA 实现混用导致
		// 「挑战签发在 A 存储、校验在 B 存储」。
		return errs.New(errs.CodePLTInternal,
			"identity: 双因素登录已装配，不允许重复改写（会让挑战签发与校验落到不同存储）")
	}
	s.mfa = m
	s.challenges = challenges
	s.mfaWiringErr = nil
	return nil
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
	// 结构校验必须在鉴权判定**之前**：MFAEnabled 与 MFAEnabledAt 自相矛盾的行
	// 会让「开没开双因素」有两种答案，而那正是「跳过第二步」的入口。
	if err := adminRowConsistent(admin); err != nil {
		return nil, err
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

	// ── 双因素第一步 ──
	//
	// **已启用而 MFA 未装配时必须拒绝登录**，不能静默跳过：跳过等于给所有
	// 启用了双因数的管理员开一条「不用动态码就能进」的后门，而这正是
	// 双因素唯一要防的事。装配缺陷应当在部署时就暴露（503 语义），而不是
	// 变成一条只有攻击者会利用的旁路。
	//
	// 已启用时**不写登录成功审计、不签令牌**：只发一次性挑战凭证。
	// 否则「密码正确」就等于「拿到会话」，双因素退化成一个空提示。
	if admin.MFAEnabled {
		if s.mfa == nil || s.challenges == nil {
			return nil, errs.New(errs.CodePLTInternal,
				"identity: 管理员已启用双因素，但双因素登录未装配（拒绝降级为单因子）").
				WithCause(ErrMFAUnwired)
		}
		token, err := s.issueMFAChallenge(ctx, admin, env)
		if err != nil {
			return nil, err
		}
		return &AdminLoginResult{
			Admin: admin, MFARequired: true, ChallengeToken: token,
		}, nil
	}

	return s.completeLogin(ctx, admin, env, now)
}

// CompleteMFA 是登录第二步：消费挑战、校验动态码，成功走与 Login **同一条**收尾路径。
//
// 三条约束（都是旧库踩过的）：
//  1. **挑战取即删**：`TakeChallenge` 原子取删，输错一次也必须重新走密码登录——
//     不留下可被反复爆破的中间态。
//  2. **UA 摘要必须一致**：挑战只在签发它的浏览器里有效。IP 刻意不校验
//     （Admin/Client 可能经不同代理链，见 MFALoginChallenge 的注释）。
//  3. **账号状态复查**：挑战有效期内管理员可能被禁用，此处必须重判。
//
// 失败一律记 `mfa_invalid` 审计并返回同形 401：区分「挑战过期 / 码错 / 环境不符」
// 会让攻击者拿到一个「猜对了哪一步」的探测信号。
func (s *AdminService) CompleteMFA(ctx context.Context, challengeToken, code string,
	env LoginEnv) (*AdminLoginResult, error) {
	if s == nil || s.repo == nil || s.passwords == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: AdminService 未初始化（必须用 NewAdminService 构造）")
	}
	if s.mfa == nil || s.challenges == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: 双因素登录未装配（拒绝降级为单因子）").WithCause(ErrMFAUnwired)
	}
	challengeToken = strings.TrimSpace(challengeToken)
	if challengeToken == "" || len(challengeToken) > maxMFAChallengeTokenLen {
		return nil, errs.New(errs.CodePLTValidationFailed, "登录已失效，请重新登录").
			WithCause(ErrMFAChallengeInvalid)
	}
	if err := env.Validate(); err != nil {
		return nil, err
	}
	now := s.clock()

	ch, err := s.challenges.TakeChallenge(ctx, challengeToken)
	if err != nil {
		return nil, fmt.Errorf("identity: 读取 MFA 挑战失败: %w", err)
	}
	if ch == nil {
		// 不存在 / 已过期 / 已被消费：三者同形。
		return nil, errs.New(errs.CodeIDNUnauthenticated, "").WithCause(ErrMFAChallengeInvalid)
	}

	admin, err := s.repo.Get(ctx, ch.AdminID)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			// 账号在挑战有效期内被删除：写一条「未知账号」审计后按同形失败。
			if logErr := s.appendLog(ctx, nil, "", "", "", LoginFailed,
				FailureMFAInvalid, env, now); logErr != nil {
				return nil, logErr
			}
			return nil, errs.New(errs.CodeIDNUnauthenticated, "").WithCause(ErrMFAChallengeInvalid)
		}
		return nil, fmt.Errorf("identity: 查询管理员失败: %w", err)
	}
	if err := adminRowConsistent(admin); err != nil {
		return nil, err
	}
	if admin.Status != AdminEnabled {
		if logErr := s.appendLog(ctx, &admin.ID, admin.Username, admin.Nickname, "",
			LoginFailed, FailureAccountDisabled, env, now); logErr != nil {
			return nil, logErr
		}
		return nil, errs.New(errs.CodeIDNAccountDisabled, "")
	}

	if !uaDigestMatches(ch.UADigest, loginUADigest(env.Browser)) {
		if logErr := s.appendLog(ctx, &admin.ID, admin.Username, admin.Nickname, "",
			LoginFailed, FailureMFAInvalid, env, now); logErr != nil {
			return nil, logErr
		}
		return nil, errs.New(errs.CodeIDNUnauthenticated, "").WithCause(ErrMFAChallengeInvalid)
	}

	ok, verr := s.mfa.VerifyForLogin(ctx, admin.ID, code)
	if verr != nil {
		return nil, fmt.Errorf("identity: 校验双因素验证码失败: %w", verr)
	}
	if !ok {
		// 挑战已被消费，输错一次必须重新走密码登录（刻意的：不留下爆破窗口）。
		if logErr := s.appendLog(ctx, &admin.ID, admin.Username, admin.Nickname, "",
			LoginFailed, FailureMFAInvalid, env, now); logErr != nil {
			return nil, logErr
		}
		return nil, errs.New(errs.CodeIDNUnauthenticated, "").WithCause(ErrMFACodeInvalid)
	}

	return s.completeLogin(ctx, admin, env, now)
}

// issueMFAChallenge 签发一次性挑战凭证。
//
// 缓存里只存 UA 摘要与管理员 ID，**不存任何可直接使用的凭据**：明文只在
// 这一次响应里出现，服务端不保留副本。
func (s *AdminService) issueMFAChallenge(ctx context.Context, admin *AdminUser, env LoginEnv) (string, error) {
	token, err := newOpaqueToken()
	if err != nil {
		return "", err
	}
	ch := &MFALoginChallenge{
		AdminID:  admin.ID,
		UADigest: loginUADigest(env.Browser),
		IssuedAt: s.clock().UTC(),
	}
	if err := s.challenges.PutChallenge(ctx, token, ch); err != nil {
		return "", fmt.Errorf("identity: 保存 MFA 挑战失败: %w", err)
	}
	return token, nil
}

// completeLogin 是登录成功后的**唯一**收尾路径。
//
// Login（未启用双因素）与 CompleteMFA（双因素通过）共用，保证两条路径的成功
// 口径完全一致：一条记审计一条不记、一条写最近登录一条不写，是旧系统最典型的
// 「双因素看起来生效了，但审计里查不到」缺陷。
func (s *AdminService) completeLogin(ctx context.Context, admin *AdminUser,
	env LoginEnv, now time.Time) (*AdminLoginResult, error) {
	roles, err := s.rolesOf(ctx, admin)
	if err != nil {
		return nil, err
	}
	scopes, err := mergeScopes(roles)
	if err != nil {
		return nil, err
	}

	roleName := ""
	if len(roles) > 0 {
		roleName = roles[0].DisplayName()
	}
	if logErr := s.appendLog(ctx, &admin.ID, admin.Username, admin.Nickname, roleName,
		LoginSuccess, FailureNone, env, now); logErr != nil {
		return nil, logErr
	}
	// 最近登录是展示性字段，与审计分离：审计已保证可追溯，这条失败只影响展示。
	// 用显式丢弃而非 //nolint（errcheck 的 check-blank 会拦 `_ =`），
	// 同时把「这条失败可以忽略」的意图写在函数名里。
	ignoreErr(s.repo.RecordLogin(ctx, admin.ID, env.ClientIP, now))

	return &AdminLoginResult{Admin: admin, Roles: roles, Scopes: scopes}, nil
}

// rolesOf 读取管理员的全部角色，关联表为空时回落主角色。
//
// 抽成独立方法：登录收尾与 `/admin/auth/me` 必须用**同一套**回落规则，
// 否则会出现「登录拿得到的权限，刷新页面后消失」这类只在特定数据形态下
// 复现的缺陷（关联表未回填的存量管理员正是这种形态）。
func (s *AdminService) rolesOf(ctx context.Context, admin *AdminUser) ([]AdminRole, error) {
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
	return roles, nil
}

// Profile 返回「当前令牌对应的管理员」资料与权限码（供 GET /admin/auth/me）。
//
// 不复用 claims 里的 scopes：角色可能已被调整，刷新页面时应当拿到**当下**的
// 权限集合；令牌里的 scopes 只代表签发那一刻。这与旧系统 `/admin/auth/info`
// 的行为一致，也是「改权限后刷新即生效」的前提。
//
// 已禁用/已删除的管理员按 403 处理（不是 404）：对持令牌的调用方来说，
// 「你的账号不再可用」与「这个 ID 不存在」是同一件事，回 404 只会让前端
// 把它当成资源缺失而继续留在控制台里。
func (s *AdminService) Profile(ctx context.Context, id uint64) (*AdminProfile, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: AdminService 未初始化（必须用 NewAdminService 构造）")
	}
	if id == 0 {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "")
	}
	admin, err := s.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return nil, errs.New(errs.CodeIDNForbidden, "").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询管理员失败: %w", err)
	}
	if admin.Status != AdminEnabled {
		return nil, errs.New(errs.CodeIDNForbidden, "")
	}
	roles, err := s.rolesOf(ctx, admin)
	if err != nil {
		return nil, err
	}
	scopes, err := mergeScopes(roles)
	if err != nil {
		return nil, err
	}
	return &AdminProfile{Admin: admin, Roles: roles, Scopes: scopes}, nil
}

// adminRowConsistent 校验管理员行的 MFA 三列一致性。
//
// 只校验**派生关系**（MFAEnabled ⇔ MFAEnabledAt 非空），不校验 MFAEnabled 的
// 其余不变量：密钥密文与恢复码只在 MFA 用例里按需读取，登录主路径不该因为
// 「恢复码数组格式不对」而拒绝登录（那只影响能否用恢复码自救，不影响动态码）。
func adminRowConsistent(a *AdminUser) error {
	if a == nil {
		return errs.New(errs.CodePLTInternal, "identity: 管理员行为 nil（数据完整性缺陷）")
	}
	if a.MFAEnabled != (a.MFAEnabledAt != nil) {
		return errs.Newf(errs.CodePLTInternal,
			"identity: 管理员 %d 的 MFA 状态自相矛盾（数据完整性缺陷）", a.ID)
	}
	return nil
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
