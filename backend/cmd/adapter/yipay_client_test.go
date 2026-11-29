package adapter

// 易支付客户端测试：签名串、下单、查询、回调验签、金额边界。
//
// 这些用例的重点不是「跑通」，而是钉死**签名串的每一个字节**：
// 签名是易支付协议里唯一「差一个字符就全挂」的部分，而它的规则
// （去 sign/sign_type、字典序、跳过空值、不 URL 编码）无法从类型系统约束。

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"caiwu/reconstruction/internal/billing"
)

// ── 签名串 ────────────────────────────────────────────────────────────────

// TestYipayCanonical 钉死待签名字符串的构造规则。
func TestYipayCanonical(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]string
		want string
	}{
		{
			name: "字典序 + 去 sign/sign_type + 跳过空值",
			in: map[string]string{
				"pid":          "1001",
				"money":        "1.00",
				"type":         "alipay",
				"sign":         "SHOULD-BE-EXCLUDED",
				"sign_type":    "MD5",
				"empty":        "",
				"a_first":      "x",
				"out_trade_no": "PY1",
			},
			want: "a_first=x&money=1.00&out_trade_no=PY1&pid=1001&type=alipay",
		},
		{
			name: "单字段",
			in:   map[string]string{"pid": "1"},
			want: "pid=1",
		},
		{
			name: "全被过滤",
			in:   map[string]string{"sign": "x", "sign_type": "MD5", "z": ""},
			want: "",
		},
		{
			// 对齐旧库：只跳过**严格空串**。纯空白值必须参与签名——
			// 若这里把它剔除，网关侧仍会把它算进待签串，验签必然失败。
			name: "纯空白值不被跳过",
			in:   map[string]string{"a": " ", "b": "	", "c": "x"},
			want: "a= &b=	&c=x",
		},
		{
			name: "值不做 URL 编码（中文原样）",
			in:   map[string]string{"name": "订单 支付", "pid": "1"},
			want: "name=订单 支付&pid=1",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := yipayCanonical(c.in); got != c.want {
				t.Fatalf("canonical\n got: %q\nwant: %q", got, c.want)
			}
		})
	}
}

// ── 金额 ──────────────────────────────────────────────────────────────────

// TestCentsToYuan 金额必须精确到分，且不经浮点。
func TestCentsToYuan(t *testing.T) {
	cases := []struct {
		cents int64
		want  string
	}{
		{100, "1.00"},
		{1, "0.01"},
		{10, "0.10"},
		{99, "0.99"},
		{5000000, "50000.00"},
		{123456, "1234.56"},
		{0, "0.00"},
		// 边界：取负会溢出回自身的极小值，必须仍得到正确的绝对值。
		{math.MinInt64, "-92233720368547758.08"},
	}
	for _, c := range cases {
		if got := centsToYuan(c.cents); got != c.want {
			t.Errorf("centsToYuan(%d) = %q, want %q", c.cents, got, c.want)
		}
	}
}

// ── MD5 下单 ──────────────────────────────────────────────────────────────

