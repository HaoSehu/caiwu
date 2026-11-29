package adapter

// identity 域 API 密钥的**写路径**适配器与加密能力。
//
// # 对应关系
//
//	IdentityAPIKeyAdminRepo → identity.APIKeyAdminRepository
//	LaravelCryptCipher      → identity.SecretCipher
//
// # 为什么加密实现放在 cmd/adapter
//
// `internal/platform/apauth` 已有**解密**（`CryptDecrypter`，Laravel 信封），
// 但加密侧没有。补在 apauth 里会改动 platform 层（超出本批边界），
// 而放在 adapter 层同样满足分层要求：域层只看到一个 `Encrypt(string)` 接口，
// 不依赖任何具体加密实现。
//
// 加密必须与 `apauth.CryptDecrypter` **逐字节对称**：写进去的密文，
// 开放 API 鉴权链路要用同一套规则解开，否则「创建成功」与「能用」是两件事。

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
)

// ── 加密：Laravel `Crypt::encryptString` 的加密侧 ──────────────────────

// LaravelCryptCipher 实现 identity.SecretCipher。
//
// # 格式（与 internal/platform/apauth 的解密逐字节对称）
//
//	base64( json{ "iv": base64(16B), "value": base64(AES-256-CBC 密文), "mac": hex(...) } )
//	mac = HMAC-SHA256( iv_b64 || value_b64 , key )
//
// **拼接的是两个 base64 字符串本身，不是解码后的字节**——
// 这一点在 apauth 的 `computeLaravelMAC` 注释里记了一次踩坑史
// （初版按原始字节实现，测试自证通过，生产 100% 验签失败）。
// 本文件的实现与它共用同一个函数 `computeLaravelMACForEncrypt`，
// 形态上照抄、并通过互操作测试与 apauth 的双向验证钉死。
//
// # tag 字段
//
// Laravel 12 的信封里还有 `"tag": ""`（AEAD 模式用）。CBC 模式下它恒为空串，
// 但**必须写**：apauth 的解析结构体忽略它，若哪天真要严格比对 JSON 键集，
// 缺字段会成为差异点。写上更接近 Laravel 的实际输出。
type LaravelCryptCipher struct {
	key []byte
	// rand 是 IV 的来源（测试可注入）；nil 时用 crypto/rand.Reader。
	rand io.Reader
}

// NewLaravelCryptCipher 从 `APP_KEY` 构造加密器。
//
// 只接受**当前**密钥（`APP_PREVIOUS_KEYS` 只用于解密存量）：
// 用旧密钥加密新数据会让「轮换」永远无法完成。
//
// fail-closed：空串 / 非 base64 / 非 32 字节一律拒绝。没有「跳过校验直接用」
// 的降级路径——解不开或加不上都应当让创建端点 500，而不是写进一个坏密文。
func NewLaravelCryptCipher(appKey string) (*LaravelCryptCipher, error) {
	key, err := decodeAdapterLaravelKey(appKey)
	if err != nil {
		return nil, err
	}
	return &LaravelCryptCipher{key: key, rand: rand.Reader}, nil
}

var _ identity.SecretCipher = (*LaravelCryptCipher)(nil)

