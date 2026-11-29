package adapter

// 支付网关回调验签器：支付宝 RSA2（SHA256withRSA）与微信 APIv3（平台证书 +
// AES-256-GCM）。这是 `billing.CallbackVerifier` 的生产实现。
//
// 安全裁决（与 UnconfiguredCallbackVerifier 一脉相承）：
//   - 未配置的渠道返回 `billing.ErrCallbackUnavailable`（HTTP 500/5xx，网关重试），
//     绝不返回 nil——否则等于接受任意伪造回调；
//   - 验签失败返回普通错误（HTTP 401），只写审计、不推进业务；
//   - 所有密钥材料只在构造期解析一次，失败即让装配失败（生产不可带病启动）。

import (
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/platform/config"
)

// ConfiguredCallbackVerifier 按通道分派到支付宝 / 微信 / 插件验签器。
type ConfiguredCallbackVerifier struct {
	alipay *alipayVerifier
	wechat *wechatVerifier
	// extra 是配置体系之外的通道验签器（如易支付的插件凭据路径）。
	//
	// 支付宝/微信的密钥来自环境变量，构造时就确定；易支付的凭据存在
	// 插件配置表里，由装配层单独加载后注册到这里。用注册表而不是把
	// 易支付也写进 switch：后者会让「通道清单」有三份真相
	// （switch、callbackChannels、PaymentChannel 常量）。
	extra map[billing.PaymentChannel]billing.CallbackVerifier
}

var (
	_ billing.CallbackVerifier       = (*ConfiguredCallbackVerifier)(nil)
	_ billing.CallbackBodyNormalizer = (*ConfiguredCallbackVerifier)(nil)
)

// RegisterChannelVerifier 注册一个配置体系之外的通道验签器。
//
// 只在装配期调用一次（`cmd/api` 加载插件配置后）。重复注册同一通道
// 会被拒绝：两套验签器意味着「同一份回调可能按两条规则判定」，
// 其中一条通常是遗漏更新的旧实现。
func (v *ConfiguredCallbackVerifier) RegisterChannelVerifier(
	channel billing.PaymentChannel, verifier billing.CallbackVerifier,
) error {
	if v == nil {
		return errors.New("adapter: 验签分派器未初始化")
	}
	if verifier == nil {
		return fmt.Errorf("adapter: 通道 %s 的验签器不能为 nil", channel)
	}
	switch channel {
	case billing.ChannelAlipay, billing.ChannelWechat:
		return fmt.Errorf("adapter: 通道 %s 的验签器由环境变量配置决定，不得重复注册", channel)
	}
	if v.extra == nil {
		v.extra = make(map[billing.PaymentChannel]billing.CallbackVerifier, 2)
	}
	if _, exists := v.extra[channel]; exists {
		return fmt.Errorf("adapter: 通道 %s 的验签器已注册", channel)
	}
	v.extra[channel] = verifier
	return nil
}

// NewPaymentCallbackVerifier 构造生产验签器。
//
// 空配置返回 `UnconfiguredCallbackVerifier`（fail-closed，不阻塞启动）；
// 已配置但密钥/证书无法解析则返回错误，由装配层拒绝启动。
func NewPaymentCallbackVerifier(cfg config.PaymentConfig) (billing.CallbackVerifier, error) {
	alipayConfigured := cfg.AlipayVerifierConfigured()
	wechatConfigured := cfg.WechatVerifierConfigured()

	if !alipayConfigured && !wechatConfigured {
		// **仍然返回分派器而不是 Unconfigured**：易支付的验签器可能在
		// 之后经 RegisterChannelVerifier 挂进来，若这里返回一个不认
		// extra 的类型，注册就失效且不报错。分发器自身对未注册通道
		// 仍走 fail-closed，语义与 UnconfiguredCallbackVerifier 一致。
		return &ConfiguredCallbackVerifier{}, nil
	}

	v := &ConfiguredCallbackVerifier{}
	if alipayConfigured {
		key, err := parseRSAPublicKey(cfg.AlipayPublicKey)
		if err != nil {
			return nil, fmt.Errorf("adapter: 支付宝公钥解析失败（PAYMENT_ALIPAY_PUBLIC_KEY）: %w", err)
		}
		v.alipay = &alipayVerifier{
			appID:     strings.TrimSpace(cfg.AlipayAppID),
			publicKey: key,
		}
	} else if cfg.AlipayAny() {
		slog.Warn("支付配置不完整：支付宝验签器未启用（回调将 fail-closed）")
	}

	if wechatConfigured {
		if len(cfg.WechatAPIv3Key) != 32 {
			return nil, fmt.Errorf("adapter: PAYMENT_WECHAT_API_V3_KEY 必须是 32 字节，当前 %d", len(cfg.WechatAPIv3Key))
		}
		cert, key, err := parsePlatformCertificate(cfg.WechatPlatformCert)
		if err != nil {
			return nil, fmt.Errorf("adapter: 微信平台证书解析失败（PAYMENT_WECHAT_PLATFORM_CERT）: %w", err)
		}
		v.wechat = &wechatVerifier{
			apiV3Key:          []byte(cfg.WechatAPIv3Key),
			platformCert:      cert,
			platformPublicKey: key,
		}
	} else if cfg.WechatAny() {
		slog.Warn("支付配置不完整：微信验签器未启用（回调将 fail-closed）")
	}

	return v, nil
}

