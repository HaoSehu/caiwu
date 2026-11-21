package apauth

// 中间件测试。
//
// 核心断言：**七类鉴权失败对外响应字节相同**。这是旧实现明确的安全取舍
// （见 `old_backend/app/Http/Middleware/AuthenticateOpenApi.php:117-121`），
// 区分它们等于给攻击者一个「这把 api_id 有效」的探测接口。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ── 测试替身 ──────────────────────────────────────────────────────

// fakeKeyLookup 按 api_id 返回预置密钥。
type fakeKeyLookup struct {
	keys map[string]*APIKey
	err  error
}

func (f *fakeKeyLookup) LookupByAPIID(_ context.Context, apiID string) (*APIKey, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.keys[apiID], nil
}

// fakeLimiter 允许「前 n 次通过」或固定拒绝。
type fakeLimiter struct {
	allowAll   bool
	allowed    bool
	retryAfter time.Duration
	err        error
	calls      int
}

func (f *fakeLimiter) Allow(_ context.Context, _ uint64, _ int) (bool, time.Duration, error) {
	f.calls++
	if f.err != nil {
		return false, 0, f.err
	}
	if f.allowAll {
		return true, 0, nil
	}
	return f.allowed, f.retryAfter, nil
}

// fakeUsage 记录用量更新调用；err 用于验证「失败不影响请求」。
type fakeUsage struct {
	calls int
	err   error
}

func (f *fakeUsage) TouchUsage(_ context.Context, _ uint64, _ string) error {
	f.calls++
	return f.err
}

// ── 测试脚手架 ────────────────────────────────────────────────────

const (
	testAPIID    = "AKID0000000000000001"
	testUserID   = uint64(508)
	testKeyID    = uint64(77)
	testSecret   = "test-secret-value"
	testClientIP = "203.0.113.7"
)

// fixedClock 是固定时钟，避免测试因时间流逝而抖动。
func fixedClock() time.Time { return time.Unix(1700000000, 0).UTC() }

// newTestMiddleware 构造一个「全部依赖都用替身」的中间件。
func newTestMiddleware(t *testing.T, key *APIKey, opts ...func(*MiddlewareDeps)) (*Middleware, *fakeNonceStore, *fakeLimiter, *fakeUsage) {
	t.Helper()

	if key == nil {
		key = &APIKey{
			ID:                 testKeyID,
			UserID:             testUserID,
			SecretCiphertext:   encryptForTest(t, testKey(1), testSecret),
			Scopes:             []string{"service:read", "network:write"},
			RateLimitPerMinute: 60,
			UserActive:         true,
		}
	}

	decrypter := mustDecrypter(t, testKey(1))
	store := newFakeNonceStore()
	nonceGuard, err := NewNonceGuard(store)
	if err != nil {
		t.Fatalf("构造 nonce 守卫失败: %v", err)
	}
	limiter := &fakeLimiter{allowAll: true}
	usage := &fakeUsage{}

	deps := MiddlewareDeps{
		Keys:    &fakeKeyLookup{keys: map[string]*APIKey{testAPIID: key}},
		Decrypt: decrypter,
		Nonces:  nonceGuard,
		Limiter: limiter,
		Usage:   usage,
		Clock:   fixedClock,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		ClientIP: func(*http.Request) string {
			return testClientIP
		},
	}
	for _, opt := range opts {
		opt(&deps)
	}

	m, err := NewMiddleware(deps)
	if err != nil {
		t.Fatalf("构造中间件失败: %v", err)
	}
	return m, store, limiter, usage
}

// signedRequest 构造一个签名正确的请求。
func signedRequest(t *testing.T, method, path, body string, mutate func(*http.Request, *signInput)) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "api.example.com"

	input := &signInput{
		method:  method,
		path:    req.URL.Path,
		rawQ:    req.URL.RawQuery,
		host:    "api.example.com",
		ts:      fixedClock().Unix(),
		nonce:   "nonce-1",
		body:    body,
		apiID:   testAPIID,
		secret:  testSecret,
	}
	if mutate != nil {
		mutate(req, input)
	}
	req.Header.Set("Authorization", input.header())
	return req
}

// signInput 是构造签名的中间结构。
type signInput struct {
	method, path, rawQ, host string
	ts                       int64
	nonce, body, apiID       string
	secret                   string
}