// TestYipayPrecreateMD5 断言请求体字段齐全、金额格式正确、签名可验。
func TestYipayPrecreateMD5(t *testing.T) {
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/mapi.php") {
			t.Errorf("下单应打到 mapi.php，实际 %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		gotForm, _ = url.ParseQuery(string(body))
		_, _ = w.Write([]byte(`{"code":1,"qrcode":"https://pay.example/qr?x=1"}`))
	}))
	defer srv.Close()

	c := mustYipayClient(t, YipayConfig{
		MerchantID:  "1001",
		APIEndpoint: srv.URL,
		SignType:    yipaySignMD5,
		MerchantKey: "secret-key",
		NotifyURL:   "https://api.example.com/cb",
	})

	p := &billing.Payment{
		PaymentNo:   "PY-1",
		Channel:     billing.ChannelYipay,
		AmountCents: 12345,
	}
	ctx := WithYipayRequestMeta(context.Background(), "1.2.3.4", "Mozilla/5.0 (iPhone)")
	payURL, err := c.Precreate(ctx, p)
	if err != nil {
		t.Fatalf("Precreate: %v", err)
	}
	if payURL != "https://pay.example/qr?x=1" {
		t.Fatalf("payURL = %q", payURL)
	}

	want := map[string]string{
		"pid":          "1001",
		"out_trade_no": "PY-1",
		"money":        "123.45",
		"notify_url":   "https://api.example.com/cb",
		"param":        "PY-1",
		"sign_type":    "MD5",
		"clientip":     "1.2.3.4",
	}
	for k, v := range want {
		if got := gotForm.Get(k); got != v {
			t.Errorf("表单字段 %s = %q, want %q", k, got, v)
		}
	}

	// 签名必须能按同一规则复算通过（用表单回传值重建）。
	rebuilt := map[string]string{}
	for k := range gotForm {
		rebuilt[k] = gotForm.Get(k)
	}
	wantSign := md5Hex(yipayCanonical(rebuilt) + "secret-key")
	if got := gotForm.Get("sign"); got != wantSign {
		t.Fatalf("sign = %q, want %q", got, wantSign)
	}
}

// TestYipayPrecreateWechatDevice 微信通道按 UA 选 device。
func TestYipayPrecreateWechatDevice(t *testing.T) {
	cases := []struct {
		ua     string
		device string
	}{
		{"Mozilla/5.0 (iPhone) MicroMessenger/8.0", "wechat"},
		{"Mozilla/5.0 (iPhone) Safari", "mobile"},
		{"Mozilla/5.0 (Windows NT 10.0)", "pc"},
		{"", "pc"},
	}
	for _, c := range cases {
		t.Run(c.ua, func(t *testing.T) {
			var form url.Values
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				form, _ = url.ParseQuery(string(body))
				_, _ = w.Write([]byte(`{"code":"1","payurl":"https://x/y"}`))
			}))
			defer srv.Close()
			cli := mustYipayClient(t, YipayConfig{
				MerchantID: "1", APIEndpoint: srv.URL, SignType: yipaySignMD5, MerchantKey: "k",
			})
			ctx := WithYipayRequestMeta(context.Background(), "1.1.1.1", c.ua)
			if _, err := cli.Precreate(ctx, &billing.Payment{
				PaymentNo: "P", Channel: billing.ChannelWechat, AmountCents: 100,
			}); err != nil {
				t.Fatalf("Precreate: %v", err)
			}
			if got := form.Get("device"); got != c.device {
				t.Errorf("device = %q, want %q", got, c.device)
			}
			if got := form.Get("type"); got != "wxpay" {
				t.Errorf("type = %q, want wxpay", got)
			}
		})
	}
}

// TestYipayPrecreateRejected 网关 code != 1 → 错误，且不含完整响应体。
func TestYipayPrecreateRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"msg":"商户不存在"}`))
	}))
	defer srv.Close()

	c := mustYipayClient(t, YipayConfig{
		MerchantID: "1", APIEndpoint: srv.URL, SignType: yipaySignMD5, MerchantKey: "k",
	})
	_, err := c.Precreate(context.Background(), &billing.Payment{
		PaymentNo: "P", Channel: billing.ChannelYipay, AmountCents: 100,
	})
	if err == nil {
		t.Fatal("网关拒绝时必须返回错误")
	}
	if !strings.Contains(err.Error(), "商户不存在") {
		t.Errorf("错误应包含网关 msg 摘要: %v", err)
	}
}

// TestYipayPrecreateMissingPayURL code=1 但四种链接字段全空 → 明确报错。
func TestYipayPrecreateMissingPayURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":1}`))
	}))
	defer srv.Close()
	c := mustYipayClient(t, YipayConfig{
		MerchantID: "1", APIEndpoint: srv.URL, SignType: yipaySignMD5, MerchantKey: "k",
	})
	_, err := c.Precreate(context.Background(), &billing.Payment{
		PaymentNo: "P", Channel: billing.ChannelYipay, AmountCents: 100,
	})
	if err == nil || !strings.Contains(err.Error(), "缺少支付链接") {
		t.Fatalf("应报『缺少支付链接』，实际 %v", err)
	}
}

