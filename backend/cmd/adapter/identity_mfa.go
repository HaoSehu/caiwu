// identity_mfa.go —— identity 域的 MFA 与代登录持久化适配器。
//
// # 对应关系
//
//	identity.MFARepository           MFA 三列的读写与恢复码的一次性消费
//	identity.MFASetupStore           绑定草稿（Redis，TTL 600s）
//	identity.MFALoginChallengeStore  登录挑战（Redis，一次性，TTL 300s）
//	identity.LoginAsCodeStore        代登录兑换码（Redis，一次性，TTL 120s）
//	identity.LoginAsUserReader       目标会员只读（复用 IdentityUserRepo）
//	identity.LoginAsAuditor          代登录审计（platform_activity_logs）
//
// # 为什么 MFA 表操作手写 SQL 而不是走 sqlc
//
// 本批次硬约束禁止改 `db/queries` 与 `db/gen`（BATCH-PLAN.md 的共享文件规则）。
// 与 identity.go 的先例一致：手写参数化 SQL，列清单与 `identityAdminColumns`
// **逐字一致**，并靠 sqlmock 单测钉住「SQL 文本 + 参数顺序 + 扫描目标」。
// 协调者收口时若把这几条移进 db/queries，本文件的 SQL 常量可直接删掉。
//
// # 恢复码的并发取舍（照抄旧库 consumeRecoveryCode）
//
// 恢复码是整数组覆盖写。同一个恢复码并发提交两次时，两个请求都可能读到同一份
// 旧数组、都比对通过、都写回「删掉这一条」的结果，于是同一恢复码被用掉两次；
// 若其中一次还带着别的并发消费，后写者会把对方删掉的恢复码重新写回来。
// 因此必须**事务 + `SELECT ... FOR UPDATE` + 锁内重读数组**，把
// 「读数组 → 比对 → 写回」串行化。
//
// # Redis 键
//
//   - `caiwu:auth:admin_mfa_setup:{adminID}`      绑定草稿，600s
//   - `caiwu:auth:admin_mfa_challenge:{sha256}`   登录挑战，300s
//   - `caiwu:auth:admin_login_as:{sha256}`        代登录兑换码，120s
//
// 键里放摘要而不是明文令牌：令牌是客户端可控的任意字符串，直接拼键会制造大键，
// 并在键列表里泄露凭证原文（与 openapi nonce 的既有口径一致）。
//
// # fail-closed
//
// Redis 故障一律返回 error（由 handler 转 5xx）。**绝不**做以下任何一种：
//   - 当作「没有草稿/挑战」继续（那会让绑定静默失败、挑战静默失效）
//   - 降级到进程内 map（多实例下挑战只能在签发它的实例上兑换）
package adapter

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/platform/audit"
)

// MFA 与代登录的存储 TTL（与 identity 域的常量逐字一致）。
//
// 在适配器里再写一份而不是从域包导出：TTL 是**存储侧**的语义（键什么时候消失），
// 而域包导出的常量是「业务承诺的有效期」。两者当前相同，但改动动机不同：
// 存储侧可能为了排查把 TTL 临时调长，业务承诺不能跟着变。
const (
	mfaSetupTTL     = 600 * time.Second
	mfaChallengeTTL = 300 * time.Second
	loginAsCodeTTL  = 120 * time.Second
)

// Redis 键前缀（见文件头的「Redis 键」）。
const (
	mfaSetupKeyPrefix     = "caiwu:auth:admin_mfa_setup:"
	mfaChallengeKeyPrefix = "caiwu:auth:admin_mfa_challenge:"
	loginAsCodeKeyPrefix  = "caiwu:auth:admin_login_as:"
)

// activityLogModule 是 MFA / 代登录写入 platform_activity_logs 的 module 值。
const activityLogModule = "identity"

// ─────────────────────────────────────────────────────────────────────────
// MFA 三列（MySQL）
// ─────────────────────────────────────────────────────────────────────────

// IdentityMFARepo 实现 identity.MFARepository。
type IdentityMFARepo struct {
	identityBase
}

// NewIdentityMFARepo 构造适配器；nil DB 直接拒绝。
func NewIdentityMFARepo(db *sql.DB) (*IdentityMFARepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityMFARepo{identityBase: base}, nil
}

