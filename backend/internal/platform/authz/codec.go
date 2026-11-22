// 本文件是 JWT 紧凑序列化的编解码层（Package authz 的最底层）。
//
// 它不导出任何符号：外部只能经 authz.Manager 校验 token，从而**无法绕过
// 吊销检查**。算法固定 HS256，拒绝 alg=none / RS* / HS512（防算法混淆）。
package authz

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 令牌主体类型，对应载荷 typ。admin 端与 client 端令牌不得互用。
const (
	TypAdmin  = "admin"
	TypClient = "client"
)

const (
	algHS256     = "HS256"          // 唯一允许的签名算法
	headerTyp    = "JWT"            // JOSE header 的 typ，固定值
	jtiBytes     = 16               // jti 随机字节数（128 bit）
	minSecretLen = 32               // HMAC 密钥最小长度，与 config 在 prod 的校验一致
	jtiMaxLen    = 128              // jti 长度上限，同时约束 Redis key 取值
	clockSkew    = 60 * time.Second // 容忍签发方与本机之间的时钟偏差

	// maxTokenLen 是 token 总长度上限，**在任何解码/反序列化之前**检查。
	//
	// 为什么必须有：Verify 跑在未认证路径上（`Authorization` 头即可送达）。
	// 无上限时攻击者可用接近 http.Server.MaxHeaderBytes（默认 1MB）的 token，
	// 迫使每次请求分配数 MB（base64 解码 + JSON 展开 + scopes 切片），
	// 且不消耗任何凭据——这是零成本内存放大 DoS。
	//
	// 取值依据（**四个上限必须互相自洽**，见下方 maxClaimsBytes）：
	// 8KB 上限下，载荷段最多 8192−36−2−43 = 8111 字符（与 maxClaimsBytes 的
	// 可达性论证一致）；典型 token（128 个 12 字符权限码）约 2.8KB。
	// 正常 token < 1KB。
	maxTokenLen = 8192

	// maxClaimsBytes 是 base64 解码后的载荷上限，在解码后、JSON 解析前检查。
	//
	// **可达性**（历史值 3072 在 4KB 总长下不可达，已废弃；当前 4096）：
	// 8KB 总长 ⇒ 载荷段最多 8111 字符 ⇒ 最多解码 6083 字节。
	// 取 4096 落在 (0, 6083] 内，因此该检查**确实能被触发**。
	maxClaimsBytes = 4096

	// maxScopes 限制单令牌权限码条数。
	//
	// 取值依据（第一道审查 B-4：原值 256 与 4KB 总长矛盾——256 个 12 字符权限码
	// 的 token 约 5.3KB，先撞总长，`maxScopes` 永远轮不到）：
	// P0 实测管理端权限码 80 个，128 留 60% 余量；128×12 字符 ⇒ token ~2.9KB，
	// 远小于 `maxTokenLen`，因此「scope 超限」是一条真正可达的拒绝路径。
	maxScopes = 128

	// maxSubjectLen 限制主体 ID 长度。
	//
	// subject 会参与 Redis key 拼接（`authz:revoked:sub:<typ>:<sub>`），
	// 不限制会让超长 subject 撑大 key 并拖慢存储侧。本系统主体 ID 是整数，
	// 64 足够；同时挡住未来可能改用外部 ID 时的失控输入。
	maxSubjectLen = 64

	// maxAccessTTL 是 access token 有效期上限（ASSUMPTIONS A-11 的 L-9）。
	//
	// 决策表给的是 15min；这里留到 24h 的余量，但拒绝「一年」这类明显错误的配置：
	// exp 有多远，Revoke 就会写一条同样长寿的吊销条目。
	maxAccessTTL = 24 * time.Hour
)

