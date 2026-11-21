// mfa.go —— 管理端双因素认证（C-IDN-006 登录第二步 / C-IDN-007 绑定解绑）。
//
// # 覆盖的端点
//
//	POST /admin/auth/login/mfa        adminLoginMfa      第二步：挑战凭证 + 动态码换令牌
//	POST /admin/auth/mfa/setup        adminMfaSetup      生成待启用密钥（只进 Redis 草稿）
//	POST /admin/auth/mfa/enable       adminMfaEnable     用一次动态码确认绑定，返回一次性恢复码
//	POST /admin/auth/mfa/disable      adminMfaDisable    密码 + 动态码双因子解绑
//
// # 与旧实现的等价性（old_backend/app/Services/Auth/AdminMfaService.php）
//
//   - **绑定分两步**：先发草稿密钥（只进缓存，TTL 600s），确认能算出正确动态码后
//     才落库。否则管理员扫码失败或中途放弃，账号就被锁在双因素门外。
//   - **密钥加密落库**（`mfa_secret_encrypted`），恢复码只存 bcrypt 哈希，使用后即时移除。
//   - **恢复码一次性**：比对必须在「事务 + 行锁 + 锁内重读数组」里完成，否则同一个
//     恢复码并发提交两次会都被 Hash::check 通过（旧库注释点名了这个竞态）。
//   - **解绑要求密码 + 动态码两个因子**：只验动态码不够（令牌被盗时攻击者同样能算码），
//     只验密码也不够（密码泄漏就等于双因素白开）。
//
// # 与契约的三处偏差（**必须在协调者收口时改契约**）
//
//  1. `adminMfaSetup` 契约给的是 `{secret, qr_code_url, recovery_codes}`，已上线前端读的是
//     `{secret, otpauth_uri, issuer, expires_in}`。本实现两个形状**同时**返回：
//     `qr_code_url` 与 `otpauth_uri` 同值（后端不渲染二维码图片，URI 本身即可交给
//     认证器/前端二维码库），`recovery_codes` 恒为空数组（恢复码在 enable 时一次性下发）。
//     只增字段是兼容变更。
//  2. `adminMfaEnable` 契约声明 204，但恢复码「仅此一次可见」必须有个出口；已上线前端
//     从 enable 的响应体读 `recovery_codes`。本实现返回 200 + `{recovery_codes: [...]}`。
//     若坚持 204，恢复码将永远无法送达管理员。
//  3. `adminMfaDisable` 契约只要求 `code`，本实现**额外要求 `password`**（缺则 422）。
//     这是旧库与已上线前端的既有行为；省掉密码校验等于让双因素解绑退化成单因子。
//     契约应补 `password`（required）。
//
// 三处都已在交付说明的 `coordinatorTodo` 里登记。
package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"caiwu/reconstruction/internal/platform/errs"
)

// MFA 的时间与容量常量（TTL 与旧库 CacheTtl 逐字一致）。
const (
	// mfaSetupTTL 是绑定草稿的有效期（够慢的人输完一次验证码，又不至于长期留一个未确认密钥）。
	mfaSetupTTL = 600 * time.Second
	// mfaChallengeTTL 是登录挑战凭证的有效期（旧库 300s）。
	mfaChallengeTTL = 300 * time.Second
	// mfaRecoveryCodeCount 是恢复码条数。
	mfaRecoveryCodeCount = 8
	// mfaRecoveryCodeLen 是恢复码长度（10 位随机字符不可枚举）。
	mfaRecoveryCodeLen = 10
	// mfaRecoveryCodeCost 是恢复码哈希的 bcrypt 成本。
	//
	// 与口令哈希（target 12）分开：恢复码是 10 位随机大写字母数字（≈59 bit 熵），
	// 不存在被离线字典攻击的现实风险，成本 10 在「一次 enable 算 8 条」与
	// 「一次失败登录最多算 8 条」之间取平衡。可用 WithMFARecoveryCost 在测试中下调。
	mfaRecoveryCodeCost = 10
	// mfaRecoveryCodeMinCost / MaxCost 是注入成本的合法区间。
	mfaRecoveryCodeMinCost = bcrypt.MinCost
	mfaRecoveryCodeMaxCost = 14
	// maxMFAChallengeTokenLen 是挑战凭证的入参长度上限（在任何存储访问之前检查）。
	maxMFAChallengeTokenLen = 256
)

