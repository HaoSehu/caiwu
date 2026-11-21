package plugincall

// 插件调用客户端的测试。
//
// 重点不是「能发出请求」，而是**安全属性**：
//   - 凭据不出现在日志/错误里
//   - 响应体有大小上限
//   - 错误分类正确（4xx/5xx/超时/配置缺失）
//   - URL 编码符合 RFC3986

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// stubSecrets 返回固定凭据。
type stubSecrets struct {
	secret string
	err    error
	calls  int
}

func (s *stubSecrets) Resolve(_ context.Context, _ uint64) (string, error) {
	s.calls++
	if s.err != nil {
		return "", s.err
	}
	return s.secret, nil
}

// newTestClient 构造指向 ts 的客户端。
func newTestClient(t *testing.T, ts *httptest.Server, secrets SecretResolver, opts ...func(*Options)) *Client {
	t.Helper()
	o := Options{
		Secrets:    secrets,
		HTTPClient: ts.Client(),
	}
	for _, f := range opts {
		f(&o)
	}
	c, err := NewClient(o)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func testConfig(ts *httptest.Server) *PluginConfig {
	return &PluginConfig{ID: 1, Key: "test", BaseURL: ts.URL}
}

// ── 构造与配置 ────────────────────────────────────────────────────

// TestNewClientRejectsNilSecrets 没有凭据解析器必须拒绝构造。
//
// 允许 nil 会让「需要凭据的插件」在运行时静默发出无凭据请求，
// 表现为「插件返回 401」，而真正原因是装配缺失。
func TestNewClientRejectsNilSecrets(t *testing.T) {
	if _, err := NewClient(Options{}); err == nil {
		t.Fatal("nil SecretResolver 必须拒绝构造")
	}
}

// TestDoRejectsEmptyBaseURL 未配置 base_url 返回 ErrPluginNotConfigured。
func TestDoRejectsEmptyBaseURL(t *testing.T) {
	c, _ := NewClient(Options{Secrets: &stubSecrets{}})
	_, err := c.Do(context.Background(), &PluginConfig{ID: 1}, &Request{Method: "GET", Path: "/x"})
	if !errors.Is(err, ErrPluginNotConfigured) {
		t.Fatalf("应返回 ErrPluginNotConfigured，实际 %v", err)
	}
}

// ── 凭据 ──────────────────────────────────────────────────────────

// TestBearerStyleAddsAuthorization 默认用 Bearer。
func TestBearerStyleAddsAuthorization(t *testing.T) {
	var got string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{secret: "s3cr3t"})
	if _, err := c.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: "/x"}); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if got != "Bearer s3cr3t" {
		t.Fatalf("Authorization 头不符: %q", got)
	}
}

// TestHeaderStyleUsesCustomHeader StyleHeader 用自定义头名。
func TestHeaderStyleUsesCustomHeader(t *testing.T) {
	var got string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Custom-Key")
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{secret: "k1"}, func(o *Options) {
		o.Style = StyleHeader
		o.CredentialHeader = "X-Custom-Key"
	})
	if _, err := c.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: "/x"}); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if got != "k1" {
		t.Fatalf("自定义头不符: %q", got)
	}
}

// TestNoSecretSkipsCredential 空凭据时不应加 Authorization 头。
func TestNoSecretSkipsCredential(t *testing.T) {
	var has bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, has = r.Header["Authorization"]
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{secret: ""})
	if _, err := c.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: "/x"}); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if has {
		t.Fatal("空凭据不应加 Authorization 头")
	}
}

// TestCredentialErrorIsClassified 凭据取不到 → ErrCredentialUnavailable。
func TestCredentialErrorIsClassified(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("凭据失败时不应发出请求")
		w.WriteHeader(200)
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{err: errors.New("解密失败: APP_KEY 不匹配")})
	_, err := c.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: "/x"})
	if !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("应返回 ErrCredentialUnavailable，实际 %v", err)
	}
}

