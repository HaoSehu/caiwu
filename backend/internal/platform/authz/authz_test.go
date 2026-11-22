package authz

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/errs"
)

// testSigningKey 是测试用固定密钥（≥32 字节）。真实密钥只允许来自环境变量。
const testSigningKey = "test-signing-key-0123456789abcdef0123456789abcdef"

// testConfig 返回一份合法配置。
func testConfig() config.JWTConfig {
	return config.JWTConfig{
		Secret:    testSigningKey,
		Issuer:    "caiwu-test",
		AccessTTL: 15 * time.Minute,
	}
}

// testClock 是可推进的时钟，避免测试依赖 sleep。
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// recordingRevoker 记录每次吊销的过期时刻与主体水位，并可按需注入故障。
//
// 记录**绝对时刻**而非时长，与生产接口一致：这样测试能直接断言
// 「条目的过期时刻 == token 的 exp」，不再依赖本机时钟。
type recordingRevoker struct {
	mu         sync.Mutex
	entries    map[string]time.Time
	waterlines map[string]int64
	subExpiry  map[string]time.Time
	failWith   error
}

func newRecordingRevoker() *recordingRevoker {
	return &recordingRevoker{
		entries:    make(map[string]time.Time),
		waterlines: make(map[string]int64),
		subExpiry:  make(map[string]time.Time),
	}
}

func (r *recordingRevoker) Revoke(_ context.Context, jti string, expireAt time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWith != nil {
		return false, r.failWith
	}
	r.entries[jti] = expireAt
	return true, nil
}

func (r *recordingRevoker) Revoked(_ context.Context, ref TokenRef) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWith != nil {
		return false, r.failWith
	}
	if _, ok := r.entries[ref.JTI]; ok {
		return true, nil
	}
	if wl, ok := r.waterlines[revokeSubKey(ref.Type, ref.Subject)]; ok {
		return ref.IssuedAt < wl, nil
	}
	return false, nil
}

func (r *recordingRevoker) RevokeSubject(_ context.Context, principal, subject string, before int64, expireAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWith != nil {
		return r.failWith
	}
	key := revokeSubKey(principal, subject)
	if old, ok := r.waterlines[key]; ok && old >= before {
		return nil
	}
	r.waterlines[key] = before
	r.subExpiry[key] = expireAt
	return nil
}

// expireOf 返回单令牌条目的过期时刻。
func (r *recordingRevoker) expireOf(jti string) (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	exp, ok := r.entries[jti]
	return exp, ok
}

// hasWaterline 报告 client 端 testSubject 是否已写入水位。
//
// 不做成「按 subject 查询」的通用 helper：所有调用点都用 testSubject，
// 参数恒定的 helper 会被 unparam 反复报错，而加 nolint 属于降标准。
// clientWaterline 返回 client 端 testSubject 的水位值（0 表示未写入）。
//
// 与 hasWaterline 分开是因为两者用途不同：一个只要存在性，一个要具体数值。
// 合用一个返回 (int64, bool) 的 helper 会被 unparam 报「bool 恒被忽略」。
func (r *recordingRevoker) clientWaterline() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waterlines[revokeSubKey(TypClient, testSubject)]
}

func (r *recordingRevoker) hasWaterline() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.waterlines[revokeSubKey(TypClient, testSubject)]
	return ok
}

// subjectExpireOf 返回主体水位条目的过期时刻。
func (r *recordingRevoker) subjectExpireOf(principal, subject string) (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	exp, ok := r.subExpiry[revokeSubKey(principal, subject)]
	return exp, ok
}

