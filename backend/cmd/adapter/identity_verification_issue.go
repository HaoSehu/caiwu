// 验证码的**发码**适配器：生成 → 作废旧码 → 写挑战行 → 投递。
//
// # 为什么需要它
//
// 校验端（`IdentityAuthExtraRepo.Verify`）与挑战表都早就齐了，但**没有任何
// 代码写入挑战行**：`grep "INSERT INTO identity_verification_challenges"` 零命中。
// 于是 register / login-by-code / password-reset 这些端点在真实调用时
// 校验恒失败（库里查不到挑战），而这些端点此前在契约里还标着已实现。
//
// # 顺序：先落库，后投递
//
// 与短信测试发送同口径（见 internal/sms/test_send.go 的「先落库再发送」）：
// 先投递再落库的话，用户收到码但库里没有，校验必然失败，且无法对账。
// 反过来「落库成功、投递失败」时，码会过期自动失效，代价只是用户重发一次。
//
// # 投递失败要回滚挑战行吗
//
// **不回滚，但置为 expired**。理由：状态机里 expired 是合法终态，而删除行
// 会让「发过码」这件事在审计上消失。用户拿不到码，那条挑战也不会被误用
// （校验端只认 active）。
package adapter

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/identity"
)

// verificationCodeTTL 是验证码有效期。
//
// 与契约描述「验证码一次性有效（默认 5 分钟）」一致。取 5 分钟而不是更长：
// 有效期越长，截获窗口越长；而重发的成本对用户只是等一条短信。
const verificationCodeTTL = 5 * time.Minute

// verificationCodeDigits 是验证码位数。
//
// 6 位而非 4 位：配合 `verificationMaxAttempts = 5` 的失败上限，
// 暴力破解需要在 5 次内命中 1/10^6 —— 4 位（1/10^4）在发码量大的场景
// 仍偏薄。位数在这里固定，不随配置变化（变长会让「用户输入的码」含义不稳定）。
const verificationCodeDigits = 6

// VerificationChallengeRepo 负责挑战行的写入与作废。
//
// 只暴露发码需要的两条：写入新挑战、把同一目标的旧 active 置为 expired。
// 校验与消费在 `IdentityAuthExtraRepo` 里（两者共用同一张表但不共用代码路径）。
type VerificationChallengeRepo struct {
	db      *sql.DB
	secrets *identity.CodeSecrets
	clock   func() time.Time
}

// NewVerificationChallengeRepo 构造；依赖缺失即拒绝。
func NewVerificationChallengeRepo(db *sql.DB, secrets *identity.CodeSecrets) (*VerificationChallengeRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: DB 不能为 nil（验证码挑战写入）")
	}
	if secrets == nil || len(secrets.Key) == 0 {
		return nil, errors.New("adapter: identity.CodeSecrets 不能为空（验证码摘要需要密钥）")
	}
	return &VerificationChallengeRepo{db: db, secrets: secrets, clock: time.Now}, nil
}

// IssueChallenge 生成并写入一条挑战，返回**明文验证码**供调用方投递。
//
// 明文只在这里返回一次，不落库、不写日志（库里存的是 HMAC 摘要）。
func (r *VerificationChallengeRepo) IssueChallenge(ctx context.Context,
	purpose, method, target, binding string) (string, error) {
	if r == nil || r.db == nil {
		return "", errors.New("adapter: VerificationChallengeRepo 未初始化")
	}
	code, err := generateNumericCode(verificationCodeDigits)
	if err != nil {
		return "", err
	}
	challengeID, err := randomHex(16)
	if err != nil {
		return "", err
	}
	now := r.clock().UTC()

	targetHash := identity.CodeDigest(r.secrets, purpose, method, target)
	if targetHash == "" {
		// 密钥不可用（装配漂移）：直接失败而不是写一条永远校验不过的行。
		return "", errors.New("adapter: 验证码密钥不可用，拒绝写入挑战")
	}
	bindingHash := identity.CodeDigest(r.secrets, binding)
	codeHash := identity.CodeDigest(r.secrets, challengeID, code)

	// 先作废旧码：发新码即旧码失效（更严格的窗口）。
	if _, err := r.db.ExecContext(ctx, invalidateChallengesSQL,
		purpose, method, targetHash); err != nil {
		return "", fmt.Errorf("adapter: 作废旧验证码失败: %w", err)
	}
	if _, err := r.db.ExecContext(ctx, insertChallengeSQL,
		challengeID, purpose, method, targetHash, bindingHash, codeHash,
		now.Add(verificationCodeTTL), now); err != nil {
		return "", fmt.Errorf("adapter: 写入验证码挑战失败: %w", err)
	}
	return code, nil
}

// ExpireChallenge 投递失败时把刚写入的挑战置为 expired。
//
// 用 (target_hash + purpose + method) 而非 challenge_id 定位：本函数在
// IssueChallenge 之后立即调用，此时该目标只有这一条 active 行（上一步已
// 作废旧码）。按这三列作废与 invalidateChallengesSQL 共用同一条件，
// 不必新增查询。
func (r *VerificationChallengeRepo) ExpireChallenge(ctx context.Context,
	purpose, method, target string) error {
	targetHash := identity.CodeDigest(r.secrets, purpose, method, target)
	if targetHash == "" {
		return errors.New("adapter: 验证码密钥不可用")
	}
	if _, err := r.db.ExecContext(ctx, invalidateChallengesSQL,
		purpose, method, targetHash); err != nil {
		return fmt.Errorf("adapter: 作废失败挑战失败: %w", err)
	}
	return nil
}

// ── SQL（与 db/queries/identity/auth_extra.sql 的两条 *_VerificationChallenge 对应）──

const insertChallengeSQL = `
INSERT INTO identity_verification_challenges (
  challenge_id, purpose, method, target_hash, binding_hash, code_hash,
  status, attempts, expires_at, created_at
) VALUES (?, ?, ?, ?, ?, ?, 'active', 0, ?, ?)`

const invalidateChallengesSQL = `
UPDATE identity_verification_challenges
SET status = 'expired'
WHERE purpose = ? AND method = ? AND target_hash = ? AND status = 'active'`

// generateNumericCode 生成等长的十进制验证码（crypto/rand）。
//
// **必须用 crypto/rand**：math/rand 的序列可被推导，等于验证码可被预测。
// 用取模会引入极轻微的偏差，但对 6 位码（10^6 量级）而言偏差不可利用；
// 若要完全均匀，可用拒绝采样——这里选简单且足够安全的取模。
func generateNumericCode(digits int) (string, error) {
	if digits <= 0 || digits > 12 {
		return "", errors.New("adapter: 验证码位数非法")
	}
	buf := make([]byte, digits)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("adapter: 生成验证码失败: %w", err)
	}
	out := make([]byte, digits)
	for i, b := range buf {
		out[i] = '0' + b%10
	}
	return string(out), nil
}

// randomHex 返回 n 字节的十六进制串。
func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("adapter: 生成随机标识失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
