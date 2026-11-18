// user.go —— 会员查询、登录、禁用/启用与改密。
//
// 本文件承载 identity 域的两条**安全红线**：
//
//  1. 登录必须按存储内容选口令校验器（见 password.go），且「账号不存在 / 口令错 /
//     存储值损坏」对外**完全同形**（401 IDN_UNAUTHENTICATED），否则一个响应码
//     差异就是账号枚举接口。
//  2. 禁用用户（以及改密）必须让该用户**全部会话**立即失效，而不是踢掉一个 token。
//     authz 已提供主体级水位吊销，本文件只定义接口、由 cmd/ 注入实现——
//     依赖倒置不降低安全语义，装配阶段缺依赖会直接构造失败（fail-closed）。
//
// 时间与口令的顺序约束同样重要：**先校验口令、再判账号状态**。反过来会让
// 攻击者不知道口令也能确认「这个账号存在且被禁用」。
package identity

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/contract"
	"caiwu/reconstruction/internal/platform/errs"
)

// SessionRevoker 是「让某主体全部会话立即失效」的契约。
//
// 实现由 cmd/ 用 platform/authz 的 `Manager.RevokeAllSessions` 适配注入。
// 为什么本域不直接 import authz：域隔离允许依赖 platform，但身份域不该把
// 「令牌怎么签、吊销列表存哪」编码进自己的契约；更重要的是，把吊销动作变成
// 一个显式依赖之后，**漏注入会在启动阶段失败**，而不是在「禁用用户」那一刻
// 静默跳过吊销（那正是旧系统的缺陷，见 C-IDN-025）。
//
// 语义要求（实现方必须遵守）：
//   - 覆盖**该主体已签发的全部令牌**，不能只吊销调用方持有的那一个 jti
//   - 存储不可用时返回 error，不得以 nil 表示「没吊销」；调用方据此拒绝报成功
type SessionRevoker interface {
	RevokeAllSessions(ctx context.Context, principal, subject string) error
}

// RehashOutcome 是惰性重哈希的结果，只用于日志与指标，**不改变登录结论**。
type RehashOutcome int

const (
	// RehashNotNeeded 存储值已是目标形态（`$2y$` + targetCost）
	RehashNotNeeded RehashOutcome = iota
	// RehashOK 已成功收敛为 `$2y$` + targetCost
	RehashOK
	// RehashConflict CAS 失败：期间被并发改密或删除，放弃本次重哈希
	RehashConflict
	// RehashFailed 写库失败（DB 故障等）；登录仍然成功
	RehashFailed
)

// String 返回稳定标识，供日志与指标标签使用。
func (o RehashOutcome) String() string {
	switch o {
	case RehashNotNeeded:
		return "not_needed"
	case RehashOK:
		return "ok"
	case RehashConflict:
		return "conflict"
	case RehashFailed:
		return "fail"
	default:
		return "fail"
	}
}

// LoginResult 是登录用例的完整输出。
type LoginResult struct {
	// User 已通过口令校验且状态正常
	User *User
	// Rehash 是惰性重哈希结果（失败不影响登录）
	Rehash RehashOutcome
	// LoginRecorded 表示「最近登录信息」是否写成功；失败不影响登录
	LoginRecorded bool
}

// UserRepository 是会员的持久化契约。
//
// **口令写入只有 CAS 一种**（`UpdatePasswordCAS`）：读-改-写会在并发改密时
// 互相覆盖，正是旧系统的竞态缺陷（PH F-5）。仓储层负责把 SQL 写成
// `UPDATE … WHERE id=? AND password_hash=? AND deleted_at IS NULL`。
type UserRepository interface {
	// FindByAccount 按登录账号查找；不存在返回 ErrUserNotFound（软删同样视为不存在）
	FindByAccount(ctx context.Context, account string) (*User, error)
	// Get 按 ID 查找；不存在返回 ErrUserNotFound
	Get(ctx context.Context, id uint64) (*User, error)
	// UpdatePasswordCAS 以旧哈希为条件写回新哈希，返回受影响行数（0 = CAS 失败）
	UpdatePasswordCAS(ctx context.Context, id uint64, oldHash, newHash string,
		algo PasswordAlgo, at time.Time) (int64, error)
	// UpdateStatus 修改启用状态，返回受影响行数（0 = 值未变化或行已不存在）
	UpdateStatus(ctx context.Context, id uint64, status UserStatus) (int64, error)
	// RecordLogin 写最近登录 IP 与时刻（展示性字段，失败可忽略）
	RecordLogin(ctx context.Context, id uint64, clientIP string, at time.Time) error
}

// UserService 是会员身份用例层。
//
// 无内部可变状态，可并发共享。
type UserService struct {
	repo      UserRepository
	passwords *PasswordVerifier
	revoker   SessionRevoker
	clock     func() time.Time
}