// TestYipayPrecreateUnconfigured 未配置时返回 ErrCallbackUnavailable 语义（能力缺失）。
func TestYipayPrecreateUnconfigured(t *testing.T) {
	c := mustYipayClient(t, YipayConfig{})
	if c.Configured() {
		t.Fatal("空配置不应判为可用")
	}
	_, err := c.Precreate(context.Background(), &billing.Payment{
		PaymentNo: "P", Channel: billing.ChannelYipay, AmountCents: 100,
	})
	if !errors.Is(err, billing.ErrCallbackUnavailable) {
		t.Fatalf("未配置应包装 ErrCallbackUnavailable，实际 %v", err)
	}
}

// TestYipayEndpointResolution 具体 *.php 地址按同目录替换。
func TestYipayEndpointResolution(t *testing.T) {
	cases := map[string]string{
		"https://pay.example":           "https://pay.example/mapi.php",
		"https://pay.example/":          "https://pay.example/mapi.php",
		"https://pay.example/mapi.php":  "https://pay.example/mapi.php",
		"https://pay.example/api/x.php": "https://pay.example/api/mapi.php",
	}
	for in, want := range cases {
		c := &YipayClient{}
		if got := c.endpoint(YipayConfig{APIEndpoint: in}, "mapi.php"); got != want {
			t.Errorf("endpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

// ── 查询 ──────────────────────────────────────────────────────────────────

// TestYipayQueryUnverifiedSucceededDowngraded 未验签的 succeeded 必须降级为 pending。
//
// 这是 M-39 的核心：查询结果不验签就不能作为入账依据。
func TestYipayQueryUnverifiedSucceededDowngraded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// code=1 + status=1 + trade_no，但**没有 sign**。
		_, _ = w.Write([]byte(`{"code":"1","status":"1","trade_no":"T1","out_trade_no":"P","money":"1.00"}`))
	}))
	defer srv.Close()
	c := mustYipayClient(t, YipayConfig{
		MerchantID: "1", APIEndpoint: srv.URL, SignType: yipaySignMD5, MerchantKey: "k",
	})
	res, err := c.Query(context.Background(), &billing.Payment{PaymentNo: "P", Channel: billing.ChannelYipay})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if res.Status != billing.PaymentPending {
		t.Fatalf("未验签的 succeeded 必须降级为 pending，实际 %q", res.Status)
	}
	if res.PaidAt != nil {
		t.Fatal("降级后不应给出 PaidAt")
	}
}

// TestYipayQueryVerifiedSucceeded 带正确签名 → succeeded + PaidAt。
func TestYipayQueryVerifiedSucceeded(t *testing.T) {
	key := "k"
	payload := map[string]string{
		"code": "1", "status": "1", "trade_no": "T1", "out_trade_no": "P", "money": "1.00",
	}
	sign := md5Hex(yipayCanonical(payload) + key)
	body := `{"code":"1","status":"1","trade_no":"T1","out_trade_no":"P","money":"1.00","sign":"` + sign + `","sign_type":"MD5"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c := mustYipayClient(t, YipayConfig{
		MerchantID: "1", APIEndpoint: srv.URL, SignType: yipaySignMD5, MerchantKey: key,
	})
	res, err := c.Query(context.Background(), &billing.Payment{PaymentNo: "P", Channel: billing.ChannelYipay})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if res.Status != billing.PaymentSucceeded {
		t.Fatalf("验签通过应为 succeeded，实际 %q", res.Status)
	}
	if res.TradeNo != "T1" {
		t.Fatalf("TradeNo = %q", res.TradeNo)
	}
	if res.PaidAt == nil {
		t.Fatal("succeeded 应给出 PaidAt")
	}
}

// TestYipayQueryPending 网关未支付 → pending。
func TestYipayQueryPending(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":"1","status":"0","out_trade_no":"P"}`))
	}))
	defer srv.Close()
	c := mustYipayClient(t, YipayConfig{
		MerchantID: "1", APIEndpoint: srv.URL, SignType: yipaySignMD5, MerchantKey: "k",
	})
	res, err := c.Query(context.Background(), &billing.Payment{PaymentNo: "P", Channel: billing.ChannelYipay})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if res.Status != billing.PaymentPending {
		t.Fatalf("status=0 应为 pending，实际 %q", res.Status)
	}
}