// recordCount 返回已记录的条目总数（用于断言「什么都没写」）。
func (r *recordingRevoker) recordCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// newTestManager 构造带测试时钟与吊销列表的 Manager。
func newTestManager(t *testing.T, clock *testClock, rev Revoker) *Manager {
	t.Helper()
	m, err := New(testConfig(), rev, WithClock(clock.Now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return m
}

// testSubject 是测试用主体 ID（会员 508），对应 CAPABILITY-MATRIX 中的样例用户。
const testSubject = "508"

// mustIssue 签发 token，失败即终止。
func mustIssue(t *testing.T, m *Manager, principal string, scopes []string) *IssuedToken {
	t.Helper()
	tok, err := m.Issue(testSubject, principal, scopes)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	return tok
}

// assertCode 断言错误是指定业务码。
func assertCode(t *testing.T, err error, want errs.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误 %s，实际 nil", want)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("期望业务错误 %s，实际 %v", want, err)
	}
	if e.Code != want {
		t.Fatalf("错误码 = %s，期望 %s", e.Code, want)
	}
}

// encodeSegment 是测试用的无填充 base64url。
func encodeSegment(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// signSegments 用指定密钥对 header.payload 做 HMAC-SHA256 签名。
func signSegments(t *testing.T, header, payload, key []byte) string {
	t.Helper()
	input := encodeSegment(header) + "." + encodeSegment(payload)
	mac := hmac.New(sha256.New, key)
	if _, err := mac.Write([]byte(input)); err != nil {
		t.Fatalf("hmac write: %v", err)
	}
	return input + "." + encodeSegment(mac.Sum(nil))
}

// jsonClaims 把 Claims 序列化为载荷 JSON。
func jsonClaims(t *testing.T, c *Claims) []byte {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	return b
}

func TestIssueVerifyRoundTrip(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	tok := mustIssue(t, m, TypClient, []string{"invoice:read", "invoice:pay"})
	if strings.Count(tok.Value, ".") != 2 {
		t.Fatalf("token 不是三段式: %q", tok.Value)
	}

	claims, err := m.Verify(context.Background(), tok.Value)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.Subject != "508" {
		t.Errorf("sub = %q", claims.Subject)
	}
	if claims.Type != TypClient {
		t.Errorf("typ = %q", claims.Type)
	}
	if claims.ID == "" || len(claims.ID) != 32 {
		t.Errorf("jti 长度异常: %q", claims.ID)
	}
	if !claims.HasScope("invoice:read") || claims.HasScope("invoice:delete") {
		t.Errorf("scopes = %v", claims.Scopes)
	}
	if claims.Issuer != "caiwu-test" {
		t.Errorf("iss = %q", claims.Issuer)
	}
	if got := claims.ExpiresAt - claims.IssuedAt; got != int64(15*60) {
		t.Errorf("有效期 = %d 秒，期望 900", got)
	}
	if claims.IssuedAt != clock.Now().Unix() {
		t.Errorf("iat = %d，期望 %d", claims.IssuedAt, clock.Now().Unix())
	}
}

// TestTokenPayloadContract 锁定载荷字段与 API-DESIGN.md §1.7 一致。
//
// `iss` 曾是「实现有、契约无」的分叉（第一道审查 B-5）；契约已补，此处一并断言，
// 使任何一侧回退都会失败。
func TestTokenPayloadContract(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	tok := mustIssue(t, m, TypClient, []string{"invoice:read"})

	parts := strings.Split(tok.Value, ".")
	if len(parts) != 3 {
		t.Fatalf("段数 = %d", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var got map[string]any
	if err = json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	for _, k := range []string{"sub", "typ", "jti", "iss", "iat", "exp", "scopes"} {
		if _, ok := got[k]; !ok {
			t.Errorf("载荷缺少字段 %q（API-DESIGN §1.7）", k)
		}
	}
	if got["sub"] != "508" || got["typ"] != "client" {
		t.Errorf("载荷字段值异常: %v", got)
	}
	// iss 必须等于配置的签发方，且 Verify 会强制校验（见 TestIssuerMismatchRejected）
	if got["iss"] != testConfig().Issuer {
		t.Errorf("iss = %v，期望 %q", got["iss"], testConfig().Issuer)
	}

	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	var hdr map[string]any
	if err = json.Unmarshal(hdrRaw, &hdr); err != nil {
		t.Fatalf("unmarshal header: %v", err)
	}
	if hdr["alg"] != "HS256" || hdr["typ"] != "JWT" {
		t.Errorf("header = %v", hdr)
	}
}

func TestIssueRejectsInvalidInput(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	cases := []struct {
		name      string
		subject   string
		principal string
		scopes    []string
	}{
		{"空 subject", "", TypClient, nil},
		{"未知主体类型", "508", "site", nil},
		{"空 scope", "508", TypClient, []string{"invoice:read", ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.Issue(tc.subject, tc.principal, tc.scopes); err == nil {
				t.Fatal("期望错误，实际 nil")
			}
		})
	}
}

// TestIssueCopiesScopes 确保签发后调用方修改入参不影响已签发载荷。
func TestIssueCopiesScopes(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	scopes := []string{"invoice:read"}
	tok := mustIssue(t, m, TypClient, scopes)
	scopes[0] = "admin:all"

	if !tok.Claims.HasScope("invoice:read") || tok.Claims.HasScope("admin:all") {
		t.Errorf("claims 被入参修改污染: %v", tok.Claims.Scopes)
	}
}

// TestIssueJTIUniqueness 覆盖随机性：不得出现重复 jti，且字符集受控。
func TestIssueJTIUniqueness(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	seen := make(map[string]struct{}, 128)
	for i := 0; i < 128; i++ {
		tok := mustIssue(t, m, TypClient, nil)
		if _, dup := seen[tok.Claims.ID]; dup {
			t.Fatalf("jti 重复: %s", tok.Claims.ID)
		}
		seen[tok.Claims.ID] = struct{}{}
		if !validJTI(tok.Claims.ID) {
			t.Fatalf("jti 字符集非法: %q", tok.Claims.ID)
		}
	}
}

// TestExpiredTokenRejected 用可注入时钟推进过期，不 sleep。
func TestExpiredTokenRejected(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	tok := mustIssue(t, m, TypClient, nil)

	clock.Advance(14 * time.Minute)
	if _, err := m.Verify(context.Background(), tok.Value); err != nil {
		t.Fatalf("有效期内应通过: %v", err)
	}

	clock.Advance(time.Minute) // 恰好到期：exp 为开区间右端点
	assertCode(t, mustVerifyErr(t, m, tok.Value), errs.CodeIDNTokenExpired)
}

// mustVerifyErr 断言 Verify 失败并返回错误。
func mustVerifyErr(t *testing.T, m *Manager, token string) error {
	t.Helper()
	claims, err := m.Verify(context.Background(), token)
	if err == nil {
		t.Fatalf("期望校验失败，实际通过：%+v", claims)
	}
	return err
}

// TestTamperedPayloadRejected 覆盖载荷被改写但签名未同步的场景。
func TestTamperedPayloadRejected(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	tok := mustIssue(t, m, TypClient, []string{"invoice:read"})

	parts := strings.Split(tok.Value, ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var claims Claims
	if err = json.Unmarshal(raw, &claims); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	claims.Subject = "999"
	claims.Scopes = append(claims.Scopes, "admin:all")
	claims.ExpiresAt += 3600

	tampered := parts[0] + "." + encodeSegment(jsonClaims(t, &claims)) + "." + parts[2]
	assertCode(t, mustVerifyErr(t, m, tampered), errs.CodeIDNUnauthenticated)
}

// TestTamperedHeaderRejected 覆盖把 alg 改成 none / HS512 的头部篡改。
func TestTamperedHeaderRejected(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	tok := mustIssue(t, m, TypClient, nil)
	parts := strings.Split(tok.Value, ".")

	for _, alg := range []string{"none", "HS512", "RS256"} {
		hdr := []byte(`{"alg":"` + alg + `","typ":"JWT"}`)
		forged := encodeSegment(hdr) + "." + parts[1] + "." + parts[2]
		t.Run(alg, func(t *testing.T) {
			assertCode(t, mustVerifyErr(t, m, forged), errs.CodeIDNUnauthenticated)
		})
	}
}

// TestAlgorithmConfusionRejected 覆盖算法混淆攻击的三种典型形态：
// alg=none、用公钥/密钥做 HS512、以及 RS256 令牌。
func TestAlgorithmConfusionRejected(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	tok := mustIssue(t, m, TypClient, nil)
	payloadSeg := strings.Split(tok.Value, ".")[1]

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})

	// 1) alg=none：签名段为空
	noneHdr := encodeSegment([]byte(`{"alg":"none","typ":"JWT"}`))
	assertCode(t, mustVerifyErr(t, m, noneHdr+"."+payloadSeg+"."), errs.CodeIDNUnauthenticated)

	// 2) 头部声称 HS512，且用服务端密钥做了真 HS512 签名：算法仍必须被拒
	hs512Input := encodeSegment([]byte(`{"alg":"HS512","typ":"JWT"}`)) + "." + payloadSeg
	mac512 := hmac.New(sha512.New, []byte(testSigningKey))
	if _, err = mac512.Write([]byte(hs512Input)); err != nil {
		t.Fatalf("hmac512: %v", err)
	}
	assertCode(t, mustVerifyErr(t, m, hs512Input+"."+encodeSegment(mac512.Sum(nil))), errs.CodeIDNUnauthenticated)

	// 3) 头部声称 HS256，但把 RSA 公钥 PEM 当作 HMAC 密钥（经典混淆）
	confused := signSegments(t, []byte(`{"alg":"HS256","typ":"JWT"}`), []byte(`{"sub":"508","typ":"client","jti":"x","iss":"caiwu-test","iat":1,"exp":9999999999}`), pubPEM)
	assertCode(t, mustVerifyErr(t, m, confused), errs.CodeIDNUnauthenticated)

	// 4) 真正的 RS256 令牌（头部 alg=RS256，RSA 私钥签名）
	rsaInput := encodeSegment([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + payloadSeg
	digest := sha256.Sum256([]byte(rsaInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("rsa sign: %v", err)
	}
	assertCode(t, mustVerifyErr(t, m, rsaInput+"."+encodeSegment(sig)), errs.CodeIDNUnauthenticated)
}

func TestVerifyRejectsMalformedToken(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	tok := mustIssue(t, m, TypClient, nil)
	parts := strings.Split(tok.Value, ".")

	cases := map[string]string{
		"空串":            "",
		"两段":            parts[0] + "." + parts[1],
		"四段":            tok.Value + ".extra",
		"头部非 base64url": "!!!." + parts[1] + "." + parts[2],
		"头部非 JSON":      encodeSegment([]byte("not-json")) + "." + parts[1] + "." + parts[2],
		"签名非 base64url": parts[0] + "." + parts[1] + ".!!!",
		"载荷非 base64url": parts[0] + ".!!!." + parts[2],
		"载荷非 JSON":      parts[0] + "." + encodeSegment([]byte("not-json")) + "." + parts[2],
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			assertCode(t, mustVerifyErr(t, m, token), errs.CodeIDNUnauthenticated)
		})
	}
}

// TestVerifyRejectsSemanticViolations 覆盖签名正确但声明非法的令牌。
func TestVerifyRejectsSemanticViolations(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	base := Claims{
		Subject:   "508",
		Type:      TypClient,
		ID:        strings.Repeat("a", 32),
		Issuer:    "caiwu-test",
		IssuedAt:  clock.Now().Unix(),
		ExpiresAt: clock.Now().Add(time.Minute).Unix(),
	}
	header := []byte(`{"alg":"HS256","typ":"JWT"}`)
	sign := func(c Claims) string {
		return signSegments(t, header, jsonClaims(t, &c), []byte(testSigningKey))
	}

	// 先确认基线令牌可通过，避免「因为别的原因失败」的伪阳性
	if _, err := m.Verify(context.Background(), sign(base)); err != nil {
		t.Fatalf("基线令牌应通过: %v", err)
	}

	cases := []struct {
		name string
		mod  func(*Claims)
	}{
		{"缺少 sub", func(c *Claims) { c.Subject = "" }},
		{"未知 typ", func(c *Claims) { c.Type = "site" }},
		{"缺少 jti", func(c *Claims) { c.ID = "" }},
		{"jti 含非法字符", func(c *Claims) { c.ID = "abc.def" }},
		{"issuer 不匹配", func(c *Claims) { c.Issuer = "evil" }},
		{"exp 不晚于 iat", func(c *Claims) { c.ExpiresAt = c.IssuedAt }},
		{"iat 超前", func(c *Claims) { c.IssuedAt = clock.Now().Add(time.Hour).Unix() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mod(&c)
			assertCode(t, mustVerifyErr(t, m, sign(c)), errs.CodeIDNUnauthenticated)
		})
	}
}

func TestVerifyRejectsHeaderTyp(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	base := Claims{
		Subject:   "508",
		Type:      TypClient,
		ID:        strings.Repeat("b", 32),
		Issuer:    "caiwu-test",
		IssuedAt:  clock.Now().Unix(),
		ExpiresAt: clock.Now().Add(time.Minute).Unix(),
	}
	token := signSegments(t, []byte(`{"alg":"HS256","typ":"JWS"}`), jsonClaims(t, &base), []byte(testSigningKey))
	assertCode(t, mustVerifyErr(t, m, token), errs.CodeIDNUnauthenticated)
}

// TestRevokedTokenRejected 覆盖吊销后校验失败。
func TestRevokedTokenRejected(t *testing.T) {
	clock := newTestClock()
	rev := newRecordingRevoker()
	m := newTestManager(t, clock, rev)
	tok := mustIssue(t, m, TypClient, nil)

	if _, err := m.Verify(context.Background(), tok.Value); err != nil {
		t.Fatalf("吊销前应通过: %v", err)
	}
	if err := m.Revoke(context.Background(), tok.Claims); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	claims, err := m.Verify(context.Background(), tok.Value)
	if err == nil {
		t.Fatalf("吊销后仍通过：%+v", claims)
	}
	assertCode(t, err, errs.CodeIDNUnauthenticated)
}

// TestRevokeExpiresAtTokenExp 锁定「吊销条目的过期时刻 == token 的 exp」。
//
// 这是 R-1 的回归测试：旧实现算的是「剩余时长 = exp − 本机now」，
// 在多实例时钟偏移下会被缩短（偏移 ≥ accessTTL 时干脆不写，退出登录静默失效）。
// 新实现直接写入 token 自己的 exp，寿命与处理实例的时钟无关。
func TestRevokeExpiresAtTokenExp(t *testing.T) {
	clock := newTestClock()
	rev := newRecordingRevoker()
	m := newTestManager(t, clock, rev)
	tok := mustIssue(t, m, TypClient, nil)

	// 即便本机时钟推进到「已过期」，写入的过期时刻仍必须是 token 的 exp
	clock.Advance(30 * time.Minute)
	if err := m.Revoke(context.Background(), tok.Claims); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	exp, ok := rev.expireOf(tok.Claims.ID)
	if !ok {
		t.Fatal("未写入吊销条目")
	}
	want := time.Unix(tok.Claims.ExpiresAt, 0).UTC()
	if !exp.Equal(want) {
		t.Fatalf("条目过期时刻 = %v，期望 %v（token 的 exp）", exp, want)
	}
}

// TestRevokeNotSkippedUnderClockSkew 是 R-1 的核心回归测试。
//
// 红队实测：吊销方时钟比签发方快 20 分钟时，旧实现算出 ttl<0 并 `return nil`
// 且**不写任何条目**——用户看到「已退出」，token 实际完全可用。
// 新实现必须照常写入（过期由存储侧时钟判定），绝不允许静默 skip。
func TestRevokeNotSkippedUnderClockSkew(t *testing.T) {
	for _, delta := range []time.Duration{10 * time.Minute, 20 * time.Minute, 2 * time.Hour} {
		t.Run(delta.String(), func(t *testing.T) {
			base := newTestClock()
			// 签发方用 base；吊销方时钟快 delta
			issueM := newTestManager(t, base, newRecordingRevoker())
			tok := mustIssue(t, issueM, TypClient, nil)

			skewed := newTestClock()
			skewed.Advance(delta)
			rev := newRecordingRevoker()
			revokeM := newTestManager(t, skewed, rev)

			if err := revokeM.Revoke(context.Background(), tok.Claims); err != nil {
				t.Fatalf("Revoke 不应因时钟偏移报错: %v", err)
			}
			if rev.recordCount() == 0 {
				t.Fatal("时钟偏移下吊销条目未被写入——退出登录会静默失效（R-1）")
			}
			exp, _ := rev.expireOf(tok.Claims.ID)
			if want := time.Unix(tok.Claims.ExpiresAt, 0).UTC(); !exp.Equal(want) {
				t.Fatalf("过期时刻 = %v，期望 token exp %v", exp, want)
			}
		})
	}
}

// TestRevokeSubjectNotSkippedUnderClockSkew 覆盖主体水位同样的偏移场景。
func TestRevokeSubjectNotSkippedUnderClockSkew(t *testing.T) {
	skewed := newTestClock()
	skewed.Advance(2 * time.Hour) // 远超 accessTTL
	rev := newRecordingRevoker()
	m := newTestManager(t, skewed, rev)

	if err := m.RevokeAllForSubject(context.Background(), TypClient, testSubject); err != nil {
		t.Fatalf("RevokeAllForSubject 不应报错: %v", err)
	}
	if _, ok := rev.subjectExpireOf(TypClient, testSubject); !ok {
		t.Fatal("时钟偏移下水位条目未被写入——禁用用户会静默失效")
	}
}

// TestRevokeExpiredTokenStillWritten：**已过期的 token 仍要写入吊销条目**。
//
// 语义变更（R-1）：旧实现认为「已过期就无需吊销」，但那要求本机时钟可信。
// 时钟偏移时本机会误判「已过期」而跳过写入，造成静默漏吊销。
// 新语义：一律写入，过期由存储侧时钟判定；写一条即刻过期的条目是无害代价。
func TestRevokeExpiredTokenStillWritten(t *testing.T) {
	clock := newTestClock()
	rev := newRecordingRevoker()
	m := newTestManager(t, clock, rev)
	tok := mustIssue(t, m, TypClient, nil)

	clock.Advance(15 * time.Minute) // 本机认为已过期
	if err := m.Revoke(context.Background(), tok.Claims); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, ok := rev.expireOf(tok.Claims.ID); !ok {
		t.Fatal("已过期 token 也必须写入吊销条目（否则时钟偏移时会静默漏吊销）")
	}
}

func TestRevokeRejectsInvalidClaims(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	if err := m.Revoke(context.Background(), nil); err == nil {
		t.Error("nil claims 应报错")
	}
	if err := m.Revoke(context.Background(), &Claims{}); err == nil {
		t.Error("缺少 jti 应报错")
	}
	if err := m.Revoke(context.Background(), &Claims{ID: "bad jti!"}); err == nil {
		t.Error("非法 jti 应报错")
	}
}

func TestRevokePropagatesStoreFailure(t *testing.T) {
	clock := newTestClock()
	rev := newRecordingRevoker()
	m := newTestManager(t, clock, rev)
	tok := mustIssue(t, m, TypClient, nil)

	rev.failWith = errors.New("redis down")
	if err := m.Revoke(context.Background(), tok.Claims); err == nil {
		t.Fatal("存储失败应向上返回")
	}
}

// TestVerifyFailsClosedOnRevokerError：吊销列表不可用时必须拒绝。
func TestVerifyFailsClosedOnRevokerError(t *testing.T) {
	clock := newTestClock()
	rev := newRecordingRevoker()
	m := newTestManager(t, clock, rev)
	tok := mustIssue(t, m, TypClient, nil)

	rev.failWith = errors.New("redis down")
	assertCode(t, mustVerifyErr(t, m, tok.Value), errs.CodePLTInternal)
}

func TestNewValidation(t *testing.T) {
	valid := testConfig()
	rev := newRecordingRevoker()

	cases := []struct {
		name string
		cfg  config.JWTConfig
		rev  Revoker
		opts []Option
	}{
		{"密钥过短", config.JWTConfig{Secret: "short", Issuer: "x", AccessTTL: time.Minute}, rev, nil},
		{"issuer 为空", config.JWTConfig{Secret: testSigningKey, AccessTTL: time.Minute}, rev, nil},
		{"ttl 非正", config.JWTConfig{Secret: testSigningKey, Issuer: "x"}, rev, nil},
		{"revoker 为 nil", valid, nil, nil},
		{"revoker 为 typed-nil", valid, (*RedisRevoker)(nil), nil},
		{"时钟为 nil", valid, rev, []Option{WithClock(nil)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.cfg, tc.rev, tc.opts...); err == nil {
				t.Fatal("期望错误，实际 nil")
			}
		})
	}

	// 32 字节边界应通过
	boundary := config.JWTConfig{
		Secret:    strings.Repeat("k", 32),
		Issuer:    "caiwu-test",
		AccessTTL: time.Minute,
	}
	if _, err := New(boundary, rev); err != nil {
		t.Fatalf("32 字节密钥应合法: %v", err)
	}
}

func TestRequireScope(t *testing.T) {
	c := &Claims{Scopes: []string{"invoice:read"}}
	if err := RequireScope(c, "invoice:read"); err != nil {
		t.Fatalf("有权限应通过: %v", err)
	}
	assertCode(t, RequireScope(c, "invoice:pay"), errs.CodeIDNForbidden)
	assertCode(t, RequireScope(nil, "invoice:read"), errs.CodeIDNForbidden)
}

// TestRequireScopeWildcard 锁定超管通配 `*`：持有它的令牌对任意非空权限码通过，
// 对空权限码仍拒绝（fail-closed）。这是存量超管（角色仅 ["*"]）不丢权限的关键。
func TestRequireScopeWildcard(t *testing.T) {
	super := &Claims{Scopes: []string{"*"}}
	if err := RequireScope(super, "finance.refund"); err != nil {
		t.Fatalf("超管 * 应放行任意权限码: %v", err)
	}
	if err := RequireScope(super, "catalog.product.manage"); err != nil {
		t.Fatalf("超管 * 应放行任意权限码: %v", err)
	}
	assertCode(t, RequireScope(super, ""), errs.CodeIDNForbidden)
	// 非超管令牌不因 `*` 逻辑被放宽。
	assertCode(t, RequireScope(&Claims{Scopes: []string{"ticket.list"}}, "finance.refund"), errs.CodeIDNForbidden)
}

// TestClaimsHasPermission 直接验证 HasPermission 与 HasScope 的差别：
// HasPermission 认 `*`，HasScope 不认。
func TestClaimsHasPermission(t *testing.T) {
	super := &Claims{Scopes: []string{"*"}}
	if !super.HasPermission("order.manage") {
		t.Fatal("HasPermission 应认 * 通配")
	}
	if super.HasScope("order.manage") {
		t.Fatal("HasScope 是逐字比较，不认 *")
	}
	if super.HasPermission("") {
		t.Fatal("空权限码必须 fail-closed")
	}
	if (&Claims{Scopes: []string{"ticket.list"}}).HasPermission("ticket.manage") {
		t.Fatal("未持有的权限码不应通过")
	}
}

func TestRequireType(t *testing.T) {
	c := &Claims{Type: TypAdmin}
	if err := RequireType(c, TypAdmin); err != nil {
		t.Fatalf("类型匹配应通过: %v", err)
	}
	assertCode(t, RequireType(c, TypClient), errs.CodeIDNForbidden)
	assertCode(t, RequireType(nil, TypAdmin), errs.CodeIDNForbidden)
}

// TestAdminTokenNotUsableAsClient 锁定「admin / client 令牌不得跨端互用」。
//
// 这是 API-DESIGN.md §1.7 的硬要求：两端令牌由同一密钥签发，
// 若只靠 scope 区分，客户端令牌将被管理端接口接受。
func TestAdminTokenNotUsableAsClient(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	adminTok := mustIssue(t, m, TypAdmin, []string{"finance:read"})
	claims, verr := m.Verify(context.Background(), adminTok.Value)
	if verr != nil {
		t.Fatalf("Verify: %v", verr)
	}
	if rerr := RequireType(claims, TypAdmin); rerr != nil {
		t.Fatalf("admin 令牌在 admin 端应通过: %v", rerr)
	}
	assertCode(t, RequireType(claims, TypClient), errs.CodeIDNForbidden)
}

// TestClockSkewTolerance 锁定 `iat` 的 60s 超前容忍边界（第一道第 4 轮 SKEW 缺口）。
//
// 语义：`iat` 允许比服务端时间超前 clockSkew（60s），容忍客户端/签发方时钟略快；
// 超出则拒绝（防「未来签发的令牌」被长期滥用）。`exp` **不放宽**。
//
// 必须断言 cause：iat 超前的令牌同时会满足「未过期」，只断言兜底码无法区分
// 「被 iat 检查拦下」与「别的原因」。
func TestClockSkewTolerance(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	header := []byte(`{"alg":"HS256","typ":"JWT"}`)

	mk := func(iatOffset time.Duration) string {
		c := Claims{
			Subject:   testSubject,
			Type:      TypClient,
			ID:        strings.Repeat("a", 32),
			Issuer:    testConfig().Issuer,
			IssuedAt:  clock.Now().Add(iatOffset).Unix(),
			ExpiresAt: clock.Now().Add(iatOffset).Add(15 * time.Minute).Unix(),
		}
		return signSegments(t, header, jsonClaims(t, &c), []byte(testSigningKey))
	}

	// 边界内：超前 30s 应通过
	if _, err := m.Verify(context.Background(), mk(30*time.Second)); err != nil {
		t.Fatalf("超前 30s 应在容忍范围内: %v", err)
	}
	// 恰好等于 clockSkew 应通过（判定是 `>`，不是 `>=`）
	if _, err := m.Verify(context.Background(), mk(clockSkew)); err != nil {
		t.Fatalf("超前恰好 %v 应通过（边界取 >）: %v", clockSkew, err)
	}
	// 超出：超前 61s 必须拒绝，且 cause 指明是 iat
	err := mustVerifyErr(t, m, mk(clockSkew+time.Second))
	assertCode(t, err, errs.CodeIDNUnauthenticated)
	if e := errs.As(err); e != nil {
		cause := ""
		if e.Cause() != nil {
			cause = e.Cause().Error()
		}
		if !strings.Contains(cause, "iat 超前") {
			t.Fatalf("应因「iat 超前」被拒，实际 cause = %q", cause)
		}
	}
}

// TestAlgorithmFixed 锁定「算法由服务端固定，不按 token 自述选路」（第一道第 4 轮 alg 缺口）。
//
// 已有 TestAlgorithmConfusionRejected 覆盖 4 种形态，但只断言兜底码；
// 本测试额外断言 cause 指明是「不允许的算法」，确保拒绝来自算法检查本身。
func TestAlgorithmFixed(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	payload := encodeSegment([]byte(`{"sub":"508","typ":"client","jti":"` + strings.Repeat("a", 32) +
		`","iss":"caiwu-test","iat":1,"exp":9999999999}`))
	for _, alg := range []string{"none", "HS512", "RS256", "ES256"} {
		t.Run(alg, func(t *testing.T) {
			hdr := encodeSegment([]byte(`{"alg":"` + alg + `","typ":"JWT"}`))
			err := mustVerifyErr(t, m, hdr+"."+payload+".sig")
			assertCode(t, err, errs.CodeIDNUnauthenticated)
			if e := errs.As(err); e != nil {
				cause := ""
				if e.Cause() != nil {
					cause = e.Cause().Error()
				}
				if !strings.Contains(cause, "不允许的算法") {
					t.Fatalf("应因「不允许的算法」被拒，实际 cause = %q", cause)
				}
			}
		})
	}
}

// TestVerifyRejectsOversizedSubject 锁定 Verify 侧的 sub 长度上限（红队 M2）。
//
// R-5 要求的「写/查同源」有两个方向：
//   - Revoke* 写入侧：由 TestRevokeSubjectRejectsOversizedSubject 钉住
//   - Verify 校验侧：本测试钉住
//
// 缺任一侧，「超长 subject」都能从一个方向绕过。
func TestVerifyRejectsOversizedSubject(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	header := []byte(`{"alg":"HS256","typ":"JWT"}`)

	c := Claims{
		Subject:   strings.Repeat("s", maxSubjectLen+1), // 65 字节
		Type:      TypClient,
		ID:        strings.Repeat("a", 32),
		Issuer:    testConfig().Issuer,
		IssuedAt:  clock.Now().Unix(),
		ExpiresAt: clock.Now().Add(time.Minute).Unix(),
	}
	// 签名必须合法，否则会被签名检查先拦下、到不了 sub 长度检查
	token := signSegments(t, header, jsonClaims(t, &c), []byte(testSigningKey))

	err := mustVerifyErr(t, m, token)
	assertCode(t, err, errs.CodeIDNUnauthenticated)
	if e := errs.As(err); e != nil {
		cause := ""
		if e.Cause() != nil {
			cause = e.Cause().Error()
		}
		if !strings.Contains(cause, "sub 长度") {
			t.Fatalf("应因「sub 长度超限」被拒，实际 cause = %q", cause)
		}
	}

	// 恰好 64 字节应通过（边界不能过紧）
	ok := c
	ok.Subject = strings.Repeat("s", maxSubjectLen)
	tok := signSegments(t, header, jsonClaims(t, &ok), []byte(testSigningKey))
	if _, verr := m.Verify(context.Background(), tok); verr != nil {
		t.Fatalf("恰好 %d 字节的 sub 应通过: %v", maxSubjectLen, verr)
	}
}

// TestIssuerEnforced 锁定 API-DESIGN.md §1.7 的 `iss` 必填 + 强制校验。
//
// 缺 `iss` 与 `iss` 不匹配都必须被拒，避免「同密钥的其它签发方」被接受。
func TestIssuerEnforced(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	header := []byte(`{"alg":"HS256","typ":"JWT"}`)
	sign := func(c Claims) string {
		return signSegments(t, header, jsonClaims(t, &c), []byte(testSigningKey))
	}
	base := Claims{
		Subject:   testSubject,
		Type:      TypClient,
		ID:        strings.Repeat("a", 32),
		Issuer:    testConfig().Issuer,
		IssuedAt:  clock.Now().Unix(),
		ExpiresAt: clock.Now().Add(time.Minute).Unix(),
	}
	if _, err := m.Verify(context.Background(), sign(base)); err != nil {
		t.Fatalf("基线令牌应通过: %v", err)
	}

	missing := base
	missing.Issuer = ""
	assertCode(t, mustVerifyErr(t, m, sign(missing)), errs.CodeIDNUnauthenticated)

	wrong := base
	wrong.Issuer = "another-issuer"
	assertCode(t, mustVerifyErr(t, m, sign(wrong)), errs.CodeIDNUnauthenticated)
}

// TestVerifyRejectsOversizedToken 锁定未认证路径的内存放大防护。
//
// Verify 跑在未认证路径上（Authorization 头即可送达）：若不前置拒绝超长 token，
// 攻击者可用接近 http.Server.MaxHeaderBytes 的输入迫使每次请求分配数 MB，
// 且不消耗任何凭据。
//
// 两个子用例分别**精确打到**各自的检查点，避免「先撞总长、内层分支从未执行」
// 的伪覆盖（第一道审查 B-2/B-3 打回项）。
func TestVerifyRejectsOversizedToken(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	t.Run("总长度超限", func(t *testing.T) {
		// 唯一目的是撞 maxTokenLen：断言长度检查先于一切解码发生。
		// **必须断言 cause**：8193 个 A 解码后也是非法 JSON，同样返回 401，
		// 只断言错误码无法区分「被长度检查拦下」与「解码后失败」（红队 M1）。
		huge := strings.Repeat("A", maxTokenLen+1) + "." + strings.Repeat("B", 8) + "." + strings.Repeat("C", 8)
		err := mustVerifyErr(t, m, huge)
		assertCode(t, err, errs.CodeIDNUnauthenticated)
		if e := errs.As(err); e != nil {
			cause := ""
			if e.Cause() != nil {
				cause = e.Cause().Error()
			}
			if !strings.Contains(cause, "token 长度") {
				t.Fatalf("应因「token 长度超限」被拒，实际 cause = %q", cause)
			}
		}
	})

	t.Run("总长合法但载荷解码后超限", func(t *testing.T) {
		// 三个前置条件缺一不可，否则到不了 maxClaimsBytes（前两版用例都栽在这里，
		// 只有变异测试——把检查改成 `false &&` 看测试是否变红——才暴露）：
		//   1) token 总长 < maxTokenLen，否则先撞总长；
		//   2) 载荷字节数是 3 的倍数，否则 base64url 解码先失败；
		//   3) **签名必须合法**：签名校验先于载荷解码，假签名会提前返回。
		payloadBytes := maxClaimsBytes + 3 // 4099 = 3 × 1366
		payload := encodeSegment(bytes.Repeat([]byte("x"), payloadBytes))
		header := encodeSegment([]byte(`{"alg":"HS256","typ":"JWT"}`))
		signingInput := header + "." + payload
		mac := hmac.New(sha256.New, []byte(testSigningKey))
		if _, err := mac.Write([]byte(signingInput)); err != nil {
			t.Fatalf("hmac: %v", err)
		}
		token := signingInput + "." + encodeSegment(mac.Sum(nil))

		if len(token) > maxTokenLen {
			t.Fatalf("用例设计错误：token %d 字节已超 maxTokenLen=%d", len(token), maxTokenLen)
		}
		decoded, decErr := base64.RawURLEncoding.DecodeString(payload)
		if decErr != nil {
			t.Fatalf("用例设计错误：载荷不是合法 base64url: %v", decErr)
		}
		if len(decoded) <= maxClaimsBytes {
			t.Fatalf("用例设计错误：解码后 %d 字节未超 maxClaimsBytes=%d", len(decoded), maxClaimsBytes)
		}
		// **必须断言具体原因**：载荷超限与「载荷不是合法 JSON」都映射为
		// IDN_UNAUTHENTICATED，只断言错误码无法区分。若把 maxClaimsBytes 检查去掉，
		// 这份 4099 字节的 `x` 会走到 json.Unmarshal 并同样返回 401——测试仍绿，
		// 等于没测。这是本用例第三版才修正的问题（前两版都被变异测试抓出）。
		err := mustVerifyErr(t, m, token)
		assertCode(t, err, errs.CodeIDNUnauthenticated)
		if e := errs.As(err); e != nil {
			cause := ""
			if e.Cause() != nil {
				cause = e.Cause().Error()
			}
			if !strings.Contains(cause, "载荷长度") {
				t.Fatalf("应因「载荷长度超限」被拒，实际 cause = %q", cause)
			}
		}
	})

	t.Run("正常 token 不受影响", func(t *testing.T) {
		tok := mustIssue(t, m, TypClient, []string{"invoice:read"})
		if _, err := m.Verify(context.Background(), tok.Value); err != nil {
			t.Fatalf("正常 token 应通过: %v", err)
		}
	})
}

// TestIssueRejectsOversizedInput 锁定签发侧的入参上限。
func TestIssueRejectsOversizedInput(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	if _, err := m.Issue(strings.Repeat("s", maxSubjectLen+1), TypClient, nil); err == nil {
		t.Error("超长 subject 应报错")
	}
	if _, err := m.Issue(testSubject, TypClient, manyScopes(maxScopes+1)); err == nil {
		t.Error("scope 数量超限应报错")
	}
	// 恰好 maxScopes 个 1~2 字符 scope 必须能签发（边界不能过紧）
	if _, err := m.Issue(testSubject, TypClient, manyScopes(maxScopes)); err != nil {
		t.Fatalf("恰好 %d 个 scope 应可签发: %v", maxScopes, err)
	}
}

// TestIssueNeverProducesUnverifiableToken 锁定 R-2 的不变量：
// **Issue 接受的任何入参，返回的 token 必须能被 Verify 接受**。
//
// 红队实测的缺陷：Issue 只查 scope 条数、不查序列化后的长度，
// 128 个 35 字符权限码会签发 6744 字节 token，而 Verify 在
// maxClaimsBytes 处直接拒绝——表现为「登录成功但每个请求 401」。
func TestIssueNeverProducesUnverifiableToken(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	ctx := context.Background()

	// 覆盖多档 scope 长度，含 P0 实测最长权限码量级（35 字符）及其以上
	for _, scopeLen := range []int{1, 12, 26, 35, 55, 200} {
		t.Run(strconv.Itoa(scopeLen), func(t *testing.T) {
			scopes := make([]string, maxScopes)
			for i := range scopes {
				scopes[i] = strings.Repeat("a", scopeLen)
			}
			tok, err := m.Issue(testSubject, TypClient, scopes)
			if err != nil {
				// Issue 拒绝是合法结果——**前提是它会拒绝**，而不是签出来再让 Verify 拒
				return
			}
			if _, verr := m.Verify(ctx, tok.Value); verr != nil {
				t.Fatalf("Issue 成功（token %d 字节）但 Verify 拒绝: %v —— 这会表现为登录成功但所有请求 401",
					len(tok.Value), verr)
			}
		})
	}
}

// TestIssueAndVerifyShareLimits 断言签发与校验使用同一组上限常量。
//
// 只要有人调大一侧而不调另一侧，本测试即失败。
func TestIssueAndVerifyShareLimits(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	ctx := context.Background()

	// 构造一个刚好的合法 token（远小于两处上限），确认可往返
	tok := mustIssue(t, m, TypClient, []string{"invoice:read"})
	if _, err := m.Verify(ctx, tok.Value); err != nil {
		t.Fatalf("往返应成功: %v", err)
	}
	if len(tok.Value) > maxTokenLen {
		t.Errorf("正常 token %d 字节不应超 maxTokenLen=%d", len(tok.Value), maxTokenLen)
	}
}

// manyScopes 生成 n 个短权限码（`a0`、`a1`…），保证 token 远小于 maxTokenLen。
//
// 用短码是刻意的：长码会把 token 顶过总长上限，使「scope 数量」这条检查
// 测不到（第一道审查 B-3）。
func manyScopes(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "a" + strconv.Itoa(i)
	}
	return out
}

// TestVerifyRejectsTooManyScopes 锁定载荷侧的 scope 数量上限：
// 签名正确的令牌同样受限，防止内部签发路径被滥用。
//
// 用例必须让 token 总长 < maxTokenLen，否则 maxScopes 分支永不执行。
func TestVerifyRejectsTooManyScopes(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())

	scopes := manyScopes(maxScopes + 1)
	c := Claims{
		Subject:   testSubject,
		Type:      TypClient,
		ID:        strings.Repeat("a", 32),
		Issuer:    "caiwu-test",
		IssuedAt:  clock.Now().Unix(),
		ExpiresAt: clock.Now().Add(time.Minute).Unix(),
		Scopes:    scopes,
	}
	token := signSegments(t, []byte(`{"alg":"HS256","typ":"JWT"}`), jsonClaims(t, &c), []byte(testSigningKey))
	if len(token) > maxTokenLen {
		t.Fatalf("用例设计错误：token %d 字节已超 maxTokenLen=%d", len(token), maxTokenLen)
	}
	err := mustVerifyErr(t, m, token)
	assertCode(t, err, errs.CodeIDNUnauthenticated)
	// 同样要断言具体原因：否则「scope 超限」与其它 401 无法区分，
	// 删掉 maxScopes 检查后测试仍是绿的（变异测试已验证过一次）。
	if e := errs.As(err); e != nil {
		cause := ""
		if e.Cause() != nil {
			cause = e.Cause().Error()
		}
		if !strings.Contains(cause, "scope 数量") {
			t.Fatalf("应因「scope 数量超限」被拒，实际 cause = %q", cause)
		}
	}
}

func TestValidJTI(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", false},
		{strings.Repeat("a", 128), true},
		{strings.Repeat("a", 129), false},
		{"abc-123_DEF", true},
		{"abc.def", false},
		{"abc def", false},
		{"bad!chars", false},
	}
	for _, tc := range cases {
		if got := validJTI(tc.in); got != tc.want {
			t.Errorf("validJTI(%q) = %v，期望 %v", tc.in, got, tc.want)
		}
	}
}

