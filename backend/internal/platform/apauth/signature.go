// Package apauth 实现开放 API 的 HMAC-SHA256 签名鉴权。
//
// # 为什么不用 JWT
//
// `/api/v1/open/*` 面向第三方集成商：它们没有用户会话，持有的是一对
// `api_id` + `secret`。请求头形如：
//
//	Authorization: CAIWU-HMAC-SHA256 api_id=<id>, timestamp=<unix>, nonce=<rand>, signature=<hex>
//
// # 规范串（与旧实现逐字一致，见 old_backend/app/Http/Middleware/AuthenticateOpenApi.php:217）
//
//	METHOD\n
//	/path\n
//	canonical_query\n
//	host\n
//	timestamp\n
//	nonce\n
//	sha256(body)
//
// 用 `\n` 连接 7 段（含末尾 body 摘要），HMAC-SHA256 后转小写 hex。
//
// # 判定顺序不可调换
//
// 旧实现踩过的坑，Go 版必须保留同样的顺序：
//  1. 先验签，**再**消费 nonce。反过来的话，攻击者窃听/猜中一个合法 nonce
//     抢先发出同 nonce 的错签名请求，就能把用户的真实请求判成重放——
//     一条零成本的拒绝服务路径。
//  2. 时间戳检查在验签之前：时钟漂移是最常见的接入问题，先报它能省掉
//     大量「签名对不上」的无效排查。
//  3. 所有失败对外统一 401（nonce 重复除外，是 409），不区分「密钥不存在」
//     与「签名错误」——区分会泄露密钥是否有效。
package apauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Scheme 是 Authorization 头的前缀。
const Scheme = "CAIWU-HMAC-SHA256"

var (
	// signaturePattern 校验签名是 64 位小写 hex（sha256 的输出长度）。
	signaturePattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// timestampPattern 校验时间戳是纯数字（不接受负号与小数）。
	timestampPattern = regexp.MustCompile(`^[0-9]+$`)
)

// Credentials 是从 Authorization 头解析出的四元组。
type Credentials struct {
	APIID     string
	Timestamp int64
	Nonce     string
	Signature string
}

// ErrMalformedAuth 表示 Authorization 头格式不合规。
//
// 与「签名错误」分开是为了日志可读；**对外响应必须一致**（都是 401），
// 否则攻击者能据此判断自己离正确格式还差多远。
var ErrMalformedAuth = errors.New("apauth: Authorization 头格式不合规")

// ParseAuthorization 解析 `CAIWU-HMAC-SHA256 api_id=..., timestamp=..., nonce=..., signature=...`。
//
// 任何格式偏差都返回 ErrMalformedAuth：宁可让接入方按文档重拼，
// 也不要试图「猜他想表达什么」——猜错会变成验签失败，更难排查。
func ParseAuthorization(header string) (*Credentials, error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return nil, ErrMalformedAuth
	}
	// 前缀区分大小写：scheme 是协议的一部分，随意的容忍会让客户端实现
	// 养成坏习惯，跨语言对接时更难统一。
	if !strings.HasPrefix(header, Scheme+" ") {
		return nil, ErrMalformedAuth
	}
	payload := strings.TrimSpace(strings.TrimPrefix(header, Scheme+" "))
	if payload == "" {
		return nil, ErrMalformedAuth
	}

	parts := map[string]string{}
	for _, segment := range strings.Split(payload, ",") {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			continue
		}
		key, val, ok := strings.Cut(segment, "=")
		if !ok {
			return nil, ErrMalformedAuth
		}
		// key 统一小写：不同语言的客户端对 header 字段名的大小写习惯不同，
		// 值必须原样保留（nonce/signature 区分大小写）。
		parts[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(val)
	}

	apiID := parts["api_id"]
	tsRaw := parts["timestamp"]
	nonce := parts["nonce"]
	sig := strings.ToLower(parts["signature"])

	if apiID == "" || tsRaw == "" || nonce == "" || sig == "" {
		return nil, ErrMalformedAuth
	}
	if !timestampPattern.MatchString(tsRaw) {
		return nil, ErrMalformedAuth
	}
	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return nil, ErrMalformedAuth
	}
	if !signaturePattern.MatchString(sig) {
		return nil, ErrMalformedAuth
	}
	return &Credentials{APIID: apiID, Timestamp: ts, Nonce: nonce, Signature: sig}, nil
}

// CanonicalString 构造待签名规范串。
//
// rawQuery 必须是**原始查询串**（`r.URL.RawQuery`），不能是解析后再序列化的结果：
// 解析会丢失「同名参数顺序」「未编码字符」等细节，客户端按原样签名就永远验不过。
//
// bodyDigest 是请求体的 sha256 hex；GET 等无体请求传空串的摘要
// （sha256("") 的固定值），与旧实现一致。
func CanonicalString(method, path, rawQuery, host string, timestamp int64, nonce, bodyDigest string) string {
	return strings.Join([]string{
		strings.ToUpper(method),
		"/" + strings.TrimLeft(path, "/"),
		CanonicalQuery(rawQuery),
		strings.ToLower(host),
		strconv.FormatInt(timestamp, 10),
		nonce,
		bodyDigest,
	}, "\n")
}

// CanonicalQuery 规范化查询串：按 key 字典序、同 key 按值排序，RFC3986 编码后以 & 拼接。
//
// 无 query 时返回空串，规范串里**保留那一行空行**（与文档示例一致）。
func CanonicalQuery(rawQuery string) string {
	rawQuery = strings.TrimSpace(strings.TrimPrefix(rawQuery, "?"))
	if rawQuery == "" {
		return ""
	}

	type pair struct{ k, v string }
	var pairs []pair
	for _, segment := range strings.Split(rawQuery, "&") {
		if segment == "" {
			continue
		}
		k, v, _ := strings.Cut(segment, "=")
		pairs = append(pairs, pair{k: rfc3986Decode(k), v: rfc3986Decode(v)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})

	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(rfc3986Encode(p.k))
		b.WriteByte('=')
		b.WriteString(rfc3986Encode(p.v))
	}
	return b.String()
}

// BodyDigest 返回请求体的 sha256 小写 hex。
func BodyDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Verify 校验签名。
//
// **必须用 hmac.Equal**：普通的 `==` 会在第一个不同字节返回，
// 攻击者能通过响应时间差逐字节猜出正确签名。
func Verify(secret []byte, canonical, providedSig string) bool {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(canonical))
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(strings.ToLower(providedSig)))
}

// SkewTolerance 是允许的时间戳偏差（默认 5 分钟）。
//
// 5 分钟对 NTP 不准的集成商已足够宽松；再放大就等于给重放攻击开窗。
const SkewTolerance = 5 * time.Minute

// CheckTimestamp 校验时间戳是否在允许窗口内。
func CheckTimestamp(ts int64, now time.Time) bool {
	diff := now.Unix() - ts
	if diff < 0 {
		diff = -diff
	}
	return diff <= int64(SkewTolerance/time.Second)
}

// rfc3986Encode 按 RFC 3986 编码（空格转 %20，不是 +）。
func rfc3986Encode(s string) string {
	var b strings.Builder
	const upperhex = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isUnreserved(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperhex[c>>4])
		b.WriteByte(upperhex[c&0x0f])
	}
	return b.String()
}

func isUnreserved(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~'
}

// rfc3986Decode 解码百分号编码；非法序列原样保留（不报错）。
func rfc3986Decode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := fromHex(s[i+1])
			lo, ok2 := fromHex(s[i+2])
			if ok1 && ok2 {
				b.WriteByte(hi<<4 | lo)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func fromHex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}
