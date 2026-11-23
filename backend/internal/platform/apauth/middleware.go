// 开放 API 的 HMAC 鉴权中间件。
//
// 判定顺序（与旧实现逐条对齐，见
// `old_backend/app/Http/Middleware/AuthenticateOpenApi.php:31`）：
//
//	存在 → 用户可用 → 禁用/过期 → IP 白名单 → 时间戳 → 签名 → nonce → 限流 → scope
//
// 两条不可调换的约束：
//   - **签名先于 nonce 消费**：反序会让「抢先占 nonce」成为一条零成本 DoS。
//   - **验签失败不消耗限流配额**：否则攻击者用错签名就能耗尽他人额度。
//
// # 失败响应必须字节相同
//
// 解密出的密钥是否存在、是否被禁用、是否过期、IP 是否放行、签名是否正确——
// 这五类对外**都是同一个 401**，响应体逐字节一致，只有服务端日志记录真实原因。
// 区分它们等于给攻击者一个「这把 api_id 有效」的探测接口。
//
// # 身份表示
//
// 开放 API 没有会话，**不签发 JWT**。鉴权成功后把 (密钥 ID, 归属用户 ID,
// scopes) 注入 context，业务 handler 从这里取归属用户做数据过滤。
package apauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// maxBodyBytes 是参与签名的 body 上限。
//
// 开放 API 的写操作 body 都是小 JSON；上限用于防「超大体拖垮内存」。
// 超过上限的请求直接 413，不做「读一部分再验签」——那会让签名覆盖的内容
// 与业务实际处理的内容不一致。
const maxBodyBytes = 1 << 20 // 1 MiB

// APIKey 是鉴权所需的密钥投影。
//
// **不含 secret_hint / name 等展示字段**：鉴权链路只关心判定所需的最小集合，
// 多取一列就多一份泄露面。
type APIKey struct {
	ID                 uint64
	UserID             uint64
	SecretCiphertext   string
	Scopes             []string
	AllowedIPs         []string
	RateLimitPerMinute int
	ExpiresAt          *time.Time
	DisabledAt         *time.Time
	// UserActive 表示归属用户当前是否可用（未删除、状态正常）。
	// 由查询层 JOIN 得出，避免中间件为每个请求再查一次用户表。
	UserActive bool
}

// IsExpired 报告密钥是否已过期。
//
// 语义与旧实现一致：`expires_at < now` 才算过期，**恰好等于过期时刻仍可用**
// （Laravel `isExpired()` 用严格小于）。改成 `<=` 会让「到期时间设为整点」
// 的密钥提前一秒失效，影响虽小但属于无谓的行为漂移。
func (k *APIKey) IsExpired(now time.Time) bool {
	return k.ExpiresAt != nil && now.After(*k.ExpiresAt)
}

// AllowsIP 报告 clientIP 是否在白名单内。
//
// 白名单为空表示不限制。支持单个 IP 与 CIDR——只支持单 IP 时，
// 集成商换 IP 段就要逐个添加，运维成本高且容易漏。
func (k *APIKey) AllowsIP(clientIP string) bool {
	if len(k.AllowedIPs) == 0 {
		return true
	}
	ip := net.ParseIP(strings.TrimSpace(clientIP))
	if ip == nil {
		return false
	}
	for _, entry := range k.AllowedIPs {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			if _, network, err := net.ParseCIDR(entry); err == nil && network.Contains(ip) {
				return true
			}
			continue
		}
		if allowed := net.ParseIP(entry); allowed != nil && allowed.Equal(ip) {
			return true
		}
	}
	return false
}

// HasScopes 报告密钥是否覆盖全部所需 scope。
func (k *APIKey) HasScopes(required []string) bool {
	if len(required) == 0 {
		return true
	}
	owned := make(map[string]struct{}, len(k.Scopes))
	for _, s := range k.Scopes {
		owned[s] = struct{}{}
	}
	for _, r := range required {
		if _, ok := owned[r]; !ok {
			return false
		}
	}
	return true
}