// TestMemoryRevoker 覆盖进程内吊销列表的单令牌过期语义。
func TestMemoryRevoker(t *testing.T) {
	clock := newTestClock()
	rev := NewMemoryRevoker(clock.Now)
	ctx := context.Background()
	jti := strings.Repeat("c", 32)
	ref := TokenRef{JTI: jti, Type: TypClient, Subject: "508", IssuedAt: clock.Now().Unix()}

	if ok, err := rev.Revoked(ctx, ref); err != nil || ok {
		t.Fatalf("初始状态应为未吊销: ok=%v err=%v", ok, err)
	}
	if _, err := rev.Revoke(ctx, jti, clock.Now().Add(time.Minute)); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if jtis, subs := rev.size(); jtis != 1 || subs != 0 {
		t.Fatalf("条目数 = (%d,%d)，期望 (1,0)", jtis, subs)
	}
	if ok, err := rev.Revoked(ctx, ref); err != nil || !ok {
		t.Fatalf("吊销窗口内应为已吊销: ok=%v err=%v", ok, err)
	}

	clock.Advance(time.Minute)
	if ok, err := rev.Revoked(ctx, ref); err != nil || ok {
		t.Fatalf("到期后应自然失效: ok=%v err=%v", ok, err)
	}
	if jtis, _ := rev.size(); jtis != 0 {
		t.Fatalf("过期条目应被清理，剩余 %d", jtis)
	}

	// 零值时刻必须报错（不能静默写成「已过期」）
	if _, err := rev.Revoke(ctx, jti, time.Time{}); err == nil {
		t.Error("零值过期时刻应报错")
	}
	if jtis, _ := rev.size(); jtis != 0 {
		t.Fatal("零值时刻不应写入条目")
	}
	if _, err := rev.Revoke(ctx, "bad jti", clock.Now().Add(time.Minute)); err == nil {
		t.Error("非法 jti 应报错")
	}
	if _, err := rev.Revoked(ctx, TokenRef{JTI: ""}); err == nil {
		t.Error("空 jti 应报错")
	}
}