// mfaRecoveryAlphabet 是恢复码字符集。
//
// 去掉容易混淆的 I / O / 0 / 1：恢复码是人从纸上抄回来的，形近字符会在
// 「手机丢了、只剩打印件」的那一刻制造额外失败。
const mfaRecoveryAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// ── 消费方契约（装配层注入） ────────────────────────────────────────────

// AdminMFAState 是 MFA 三列的快照。
//
// 单独一个类型而不是塞进 AdminUser：登录主路径**不应该**把密钥密文与恢复码哈希
// 带进内存（少一处泄露面）。只有 MFA 用例按需读取。
type AdminMFAState struct {
	AdminID            uint64
	SecretCiphertext   *string
	EnabledAt          *time.Time
	RecoveryCodeHashes []string
}

// Enabled 报告该管理员当前是否已启用双因素。
func (s *AdminMFAState) Enabled() bool { return s != nil && s.EnabledAt != nil }

// MFARepository 是 MFA 三列的持久化契约。
type MFARepository interface {
	// GetMFAState 读三列；管理员不存在返回 ErrAdminNotFound。
	GetMFAState(ctx context.Context, adminID uint64) (*AdminMFAState, error)
	// SaveMFAEnrollment 写入绑定结果，以 `mfa_enabled_at IS NULL` 为 CAS 条件。
	// 返回受影响行数；0 表示已被并发绑定（或行已不存在）。
	SaveMFAEnrollment(ctx context.Context, adminID uint64, secretCiphertext string,
		enabledAt time.Time, recoveryHashes []string, updatedAt time.Time) (int64, error)
	// ClearMFA 清空三列，以 `mfa_enabled_at IS NOT NULL` 为条件。返回受影响行数。
	ClearMFA(ctx context.Context, adminID uint64, updatedAt time.Time) (int64, error)
	// ConsumeRecoveryCode 在**事务 + 行锁 + 锁内重读**的语义下消费一条恢复码。
	//
	// consume 收到的是锁内重读出来的最新哈希数组，返回「是否命中」与命中后
	// 应当写回的剩余数组。实现方只有在 consume 返回 matched=true 时才写库。
	// 返回值 (matched, error)。管理员不存在时返回 (false, ErrAdminNotFound)。
	ConsumeRecoveryCode(ctx context.Context, adminID uint64,
		consume func(hashes []string) (remaining []string, matched bool)) (bool, error)
}

// MFAEncryptor 是 TOTP 密钥的加解密能力（Laravel `Crypt` 信封，装配层注入）。
type MFAEncryptor interface {
	Encrypt(plaintext string) (string, error)
	Decrypt(ciphertext string) (string, error)
}

// MFASetupStore 是绑定草稿的存储（Redis，TTL 固定 mfaSetupTTL）。
type MFASetupStore interface {
	PutSetupSecret(ctx context.Context, adminID uint64, secret string, issuedAt time.Time) error
	// GetSetupSecret 返回 (secret, found, error)。存储故障必须返回 error（fail-closed）。
	GetSetupSecret(ctx context.Context, adminID uint64) (string, bool, error)
	DeleteSetupSecret(ctx context.Context, adminID uint64) error
}

// MFALoginChallenge 是登录第二步的一次性挑战载荷。
//
// UADigest 是 UA 归一化后的 sha256（空 UA 时为空串）。IP 刻意**不**参与校验：
// 旧库注释说明 Admin 端与 Client 端可能经过不同代理链，IP 经常不一致；
// 凭证本身已有 256 bit 随机 + 单次消费 + 5 分钟 TTL 保护。
type MFALoginChallenge struct {
	AdminID  uint64    `json:"admin_id"`
	UADigest string    `json:"ua_digest"`
	IssuedAt time.Time `json:"issued_at"`
}