// TestCredentialNotLeakedInError 错误消息不得含凭据明文。
func TestCredentialNotLeakedInError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
	}))
	defer ts.Close()

	const secret = "super-secret-value-123"
	c := newTestClient(t, ts, &stubSecrets{secret: secret})
	_, err := c.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: "/x"})
	if err == nil {
		t.Fatal("5xx 应返回错误")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("错误消息泄露了凭据: %v", err)
	}
}

// ── 错误分类 ──────────────────────────────────────────────────────

// TestStatusClassification 4xx/5xx 分类正确。
func TestStatusClassification(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{400, ErrUpstreamRejected},
		{404, ErrUpstreamRejected},
		{422, ErrUpstreamRejected},
		{500, ErrUpstreamUnavailable},
		{502, ErrUpstreamUnavailable},
		{503, ErrUpstreamUnavailable},
	}
	for _, c := range cases {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
		}))
		cl := newTestClient(t, ts, &stubSecrets{})
		_, err := cl.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: "/x"})
		ts.Close()
		if !errors.Is(err, c.want) {
			t.Errorf("status=%d 期望 %v，实际 %v", c.status, c.want, err)
		}
	}
}

// TestUpstreamErrorMessageHasNoBody 错误消息不得含响应体原文。
//
// 第三方可能把内部路径、SQL、甚至其它租户数据写进错误 body。
func TestUpstreamErrorMessageHasNoBody(t *testing.T) {
	const leak = "/internal/path/to/secrets.txt DB_PASSWORD=hunter2"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(leak))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{})
	_, err := c.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: "/x"})
	if err == nil {
		t.Fatal("5xx 应返回错误")
	}
	if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "/internal/") {
		t.Fatalf("错误消息泄露了响应体: %v", err)
	}
}

// ── 超时 ──────────────────────────────────────────────────────────

// TestTimeoutIsClassified 超时 → ErrUpstreamUnavailable。
func TestTimeoutIsClassified(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{})
	_, err := c.Do(context.Background(), testConfig(ts), &Request{
		Method: "GET", Path: "/x", Timeout: 50 * time.Millisecond,
	})
	if !errors.Is(err, ErrUpstreamUnavailable) {
		t.Fatalf("超时应返回 ErrUpstreamUnavailable，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("错误应说明是超时: %v", err)
	}
}

// ── 响应体上限 ────────────────────────────────────────────────────

// TestOversizeResponseRejected 超大响应体被拒绝。
func TestOversizeResponseRejected(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// 写比上限多 1KB
		chunk := strings.Repeat("x", 64<<10)
		for written := 0; written <= maxResponseBytes; written += len(chunk) {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{})
	_, err := c.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: "/x"})
	if !errors.Is(err, ErrUpstreamUnavailable) {
		t.Fatalf("超大响应应被拒绝，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "上限") {
		t.Fatalf("错误应说明超限: %v", err)
	}
}

// ── URL 构建 ──────────────────────────────────────────────────────

// TestURLEncodingRFC3986 空格编成 %20 而不是 +。
func TestURLEncodingRFC3986(t *testing.T) {
	var rawQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawQuery = r.URL.RawQuery
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{})
	_, err := c.Do(context.Background(), testConfig(ts), &Request{
		Method: "GET", Path: "/x",
		Query:  map[string]string{"q": "a b", "z": "1"},
	})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if strings.Contains(rawQuery, "+") {
		t.Fatalf("空格不应编成 +: %q", rawQuery)
	}
	if !strings.Contains(rawQuery, "q=a%20b") {
		t.Fatalf("空格应编成 %%20: %q", rawQuery)
	}
	// 参数应排序以可复现
	if !strings.HasPrefix(rawQuery, "q=") {
		t.Fatalf("参数应按字典序: %q", rawQuery)
	}
}