// Decrypt 解密 Laravel `Crypt::encryptString` 的密文。
//
// 存在的理由：TOTP 密钥也用同一个信封落库（`mfa_secret_encrypted`），
// 验码时要解回明文。复用同一份 AES-CBC + HMAC 实现而不是另写一套：
// 两处口径一旦分叉，就会表现为「API 密钥能解、MFA 密钥解不开」这种
// 只在一个端点上出现的怪故障。
//
// 与 `apauth.CryptDecrypter.Decrypt` 的行为一致：MAC 先于解密、任何一步失败
// 都返回错误（**绝不**回退密文原文）。
func (c *LaravelCryptCipher) Decrypt(ciphertext string) (string, error) {
	if c == nil || len(c.key) == 0 {
		return "", errors.New("adapter: 解密器未初始化")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(ciphertext))
	if err != nil {
		return "", errors.New("adapter: 密文不是合法 base64")
	}
	var payload laravelCryptPayload
	if uerr := json.Unmarshal(raw, &payload); uerr != nil {
		return "", errors.New("adapter: 密文不是 Laravel 信封 JSON")
	}
	iv, err := base64.StdEncoding.DecodeString(payload.IV)
	if err != nil || len(iv) != aes.BlockSize {
		return "", errors.New("adapter: IV 缺失或长度不为 16")
	}
	cipherBytes, err := base64.StdEncoding.DecodeString(payload.Value)
	if err != nil || len(cipherBytes) == 0 || len(cipherBytes)%aes.BlockSize != 0 {
		return "", errors.New("adapter: 密文长度不是块大小的整数倍")
	}
	providedMAC, err := hex.DecodeString(payload.MAC)
	if err != nil {
		return "", errors.New("adapter: mac 字段不是合法 hex")
	}
	// MAC 先于解密：见 apauth 包注释（padding oracle）。
	expected := computeLaravelMACForEncrypt(c.key, payload.IV, payload.Value)
	if !hmac.Equal(expected, providedMAC) {
		return "", errors.New("adapter: MAC 校验失败（APP_KEY 不匹配或密文被篡改）")
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", errors.New("adapter: AES 密钥不合法")
	}
	plain := make([]byte, len(cipherBytes))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, cipherBytes)
	unpadded, err := pkcs7UnpadAdapter(plain, aes.BlockSize)
	if err != nil {
		return "", fmt.Errorf("adapter: PKCS7 去填充失败: %w", err)
	}
	return string(unpadded), nil
}

// pkcs7UnpadAdapter 去 PKCS#7 填充（严格校验每个填充字节）。
func pkcs7UnpadAdapter(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("数据长度非法")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize {
		return nil, errors.New("填充长度非法")
	}
	for i := len(data) - pad; i < len(data); i++ {
		if int(data[i]) != pad {
			return nil, errors.New("填充字节不一致")
		}
	}
	return data[:len(data)-pad], nil
}

// decodeAdapterLaravelKey 把 `base64:xxxx` 解成 32 字节。
//
// 与 apauth 的 `decodeLaravelKey` 同义。刻意重复一份而不是导出它：
// 导出会让「密钥解析」这个内部细节变成 platform 的公开 API，
// 而它只需要在「构造解密器/加密器」两处各用一次。
func decodeAdapterLaravelKey(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("adapter: APP_KEY 未配置，无法加密 API 密钥")
	}
	s = strings.TrimPrefix(s, "base64:")
	k, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("adapter: APP_KEY 不是合法 base64: %w", err)
	}
	if len(k) != 32 {
		return nil, fmt.Errorf("adapter: APP_KEY 解码后应为 32 字节，实际 %d", len(k))
	}
	return k, nil
}

// AuthKey 返回 `APP_KEY` 解码后的 32 字节原始密钥。
//
// 供**其它同样以 APP_KEY 为根密钥**的用途派生密钥（如充值轮询票据的 HMAC）。
// 为什么必须走这里而不是直接用 `config.CryptoConfig.AppKey` 字符串：
//
//   - 字符串形态是 `base64:<44 字符>`，直接当 HMAC 密钥会把前缀也吃掉，
//     且与 `LaravelCryptCipher` 实际使用的字节不一致——同一份根密钥在
//     两个用途上派生出两套密钥，轮换时容易只改一处；
//   - 解码后的 32 字节是真正的密钥材料，长度固定、与加密用途同源。
//
// 返回的是**拷贝**：调用方拿不到内部切片，改不了后续加密行为。
func (c *LaravelCryptCipher) AuthKey() ([]byte, error) {
	if c == nil || len(c.key) == 0 {
		return nil, errors.New("adapter: 加密器未初始化，无法派生密钥")
	}
	out := make([]byte, len(c.key))
	copy(out, c.key)
	return out, nil
}