// MFALoginChallengeStore 是登录挑战的存储（一次性：取即删，失败不复活）。
type MFALoginChallengeStore interface {
	PutChallenge(ctx context.Context, token string, ch *MFALoginChallenge) error
	// TakeChallenge 原子地取出并删除；(nil, nil) 表示不存在或已过期。
	TakeChallenge(ctx context.Context, token string) (*MFALoginChallenge, error)
}

// 编译期断言：MFAService 必须满足登录主路径使用的 AdminMFA 契约。
//
// 装配层会把同一个 *MFAService 分别交给 `WithAdminMFA`（登录第二步）与
// `MFAHandlerDeps.MFA`（绑定三元组）。两处接口一旦漂移，这里先编译失败，
// 而不是在运行时表现为「第二步永远失败」。
var _ AdminMFA = (*MFAService)(nil)

// ── 领域哨兵 ────────────────────────────────────────────────────────────

var (
	// ErrMFASetupExpired 绑定草稿不存在或已过期（422「绑定已过期，请重新发起绑定」）。
	ErrMFASetupExpired = errors.New("identity: MFA 绑定草稿已过期")
	// ErrMFACodeInvalid 动态码/恢复码不正确（422）。
	ErrMFACodeInvalid = errors.New("identity: MFA 验证码不正确")
	// ErrMFAPasswordInvalid 解绑时的当前密码不正确（422）。
	ErrMFAPasswordInvalid = errors.New("identity: 当前密码不正确")
	// ErrMFAAlreadyEnabled 已启用（重复绑定）或并发绑定失败（422）。
	ErrMFAAlreadyEnabled = errors.New("identity: 双因素认证已启用")
	// ErrMFANotEnabled 未启用（解绑无效，422）。
	ErrMFANotEnabled = errors.New("identity: 双因素认证未启用")
	// ErrMFAChallengeInvalid 登录挑战不存在/已过期/环境不符（401，统一同形）。
	ErrMFAChallengeInvalid = errors.New("identity: MFA 登录挑战无效")
	// ErrMFAUnwired 表示 MFA 能力未装配（管理员已启用双因素时必须拒绝登录，不得绕过）。
	ErrMFAUnwired = errors.New("identity: 双因素认证未装配")
)

// ── 服务 ────────────────────────────────────────────────────────────────

// MFASetupResult 是绑定第一步的输出。
type MFASetupResult struct {
	Secret     string
	OTPAuthURI string
	Issuer     string
	ExpiresIn  int
}

// MFAEnableResult 是绑定第二步的输出（恢复码明文仅此一次可见）。
type MFAEnableResult struct {
	RecoveryCodes []string
}

// MFAService 是管理端双因素的用例层。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewMFAService 构造。
type MFAService struct {
	repo MFARepository
	// accounts 提供「管理员登录账号 / 口令哈希」的读取（otpauth label 与解绑验密都要用）。
	// 与 MFARepository 分开：MFA 三列与账号读取是两个不同用途的契约，
	// 合并会让 MFA 仓储被迫暴露口令哈希。
	accounts  AdminRepository
	cipher    MFAEncryptor
	passwords *PasswordVerifier
	setup     MFASetupStore
	auditor   AdminActionAuditor // 可为 nil（以 WARN 显式告警）
	issuer    string
	clock     func() time.Time
	codeCost  int
}

// MFAServiceDeps 是 MFAService 的依赖集合。
type MFAServiceDeps struct {
	Repo MFARepository
	// Accounts 提供管理员账号与口令哈希的读取（AdminRepository）。
	Accounts  AdminRepository
	Cipher    MFAEncryptor
	Passwords *PasswordVerifier
	Setup     MFASetupStore
	// Auditor 管理端操作审计；可为 nil（未接线时以 WARN 记录，不静默吞掉）。
	Auditor AdminActionAuditor
	// Issuer 是 otpauth URI 的发行方名称；为空时用 defaultMFAIssuer。
	Issuer string
	// Clock 仅供测试注入。
	Clock func() time.Time
	// RecoveryCodeCost 仅供测试下调；0 表示用 mfaRecoveryCodeCost。
	RecoveryCodeCost int
}

