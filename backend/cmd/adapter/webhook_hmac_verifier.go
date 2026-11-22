package adapter

// 实名回调的 HMAC-SHA256 验签器。
//
// # 覆盖的签名方式
//
// 最常见的回调验签形态：服务商对「原始报文」做 HMAC-SHA256，把十六进制
// 或 base64 结果放进某个请求头。本实现支持这两种编码，以及可选的
// 「时间戳参与签名」与「时间窗校验」。
//
// 参数全部来自部署配置（密钥、头名、编码、时间窗），因此**同一个实现
// 能接不同的服务商**——只要对方是 HMAC 系，无需改代码。
//
// # 为什么只做 HMAC
//
// RSA/ECDSA 验签需要公钥与具体的签名格式（PKCS#1 v1.5 / PSS / 摘要算法），
// 各家不同且没有通用默认值。用错误的格式实现「看起来能验签」是最危险的
// 中间态：合法回调被拒、非法回调可能被放行。因此本实现只覆盖能用配置
// 完整描述的那一类；非 HMAC 服务商需要另写一个 `SignatureVerifier`。
//
// # 安全约束（逐条对应 webhooks.SignatureVerifier 的契约）
//
//   - **错误不回显**报文、签名或密钥：错误会进 401 的 cause 日志；
//   - 验签失败一律返回**同一个**错误（不区分缺签名 / 签名错 / 时间戳过期）——
//     区别对待就是给攻击者的信息；
//   - 用 `hmac.Equal` 恒定时间比较，防时序侧信道；
//   - 读报文上限由 `webhooks.MaxCallbackBodyBytes` 保证（本层不再重复限制）。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/webhooks"
)

// ErrSignatureMismatch 是验签失败的统一错误。
//
// **只有这一个**：缺签名、编码错、签名不匹配、时间戳过期全部归到它。
// 调用方据此回 401，不向外部透露具体原因。
var ErrSignatureMismatch = errors.New("adapter: 回调签名验证失败")

// HMACVerifierConfig 是验签器的配置。
type HMACVerifierConfig struct {
	// Secret 是共享密钥（必填）。空密钥会让任何人都能伪造签名。
	Secret string
	// SignatureHeader 是承载签名的请求头名（必填），如 `X-Signature`。
	SignatureHeader string
	// Encoding 是签名编码：`hex`（默认）或 `base64`。
	Encoding string
	// TimestampHeader 是可选的签名时间戳头名。为空表示服务商不提供。
	TimestampHeader string
	// TimestampSkew 是允许的时间窗（时间戳头非空时生效）。
	//
	// 零值用 5 分钟：太短会让时钟偏差导致合法回调被拒，太长等于放弃
	// 重放保护。
	TimestampSkew time.Duration
	// IncludeTimestampInPayload 为 true 时，签名对象是「时间戳 + 报文」的拼接。
	//
	// 部分服务商用这种形态把时间戳纳入签名范围（否则时间戳可被单独篡改）。
	// 拼接方式由服务商文档定义，本实现采用最常见的「时间戳字符串直接前置」。
	IncludeTimestampInPayload bool
}

// HMACVerifier 实现 `webhooks.SignatureVerifier`。
type HMACVerifier struct {
	secret          []byte
	signatureHeader string
	encoding        string
	timestampHeader string
	skew            time.Duration
	includeTS       bool
	clock           func() time.Time
}