// Verify 按通道验签；未配置的通道仍 fail-closed。
func (v *ConfiguredCallbackVerifier) Verify(ctx context.Context, channel billing.PaymentChannel, headers http.Header, body []byte) error {
	switch channel {
	case billing.ChannelAlipay:
		if v.alipay == nil {
			return callbackUnavailable(channel)
		}
		return v.alipay.Verify(ctx, headers, body)
	case billing.ChannelWechat:
		if v.wechat == nil {
			return callbackUnavailable(channel)
		}
		return v.wechat.Verify(ctx, headers, body)
	default:
		if reg, ok := v.extra[channel]; ok {
			return reg.Verify(ctx, channel, headers, body)
		}
		return callbackUnavailable(channel)
	}
}

// Normalize 把微信 APIv3 的加密 resource 解成明文，供幂等键提取。
//
// 支付宝表单与已解密的报文原样返回；验签仍基于**原始 body**（审计也存原文），
// 本方法只影响后续的流水号提取。
func (v *ConfiguredCallbackVerifier) Normalize(_ context.Context, channel billing.PaymentChannel, _ http.Header, body []byte) ([]byte, error) {
	if channel != billing.ChannelWechat || v.wechat == nil {
		return body, nil
	}
	return v.wechat.DecryptResource(body)
}

// callbackUnavailable 构造「验签能力未配置」错误：HTTP 层映射为 5xx。
func callbackUnavailable(channel billing.PaymentChannel) error {
	return fmt.Errorf("%w: 通道 %s 的验签器未配置", billing.ErrCallbackUnavailable, channel)
}

// parseRSAPublicKey 解析 PEM 或裸 base64 的 RSA 公钥（PKIX / PKCS#1）。
func parseRSAPublicKey(raw string) (*rsa.PublicKey, error) {
	der, err := decodeKeyMaterial(raw)
	if err != nil {
		return nil, err
	}
	if key, err := x509.ParsePKIXPublicKey(der); err == nil {
		if rsaKey, ok := key.(*rsa.PublicKey); ok {
			return rsaKey, nil
		}
		return nil, errors.New("公钥不是 RSA 类型")
	}
	key, err := x509.ParsePKCS1PublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("既不是 PKIX 也不是 PKCS#1 公钥: %w", err)
	}
	return key, nil
}

// parsePlatformCertificate 解析 PEM 平台证书并取其 RSA 公钥。
func parsePlatformCertificate(raw string) (*x509.Certificate, *rsa.PublicKey, error) {
	der, err := decodeKeyMaterial(raw)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("证书解析失败: %w", err)
	}
	key, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, nil, errors.New("平台证书的公钥不是 RSA 类型")
	}
	return cert, key, nil
}

// decodeKeyMaterial 兼容 PEM 与裸 base64（旧配置常见两种形态）。
func decodeKeyMaterial(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("密钥材料为空")
	}
	if strings.Contains(trimmed, "-----BEGIN") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("PEM 解码失败")
		}
		return block.Bytes, nil
	}
	der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(trimmed), ""))
	if err != nil {
		return nil, fmt.Errorf("base64 解码失败: %w", err)
	}
	return der, nil
}

// ── 支付宝 ─────────────────────────────────────────────────────────────

type alipayVerifier struct {
	appID     string
	publicKey *rsa.PublicKey
}

// Verify 校验支付宝异步通知的 RSA2 签名。
func (v *alipayVerifier) Verify(_ context.Context, _ http.Header, body []byte) error {
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return fmt.Errorf("支付宝回调不是合法表单: %w", err)
	}
	sign := strings.TrimSpace(values.Get("sign"))
	if sign == "" {
		return errors.New("支付宝回调缺少 sign")
	}
	signType := strings.ToUpper(strings.TrimSpace(values.Get("sign_type")))
	if signType == "" {
		signType = "RSA2"
	}
	if signType != "RSA2" {
		return fmt.Errorf("支付宝回调 sign_type=%q，仅接受 RSA2", signType)
	}

	sig, err := base64.StdEncoding.DecodeString(sign)
	if err != nil {
		return fmt.Errorf("支付宝回调签名不是合法 base64: %w", err)
	}
	digest := sha256.Sum256([]byte(alipaySigningContent(values)))
	if err := rsa.VerifyPKCS1v15(v.publicKey, crypto.SHA256, digest[:], sig); err != nil {
		return errors.New("支付宝回调签名验证失败")
	}

	// 支付宝的 app_id 必须与本应用一致：防止同一公钥体系下别的应用的通知
	// 被当成本应用支付。未配置 app_id 时跳过（验签仍有效，但少一道隔离）。
	if v.appID != "" {
		got := strings.TrimSpace(values.Get("app_id"))
		if got == "" {
			return errors.New("支付宝回调缺少 app_id")
		}
		if got != v.appID {
			return fmt.Errorf("支付宝回调 app_id 不匹配（收到 %q）", got)
		}
	}
	return nil
}