// defaultMFAIssuer 是未配置时的发行方名称（对齐旧库 app.name 缺省值 Caiwu）。
const defaultMFAIssuer = "Caiwu"

// NewMFAService 构造 MFA 服务。
//
// **fail-closed**：仓储 / 加密器 / 口令校验器 / 草稿存储任一为 nil 都拒绝构造。
// 缺加密器时若放行，TOTP 密钥会以明文落库或绑定直接失败；缺草稿存储时
// 「绑定」会静默变成「永远 422」——两类装配错误都必须在启动阶段暴露。
func NewMFAService(deps MFAServiceDeps) (*MFAService, error) {
	if deps.Repo == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: MFARepository 不能为 nil（服务装配缺失）")
	}
	if deps.Cipher == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: MFAEncryptor 不能为 nil（TOTP 密钥必须加密落库）")
	}
	if deps.Passwords == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: PasswordVerifier 不能为 nil（解绑必须校验当前密码）")
	}
	if deps.Setup == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: MFASetupStore 不能为 nil（绑定草稿无处存放）")
	}
	if deps.Accounts == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: AdminRepository 不能为 nil（解绑必须读到口令哈希）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	issuer := strings.TrimSpace(deps.Issuer)
	if issuer == "" {
		issuer = defaultMFAIssuer
	}
	cost := deps.RecoveryCodeCost
	if cost == 0 {
		cost = mfaRecoveryCodeCost
	}
	if cost < mfaRecoveryCodeMinCost || cost > mfaRecoveryCodeMaxCost {
		return nil, errs.Newf(errs.CodePLTInternal,
			"identity: 恢复码哈希成本 %d 非法（必须在 %d..%d）", cost, mfaRecoveryCodeMinCost, mfaRecoveryCodeMaxCost)
	}
	return &MFAService{
		repo: deps.Repo, accounts: deps.Accounts, cipher: deps.Cipher,
		passwords: deps.Passwords, setup: deps.Setup, auditor: deps.Auditor,
		issuer: issuer, clock: clock, codeCost: cost,
	}, nil
}

// ready 报告服务是否可用。
func (s *MFAService) ready() error {
	if s == nil || s.repo == nil || s.accounts == nil || s.cipher == nil ||
		s.passwords == nil || s.setup == nil || s.clock == nil {
		return errs.New(errs.CodePLTInternal, "identity: MFAService 未初始化（必须用 NewMFAService 构造）")
	}
	return nil
}

// Enabled 报告管理员当前是否启用双因素（读三列）。
func (s *MFAService) Enabled(ctx context.Context, adminID uint64) (bool, error) {
	if err := s.ready(); err != nil {
		return false, err
	}
	if adminID == 0 {
		return false, errs.New(errs.CodePLTValidationFailed, "管理员 ID 不能为 0")
	}
	st, err := s.repo.GetMFAState(ctx, adminID)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return false, errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err)
		}
		return false, fmt.Errorf("identity: 读取 MFA 状态失败: %w", err)
	}
	return st.Enabled(), nil
}