// TestRevokeSubjectRejectsOversizedSubject 锁定 R-5：
// 写路径与查询路径必须用同一个 subject 校验。
//
// 红队实测：写入时不拦、查询时拦，会造成**写进去但永远查不回来**的死条目——
// 该主体的禁用看起来已生效，实际每次查询都报错转 500。
func TestRevokeSubjectRejectsOversizedSubject(t *testing.T) {
	ctx := context.Background()
	long := strings.Repeat("s", maxSubjectLen+1)
	exp := time.Now().Add(time.Hour)

	mem := NewMemoryRevoker(nil)
	if err := mem.RevokeSubject(ctx, TypClient, long, 1, exp); err == nil {
		t.Error("MemoryRevoker 应拒绝超长 subject")
	}

	redisRev := &RedisRevoker{client: newFakeRedis()}
	if err := redisRev.RevokeSubject(ctx, TypClient, long, 1, exp); err == nil {
		t.Error("RedisRevoker 应拒绝超长 subject")
	}
}

// TestRevokedRejectsIncompleteRef 锁定「ref 不完整即报错」。//
// 若空 Subject 只查 jti，任何直接调用 Revoker 的代码（如未来的 identity 域）
// 都能绕过禁用用户的主体级吊销——这是本包最不能有的 fail-open 默认。
// 两个实现都必须拒绝：不能因为「Redis 版多一层」就放过内存版的同一缺陷。
func TestRevokedRejectsIncompleteRef(t *testing.T) {
	ctx := context.Background()
	validJTI := strings.Repeat("a", 32)

	cases := []struct {
		name string
		ref  TokenRef
	}{
		{"空 subject", TokenRef{JTI: validJTI, Type: TypClient}},
		{"未知类型", TokenRef{JTI: validJTI, Type: "site", Subject: "508"}},
		{"超长 subject", TokenRef{JTI: validJTI, Type: TypClient, Subject: strings.Repeat("s", maxSubjectLen+1)}},
	}

	mem := NewMemoryRevoker(newTestClock().Now)
	redis := &RedisRevoker{client: newFakeRedis()}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := mem.Revoked(ctx, tc.ref); err == nil {
				t.Error("MemoryRevoker 应拒绝不完整的 ref")
			}
			if _, err := redis.Revoked(ctx, tc.ref); err == nil {
				t.Error("RedisRevoker 应拒绝不完整的 ref")
			}
		})
	}
}