var (
	_ identity.MFARepository = (*IdentityMFARepo)(nil)
	// 代登录审计共用同一个 DB 句柄；单独类型会让装配层多一次构造。
	_ identity.LoginAsAuditor = (*IdentityMFARepo)(nil)
)

// MFA 三列的读写语句。
const (
	// identityGetMFAStateSQL 读三列。管理员表无 deleted_at（硬删），不要加软删条件。
	identityGetMFAStateSQL = `SELECT mfa_secret_encrypted, mfa_enabled_at, mfa_recovery_codes
FROM identity_admin_users
WHERE id = ?`

	// identitySaveMFAEnrollmentSQL 以 `mfa_enabled_at IS NULL` 为 CAS 条件。
	//
	// CAS 的理由：两次并发 enable（同一管理员开了两个标签页）都读到了「未启用」，
	// 若不用 CAS，后写者会覆盖前者的密钥与恢复码——管理员手上那份恢复码就失效了。
	identitySaveMFAEnrollmentSQL = `UPDATE identity_admin_users
SET mfa_secret_encrypted = ?, mfa_enabled_at = ?, mfa_recovery_codes = ?, updated_at = ?
WHERE id = ? AND mfa_enabled_at IS NULL`

	// identityClearMFASQL 以 `mfa_enabled_at IS NOT NULL` 为条件（幂等解绑）。
	identityClearMFASQL = `UPDATE identity_admin_users
SET mfa_secret_encrypted = NULL, mfa_enabled_at = NULL, mfa_recovery_codes = NULL, updated_at = ?
WHERE id = ? AND mfa_enabled_at IS NOT NULL`

	// identityLockMFAStateSQL 是恢复码消费的行锁读（**必须在事务内**）。
	identityLockMFAStateSQL = `SELECT mfa_recovery_codes
FROM identity_admin_users
WHERE id = ?
FOR UPDATE`

	// identityUpdateRecoveryCodesSQL 只在消费命中时写回剩余数组。
	identityUpdateRecoveryCodesSQL = `UPDATE identity_admin_users
SET mfa_recovery_codes = ?, updated_at = ?
WHERE id = ?`
)

// GetMFAState 读 MFA 三列。
//
// `mfa_recovery_codes` 是 JSON 数组：NULL 与 `[]` 都视为「没有恢复码」；
// 非数组或含非字符串元素**报错**（fail-closed）——静默当成空数组会让
// 「管理员手里那份恢复码」在数据损坏后失去解释，而这正是逃生通道。
func (r *IdentityMFARepo) GetMFAState(ctx context.Context, adminID uint64) (*identity.AdminMFAState, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	if adminID == 0 {
		return nil, errors.New("adapter: 管理员 ID 不能为 0")
	}
	var (
		secret       sql.NullString
		enabledAt    sql.NullTime
		recoveryJSON []byte
	)
	if err := ex.QueryRowContext(ctx, identityGetMFAStateSQL, adminID).
		Scan(&secret, &enabledAt, &recoveryJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrAdminNotFound
		}
		return nil, fmt.Errorf("adapter: 读取 MFA 状态失败: %w", err)
	}
	hashes, err := decodeRecoveryHashes(recoveryJSON)
	if err != nil {
		return nil, err
	}
	st := &identity.AdminMFAState{
		AdminID:            adminID,
		RecoveryCodeHashes: hashes,
	}
	if secret.Valid && secret.String != "" {
		s := secret.String
		st.SecretCiphertext = &s
	}
	if enabledAt.Valid {
		t := enabledAt.Time
		st.EnabledAt = &t
	}
	return st, nil
}

// SaveMFAEnrollment 写入绑定结果（CAS：mfa_enabled_at IS NULL）。
func (r *IdentityMFARepo) SaveMFAEnrollment(ctx context.Context, adminID uint64,
	secretCiphertext string, enabledAt time.Time, recoveryHashes []string, updatedAt time.Time) (int64, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	if adminID == 0 {
		return 0, errors.New("adapter: 管理员 ID 不能为 0")
	}
	if secretCiphertext == "" {
		// 空密文写进去等于「启用了但没有密钥」——下一个登录会永久失败。
		return 0, errors.New("adapter: TOTP 密文不能为空")
	}
	raw, err := encodeRecoveryHashes(recoveryHashes)
	if err != nil {
		return 0, err
	}
	res, err := ex.ExecContext(ctx, identitySaveMFAEnrollmentSQL,
		secretCiphertext, enabledAt.UTC(), raw, updatedAt.UTC(), adminID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 写入 MFA 绑定失败: %w", err)
	}
	return affectedRows(res)
}