// Encrypt 加密明文，输出与 Laravel `Crypt::encryptString` 完全一致的密文。
func (c *LaravelCryptCipher) Encrypt(plaintext string) (string, error) {
	if c == nil || len(c.key) == 0 {
		return "", errors.New("adapter: 加密器未初始化")
	}

	iv := make([]byte, aes.BlockSize)
	if _, err := io.ReadFull(c.rand, iv); err != nil {
		return "", fmt.Errorf("adapter: 生成 IV 失败: %w", err)
	}

	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", fmt.Errorf("adapter: 构造 AES 失败: %w", err)
	}
	padded := pkcs7Pad([]byte(plaintext), aes.BlockSize)
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, padded)

	ivB64 := base64.StdEncoding.EncodeToString(iv)
	valueB64 := base64.StdEncoding.EncodeToString(encrypted)

	payload := laravelCryptPayload{
		IV:    ivB64,
		Value: valueB64,
		MAC:   hex.EncodeToString(computeLaravelMACForEncrypt(c.key, ivB64, valueB64)),
		Tag:   "",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("adapter: 序列化信封失败: %w", err)
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// laravelCryptPayload 是信封 JSON（字段顺序与 Laravel 一致：iv / value / mac / tag）。
//
// 用 struct 而不是 map：map 的键序在 Go 里是随机的，虽然 base64(json)
// 对 Laravel 来说不要求键序（它解析 JSON），但稳定输出让密文可比对、
// 也让测试失败时的 diff 可读。
type laravelCryptPayload struct {
	IV    string `json:"iv"`
	Value string `json:"value"`
	MAC   string `json:"mac"`
	Tag   string `json:"tag"`
}

// computeLaravelMACForEncrypt 复现 Laravel 的 MAC：HMAC-SHA256(iv_b64 || value_b64, key)。
//
// 与 `apauth.computeLaravelMAC` 同义（那边未导出）。两边必须始终一致：
// 这里改了口径，加密出的密文就会在鉴权链路上「MAC 校验失败」。
func computeLaravelMACForEncrypt(key []byte, ivB64, valueB64 string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(ivB64))
	mac.Write([]byte(valueB64))
	return mac.Sum(nil)
}

// pkcs7Pad 追加 PKCS#7 填充（块整数倍时追加整块）。
func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

// ── 仓储 ────────────────────────────────────────────────────────────────

// IdentityAPIKeyAdminRepo 实现 identity.APIKeyAdminRepository。
//
// SQL 全部来自 `db/queries/identity/api_key_admin.sql` 的 sqlc 生成物；
// 本文件只做「域模型 ↔ 生成物行」的转换与错误语义翻译。
type IdentityAPIKeyAdminRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewIdentityAPIKeyAdminRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewIdentityAPIKeyAdminRepo(db *sql.DB) (*IdentityAPIKeyAdminRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &IdentityAPIKeyAdminRepo{db: db, q: dbgen.New(db)}, nil
}

var _ identity.APIKeyAdminRepository = (*IdentityAPIKeyAdminRepo)(nil)