// UserOption 是 UserService 的可选配置。
type UserOption func(*UserService)

// WithUserClock 替换时钟（只应在测试中使用）。
func WithUserClock(now func() time.Time) UserOption {
	return func(s *UserService) { s.clock = now }
}

// NewUserService 构造会员服务。
//
// **fail-closed**：任一依赖为 nil 都拒绝构造。口令校验器或吊销器缺失时若
// 放行，登录/禁用会在运行时 panic 或——更糟——静默跳过吊销。这类装配错误
// 必须在进程启动阶段暴露。
func NewUserService(repo UserRepository, passwords *PasswordVerifier, revoker SessionRevoker,
	opts ...UserOption) (*UserService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: UserRepository 不能为 nil（服务装配缺失）")
	}
	if passwords == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: PasswordVerifier 不能为 nil（服务装配缺失）")
	}
	if revoker == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: SessionRevoker 不能为 nil（禁用用户时必须吊销全部会话）")
	}
	s := &UserService{repo: repo, passwords: passwords, revoker: revoker, clock: time.Now}
	for _, opt := range opts {
		opt(s)
	}
	if s.clock == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: UserService 时钟不能为 nil")
	}
	return s, nil
}

// Get 按 ID 查会员（管理端详情用）。
//
// 返回完整视图（含 PII 与口令哈希）。调用方必须确认自己在授权上下文里；
// 面向列表/客户端的接口应使用 Profile。
func (s *UserService) Get(ctx context.Context, id uint64) (*User, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: UserService 未初始化（必须用 NewUserService 构造）")
	}
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	u, err := s.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询会员失败: %w", err)
	}
	if err := u.Validate(); err != nil {
		return nil, err
	}
	return u, nil
}

// UserProfile 是**不含口令哈希与完整手机号**的会员视图。
//
// 必须存在独立类型而不是「把 User 里的字段 omitempty 掉」：一旦复用 User，
// 任何一次漏写 json 标签的字段都会把哈希或完整手机号发到前端缓存里。
type UserProfile struct {
	ID                  uint64
	Account             string
	DisplayName         string
	CustomerType        CustomerType
	MemberLevelID       *uint64
	Email               *string
	PhoneMasked         *string
	VerificationStatus  VerificationStatus
	VerificationMessage string
	Status              UserStatus
	CreatedAt           time.Time
}

// Profile 返回脱敏视图。
func (s *UserService) Profile(ctx context.Context, id uint64) (*UserProfile, error) {
	u, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &UserProfile{
		ID:            u.ID,
		Account:       u.Account,
		DisplayName:   u.DisplayName,
		CustomerType:  u.CustomerType,
		MemberLevelID: u.MemberLevelID,
		Email:         u.Email,
		// 只回脱敏列：完整手机号仅管理端详情可见
		PhoneMasked:         u.PhoneMasked,
		VerificationStatus:  u.VerificationStatus,
		VerificationMessage: u.VerificationMessage,
		Status:              u.Status,
		CreatedAt:           u.CreatedAt,
	}, nil
}

// Login 校验会员口令并返回登录结果。
//
// 失败语义（对外同形，内部原因只进日志）：
//
//	账号不存在 / 已软删 / 口令错 / 存储值不可用 → IDN_UNAUTHENTICATED (401)
//	口令正确但账号被禁用                        → IDN_ACCOUNT_DISABLED (403)
//
// 账号不存在时也会做一次等量 bcrypt 计算（时序均一），否则响应时间就成了
// 账号枚举侧信道。
func (s *UserService) Login(ctx context.Context, account string, plaintext []byte,
	env LoginEnv) (*LoginResult, error) {
	if s == nil || s.repo == nil || s.passwords == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: UserService 未初始化（必须用 NewUserService 构造）")
	}
	// 去掉首尾空白：移动端输入法常带尾随空格。账号本身区分大小写与否由
	// 库的 collation 决定，这里不动大小写（邮箱本地部分在技术上区分大小写）。
	account = strings.TrimSpace(account)
	if account == "" {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "")
	}
	if err := env.Validate(); err != nil {
		return nil, err
	}

	user, err := s.repo.FindByAccount(ctx, account)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			// 时序均一：账号不存在与口令错误的耗时必须同阶
			s.passwords.EqualizeTiming(plaintext)
			return nil, errs.New(errs.CodeIDNUnauthenticated, "").WithCause(err)
		}
		// 仓储故障不是「口令错」：返回 500，绝不能让用户以为自己在输错口令
		return nil, fmt.Errorf("identity: 查询登录账号失败: %w", err)
	}
	if user.IsDeleted() {
		s.passwords.EqualizeTiming(plaintext)
		return nil, errs.New(errs.CodeIDNUnauthenticated, "")
	}

	verdict, verifyErr := s.passwords.Verify(user.PasswordHash, plaintext)
	if !verdict.OK {
		// 口令错与「存储值不可用」对外同形；verifyErr 只作为内部 cause。
		// 注意：不能返回 500——未知格式是旧系统现存的 500 面（PH F-3），
		// 在登录路径上暴露成 500 等于给出「这个账号的数据坏了」的探测信号。
		return nil, errs.New(errs.CodeIDNUnauthenticated, "").WithCause(verifyErr)
	}
	// 口令正确后才判状态：反序会让不知道口令的人也能确认账号存在且被禁用。
	if allowedErr := user.LoginAllowed(); allowedErr != nil {
		return nil, allowedErr
	}

	res := &LoginResult{User: user, Rehash: RehashNotNeeded}
	if verdict.NeedRehash {
		res.Rehash = s.tryRehash(ctx, user, plaintext)
	}
	now := s.clock()
	// 最近登录信息是展示性字段：写失败不应把已通过认证的用户挡在门外
	// （DB 真不可用时，上面的读取早已失败）。失败只影响返回标记。
	res.LoginRecorded = s.repo.RecordLogin(ctx, user.ID, env.ClientIP, now) == nil
	return res, nil
}