// ClearMFA 清空三列。
func (r *IdentityMFARepo) ClearMFA(ctx context.Context, adminID uint64, updatedAt time.Time) (int64, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	if adminID == 0 {
		return 0, errors.New("adapter: 管理员 ID 不能为 0")
	}
	res, err := ex.ExecContext(ctx, identityClearMFASQL, updatedAt.UTC(), adminID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 清除 MFA 绑定失败: %w", err)
	}
	return affectedRows(res)
}

// ConsumeRecoveryCode 在事务 + 行锁里消费一条恢复码。
//
// `consume` 收到的是**锁内重读**的最新数组：调用方手里的旧快照可能已经过期
// （同一恢复码刚被别的请求消费掉）。只有 consume 返回 matched=true 时才写库，
// 写回的也是 consume 给出的剩余数组——这两条一起保证「同一码只能被消费一次」。
func (r *IdentityMFARepo) ConsumeRecoveryCode(ctx context.Context, adminID uint64,
	consume func(hashes []string) (remaining []string, matched bool)) (bool, error) {
	if r == nil || r.db == nil {
		return false, errIdentityRepoNil
	}
	if adminID == 0 {
		return false, errors.New("adapter: 管理员 ID 不能为 0")
	}
	if consume == nil {
		return false, errors.New("adapter: ConsumeRecoveryCode 的回调不能为 nil")
	}
	// 已有事务作用域时直接加入（调用方可能在更大的事务里）。
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return false, errIdentityScopeTxNil
		}
		return r.consumeInTx(ctx, s.tx, adminID, consume)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("adapter: 开启恢复码事务失败: %w", err)
	}
	txCtx := withTxScope(ctx, &txScope{tx: tx, q: dbgen.New(tx)})
	matched, err := r.consumeInTx(txCtx, tx, adminID, consume)
	if err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			return false, errors.Join(err, fmt.Errorf("adapter: 回滚恢复码事务失败: %w", rbErr))
		}
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("adapter: 提交恢复码事务失败: %w", err)
	}
	return matched, nil
}

// consumeInTx 是 ConsumeRecoveryCode 的事务内实现。
func (r *IdentityMFARepo) consumeInTx(ctx context.Context, tx *sql.Tx, adminID uint64,
	consume func([]string) ([]string, bool)) (bool, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, identityLockMFAStateSQL, adminID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, identity.ErrAdminNotFound
		}
		return false, fmt.Errorf("adapter: 锁定 MFA 状态失败: %w", err)
	}
	hashes, err := decodeRecoveryHashes(raw)
	if err != nil {
		return false, err
	}
	remaining, matched := consume(hashes)
	if !matched {
		return false, nil
	}
	encoded, err := encodeRecoveryHashes(remaining)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, identityUpdateRecoveryCodesSQL,
		encoded, time.Now().UTC(), adminID); err != nil {
		return false, fmt.Errorf("adapter: 写回剩余恢复码失败: %w", err)
	}
	return true, nil
}

// ── 恢复码 JSON 编解码 ───────────────────────────────────────────────────

// decodeRecoveryHashes 解码 `mfa_recovery_codes` JSON 列。
//
// NULL / 空字节 / `null` / `[]` 都返回空切片（nil）——三种形态在业务上都表示
// 「没有恢复码」；非数组或含非字符串元素报错（见 GetMFAState 的注释）。
func decodeRecoveryHashes(raw []byte) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		// 兼容 `null`：json.Unmarshal 到 []string 时 `null` 会得到 nil 且不报错。
		return nil, fmt.Errorf("adapter: mfa_recovery_codes 不是字符串数组: %w", err)
	}
	return out, nil
}