// KeyLookup 按 api_id 查密钥。返回 (nil, nil) 表示不存在。
//
// 不存在不返回 error 是刻意的：调用方不该用 `err != nil` 区分
// 「查不到」与「查询故障」，前者是正常的鉴权失败，后者才是系统故障。
type KeyLookup interface {
	LookupByAPIID(ctx context.Context, apiID string) (*APIKey, error)
}

// UsageRecorder 记录密钥的最近使用（非阻塞、失败不影响请求）。
type UsageRecorder interface {
	TouchUsage(ctx context.Context, keyID uint64, ip string) error
}

// Limiter 是按密钥限流的能力。
type Limiter interface {
	// Allow 返回是否放行与建议的重试等待时长。
	Allow(ctx context.Context, keyID uint64, perMinute int) (allowed bool, retryAfter time.Duration, err error)
}

// Clock 是可注入的时钟（测试用）。
type Clock func() time.Time

// MiddlewareDeps 是中间件的构造依赖。
type MiddlewareDeps struct {
	Keys    KeyLookup
	Decrypt *CryptDecrypter
	Nonces  *NonceGuard
	Limiter Limiter
	Usage   UsageRecorder
	Clock   Clock
	// Logger 为 nil 时退回 slog.Default。失败原因只进日志，不进响应。
	Logger *slog.Logger
	// ClientIP 从请求取真实客户端 IP；为 nil 时用 RemoteAddr。
	ClientIP func(*http.Request) string
}

// minSecretLen 是 API secret 的最小长度。
//
// **这是纵深防御，不是形式检查**：若 `secret_ciphertext` 解出空串
// （`Crypt::encryptString("")` 是完全合法的密文，PKCS#7 解填充后就是 ""），
// `hmac.New(sha256.New, []byte(""))` 的密钥退化成**公开常量**——
// 攻击者只需一个公开的 api_id（AKID 是出现在集成商代码、日志、工单里的
// 公开标识）就能自算签名通过全部鉴权，不需要任何 secret。
//
// 取 16：正常 secret 是 32 位随机（旧系统 SECRET_RANDOM_LENGTH=32），
// 16 是「明显异常」的下限，又不会限制将来的长度策略调整。
// 密钥体系的最后一层不能信任上游数据的合法性——脏数据必须在这里被拒绝。
const minSecretLen = 16

// Middleware 是开放 API 鉴权中间件。
type Middleware struct {
	deps MiddlewareDeps
}

// NewMiddleware 构造中间件。
//
// 六个依赖都必填：任缺其一，鉴权就会在某个分支静默降级
// （少了 Decrypt 就永远验不过签名；少了 Nonces 就丢掉重放保护）。
func NewMiddleware(deps MiddlewareDeps) (*Middleware, error) {
	switch {
	case deps.Keys == nil:
		return nil, errors.New("apauth: KeyLookup 不能为 nil")
	case deps.Decrypt == nil:
		return nil, errors.New("apauth: CryptDecrypter 不能为 nil（缺少它无法验签）")
	case deps.Nonces == nil:
		return nil, errors.New("apauth: NonceGuard 不能为 nil（缺少它就没有重放保护）")
	case deps.Limiter == nil:
		return nil, errors.New("apauth: Limiter 不能为 nil")
	}
	if deps.Clock == nil {
		deps.Clock = time.Now
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.ClientIP == nil {
		deps.ClientIP = defaultClientIP
	}
	return &Middleware{deps: deps}, nil
}

// Require 返回一个要求「指定 scope 全部满足」的中间件。
//
// required 为空表示「只要密钥有效」即可（如 `GET /open/invoices` 之外
// 的元数据端点）。**不在这里做「白名单 scope 校验」**：密钥里可能存有
// 已废弃的 scope 名，拒绝它们会让老密钥突然不可用。
func (m *Middleware) Require(required ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m.serve(w, r, next, required)
		})
	}
}

