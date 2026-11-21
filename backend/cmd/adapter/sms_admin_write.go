package adapter

// sms 域 admin 写状态机的**通道凭据**适配器。
//
// # 对应关系
//
//	SmsChannelSecretRepo       → sms.ChannelSecretRepository
//	LaravelCredentialSealer    → sms.CredentialCipher
//
// 为什么与 `sms_write.go` 分开：那边是「通道/路由/包/账户」的业务表读写，
// 这里写的是**跨域共用的 `platform_secrets`**。分开后「哪些代码能碰密文」
// 在文件维度上可审计——`grep platform_secrets cmd/adapter/sms*` 只会命中本文件。
//
// # 凭据的三种语义（与领域侧一致）
//
//	缺省           → 仓储方法根本不被调用
//	{}（空对象）    → DeleteChannelCredentials（幂等）
//	非空对象        → UpsertChannelCredentials（整体覆盖，version+1）
//
// # 为什么没有「读凭据」
//
// 本域任何 HTTP 路径都不需要解出明文（响应只回 `secrets_configured`），
// 发送链路由上游驱动自行读取。**不实现读方法，就没有误用的读方法。**
//
// # 信封格式
//
// 与 `LaravelCryptCipher`（`identity_apikey_admin.go`）**逐字节相同**：
// Laravel `Crypt::encryptString` 的 AES-256-CBC + HMAC-SHA256 信封。
// 复用同一实现而非另写一套的理由：`platform_secrets` 是全平台一张表，
// 若同一张表里并存两种信封，解密侧就必须按行猜格式，而猜错的表现是
// 「某些凭据突然解不开」——极难定位。
//
// `key_id` 写 `laravel-crypt`：本实现只有一个密钥来源（`APP_KEY`），
// 没有 keyring 的密钥标识概念。写一个**诚实的常量**而不是编造指纹：
// 轮换普查时，「这一行用哪种信封」是可回答的，「用哪把具体密钥」
// 由 APP_KEY 的轮换记录回答（不在本域职责内）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/sms"
)

// smsChannelSecretOwnerKind 是 `platform_secrets.owner_kind` 中通道凭据的取值。
//
// 迁移 000042 已按此值写入注释与 EXISTS 判定，三处必须一致
// （`db/queries/sms/sms_write.sql`、`db/queries/sms/admin_read.sql`、本文件）。
const smsChannelSecretOwnerKind = "sms_channel"

// smsChannelCredentialsSecretName 是 `platform_secrets.secret_name` 的取值。
const smsChannelCredentialsSecretName = "credentials"

// errSmsChannelSecretRepoNotReady 是零值适配器被调用时的错误。
var errSmsChannelSecretRepoNotReady = errors.New(
	"adapter: sms 通道凭据仓储未初始化（请用 NewSmsChannelSecretRepo 构造）")

// SmsChannelSecretRepo 实现 sms.ChannelSecretRepository。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 `NewSmsChannelSecretRepo` 构造。
type SmsChannelSecretRepo struct {
	db *sql.DB
}

// NewSmsChannelSecretRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewSmsChannelSecretRepo(db *sql.DB) (*SmsChannelSecretRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsChannelSecretRepo）")
	}
	return &SmsChannelSecretRepo{db: db}, nil
}

var _ sms.ChannelSecretRepository = (*SmsChannelSecretRepo)(nil)

// ready 报告适配器是否已构造。
func (r *SmsChannelSecretRepo) ready() error {
	if r == nil || r.db == nil {
		return errSmsChannelSecretRepoNotReady
	}
	return nil
}

// smsChannelSecretScope 拼 `platform_secrets.scope`。
//
// 形如 `sms.channel.900.credentials`。**必须与 owner_kind/owner_id/secret_name
// 表达同一事实**：唯一键是 `(scope, owner_kind, owner_id, secret_name)`，
// 若 scope 与其余三列不一致，同一通道会出现两行（一行按 scope 查到、
// 一行按 owner 查到），而 EXISTS 判定与覆盖写会各看一行——表现为
// 「明明配了却显示未配置」。
func smsChannelSecretScope(channelID uint64) string {
	return fmt.Sprintf("sms.channel.%d.%s", channelID, smsChannelCredentialsSecretName)
}