// BeginSetup 生成绑定草稿：新密钥只写进 Redis，不落库。
//
// 每次调用都会覆盖草稿——这是刻意的（旧库注释：不限流的话一个被盗用的会话
// 可以反复刷写，把管理员正在扫码绑定的密钥挤掉；因此装配层对该端点单独限流）。
func (s *MFAService) BeginSetup(ctx context.Context, adminID uint64) (*MFASetupResult, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if adminID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "管理员 ID 不能为 0")
	}
	st, err := s.repo.GetMFAState(ctx, adminID)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 读取 MFA 状态失败: %w", err)
	}
	if st.Enabled() {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"该管理员已启用双因素认证，请先解绑后再重新绑定").WithCause(ErrMFAAlreadyEnabled)
	}
	secret, err := GenerateTOTPSecret()
	if err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	if err := s.setup.PutSetupSecret(ctx, adminID, secret, now); err != nil {
		return nil, fmt.Errorf("identity: 保存绑定草稿失败: %w", err)
	}
	admin, err := s.adminUsername(ctx, adminID)
	if err != nil {
		return nil, err
	}
	return &MFASetupResult{
		Secret:     secret,
		OTPAuthURI: TOTPProvisioningURI(secret, admin, s.issuer),
		Issuer:     s.issuer,
		ExpiresIn:  int(mfaSetupTTL / time.Second),
	}, nil
}

// adminUsername 读取管理员登录账号（otpauth label 用）。
//
// 账号来自 AdminRepository 的既有读取路径（GetMFAState 只回三列）。
// 这里只要求「能读到账号」，读不到就按 404 处理。
func (s *MFAService) adminUsername(ctx context.Context, adminID uint64) (string, error) {
	a, err := s.accounts.Get(ctx, adminID)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return "", errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err)
		}
		return "", fmt.Errorf("identity: 读取管理员失败: %w", err)
	}
	return a.Username, nil
}

// Enable 校验一次动态码并完成绑定，返回**仅此一次可见**的明文恢复码。
func (s *MFAService) Enable(ctx context.Context, adminID uint64, code string) (*MFAEnableResult, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if adminID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "管理员 ID 不能为 0")
	}
	if err := validateMFACode(code); err != nil {
		return nil, err
	}
	st, err := s.repo.GetMFAState(ctx, adminID)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 读取 MFA 状态失败: %w", err)
	}
	if st.Enabled() {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"该管理员已启用双因素认证，请先解绑后再重新绑定").WithCause(ErrMFAAlreadyEnabled)
	}
	secret, found, err := s.setup.GetSetupSecret(ctx, adminID)
	if err != nil {
		return nil, fmt.Errorf("identity: 读取绑定草稿失败: %w", err)
	}
	if !found || strings.TrimSpace(secret) == "" {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"绑定已过期，请重新发起绑定").WithCause(ErrMFASetupExpired)
	}
	ok, err := TOTPVerify(secret, code, s.clock().UTC())
	if err != nil {
		// 草稿里的密钥不可用属于服务端问题（数据损坏 / 生成缺陷），不是用户输错。
		return nil, errs.New(errs.CodePLTInternal, "绑定密钥不可用，请重新发起绑定").WithCause(err)
	}
	if !ok {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"验证码不正确，请检查认证器时间后重试").WithCause(ErrMFACodeInvalid)
	}
	ciphertext, err := s.cipher.Encrypt(secret)
	if err != nil {
		return nil, errs.New(errs.CodePLTInternal, "加密绑定密钥失败").WithCause(err)
	}
	plainCodes, hashes, err := s.generateRecoveryCodes()
	if err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	affected, err := s.repo.SaveMFAEnrollment(ctx, adminID, ciphertext, now, hashes, now)
	if err != nil {
		return nil, fmt.Errorf("identity: 写入 MFA 绑定失败: %w", err)
	}
	if affected == 0 {
		// CAS 失败：并发绑定已经赢了，或管理员行已不存在。两种都按「已启用」处理。
		return nil, errs.New(errs.CodePLTValidationFailed,
			"该管理员已启用双因素认证，请刷新后重试").WithCause(ErrMFAAlreadyEnabled)
	}
	// 草稿已消费：删除失败只影响「同一密钥能否被再次确认」，不影响本次绑定结果。
	if delErr := s.setup.DeleteSetupSecret(ctx, adminID); delErr != nil {
		slog.WarnContext(ctx, "identity: 删除 MFA 绑定草稿失败（仅影响草稿残留）",
			slog.String("error", delErr.Error()))
	}
	s.audit(ctx, adminID, ActionAdminMFAEnable, adminID, "双因素认证已启用")
	return &MFAEnableResult{RecoveryCodes: plainCodes}, nil
}