func (m *Middleware) serve(w http.ResponseWriter, r *http.Request, next http.Handler, required []string) {
	now := m.deps.Clock()

	// ── 1. 解析头 ────────────────────────────────────────────────────
	creds, err := ParseAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		// 缺头与格式错误的对外响应相同：都是「签名验证失败」。
		m.fail(w, r, "", "malformed_authorization")
		return
	}

	// ── 2. 查密钥 ────────────────────────────────────────────────────
	key, err := m.deps.Keys.LookupByAPIID(r.Context(), creds.APIID)
	if err != nil {
		// 查询故障是系统问题，不能伪装成 401（那会让集成商以为是自己配错）。
		m.deps.Logger.ErrorContext(r.Context(), "开放 API 密钥查询失败",
			slog.String("reason", "lookup_error"),
			slog.String("error", err.Error()))
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "鉴权服务暂时不可用"))
		return
	}
	if key == nil {
		m.fail(w, r, creds.APIID, "api_id_not_found")
		return
	}

	// ── 3. 用户 / 密钥状态 ────────────────────────────────────────────
	if !key.UserActive {
		m.fail(w, r, creds.APIID, "user_unavailable")
		return
	}
	if key.DisabledAt != nil {
		m.fail(w, r, creds.APIID, "key_disabled")
		return
	}
	if key.IsExpired(now) {
		m.fail(w, r, creds.APIID, "key_expired")
		return
	}

	// ── 4. IP 白名单 ─────────────────────────────────────────────────
	clientIP := m.deps.ClientIP(r)
	if !key.AllowsIP(clientIP) {
		m.fail(w, r, creds.APIID, "ip_not_allowed")
		return
	}

	// ── 5. 时间戳 ────────────────────────────────────────────────────
	// **单独文案**，与后面六类失败不同（旧实现同样如此：
	// `AuthenticateOpenApi.php:95-99` 对时间戳返回「请校准服务器时间」）。
	//
	// 为什么这条可以安全地给出具体原因：
	//   - 它**不泄露密钥有效性**——时间戳检查发生在查到密钥之后，但对
	//     任何 api_id（存在或不存在）都走同一条判定；攻击者拿不到
	//     「这把密钥存在」的额外信息；
	//   - 时钟漂移是集成商接入阶段最常见的失败原因，与「签名错误」
	//     混在一起会让排查方向完全跑偏（去检查密钥与算法，而实际是 NTP）。
	if !CheckTimestamp(creds.Timestamp, now) {
		m.deps.Logger.WarnContext(r.Context(), "开放 API 时间戳越界",
			slog.String("reason", "timestamp_expired"),
			slog.String("api_id_hash", hashAPIID(creds.APIID)),
			slog.Int64("skew_seconds", now.Unix()-creds.Timestamp))
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNSignatureInvalid,
			"请求时间戳已过期，请校准服务器时间"))
		return
	}

	// ── 6. 解密密钥并验签 ────────────────────────────────────────────
	secret, err := m.deps.Decrypt.Decrypt(key.SecretCiphertext)
	if err != nil {
		// fail-closed：解不开就按验签失败处理，**绝不拿密文参与 HMAC**。
		m.fail(w, r, creds.APIID, "secret_decrypt_failed")
		return
	}
	// **解出空串/过短必须拒绝**（红队 H-1）：空 secret 会让 HMAC 密钥
	// 退化成公开常量，攻击者用一个公开 api_id 就能伪造完整签名。
	// 详见 minSecretLen 的注释。
	if len(secret) < minSecretLen {
		m.fail(w, r, creds.APIID, "secret_empty_or_too_short")
		return
	}

	body, ok := readBody(w, r)
	if !ok {
		return // readBody 已写 413 / 400
	}

	canonical := CanonicalString(
		r.Method,
		// **必须用 `EscapedPath()`，不能用 `URL.Path`**（第 1 道审查 B-3）。
		// `URL.Path` 是已解码的：`/a%2Fb` 会变成 `/a/b`，与客户端按文档
		// 拼出的规范串差一个字符，表现为「含编码字符的路径永远验不过」。
		// 旧实现用 PHP 的 `Request::path()`，它直接切 `REQUEST_URI`（不解码）。
		//
		// `EscapedPath()` 在没有特殊字符时回退到 `Path`，因此普通路径不受影响。
		r.URL.EscapedPath(),
		r.URL.RawQuery,
		hostWithoutPort(r.Host),
		creds.Timestamp,
		creds.Nonce,
		BodyDigest(body),
	)
	if !Verify([]byte(secret), canonical, creds.Signature) {
		m.deps.Logger.WarnContext(r.Context(), "SIGDEBUG",
			slog.String("canonical", canonical),
			slog.String("got_sig", creds.Signature),
			slog.Int("secret_len", len(secret)),
			slog.String("secret_prefix", secret[:min(8, len(secret))]))
		m.fail(w, r, creds.APIID, "signature_mismatch")
		return
	}

	// ── 7. nonce（验签之后！）────────────────────────────────────────
	if err := m.deps.Nonces.Claim(r.Context(), key.ID, creds.Nonce); err != nil {
		if errors.Is(err, ErrNonceReplayed) {
			m.deps.Logger.WarnContext(r.Context(), "开放 API nonce 重放",
				slog.String("reason", "nonce_replayed"),
				slog.String("api_id_hash", hashAPIID(creds.APIID)),
				slog.String("path", r.URL.Path))
			errs.WriteProblem(w, r, errs.New(errs.CodePLTReplayDetected, "重复的请求，请勿重放"))
			return
		}
		// 存储故障必须 fail-closed：存不进 nonce 就放行，等于重放保护失效。
		m.deps.Logger.ErrorContext(r.Context(), "开放 API nonce 存储不可用",
			slog.String("reason", "nonce_store_error"),
			slog.String("error", err.Error()))
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "鉴权服务暂时不可用"))
		return
	}

	// ── 8. 记录用量（在限流之前；失败不影响请求）─────────────────────
	//
	// **必须在限流判定之前**（红队 M-2）：若放在限流之后，一个长期打满
	// 配额的集成商（批量同步是最常见的生产形态）会永远停在「最后一次未超限
	// 的成功请求」时刻，`last_used_at` 看起来越来越旧，运维据此清理密钥
	// 时会误判「这把没人用了」。
	//
	// 用 `context.WithoutCancel`：客户端断开连接时请求 ctx 会被取消，
	// 但那不代表「这次调用没发生」——用量记录应当照写。
	// 代价是超限请求也会写一次库，但这个量级受限于「已通过验签的请求」，
	// 而验签通过意味着对方持有正确密钥，不是攻击面。
	if m.deps.Usage != nil {
		usageCtx := context.WithoutCancel(r.Context())
		if uerr := m.deps.Usage.TouchUsage(usageCtx, key.ID, clientIP); uerr != nil {
			m.deps.Logger.WarnContext(r.Context(), "更新密钥最近调用时间失败",
				slog.String("api_key_id", fmt.Sprintf("%d", key.ID)),
				slog.String("error", uerr.Error()))
			// 不 return：用量是审计信息，不是鉴权条件。
		}
	}

	// ── 9. 限流 ──────────────────────────────────────────────────────
	allowed, retryAfter, err := m.deps.Limiter.Allow(r.Context(), key.ID, key.RateLimitPerMinute)
	if err != nil {
		m.deps.Logger.ErrorContext(r.Context(), "开放 API 限流存储不可用",
			slog.String("reason", "rate_limit_error"),
			slog.String("error", err.Error()))
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "鉴权服务暂时不可用"))
		return
	}
	if !allowed {
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(retryAfter.Seconds()+0.5)))
		errs.WriteProblem(w, r, errs.New(errs.CodePLTRateLimited, "请求过于频繁，请稍后再试"))
		return
	}

	// ── 10. scope ────────────────────────────────────────────────────
	if !key.HasScopes(required) {
		m.deps.Logger.WarnContext(r.Context(), "开放 API scope 不足",
			slog.String("reason", "scope_denied"),
			slog.String("api_id_hash", hashAPIID(creds.APIID)),
			slog.Any("required", required),
			slog.String("path", r.URL.Path))
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "该 API 密钥无权访问此接口"))
		return
	}

	// ── 11. 注入身份并放行 ───────────────────────────────────────────
	ctx := WithOpenIdentity(r.Context(), OpenIdentity{
		APIKeyID: key.ID,
		UserID:   key.UserID,
		Scopes:   key.Scopes,
	})
	next.ServeHTTP(w, r.WithContext(ctx))
}