// alipaySigningContent 构造参与签名的字符串：排除 sign/sign_type，
// 非空字段按 key 字典序拼成 `k=v&k=v`。值使用 URL 解码后的原文。
func alipaySigningContent(values url.Values) string {
	keys := make([]string, 0, len(values))
	for key, vals := range values {
		if key == "sign" || key == "sign_type" {
			continue
		}
		nonEmpty := false
		for _, val := range vals {
			if val != "" {
				nonEmpty = true
				break
			}
		}
		if nonEmpty {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)

	var b strings.Builder
	for i, key := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(values.Get(key))
	}
	return b.String()
}

// ── 微信 APIv3 ─────────────────────────────────────────────────────────

type wechatVerifier struct {
	apiV3Key          []byte
	platformCert      *x509.Certificate
	platformPublicKey *rsa.PublicKey
}

// wechatMaxClockSkew 是回调时间戳允许的偏移（正负 5 分钟）。
//
// 不设窗口等于允许无限期重放；窗口过紧会把网关的退避重试判成非法。
const wechatMaxClockSkew = 5 * time.Minute

// Verify 校验微信 APIv3 回调头签名。
func (v *wechatVerifier) Verify(_ context.Context, headers http.Header, body []byte) error {
	timestamp := strings.TrimSpace(headers.Get("Wechatpay-Timestamp"))
	nonce := strings.TrimSpace(headers.Get("Wechatpay-Nonce"))
	signature := strings.TrimSpace(headers.Get("Wechatpay-Signature"))
	serial := strings.TrimSpace(headers.Get("Wechatpay-Serial"))
	if timestamp == "" || nonce == "" || signature == "" {
		return errors.New("微信回调缺少 Wechatpay-Timestamp/Nonce/Signature")
	}

	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("微信回调时间戳不是整数: %q", timestamp)
	}
	if skew := time.Since(time.Unix(ts, 0)); skew > wechatMaxClockSkew || skew < -wechatMaxClockSkew {
		return fmt.Errorf("微信回调时间戳超出 ±%s 窗口（偏移 %s）", wechatMaxClockSkew, skew)
	}

	if serial != "" {
		want := strings.ToUpper(v.platformCert.SerialNumber.Text(16))
		if !strings.EqualFold(want, serial) {
			return fmt.Errorf("微信平台证书序列号不匹配（头 %q，证书 %q）", serial, want)
		}
	}

	sig, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return fmt.Errorf("微信回调签名不是合法 base64: %w", err)
	}
	message := timestamp + "\n" + nonce + "\n" + string(body) + "\n"
	digest := sha256.Sum256([]byte(message))
	if err := rsa.VerifyPKCS1v15(v.platformPublicKey, crypto.SHA256, digest[:], sig); err != nil {
		return errors.New("微信回调签名验证失败")
	}
	return nil
}

// wechatResource 是回调报文中的加密资源。
type wechatResource struct {
	Algorithm      string `json:"algorithm"`
	Ciphertext     string `json:"ciphertext"`
	Nonce          string `json:"nonce"`
	AssociatedData string `json:"associated_data"`
}

// DecryptResource 用 APIv3 密钥做 AES-256-GCM 解密。
//
// 报文没有 resource（例如已解密的测试报文）时原样返回，交给幂等键提取；
// algorithm 非 AEAD_AES_256_GCM 一律拒绝，避免用错算法的数据被当成明文。
func (v *wechatVerifier) DecryptResource(body []byte) ([]byte, error) {
	var payload struct {
		Resource *wechatResource `json:"resource"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("微信回调不是合法 JSON: %w", err)
	}
	if payload.Resource == nil || payload.Resource.Ciphertext == "" {
		return body, nil
	}
	if payload.Resource.Algorithm != "" && payload.Resource.Algorithm != "AEAD_AES_256_GCM" {
		return nil, fmt.Errorf("微信回调加密算法 %q 不在支持范围", payload.Resource.Algorithm)
	}

	ciphertext, err := base64.StdEncoding.DecodeString(payload.Resource.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("微信回调密文不是合法 base64: %w", err)
	}
	block, err := aes.NewCipher(v.apiV3Key)
	if err != nil {
		return nil, fmt.Errorf("微信 APIv3 密钥不可用: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("构造 AES-GCM 失败: %w", err)
	}
	plain, err := gcm.Open(nil, []byte(payload.Resource.Nonce), ciphertext, []byte(payload.Resource.AssociatedData))
	if err != nil {
		return nil, fmt.Errorf("微信回调解密失败: %w", err)
	}
	return plain, nil
}