func (s *signInput) signature() string {
	canonical := CanonicalString(s.method, s.path, s.rawQ, s.host, s.ts, s.nonce, BodyDigest([]byte(s.body)))
	mac := hmac.New(sha256.New, []byte(s.secret))
	mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *signInput) header() string {
	return "CAIWU-HMAC-SHA256 api_id=" + s.apiID +
		", timestamp=" + itoa(s.ts) +
		", nonce=" + s.nonce +
		", signature=" + s.signature()
}

func itoa(v int64) string {
	// 避免引入 strconv 只为一个调用
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// serve 执行中间件并把响应体读出来。
func serve(m *Middleware, req *http.Request, required ...string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"message":"ok","data":{}}`))
	})
	m.Require(required...)(next).ServeHTTP(rec, req)
	if nextCalled && rec.Code == http.StatusOK {
		return rec
	}
	return rec
}

// ── 主路径 ────────────────────────────────────────────────────────

// TestMiddlewareAcceptsValidSignature 合法签名放行并注入身份。
func TestMiddlewareAcceptsValidSignature(t *testing.T) {
	m, _, _, usage := newTestMiddleware(t, nil)

	req := signedRequest(t, http.MethodGet, "/api/v1/open/services", "", nil)

	var gotIdentity OpenIdentity
	var ok bool
	rec := httptest.NewRecorder()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIdentity, ok = OpenIdentityFrom(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	m.Require("service:read")(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("合法签名应放行，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !ok {
		t.Fatal("身份未注入 context")
	}
	if gotIdentity.UserID != testUserID || gotIdentity.APIKeyID != testKeyID {
		t.Fatalf("身份不符: %+v", gotIdentity)
	}
	if usage.calls != 1 {
		t.Fatalf("用量更新应调用 1 次，实际 %d", usage.calls)
	}
}

// TestMiddlewareRejectsAllAuthFailuresIdentically 七类失败响应字节相同。
//
// 把七种情况的响应体收集起来比对。任何一类出现差异文本，
// 攻击者就能用它区分「api_id 存在但签名错」与「api_id 不存在」。
func TestMiddlewareRejectsAllAuthFailuresIdentically(t *testing.T) {
	disabledAt := fixedClock().Add(-time.Hour)
	expiredAt := fixedClock().Add(-time.Minute)

	cases := []struct {
		name    string
		key     *APIKey
		mutate  func(*http.Request, *signInput)
		wantLog string
	}{
		{
			name:    "api_id 不存在",
			mutate:  func(_ *http.Request, s *signInput) { s.apiID = "AKID_NOT_EXIST" },
			wantLog: "api_id_not_found",
		},
		{
			name: "用户不可用",
			key: &APIKey{
				ID: testKeyID, UserID: testUserID, UserActive: false,
				SecretCiphertext:   encryptForTest(t, testKey(1), testSecret),
				RateLimitPerMinute: 60,
			},
			wantLog: "user_unavailable",
		},
		{
			name: "密钥已禁用",
			key: &APIKey{
				ID: testKeyID, UserID: testUserID, UserActive: true, DisabledAt: &disabledAt,
				SecretCiphertext:   encryptForTest(t, testKey(1), testSecret),
				RateLimitPerMinute: 60,
			},
			wantLog: "key_disabled",
		},
		{
			name: "密钥已过期",
			key: &APIKey{
				ID: testKeyID, UserID: testUserID, UserActive: true, ExpiresAt: &expiredAt,
				SecretCiphertext:   encryptForTest(t, testKey(1), testSecret),
				RateLimitPerMinute: 60,
			},
			wantLog: "key_expired",
		},
		{
			name: "IP 不在白名单",
			key: &APIKey{
				ID: testKeyID, UserID: testUserID, UserActive: true,
				SecretCiphertext:   encryptForTest(t, testKey(1), testSecret),
				AllowedIPs:         []string{"198.51.100.1"},
				RateLimitPerMinute: 60,
			},
			wantLog: "ip_not_allowed",
		},
		{
			name:    "签名错误",
			mutate:  func(_ *http.Request, s *signInput) { s.secret = "wrong-secret" },
			wantLog: "signature_mismatch",
		},
		{
			name: "密文损坏",
			key: &APIKey{
				ID: testKeyID, UserID: testUserID, UserActive: true,
				SecretCiphertext:   "AAAA" + "not-a-laravel-envelope",
				RateLimitPerMinute: 60,
			},
			wantLog: "secret_decrypt_failed",
		},
	}

	var reference string
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 每类失败都单独构造中间件，避免前一个用例的 nonce 状态干扰
			m, _, _, _ := newTestMiddleware(t, c.key)
			req := signedRequest(t, http.MethodGet, "/api/v1/open/services", "", c.mutate)
			rec := serve(m, req, "service:read")

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("应返回 401，实际 %d: %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()

			// 响应体不得含真实原因
			if strings.Contains(body, c.wantLog) {
				t.Fatalf("响应体泄露了内部原因 %q: %s", c.wantLog, body)
			}
			if strings.Contains(body, "AKID") {
				t.Fatalf("响应体泄露了 api_id: %s", body)
			}

			if reference == "" {
				reference = body
				return
			}
			// instance 字段是请求路径，本例全部相同；其余必须逐字节一致
			if body != reference {
				t.Fatalf("七类失败响应必须字节相同\n基准: %s\n实际: %s", reference, body)
			}
		})
	}
}

// TestMiddlewareRejectsTimestampOutsideWindow 时间戳越界返回 401。
func TestMiddlewareRejectsTimestampOutsideWindow(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)
	req := signedRequest(t, http.MethodGet, "/x", "", func(_ *http.Request, s *signInput) {
		s.ts = fixedClock().Unix() - int64(SkewTolerance/time.Second) - 1
	})
	rec := serve(m, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("时间戳越界应 401，实际 %d", rec.Code)
	}
}

// TestMiddlewareRejectsMissingHeader 缺 Authorization 头返回 401。
func TestMiddlewareRejectsMissingHeader(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	rec := serve(m, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("缺头应 401，实际 %d", rec.Code)
	}
}

// TestMiddlewareNonceReplayReturns409 重放返回 409 而不是 401。
//
// 必须区分：401 是「你签名错了」，409 是「你重复发了同一个请求」。
// 混在一起会让集成商的自动重试逻辑无法判断该不该重试。
func TestMiddlewareNonceReplayReturns409(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)

	// 两次请求签名完全一致（同 nonce、同时间戳）
	for i := 0; i < 2; i++ {
		req := signedRequest(t, http.MethodGet, "/x", "", nil)
		rec := serve(m, req)
		if i == 0 && rec.Code != http.StatusOK {
			t.Fatalf("首次应放行，实际 %d", rec.Code)
		}
		if i == 1 {
			if rec.Code != http.StatusConflict {
				t.Fatalf("重放应 409，实际 %d: %s", rec.Code, rec.Body.String())
			}
		}
	}
}

// TestMiddlewareNonceStoreDownFailsClosed Redis 故障时拒绝请求。
func TestMiddlewareNonceStoreDownFailsClosed(t *testing.T) {
	m, store, _, _ := newTestMiddleware(t, nil)
	store.failWith = errors.New("redis down")

	req := signedRequest(t, http.MethodGet, "/x", "", nil)
	rec := serve(m, req)
	if rec.Code == http.StatusOK {
		t.Fatal("nonce 存储故障必须拒绝请求（fail-closed）")
	}
	if rec.Code == http.StatusConflict {
		t.Fatal("存储故障不能伪装成重放")
	}
}

// TestMiddlewareRateLimitReturns429 超限返回 429 + Retry-After。
func TestMiddlewareRateLimitReturns429(t *testing.T) {
	m, _, limiter, _ := newTestMiddleware(t, nil)
	limiter.allowAll = false
	limiter.allowed = false
	limiter.retryAfter = 3 * time.Second

	req := signedRequest(t, http.MethodGet, "/x", "", nil)
	rec := serve(m, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("应 429，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "3" {
		t.Fatalf("Retry-After 应为 3，实际 %q", got)
	}
}

// TestMiddlewareUsageRecordedEvenWhenRateLimited 被限流时仍更新 last_used_at（红队 M-2）。
//
// # 为什么必须这样
//
// 若用量更新放在限流之后，一个长期打满配额的集成商（批量同步是最常见的
// 生产形态）会永远停在「最后一次未超限的成功请求」时刻。运维在控制台
// 看到 `last_used_at` 越来越旧，会误判「这把密钥没人用了」而清理它。
//
// 代价是超限请求也写一次库——但验签已通过意味着对方持有正确密钥，
// 这不是攻击面，量级也可控。
func TestMiddlewareUsageRecordedEvenWhenRateLimited(t *testing.T) {
	m, _, limiter, usage := newTestMiddleware(t, nil)
	limiter.allowAll = false
	limiter.allowed = false
	limiter.retryAfter = time.Second

	req := signedRequest(t, http.MethodGet, "/x", "", nil)
	rec := serve(m, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("应 429，实际 %d", rec.Code)
	}
	if usage.calls != 1 {
		t.Fatalf("被限流的请求也应记录用量，实际记录 %d 次", usage.calls)
	}
}

// TestMiddlewareScopeDeniedReturns403 scope 不足返回 403。
func TestMiddlewareScopeDeniedReturns403(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)
	req := signedRequest(t, http.MethodGet, "/x", "", nil)
	rec := serve(m, req, "billing:read") // 密钥只有 service:read / network:write
	if rec.Code != http.StatusForbidden {
		t.Fatalf("scope 不足应 403，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestMiddlewareMultipleScopesAllRequired 多个 scope 必须全部满足。
func TestMiddlewareMultipleScopesAllRequired(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)

	req := signedRequest(t, http.MethodGet, "/x", "", nil)
	rec := serve(m, req, "service:read", "network:write")
	if rec.Code != http.StatusOK {
		t.Fatalf("两个 scope 都满足应放行，实际 %d", rec.Code)
	}

	req2 := signedRequest(t, http.MethodGet, "/y", "", func(_ *http.Request, s *signInput) { s.nonce = "nonce-2" })
	rec2 := serve(m, req2, "service:read", "billing:read")
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("缺一个 scope 应 403，实际 %d", rec2.Code)
	}
}

// TestMiddlewareUsageFailureDoesNotBlock 用量更新失败不影响请求。
func TestMiddlewareUsageFailureDoesNotBlock(t *testing.T) {
	m, _, _, usage := newTestMiddleware(t, nil)
	usage.err = errors.New("db: connection lost")

	req := signedRequest(t, http.MethodGet, "/x", "", nil)
	rec := serve(m, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("用量更新失败不应拒绝请求，实际 %d", rec.Code)
	}
}

// TestMiddlewareLookupErrorIs500 密钥查询故障返回 5xx 而非 401。
//
// 查询故障是系统问题；伪装成 401 会让集成商以为是自己签名配错了。
func TestMiddlewareLookupErrorIs500(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil, func(d *MiddlewareDeps) {
		d.Keys = &fakeKeyLookup{err: errors.New("db down")}
	})
	req := signedRequest(t, http.MethodGet, "/x", "", nil)
	rec := serve(m, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("查询故障应 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestMiddlewareBodyIsRewoundForHandler body 必须能被下游再次读取。
//
// 验签需要读完 body；不回填会让 handler 读空，表现为「参数全缺失」。
func TestMiddlewareBodyIsRewoundForHandler(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)
	const payload = `{"name":"test"}`

	req := signedRequest(t, http.MethodPost, "/x", payload, nil)

	var got string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("下游读 body 失败: %v", err)
		}
		got = string(b)
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	m.Require()(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("应放行，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if got != payload {
		t.Fatalf("下游读到的 body 不符: %q", got)
	}
}

// TestMiddlewareBodyTamperingRejected body 被改则验签失败。
func TestMiddlewareBodyTamperingRejected(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)

	// 按原始 body 签名，但实际发送篡改后的 body
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"a":2}`))
	req.Host = "api.example.com"
	input := &signInput{
		method: http.MethodPost, path: "/x", host: "api.example.com",
		ts: fixedClock().Unix(), nonce: "n", body: `{"a":1}`,
		apiID: testAPIID, secret: testSecret,
	}
	req.Header.Set("Authorization", input.header())

	rec := serve(m, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("body 篡改应 401，实际 %d", rec.Code)
	}
}