// NewHMACVerifier 构造。
//
// 配置不完整即拒绝：**不能降级成「总是通过」**。一个「配错了就放行」的
// 验签器比没有验签器更糟——它会让人以为回调是可信的。
func NewHMACVerifier(cfg HMACVerifierConfig) (*HMACVerifier, error) {
	secret := strings.TrimSpace(cfg.Secret)
	if secret == "" {
		return nil, errors.New("adapter: 回调验签密钥不能为空")
	}
	// 过短的密钥可被暴力破解，而伪造回调意味着可以伪造实名结果。
	const minSecretLen = 16
	if len(secret) < minSecretLen {
		return nil, fmt.Errorf("adapter: 回调验签密钥至少 %d 字节（当前 %d）", minSecretLen, len(secret))
	}
	header := strings.TrimSpace(cfg.SignatureHeader)
	if header == "" {
		return nil, errors.New("adapter: 回调验签必须指定签名请求头名")
	}
	encoding := strings.ToLower(strings.TrimSpace(cfg.Encoding))
	switch encoding {
	case "", "hex":
		encoding = "hex"
	case "base64":
	default:
		return nil, fmt.Errorf("adapter: 不支持的签名编码 %q（只支持 hex / base64）", cfg.Encoding)
	}
	tsHeader := strings.TrimSpace(cfg.TimestampHeader)
	skew := cfg.TimestampSkew
	if tsHeader != "" && skew <= 0 {
		skew = 5 * time.Minute
	}
	return &HMACVerifier{
		secret:          []byte(secret),
		signatureHeader: header,
		encoding:        encoding,
		timestampHeader: tsHeader,
		skew:            skew,
		includeTS:       cfg.IncludeTimestampInPayload,
		clock:           time.Now,
	}, nil
}

var _ webhooks.SignatureVerifier = (*HMACVerifier)(nil)

// Verify 校验一次回调的签名。
//
// 任何失败都返回 `ErrSignatureMismatch`（统一错误，不区分原因）。
func (v *HMACVerifier) Verify(_ context.Context, rc *webhooks.RequestContext, body []byte) error {
	if v == nil {
		return ErrSignatureMismatch
	}
	if rc == nil || rc.Header == nil {
		return ErrSignatureMismatch
	}

	provided := strings.TrimSpace(rc.Header.Get(v.signatureHeader))
	if provided == "" {
		return ErrSignatureMismatch
	}
	decoded, ok := decodeSignature(provided, v.encoding)
	if !ok {
		return ErrSignatureMismatch
	}

	payload := body
	if v.timestampHeader != "" {
		rawTS := strings.TrimSpace(rc.Header.Get(v.timestampHeader))
		if rawTS == "" {
			return ErrSignatureMismatch
		}
		// 时间窗校验：拒绝过旧/过新的回调，限制重放窗口。
		//
		// 时间戳可解析失败也要拒绝——不能因为「格式怪」就跳过校验。
		ts, perr := strconv.ParseInt(rawTS, 10, 64)
		if perr != nil {
			return ErrSignatureMismatch
		}
		now := v.clock().Unix()
		diff := now - ts
		if diff < 0 {
			diff = -diff
		}
		if diff > int64(v.skew/time.Second) {
			return ErrSignatureMismatch
		}
		if v.includeTS {
			payload = append([]byte(rawTS), body...)
		}
	}

	mac := hmac.New(sha256.New, v.secret)
	mac.Write(payload)
	expected := mac.Sum(nil)

	// hmac.Equal 是恒定时间比较：用 bytes.Equal 会让攻击者通过响应时间
	// 逐字节猜出正确签名。
	if !hmac.Equal(expected, decoded) {
		return ErrSignatureMismatch
	}
	return nil
}

// decodeSignature 把请求头里的签名解成原始字节。
func decodeSignature(raw, encoding string) ([]byte, bool) {
	switch encoding {
	case "base64":
		b, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			// 兼容 URL-safe 变体（部分服务商用）。
			b, err = base64.URLEncoding.DecodeString(raw)
			if err != nil {
				return nil, false
			}
		}
		return b, true
	default:
		b, err := hex.DecodeString(strings.ToLower(raw))
		if err != nil {
			return nil, false
		}
		return b, true
	}
}

// 编译期断言：显式使用 http 包，避免误删 import（RequestContext 的定义依赖它）。
var _ http.Header = http.Header{}