// Claims 是 JWT 载荷，字段与 API-DESIGN.md §1.7 一致。
//
// iss 是补充校验字段：API-DESIGN 只列了最小集合，而 config.JWT.Issuer
// 必须被真正校验，否则同密钥的其它签发方令牌会被接受。
type Claims struct {
	Subject   string   `json:"sub"`
	Type      string   `json:"typ"`
	ID        string   `json:"jti"`
	Issuer    string   `json:"iss"`
	IssuedAt  int64    `json:"iat"`
	ExpiresAt int64    `json:"exp"`
	Scopes    []string `json:"scopes,omitempty"`
}

// permissionAll 是超管通配权限码。持有它的令牌放行任意权限判定。
//
// 与 internal/identity 的 superAdminPermissionCode、permissions 目录的 `*`
// 是同一个值。authz 不能反向依赖那两个包（平台层不得依赖业务域），因此在
// 此处另立常量——三处必须保持一致，由 permissions 目录测试兜底。
const permissionAll = "*"

// HasScope 报告 claims 是否逐字含指定权限码。
//
// **不做 `*` 通配**：它是 client 端 scope 的逐字判定（如 `invoice:read`），
// 需要「精确含该 scope」的语义。需要超管通配的判定请用 HasPermission。
func (c *Claims) HasScope(scope string) bool {
	for _, s := range c.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// HasPermission 报告 claims 是否满足指定管理端权限码。
//
// 与 HasScope 的区别是**认超管通配 `*`**：持有 `*` 的令牌（存量超管）对任意
// 非空权限码都返回 true。这是旧库 `hasPermission` 的语义，必须保留——存量
// 超管的角色里只有 `*`，逐字比较会让他们在切换瞬间失去全部权限。
//
// 空权限码一律返回 false：调用方漏传权限码时必须失败（fail-closed），
// 而不是因为「令牌含 *」被放行。
func (c *Claims) HasPermission(code string) bool {
	if c == nil || code == "" {
		return false
	}
	for _, s := range c.Scopes {
		if s == permissionAll || s == code {
			return true
		}
	}
	return false
}

// codec 是紧凑序列化的编解码器。
//
// 不导出：外部只能经 Manager 校验，从而无法跳过吊销检查。
// 无内部可变状态，可并发共享。
type codec struct {
	secret []byte
	issuer string
}

// newCodec 校验并构造编解码器。
func newCodec(secret, issuer string) (*codec, error) {
	if len(secret) < minSecretLen {
		return nil, fmt.Errorf("authz: JWT secret 至少 %d 字节（当前 %d）", minSecretLen, len(secret))
	}
	if issuer == "" {
		return nil, errors.New("authz: JWT issuer 不能为空")
	}
	return &codec{secret: []byte(secret), issuer: issuer}, nil
}

// issue 签发 token：序列化并签名。
//
// jti 由 crypto/rand 生成（禁止 math/rand）；scopes 会被复制，
// 调用方后续修改不影响已签发的载荷。
func (c *codec) issue(subject, principal string, scopes []string, now time.Time, ttl time.Duration) (*Claims, string, error) {
	if subject == "" {
		return nil, "", errors.New("authz: subject 不能为空")
	}
	if len(subject) > maxSubjectLen {
		return nil, "", fmt.Errorf("authz: subject 长度 %d 超过上限 %d", len(subject), maxSubjectLen)
	}
	if principal != TypAdmin && principal != TypClient {
		return nil, "", fmt.Errorf("authz: 未知的主体类型 %q", principal)
	}
	if len(scopes) > maxScopes {
		return nil, "", fmt.Errorf("authz: scope 数量 %d 超过上限 %d", len(scopes), maxScopes)
	}
	for _, s := range scopes {
		if s == "" {
			return nil, "", errors.New("authz: scope 不能为空串")
		}
	}
	jti, err := newJTI()
	if err != nil {
		return nil, "", err
	}
	claims := &Claims{
		Subject:   subject,
		Type:      principal,
		ID:        jti,
		Issuer:    c.issuer,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(ttl).Unix(),
		Scopes:    append([]string(nil), scopes...),
	}
	token, err := c.sign(claims)
	if err != nil {
		return nil, "", err
	}
	// **签发侧必须与校验侧同源**：否则 Issue 会返回一个 Verify 拒绝的 token，
	// 表现为「登录成功但每个请求 401」，排障成本极高（红队 R-2 实测：
	// 128 个 35 字符权限码 ⇒ token 6744 字节 > maxClaimsBytes 对应的载荷上限）。
	if cerr := c.checkTokenSize(token, claims); cerr != nil {
		return nil, "", cerr
	}
	return claims, token, nil
}

// checkTokenSize 保证「Issue 产出的一定能被 Verify 接受」。
//
// 只检查**载荷长度**，不检查 token 总长——后者在签发侧**数学上不可达**：
// 载荷 ≤ 4096 字节 ⇒ base64 段 ≈ 5464 字符 ⇒ token ≈ 5464+36+1+43 ≈ 5.5KB，
// 恒小于 maxTokenLen=8192。写一个永远不触发的检查是死代码，
// 会让「这条拒绝路径被测试钉住」成为假象（红队 A-3 实测：删掉它测试仍绿）。
//
// 总长的真正防线在 Verify 侧（那里没有载荷上限的前置约束）。
func (c *codec) checkTokenSize(_ string, claims *Claims) error {
	pb, err := json.Marshal(claims)
	if err != nil {
		return fmt.Errorf("authz: 序列化载荷失败: %w", err)
	}
	if len(pb) > maxClaimsBytes {
		return fmt.Errorf("authz: 签发载荷 %d 字节超过上限 %d（请减少 scope 数量或缩短 scope 长度）",
			len(pb), maxClaimsBytes)
	}
	return nil
}

// parse 校验签名与声明，返回已验证载荷。
//
// 校验顺序：结构 → 算法（只允许 HS256）→ 签名 → 声明 → 过期。
// 认证类失败统一映射为 IDN_UNAUTHENTICATED（过期单独映射 IDN_TOKEN_EXPIRED），
// 具体原因只进错误 cause 供日志，且绝不包含 token 原文。
func (c *codec) parse(token string, now time.Time) (*Claims, error) {
	claims, err := c.parseAndVerifySignature(token)
	if err != nil {
		return nil, err
	}
	if cerr := c.validateClaims(claims, now); cerr != nil {
		return nil, cerr
	}
	return claims, nil
}

// parseAndVerifySignature 解析紧凑序列化并校验签名。
//
// **长度上限在切分与解码之前检查**：未认证路径上的内存放大 DoS 只能靠前置拒绝挡住。
func (c *codec) parseAndVerifySignature(token string) (*Claims, error) {
	if len(token) > maxTokenLen {
		return nil, unauthenticated(fmt.Errorf("authz: token 长度 %d 超过上限 %d", len(token), maxTokenLen))
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, unauthenticated(errors.New("authz: token 段数不是 3"))
	}

	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, unauthenticated(errors.New("authz: 头部不是合法 base64url"))
	}
	var h jwtHeader
	err = json.Unmarshal(headerRaw, &h)
	if err != nil {
		return nil, unauthenticated(errors.New("authz: 头部不是合法 JSON"))
	}
	// 算法由服务端固定，绝不由 token 自述决定：none / RS256 / HS512 一律拒绝
	if h.Alg != algHS256 {
		// 不回显 h.Alg 原值：它来自未认证方，会被写进日志（红队 A-6）
		return nil, unauthenticated(errors.New("authz: 不允许的算法（仅接受 HS256）"))
	}
	if h.Typ != headerTyp {
		return nil, unauthenticated(errors.New("authz: 不允许的 header typ（仅接受 JWT）"))
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, unauthenticated(errors.New("authz: 签名不是合法 base64url"))
	}
	want, err := c.mac([]byte(parts[0] + "." + parts[1]))
	if err != nil {
		return nil, err
	}
	if !hmac.Equal(sig, want) {
		return nil, unauthenticated(errors.New("authz: 签名不匹配"))
	}

	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, unauthenticated(errors.New("authz: 载荷不是合法 base64url"))
	}
	// 解码后再挡一次：base64 膨胀率 ~4/3，但攻击者可用超长 base64 段绕过总长度检查的切片边界
	if len(payloadRaw) > maxClaimsBytes {
		return nil, unauthenticated(fmt.Errorf("authz: 载荷长度 %d 超过上限 %d", len(payloadRaw), maxClaimsBytes))
	}
	var claims Claims
	err = json.Unmarshal(payloadRaw, &claims)
	if err != nil {
		return nil, unauthenticated(errors.New("authz: 载荷不是合法 JSON"))
	}
	return &claims, nil
}