// TestQueryKeysSorted 多次调用参数顺序一致。
func TestQueryKeysSorted(t *testing.T) {
	got := make([]string, 0, 3)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.RawQuery)
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{})
	q := map[string]string{"b": "2", "a": "1", "c": "3"}
	for i := 0; i < 3; i++ {
		if _, err := c.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: "/x", Query: q}); err != nil {
			t.Fatalf("Do: %v", err)
		}
	}
	for i := 1; i < len(got); i++ {
		if got[i] != got[0] {
			t.Fatalf("参数顺序不稳定: %q vs %q", got[0], got[i])
		}
	}
	if got[0] != "a=1&b=2&c=3" {
		t.Fatalf("排序不符: %q", got[0])
	}
}

// TestPathNormalization 路径有无前导斜杠都能拼对。
func TestPathNormalization(t *testing.T) {
	var path string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	for _, p := range []string{"/api/x", "api/x"} {
		c := newTestClient(t, ts, &stubSecrets{})
		if _, err := c.Do(context.Background(), testConfig(ts), &Request{Method: "GET", Path: p}); err != nil {
			t.Fatalf("Do(%q): %v", p, err)
		}
		if path != "/api/x" {
			t.Fatalf("path=%q 时请求路径为 %q", p, path)
		}
	}
}

// ── 幂等键 ────────────────────────────────────────────────────────

// TestIdempotencyKeyForwarded 幂等键透传给插件。
func TestIdempotencyKeyForwarded(t *testing.T) {
	var got string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Idempotency-Key")
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{})
	_, err := c.Do(context.Background(), testConfig(ts), &Request{
		Method: "POST", Path: "/x", IdempotencyKey: "idem-123",
	})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if got != "idem-123" {
		t.Fatalf("幂等键未透传: %q", got)
	}
}

// ── 请求体 ────────────────────────────────────────────────────────

// TestBodySerializedAsJSON 请求体以 JSON 发送。
func TestBodySerializedAsJSON(t *testing.T) {
	var gotBody, gotType string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotType = r.Header.Get("Content-Type")
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{})
	_, err := c.Do(context.Background(), testConfig(ts), &Request{
		Method: "POST", Path: "/x", Body: map[string]any{"action": "power_on"},
	})
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if gotType != "application/json" {
		t.Fatalf("Content-Type 不符: %q", gotType)
	}
	if !strings.Contains(gotBody, `"action":"power_on"`) {
		t.Fatalf("请求体不符: %s", gotBody)
	}
}

// TestDecodeJSONRejectsEmpty 空响应体解 JSON 报错。
func TestDecodeJSONRejectsEmpty(t *testing.T) {
	r := &Response{StatusCode: 200}
	var out map[string]any
	if err := r.DecodeJSON(&out); err == nil {
		t.Fatal("空 body 应报错")
	}
}

// TestDecodeJSONErrorHasNoBody 解码失败的错误不含 body 原文。
func TestDecodeJSONErrorHasNoBody(t *testing.T) {
	r := &Response{StatusCode: 200, Body: []byte("<html>internal error</html>")}
	var out map[string]any
	err := r.DecodeJSON(&out)
	if err == nil {
		t.Fatal("非 JSON 应报错")
	}
	if strings.Contains(err.Error(), "internal error") {
		t.Fatalf("错误泄露了 body: %v", err)
	}
}

// TestConfigHeadersSkippedMeta 元配置键不进请求头。
func TestConfigHeadersSkippedMeta(t *testing.T) {
	var hasMeta bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hasMeta = r.Header.Get("__style") != ""
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	c := newTestClient(t, ts, &stubSecrets{})
	cfg := testConfig(ts)
	cfg.Headers = map[string]string{"__style": "bearer", "X-Api-Version": "2"}
	if _, err := c.Do(context.Background(), cfg, &Request{Method: "GET", Path: "/x"}); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if hasMeta {
		t.Fatal("元配置键不应进请求头")
	}
}