// TestMiddlewareQueryOrderDoesNotMatter query 顺序不影响验签。
//
// 客户端与服务端对同名参数、参数顺序的处理必须一致；
// 这条验证规范化真正生效（而不是「凑巧同序才通过」）。
func TestMiddlewareQueryOrderDoesNotMatter(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)

	// 按 a=1&b=2 签名，实际发 b=2&a=1
	req := httptest.NewRequest(http.MethodGet, "/x?b=2&a=1", nil)
	req.Host = "api.example.com"
	input := &signInput{
		method: http.MethodGet, path: "/x", rawQ: "a=1&b=2", host: "api.example.com",
		ts: fixedClock().Unix(), nonce: "n", body: "",
		apiID: testAPIID, secret: testSecret,
	}
	req.Header.Set("Authorization", input.header())

	rec := serve(m, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("query 顺序不应影响验签，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestMiddlewareHostPortIgnored Host 带端口与不带端口签名一致。
//
// 集成商在 80/443 之间切换时不应因为端口进签名而失败。
func TestMiddlewareHostPortIgnored(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Host = "api.example.com:8443"
	input := &signInput{
		method: http.MethodGet, path: "/x", host: "api.example.com",
		ts: fixedClock().Unix(), nonce: "n", body: "",
		apiID: testAPIID, secret: testSecret,
	}
	req.Header.Set("Authorization", input.header())

	rec := serve(m, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Host 端口不应进签名，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestMiddlewareOversizeBodyRejected 超限 body 返回 413。
func TestMiddlewareOversizeBodyRejected(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)
	huge := strings.Repeat("x", maxBodyBytes+10)
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(huge))
	req.Host = "api.example.com"
	req.Header.Set("Authorization", (&signInput{
		method: http.MethodPost, path: "/x", host: "api.example.com",
		ts: fixedClock().Unix(), nonce: "n", body: huge,
		apiID: testAPIID, secret: testSecret,
	}).header())

	rec := serve(m, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超大 body 应 413，实际 %d", rec.Code)
	}
}

// TestMiddlewareRequiresAllDeps 缺任一依赖都拒绝构造。
func TestMiddlewareRequiresAllDeps(t *testing.T) {
	decrypter := mustDecrypter(t, testKey(1))
	guard, _ := NewNonceGuard(newFakeNonceStore())

	base := MiddlewareDeps{
		Keys:    &fakeKeyLookup{},
		Decrypt: decrypter,
		Nonces:  guard,
		Limiter: &fakeLimiter{allowAll: true},
	}
	cases := []struct {
		name string
		zero func(*MiddlewareDeps)
	}{
		{"缺 Keys", func(d *MiddlewareDeps) { d.Keys = nil }},
		{"缺 Decrypt", func(d *MiddlewareDeps) { d.Decrypt = nil }},
		{"缺 Nonces", func(d *MiddlewareDeps) { d.Nonces = nil }},
		{"缺 Limiter", func(d *MiddlewareDeps) { d.Limiter = nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			deps := base
			c.zero(&deps)
			if _, err := NewMiddleware(deps); err == nil {
				t.Fatal("缺依赖必须构造失败")
			}
		})
	}
}

// ── 辅助逻辑单测 ──────────────────────────────────────────────────

// TestAPIKeyAllowsIP IP 白名单的边界。
func TestAPIKeyAllowsIP(t *testing.T) {
	cases := []struct {
		name    string
		allowed []string
		ip      string
		want    bool
	}{
		{"空白名单不限制", nil, "203.0.113.7", true},
		{"精确匹配", []string{"203.0.113.7"}, "203.0.113.7", true},
		{"不匹配", []string{"203.0.113.7"}, "203.0.113.8", false},
		{"CIDR 命中", []string{"203.0.113.0/24"}, "203.0.113.200", true},
		{"CIDR 未命中", []string{"203.0.113.0/24"}, "198.51.100.1", false},
		{"多条目任一命中", []string{"10.0.0.1", "203.0.113.0/24"}, "203.0.113.5", true},
		{"非法 IP 拒绝", []string{"203.0.113.7"}, "not-an-ip", false},
		{"非法 CIDR 跳过", []string{"999.999.999.999/24"}, "203.0.113.7", false},
		{"空条目跳过", []string{"", "  ", "203.0.113.7"}, "203.0.113.7", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k := &APIKey{AllowedIPs: c.allowed}
			if got := k.AllowsIP(c.ip); got != c.want {
				t.Fatalf("AllowsIP(%q) = %v，期望 %v", c.ip, got, c.want)
			}
		})
	}
}

// TestAPIKeyIsExpired 过期判断的边界。
//
// 语义与 Laravel `isExpired()` 一致：`expires_at < now` 才算过期，
// **恰好等于过期时刻仍可用**（严格小于，不是小于等于）。
func TestAPIKeyIsExpired(t *testing.T) {
	now := fixedClock()
	at := now
	before := now.Add(-time.Second)
	after := now.Add(time.Second)

	if (&APIKey{ExpiresAt: nil}).IsExpired(now) {
		t.Fatal("无过期时间不算过期")
	}
	if (&APIKey{ExpiresAt: &at}).IsExpired(now) {
		t.Fatal("恰好等于过期时刻不算过期（严格小于）")
	}
	if !(&APIKey{ExpiresAt: &before}).IsExpired(now) {
		t.Fatal("早于 now 应算过期")
	}
	if (&APIKey{ExpiresAt: &after}).IsExpired(now) {
		t.Fatal("晚于 now 不算过期")
	}
}

// TestAPIKeyHasScopes scope 匹配。
func TestAPIKeyHasScopes(t *testing.T) {
	k := &APIKey{Scopes: []string{"service:read", "network:write"}}
	if !k.HasScopes(nil) {
		t.Fatal("空要求应通过")
	}
	if !k.HasScopes([]string{"service:read"}) {
		t.Fatal("有该 scope 应通过")
	}
	if k.HasScopes([]string{"service:read", "billing:read"}) {
		t.Fatal("缺 scope 应拒绝")
	}
	if k.HasScopes([]string{"service:write"}) {
		t.Fatal("无该 scope 应拒绝")
	}
}

// TestHashAPIID 日志里的 api_id 是截断哈希，不含原文。
func TestHashAPIID(t *testing.T) {
	h := hashAPIID("AKID0000000000000001")
	if len(h) != 16 {
		t.Fatalf("哈希应为 16 字符，实际 %d", len(h))
	}
	if strings.Contains(h, "AKID") {
		t.Fatal("哈希不得含 api_id 原文")
	}
	if hashAPIID("") != "" {
		t.Fatal("空 api_id 应返回空串")
	}
}

// TestHostWithoutPort 去端口。
func TestHostWithoutPort(t *testing.T) {
	cases := map[string]string{
		"api.example.com":     "api.example.com",
		"api.example.com:443": "api.example.com",
		"127.0.0.1:8080":      "127.0.0.1",
		"[::1]:8080":          "::1",
		"[::1]":               "::1",
	}
	for in, want := range cases {
		if got := hostWithoutPort(in); got != want {
			t.Fatalf("hostWithoutPort(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// 确保 base64 包在本文件被使用（encryptForTest 在 laravel_crypt_test.go）。
var _ = base64.StdEncoding

// TestMiddlewareRejectsEmptySecret 空 secret 必须被拒绝（红队 H-1）。
//
// # 为什么这条是安全关键
//
// `Crypt::encryptString("")` 是完全合法的密文：PKCS#7 对空串填充整整一个块，
// 解密 + 去填充后得到 ""，**不报错**。若中间件不检查，`hmac.New(sha256.New,
// []byte(""))` 的密钥就退化成公开常量——攻击者只要知道一个公开的 api_id
// （会出现在集成商代码、浏览器、日志、工单里），无需任何 secret 就能自算
// 签名通过全部鉴权，且该签名对所有空 secret 的密钥通用。
//
// 这条测试先证明「解密器确实能解出空串」（否则测的是解密器而不是防御），
// 再证明「中间件拒绝了它」。
func TestMiddlewareRejectsEmptySecret(t *testing.T) {
	// 1. 先确认解密器对空串密文是成功解出 ""（不是报错）——
	//    否则下面的拒绝可能只是因为解密失败，防御本身没被验证。
	emptyCipher := encryptForTest(t, testKey(1), "")
	dec := mustDecrypter(t, testKey(1))
	if got, err := dec.Decrypt(emptyCipher); err != nil || got != "" {
		t.Fatalf("前提不成立：解密器应能把空串密文解成 \"\"，实际 got=%q err=%v", got, err)
	}

	// 2. 中间件必须拒绝
	key := &APIKey{
		ID:                 testKeyID,
		UserID:             testUserID,
		UserActive:         true,
		SecretCiphertext:   emptyCipher,
		Scopes:             []string{"service:read"},
		RateLimitPerMinute: 60,
	}
	m, _, _, _ := newTestMiddleware(t, key)

	// 用空密钥算出"正确"签名——这正是攻击者会做的事
	req := signedRequest(t, http.MethodGet, "/x", "", func(_ *http.Request, s *signInput) {
		s.secret = ""
	})
	rec := serve(m, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("空 secret 必须 401，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestMiddlewareRejectsShortSecret 过短 secret 也必须拒绝（纵深防御）。
func TestMiddlewareRejectsShortSecret(t *testing.T) {
	for _, short := range []string{"a", "123456789012345"} { // 15 < minSecretLen(16)
		key := &APIKey{
			ID:                 testKeyID,
			UserID:             testUserID,
			UserActive:         true,
			SecretCiphertext:   encryptForTest(t, testKey(1), short),
			Scopes:             []string{"service:read"},
			RateLimitPerMinute: 60,
		}
		m, _, _, _ := newTestMiddleware(t, key)
		req := signedRequest(t, http.MethodGet, "/x", "", func(_ *http.Request, s *signInput) {
			s.secret = short
		})
		if rec := serve(m, req); rec.Code != http.StatusUnauthorized {
			t.Errorf("secret 长度 %d 必须 401，实际 %d", len(short), rec.Code)
		}
	}
}

// TestMiddlewareAcceptsMinLengthSecret 恰好达到最小长度的 secret 可用。
//
// 防止把 minSecretLen 写错方向（例如写成 <= 而非 <），
// 那会把合法的短密钥也拒掉。
func TestMiddlewareAcceptsMinLengthSecret(t *testing.T) {
	secret := strings.Repeat("k", minSecretLen)
	key := &APIKey{
		ID:                 testKeyID,
		UserID:             testUserID,
		UserActive:         true,
		SecretCiphertext:   encryptForTest(t, testKey(1), secret),
		Scopes:             []string{"service:read"},
		RateLimitPerMinute: 60,
	}
	m, _, _, _ := newTestMiddleware(t, key)
	req := signedRequest(t, http.MethodGet, "/x", "", func(_ *http.Request, s *signInput) {
		s.secret = secret
	})
	if rec := serve(m, req); rec.Code != http.StatusOK {
		t.Fatalf("长度 %d 的 secret 应可用，实际 %d：%s", minSecretLen, rec.Code, rec.Body.String())
	}
}

// TestMiddlewareSignedPathUsesEscapedForm 含编码字符的路径必须按原始形式参与签名。
//
// # 为什么这条必须存在（第 1 道审查 B-3）
//
// Go 的 `r.URL.Path` 是**已解码**的：请求 `/a%2Fb` 会变成 `/a/b`。
// 若拿它拼规范串，客户端按文档（原始 URI）算出的签名就永远对不上，
// 表现为「含编码字符的路径 100% 验签失败」——而 chi 路由用的是 RawPath，
// 于是出现「路由命中但鉴权拒绝」这种最难排查的组合。
//
// 旧实现用 PHP 的 `Request::path()`，它直接切 `REQUEST_URI`（不解码）。
func TestMiddlewareSignedPathUsesEscapedForm(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)

	// 客户端按**未解码**的路径签名（这是文档要求的形式）。
	const escaped = "/api/v1/open/services/a%2Fb"
	req := httptest.NewRequest(http.MethodGet, escaped, nil)
	req.Host = "api.example.com"
	input := &signInput{
		method: http.MethodGet, path: escaped, host: "api.example.com",
		ts: fixedClock().Unix(), nonce: "n", body: "",
		apiID: testAPIID, secret: testSecret,
	}
	req.Header.Set("Authorization", input.header())

	rec := serve(m, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("按原始(编码)路径签名应通过，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestMiddlewareRejectsDecodedPathSignature 按解码后路径签名必须失败。
//
// 反向断言：如果实现错误地用 `URL.Path`，上面那条会通过而这条也会通过——
// 两条一起才能锁定「用的是哪个形式」。
func TestMiddlewareRejectsDecodedPathSignature(t *testing.T) {
	m, _, _, _ := newTestMiddleware(t, nil)

	const escaped = "/api/v1/open/services/a%2Fb"
	const decoded = "/api/v1/open/services/a/b"
	req := httptest.NewRequest(http.MethodGet, escaped, nil)
	req.Host = "api.example.com"
	input := &signInput{
		method: http.MethodGet, path: decoded, host: "api.example.com",
		ts: fixedClock().Unix(), nonce: "n", body: "",
		apiID: testAPIID, secret: testSecret,
	}
	req.Header.Set("Authorization", input.header())

	rec := serve(m, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("按解码路径签名必须失败（否则说明实现用了 URL.Path），实际 %d", rec.Code)
	}
}