// validateClaims 校验签名之后的声明语义。
func (c *codec) validateClaims(cl *Claims, now time.Time) error {
	if cl.Subject == "" {
		return unauthenticated(errors.New("authz: 缺少 sub"))
	}
	if len(cl.Subject) > maxSubjectLen {
		return unauthenticated(fmt.Errorf("authz: sub 长度 %d 超过上限 %d", len(cl.Subject), maxSubjectLen))
	}
	if cl.Type != TypAdmin && cl.Type != TypClient {
		// 不回显 cl.Type：它来自未认证载荷（第一道 N-2）
		return unauthenticated(errors.New("authz: 未知的主体类型（仅接受 admin/client）"))
	}
	if !validJTI(cl.ID) {
		return unauthenticated(errors.New("authz: jti 缺失或格式非法"))
	}
	if len(cl.Scopes) > maxScopes {
		return unauthenticated(fmt.Errorf("authz: scope 数量 %d 超过上限 %d", len(cl.Scopes), maxScopes))
	}
	if cl.Issuer != c.issuer {
		// 同上：iss 来自载荷，不回显
		return unauthenticated(errors.New("authz: issuer 不匹配"))
	}
	if cl.ExpiresAt <= cl.IssuedAt {
		return unauthenticated(errors.New("authz: exp 不晚于 iat"))
	}
	if cl.IssuedAt > now.Add(clockSkew).Unix() {
		return unauthenticated(errors.New("authz: iat 超前于服务端时间"))
	}
	if now.Unix() >= cl.ExpiresAt {
		return errs.New(errs.CodeIDNTokenExpired, "")
	}
	return nil
}