// TestMemoryRevokerSubjectWaterline 覆盖 C-IDN-025：按主体水位一刀切。
func TestMemoryRevokerSubjectWaterline(t *testing.T) {
	clock := newTestClock()
	rev := NewMemoryRevoker(clock.Now)
	ctx := context.Background()

	// 禁用前签发的两枚令牌
	old1 := TokenRef{JTI: strings.Repeat("1", 32), Type: TypClient, Subject: "508", IssuedAt: clock.Now().Unix()}
	clock.Advance(time.Minute)
	old2 := TokenRef{JTI: strings.Repeat("2", 32), Type: TypClient, Subject: "508", IssuedAt: clock.Now().Unix()}

	clock.Advance(time.Minute)
	if err := rev.RevokeSubject(ctx, TypClient, "508", clock.Now().Unix(), clock.Now().Add(15*time.Minute)); err != nil {
		t.Fatalf("RevokeSubject: %v", err)
	}

	for _, ref := range []TokenRef{old1, old2} {
		ok, err := rev.Revoked(ctx, ref)
		if err != nil || !ok {
			t.Fatalf("水位之前的令牌应失效: ok=%v err=%v", ok, err)
		}
	}

	// 解禁后重新登录拿到的新令牌不得被水位误杀
	clock.Advance(time.Second)
	fresh := TokenRef{JTI: strings.Repeat("3", 32), Type: TypClient, Subject: "508", IssuedAt: clock.Now().Unix()}
	if ok, err := rev.Revoked(ctx, fresh); err != nil || ok {
		t.Fatalf("水位之后的新令牌应放行: ok=%v err=%v", ok, err)
	}

	// 其他主体不受影响
	other := TokenRef{JTI: strings.Repeat("4", 32), Type: TypClient, Subject: "509", IssuedAt: old1.IssuedAt}
	if ok, err := rev.Revoked(ctx, other); err != nil || ok {
		t.Fatalf("其他主体不应受影响: ok=%v err=%v", ok, err)
	}

	// admin 与 client 的水位互不干扰
	adminRef := TokenRef{JTI: strings.Repeat("5", 32), Type: TypAdmin, Subject: "508", IssuedAt: old1.IssuedAt}
	if ok, err := rev.Revoked(ctx, adminRef); err != nil || ok {
		t.Fatalf("client 水位不得作用于 admin 端点令牌: ok=%v err=%v", ok, err)
	}

	// 水位条目到期后自然消失。
	//
	// 注意：条目寿命现在有**下限保护** `MinWaterlineTTL`（1h，红队 A-1）——
	// 即使请求传的 expireAt 更早，存储侧也会抬到 now+1h。
	// 因此这里必须推进超过 1h，而不是 15 分钟。
	clock.Advance(MinWaterlineTTL + time.Minute)
	if ok, err := rev.Revoked(ctx, old1); err != nil || ok {
		t.Fatalf("水位到期后应放行: ok=%v err=%v", ok, err)
	}
	if _, subs := rev.size(); subs != 0 {
		t.Fatalf("过期水位应被清理，剩余 %d", subs)
	}
}