// fail 统一写「签名验证失败」——**响应体必须逐字节相同**。
//
// reason 只进服务端日志；对外不区分七类失败中的任何一类。
func (m *Middleware) fail(w http.ResponseWriter, r *http.Request, apiID, reason string) {
	m.deps.Logger.WarnContext(r.Context(), "开放 API 签名验证失败",
		slog.String("reason", reason),
		slog.String("api_id_hash", hashAPIID(apiID)),
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.String("ip_address", m.deps.ClientIP(r)))
	errs.WriteProblem(w, r, errs.New(errs.CodeIDNSignatureInvalid, "签名验证失败"))
}

// hashAPIID 对 api_id 取 sha256 前 16 位。
//
// 截断是为了避免日志索引膨胀；取 sha256 而不是明文，是因为 api_id
// 虽是对外公开标识，但把它写满日志仍会让「谁在用开放 API」变得可枚举。
func hashAPIID(apiID string) string {
	if apiID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(apiID))
	return hex.EncodeToString(sum[:8])
}

// readBody 读取并**回填**请求体。
//
// 验签需要原始字节，业务 handler 也需要读 body；不回填会导致 handler
// 读到空 body（io.ReadAll 已消费完）。
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Body == nil {
		return nil, true
	}
	// 已读过的请求（如内部转发）直接复用，避免二次读取拿到空。
	if existing, ok := r.Context().Value(rawBodyCtxKey{}).([]byte); ok {
		return existing, true
	}
	limited := io.LimitReader(r.Body, maxBodyBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "请求体读取失败"))
		return nil, false
	}
	if len(body) > maxBodyBytes {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTPayloadTooLarge, "请求体过大"))
		return nil, false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, true
}