// ── 回调验签 ──────────────────────────────────────────────────────────────

// TestYipayVerifyMD5 三组：正确通过、篡改必拒、缺签名必拒。
func TestYipayVerifyMD5(t *testing.T) {
	c := mustYipayClient(t, YipayConfig{
		MerchantID: "1", SignType: yipaySignMD5, MerchantKey: "secret",
	})
	payload := map[string]string{
		"pid": "1", "out_trade_no": "PY-1", "trade_no": "T9",
		"money": "1.00", "trade_status": "TRADE_SUCCESS", "sign_type": "MD5",
	}
	sign := md5Hex(yipayCanonical(payload) + "secret")

	good := encodeForm(withSign(payload, sign))
	if err := c.Verify(context.Background(), billing.ChannelYipay, nil, good); err != nil {
		t.Fatalf("正确签名应通过: %v", err)
	}

	bad := encodeForm(withSign(payload, strings.Repeat("0", len(sign))))
	if err := c.Verify(context.Background(), billing.ChannelYipay, nil, bad); !errors.Is(err, billing.ErrCallbackUnauthorized) {
		t.Fatalf("篡改签名应判未授权，实际 %v", err)
	}

	noSign := encodeForm(payload)
	if err := c.Verify(context.Background(), billing.ChannelYipay, nil, noSign); !errors.Is(err, billing.ErrCallbackUnauthorized) {
		t.Fatalf("缺签名应判未授权，实际 %v", err)
	}
}

// TestYipayVerifyWrongChannel 其他通道不由易支付验签器处理。
func TestYipayVerifyWrongChannel(t *testing.T) {
	c := mustYipayClient(t, YipayConfig{MerchantID: "1", MerchantKey: "k"})
	err := c.Verify(context.Background(), billing.ChannelAlipay, nil, []byte("a=1"))
	if !errors.Is(err, billing.ErrCallbackUnavailable) {
		t.Fatalf("错误通道应返回 ErrCallbackUnavailable，实际 %v", err)
	}
}

// TestYipayVerifyUnconfigured 未配密钥时 fail-closed（5xx，不是 401）。
func TestYipayVerifyUnconfigured(t *testing.T) {
	c := mustYipayClient(t, YipayConfig{MerchantID: "1", SignType: yipaySignMD5})
	err := c.Verify(context.Background(), billing.ChannelYipay, nil, []byte("sign=x"))
	if !errors.Is(err, billing.ErrCallbackUnavailable) {
		t.Fatalf("未配置应 fail-closed 为 ErrCallbackUnavailable，实际 %v", err)
	}
}