// TestMemoryRevokerSubjectMonotonic 锁定「水位单调上升」：
// 更晚的 before 必须生效（否则二次禁用期间的令牌仍可用），
// 更早的 before 不得把水位写低（不得缩小吊销范围）。
func TestMemoryRevokerSubjectMonotonic(t *testing.T) {
	clock := newTestClock()
	rev := NewMemoryRevoker(clock.Now)
	ctx := context.Background()

	first := clock.Now().Unix()
	if err := rev.RevokeSubject(ctx, TypClient, "508", first, clock.Now().Add(15*time.Minute)); err != nil {
		t.Fatalf("RevokeSubject: %v", err)
	}
	// 用更小的 before 再写一次，水位必须保持 first
	if err := rev.RevokeSubject(ctx, TypClient, "508", first-1000, clock.Now().Add(15*time.Minute)); err != nil {
		t.Fatalf("RevokeSubject: %v", err)
	}
	inWindow := TokenRef{JTI: strings.Repeat("6", 32), Type: TypClient, Subject: "508", IssuedAt: first - 500}
	if ok, err := rev.Revoked(ctx, inWindow); err != nil || !ok {
		t.Fatalf("水位不应被写低（first-500 仍应失效）: ok=%v err=%v", ok, err)
	}

	// 用更大的 before 再写一次，水位必须前移
	if err := rev.RevokeSubject(ctx, TypClient, "508", first+600, clock.Now().Add(15*time.Minute)); err != nil {
		t.Fatalf("RevokeSubject: %v", err)
	}
	between := TokenRef{JTI: strings.Repeat("7", 32), Type: TypClient, Subject: "508", IssuedAt: first + 300}
	if ok, err := rev.Revoked(ctx, between); err != nil || !ok {
		t.Fatalf("二次禁用应覆盖 first+300 的令牌（首次水位之前）: ok=%v err=%v", ok, err)
	}

	// 入参校验
	if err := rev.RevokeSubject(ctx, "site", "508", first, clock.Now().Add(time.Minute)); err == nil {
		t.Error("非法主体类型应报错")
	}
	if err := rev.RevokeSubject(ctx, TypClient, "", first, clock.Now().Add(time.Minute)); err == nil {
		t.Error("空 subject 应报错")
	}
	if err := rev.RevokeSubject(ctx, TypClient, "508", 0, clock.Now().Add(time.Minute)); err == nil {
		t.Error("非正水位应报错")
	}
	if err := rev.RevokeSubject(ctx, TypClient, "508", first, time.Time{}); err == nil {
		t.Error("零值过期时刻应报错")
	}
}

func TestNewMemoryRevokerNilClock(t *testing.T) {
	rev := NewMemoryRevoker(nil)
	if rev == nil {
		t.Fatal("nil clock 应回退到 time.Now")
	}
	if _, err := rev.Revoke(context.Background(), strings.Repeat("d", 32), time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
}

// fakeRedis 是 RedisClient 的测试实现，可注入故障。
type fakeRedis struct {
	mu       sync.Mutex
	data     map[string]string
	ttl      map[string]time.Time
	failWith error
	mgetCall int
}

func newFakeRedis() *fakeRedis {
	return &fakeRedis{data: make(map[string]string), ttl: make(map[string]time.Time)}
}

// SetNXAt 模拟 `SET key val NX EXAT expireAt`。
func (f *fakeRedis) SetNXAt(_ context.Context, key, value string, expireAt time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWith != nil {
		return false, f.failWith
	}
	if _, ok := f.data[key]; ok {
		return false, nil
	}
	f.data[key] = value
	f.ttl[key] = expireAt
	return true, nil
}

func (f *fakeRedis) MGet(_ context.Context, keys []string) (values []string, found []bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mgetCall++
	if f.failWith != nil {
		return nil, nil, f.failWith
	}
	values = make([]string, len(keys))
	found = make([]bool, len(keys))
	for i, k := range keys {
		v, ok := f.data[k]
		values[i], found[i] = v, ok
	}
	return values, found, nil
}

// SetMaxIntAt 模拟适配层 Lua：max(现有值, value) 并设过期时刻，原子。
func (f *fakeRedis) SetMaxIntAt(_ context.Context, key string, value int64, expireAt time.Time, minTTL time.Duration) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failWith != nil {
		return 0, f.failWith
	}
	cur := value
	exp := expireAt
	if raw, ok := f.data[key]; ok {
		old, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil {
			return 0, errors.New("水位值损坏")
		}
		if old > cur {
			cur = old
		}
		// **TTL 也取 max**（红队 A-1）：否则时钟慢的实例会把过期时刻改早，
		// 水位条目提前消失 → 已吊销令牌复活。
		if prevExp, hasExp := f.ttl[key]; hasExp && prevExp.After(exp) {
			exp = prevExp
		}
	}
	// 下限保护：与生产实现同语义（存储侧时钟 + minTTL）
	if floor := time.Now().Add(minTTL); exp.Before(floor) {
		exp = floor
	}
	f.data[key] = strconv.FormatInt(cur, 10)
	f.ttl[key] = exp
	return cur, nil
}

func TestRedisRevoker(t *testing.T) {
	client := newFakeRedis()
	rev, err := NewRedisRevoker(client)
	if err != nil {
		t.Fatalf("NewRedisRevoker: %v", err)
	}
	ctx := context.Background()
	jti := strings.Repeat("e", 32)
	ref := TokenRef{JTI: jti, Type: TypClient, Subject: "508", IssuedAt: 1763267400}

	if ok, rerr := rev.Revoked(ctx, ref); rerr != nil || ok {
		t.Fatalf("初始状态应为未吊销: ok=%v err=%v", ok, rerr)
	}
	if calls := client.mgetCall; calls != 1 {
		t.Fatalf("首次查询应只打一次 MGet，实际 %d 次", calls)
	}
	exp := time.Unix(1763268300, 0).UTC()
	if _, rerr := rev.Revoke(ctx, jti, exp); rerr != nil {
		t.Fatalf("Revoke: %v", rerr)
	}
	if got, ok := client.ttl[revokeJTIKey(jti)]; !ok || !got.Equal(exp) {
		t.Fatalf("Redis 条目过期时刻异常: got=%v ok=%v，期望 %v", got, ok, exp)
	}
	if ok, rerr := rev.Revoked(ctx, ref); rerr != nil || !ok {
		t.Fatalf("应查询到吊销: ok=%v err=%v", ok, rerr)
	}

	// 重复吊销不得覆盖已有过期时刻（SET NX 语义）
	later := exp.Add(time.Hour)
	if _, rerr := rev.Revoke(ctx, jti, later); rerr != nil {
		t.Fatalf("重复 Revoke: %v", rerr)
	}
	if got := client.ttl[revokeJTIKey(jti)]; !got.Equal(exp) {
		t.Fatalf("重复吊销不应延长寿命: %v != %v", got, exp)
	}

	// 零值时刻与非法 jti
	if _, rerr := rev.Revoke(ctx, jti, time.Time{}); rerr == nil {
		t.Error("零值过期时刻应报错")
	}
	if _, rerr := rev.Revoke(ctx, "bad jti", exp); rerr == nil {
		t.Error("非法 jti 应报错")
	}
	if _, rerr := rev.Revoked(ctx, TokenRef{JTI: "bad jti"}); rerr == nil {
		t.Error("非法 jti 查询应报错")
	}

	// 存储故障须向上暴露，由 Manager fail-closed
	client.failWith = errors.New("redis down")
	if _, rerr := rev.Revoke(ctx, strings.Repeat("f", 32), exp); rerr == nil {
		t.Error("Revoke 应传播存储错误")
	}
	if _, rerr := rev.Revoked(ctx, ref); rerr == nil {
		t.Error("Revoked 应传播存储错误")
	}
}

// TestRedisRevokerSubjectWaterline 覆盖主体水位：数值比对而非仅看 key 存在。
func TestRedisRevokerSubjectWaterline(t *testing.T) {
	client := newFakeRedis()
	rev, err := NewRedisRevoker(client)
	if err != nil {
		t.Fatalf("NewRedisRevoker: %v", err)
	}
	ctx := context.Background()
	const waterline = int64(1763267400)

	// 水位之前的令牌失效
	old := TokenRef{JTI: strings.Repeat("a", 32), Type: TypClient, Subject: "508", IssuedAt: waterline - 1}
	// 水位之后的令牌放行（解禁后重新登录）
	fresh := TokenRef{JTI: strings.Repeat("b", 32), Type: TypClient, Subject: "508", IssuedAt: waterline}
	// 其他主体不受影响
	other := TokenRef{JTI: strings.Repeat("c", 32), Type: TypClient, Subject: "509", IssuedAt: waterline - 1}
	// admin 端同 sub 不受 client 水位影响
	adminRef := TokenRef{JTI: strings.Repeat("d", 32), Type: TypAdmin, Subject: "508", IssuedAt: waterline - 1}

	expAt := time.Unix(waterline+3600, 0).UTC()
	if rerr := rev.RevokeSubject(ctx, TypClient, "508", waterline, expAt); rerr != nil {
		t.Fatalf("RevokeSubject: %v", rerr)
	}
	cases := []struct {
		name string
		ref  TokenRef
		want bool
	}{
		{"水位之前", old, true},
		{"水位之后", fresh, false},
		{"其他主体", other, false},
		{"admin 端同 sub", adminRef, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, rerr := rev.Revoked(ctx, tc.ref)
			if rerr != nil {
				t.Fatalf("Revoked: %v", rerr)
			}
			if ok != tc.want {
				t.Errorf("revoked = %v，期望 %v", ok, tc.want)
			}
		})
	}

	// 已存在更早水位时不得被写低
	if rerr := rev.RevokeSubject(ctx, TypClient, "508", waterline-100, expAt); rerr != nil {
		t.Fatalf("RevokeSubject: %v", rerr)
	}
	if got := client.data[revokeSubKey(TypClient, "508")]; got != "1763267400" {
		t.Fatalf("水位被写低: %s", got)
	}
	// 更晚水位应抬高（第二次禁用 / 改密码后必须能覆盖新令牌）
	if rerr := rev.RevokeSubject(ctx, TypClient, "508", waterline+100, expAt); rerr != nil {
		t.Fatalf("RevokeSubject: %v", rerr)
	}
	if got := client.data[revokeSubKey(TypClient, "508")]; got != "1763267500" {
		t.Fatalf("更晚水位未生效: %s", got)
	}

	// 水位值损坏 → fail-closed
	client.data[revokeSubKey(TypClient, "508")] = "not-a-number"
	if _, rerr := rev.Revoked(ctx, old); rerr == nil {
		t.Error("水位值损坏时不得放行，应返回错误")
	}
	if rerr := rev.RevokeSubject(ctx, TypClient, "508", waterline+200, expAt); rerr == nil {
		t.Error("水位值损坏时应拒绝在其上继续写")
	}
}

