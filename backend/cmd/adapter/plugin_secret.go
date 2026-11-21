// 插件凭据解析器：从 `platform_secrets` 读密文并解密。
//
// # 信封格式
//
// 与 `sms_admin_write.go` 的写入侧**逐字节一致**：Laravel `Crypt::encryptString`
// 的 AES-256-CBC + HMAC-SHA256 信封（Go 侧称 cw1，见
// `docs/tasks/secret-envelope-decision.md` 的裁决）。
//
// 复用 `LaravelCryptCipher` 而不是另写一套：`platform_secrets` 是**全平台
// 一张表**，若同表并存两种信封，解密侧就得按行猜格式——猜错的表现是
// 「某些凭据突然解不开」，极难定位。
//
// # 为什么单独一个文件
//
// 「哪些代码能碰密文」应当可审计：
//
//	grep -l "ciphertext" cmd/adapter/*.go
//
// 命中本文件与 `sms_admin_write.go` 两个，都是明确的「凭据读写」边界。
// 其它适配器只做 `EXISTS` 判定（不选列），从 SQL 层面杜绝泄露。
package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/plugincall"
)

// PluginSecretRepo 实现 plugincall.SecretResolver。
//
// 从 `platform_secrets` 读 `owner_kind='plugin'` 的凭据并解密。
type PluginSecretRepo struct {
	db     *sql.DB
	cipher *LaravelCryptCipher
}

// NewPluginSecretRepo 构造。
//
// 两个依赖都必填：
//   - `db` 为 nil 时无法查库；
//   - `cipher` 为 nil 时无法解密（**不能**退化成「返回密文原文」——
//     那会让插件收到一串 base64 当 API key，表现为「认证失败」，
//     而真正原因是装配缺失）。
func NewPluginSecretRepo(db *sql.DB, cipher *LaravelCryptCipher) (*PluginSecretRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（插件凭据无处读取）")
	}
	if cipher == nil {
		return nil, errors.New("adapter: SecretCipher 不能为 nil（插件凭据必须解密后使用）")
	}
	return &PluginSecretRepo{db: db, cipher: cipher}, nil
}

var _ plugincall.SecretResolver = (*PluginSecretRepo)(nil)

// pluginCredentialSecretName 是 `platform_secrets.secret_name` 的取值。
//
// 与 `sms_admin_write.go` 的 `smsChannelCredentialsSecretName` 同一命名约定：
// 一个 owner 可以有多个具名密钥，插件凭据固定用 `credentials`。
const pluginCredentialSecretName = "credentials"

// Resolve 返回插件的凭据明文。
//
// 语义：
//   - 找不到记录 → 返回空串 + nil（**无凭据要求**的插件是合法的）；
//   - 找到但解密失败 → 返回 ErrCredentialUnavailable（配置/密钥问题）；
//   - 查到多条 → 用最新的（`version` 最大）。
//
// # 为什么「找不到」不报错
//
// 有些插件（如同一内网的只读查询接口）不需要凭据。把它当成错误会让
// 这类插件永远不可用。真正的区分点是「配置里有没有要求凭据」——
// 那由 `PluginConfig` 决定，不由本函数猜。
func (r *PluginSecretRepo) Resolve(ctx context.Context, pluginID uint64) (string, error) {
	if r == nil || r.db == nil || r.cipher == nil {
		return "", errors.New("adapter: 插件凭据仓储未初始化")
	}
	if pluginID == 0 {
		return "", errors.New("adapter: pluginID 不能为 0")
	}

	const q = `
SELECT ciphertext
FROM platform_secrets
WHERE owner_kind = 'plugin' AND owner_id = ? AND secret_name = ?
ORDER BY version DESC
LIMIT 1`

	var raw []byte
	err := r.db.QueryRowContext(ctx, q, pluginID, pluginCredentialSecretName).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil // 无凭据要求
		}
		return "", fmt.Errorf("adapter: 读取插件凭据失败: %w", err)
	}
	if len(raw) == 0 {
		// 列约束保证非空，走到这里是数据损坏。
		return "", fmt.Errorf("%w: 插件 %d 的凭据密文为空", plugincall.ErrCredentialUnavailable, pluginID)
	}

	plain, derr := r.cipher.Decrypt(string(raw))
	if derr != nil {
		// **不把 derr 原文包进错误**：它可能含信封结构细节。
		return "", fmt.Errorf("%w: 插件 %d 凭据解密失败", plugincall.ErrCredentialUnavailable, pluginID)
	}
	return plain, nil
}