// TestYipayVerifyRSA 用真实 RSA 密钥对验证签名链路。
func TestYipayVerifyRSA(t *testing.T) {
	priv, pubPEM := newRSAPair(t)
	c := mustYipayClient(t, YipayConfig{
		MerchantID:         "1",
		SignType:           yipaySignRSA,
		MerchantPrivateKey: pemPrivate(priv),
		PlatformPublicKey:  pubPEM,
	})

	payload := map[string]string{
		"pid": "1", "out_trade_no": "PY-RSA", "trade_no": "TRSA", "money": "2.00", "sign_type": "RSA",
	}
	canonical := yipayCanonical(payload)
	digest := sha256.Sum256([]byte(canonical))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("签名失败: %v", err)
	}
	good := encodeForm(withSign(payload, base64.StdEncoding.EncodeToString(sig)))
	if err := c.Verify(context.Background(), billing.ChannelYipay, nil, good); err != nil {
		t.Fatalf("RSA 正确签名应通过: %v", err)
	}

	// 篡改金额：签名必然对不上。
	tampered := encodeForm(withSign(map[string]string{
		"pid": "1", "out_trade_no": "PY-RSA", "trade_no": "TRSA", "money": "9999.00", "sign_type": "RSA",
	}, base64.StdEncoding.EncodeToString(sig)))
	if err := c.Verify(context.Background(), billing.ChannelYipay, nil, tampered); !errors.Is(err, billing.ErrCallbackUnauthorized) {
		t.Fatalf("篡改金额应判未授权，实际 %v", err)
	}
}

// ── 测试辅助 ──────────────────────────────────────────────────────────────

func mustYipayClient(t *testing.T, cfg YipayConfig) *YipayClient {
	t.Helper()
	c, err := NewYipayClient(cfg, nil)
	if err != nil {
		t.Fatalf("NewYipayClient: %v", err)
	}
	return c
}

func withSign(payload map[string]string, sign string) map[string]string {
	out := make(map[string]string, len(payload)+1)
	for k, v := range payload {
		out[k] = v
	}
	out["sign"] = sign
	return out
}

func encodeForm(payload map[string]string) []byte {
	v := url.Values{}
	for k, val := range payload {
		v.Set(k, val)
	}
	return []byte(v.Encode())
}

// newRSAPair 生成 2048 位密钥对，返回私钥与 PEM 公钥。
func newRSAPair(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成 RSA 密钥失败: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("序列化公钥失败: %v", err)
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	return key, string(block)
}

// pemPrivate 把私钥编码成 PKCS#8 PEM（覆盖 ParsePKCS8PrivateKey 分支）。
func pemPrivate(key *rsa.PrivateKey) string {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return ""
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// TestLazyClientConcurrentResolve 并发首次调用只求值一次，且错误不被缓存。
func TestLazyClientConcurrentResolve(t *testing.T) {
	var calls int32
	cfg := YipayConfig{
		MerchantID: "1", APIEndpoint: "https://pay.example",
		SignType: yipaySignMD5, MerchantKey: "k", NotifyURL: "https://x/cb",
	}
	c, err := NewLazyYipayClient(func(context.Context) (YipayConfig, bool, error) {
		atomic.AddInt32(&calls, 1)
		return cfg, true, nil
	}, nil)
	if err != nil {
		t.Fatalf("NewLazyYipayClient: %v", err)
	}

	// 100 个并发探针：只应求值一次（成功结果被缓存）。
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = c.resolve(context.Background())
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("成功求值应只发生一次，实际 %d", got)
	}
}

// TestLazyClientRetriesAfterError **核心回归**：首次错误不得被永久缓存。
//
// 早先用 sync.Once 缓存了错误：一次 DB 抖动让易支付在本进程内永久失效。
func TestLazyClientRetriesAfterError(t *testing.T) {
	var calls int32
	cfg := YipayConfig{
		MerchantID: "1", APIEndpoint: "https://pay.example",
		SignType: yipaySignMD5, MerchantKey: "k", NotifyURL: "https://x/cb",
	}
	c, _ := NewLazyYipayClient(func(context.Context) (YipayConfig, bool, error) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			return YipayConfig{}, false, errors.New("DB 抖动")
		}
		return cfg, true, nil
	}, nil)

	// 第一次：错误。
	if _, _, err := c.resolve(context.Background()); err == nil {
		t.Fatal("首次应返回错误")
	}
	// 第二次：必须重试并成功（错误不被缓存）。
	if _, ok, err := c.resolve(context.Background()); err != nil || !ok {
		t.Fatalf("错误不得被永久缓存，第二次应成功重试，实际 ok=%v err=%v", ok, err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("应求值 2 次（一次失败、一次成功），实际 %d", got)
	}
}