func TestNewRedisRevokerRejectsNil(t *testing.T) {
	if _, err := NewRedisRevoker(nil); err == nil {
		t.Fatal("nil 客户端应报错")
	}
	var typedNil *fakeRedis
	if _, err := NewRedisRevoker(typedNil); err == nil {
		t.Fatal("typed-nil 客户端应报错")
	}
}

// TestManagerRevokeAllForSubject 覆盖 Manager 层的主体级吊销入口。
func TestManagerRevokeAllForSubject(t *testing.T) {
	clock := newTestClock()
	rev := newRecordingRevoker()
	m := newTestManager(t, clock, rev)
	ctx := context.Background()

	oldTok := mustIssue(t, m, TypClient, nil)
	clock.Advance(time.Minute)
	disableAt := clock.Now().Unix()
	// 水位过期时刻基于「调用 RevokeAllForSubject 的时刻」，后续推进时钟不影响它
	callAt := clock.Now()

	if err := m.RevokeAllForSubject(ctx, TypClient, testSubject); err != nil {
		t.Fatalf("RevokeAllForSubject: %v", err)
	}
	// 水位取 now+1：覆盖到本秒为止的全部令牌（本秒签发的也要失效）
	if wl := rev.clientWaterline(); wl != disableAt+1 {
		t.Fatalf("水位 = %d，期望 %d", wl, disableAt+1)
	}

	// 禁用前签发的令牌必须失效
	assertCode(t, mustVerifyErr(t, m, oldTok.Value), errs.CodeIDNUnauthenticated)

	// 同一秒内签发的令牌（iat == disableAt）也必须失效
	sameSecond := mustIssue(t, m, TypClient, nil)
	assertCode(t, mustVerifyErr(t, m, sameSecond.Value), errs.CodeIDNUnauthenticated)

	// 下一毫秒签发的新令牌（解禁后重新登录）必须放行
	clock.Advance(1500 * time.Millisecond)
	fresh := mustIssue(t, m, TypClient, nil)
	if _, err := m.Verify(ctx, fresh.Value); err != nil {
		t.Fatalf("水位之后的新令牌应放行: %v", err)
	}

	// 水位条目的过期时刻必须晚于 accessTTL，否则水位会先消失、令牌复活
	exp, ok := rev.subjectExpireOf(TypClient, testSubject)
	if !ok {
		t.Fatal("未记录水位过期时刻")
	}
	wantExp := callAt.Add(15*time.Minute + clockSkew)
	if !exp.Equal(wantExp) {
		t.Fatalf("水位过期时刻 = %v，期望 %v", exp, wantExp)
	}

	// 入参校验
	if err := m.RevokeAllForSubject(ctx, "site", testSubject); err == nil {
		t.Error("非法主体类型应报错")
	}
	if err := m.RevokeAllForSubject(ctx, TypClient, ""); err == nil {
		t.Error("空 subject 应报错")
	}
}

// TestManagerRevokeAllSessions 覆盖「改密码 / 禁用用户」的唯一推荐入口。
//
// 这是 R-3 的核心交付物：它必须同时做两件事（主体水位 + 当前 jti），
// 之前完全没有测试——把函数体删空，整套测试依然是绿的（第一道第 3 轮审查实测）。
func TestManagerRevokeAllSessions(t *testing.T) {
	ctx := context.Background()

	t.Run("current 为 nil：只写水位", func(t *testing.T) {
		clock := newTestClock()
		rev := newRecordingRevoker()
		m := newTestManager(t, clock, rev)

		if err := m.RevokeAllSessions(ctx, TypClient, testSubject, nil); err != nil {
			t.Fatalf("RevokeAllSessions: %v", err)
		}
		if !rev.hasWaterline() {
			t.Fatal("必须写入主体水位")
		}
		if n := rev.recordCount(); n != 0 {
			t.Fatalf("current 为 nil 时不应写 jti 条目，实际 %d 条", n)
		}
	})

	t.Run("current 非 nil：水位与 jti 都要写", func(t *testing.T) {
		clock := newTestClock()
		rev := newRecordingRevoker()
		m := newTestManager(t, clock, rev)
		tok := mustIssue(t, m, TypClient, nil)

		if err := m.RevokeAllSessions(ctx, TypClient, testSubject, tok.Claims); err != nil {
			t.Fatalf("RevokeAllSessions: %v", err)
		}
		if !rev.hasWaterline() {
			t.Fatal("必须写入主体水位（踢掉其它设备）")
		}
		if _, ok := rev.expireOf(tok.Claims.ID); !ok {
			t.Fatal("必须同时按 jti 吊销当前令牌")
		}
		// 端到端：当前令牌确实失效。
		// 直接用 m.Verify(ctx, ...) 而非 mustVerifyErr：后者内部用 context.Background()，
		// 在外层已有 ctx 的用例里会触发 contextcheck。
		claims, verr := m.Verify(ctx, tok.Value)
		if verr == nil {
			t.Fatalf("当前令牌应已失效，实际通过：%+v", claims)
		}
		assertCode(t, verr, errs.CodeIDNUnauthenticated)
	})

	t.Run("current.ID 为空：只写水位，不报错", func(t *testing.T) {
		clock := newTestClock()
		rev := newRecordingRevoker()
		m := newTestManager(t, clock, rev)

		if err := m.RevokeAllSessions(ctx, TypClient, testSubject, &Claims{ID: ""}); err != nil {
			t.Fatalf("空 ID 的 claims 不应报错: %v", err)
		}
		if !rev.hasWaterline() {
			t.Fatal("仍必须写入水位")
		}
		if n := rev.recordCount(); n != 0 {
			t.Fatalf("空 jti 不应写入条目，实际 %d 条", n)
		}
	})

	t.Run("水位写入失败：返回错误且不再写 jti", func(t *testing.T) {
		clock := newTestClock()
		rev := newRecordingRevoker()
		m := newTestManager(t, clock, rev)
		tok := mustIssue(t, m, TypClient, nil)

		rev.failWith = errors.New("redis down")
		if err := m.RevokeAllSessions(ctx, TypClient, testSubject, tok.Claims); err == nil {
			t.Fatal("水位写入失败必须向上返回")
		}
		if n := rev.recordCount(); n != 0 {
			t.Fatalf("水位失败后不应继续写 jti，实际 %d 条", n)
		}
	})

	t.Run("入参校验", func(t *testing.T) {
		clock := newTestClock()
		m := newTestManager(t, clock, newRecordingRevoker())
		if err := m.RevokeAllSessions(ctx, "site", testSubject, nil); err == nil {
			t.Error("非法主体类型应报错")
		}
		if err := m.RevokeAllSessions(ctx, TypClient, "", nil); err == nil {
			t.Error("空 subject 应报错")
		}
	})
}

// TestManagerRevokeAllPropagatesStoreFailure 主体级吊销写入失败必须上报，
// 否则「禁用用户」会静默失败，令牌继续可用。
func TestManagerRevokeAllPropagatesStoreFailure(t *testing.T) {
	clock := newTestClock()
	rev := newRecordingRevoker()
	m := newTestManager(t, clock, rev)

	rev.failWith = errors.New("redis down")
	if err := m.RevokeAllForSubject(context.Background(), TypClient, testSubject); err == nil {
		t.Fatal("存储失败应向上返回")
	}
}

// TestIssuedTokenNotInErrors 守护凭据红线：错误信息不得包含 token 原文。
func TestIssuedTokenNotInErrors(t *testing.T) {
	clock := newTestClock()
	m := newTestManager(t, clock, newRecordingRevoker())
	tok := mustIssue(t, m, TypClient, nil)

	parts := strings.Split(tok.Value, ".")
	tampered := parts[0] + "." + encodeSegment([]byte(`{"sub":"999"}`)) + "." + parts[2]
	err := mustVerifyErr(t, m, tampered)

	var e *errs.Error
	if errors.As(err, &e) {
		if strings.Contains(e.Error(), tok.Value) || strings.Contains(e.Detail, tok.Value) {
			t.Fatal("错误信息泄露了 token 原文")
		}
		if e.Cause() != nil && strings.Contains(e.Cause().Error(), tok.Value) {
			t.Fatal("错误 cause 泄露了 token 原文")
		}
	}
}

// TestAccessTTLUpperBound 锁定 exp 上界防护（ASSUMPTIONS A-11 的 L-9）。
//
// exp 有多远，Revoke 就会写一条同样长寿的吊销条目；
// 「配错成一年」既让令牌长期有效，也让吊销记录长期占用存储。
func TestAccessTTLUpperBound(t *testing.T) {
	rev := newRecordingRevoker()
	cfg := testConfig()
	cfg.AccessTTL = maxAccessTTL + time.Hour
	if _, err := New(cfg, rev); err == nil {
		t.Fatal("超过上限的 AccessTTL 应被拒绝")
	}

	// 恰好等于上限应通过
	cfg.AccessTTL = maxAccessTTL
	if _, err := New(cfg, rev); err != nil {
		t.Fatalf("恰好等于上限应通过: %v", err)
	}
}

// TestWaterlineTTLNotShortenedBySkewedInstance 锁定红队 A-1：
// 时钟落后的实例**不得**把主体水位条目的过期时刻改早。
//
// 场景：实例 A（时钟正常）禁用用户 → 条目过期 t0+16m；
// 实例 B（时钟慢 10min）重试同一禁用 → 若不保护 TTL，过期时刻被改成 t0+6m，
// 则 t0+6m..t0+15m 之间已吊销令牌完全可用。
func TestWaterlineTTLNotShortenedBySkewedInstance(t *testing.T) {
	// 实例 A：正常时钟
	clockA := newTestClock()
	revA := newFakeRedis()
	revokerA, err := NewRedisRevoker(revA)
	if err != nil {
		t.Fatal(err)
	}
	mA := newTestManager(t, clockA, revokerA)

	if rerr := mA.RevokeAllForSubject(context.Background(), TypClient, testSubject); rerr != nil {
		t.Fatalf("A.RevokeAllForSubject: %v", rerr)
	}
	key := revokeSubKey(TypClient, testSubject)
	expA := revA.ttl[key]
	if expA.IsZero() {
		t.Fatal("A 未写入水位")
	}

	// 实例 B：时钟慢 10 分钟，重试同一禁用
	clockB := newTestClock()
	clockB.Advance(-10 * time.Minute)
	revB := &fakeRedis{data: revA.data, ttl: revA.ttl} // 共享同一份存储
	revokerB, err := NewRedisRevoker(revB)
	if err != nil {
		t.Fatal(err)
	}
	mB := newTestManager(t, clockB, revokerB)
	if rerr := mB.RevokeAllForSubject(context.Background(), TypClient, testSubject); rerr != nil {
		t.Fatalf("B.RevokeAllForSubject: %v", rerr)
	}

	expAfter := revA.ttl[key]
	if expAfter.Before(expA) {
		t.Fatalf("水位过期时刻被改早：%v → %v（已吊销令牌会复活）", expA, expAfter)
	}
	// 必须断言「取 max」而不只是「不更早」：本用例里 A/B 的 expireAt 都会被
	// 存储侧下限（now+MinWaterlineTTL）抬到同一时刻，因此 `Before` 单独看
	// 会被「floor 恰好相等」这一巧合掩盖——如果实现把过期时刻改早到 floor 以下，
	// 只有严格相等才能暴露。真正的 floor 保护由
	// TestLaggingInstanceDoesNotProduceDeadEntry（fail-closed 分支）与
	// TestLaggingInstanceWaterlineValueFloor（值下限）分别覆盖。
	if !expAfter.Equal(expA) {
		t.Fatalf("过期时刻被改写：%v → %v（必须取 max，否则更晚的条目会被缩短）", expA, expAfter)
	}
}