// Disable 用「当前密码 + 动态码/恢复码」两个因子解绑。
//
// 顺序刻意是「先查已启用 → 再验密码 → 再验码」：未启用时直接 422 可以让
// 「这个账号有没有开双因素」在已登录态下也可判定，而这本来就是管理员
// 对自己账号的可见信息；密码与动态码都验过才允许清列。
func (s *MFAService) Disable(ctx context.Context, adminID uint64, password, code string) error {
	if err := s.ready(); err != nil {
		return err
	}
	if adminID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "管理员 ID 不能为 0")
	}
	if strings.TrimSpace(password) == "" {
		return errs.New(errs.CodePLTValidationFailed, "当前密码不能为空")
	}
	if err := validateMFACode(code); err != nil {
		return err
	}
	st, err := s.repo.GetMFAState(ctx, adminID)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err)
		}
		return fmt.Errorf("identity: 读取 MFA 状态失败: %w", err)
	}
	if !st.Enabled() {
		return errs.New(errs.CodePLTValidationFailed, "该管理员未启用双因素认证").WithCause(ErrMFANotEnabled)
	}
	admin, err := s.adminForPassword(ctx, adminID)
	if err != nil {
		return err
	}
	verdict, verifyErr := s.passwords.Verify(admin.PasswordHash, []byte(password))
	if !verdict.OK {
		return errs.New(errs.CodePLTValidationFailed, "当前密码不正确").
			WithCause(errors.Join(ErrMFAPasswordInvalid, verifyErr))
	}
	ok, err := s.verifyCode(ctx, st, code)
	if err != nil {
		return err
	}
	if !ok {
		return errs.New(errs.CodePLTValidationFailed, "验证码不正确，无法解绑双因素认证").WithCause(ErrMFACodeInvalid)
	}
	now := s.clock().UTC()
	affected, err := s.repo.ClearMFA(ctx, adminID, now)
	if err != nil {
		return fmt.Errorf("identity: 清除 MFA 绑定失败: %w", err)
	}
	if affected == 0 {
		// 并发解绑：另一个请求已经清空。幂等成功即可，不报错。
		return nil
	}
	s.audit(ctx, adminID, ActionAdminMFADisable, adminID, "双因素认证已解绑")
	return nil
}

// VerifyForLogin 校验登录第二步的动态码；不匹配时回退到恢复码（命中即消耗）。
//
// 恢复码只在动态码不通过时尝试：bcrypt 比对是故意慢的，每次正常登录都遍历
// 8 条哈希会白白多花 ~500ms。这与旧库取舍一致。
func (s *MFAService) VerifyForLogin(ctx context.Context, adminID uint64, code string) (bool, error) {
	if err := s.ready(); err != nil {
		return false, err
	}
	if adminID == 0 {
		return false, errs.New(errs.CodePLTValidationFailed, "管理员 ID 不能为 0")
	}
	st, err := s.repo.GetMFAState(ctx, adminID)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return false, errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err)
		}
		return false, fmt.Errorf("identity: 读取 MFA 状态失败: %w", err)
	}
	if !st.Enabled() {
		// 未启用却走到第二步：按校验失败处理（调用方会拒绝登录）。
		return false, nil
	}
	return s.verifyCode(ctx, st, code)
}