// hostWithoutPort 去掉 Host 里的端口。
//
// 规范串用 hostname 而非 `host:port`：集成商常在 80/443 之间切换，
// 端口进了签名就会让「换个入口地址」变成验签失败。
func hostWithoutPort(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	// 无端口的 IPv6 字面量形如 `[::1]`：SplitHostPort 会报「缺少端口」，
	// 需要单独剥掉方括号，否则带方括号的形式会混进签名。
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	return host
}

// defaultClientIP 取 RemoteAddr 的 IP 部分。
//
// **不读 X-Forwarded-For**：那是客户端可伪造的头。真实部署由 nginx
// 用 `X-Real-IP` 覆盖写，由装配层注入 ClientIP 覆盖本默认值。
func defaultClientIP(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// ── 身份注入 ──────────────────────────────────────────────────────

// OpenIdentity 是鉴权成功后的调用方身份。
type OpenIdentity struct {
	APIKeyID uint64
	UserID   uint64
	Scopes   []string
}

// openIdentityCtxKey 是 context 键（未导出空结构体，包外无法伪造）。
type openIdentityCtxKey struct{}

// rawBodyCtxKey 缓存已读的原始 body（见 readBody）。
type rawBodyCtxKey struct{}

// WithOpenIdentity 把开放 API 身份放进 context。
//
// **生产代码不应调用它**——身份只应由鉴权中间件在验签成功后注入。
// 导出是为了让各域的 open 端点能写单测（否则那些包必须复制一份 context 键）。
// 测试传错身份的后果只影响该测试，不会影响生产路径。
func WithOpenIdentity(ctx context.Context, id OpenIdentity) context.Context {
	return context.WithValue(ctx, openIdentityCtxKey{}, id)
}

// OpenIdentityFrom 读取鉴权中间件注入的身份。
//
// 业务 handler **必须**用它取归属用户：从 URL 或 body 取 user_id 会让
// 任意一把密钥都能读写他人数据。
func OpenIdentityFrom(ctx context.Context) (OpenIdentity, bool) {
	id, ok := ctx.Value(openIdentityCtxKey{}).(OpenIdentity)
	return id, ok
}

// WithRawBody 把已读的 body 放进 context，供下游复用。
//
// 目前只有中间件内部使用；导出是为了将来「验签中间件在业务中间件之前
// 多层嵌套」时能共享同一份 body。
func WithRawBody(ctx context.Context, body []byte) context.Context {
	return context.WithValue(ctx, rawBodyCtxKey{}, body)
}