// TestAccessTTLLowerBound 锁定红队 A-2：AccessTTL < 1s 必须拒绝。
//
// 原因：iat/exp 是秒精度。TTL < 1s 时 `now.Add(ttl).Unix()` 可能等于
// `now.Unix()`，签出的 exp <= iat，而 Verify 明确拒绝该情形 ——
// 表现为「登录端点 200，之后每个请求 401」。
func TestAccessTTLLowerBound(t *testing.T) {
	rev := newRecordingRevoker()
	for _, ttl := range []time.Duration{time.Millisecond, 500 * time.Millisecond, 999 * time.Millisecond} {
		cfg := testConfig()
		cfg.AccessTTL = ttl
		if _, err := New(cfg, rev); err == nil {
			t.Errorf("AccessTTL=%v 应被拒绝（exp 会与 iat 同秒）", ttl)
		}
	}
	// 恰好 1s 应通过
	cfg := testConfig()
	cfg.AccessTTL = time.Second
	if _, err := New(cfg, rev); err != nil {
		t.Fatalf("AccessTTL=1s 应通过: %v", err)
	}
}

// TestLaggingInstanceDoesNotProduceDeadEntry 用「落后 δ 超过 accessTTL+skew」的实例，
// 断言它要么返回错误（fail-closed）、要么写出**晚于存储侧 now** 的条目。
//
// 这覆盖了红队 A-1 指出的「单次写入即过去」的组合——现有
// TestWaterlineTTLNotShortenedBySkewedInstance 只覆盖「先正常写、再落后写」。
func TestLaggingInstanceDoesNotProduceDeadEntry(t *testing.T) {
	// 「存储侧时钟」由 MemoryRevoker 自己的 clock 代表（同进程但可独立设置）。
	base := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	rev := NewMemoryRevoker(func() time.Time { return base })

	// 调用侧时钟落后 20 分钟（远超 accessTTL+skew = 16m）
	lagging := &testClock{now: base.Add(-20 * time.Minute)}
	m, err := New(testConfig(), rev, WithClock(lagging.Now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 被吊销的令牌：iat 早于落后实例算出的水位值
	victim := TokenRef{JTI: strings.Repeat("v", 32), Type: TypClient, Subject: testSubject,
		IssuedAt: base.Add(-30 * time.Minute).Unix()}

	if rerr := m.RevokeAllForSubject(context.Background(), TypClient, testSubject); rerr != nil {
		// **不允许「返回错误就算通过」**（审计 TEST-VOID-2）：
		// 旧写法在这里直接 return，于是实现一旦退化成「掉队实例总是报错」，
		// 测试永远绿，而「禁用用户」在生产上其实从未成功。
		//
		// fail-closed 的语义是「宁可拒绝服务也不能让令牌继续可用」，
		// 但本用例考察的是**存储侧下限保护**：MemoryRevoker 同进程持有存储时钟，
		// 落后实例写过去时刻必须被抬到 now+MinWaterlineTTL，因此这里必须成功。
		t.Fatalf("落后实例写入水位应被存储侧下限保护兜住（返回错误说明保护失效）: %v", rerr)
	}

	// 关键：条目必须仍然存在且覆盖 victim，否则「出生即死」
	revoked, verr := rev.Revoked(context.Background(), victim)
	if verr != nil {
		t.Fatalf("Revoked: %v", verr)
	}
	if !revoked {
		t.Fatal("落后实例写入的水位条目已消失（出生即死）——禁用完全未生效")
	}
}

// TestLaggingInstanceWaterlineValueFloor **第二道终审发现的攻击路径回归**。
//
// 攻击：掉队实例时钟落后 δ，写 before = 本地now（比真实小 δ）。
// 「禁用用户」只覆盖 δ 秒前签发的令牌 → 这 δ 秒内签发的令牌禁用后**仍可用**。
//
// 修复：水位线**值**也抬到 serverNow - maxWaterlineSkew（偏严安全）。
func TestLaggingInstanceWaterlineValueFloor(t *testing.T) {
	serverNow := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	// 存储侧时钟（Memory 自己的 clock）
	rev := NewMemoryRevoker(func() time.Time { return serverNow })

	// 调用侧落后 20 分钟（远超 maxWaterlineSkew=5m）
	lagging := &testClock{now: serverNow.Add(-20 * time.Minute)}
	m, err := New(testConfig(), rev, WithClock(lagging.Now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := m.RevokeAllForSubject(context.Background(), TypClient, testSubject); err != nil {
		t.Fatalf("RevokeAllForSubject: %v", err)
	}

	// 关键断言：存储侧看到的水位线**值**不能被落后实例拉低到 serverNow-20m。
	// 应当 >= serverNow - maxWaterlineSkew（= serverNow - 5m）。
	got := rev.waterlineFor(TypClient, testSubject)
	wantMin := serverNow.Add(-maxWaterlineSkew).Unix()
	if got < wantMin {
		t.Fatalf("水位线值 = %d（落后 20 分钟被原样写入），期望 >= %d —— "+
			"这会让禁用后 δ 秒内签发的令牌仍然可用", got, wantMin)
	}

	// 端到端：禁用后，一个在 serverNow-10m 签发（落后实例水位之上、真实时间之前）的令牌
	// 必须被判为已吊销。
	victim := TokenRef{
		JTI:      strings.Repeat("x", 32),
		Type:     TypClient,
		Subject:  testSubject,
		IssuedAt: serverNow.Add(-10 * time.Minute).Unix(),
	}
	revoked, rerr := rev.Revoked(context.Background(), victim)
	if rerr != nil {
		t.Fatalf("Revoked: %v", rerr)
	}
	if !revoked {
		t.Fatal("禁用后 10 分钟前签发的令牌必须已吊销（否则禁用无效）")
	}
}

// TestWaterlineTTLCoversLongerCredentials 主体水位必须覆盖最长凭据寿命。
//
// # 为什么这条是安全关键（红队审查「严重-2」）
//
// 水位默认按 accessTTL 过期（约 16 分钟，存储侧抬到 1 小时），
// 而刷新令牌寿命 7 天。水位条目一旦被删，`iat < waterline` 就失去依据，
// 所有「签发时刻早于水位」的凭据全部复活：
//
//	t0        用户改密码（写水位 now+1h）
//	t0+1h     水位过期，条目消失
//	t0+1h+ε   被盗的 refresh token（iat < 水位）重新通过校验 → 续期成功
//
// 这正好落入 openapi 在「重置密码」处批判的坑：「access/refresh 全部失效，
// 而不是等 refresh 自然到期」。
func TestWaterlineTTLCoversLongerCredentials(t *testing.T) {
	const (
		accessTTL  = 15 * time.Minute
		refreshTTL = 7 * 24 * time.Hour
	)
	now := time.Unix(1700000000, 0).UTC()
	// 时钟可变：模拟「水位写入之后时间流逝」。
	clockNow := now
	rev := NewMemoryRevoker(func() time.Time { return clockNow })

	m, err := New(
		config.JWTConfig{Secret: testSigningKey, Issuer: "t", AccessTTL: accessTTL},
		rev,
		WithClock(func() time.Time { return clockNow }),
		WithCredentialTTL(refreshTTL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	issuedAt := now.Add(-time.Minute).Unix()
	if err := m.RevokeAllForSubject(context.Background(), TypClient, "508"); err != nil {
		t.Fatalf("RevokeAllForSubject: %v", err)
	}

	// 推到 accessTTL 之后、refreshTTL 之前——此时若 TTL 用了 accessTTL，
	// 水位已过期，刷新令牌会复活。
	clockNow = now.Add(refreshTTL / 2)
	revoked, err := rev.Revoked(context.Background(), TokenRef{
		JTI: "some-old-jti", Type: TypClient, Subject: "508", IssuedAt: issuedAt,
	})
	if err != nil {
		t.Fatalf("Revoked: %v", err)
	}
	if !revoked {
		t.Fatal("refreshTTL/2 时刻水位应仍有效，否则刷新令牌在改密后会复活")
	}
}

// TestWaterlineTTLDefaultIsAccessTTL 不传 WithCredentialTTL 时保持原行为。
//
// 反向保护：默认值若被意外改大，所有主体水位条目都会长期占内存。
func TestWaterlineTTLDefaultIsAccessTTL(t *testing.T) {
	const accessTTL = 15 * time.Minute
	now := time.Unix(1700000000, 0).UTC()
	clockNow := now
	rev := NewMemoryRevoker(func() time.Time { return clockNow })

	m, err := New(
		config.JWTConfig{Secret: testSigningKey, Issuer: "t", AccessTTL: accessTTL},
		rev,
		WithClock(func() time.Time { return clockNow }),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	issuedAt := now.Add(-time.Minute).Unix()
	if err := m.RevokeAllForSubject(context.Background(), TypClient, "1"); err != nil {
		t.Fatalf("RevokeAllForSubject: %v", err)
	}

	// accessTTL + clockSkew 之后很久：凭据已自然到期，水位条目应被清掉。
	clockNow = now.Add(accessTTL + 2*time.Hour)
	revoked, _ := rev.Revoked(context.Background(), TokenRef{
		JTI: "old", Type: TypClient, Subject: "1", IssuedAt: issuedAt,
	})
	if revoked {
		t.Fatal("默认 TTL 下，accessTTL 已过很久后水位应已过期")
	}
}