// verifyCode 先验 TOTP，未命中再消费恢复码。
func (s *MFAService) verifyCode(ctx context.Context, st *AdminMFAState, code string) (bool, error) {
	if st == nil || !st.Enabled() {
		return false, nil
	}
	if st.SecretCiphertext != nil && strings.TrimSpace(*st.SecretCiphertext) != "" {
		secret, derr := s.cipher.Decrypt(*st.SecretCiphertext)
		if derr != nil {
			// 密文损坏（APP_KEY 轮换 / 列被改）不能让整个登录接口 500：
			// 记 error 后继续尝试恢复码——这是管理员「手机丢了」的唯一逃生通道。
			slog.ErrorContext(ctx, "identity: TOTP 密钥解密失败（可能 APP_KEY 已轮换）",
				slog.String("admin_id", fmt.Sprintf("%d", st.AdminID)),
				slog.String("error", derr.Error()))
		} else {
			ok, terr := TOTPVerify(strings.TrimSpace(secret), code, s.clock().UTC())
			if terr != nil {
				slog.ErrorContext(ctx, "identity: TOTP 密钥不可用",
					slog.String("admin_id", fmt.Sprintf("%d", st.AdminID)),
					slog.String("error", terr.Error()))
			} else if ok {
				return true, nil
			}
		}
	}
	return s.consumeRecoveryCode(ctx, st.AdminID, code)
}

// consumeRecoveryCode 在仓储的事务 + 行锁里比对并消费一条恢复码。
func (s *MFAService) consumeRecoveryCode(ctx context.Context, adminID uint64, code string) (bool, error) {
	candidate := normalizeRecoveryCode(code)
	if len(candidate) != mfaRecoveryCodeLen {
		// 动态码是 6 位数字，走到这里时候选必然不是恢复码：直接失败，
		// 不必为一次普通输错付出 8 次 bcrypt。
		return false, nil
	}
	return s.repo.ConsumeRecoveryCode(ctx, adminID, func(hashes []string) ([]string, bool) {
		for i, h := range hashes {
			if strings.TrimSpace(h) == "" {
				continue
			}
			if bcrypt.CompareHashAndPassword([]byte(h), []byte(candidate)) != nil {
				continue
			}
			remaining := make([]string, 0, len(hashes)-1)
			remaining = append(remaining, hashes[:i]...)
			remaining = append(remaining, hashes[i+1:]...)
			return remaining, true
		}
		return hashes, false
	})
}

// generateRecoveryCodes 生成 N 条明文恢复码与它们的 bcrypt 哈希。
func (s *MFAService) generateRecoveryCodes() ([]string, []string, error) {
	plain := make([]string, 0, mfaRecoveryCodeCount)
	hashes := make([]string, 0, mfaRecoveryCodeCount)
	for i := 0; i < mfaRecoveryCodeCount; i++ {
		code, err := randomRecoveryCode()
		if err != nil {
			return nil, nil, err
		}
		h, err := bcrypt.GenerateFromPassword([]byte(code), s.codeCost)
		if err != nil {
			return nil, nil, errs.New(errs.CodePLTInternal, "生成恢复码哈希失败").WithCause(err)
		}
		plain = append(plain, code)
		hashes = append(hashes, normalizeBcryptHash(string(h)))
	}
	return plain, hashes, nil
}