// jwtHeader 是 JOSE header（字段顺序固定，保证签名字节可复现）。
type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

// sign 序列化并签名，返回紧凑序列化 token。
func (c *codec) sign(claims *Claims) (string, error) {
	hb, err := json.Marshal(jwtHeader{Alg: algHS256, Typ: headerTyp})
	if err != nil {
		return "", fmt.Errorf("authz: 序列化头部失败: %w", err)
	}
	pb, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("authz: 序列化载荷失败: %w", err)
	}
	signingInput := encoded(hb) + "." + encoded(pb)
	sig, err := c.mac([]byte(signingInput))
	if err != nil {
		return "", err
	}
	return signingInput + "." + encoded(sig), nil
}

// mac 计算 HMAC-SHA256。
func (c *codec) mac(payload []byte) ([]byte, error) {
	mac := hmac.New(sha256.New, c.secret)
	// hash.Hash.Write 文档保证永不返回错误，显式处理只为满足 errcheck。
	if _, err := mac.Write(payload); err != nil {
		return nil, fmt.Errorf("authz: 计算签名失败: %w", err)
	}
	return mac.Sum(nil), nil
}

// encoded 是 JWS 要求的无填充 base64url。
func encoded(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// newJTI 生成 128 bit 随机 jti（crypto/rand，禁止 math/rand）。
func newJTI() (string, error) {
	var b [jtiBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("authz: 生成 jti 失败: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// validJTI 校验 jti 字符集，顺带防止其作为 Redis key 时注入非法字符。
func validJTI(s string) bool {
	if s == "" || len(s) > jtiMaxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// unauthenticated 统一构造 401，具体原因只进 cause（供日志），不对外暴露。
func unauthenticated(cause error) error {
	return errs.New(errs.CodeIDNUnauthenticated, "").WithCause(cause)
}