// encodeRecoveryHashes 编码为 `*json.RawMessage`（与 dbgen 的列类型一致）。
func encodeRecoveryHashes(hashes []string) (*json.RawMessage, error) {
	if hashes == nil {
		hashes = []string{}
	}
	raw, err := json.Marshal(hashes)
	if err != nil {
		return nil, fmt.Errorf("adapter: 编码恢复码数组失败: %w", err)
	}
	msg := json.RawMessage(raw)
	return &msg, nil
}

// affectedRows 取 Exec 的受影响行数。
func affectedRows(res sql.Result) (int64, error) {
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取受影响行数失败: %w", err)
	}
	return n, nil
}

// ─────────────────────────────────────────────────────────────────────────
// 代登录审计（platform_activity_logs）
// ─────────────────────────────────────────────────────────────────────────

// RecordLoginAs 写一条代登录审计。
//
// `actor_type` 白名单与表 CHECK 一致（admin/client/system/sub_account）。
// description 过 `audit.Redact`：审计一旦落库就改不回来。
func (r *IdentityMFARepo) RecordLoginAs(ctx context.Context, ev *identity.LoginAsAuditEvent) error {
	if r == nil || r.db == nil {
		return errIdentityRepoNil
	}
	if ev == nil {
		return errors.New("adapter: 代登录审计事件不能为 nil")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return err
	}
	actorType := ev.ActorType
	switch actorType {
	case audit.ActorAdmin, audit.ActorClient:
	default:
		return fmt.Errorf("adapter: 代登录审计的 actor_type 非法：%q", actorType)
	}
	actorID, idErr := parseUint64OrZero(ev.ActorID)
	if idErr != nil {
		return idErr
	}
	at := ev.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	_, err = q.InsertPlatformActivityLog(ctx, dbgen.InsertPlatformActivityLogParams{
		ActorType:   actorType,
		ActorID:     sql.NullInt64{Int64: int64(actorID), Valid: actorID > 0},
		ActorName:   "",
		Module:      activityLogModule,
		Action:      identityTruncate(ev.Action, 100),
		Description: audit.Redact(ev.Detail),
		SubjectType: sql.NullString{String: "client_user", Valid: true},
		SubjectID:   sql.NullInt64{Int64: int64(ev.TargetUserID), Valid: ev.TargetUserID > 0},
		Context:     nil,
		CreatedAt:   at.UTC(),
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入代登录审计失败: %w", err)
	}
	return nil
}

// parseUint64OrZero 把十进制字符串解析为 uint64；空串返回 0。
//
// 非数字输入报错而不是静默归零：审计里的 actor_id 写错会让「谁操作的」
// 永久无法回答，而这是 append-only 表。
func parseUint64OrZero(s string) (uint64, error) {
	if s == "" {
		return 0, nil
	}
	var v uint64
	if _, err := fmt.Sscanf(s, "%d", &v); err != nil {
		return 0, fmt.Errorf("adapter: 审计 actor_id 不是十进制数字: %q", s)
	}
	return v, nil
}

// ─────────────────────────────────────────────────────────────────────────
// Redis：绑定草稿 / 登录挑战 / 代登录兑换码
// ─────────────────────────────────────────────────────────────────────────

// IdentityMFAStore 实现三个 Redis 侧契约。
//
// 合成一个类型而不是拆三个：依赖完全相同（一个 `*redis.Client`），
// 拆开只会让装配层多两次 nil 判断（同 NotificationNoticeRepo 的理由）。
type IdentityMFAStore struct {
	c *redis.Client
}

// NewIdentityMFAStore 构造；nil 客户端直接拒绝（fail-closed）。
func NewIdentityMFAStore(c *redis.Client) (*IdentityMFAStore, error) {
	if c == nil {
		return nil, errors.New("adapter: Redis 客户端不能为 nil（MFA 草稿与挑战无处存放）")
	}
	return &IdentityMFAStore{c: c}, nil
}

var (
	_ identity.MFASetupStore          = (*IdentityMFAStore)(nil)
	_ identity.MFALoginChallengeStore = (*IdentityMFAStore)(nil)
	_ identity.LoginAsCodeStore       = (*IdentityMFAStore)(nil)
)

// ready 报告适配器是否可用。
func (s *IdentityMFAStore) ready() error {
	if s == nil || s.c == nil {
		return errors.New("adapter: MFA Redis 存储未初始化（请用 NewIdentityMFAStore 构造）")
	}
	return nil
}

// PutSetupSecret 写绑定草稿（覆盖写，TTL 600s）。
func (s *IdentityMFAStore) PutSetupSecret(ctx context.Context, adminID uint64, secret string, issuedAt time.Time) error {
	if err := s.ready(); err != nil {
		return err
	}
	if adminID == 0 {
		return errors.New("adapter: 管理员 ID 不能为 0")
	}
	if secret == "" {
		return errors.New("adapter: 绑定草稿的密钥不能为空")
	}
	payload, err := json.Marshal(map[string]string{
		"secret":    secret,
		"issued_at": issuedAt.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return fmt.Errorf("adapter: 编码绑定草稿失败: %w", err)
	}
	key := mfaSetupKeyPrefix + fmt.Sprintf("%d", adminID)
	if err := s.c.Set(ctx, key, payload, mfaSetupTTL).Err(); err != nil {
		return fmt.Errorf("adapter: 保存绑定草稿失败: %w", err)
	}
	return nil
}

// GetSetupSecret 读绑定草稿；不存在返回 ("", false, nil)。
func (s *IdentityMFAStore) GetSetupSecret(ctx context.Context, adminID uint64) (string, bool, error) {
	if err := s.ready(); err != nil {
		return "", false, err
	}
	if adminID == 0 {
		return "", false, errors.New("adapter: 管理员 ID 不能为 0")
	}
	raw, err := s.c.Get(ctx, mfaSetupKeyPrefix+fmt.Sprintf("%d", adminID)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("adapter: 读取绑定草稿失败: %w", err)
	}
	var payload struct {
		Secret string `json:"secret"`
	}
	if uerr := json.Unmarshal([]byte(raw), &payload); uerr != nil {
		return "", false, fmt.Errorf("adapter: 绑定草稿格式损坏: %w", uerr)
	}
	if payload.Secret == "" {
		return "", false, nil
	}
	return payload.Secret, true, nil
}

// DeleteSetupSecret 删除绑定草稿（不存在不报错）。
func (s *IdentityMFAStore) DeleteSetupSecret(ctx context.Context, adminID uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if adminID == 0 {
		return errors.New("adapter: 管理员 ID 不能为 0")
	}
	if err := s.c.Del(ctx, mfaSetupKeyPrefix+fmt.Sprintf("%d", adminID)).Err(); err != nil {
		return fmt.Errorf("adapter: 删除绑定草稿失败: %w", err)
	}
	return nil
}

// PutChallenge 写登录挑战（TTL 300s）。
func (s *IdentityMFAStore) PutChallenge(ctx context.Context, token string, ch *identity.MFALoginChallenge) error {
	if err := s.ready(); err != nil {
		return err
	}
	if token == "" {
		return errors.New("adapter: 挑战令牌不能为空")
	}
	if ch == nil {
		return errors.New("adapter: 挑战载荷不能为 nil")
	}
	raw, err := json.Marshal(ch)
	if err != nil {
		return fmt.Errorf("adapter: 编码登录挑战失败: %w", err)
	}
	key := mfaChallengeKeyPrefix + sha256Hex(token)
	if err := s.c.Set(ctx, key, raw, mfaChallengeTTL).Err(); err != nil {
		return fmt.Errorf("adapter: 保存登录挑战失败: %w", err)
	}
	return nil
}

// TakeChallenge 原子取出并删除挑战（GETDEL）。
//
// **必须是单命令**：先 GET 再 DEL 会让两个并发请求同时读到同一挑战，
// 一次性语义失效（与 openapi nonce 的 SETNX 同一理由）。
func (s *IdentityMFAStore) TakeChallenge(ctx context.Context, token string) (*identity.MFALoginChallenge, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("adapter: 挑战令牌不能为空")
	}
	raw, err := s.c.GetDel(ctx, mfaChallengeKeyPrefix+sha256Hex(token)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 消费登录挑战失败: %w", err)
	}
	var ch identity.MFALoginChallenge
	if uerr := json.Unmarshal([]byte(raw), &ch); uerr != nil {
		return nil, fmt.Errorf("adapter: 登录挑战格式损坏: %w", uerr)
	}
	if ch.AdminID == 0 {
		return nil, errors.New("adapter: 登录挑战缺少管理员 ID")
	}
	return &ch, nil
}

// PutCode 写代登录兑换码（键是码的 sha256，TTL 120s）。
func (s *IdentityMFAStore) PutCode(ctx context.Context, codeDigest string, payload *identity.LoginAsCodePayload) error {
	if err := s.ready(); err != nil {
		return err
	}
	if codeDigest == "" {
		return errors.New("adapter: 兑换码摘要不能为空")
	}
	if payload == nil {
		return errors.New("adapter: 兑换码载荷不能为 nil")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("adapter: 编码兑换码载荷失败: %w", err)
	}
	if err := s.c.Set(ctx, loginAsCodeKeyPrefix+codeDigest, raw, loginAsCodeTTL).Err(); err != nil {
		return fmt.Errorf("adapter: 保存兑换码失败: %w", err)
	}
	return nil
}

// TakeCode 原子取出并删除兑换码。
func (s *IdentityMFAStore) TakeCode(ctx context.Context, codeDigest string) (*identity.LoginAsCodePayload, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if codeDigest == "" {
		return nil, errors.New("adapter: 兑换码摘要不能为空")
	}
	raw, err := s.c.GetDel(ctx, loginAsCodeKeyPrefix+codeDigest).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 消费兑换码失败: %w", err)
	}
	var payload identity.LoginAsCodePayload
	if uerr := json.Unmarshal([]byte(raw), &payload); uerr != nil {
		return nil, fmt.Errorf("adapter: 兑换码载荷格式损坏: %w", uerr)
	}
	if payload.UserID == 0 {
		return nil, errors.New("adapter: 兑换码载荷缺少会员 ID")
	}
	return &payload, nil
}