// adminForPassword 读取管理员（解绑要用口令哈希）。
func (s *MFAService) adminForPassword(ctx context.Context, adminID uint64) (*AdminUser, error) {
	a, err := s.accounts.Get(ctx, adminID)
	if err != nil {
		if errors.Is(err, ErrAdminNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 读取管理员失败: %w", err)
	}
	return a, nil
}

// audit 写一条管理端操作审计；审计失败不影响业务结论（与 AuthExtraHandler 口径一致）。
func (s *MFAService) audit(ctx context.Context, actorID uint64, action string, targetID uint64, detail string) {
	ev := &AdminActionEvent{
		Action:     action,
		ActorID:    actorID,
		TargetType: "admin_user",
		TargetID:   targetID,
		Detail:     detail,
		At:         s.clock().UTC(),
	}
	if s.auditor == nil {
		slog.WarnContext(ctx, "identity: 管理端操作审计未接入，MFA 事件未落库",
			slog.String("action", action),
			slog.String("actor_id", fmt.Sprintf("%d", actorID)),
			slog.String("request_id", errs.RequestIDFromContext(ctx)))
		return
	}
	if err := s.auditor.RecordAdminAction(ctx, ev); err != nil {
		slog.ErrorContext(ctx, "identity: 管理端操作审计写入失败",
			slog.String("action", action),
			slog.String("request_id", errs.RequestIDFromContext(ctx)),
			slog.String("error", err.Error()))
	}
}

// ── 辅助 ────────────────────────────────────────────────────────────────

// validateMFACode 校验「动态码或恢复码」共用字段的入参长度。
func validateMFACode(code string) error {
	c := strings.TrimSpace(code)
	if c == "" {
		return errs.New(errs.CodePLTValidationFailed, "验证码不能为空").
			WithFields(errs.FieldError{Field: "code", Message: "不能为空"})
	}
	if len(c) > totpMaxCodeLen {
		return errs.New(errs.CodePLTValidationFailed, "验证码长度超出上限").
			WithFields(errs.FieldError{Field: "code", Message: "长度超出上限"})
	}
	return nil
}

// normalizeRecoveryCode 归一化恢复码：去掉非字母数字并转大写。
func normalizeRecoveryCode(code string) string {
	var b strings.Builder
	b.Grow(len(code))
	for i := 0; i < len(code); i++ {
		c := code[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteByte(c)
		}
	}
	return b.String()
}

// randomRecoveryCode 生成一条恢复码（无模偏置：拒绝采样）。
func randomRecoveryCode() (string, error) {
	out := make([]byte, 0, mfaRecoveryCodeLen)
	buf := make([]byte, 1)
	// 拒绝采样消除模偏置：只接受 < 256 - 256%len(alphabet) 的字节。
	limit := 256 - (256 % len(mfaRecoveryAlphabet))
	for len(out) < mfaRecoveryCodeLen {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("identity: 生成恢复码失败: %w", err)
		}
		if int(buf[0]) >= limit {
			continue
		}
		out = append(out, mfaRecoveryAlphabet[int(buf[0])%len(mfaRecoveryAlphabet)])
	}
	return string(out), nil
}

// normalizeBcryptHash 把 `$2a$` 归一为 `$2y$`（与 password.go 的口径一致）。
func normalizeBcryptHash(h string) string {
	if strings.HasPrefix(h, "$2a$") || strings.HasPrefix(h, "$2b$") {
		return "$2y$" + h[4:]
	}
	return h
}

// loginUADigest 是 UA 的归一化 sha256（小写、空白折叠、去首尾空白）。
//
// 与旧库 `hashLoginAsUserAgent` 逐字一致：挑战与代登录凭证共用同一口径，
// 一边存原始串一边存归一化串会让校验必然失败。空 UA 返回空串（表示「不绑定」）。
func loginUADigest(ua string) string {
	normalized := strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(ua))), " ")
	if normalized == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// uaDigestMatches 是 UA 摘要的常量时间比较。
//
// 语义：签发时没绑定 UA（digest 为空）时放行；绑定了就必须一致。
func uaDigestMatches(issued, current string) bool {
	if issued == "" {
		return true
	}
	if current == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(issued), []byte(current)) == 1
}

// newOpaqueToken 生成一个 256 bit 随机令牌（base64url 无填充，43 字符）。
func newOpaqueToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("identity: 生成随机令牌失败: %w", err)
	}
	return b64(raw), nil
}

// 审计动作标识（`domain.verb`，与 platform/audit 的 Action 约定一致）。
const (
	// ActionAdminMFAEnable 启用双因素。
	ActionAdminMFAEnable = "admin.auth.mfa.enable"
	// ActionAdminMFADisable 解绑双因素（削弱账号安全，必须有审计）。
	ActionAdminMFADisable = "admin.auth.mfa.disable"
	// ActionAdminLoginAsIssue 签发代登录凭证（由 identity 域调用）。
	ActionAdminLoginAsIssue = "admin.user.login_as.issue"
	// ActionClientLoginAsExchange 兑换代登录凭证。
	ActionClientLoginAsExchange = "client.login_as.exchange"
)