// Create 落库并回填 ID。
//
// 唯一索引冲突原样返回（由 `identity.APIKeyAdminIsDuplicate` 识别），
// 其它错误原样返回——服务层据此决定「重试」还是「暴露」。
func (r *IdentityAPIKeyAdminRepo) Create(ctx context.Context, k identity.APIKey, secretCiphertext string) (uint64, error) {
	if r == nil || r.q == nil {
		return 0, errIdentityAPIKeyRepoNotReady
	}
	if secretCiphertext == "" {
		// 空密文会被 ck_apikey_secret_nonempty 拒绝；在 Go 侧先拦是为了
		// 让错误信息指向「加密器返回空」，而不是一条 CHECK 约束名。
		return 0, errors.New("adapter: secret_ciphertext 不能为空（加密器返回了空串）")
	}
	if k.SecretHint == "" {
		return 0, errors.New("adapter: secret_hint 不能为空（ck_apikey_hint_len 要求 4 字符）")
	}

	scopes := k.Scopes
	if len(scopes) == 0 {
		return 0, errors.New("adapter: scopes 不能为空")
	}

	res, err := r.q.InsertAPIKey(ctx, dbgen.InsertAPIKeyParams{
		UserID:             k.UserID,
		Name:               k.Name,
		ApiID:              k.ApiID,
		SecretCiphertext:   secretCiphertext,
		SecretHint:         k.SecretHint,
		Scopes:             scopes,
		AllowedIps:         apiKeyIPsToDB(k.AllowedIPs),
		RateLimitPerMinute: k.RateLimitPerMinute,
		ExpiresAt:          apiKeyTimeToDB(k.ExpiresAt),
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 写入 API 密钥失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取 API 密钥新 ID 失败: %w", err)
	}
	if id <= 0 {
		// 理论上不可达；显式拒绝而不是 `uint64(-1)`。
		return 0, errors.New("adapter: LastInsertId 返回了非正数")
	}
	return uint64(id), nil //nolint:gosec // 上行已保证 > 0
}

// GetByIDForUser 按 (user_id, id) 读取（不含密文）。
//
// `sql.ErrNoRows` → `identity.ErrAPIKeyNotFound`：让「不存在」与「查询故障」
// 在服务层可区分（前者 404，后者 500）。
func (r *IdentityAPIKeyAdminRepo) GetByIDForUser(ctx context.Context, userID, keyID uint64) (identity.APIKey, error) {
	if r == nil || r.q == nil {
		return identity.APIKey{}, errIdentityAPIKeyRepoNotReady
	}
	row, err := r.q.GetAPIKeyByIDForUser(ctx, dbgen.GetAPIKeyByIDForUserParams{
		ID:     keyID,
		UserID: userID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return identity.APIKey{}, identity.ErrAPIKeyNotFound
		}
		return identity.APIKey{}, fmt.Errorf("adapter: 读取 API 密钥失败: %w", err)
	}
	return identity.APIKey{
		ID:                 row.ID,
		UserID:             row.UserID,
		Name:               row.Name,
		ApiID:              row.ApiID,
		SecretHint:         row.SecretHint,
		Scopes:             row.Scopes,
		AllowedIPs:         nullStringToPtr(row.AllowedIps),
		RateLimitPerMinute: row.RateLimitPerMinute,
		ExpiresAt:          nullTimePtr(row.ExpiresAt),
		LastUsedAt:         nullTimePtr(row.LastUsedAt),
		DisabledAt:         nullTimePtr(row.DisabledAt),
		CreatedAt:          nullTimePtr(row.CreatedAt),
	}, nil
}

// Update 局部更新；返回受影响行数。
//
// # 三态映射
//
//   - `patch.Name` / `patch.Scopes` / `patch.RateLimitPerMinute` 为 nil → 传 SQL NULL，
//     语句里的 `COALESCE(narg, 原值)` 保持原值；
//   - `patch.AllowIPs` 为 nil → set 标志 0（不改）；指向 nil 切片 → set 标志 1 + NULL（清空）；
//   - `patch.ExpiresAt` 同理（`**time.Time` 的双层指针承载三态）。
func (r *IdentityAPIKeyAdminRepo) Update(ctx context.Context, userID, keyID uint64, patch identity.APIKeyPatch) (int64, error) {
	if r == nil || r.q == nil {
		return 0, errIdentityAPIKeyRepoNotReady
	}

	params := dbgen.UpdateAPIKeyParams{
		ID:     keyID,
		UserID: userID,
		// 显式写 updated_at：MySQL 的 ON UPDATE 只在**列值实际变化**时生效，
		// 而本语句在「值未变」时也会走 SET 分支。
		UpdatedAt: sql.NullTime{Time: time.Now().UTC(), Valid: true},
	}
	if patch.Name != nil {
		params.Name = sql.NullString{String: *patch.Name, Valid: true}
	}
	if patch.Scopes != nil {
		raw, err := json.Marshal(*patch.Scopes)
		if err != nil {
			return 0, fmt.Errorf("adapter: 序列化 scopes 失败: %w", err)
		}
		msg := json.RawMessage(raw)
		params.Scopes = &msg
	}
	if patch.RateLimitPerMinute != nil {
		// 列是 SMALLINT UNSIGNED，sqlc 推导成 sql.NullInt16；
		// 服务层已把值夹进 [1, 600]，不会溢出 int16。
		params.RateLimitPerMinute = sql.NullInt16{
			Int16: int16(*patch.RateLimitPerMinute),
			Valid: true,
		}
	}
	if patch.AllowIPs != nil {
		params.SetAllowedIps = 1
		params.AllowedIps = apiKeyIPsToDB(strings.Join(*patch.AllowIPs, "\n"))
	}
	if patch.ExpiresAt != nil {
		params.SetExpiresAt = 1
		params.ExpiresAt = apiKeyTimeToDB(*patch.ExpiresAt)
	}

	res, err := r.q.UpdateAPIKey(ctx, params)
	if err != nil {
		return 0, fmt.Errorf("adapter: 更新 API 密钥失败: %w", err)
	}
	return res.RowsAffected()
}

// Delete 物理删除；返回受影响行数（0 = 不存在或不是本人的）。
func (r *IdentityAPIKeyAdminRepo) Delete(ctx context.Context, userID, keyID uint64) (int64, error) {
	if r == nil || r.q == nil {
		return 0, errIdentityAPIKeyRepoNotReady
	}
	res, err := r.q.DeleteAPIKey(ctx, dbgen.DeleteAPIKeyParams{ID: keyID, UserID: userID})
	if err != nil {
		return 0, fmt.Errorf("adapter: 删除 API 密钥失败: %w", err)
	}
	return res.RowsAffected()
}

// CountByUser 返回该用户的密钥数量（配额断言用）。
func (r *IdentityAPIKeyAdminRepo) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	if r == nil || r.q == nil {
		return 0, errIdentityAPIKeyRepoNotReady
	}
	n, err := r.q.CountAPIKeysByUser(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计 API 密钥失败: %w", err)
	}
	return n, nil
}