// tryRehash 执行惰性重哈希（L3 收敛层）。
//
// 三条不可动摇的约束（PH §4.2 / D-4）：
//   - **在业务成功之后**执行，失败绝不回滚登录；
//   - 写回必须 CAS，0 行受影响表示并发改密，放弃本次；
//   - 不在这里更新 last_login_at：两条写路径互不影响，合并会让一次 CAS
//     失败连带丢掉登录记录。
func (s *UserService) tryRehash(ctx context.Context, user *User, plaintext []byte) RehashOutcome {
	// **必须用 Rehash 而不是 Hash**：输入是用户已有的旧口令，长度是既成事实。
	// 走 Hash 会套用 min-8 的新口令策略，任何一位存量短口令用户都会在每次
	// 登录时收敛失败，弱哈希 `###`md5 永久留存（详见 PasswordVerifier.Rehash 注释）。
	// >72 字节的 legacy 用户本不该走到这里（needsRehash 已排除）。
	newHash, err := s.passwords.Rehash(plaintext)
	if err != nil {
		return RehashFailed
	}
	rows, err := s.repo.UpdatePasswordCAS(ctx, user.ID, user.PasswordHash, newHash,
		PasswordAlgoBcrypt, s.clock())
	if err != nil {
		return RehashFailed
	}
	if rows == 0 {
		return RehashConflict
	}
	// 同步更新内存视图，避免调用方拿到的 User 仍是旧哈希（后续同请求内
	// 若再触发一次校验，旧哈希会 CAS 失败并被误判为 conflict）
	user.PasswordHash = newHash
	user.PasswordAlgo = PasswordAlgoBcrypt
	return RehashOK
}

// DisableUser 禁用会员，并**立刻吊销其全部会话**。
//
// 顺序是硬要求：**先落库禁用、再吊销**。反过来会留下一个窗口——吊销之后、
// 禁用之前签发的令牌仍然有效，而那时账号已经「本该被禁」。
//
// 吊销失败时返回 error 而不是假装成功：此时账号已禁用，但旧令牌可能仍在
// 有效期内。调用方（管理端）应把错误呈现给运维并重试；本方法幂等——重复
// 调用只是再写一次状态并再吊销一次水位。
func (s *UserService) DisableUser(ctx context.Context, id uint64) error {
	return s.setStatus(ctx, id, UserDisabled)
}

// EnableUser 启用会员。
//
// 启用**不**吊销会话：禁用期间会话已被吊销且水位仍在有效期，重新启用后
// 用户必须重新登录，这是刻意的（否则一次「禁用-解禁」就成了绕过风控的手段）。
func (s *UserService) EnableUser(ctx context.Context, id uint64) error {
	return s.setStatus(ctx, id, UserActive)
}