// UpsertChannelCredentials 覆盖写通道凭据。
//
// 唯一键命中时 `version = version + 1`：版本号是「这行被改过几次」的
// 唯一凭据，轮换与排障都靠它判断「当前密文是不是我以为的那一次写入」。
// `configured_at` 同步刷新——它回答「这份凭据什么时候配的」。
func (r *SmsChannelSecretRepo) UpsertChannelCredentials(
	ctx context.Context, channelID uint64,
	ciphertext []byte, keyID string, at time.Time, actorID uint64,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if channelID == 0 {
		return errors.New("adapter: 通道 ID 不能为 0")
	}
	if len(ciphertext) == 0 {
		// 库有 CHECK（OCTET_LENGTH >= 40），但在这里拦能给出更准确的错误源。
		return errors.New("adapter: 通道凭据密文不能为空")
	}
	const query = `INSERT INTO platform_secrets (
  scope, owner_kind, owner_id, secret_name,
  ciphertext, key_id, version, configured_at, configured_by
) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?)
ON DUPLICATE KEY UPDATE
  ciphertext = VALUES(ciphertext),
  key_id = VALUES(key_id),
  version = version + 1,
  configured_at = VALUES(configured_at),
  configured_by = VALUES(configured_by)`
	_, err := r.db.ExecContext(ctx, query,
		smsChannelSecretScope(channelID), smsChannelSecretOwnerKind, channelID,
		smsChannelCredentialsSecretName, ciphertext, keyID, at, smsNullUint64(actorID))
	if err != nil {
		return fmt.Errorf("adapter: 写入通道凭据失败: %w", err)
	}
	return nil
}

// DeleteChannelCredentials 删除通道凭据。
//
// 幂等：无行不算错。「清除一份本来就不存在的凭据」与「清除成功」对
// 调用方是同一件事，把它判成 404 只会让前端为「首次配置时先清空」
// 这种正常流程写特判。
func (r *SmsChannelSecretRepo) DeleteChannelCredentials(ctx context.Context, channelID uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	if channelID == 0 {
		return errors.New("adapter: 通道 ID 不能为 0")
	}
	const query = `DELETE FROM platform_secrets
WHERE owner_kind = ? AND owner_id = ? AND secret_name = ?`
	if _, err := r.db.ExecContext(ctx, query,
		smsChannelSecretOwnerKind, channelID, smsChannelCredentialsSecretName); err != nil {
		return fmt.Errorf("adapter: 删除通道凭据失败: %w", err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 凭据加密
// ─────────────────────────────────────────────────────────────

// smsChannelCredentialKeyID 写进 `platform_secrets.key_id`。
//
// 本实现复用 Laravel `Crypt::encryptString` 信封（见 `LaravelCryptCipher`），
// 它没有 keyring 的「密钥标识」概念——只有一把 `APP_KEY`。
// 因此这里写的是**信封类型**而不是密钥指纹：诚实的常量胜过编造的标识。
// 将来接 cw1 keyring 时，这个值应当由信封自身携带（迁移 000030 的注释要求
// 「冗余自信封」），届时改这里即可，落库列不需要变更。
const smsChannelCredentialKeyID = "laravel-crypt"

// smsCredentialSealer 实现 sms.CredentialCipher。
//
// 复用 `LaravelCryptCipher` 而不是另写一套 AES-CBC：
// `platform_secrets` 是全平台一张表，同一张表里并存两种信封会让解密侧
// 必须按行猜格式，而猜错的表现是「某些凭据突然解不开」——极难定位。
type smsCredentialSealer struct {
	cipher *LaravelCryptCipher
}

// NewSmsCredentialSealer 从 `APP_KEY` 构造通道凭据的加密能力。
//
// fail-closed：`APP_KEY` 缺失/非法时拒绝构造，由装配层决定是否降级为
// 「不提供凭据能力」（领域侧对 nil 的处理见 `WriteDeps` 的注释）。
func NewSmsCredentialSealer(appKey string) (sms.CredentialCipher, error) {
	cipher, err := NewLaravelCryptCipher(appKey)
	if err != nil {
		return nil, fmt.Errorf("adapter: 构造 sms 通道凭据加密器失败: %w", err)
	}
	return &smsCredentialSealer{cipher: cipher}, nil
}

var _ sms.CredentialCipher = (*smsCredentialSealer)(nil)

// SealChannelCredentials 加密通道凭据明文。
//
// 明文是服务层序列化好的 JSON（键序由 `encoding/json` 决定）。
// 加密后明文**不再被本函数引用**，也不进错误信息。
func (s *smsCredentialSealer) SealChannelCredentials(plaintext []byte) ([]byte, string, error) {
	if s == nil || s.cipher == nil {
		return nil, "", errors.New("adapter: sms 通道凭据加密器未初始化")
	}
	envelope, err := s.cipher.Encrypt(string(plaintext))
	if err != nil {
		// 包一层但不带明文：`err` 来自 AES/MAC 实现，不含凭据内容。
		return nil, "", fmt.Errorf("adapter: 加密通道凭据失败: %w", err)
	}
	if envelope == "" {
		return nil, "", errors.New("adapter: 加密通道凭据返回空信封")
	}
	return []byte(envelope), smsChannelCredentialKeyID, nil
}
