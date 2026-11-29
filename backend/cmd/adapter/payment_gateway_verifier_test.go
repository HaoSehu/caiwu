package adapter

// 支付回调验签器的负向/正向不变量：
//   - 篡改 1 字节必拒；
//   - 未配置必拒（ErrCallbackUnavailable → 5xx）；
//   - 真实签名通过，且微信密文能解出幂等键。

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/platform/config"
)

func newRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成 RSA 密钥失败: %v", err)
	}
	return key
}

func publicKeyPEM(t *testing.T, key *rsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal 公钥失败: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func selfSignedCert(t *testing.T, key *rsa.PrivateKey) (*x509.Certificate, string) {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(0x2A),
		Subject:               pkix.Name{CommonName: "wechatpay-platform-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("自签证书失败: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("解析自签证书失败: %v", err)
	}
	return cert, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func alipayBody(t *testing.T, key *rsa.PrivateKey) []byte {
	t.Helper()
	values := url.Values{
		"app_id":       {"2021000000000000"},
		"trade_no":     {"2026112822001"},
		"out_trade_no": {"INV-1"},
		"total_amount": {"99.00"},
		"trade_status": {"TRADE_SUCCESS"},
	}
	digest := sha256.Sum256([]byte(alipaySigningContent(values)))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("支付宝签名失败: %v", err)
	}
	values.Set("sign", base64.StdEncoding.EncodeToString(sig))
	values.Set("sign_type", "RSA2")
	return []byte(values.Encode())
}

func TestAlipayVerifierAcceptsRealSignatureAndRejectsTamper(t *testing.T) {
	key := newRSAKey(t)
	v, err := NewPaymentCallbackVerifier(config.PaymentConfig{AlipayPublicKey: publicKeyPEM(t, key)})
	if err != nil {
		t.Fatalf("构造验签器失败: %v", err)
	}

	body := alipayBody(t, key)
	if err := v.Verify(context.Background(), billing.ChannelAlipay, http.Header{}, body); err != nil {
		t.Fatalf("真实签名应通过，实际 %v", err)
	}

	tampered := bytes.Replace(body, []byte("99.00"), []byte("98.00"), 1)
	if err := v.Verify(context.Background(), billing.ChannelAlipay, http.Header{}, tampered); err == nil {
		t.Fatal("篡改金额后必须验签失败")
	}
}

func TestAlipayVerifierRejectsMissingOrWrongSignType(t *testing.T) {
	key := newRSAKey(t)
	v, err := NewPaymentCallbackVerifier(config.PaymentConfig{AlipayPublicKey: publicKeyPEM(t, key)})
	if err != nil {
		t.Fatalf("构造验签器失败: %v", err)
	}

	body := alipayBody(t, key)
	values, err := url.ParseQuery(string(body))
	if err != nil {
		t.Fatalf("解析表单失败: %v", err)
	}
	values.Set("sign_type", "RSA")
	if err := v.Verify(context.Background(), billing.ChannelAlipay, http.Header{}, []byte(values.Encode())); err == nil {
		t.Fatal("sign_type=RSA 必须被拒绝（仅接受 RSA2）")
	}

	values.Del("sign")
	values.Set("sign_type", "RSA2")
	if err := v.Verify(context.Background(), billing.ChannelAlipay, http.Header{}, []byte(values.Encode())); err == nil {
		t.Fatal("缺 sign 必须被拒绝")
	}
}

type wechatFixture struct {
	verifier *ConfiguredCallbackVerifier
	body     []byte
	headers  http.Header
	apiKey   []byte
}

func newWechatFixture(t *testing.T, timestamp int64) *wechatFixture {
	t.Helper()
	key := newRSAKey(t)
	cert, certPEM := selfSignedCert(t, key)
	apiKey := []byte("0123456789abcdef0123456789abcdef")

	plain, err := json.Marshal(map[string]any{
		"transaction_id": "420000123",
		"out_trade_no":   "INV-1",
		"trade_state":    "SUCCESS",
	})
	if err != nil {
		t.Fatalf("marshal resource 失败: %v", err)
	}
	block, err := aes.NewCipher(apiKey)
	if err != nil {
		t.Fatalf("构造 AES: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("构造 GCM: %v", err)
	}
	nonce := []byte("abcdefghijkl")
	ciphertext := gcm.Seal(nil, nonce, plain, []byte("transaction"))

	payload, err := json.Marshal(map[string]any{
		"id":         "evt-1",
		"event_type": "TRANSACTION.SUCCESS",
		"resource": map[string]any{
			"algorithm":       "AEAD_AES_256_GCM",
			"ciphertext":      base64.StdEncoding.EncodeToString(ciphertext),
			"nonce":           string(nonce),
			"associated_data": "transaction",
		},
	})
	if err != nil {
		t.Fatalf("marshal payload 失败: %v", err)
	}

	ts := strconv.FormatInt(timestamp, 10)
	headerNonce := "nonce-12345"
	message := ts + "\n" + headerNonce + "\n" + string(payload) + "\n"
	digest := sha256.Sum256([]byte(message))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("微信签名失败: %v", err)
	}

	headers := http.Header{}
	headers.Set("Wechatpay-Timestamp", ts)
	headers.Set("Wechatpay-Nonce", headerNonce)
	headers.Set("Wechatpay-Signature", base64.StdEncoding.EncodeToString(sig))
	headers.Set("Wechatpay-Serial", cert.SerialNumber.Text(16))

	raw, err := NewPaymentCallbackVerifier(config.PaymentConfig{
		WechatAPIv3Key:     string(apiKey),
		WechatPlatformCert: certPEM,
	})
	if err != nil {
		t.Fatalf("构造微信验签器失败: %v", err)
	}
	configured, ok := raw.(*ConfiguredCallbackVerifier)
	if !ok {
		t.Fatalf("配置完整时应收敛为 *ConfiguredCallbackVerifier，实际 %T", raw)
	}
	return &wechatFixture{verifier: configured, body: payload, headers: headers, apiKey: apiKey}
}

func TestWechatVerifierAcceptsRealSignatureAndRejectsTamper(t *testing.T) {
	f := newWechatFixture(t, time.Now().Unix())

	if err := f.verifier.Verify(context.Background(), billing.ChannelWechat, f.headers, f.body); err != nil {
		t.Fatalf("真实签名应通过，实际 %v", err)
	}

	tampered := bytes.Replace(f.body, []byte("TRANSACTION.SUCCESS"), []byte("TRANSACTION.CLOSED"), 1)
	if err := f.verifier.Verify(context.Background(), billing.ChannelWechat, f.headers, tampered); err == nil {
		t.Fatal("篡改 body 后必须验签失败")
	}
}

func TestWechatVerifierRejectsStaleTimestamp(t *testing.T) {
	f := newWechatFixture(t, time.Now().Add(-10*time.Minute).Unix())
	err := f.verifier.Verify(context.Background(), billing.ChannelWechat, f.headers, f.body)
	if err == nil {
		t.Fatal("超过 ±5 分钟窗口的回调必须被拒绝")
	}
}

func TestWechatNormalizeDecryptsResource(t *testing.T) {
	f := newWechatFixture(t, time.Now().Unix())
	plain, err := f.verifier.Normalize(context.Background(), billing.ChannelWechat, f.headers, f.body)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(plain, &payload); err != nil {
		t.Fatalf("解密结果不是 JSON: %v（%s）", err, plain)
	}
	if payload["transaction_id"] != "420000123" {
		t.Fatalf("解密结果缺 transaction_id：%v", payload)
	}
}

func TestUnconfiguredVerifierFailsClosedAsUnavailable(t *testing.T) {
	v, err := NewPaymentCallbackVerifier(config.PaymentConfig{})
	if err != nil {
		t.Fatalf("空配置不应报错: %v", err)
	}
	verifyErr := v.Verify(context.Background(), billing.ChannelAlipay, http.Header{}, nil)
	if !errors.Is(verifyErr, billing.ErrCallbackUnavailable) {
		t.Fatalf("未配置必须以 ErrCallbackUnavailable 拒绝，实际 %v", verifyErr)
	}
}

func TestConfiguredVerifierKeepsUnconfiguredChannelClosed(t *testing.T) {
	key := newRSAKey(t)
	v, err := NewPaymentCallbackVerifier(config.PaymentConfig{AlipayPublicKey: publicKeyPEM(t, key)})
	if err != nil {
		t.Fatalf("构造验签器失败: %v", err)
	}
	verifyErr := v.Verify(context.Background(), billing.ChannelWechat, http.Header{}, []byte(`{}`))
	if !errors.Is(verifyErr, billing.ErrCallbackUnavailable) {
		t.Fatalf("只配支付宝时微信必须 fail-closed，实际 %v", verifyErr)
	}
}

func TestPaymentVerifierRejectsBadKeyMaterial(t *testing.T) {
	_, err := NewPaymentCallbackVerifier(config.PaymentConfig{AlipayPublicKey: "not-a-key"})
	if err == nil {
		t.Fatal("非法公钥必须在装配期失败（不允许带病启动）")
	}
	_, err = NewPaymentCallbackVerifier(config.PaymentConfig{
		WechatAPIv3Key:     "short",
		WechatPlatformCert: "not-a-cert",
	})
	if err == nil {
		t.Fatal("非法微信配置必须在装配期失败")
	}
}

// ── 通道验签器注册表（插件凭据路径） ─────────────────────────────────────

// stubChannelVerifier 是记录调用的验签器替身。
type stubChannelVerifier struct {
	calls  int
	result error
}

func (s *stubChannelVerifier) Verify(context.Context, billing.PaymentChannel, http.Header, []byte) error {
	s.calls++
	return s.result
}

// TestRegisteredChannelVerifierIsUsed 未注册的通道 fail-closed；
// 注册后必须真的被调到（否则易支付回调永远 5xx 且无声）。
func TestRegisteredChannelVerifierIsUsed(t *testing.T) {
	v := &ConfiguredCallbackVerifier{}

	// 未注册：必须是「能力未配置」（5xx 语义），不是「验签失败」（401）。
	err := v.Verify(context.Background(), billing.ChannelYipay, nil, []byte("x"))
	if !errors.Is(err, billing.ErrCallbackUnavailable) {
		t.Fatalf("未注册通道应 fail-closed 为 ErrCallbackUnavailable，实际 %v", err)
	}

	stub := &stubChannelVerifier{}
	if rerr := v.RegisterChannelVerifier(billing.ChannelYipay, stub); rerr != nil {
		t.Fatalf("RegisterChannelVerifier: %v", rerr)
	}
	if err := v.Verify(context.Background(), billing.ChannelYipay, nil, []byte("x")); err != nil {
		t.Fatalf("注册后应委托给替身: %v", err)
	}
	if stub.calls != 1 {
		t.Fatalf("替身应被调用 1 次，实际 %d", stub.calls)
	}
}

// TestRegisterChannelVerifierRejects 三类非法注册。
func TestRegisterChannelVerifierRejects(t *testing.T) {
	v := &ConfiguredCallbackVerifier{}
	if err := v.RegisterChannelVerifier(billing.ChannelAlipay, &stubChannelVerifier{}); err == nil {
		t.Fatal("支付宝通道由环境变量决定，不得注册")
	}
	if err := v.RegisterChannelVerifier(billing.ChannelYipay, nil); err == nil {
		t.Fatal("nil 验签器必须拒绝")
	}
	if err := v.RegisterChannelVerifier(billing.ChannelYipay, &stubChannelVerifier{}); err != nil {
		t.Fatalf("首次注册应成功: %v", err)
	}
	if err := v.RegisterChannelVerifier(billing.ChannelYipay, &stubChannelVerifier{}); err == nil {
		t.Fatal("重复注册必须拒绝")
	}
}

// TestEmptyConfigVerifierStillSupportsRegistration 空环境配置时
// NewPaymentCallbackVerifier 必须返回可注册的分派器。
//
// 这是接线正确性的关键：若它返回 UnconfiguredCallbackVerifier，
// 易支付验签器会注册失败而**不报错**，表现为「回调永远 5xx」。
func TestEmptyConfigVerifierStillSupportsRegistration(t *testing.T) {
	built, err := NewPaymentCallbackVerifier(config.PaymentConfig{})
	if err != nil {
		t.Fatalf("空配置不应报错: %v", err)
	}
	disp, ok := built.(*ConfiguredCallbackVerifier)
	if !ok {
		t.Fatalf("空配置应返回可注册的分派器，实际 %T", built)
	}
	if rerr := disp.RegisterChannelVerifier(billing.ChannelYipay, &stubChannelVerifier{}); rerr != nil {
		t.Fatalf("空配置下应可注册插件通道: %v", rerr)
	}
}