// ─────────────────────────────────────────────────────────────────────────
// 代登录目标地址
// ─────────────────────────────────────────────────────────────────────────

// StaticConsoleURL 实现 identity.ConsoleURLProvider（装配层用配置构造）。
//
// 校验口径对齐旧库 `normalizeConfiguredUrl`：只接受 http/https 的**根地址**
// （无 userinfo / query / fragment / 路径），否则视为未配置。
//
// 为什么必须在装配期校验而不是签发时拼串：`CLIENT_CONSOLE_URL=https://x.com/app`
// 拼出来的 `/client/login-as` 会指向一个不存在的页面，而管理端弹窗只会
// 「打开了但一直转圈」——故障现场离配置项很远。
type StaticConsoleURL struct {
	// Base 是已校验的根地址（空串表示未配置）。
	Base string
}

// NewStaticConsoleURL 校验并构造。
//
// 未配置（空串）**不是错误**：代登录端点会因此拒绝签发（500 + 明确说明），
// 这与「配置写错了」不同——前者是「本部署不提供代登录」的合法状态。
func NewStaticConsoleURL(raw string) (*StaticConsoleURL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return &StaticConsoleURL{}, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("adapter: CLIENT_CONSOLE_URL 不是合法 URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("adapter: CLIENT_CONSOLE_URL 必须是 http(s)，实际 %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("adapter: CLIENT_CONSOLE_URL 缺少主机名")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("adapter: CLIENT_CONSOLE_URL 必须是根地址（不得带账号信息/路径/查询串/片段）")
	}
	return &StaticConsoleURL{Base: strings.TrimRight(trimmed, "/")}, nil
}

// ClientConsoleURL 实现 identity.ConsoleURLProvider。
func (s *StaticConsoleURL) ClientConsoleURL() string {
	if s == nil {
		return ""
	}
	return s.Base
}

// 编译期断言：加密器与会员读取同时满足 MFA 与代登录的契约。
var (
	_ identity.MFAEncryptor       = (*LaravelCryptCipher)(nil)
	_ identity.LoginAsUserReader  = (*IdentityUserRepo)(nil)
	_ identity.ConsoleURLProvider = (*StaticConsoleURL)(nil)
)

// sha256Hex 返回十六进制小写的 sha256（键里只放摘要，不放原文）。
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