// ListCallLogs 分页读取某把密钥的调用记录，返回同条件总数。
//
// 双条件 user_id + api_key_id：只有 api_key_id 时拿别人的密钥 ID 就能读他人历史。
func (r *IdentityAPIKeyAdminRepo) ListCallLogs(ctx context.Context, userID, keyID uint64, limit, offset int32) ([]identity.APICallLog, int64, error) {
	if r == nil || r.q == nil {
		return nil, 0, errIdentityAPIKeyRepoNotReady
	}
	rows, err := r.q.ListAPICallLogsByKey(ctx, dbgen.ListAPICallLogsByKeyParams{
		ApiKeyID: keyID,
		UserID:   userID,
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 读取 API 调用记录失败: %w", err)
	}
	total, err := r.q.CountAPICallLogsByKey(ctx, dbgen.CountAPICallLogsByKeyParams{
		ApiKeyID: keyID,
		UserID:   userID,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计 API 调用记录失败: %w", err)
	}

	out := make([]identity.APICallLog, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		out = append(out, identity.APICallLog{
			ID:           row.ID,
			APIKeyID:     row.ApiKeyID,
			UserID:       row.UserID,
			Method:       row.Method,
			Path:         row.Path,
			Status:       row.Status,
			BusinessCode: row.BusinessCode,
			IPAddress:    row.IpAddress,
			DurationMs:   row.DurationMs,
			RequestID:    row.RequestID,
			CreatedAt:    timePtr(row.CreatedAt),
		})
	}
	return out, total, nil
}

// errIdentityAPIKeyRepoNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
var errIdentityAPIKeyRepoNotReady = errors.New(
	"adapter: API 密钥写路径仓储未初始化（请用 NewIdentityAPIKeyAdminRepo 构造）")

// apiKeyIPsToDB 把白名单文本转成可空列值。
//
// 空串 → NULL：迁移注释说「空表示不限制」，而 NULL 与空串在 SQL 侧
// 语义相同但 `IS NULL` 判断更直观。统一用 NULL 避免两种「空」并存。
func apiKeyIPsToDB(raw string) sql.NullString {
	v := strings.TrimSpace(raw)
	if v == "" {
		return sql.NullString{}
	}
	// 统一按行存储（旧实现的 normalizeAllowedIps 口径）：
	// 模型侧仍接受逗号，但落库只用换行，避免同一种数据两种形态。
	parts := strings.FieldsFunc(v, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ';' || r == ' ' || r == '\t'
	})
	return sql.NullString{String: strings.Join(parts, "\n"), Valid: true}
}

// timePtr 返回 time.Time 的指针。
//
// 调用记录表的 created_at 是 NOT NULL（DEFAULT CURRENT_TIMESTAMP(3)），
// 生成物是 time.Time 而非 sql.NullTime——与密钥表的可空时间列不同。
func timePtr(t time.Time) *time.Time { return &t }

// apiKeyTimeToDB 把时间指针转成可空列值。
func apiKeyTimeToDB(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}

// IdentityAPIKeyIsDuplicate 识别 api_id 唯一索引冲突（供 identity 服务层注入）。
//
// 只认 MySQL 1062：其它约束错误（列长度、CHECK）重试三次只会用同一份坏输入
// 多打三次库，然后仍然失败——那不是「偶发冲突」，是「输入或装配有问题」。
func IdentityAPIKeyIsDuplicate(err error) bool { return isDuplicateKey(err) }