// setStatus 是禁用/启用的公共实现。
func (s *UserService) setStatus(ctx context.Context, id uint64, status UserStatus) error {
	if s == nil || s.repo == nil || s.revoker == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: UserService 未初始化（必须用 NewUserService 构造）")
	}
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	if !status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "会员状态非法：%d", status)
	}
	// 先确认存在：UpdateStatus 的 0 行受影响无法区分「值未变」与「行不存在」，
	// 直接依赖它会把「禁用一个不存在的用户」报成成功。
	if _, err := s.repo.Get(ctx, id); err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err)
		}
		return fmt.Errorf("identity: 查询会员失败: %w", err)
	}
	if _, err := s.repo.UpdateStatus(ctx, id, status); err != nil {
		return fmt.Errorf("identity: 更新会员状态失败: %w", err)
	}
	if status != UserDisabled {
		return nil
	}
	// 禁用后的吊销是「全部会话」，不是单个 token（红队 H-3 / C-IDN-025）。
	// subject 用十进制 ID 字符串：令牌的 sub 就是 user id，二者必须同形，
	// 否则水位键对不上，吊销静默失效。
	if err := s.revoker.RevokeAllSessions(ctx, contract.PrincipalClient,
		formatSubject(id)); err != nil {
		return errs.New(errs.CodePLTInternal,
			"identity: 会员已禁用，但会话吊销失败，旧令牌可能仍然有效，请重试").
			WithCause(err)
	}
	return nil
}

// ChangePassword 修改会员口令，并在成功后吊销其全部会话。
//
// 与旧系统对齐的行为（C-IDN-004b）：改密即「退出所有设备」。这里不接收
// 当前 claims：主体级水位吊销覆盖全部已签发令牌，比「踢掉当前那个 jti」更彻底。
func (s *UserService) ChangePassword(ctx context.Context, id uint64, current, next []byte) error {
	if s == nil || s.repo == nil || s.passwords == nil || s.revoker == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: UserService 未初始化（必须用 NewUserService 构造）")
	}
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	if err := ValidateNewPassword(string(next)); err != nil {
		return err
	}
	user, err := s.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err)
		}
		return fmt.Errorf("identity: 查询会员失败: %w", err)
	}
	if user.IsDeleted() {
		return errs.New(errs.CodePLTNotFound, "会员不存在")
	}
	// 状态判定放在口令校验之前：改密是已认证操作，主体已被禁用时不该再
	// 消耗一次 bcrypt，也不该让「禁用账号仍能改密」成为可能。
	if user.Status != UserActive {
		return errs.New(errs.CodeIDNAccountDisabled, "")
	}
	verdict, verifyErr := s.passwords.Verify(user.PasswordHash, current)
	if !verdict.OK {
		// 平台未登记 IDN_PASSWORD_INCORRECT（设计文档要求 409），只能退到
		// 422 + 明确 detail。入参错误被报成 FORBIDDEN 会让客户端误判成权限问题。
		return errs.New(errs.CodePLTValidationFailed, "当前口令错误").WithCause(verifyErr)
	}
	newHash, err := s.passwords.Hash(next)
	if err != nil {
		return err
	}
	rows, err := s.repo.UpdatePasswordCAS(ctx, id, user.PasswordHash, newHash,
		PasswordAlgoBcrypt, s.clock())
	if err != nil {
		return fmt.Errorf("identity: 更新口令失败: %w", err)
	}
	if rows == 0 {
		// 并发改密：另一条路径已写入新哈希。不得覆盖（那会让先到者静默失效），
		// 也不得报成功（用户以为改的是自己的口令）。
		return errs.New(errs.CodePLTValidationFailed,
			"口令已被并发修改，请重新登录后再试")
	}
	if err := s.revoker.RevokeAllSessions(ctx, contract.PrincipalClient,
		formatSubject(id)); err != nil {
		return errs.New(errs.CodePLTInternal,
			"identity: 口令已修改，但会话吊销失败，请立即重试吊销").
			WithCause(err)
	}
	return nil
}

// RevokeAllSessions 单独吊销某会员的全部会话。
//
// 存在的理由：`ChangePassword`/`DisableUser` 在「业务已成功、吊销失败」时返回
// 错误，此时**不能重跑整个用例**（口令已变，CAS 会失败；状态已禁用，重复无害
// 但没必要）。运维需要一个只做吊销的入口来收敛这种半完成状态。
func (s *UserService) RevokeAllSessions(ctx context.Context, id uint64) error {
	if s == nil || s.revoker == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: UserService 未初始化（必须用 NewUserService 构造）")
	}
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	if err := s.revoker.RevokeAllSessions(ctx, contract.PrincipalClient,
		formatSubject(id)); err != nil {
		return fmt.Errorf("identity: 吊销会员会话失败: %w", err)
	}
	return nil
}

// formatSubject 把数字 ID 转成令牌 sub 的字符串形式。
//
// 用 strconv 而不是 fmt.Sprintf：后者每次调用都解析格式串，且对 %d 之外
// 的类型不会报错（`fmt.Sprintf("%d", "1")` 会输出 `%!d(string=1)`），
// 那种 subject 永远匹配不到任何令牌，且看起来像正常字符串。
func formatSubject(id uint64) string {
	return strconv.FormatUint(id, 10)
}
